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

package pagerduty

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
)

const (
	secret   = "invented-signing-secret-1"
	previous = "invented-signing-secret-0"
	apiKey   = "invented-api-key"
)

var settings = map[string]string{varSecret: secret, varPrevious: previous, varAPIKey: apiKey, varRegion: "us", varEvery: "1m", varLookback: "720h"}

func fixture(t *testing.T, name string, pairs ...string) []byte {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	assert.Empty(t, integrationtest.Real(string(content)))
	body := string(content)
	for i := 0; i < len(pairs); i += 2 {
		require.Contains(t, body, pairs[i])
		body = strings.Replace(body, pairs[i], pairs[i+1], 1)
	}
	return []byte(body)
}

func sign(secret string, _ time.Time, body []byte) http.Header {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	h := http.Header{}
	h.Set("X-PagerDuty-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
	return h
}

func at(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return &t
}

const answer = `{"incident": {"id": "PEXINC1", "type": "incident", "incident_key": "shop/web", "title": "Checkout is down", "status": %q, "urgency": "low", "priority": null,
	"html_url": "https://pagerduty.example.com/incidents/PEXINC1", "created_at": "2026-03-04T04:30:00Z", "updated_at": "2026-03-04T04:50:00Z",
	"last_status_change_at": "2026-03-04T05:00:00Z", "resolved_at": %s}}`

func service(host, incident string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host != host || r.Method != http.MethodGet || r.Header.Get("Authorization") != "Token token="+apiKey ||
			r.Header.Get("Accept") != "application/vnd.pagerduty+json;version=2":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/incidents":
			_, _ = io.WriteString(w, `{"incidents": [], "limit": 1, "offset": 0, "more": false, "total": null}`)
		case r.URL.Path == "/incidents/PEXINC1":
			_, _ = io.WriteString(w, incident)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func signalAt(state integration.State, severity integration.Severity, t string) integration.Signal {
	return integration.Signal{
		Type: integration.IncidentSignal, Fingerprint: "PEXINC1", State: state, Severity: severity, Title: "Checkout is down",
		SourceURL: "https://pagerduty.example.com/incidents/PEXINC1", At: *at(t), StartsAt: at("2026-03-04T04:30:00Z"), Key: "shop/web",
	}
}

func TestProvider(t *testing.T) {
	merged := signalAt(integration.Resolved, integration.Warning, "2026-03-04T05:00:00.789Z")
	merged.EndsAt = &merged.At
	refreshed := signalAt(integration.Resolved, integration.Warning, "2026-03-04T05:00:00.999999Z")
	refreshed.EndsAt = at("2026-03-04T05:00:00Z")
	integrationtest.Run(t, integrationtest.Case{
		Provider: Provider,
		Settings: settings,
		Service:  service("api.pagerduty.com", fmt.Sprintf(answer, "resolved", `"2026-03-04T05:00:00Z"`)),
		Alerts: &integrationtest.Alerts{
			Sign: sign, Secret: varSecret, Previous: varPrevious, SignsBody: true,
			Deliveries: []integrationtest.Delivery{
				{Name: "triggered", Body: fixture(t, "triggered.json"),
					Want: []integration.Signal{signalAt(integration.Firing, integration.Critical, "2026-03-04T04:30:00.123Z")}},
				{Name: "another priority", Body: fixture(t, "priority.json"),
					Want: []integration.Signal{signalAt(integration.Firing, integration.Warning, "2026-03-04T04:40:00.456Z")}},
				{Name: "merged into another", Body: fixture(t, "merged.json"), Want: []integration.Signal{merged}},
			},
			Unknown: []byte(`{"event": {"id": "01EXAMPLEEVENT000000000009", "event_type": "pagey.ping", "occurred_at": "2026-03-04T05:00:00Z", "data": {"message": "Hello", "type": "ping"}}}`),
			Refresh: &refreshed,
		},
	})
}

func with(t *testing.T, deps integration.Deps, changes ...string) integration.Configured {
	t.Helper()
	all := maps.Clone(settings)
	for i := 0; i < len(changes); i += 2 {
		all[changes[i]] = changes[i+1]
	}
	return Provider.Configure(func(name string) (string, bool) { v, ok := all[name]; return v, ok }, deps)
}

func TestSettings(t *testing.T) {
	for _, wrong := range [][2]string{{varSecret, "short"}, {varPrevious, "with a space"}, {varAPIKey, "with\nline"}, {varRegion, "mars"}} {
		c := with(t, integration.Deps{}, wrong[0], wrong[1])
		require.ErrorContains(t, c.Err, wrong[0])
		assert.Nil(t, c.Instance)
	}
	i := with(t, integration.Deps{}, varAPIKey, "", varPrevious, "").Instance.(*instance)
	assert.False(t, i.CanCheck())
	require.ErrorIs(t, i.Check(t.Context()), integration.ErrNotSupported)
	_, err := i.Refresh(t.Context(), integration.IncidentSignal, "PEXINC1")
	require.ErrorIs(t, err, integration.ErrNotSupported)

	eu := with(t, integrationtest.NewFake(t, service("api.eu.pagerduty.com", "")).Deps(), varRegion, "eu").Instance
	require.NoError(t, eu.Check(t.Context()))
	_, err = eu.(integration.Refresher).Refresh(t.Context(), integration.AlertSignal, "PEXINC1")
	require.ErrorIs(t, err, integration.ErrNotSupported, "there are no single alerts")
	_, err = eu.(integration.Refresher).Refresh(t.Context(), integration.IncidentSignal, "PEXGONE")
	require.ErrorIs(t, err, integration.ErrGone)
}

func TestVerify(t *testing.T) {
	i := with(t, integration.Deps{}, varAPIKey, "").Instance
	body := []byte("{}")
	h := sign("another-secret", time.Time{}, body)
	h.Set(headerSignature, h.Get(headerSignature)+", v0=00,"+sign(secret, time.Time{}, body).Get(headerSignature))
	require.NoError(t, i.(integration.Receiver).Verify(h, body, time.Time{}), "one of several is enough, while the secret is replaced")
}

func TestParse(t *testing.T) {
	i := with(t, integrationtest.NewFake(t, http.NotFoundHandler()).Deps(), varAPIKey, "").Instance.(integration.Receiver)
	parse := func(body []byte) []integration.Signal {
		t.Helper()
		d, err := i.Parse(nil, body)
		require.NoError(t, err)
		return d.Signals
	}
	for event := range events {
		assert.Len(t, parse(fixture(t, "triggered.json", "incident.triggered", event)), 1, event)
	}
	assert.Equal(t, integration.Firing, parse(fixture(t, "triggered.json", "incident.triggered", "incident.reopened"))[0].State)
	assert.Equal(t, integration.Firing, parse(fixture(t, "triggered.json", `"status": "triggered"`, `"status": "new-one"`))[0].State)
	assert.Equal(t, integration.UnknownSeverity, parse(fixture(t, "triggered.json", `"urgency": "high"`, `"urgency": "new-one"`))[0].Severity)
	assert.Empty(t, parse(fixture(t, "triggered.json", "incident.triggered", "incident.annotated")))
	assert.Empty(t, parse(fixture(t, "triggered.json", "2026-03-04T04:30:00.123Z", "2026-02-27T04:30:00.123Z")), "somebody sends a recording")
	assert.Len(t, parse(fixture(t, "triggered.json", "2026-03-04T04:30:00.123Z", "2026-02-28T06:30:00.123Z")), 1, "PagerDuty tries for two days, and as long again for what waited behind it")

	for _, body := range [][]byte{
		fixture(t, "triggered.json", `"id": "PEXINC1"`, `"id": ""`), fixture(t, "triggered.json", "2026-03-04T04:30:00.123Z", "now"),
		[]byte(`{"event": {"event_type": "incident.triggered", "occurred_at": "2026-03-04T05:00:00Z"}}`),
	} {
		d, err := i.Parse(nil, body)
		require.Error(t, err)
		assert.Empty(t, d.Signals)
	}
}

// PagerDuty says in a header of its own how long to wait.
func TestRateLimit(t *testing.T) {
	fake := integrationtest.NewFake(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ratelimit-reset", "42")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	var limited *integration.RateLimited
	require.ErrorAs(t, with(t, fake.Deps()).Instance.Check(t.Context()), &limited)
	assert.Equal(t, 42*time.Second, limited.After)
}
