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

// Package incidentio reads incidents from incident.io, and receives alerts and incidents
// from its webhooks.
package incidentio

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/hosted"
)

const (
	varSecret       = "SARTOR_INCIDENTIO_SIGNING_SECRET"
	varPrevious     = "SARTOR_INCIDENTIO_SIGNING_SECRET_PREVIOUS"
	varAPIKey       = "SARTOR_INCIDENTIO_API_KEY"
	varClusterLabel = "SARTOR_INCIDENTIO_CLUSTER_LABEL"
	varCluster      = "SARTOR_INCIDENTIO_CLUSTER"
	varEvery        = "SARTOR_INCIDENTIO_POLL_INTERVAL"
	varLookback     = "SARTOR_INCIDENTIO_POLL_LOOKBACK"

	address = "https://api.incident.io"

	headerID        = "Webhook-Id"
	headerTime      = "Webhook-Timestamp"
	headerSignature = "Webhook-Signature"
	secretPrefix    = "whsec_"
	// maxAge is how far the time of a delivery can be from now. incident.io signs every
	// attempt anew.
	maxAge = 5 * time.Minute

	// maxName is how much the intake keeps of the name of a label.
	maxName = 128

	// roleView is what incident.io calls the permission rightView.
	roleView    = "viewer"
	rightView   = "View data"
	rightOnCall = "View on-call resources"

	// noAlerts asks for alerts, but there are none with this key.
	noAlerts = "/v2/alerts?page_size=1&deduplication_key%5Bis%5D=sartor-checks-its-permission"

	private  = "private"
	resolved = "resolved"
)

// Provider is incident.io.
var Provider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "incidentio", Name: "incident.io",
		Kinds:   []integration.Kind{integration.Alerts},
		DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/incident-io.md",
		Settings: []integration.Setting{
			{Variable: varAPIKey, Secret: true, Alternative: true, Help: "An API key that can only read. With it, Sartor reads the incidents, and nothing has to reach Sartor"},
			{Variable: varEvery, Default: "1m", Help: "How often the incidents are read with the API key, or 0 for never"},
			{Variable: varLookback, Default: "720h", Help: "How old the last change of an incident can be to be read the first time"},
			{Variable: varSecret, Secret: true, Alternative: true, Help: "The signing secret of the webhook endpoint, which begins with whsec_. Only for webhooks"},
			{Variable: varPrevious, Secret: true, Help: "The signing secret before, of the same account. It stays valid as long as it is here"},
			{Variable: varClusterLabel, Default: "cluster", Help: "The attribute of alerts that has the name of their cluster"},
			{Variable: varCluster, Help: "The cluster of the alerts without that attribute, if all of them are from the same one"},
		},
		Rights: []string{rightView, rightOnCall + ", if webhooks are set up or alerts are sent there"},
	},
	New: newInstance,
}

type instance struct {
	keys [][]byte
	// api is nil without a key for it.
	api                   *hosted.API
	clusterLabel, cluster string

	polling integration.Polling
	// listing is how often incidents are listed, for which incident.io has its own limit.
	listing *rate.Limiter
	pages   *hosted.Pages
	// account is where the dashboard is, once incident.io has said that.
	account atomic.Pointer[string]
}

func newInstance(env integration.Env, deps integration.Deps) (integration.Instance, error) {
	i := &instance{
		clusterLabel: labelOf(env.Get(varClusterLabel)), cluster: env.Get(varCluster),
		listing: rate.NewLimiter(rate.Every(listEvery), listAtOnce),
	}
	if env.Get(varSecret) == "" && env.Get(varPrevious) != "" {
		return nil, fmt.Errorf("%s is only for a secret before the one in %s, which isn't set", varPrevious, varSecret)
	}
	for _, name := range []string{varSecret, varPrevious} {
		secret := env.Get(name)
		if secret == "" {
			continue
		}
		key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, secretPrefix))
		if err != nil || len(key) < 16 {
			return nil, fmt.Errorf("%s isn't a signing secret of incident.io, which is %s and at least 24 more characters", name, secretPrefix)
		}
		i.keys = append(i.keys, key)
	}
	if key := env.Get(varAPIKey); key != "" {
		if err := hosted.CheckCredential(varAPIKey, key); err != nil {
			return nil, err
		}
		i.api = hosted.NewAPI(deps.HTTP, address, http.Header{"Authorization": {"Bearer " + key}, "Accept": {"application/json"}})
		i.pages = hosted.NewPages(i.api, maxPage)
	}
	polling, err := hosted.Polling(env, varEvery, varLookback)
	switch {
	case err != nil:
		return nil, err
	case i.api != nil:
		i.polling = polling
	}
	if len(i.keys) == 0 && i.polling.Every == 0 {
		return nil, fmt.Errorf("%s must be set when %s is 0, because nothing would come otherwise", varSecret, varEvery)
	}
	if i.clusterLabel == "" || len(i.clusterLabel) > maxName || strings.ContainsFunc(env.Get(varClusterLabel), control) {
		return nil, fmt.Errorf("%s can't be the name of an attribute", varClusterLabel)
	}
	if len(i.cluster) > 253 || strings.ContainsFunc(i.cluster, func(r rune) bool { return r == ' ' || control(r) }) {
		return nil, fmt.Errorf("%s can't be the name of a cluster", varCluster)
	}
	return i, nil
}

func control(r rune) bool { return r < ' ' || r == 0x7f }

// CanCheck implements integration.Passive.
func (i *instance) CanCheck() bool { return i.api != nil }

// Receives implements integration.Silent.
func (i *instance) Receives() bool { return len(i.keys) > 0 }

// Check implements integration.Instance.
func (i *instance) Check(ctx context.Context) error {
	if i.api == nil {
		return integration.ErrNotSupported
	}
	var answer struct {
		Identity *struct {
			Roles []string `json:"roles"`
		} `json:"identity"`
	}
	if err := i.api.Get(ctx, "/v1/identity", &answer); err != nil {
		return err
	}
	if answer.Identity == nil {
		return hosted.ErrAnswer
	}
	if !slices.Contains(answer.Identity.Roles, roleView) {
		return fmt.Errorf("%w: the API key needs the permission %q", integration.ErrUnauthorized, rightView)
	}
	if !i.Receives() {
		return nil // Alerts only come with webhooks.
	}
	// Several permissions include alerts, so their names don't tell whether one is missing.
	var alerts struct {
		Alerts *[]json.RawMessage `json:"alerts"`
	}
	err := i.api.Get(ctx, noAlerts, &alerts)
	switch {
	case errors.Is(err, integration.ErrUnauthorized):
		return fmt.Errorf("%w: the API key needs the permission %q", integration.ErrUnauthorized, rightOnCall)
	case err != nil:
		return err
	case alerts.Alerts == nil:
		return hosted.ErrAnswer
	}
	return nil
}

// DefaultCluster is that of alerts without the attribute. See alerts.Placer.
func (i *instance) DefaultCluster() (cluster, setting string) { return i.cluster, varCluster }

// ClusterOf implements alerts.Locator.
func (i *instance) ClusterOf(labels map[string]string) string {
	return hosted.First(labels[i.clusterLabel], i.cluster)
}

// Verify implements integration.Receiver, as in https://www.standardwebhooks.com.
func (i *instance) Verify(h http.Header, body []byte, now time.Time) error {
	for _, name := range []string{headerID, headerTime, headerSignature} {
		if len(h.Values(name)) != 1 {
			return fmt.Errorf("%w: it needs one header %s", integration.ErrUnauthorized, name)
		}
	}
	at, ok := sentAt(h)
	if !ok || at.Sub(now).Abs() > maxAge {
		return fmt.Errorf("%w: its time isn't now", integration.ErrUnauthorized)
	}
	var signatures [][]byte
	for _, s := range strings.Fields(h.Get(headerSignature)) {
		encoded, ok := strings.CutPrefix(s, "v1,")
		if signature, err := base64.StdEncoding.DecodeString(encoded); ok && err == nil && len(signature) == sha256.Size {
			signatures = append(signatures, signature)
		}
	}
	for _, key := range i.keys {
		mac := hmac.New(sha256.New, key)
		_, _ = fmt.Fprintf(mac, "%s.%s.", h.Get(headerID), h.Get(headerTime))
		_, _ = mac.Write(body)
		sum := mac.Sum(nil)
		for _, signature := range signatures {
			if hmac.Equal(sum, signature) {
				return nil
			}
		}
	}
	return integration.ErrUnauthorized
}

// sentAt is when incident.io sent this attempt.
func sentAt(h http.Header) (time.Time, bool) {
	seconds, err := strconv.ParseInt(h.Get(headerTime), 10, 64)
	return time.Unix(seconds, 0).UTC(), err == nil && seconds > 0
}

type value struct {
	Literal      string `json:"literal"`
	Label        string `json:"label"`
	CatalogEntry *struct {
		Name string `json:"name"`
	} `json:"catalog_entry"`
}

func (v *value) String() string {
	if v == nil {
		return ""
	}
	name := ""
	if v.CatalogEntry != nil {
		name = v.CatalogEntry.Name
	}
	return hosted.First(name, v.Label, v.Literal)
}

type alert struct {
	ID          string      `json:"id"`
	Title       string      `json:"title"`
	Description string      `json:"description"`
	Status      string      `json:"status"`
	SourceURL   string      `json:"source_url"`
	CreatedAt   hosted.Time `json:"created_at"`
	UpdatedAt   hosted.Time `json:"updated_at"`
	ResolvedAt  hosted.Time `json:"resolved_at"`
	SourceID    string      `json:"alert_source_id"`
	Key         string      `json:"deduplication_key"`
	Attributes  []struct {
		Attribute struct {
			Name string `json:"name"`
		} `json:"attribute"`
		Value  *value  `json:"value"`
		Values []value `json:"array_value"`
	} `json:"attributes"`
}

type incident struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Reference  string      `json:"reference"`
	Permalink  string      `json:"permalink"`
	Visibility string      `json:"visibility"`
	Mode       string      `json:"mode"`
	CreatedAt  hosted.Time `json:"created_at"`
	UpdatedAt  hosted.Time `json:"updated_at"`
	Severity   *struct {
		Name string `json:"name"`
	} `json:"severity"`
	Status struct {
		Category string `json:"category"`
	} `json:"incident_status"`
	Creator struct {
		Alert *struct {
			ID string `json:"id"`
		} `json:"alert"`
	} `json:"creator"`
}

// Parse implements integration.Receiver.
func (i *instance) Parse(h http.Header, body []byte) (integration.Delivery, error) {
	hash := sha256.Sum256(body)
	d := integration.Delivery{ID: hosted.First(h.Get(headerID), hex.EncodeToString(hash[:]))}
	var kind struct {
		EventType string `json:"event_type"`
	}
	// The texts of these errors can quote the body.
	unreadable := errors.New("it isn't what incident.io sends")
	if json.Unmarshal(body, &kind) != nil {
		return d, unreadable
	}
	var parts map[string]json.RawMessage
	if json.Unmarshal(body, &parts) != nil {
		return d, unreadable
	}
	at, _ := sentAt(h)
	content := parts[kind.EventType]
	read := func(into any) error {
		if content == nil || json.Unmarshal(content, into) != nil {
			return unreadable
		}
		return nil
	}
	var s integration.Signal
	switch kind.EventType {
	case "public_alert.alert_created_v1", "public_alert.alert_resolved_v1":
		var a alert
		if err := read(&a); err != nil {
			return d, err
		}
		if a.Status == "" && kind.EventType == "public_alert.alert_resolved_v1" {
			a.Status = resolved
		}
		s = i.alertSignal(a, at)
	case "private_alert.alert_created_v1", "private_alert.alert_resolved_v1", "private_incident.incident_created_v2", "private_incident.incident_updated_v2":
		var only struct {
			ID string `json:"id"`
		}
		if err := read(&only); err != nil {
			return d, err
		}
		s = restricted(only.ID, at)
		switch kind.EventType {
		case "private_incident.incident_created_v2", "private_incident.incident_updated_v2":
			// The time of the attempt only has whole seconds, and public events have parts of
			// them. It is the end of the second then, so that nothing public from before stays.
			s.At = at.Add(time.Second - time.Microsecond)
		case "private_alert.alert_created_v1":
			// It says when it was sent, but not when the alert was created. An end that is
			// known already is always later, also when this attempt comes after it.
			s.Type, s.State, s.At, s.StartsAt = integration.AlertSignal, integration.Firing, time.Unix(0, 0).UTC(), &at
		case "private_alert.alert_resolved_v1":
			s.Type, s.State = integration.AlertSignal, integration.Resolved
		}
	case "public_incident.incident_created_v2", "public_incident.incident_updated_v2":
		var c incident
		if err := read(&c); err != nil {
			return d, err
		}
		if practice(c.Mode) {
			return d, nil
		}
		s = incidentSignal(c, at)
	case "public_incident.incident_status_updated_v2":
		var c struct {
			Incident incident `json:"incident"`
		}
		if err := read(&c); err != nil {
			return d, err
		}
		if practice(c.Incident.Mode) {
			return d, nil
		}
		s = incidentSignal(c.Incident, at)
	default:
		return d, nil
	}
	if s.Fingerprint == "" {
		return d, unreadable
	}
	d.Signals = []integration.Signal{s}
	return d, nil
}

// practice tells whether an incident isn't about anything.
func practice(mode string) bool { return mode == "test" || mode == "tutorial" }

// restricted is all that is known about a private incident. incident.io doesn't say
// whether it is over, and Sartor doesn't ask.
func restricted(id string, at time.Time) integration.Signal {
	return integration.Signal{Type: integration.IncidentSignal, Fingerprint: id, State: integration.UnknownState, At: at, Restricted: true}
}

func (i *instance) alertSignal(a alert, sent time.Time) integration.Signal {
	labels := map[string]string{}
	for _, attribute := range a.Attributes {
		texts := []string{attribute.Value.String()}
		for _, v := range attribute.Values {
			texts = append(texts, v.String())
		}
		texts = slices.DeleteFunc(texts, func(s string) bool { return s == "" })
		if name := labelOf(attribute.Attribute.Name); name != "" && len(texts) > 0 {
			labels[name] = strings.Join(texts, ", ")
		}
	}
	s := integration.Signal{
		Type: integration.AlertSignal, Fingerprint: a.ID, State: integration.Firing, Labels: labels,
		Severity: hosted.SeverityOf(hosted.First(labels["severity"], labels["priority"])),
		Title:    hosted.First(a.Title, "Alert without a name"), Description: a.Description,
		Cluster: i.ClusterOf(labels), SourceURL: hosted.Secure(a.SourceURL),
		StartsAt: a.CreatedAt.Time, At: firstTime(sent, a.UpdatedAt, a.CreatedAt), Source: a.SourceID, Key: a.Key,
	}
	if a.Status == resolved {
		s.State, s.EndsAt = integration.Resolved, a.ResolvedAt.Time
	}
	return s
}

func incidentSignal(c incident, sent time.Time) integration.Signal {
	at := firstTime(sent, c.UpdatedAt, c.CreatedAt)
	if c.Visibility == private {
		return restricted(c.ID, at)
	}
	s := integration.Signal{
		Type: integration.IncidentSignal, Fingerprint: c.ID, State: integration.Firing, Severity: integration.UnknownSeverity,
		Title: strings.TrimSpace(c.Reference + " " + c.Name), SourceURL: hosted.Secure(c.Permalink), StartsAt: c.CreatedAt.Time, At: at,
	}
	if s.Title == "" {
		s.Title = "Incident without a name"
	}
	if c.Creator.Alert != nil && c.Creator.Alert.ID != "" {
		s.Alerts = []integration.AlertRef{{ID: c.Creator.Alert.ID}}
	}
	if c.Severity != nil {
		s.Severity = hosted.SeverityOf(c.Severity.Name)
	}
	switch c.Status.Category {
	case "learning", "closed", "declined", "merged", "canceled":
		s.State = integration.Resolved
	}
	return s
}

func firstTime(otherwise time.Time, times ...hosted.Time) time.Time {
	for _, t := range times {
		if t.Time != nil {
			return *t.Time
		}
	}
	return otherwise
}

var notInLabelRE = regexp.MustCompile(`[^a-z0-9]+`)

// labelOf makes the name of an attribute one of a label, as Sartor looks for them:
// "Exported namespace" is exported_namespace.
func labelOf(name string) string {
	return strings.Trim(notInLabelRE.ReplaceAllString(strings.ToLower(name), "_"), "_")
}

// Refresh implements integration.Refresher.
func (i *instance) Refresh(ctx context.Context, t integration.SignalType, id string) (integration.Signal, error) {
	if i.api == nil {
		return integration.Signal{}, integration.ErrNotSupported
	}
	if err := hosted.CheckID(id); err != nil {
		return integration.Signal{}, err
	}
	var s integration.Signal
	if t == integration.AlertSignal {
		var answer struct {
			Alert alert `json:"alert"`
		}
		if err := i.api.Get(ctx, "/v2/alerts/"+id, &answer); err != nil {
			return integration.Signal{}, err
		}
		s = i.alertSignal(answer.Alert, time.Time{})
	} else {
		var answer struct {
			Incident incident `json:"incident"`
		}
		if err := i.api.Get(ctx, "/v2/incidents/"+id, &answer); err != nil {
			return integration.Signal{}, err
		}
		s = incidentSignal(answer.Incident, time.Time{})
		if practice(answer.Incident.Mode) && !s.Restricted {
			s.State = integration.Resolved
		}
	}
	if s.Fingerprint != id || s.At.IsZero() {
		return integration.Signal{}, hosted.ErrAnswer
	}
	return s, nil
}

// SentTo implements integration.Tracer. It only looks at the first alerts of an incident.
func (i *instance) SentTo(ctx context.Context, incident string) (string, error) {
	if i.api == nil || hosted.CheckID(incident) != nil {
		return "", integration.ErrNotSupported
	}
	var answer struct {
		Alerts *[]struct {
			Alert struct {
				Key string `json:"deduplication_key"`
			} `json:"alert"`
		} `json:"incident_alerts"`
	}
	if err := i.api.Get(ctx, "/v2/incident_alerts?page_size=50&incident_id="+incident, &answer); err != nil {
		return "", err
	}
	if answer.Alerts == nil {
		return "", hosted.ErrAnswer
	}
	for _, a := range *answer.Alerts {
		if integration.WasForwarded(a.Alert.Key) {
			return a.Alert.Key, nil
		}
	}
	return "", nil
}
