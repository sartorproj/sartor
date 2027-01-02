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

package incidentio

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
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

const apiKey = "invented-api-key"

var (
	secret   = secretPrefix + base64.StdEncoding.EncodeToString([]byte("an invented secret, number 1"))
	previous = secretPrefix + base64.StdEncoding.EncodeToString([]byte("an invented secret, number 0"))
	settings = map[string]string{varSecret: secret, varPrevious: previous, varAPIKey: apiKey, varClusterLabel: "cluster", varCluster: "home", varEvery: "1m", varLookback: "720h"}
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	assert.Empty(t, integrationtest.Real(string(body)))
	return body
}

func sign(secret string, at time.Time, body []byte) http.Header {
	key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, secretPrefix))
	hash := sha256.Sum256(body)
	h := http.Header{}
	h.Set("webhook-id", "msg_"+hex.EncodeToString(hash[:8]))
	h.Set("webhook-timestamp", fmt.Sprint(at.Unix()))
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "%s.%s.%s", h.Get("webhook-id"), h.Get("webhook-timestamp"), body)
	h.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return h
}

func at(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return &t
}

// part returns what an event is about, which the API returns too.
func part(t *testing.T, name string, inside ...string) json.RawMessage {
	t.Helper()
	var all map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(fixture(t, name), &all))
	var event string
	require.NoError(t, json.Unmarshal(all["event_type"], &event))
	found := all[event]
	for _, name := range inside {
		var next map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(found, &next))
		found = next[name]
	}
	return found
}

// service is the API with these alerts and incidents, by path.
func service(objects map[string]json.RawMessage) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "api.incident.io" || r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+apiKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v1/identity" {
			_, _ = io.WriteString(w, `{"identity": {"name": "Sartor", "roles": ["viewer", "on_call_viewer"], "team_roles": [], "teams": []}}`)
			return
		}
		if r.URL.Path == "/v2/alerts" {
			_, _ = io.WriteString(w, `{"alerts": [], "pagination_meta": {"page_size": 1}}`)
			return
		}
		kind := "alert"
		if strings.HasPrefix(r.URL.Path, "/v2/incidents/") {
			kind = "incident"
		}
		object, ok := objects[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `{%q: %s}`, kind, object)
	})
}

var (
	slow = integration.Signal{
		Type: integration.AlertSignal, Fingerprint: "01EXAMPLEALERT000000000001", State: integration.Firing, Severity: integration.Warning,
		Title: "Checkout is slow", Description: "Half of the requests take longer than 2 seconds.",
		Labels:  map[string]string{"priority": "P2", "cluster": "east", "namespace": "shop", "affected_teams": "Shop, payments"},
		Cluster: "east", SourceURL: "https://monitoring.example.com/alerts/1",
		At: *at("2026-03-04T05:01:03.456Z"), StartsAt: at("2026-03-04T05:01:02.345Z"), Source: "01EXAMPLESOURCE00000000001", Key: "shop/web/latency",
	}
	down = integration.Signal{
		Type: integration.IncidentSignal, Fingerprint: "01EXAMPLEINCIDENT000000001", State: integration.Firing, Severity: integration.Critical,
		Title: "INC-12 Checkout is down", SourceURL: "https://app.example.com/incidents/12",
		At: *at("2026-03-04T04:30:01Z"), StartsAt: at("2026-03-04T04:30:00Z"), Alerts: []integration.AlertRef{{ID: "01EXAMPLEALERT000000000001"}},
	}
	private2 = integration.Signal{
		Type: integration.IncidentSignal, Fingerprint: "01EXAMPLEINCIDENT000000002", State: integration.UnknownState, Restricted: true,
		At: integrationtest.Now.Truncate(time.Second).Add(time.Second - time.Microsecond),
	}
)

func over(s integration.Signal, at time.Time) integration.Signal {
	s.State, s.At = integration.Resolved, at
	return s
}

func private1(event string) []byte {
	return []byte(fmt.Sprintf(`{"event_type": %[1]q, %[1]q: {"id": "01EXAMPLEALERT000000000003"}}`, event))
}

func TestProvider(t *testing.T) {
	now := integrationtest.Now
	hidden := integration.Signal{Type: integration.AlertSignal, Fingerprint: "01EXAMPLEALERT000000000003", Restricted: true}
	began, ended := hidden, hidden
	began.State, began.At, began.StartsAt = integration.Firing, time.Unix(0, 0).UTC(), &now
	ended.State, ended.At = integration.Resolved, now
	integrationtest.Run(t, integrationtest.Case{
		Provider: Provider,
		Settings: settings,
		Service:  service(map[string]json.RawMessage{"/v2/alerts/" + slow.Fingerprint: part(t, "alert-created.json")}),
		Alerts: &integrationtest.Alerts{
			Sign: sign, Secret: varSecret, Previous: varPrevious, SignsBody: true, MaxAge: maxAge,
			Deliveries: []integrationtest.Delivery{
				{Name: "alert", Body: fixture(t, "alert-created.json"), Want: []integration.Signal{slow}},
				{Name: "alert resolved", Body: fixture(t, "alert-resolved.json"), Want: []integration.Signal{{
					Type: integration.AlertSignal, Fingerprint: "01EXAMPLEALERT000000000002", State: integration.Resolved,
					Severity: integration.UnknownSeverity, Title: "Disk is full", Labels: map[string]string{}, Cluster: "home",
					At: *at("2026-03-04T05:00:01Z"), StartsAt: at("2026-03-04T04:00:00Z"), EndsAt: at("2026-03-04T05:00:00Z"),
					Source: "01EXAMPLESOURCE00000000001", Key: "shop/web/disk",
				}}},
				{Name: "incident", Body: fixture(t, "incident-created.json"), Want: []integration.Signal{down}},
				{Name: "incident closed", Body: fixture(t, "incident-status.json"), Want: []integration.Signal{over(down, *at("2026-03-04T05:05:00Z"))}},
				{Name: "private incident", Body: fixture(t, "private-incident.json"), Want: []integration.Signal{private2}},
				{Name: "private alert", Body: private1("private_alert.alert_created_v1"), Want: []integration.Signal{began}},
				{Name: "private alert resolved", Body: private1("private_alert.alert_resolved_v1"), Want: []integration.Signal{ended}},
			},
			Unknown: []byte(`{"event_type": "public_incident.follow_up_created_v1", "public_incident.follow_up_created_v1": {"id": "1"}}`),
			Refresh: &slow,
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
	for _, wrong := range [][2]string{
		{varSecret, "whsec_short"}, {varSecret, "whsec_" + strings.Repeat("ü", 30)}, {varPrevious, "short"}, {varAPIKey, "with a space"},
		{varClusterLabel, "!"}, {varCluster, "my cluster"}, {varEvery, "29s"}, {varEvery, "61m"}, {varEvery, "-1m"}, {varEvery, "60"},
		{varLookback, "59m"}, {varLookback, "2161h"}, {varLookback, "0"}, {varLookback, "30d"},
	} {
		c := with(t, integration.Deps{}, wrong[0], wrong[1])
		require.ErrorContains(t, c.Err, wrong[0], wrong)
		assert.Nil(t, c.Instance)
	}
	c := with(t, integrationtest.NewFake(t, http.NotFoundHandler()).Deps(), varAPIKey, "", varClusterLabel, "Kubernetes cluster", varSecret, strings.TrimPrefix(secret, secretPrefix))
	require.NoError(t, c.Err)
	i := c.Instance.(*instance)
	assert.Equal(t, "kubernetes_cluster", i.clusterLabel)
	assert.False(t, i.CanCheck())
	assert.Zero(t, i.Polling(), "there is no key for it")
	assert.True(t, i.Receives())
	require.ErrorIs(t, i.Check(t.Context()), integration.ErrNotSupported)
	_, err := i.Refresh(t.Context(), integration.AlertSignal, "1")
	require.ErrorIs(t, err, integration.ErrNotSupported)
	cluster, setting := i.DefaultCluster()
	assert.Equal(t, "home", cluster)
	assert.Equal(t, varCluster, setting)
}

// The example is from the specification of Standard Webhooks, which everybody can use.
func TestVerify_Published(t *testing.T) {
	published := secretPrefix + "MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	i := with(t, integration.Deps{}, varAPIKey, "", varSecret, published, varPrevious, "").Instance.(*instance)
	h := http.Header{}
	h.Set("webhook-id", "msg_p5jXN8AQM9LWM0D4loKWxJek")
	h.Set("webhook-timestamp", "1614265330")
	h.Set("webhook-signature", "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=")
	body := []byte(`{"test": 2432232314}`)
	require.NoError(t, i.Verify(h, body, time.Unix(1614265330, 0)))
	h.Set("webhook-signature", "v1a,x v2,y v1,AAAA "+h.Get("webhook-signature"))
	require.NoError(t, i.Verify(h, body, time.Unix(1614265330, 0)), "one of several is enough")
	h.Add("webhook-id", "another")
	require.ErrorIs(t, i.Verify(h, body, time.Unix(1614265330, 0)), integration.ErrUnauthorized)
}

func changed(t *testing.T, name string, pairs ...string) []byte {
	t.Helper()
	body := string(fixture(t, name))
	for i := 0; i < len(pairs); i += 2 {
		require.Contains(t, body, pairs[i])
		body = strings.Replace(body, pairs[i], pairs[i+1], 1)
	}
	return []byte(body)
}

func TestParse(t *testing.T) {
	i := with(t, integration.Deps{}, varAPIKey, "").Instance.(*instance)
	parse := func(body []byte) ([]integration.Signal, error) {
		d, err := i.Parse(sign(secret, integrationtest.Now, body), body)
		return d.Signals, err
	}
	state := func(body []byte) integration.State {
		t.Helper()
		signals, err := parse(body)
		require.NoError(t, err)
		require.Len(t, signals, 1)
		return signals[0].State
	}
	for category, want := range map[string]integration.State{
		"triage": integration.Firing, "live": integration.Firing, "paused": integration.Firing, "new-one": integration.Firing,
		"learning": integration.Resolved, "closed": integration.Resolved, "declined": integration.Resolved,
		"merged": integration.Resolved, "canceled": integration.Resolved,
	} {
		assert.Equal(t, want, state(changed(t, "incident-created.json", `"category": "triage"`, fmt.Sprintf(`"category": %q`, category))), category)
	}
	for _, mode := range []string{"test", "tutorial"} {
		signals, err := parse(changed(t, "incident-created.json", `"standard"`, fmt.Sprintf("%q", mode)))
		require.NoError(t, err)
		assert.Empty(t, signals, "it isn't about anything")
	}

	signals, err := parse(changed(t, "incident-status.json", `"visibility": "public"`, `"visibility": "private"`))
	require.NoError(t, err)
	assert.Equal(t, []integration.Signal{{
		Type: integration.IncidentSignal, Fingerprint: down.Fingerprint, State: integration.UnknownState, Restricted: true, At: *at("2026-03-04T05:05:00Z"),
	}}, signals, "nothing else of a private one is used, however it comes")

	// No alert gets lost over something that is missing or new.
	signals, err = parse(changed(t, "alert-created.json", `"2026-03-04T05:01:03.456Z"`, `"soon"`, `"2026-03-04T05:01:02.345Z"`, `7`,
		`"status": "firing"`, `"status": "muted"`, `"https://monitoring.example.com/alerts/1"`, `"javascript:alert(1)"`, `"Checkout is slow"`, `""`))
	require.NoError(t, err)
	require.Len(t, signals, 1)
	assert.Equal(t, integration.Firing, signals[0].State)
	assert.Equal(t, integrationtest.Now, signals[0].At, "at least the attempt has a time")
	assert.Nil(t, signals[0].StartsAt)
	assert.Empty(t, signals[0].SourceURL)
	assert.Equal(t, "Alert without a name", signals[0].Title)

	for _, body := range []string{
		`{"event_type": "public_alert.alert_created_v1"}`, `{"event_type": "public_alert.alert_created_v1", "public_alert.alert_created_v1": {}}`,
		`{"event_type": "private_incident.incident_created_v2", "private_incident.incident_created_v2": []}`,
		`{"event_type": "public_incident.incident_status_updated_v2", "public_incident.incident_status_updated_v2": {}}`,
		`{"event_type": "public_incident.incident_status_updated_v2"}`, `{"event_type": "public_incident.incident_updated_v2"}`, `{"event_type": 7}`, `[]`,
	} {
		signals, err := parse([]byte(body))
		require.Error(t, err, body)
		assert.Empty(t, signals)
	}
}

func TestRefresh(t *testing.T) {
	object := part(t, "incident-status.json", "incident")
	secretly := json.RawMessage(strings.Replace(string(object), `"visibility": "public"`, `"visibility": "private"`, 1))
	practiced := json.RawMessage(strings.Replace(string(part(t, "incident-created.json")), `"standard"`, `"test"`, 1))
	fake := integrationtest.NewFake(t, service(map[string]json.RawMessage{
		"/v2/incidents/" + down.Fingerprint: object, "/v2/incidents/12": object, "/v2/incidents/broken": json.RawMessage(`{"id": "broken"}`),
	}))
	refresher := with(t, fake.Deps()).Instance.(integration.Refresher)
	ask := func(kind integration.SignalType, id string) (integration.Signal, error) {
		return refresher.Refresh(t.Context(), kind, id)
	}
	got, err := ask(integration.IncidentSignal, down.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, over(down, *at("2026-03-04T05:05:00Z")), got)
	_, err = ask(integration.AlertSignal, down.Fingerprint)
	require.ErrorIs(t, err, integration.ErrGone)
	for _, id := range []string{"12", "broken"} {
		_, err = ask(integration.IncidentSignal, id)
		require.ErrorIs(t, err, integration.ErrUnavailable, "an answer about something else, or without a time")
	}

	// It became private, and its event didn't arrive yet. The key can read more than it should.
	refresher = with(t, integrationtest.NewFake(t, service(map[string]json.RawMessage{"/v2/incidents/" + down.Fingerprint: secretly})).Deps()).Instance.(integration.Refresher)
	got, err = ask(integration.IncidentSignal, down.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, integration.Signal{
		Type: integration.IncidentSignal, Fingerprint: down.Fingerprint, State: integration.UnknownState, Restricted: true, At: *at("2026-03-04T05:05:00Z"),
	}, got)

	refresher = with(t, integrationtest.NewFake(t, service(map[string]json.RawMessage{"/v2/incidents/" + down.Fingerprint: practiced})).Deps()).Instance.(integration.Refresher)
	got, err = ask(integration.IncidentSignal, down.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, integration.Resolved, got.State, "it was changed to a test")
}

func TestSentTo(t *testing.T) {
	const ours = `{"id": "1", "alert": {"id": "2", "deduplication_key": "sartor-alt_1-2"}}`
	for answer, want := range map[string]string{
		`[]`: "", `[{"id": "1", "alert": {"id": "2", "deduplication_key": "shop/web"}}]`: "", `[{"alert": {"deduplication_key": "x"}}, ` + ours + `]`: "sartor-alt_1-2",
	} {
		fake := integrationtest.NewFake(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"incident_alerts": `+answer+`}`)
		}))
		tracer := with(t, fake.Deps()).Instance.(integration.Tracer)
		got, err := tracer.SentTo(t.Context(), down.Fingerprint)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Equal(t, "https://api.incident.io/v2/incident_alerts?page_size=50&incident_id="+down.Fingerprint, fake.Requests()[0].URL.String())
		_, err = tracer.SentTo(t.Context(), "1&x=y")
		require.Error(t, err)
		assert.Empty(t, fake.Requests())
	}
	for status, answer := range map[int]string{http.StatusOK: `{}`, http.StatusBadGateway: ``} {
		fake := integrationtest.NewFake(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
		}))
		_, err := with(t, fake.Deps()).Instance.(integration.Tracer).SentTo(t.Context(), down.Fingerprint)
		require.ErrorIs(t, err, integration.ErrUnavailable, "it doesn't say that there are none")
	}
	_, err := with(t, integration.Deps{}, varAPIKey, "").Instance.(integration.Tracer).SentTo(t.Context(), "1")
	assert.ErrorIs(t, err, integration.ErrNotSupported)
}

func TestCheck_Rights(t *testing.T) {
	for name, c := range map[string]struct {
		role   string
		status int
		alerts string
		want   error
		says   string
	}{
		"no incidents":           {"on_call_viewer", http.StatusOK, `{"alerts": []}`, integration.ErrUnauthorized, rightView},
		"no alerts":              {roleView, http.StatusForbidden, `{}`, integration.ErrUnauthorized, rightOnCall},
		"alerts by another name": {roleView, http.StatusOK, `{"alerts": []}`, nil, ""},
		"away":                   {roleView, http.StatusBadGateway, ``, integration.ErrUnavailable, ""},
		"another answer":         {roleView, http.StatusOK, `{}`, integration.ErrUnavailable, ""},
	} {
		t.Run(name, func(t *testing.T) {
			fake := integrationtest.NewFake(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/identity" {
					_, _ = fmt.Fprintf(w, `{"identity": {"name": "Sartor", "roles": [%q]}}`, c.role)
					return
				}
				assert.Equal(t, "/v2/alerts", r.URL.Path)
				assert.NotEmpty(t, r.URL.Query().Get("deduplication_key[is]"), "it doesn't want any alert")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.alerts)
			}))
			err := with(t, fake.Deps()).Instance.Check(t.Context())
			if c.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, c.want)
			assert.ErrorContains(t, err, c.says)
		})
	}
}

type env map[string]string

func (e env) Get(name string) string { return e[name] }

// The intake cuts longer names, and the cluster wouldn't be found again.
func TestNew_LongClusterLabel(t *testing.T) {
	for n, ok := range map[int]bool{maxName: true, maxName + 1: false} {
		_, err := newInstance(env{varSecret: secret, varClusterLabel: strings.Repeat("a", n), varEvery: "1m", varLookback: "1h"}, integration.Deps{})
		assert.Equal(t, ok, err == nil, n)
	}
}
