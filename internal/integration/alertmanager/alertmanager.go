/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
// Package alertmanager understands the webhooks of the Alertmanager of Prometheus.
package alertmanager

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
)

const (
	varToken        = "SARTOR_ALERTMANAGER_TOKEN"
	varPrevious     = "SARTOR_ALERTMANAGER_TOKEN_PREVIOUS"
	varClusterLabel = "SARTOR_ALERTMANAGER_CLUSTER_LABEL"
	varCluster      = "SARTOR_ALERTMANAGER_CLUSTER"

	// payloadVersion is the only one there has been since Alertmanager 0.7.
	payloadVersion = "4"
)

// Provider is the Alertmanager.
var Provider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "alertmanager", Name: "Alertmanager",
		Kinds:   []integration.Kind{integration.Alerts},
		DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/alertmanager.md",
		Settings: []integration.Setting{
			{Variable: varToken, Secret: true, Required: true,
				Help: "What Alertmanager sends as its bearer token: at least 32 random characters, for example from \"openssl rand -hex 32\""},
			{Variable: varPrevious, Secret: true, Help: "The token before, which stays valid until every Alertmanager has the new one"},
			{Variable: varClusterLabel, Default: "cluster", Help: "The label of alerts that has the name of their cluster"},
			{Variable: varCluster, Help: "The cluster of the alerts without that label, if all of them are from the same one"},
		},
	},
	New: newInstance,
}

var (
	tokenRE = regexp.MustCompile(`^[\w.~+/=-]+$`)
	labelRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,127}$`)
)

type instance struct {
	// tokens are the hashes of those that are valid.
	tokens                [][sha256.Size]byte
	clusterLabel, cluster string
}

func newInstance(env integration.Env, _ integration.Deps) (integration.Instance, error) {
	i := &instance{clusterLabel: env.Get(varClusterLabel), cluster: env.Get(varCluster)}
	for _, name := range []string{varToken, varPrevious} {
		token := env.Get(name)
		switch {
		case token == "" && name == varPrevious:
			continue
		case len(token) < 32 || len(token) > 1024 || !tokenRE.MatchString(token):
			return nil, fmt.Errorf("%s must be from 32 to 1024 letters, digits and characters of -._~+/=", name)
		}
		i.tokens = append(i.tokens, sha256.Sum256([]byte(token)))
	}
	if !labelRE.MatchString(i.clusterLabel) {
		return nil, fmt.Errorf("%s can't be the name of a label", varClusterLabel)
	}
	if len(i.cluster) > 253 || strings.ContainsFunc(i.cluster, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return nil, fmt.Errorf("%s can't be the name of a cluster", varCluster)
	}
	return i, nil
}

// Check implements integration.Instance. Alertmanager comes to Sartor, so there is
// nothing to ask.
func (*instance) Check(context.Context) error { return integration.ErrNotSupported }

// CanCheck implements integration.Passive.
func (*instance) CanCheck() bool { return false }

// Repeats says that an alert that fires is sent again and again. See alerts.Repeater.
func (*instance) Repeats() bool { return true }

// DefaultCluster is that of alerts without the label. See alerts.Placer.
func (i *instance) DefaultCluster() (cluster, setting string) { return i.cluster, varCluster }

// ClusterOf implements alerts.Locator.
func (i *instance) ClusterOf(labels map[string]string) string {
	return first(labels[i.clusterLabel], i.cluster)
}

// Verify implements integration.Receiver.
func (i *instance) Verify(h http.Header, _ []byte, _ time.Time) error { return i.VerifyHeaders(h) }

// VerifyHeaders does without the body. See alerts.Early.
func (i *instance) VerifyHeaders(h http.Header) error {
	values := h.Values("Authorization")
	if len(values) != 1 {
		return fmt.Errorf("%w: it needs one Authorization header", integration.ErrUnauthorized)
	}
	scheme, token, _ := strings.Cut(values[0], " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return fmt.Errorf("%w: it isn't a bearer token", integration.ErrUnauthorized)
	}
	// Hashes have the same length, so the time says nothing about that of the token.
	hash := sha256.Sum256([]byte(token))
	valid := 0
	for _, t := range i.tokens {
		valid |= subtle.ConstantTimeCompare(hash[:], t[:])
	}
	if valid != 1 {
		return integration.ErrUnauthorized
	}
	return nil
}

// payload is what webhook_config sends.
type payload struct {
	Version  string  `json:"version"`
	GroupKey string  `json:"groupKey"`
	Alerts   []alert `json:"alerts"`
	// Truncated is a number, but nothing may get lost if it isn't.
	Truncated json.RawMessage `json:"truncatedAlerts"`
}

type alert struct {
	Status       string    `json:"status"`
	Labels       texts     `json:"labels"`
	Annotations  texts     `json:"annotations"`
	StartsAt     time.Time `json:"startsAt"`
	EndsAt       time.Time `json:"endsAt"`
	GeneratorURL string    `json:"generatorURL"`
	Fingerprint  string    `json:"fingerprint"`
}

// texts are labels or annotations. Values that aren't text are left out, because no
// alert may get lost over one.
type texts map[string]string

// UnmarshalJSON implements json.Unmarshaler.
func (t *texts) UnmarshalJSON(data []byte) error {
	var all map[string]any
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	*t = texts{}
	for name, value := range all {
		if s, ok := value.(string); ok {
			(*t)[name] = s
		}
	}
	return nil
}

// Parse implements integration.Receiver. Alertmanager has no id for a delivery, and
// doesn't say when an alert was in its state, only since when.
func (i *instance) Parse(_ http.Header, body []byte) (integration.Delivery, error) {
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		// The text of err can quote the body.
		return integration.Delivery{}, errors.New("it isn't what Alertmanager sends")
	}
	if p.Version != payloadVersion {
		return integration.Delivery{}, errors.New("it isn't version " + payloadVersion + " of what Alertmanager sends")
	}
	hash := sha256.Sum256(body)
	d := integration.Delivery{ID: hex.EncodeToString(hash[:])}
	if n, err := strconv.ParseUint(string(p.Truncated), 10, 31); err == nil {
		d.LeftOut = int(n)
	}
	for _, a := range p.Alerts {
		if s, ok := i.signal(a, p.GroupKey); ok {
			d.Signals = append(d.Signals, s)
		}
	}
	return d, nil
}

func (i *instance) signal(a alert, groupKey string) (integration.Signal, bool) {
	s := integration.Signal{
		Type: integration.AlertSignal, Fingerprint: a.Fingerprint, GroupKey: groupKey,
		Severity: severityOf(a.Labels["severity"]), Labels: a.Labels, StartsAt: known(a.StartsAt), SourceURL: secure(a.GeneratorURL),
		Title:       first(a.Annotations["summary"], a.Annotations["title"], a.Labels["alertname"], "Alert without a name"),
		Description: first(a.Annotations["description"], a.Annotations["message"]),
		Cluster:     i.ClusterOf(a.Labels),
	}
	switch a.Status {
	case "firing":
		s.State = integration.Firing
	case "resolved":
		s.State, s.EndsAt = integration.Resolved, known(a.EndsAt)
	default:
		return s, false
	}
	return s, s.Fingerprint != "" && len(s.Fingerprint) <= 512
}

func known(t time.Time) *time.Time {
	if t.Year() < 1970 { // Alertmanager sends the year 1 for what it doesn't know.
		return nil
	}
	t = t.UTC()
	return &t
}

func first(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func severityOf(label string) integration.Severity {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "critical", "page", "error", "high", "emergency", "fatal":
		return integration.Critical
	case "warning", "warn", "medium":
		return integration.Warning
	case "info", "information", "informational", "notice", "low", "none":
		return integration.Info
	}
	return integration.UnknownSeverity
}

// secure returns an address that can be a link, or "". That of a Prometheus without
// https:// only works inside of its cluster anyway.
func secure(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	u.User = nil
	return u.String()
}
