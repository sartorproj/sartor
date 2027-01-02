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

// Package pagerduty receives incidents from PagerDuty. Its webhooks don't have single
// alerts.
package pagerduty

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/hosted"
)

const (
	varSecret   = "SARTOR_PAGERDUTY_SIGNING_SECRET"
	varPrevious = "SARTOR_PAGERDUTY_SIGNING_SECRET_PREVIOUS"
	varAPIKey   = "SARTOR_PAGERDUTY_API_KEY"
	varRegion   = "SARTOR_PAGERDUTY_REGION"
	varEvery    = "SARTOR_PAGERDUTY_POLL_INTERVAL"
	varLookback = "SARTOR_PAGERDUTY_POLL_LOOKBACK"

	headerSignature = "X-Pagerduty-Signature"
	maxHeader       = 4096

	// tooOld is how old an event can be. PagerDuty tries for 48 hours, and holds back later
	// events of the same incident until then, for which it tries as long again. Sartor
	// knows for five days what it got. Whoever has recorded a delivery can't send it again
	// after that, although the signature has no time.
	tooOld = 5 * 24 * time.Hour

	eventResolved  = "incident.resolved"
	statusResolved = "resolved"
)

// addresses are those of the API, by region.
var addresses = map[string]string{"us": "https://api.pagerduty.com", "eu": "https://api.eu.pagerduty.com"}

// events have an incident in them. All others don't change one.
var events = map[string]bool{
	"incident.triggered": true, "incident.acknowledged": true, "incident.unacknowledged": true, "incident.escalated": true,
	"incident.delegated": true, "incident.reassigned": true, "incident.reopened": true, eventResolved: true,
	"incident.priority_updated": true, "incident.service_updated": true, "incident.incident_type.changed": true,
}

// Provider is PagerDuty.
var Provider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "pagerduty", Name: "PagerDuty",
		Kinds:   []integration.Kind{integration.Alerts},
		DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/pagerduty.md",
		Settings: []integration.Setting{
			{Variable: varAPIKey, Secret: true, Alternative: true, Help: "A read-only API key. With it, Sartor reads the incidents, and nothing has to reach Sartor"},
			{Variable: varEvery, Default: "1m", Help: "How often the incidents are read with the API key, or 0 for never"},
			{Variable: varLookback, Default: "720h", Help: "How old a change to an incident can be to be read the first time"},
			{Variable: varRegion, Default: "us", Help: "The region of the account: us or eu"},
			{Variable: varSecret, Secret: true, Alternative: true, Help: "The secret that PagerDuty shows once when a webhook is added. Only for webhooks"},
			{Variable: varPrevious, Secret: true, Help: "The secret of a second webhook of the same account, while the secret is changed"},
		},
		Rights: []string{"Read-only API key"},
	},
	New: newInstance,
}

type instance struct {
	keys [][]byte
	// api is nil without a key for it.
	api *hosted.API
	now func() time.Time

	polling integration.Polling
	// listing keeps lists from taking what PagerDuty allows for everything else.
	listing *rate.Limiter
	pages   *hosted.Pages

	mu sync.Mutex
	// unreadable has the incidents that were counted in this pass, and the cursor of the page
	// where, because the same one is in both lists and many times in the log entries.
	unreadable map[string]string
	page       string
}

func newInstance(env integration.Env, deps integration.Deps) (integration.Instance, error) {
	i := &instance{now: deps.Clock, unreadable: map[string]string{}, listing: rate.NewLimiter(rate.Every(listEvery), listAtOnce)}
	if i.now == nil {
		i.now = time.Now
	}
	if env.Get(varSecret) == "" && env.Get(varPrevious) != "" {
		return nil, fmt.Errorf("%s is only for a secret before the one in %s, which isn't set", varPrevious, varSecret)
	}
	for _, name := range []string{varSecret, varPrevious} {
		secret := env.Get(name)
		if secret == "" {
			continue
		}
		if err := hosted.CheckCredential(name, secret); err != nil {
			return nil, err
		}
		i.keys = append(i.keys, []byte(secret))
	}
	base, ok := addresses[env.Get(varRegion)]
	if !ok {
		return nil, fmt.Errorf("%s must be us or eu", varRegion)
	}
	if key := env.Get(varAPIKey); key != "" {
		if err := hosted.CheckCredential(varAPIKey, key); err != nil {
			return nil, err
		}
		i.api = hosted.NewAPI(deps.HTTP, base, http.Header{
			"Authorization": {"Token token=" + key}, "Accept": {"application/vnd.pagerduty+json;version=2"},
		})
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
	return i, nil
}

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
		Incidents *[]json.RawMessage `json:"incidents"`
	}
	if err := i.api.Get(ctx, "/incidents?limit=1", &answer); err != nil {
		return err
	}
	if answer.Incidents == nil {
		return hosted.ErrAnswer
	}
	return nil
}

// Verify implements integration.Receiver.
func (i *instance) Verify(h http.Header, body []byte, _ time.Time) error {
	header := strings.Join(h.Values(headerSignature), ",")
	if header == "" || len(header) > maxHeader {
		return fmt.Errorf("%w: it needs the header %s", integration.ErrUnauthorized, headerSignature)
	}
	var signatures [][]byte
	for s := range strings.SplitSeq(header, ",") {
		encoded, ok := strings.CutPrefix(strings.TrimSpace(s), "v1=")
		if signature, err := hex.DecodeString(encoded); ok && err == nil && len(signature) == sha256.Size {
			signatures = append(signatures, signature)
		}
	}
	for _, key := range i.keys {
		mac := hmac.New(sha256.New, key)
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

type incident struct {
	ID          string      `json:"id"`
	Type        string      `json:"type"`
	Title       string      `json:"title"`
	Status      string      `json:"status"`
	Urgency     string      `json:"urgency"`
	URL         string      `json:"html_url"`
	IncidentKey string      `json:"incident_key"`
	CreatedAt   hosted.Time `json:"created_at"`
	Priority    *struct {
		Summary string `json:"summary"`
	} `json:"priority"`

	// Only the API has these.
	UpdatedAt       hosted.Time `json:"updated_at"`
	StatusChangedAt hosted.Time `json:"last_status_change_at"`
	ResolvedAt      hosted.Time `json:"resolved_at"`
}

// Parse implements integration.Receiver.
func (i *instance) Parse(_ http.Header, body []byte) (integration.Delivery, error) {
	hash := sha256.Sum256(body)
	d := integration.Delivery{ID: hex.EncodeToString(hash[:])}
	var p struct {
		Event struct {
			ID         string          `json:"id"`
			EventType  string          `json:"event_type"`
			OccurredAt hosted.Time     `json:"occurred_at"`
			Data       json.RawMessage `json:"data"`
		} `json:"event"`
	}
	// The texts of these errors can quote the body.
	unreadable := errors.New("it isn't what PagerDuty sends")
	if json.Unmarshal(body, &p) != nil {
		return d, unreadable
	}
	e := p.Event
	if e.ID != "" && len(e.ID) <= 256 {
		d.ID = e.ID
	}
	if !events[e.EventType] {
		return d, nil
	}
	var c incident
	if json.Unmarshal(e.Data, &c) != nil || c.ID == "" || e.OccurredAt.Time == nil {
		return d, unreadable
	}
	if i.now().Sub(*e.OccurredAt.Time) > tooOld {
		return d, nil
	}
	s := signal(c, *e.OccurredAt.Time)
	if e.EventType == eventResolved {
		s.State, s.EndsAt = integration.Resolved, e.OccurredAt.Time
	}
	d.Signals = []integration.Signal{s}
	return d, nil
}

func signal(c incident, at time.Time) integration.Signal {
	s := integration.Signal{
		Type: integration.IncidentSignal, Fingerprint: c.ID, State: integration.Firing, Severity: integration.UnknownSeverity,
		Title: hosted.First(c.Title, "Incident without a title"), SourceURL: hosted.Secure(c.URL), StartsAt: c.CreatedAt.Time, At: at,
		Key: c.IncidentKey,
	}
	if c.Priority != nil {
		s.Severity = hosted.SeverityOf(c.Priority.Summary)
	}
	if s.Severity == integration.UnknownSeverity {
		switch c.Urgency {
		case "high":
			s.Severity = integration.Critical
		case "low":
			s.Severity = integration.Warning
		}
	}
	if c.Status == statusResolved {
		s.State = integration.Resolved
	}
	return s
}

// Refresh implements integration.Refresher.
func (i *instance) Refresh(ctx context.Context, t integration.SignalType, id string) (integration.Signal, error) {
	if i.api == nil || t != integration.IncidentSignal {
		return integration.Signal{}, integration.ErrNotSupported
	}
	if err := hosted.CheckID(id); err != nil {
		return integration.Signal{}, err
	}
	var answer struct {
		Incident incident `json:"incident"`
	}
	if err := i.api.Get(ctx, "/incidents/"+id, &answer); err != nil {
		return integration.Signal{}, err
	}
	s, ok := apiSignal(answer.Incident)
	if !ok || answer.Incident.ID != id {
		return integration.Signal{}, hosted.ErrAnswer
	}
	return s, nil
}

func apiSignal(c incident) (integration.Signal, bool) {
	at := time.Time{}
	for _, t := range []hosted.Time{c.CreatedAt, c.UpdatedAt, c.StatusChangedAt} {
		if t.Time != nil && t.After(at) {
			at = *t.Time
		}
	}
	if c.ID == "" || c.Status == "" || at.IsZero() {
		return integration.Signal{}, false
	}
	// The API only has whole seconds, and events have parts of them. What the API says is
	// from the end of the second then, or it would look older than what it is about.
	if at.Nanosecond() == 0 {
		at = at.Add(time.Second - time.Microsecond)
	}
	s := signal(c, at)
	if s.State == integration.Resolved {
		s.EndsAt = c.ResolvedAt.Time
	}
	return s, true
}
