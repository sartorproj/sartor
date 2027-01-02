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

package alerts

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/incidentio"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
	"github.com/sartorproj/sartor/internal/integration/pagerduty"
)

const (
	incidentIO, pagerDuty = "incidentio", "pagerduty"
	inventedAPIKey        = "invented-api-key"
)

// hostedFixture has the receivers of both services, and the fake of their APIs.
type hostedFixture struct {
	*fixture

	mu      sync.Mutex
	objects map[string]string // by path
	// lister answers for lists of incidents.
	lister http.Handler
	// account is where the dashboard of incident.io is.
	account string
	asked   []string
	// polls is the service that is polled.
	polls string
}

func newHosted(t *testing.T, settings map[string]string) *hostedFixture {
	h := &hostedFixture{objects: map[string]string{}, polls: incidentIO}
	deps := integrationtest.NewFake(t, h).Deps()
	deps.Clock, deps.Log = time.Now, logr.Discard()
	set := integration.Load([]integration.Provider{incidentio.Provider, pagerduty.Provider},
		func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, deps)
	for _, c := range set.All() {
		require.NoError(t, c.Err)
	}
	log := &strings.Builder{}
	h.fixture = &fixture{Alerts: New(Options{DB: databasetest.New(t), Integrations: set, Log: logr.Discard()}), t: t, log: log}
	h.db = h.DB
	for _, q := range h.asking {
		q.settled, q.backoff = 0, time.Millisecond
	}
	return h
}

func (h *hostedFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch r.URL.Path {
	case "/v1/identity":
		_, _ = fmt.Fprintf(w, `{"identity": {"dashboard_url": %q}}`, h.account)
		return
	case "/v2/incidents", "/incidents", "/log_entries":
		if h.lister != nil {
			h.lister.ServeHTTP(w, r)
			return
		}
	}
	h.asked = append(h.asked, r.URL.Path)
	if object, ok := h.objects[r.URL.Path]; ok {
		_, _ = io.WriteString(w, object)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func (h *hostedFixture) questions(receiver string) []string {
	h.asking[receiver].all(h.t.Context())
	h.mu.Lock()
	defer h.mu.Unlock()
	list := h.asked
	h.asked = nil
	return list
}

func ioSecret(n int) string {
	return "whsec_" + base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "an invented signing secret %d", n))
}

func ioSettings(more ...string) map[string]string {
	out := map[string]string{"SARTOR_INCIDENTIO_SIGNING_SECRET": ioSecret(1), "SARTOR_PAGERDUTY_SIGNING_SECRET": "invented-secret-1"}
	for i := 0; i < len(more); i += 2 {
		out[more[i]] = more[i+1]
	}
	return out
}

// io sends an event as incident.io does, and at is the time of the attempt.
func (h *hostedFixture) io(secret, id string, at time.Time, event string, content any) error {
	h.t.Helper()
	body, err := json.Marshal(map[string]any{"event_type": event, event: content})
	require.NoError(h.t, err)
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	require.NoError(h.t, err)
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "%s.%d.%s", id, at.Unix(), body)
	headers := http.Header{}
	headers.Set("webhook-id", id)
	headers.Set("webhook-timestamp", fmt.Sprint(at.Unix()))
	headers.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return h.send(incidentIO, headers, string(body))
}

func (h *hostedFixture) pd(secret, id, event string, ago time.Duration, incident map[string]any) error {
	h.t.Helper()
	body, err := json.Marshal(map[string]any{"event": map[string]any{
		"id": id, "event_type": event, "occurred_at": time.Now().Add(-ago).UTC().Format(time.RFC3339Nano), "data": incident,
	}})
	require.NoError(h.t, err)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	headers := http.Header{}
	headers.Set("X-PagerDuty-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
	return h.send(pagerDuty, headers, string(body))
}

type object = map[string]any

func ago(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339Nano) }

func ioIncident(category string, updated time.Duration) object {
	return object{
		"id": "SAME1", "name": "Checkout is down", "reference": "INC-1", "visibility": "public", "mode": "standard",
		"permalink": "https://app.example.com/1", "created_at": ago(2 * time.Hour), "updated_at": ago(updated),
		"severity": object{"name": "Major"}, "incident_status": object{"category": category},
	}
}

func ioAlert(status string, updated time.Duration) object {
	return object{"id": "SAME1", "title": "Checkout is slow", "status": status, "created_at": ago(2 * time.Hour), "updated_at": ago(updated)}
}

func answerOf(name string, content object) string {
	body, err := json.Marshal(object{name: content})
	if err != nil {
		panic(err)
	}
	return string(body)
}

func TestIncidentIO(t *testing.T) {
	h := newHosted(t, ioSettings("SARTOR_INCIDENTIO_SIGNING_SECRET_PREVIOUS", ioSecret(0), "SARTOR_INCIDENTIO_API_KEY", inventedAPIKey))
	now := time.Now()
	const updated, created = "public_incident.incident_updated_v2", "public_incident.incident_created_v2"
	require.ErrorIs(t, h.io(ioSecret(2), "m0", now, created, ioIncident("live", 0)), ErrRefused, "forged")
	require.ErrorIs(t, h.io(ioSecret(1), "m0", now.Add(-10*time.Minute), created, ioIncident("live", 0)), ErrRefused, "a recording")
	assert.Empty(t, h.incidents())

	// The incident and the alert that caused it are two things, also if their ids were the same.
	require.NoError(t, h.io(ioSecret(1), "m1", now, created, ioIncident("live", time.Hour)))
	require.NoError(t, h.io(ioSecret(0), "m2", now, "public_alert.alert_created_v1", ioAlert("firing", time.Hour)), "the secret before is valid too")
	require.NoError(t, h.io(ioSecret(1), "m3", now, "public_alert.alert_resolved_v1", ioAlert("resolved", 50*time.Minute)))
	assert.Equal(t, "resolved", h.one().State)
	i := h.incidents()["SAME1"]
	assert.Equal(t, "firing", i.State)
	assert.Equal(t, "INC-1 Checkout is down", i.Title)
	assert.Equal(t, "critical", i.Severity)

	// Merged, and then the update from before that comes late, with another attempt.
	require.NoError(t, h.io(ioSecret(1), "m5", now, updated, ioIncident("merged", 20*time.Minute)))
	require.NoError(t, h.io(ioSecret(1), "m4", now, updated, ioIncident("live", 30*time.Minute)))
	require.NoError(t, h.io(ioSecret(1), "m4", now.Add(time.Second), updated, ioIncident("live", 30*time.Minute)))
	assert.Equal(t, "resolved", h.incidents()["SAME1"].State)
	require.NoError(t, h.io(ioSecret(1), "m6", now, updated, ioIncident("live", 10*time.Minute)))
	assert.Equal(t, "firing", h.incidents()["SAME1"].State, "it was opened again")

	// Its end never arrives, but the answer to the question has it.
	h.objects["/v2/incidents/SAME1"] = answerOf("incident", ioIncident("closed", 5*time.Minute))
	h.objects["/v2/alerts/SAME1"] = answerOf("alert", ioAlert("resolved", 50*time.Minute))
	assert.ElementsMatch(t, []string{"/v2/incidents/SAME1", "/v2/alerts/SAME1"}, h.questions(incidentIO))
	assert.Equal(t, "resolved", h.incidents()["SAME1"].State)

	// It becomes private.
	require.NoError(t, h.io(ioSecret(1), "m7", now, "private_incident.incident_updated_v2", object{"id": "SAME1"}))
	assert.Empty(t, h.questions(incidentIO))
	i = h.incidents()["SAME1"]
	assert.Equal(t, "unknown", i.State)
	assert.True(t, i.Restricted)
	assert.NotContains(t, fmt.Sprint(i), "Checkout")
	assert.Empty(t, i.SourceURL)

	// A private alert, of which the end comes first.
	require.NoError(t, h.io(ioSecret(1), "m9", now, "private_alert.alert_resolved_v1", object{"id": "SECRET1"}))
	require.NoError(t, h.io(ioSecret(1), "m8", now.Add(time.Second), "private_alert.alert_created_v1", object{"id": "SECRET1"}))
	assert.Equal(t, "resolved", h.signal(incidentIO, "SECRET1").State)
	require.NoError(t, h.io(ioSecret(1), "m10", now, "public_schedule.changed_v1", object{"id": "1"}), "what is new is accepted")
	assert.Empty(t, h.questions(incidentIO))
}

func TestPagerDuty(t *testing.T) {
	h := newHosted(t, ioSettings("SARTOR_PAGERDUTY_API_KEY", inventedAPIKey))
	const secret = "invented-secret-1"
	incident := func(status string) object {
		return object{
			"id": "PEX1", "type": "incident", "status": status, "title": "Checkout is down", "urgency": "high",
			"html_url": "https://pagerduty.example.com/incidents/PEX1", "created_at": ago(2 * time.Hour),
		}
	}
	require.ErrorIs(t, h.pd("invented-secret-0", "e0", "incident.triggered", 0, incident("triggered")), ErrRefused)
	require.NoError(t, h.pd(secret, "e0", "incident.triggered", 121*time.Hour, incident("triggered")), "a recording changes nothing")
	assert.Empty(t, h.incidents())

	require.NoError(t, h.pd(secret, "e2", "incident.resolved", 40*time.Minute, incident("resolved")))
	require.NoError(t, h.pd(secret, "e1", "incident.triggered", time.Hour, incident("triggered")))
	i := h.incidents()["PEX1"]
	assert.Equal(t, "resolved", i.State, "the first event came last")
	assert.WithinDuration(t, time.Now().Add(-40*time.Minute), *i.EndedAt, time.Minute)
	require.NoError(t, h.pd(secret, "e3", "incident.reopened", 30*time.Minute, incident("triggered")))
	assert.Equal(t, "firing", h.incidents()["PEX1"].State)

	resolved := incident("resolved")
	resolved["resolved_at"], resolved["last_status_change_at"] = ago(20*time.Minute), ago(20*time.Minute)
	h.objects["/incidents/PEX1"] = answerOf("incident", resolved)
	assert.Equal(t, []string{"/incidents/PEX1"}, h.questions(pagerDuty), "once for all of its events")
	i = h.incidents()["PEX1"]
	assert.Equal(t, "resolved", i.State)
	assert.WithinDuration(t, time.Now().Add(-20*time.Minute), *i.EndedAt, time.Minute)
}

// incident.io only says in whole seconds when something became private.
func TestIncidentIO_SameSecond(t *testing.T) {
	h := newHosted(t, ioSettings())
	second := time.Now().Truncate(time.Second).Add(-3 * time.Second)
	public := func(id string, after time.Duration) {
		t.Helper()
		incident := ioIncident("live", 0)
		incident["updated_at"] = second.Add(after).UTC().Format(time.RFC3339Nano)
		require.NoError(t, h.io(ioSecret(1), id, second.Add(after), "public_incident.incident_updated_v2", incident))
	}
	public("m1", 300*time.Millisecond)
	require.NoError(t, h.io(ioSecret(1), "m2", second.Add(800*time.Millisecond), "private_incident.incident_updated_v2", object{"id": "SAME1"}))
	hidden := func(why string) {
		t.Helper()
		i := h.incidents()["SAME1"]
		assert.True(t, i.Restricted, why)
		assert.Equal(t, "Restricted incident", i.Title, why)
		assert.Empty(t, i.SourceURL, why)
	}
	hidden("it became private after it was changed")
	public("m3", 900*time.Millisecond)
	hidden("nobody knows which was first")
	public("m4", time.Second-time.Microsecond)
	hidden("nor at the same time")
	public("m5", time.Second)
	assert.Equal(t, "INC-1 Checkout is down", h.incidents()["SAME1"].Title, "it is public again")
}

// A private incident can be older than the webhook, so its first event isn't always the
// one that it was created.
func TestIncidentIO_PrivateFromAnyEvent(t *testing.T) {
	h := newHosted(t, ioSettings("SARTOR_INCIDENTIO_API_KEY", inventedAPIKey))
	for id, event := range map[string]string{"NEW1": "private_incident.incident_created_v2", "OLD1": "private_incident.incident_updated_v2"} {
		require.NoError(t, h.io(ioSecret(1), "m-"+id, time.Now(), event, object{"id": id}))
		i, ok := h.incidents()[id]
		require.True(t, ok, event)
		assert.Equal(t, "unknown", i.State, event)
		assert.True(t, i.Restricted, event)
		assert.Equal(t, "Restricted incident", i.Title, event)
	}
	assert.Empty(t, h.questions(incidentIO))
}

// The event that it was private for a while can come after it is public again. It stays
// hidden then, but only until the next event.
func TestIncidentIO_PublicAgain(t *testing.T) {
	h := newHosted(t, ioSettings("SARTOR_INCIDENTIO_API_KEY", inventedAPIKey))
	const updated = "public_incident.incident_updated_v2"
	attempt := time.Now().Add(-time.Minute)
	h.objects["/v2/incidents/SAME1"] = answerOf("incident", ioIncident("live", 10*time.Minute))
	require.NoError(t, h.io(ioSecret(1), "m1", attempt, "private_incident.incident_updated_v2", object{"id": "SAME1"}))
	require.NoError(t, h.io(ioSecret(1), "m2", attempt, updated, ioIncident("live", 10*time.Minute)))
	assert.True(t, h.incidents()["SAME1"].Restricted)
	assert.Empty(t, h.questions(incidentIO), "nobody asks for what may be private")

	require.NoError(t, h.io(ioSecret(1), "m3", time.Now(), updated, ioIncident("closed", 10*time.Second)))
	i := h.incidents()["SAME1"]
	assert.False(t, i.Restricted)
	assert.Equal(t, "resolved", i.State)
	assert.Equal(t, "INC-1 Checkout is down", i.Title)
}

// The key of one account finds nothing of another, which doesn't mean that it is gone.
func TestPagerDuty_AnotherAccount(t *testing.T) {
	h := newHosted(t, ioSettings("SARTOR_PAGERDUTY_API_KEY", inventedAPIKey, "SARTOR_PAGERDUTY_SIGNING_SECRET_PREVIOUS", "invented-secret-2"))
	incident := func(account, id string) object {
		return object{
			"id": id, "status": "triggered", "title": "Down " + id, "urgency": "high", "created_at": ago(time.Hour), "last_status_change_at": ago(time.Hour),
			"html_url": "https://" + account + ".pagerduty.example.com/incidents/" + id,
		}
	}
	h.objects["/incidents/A1"] = answerOf("incident", incident("one", "A1"))
	require.NoError(t, h.pd("invented-secret-1", "e1", "incident.triggered", time.Minute, incident("one", "A1")))
	require.NoError(t, h.pd("invented-secret-1", "e2", "incident.triggered", time.Minute, incident("one", "A2")))
	require.NoError(t, h.pd("invented-secret-2", "e3", "incident.triggered", time.Minute, incident("two", "B1")))
	assert.Len(t, h.questions(pagerDuty), 3)
	all := h.incidents()
	assert.Equal(t, "firing", all["A1"].State)
	assert.True(t, all["A2"].Restricted, "it is gone")
	assert.Equal(t, "firing", all["B1"].State)
	assert.Equal(t, "Down B1", all["B1"].Title)
}

// PagerDuty holds an event back while it tries to send one from before, for two days each.
func TestPagerDuty_LateEnd(t *testing.T) {
	h := newHosted(t, ioSettings())
	incident := object{"id": "PEX1", "status": "triggered", "title": "Checkout is down", "created_at": ago(97 * time.Hour)}
	require.NoError(t, h.pd("invented-secret-1", "e1", "incident.triggered", 96*time.Hour, incident))
	incident["status"] = "resolved"
	require.NoError(t, h.pd("invented-secret-1", "e2", "incident.resolved", 95*time.Hour, incident))
	assert.Equal(t, "resolved", h.incidents()["PEX1"].State)

	// What isn't refused as too old is still known.
	h.pass(119 * time.Hour)
	h.maintained()
	var known int
	require.NoError(t, h.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&known) }, "SELECT count(*) FROM alert_deliveries"))
	assert.Equal(t, 2, known)
	h.pass(2 * time.Hour)
	h.maintained()
	require.NoError(t, h.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&known) }, "SELECT count(*) FROM alert_deliveries"))
	assert.Zero(t, known)
}

// incident.io can change the attributes of an alert while it fires. Sartor gets them with an
// answer, because there is no event for it.
func TestIncidentIO_ClusterChanges(t *testing.T) {
	h := newHosted(t, ioSettings("SARTOR_INCIDENTIO_API_KEY", inventedAPIKey))
	h.exec("INSERT INTO clusters (name) VALUES ('east')")
	alert := func(title, cluster string, updated time.Duration) object {
		a := ioAlert("firing", updated)
		a["title"] = title
		a["attributes"] = []object{
			{"attribute": object{"name": "Cluster"}, "value": object{"literal": cluster}},
			{"attribute": object{"name": "Namespace"}, "value": object{"literal": "shop"}},
		}
		return a
	}
	require.NoError(t, h.io(ioSecret(1), "m1", time.Now(), "public_alert.alert_created_v1", alert("Checkout is slow", "east", time.Hour)))
	assert.Contains(t, h.shown(eastOnly), "Checkout is slow")
	h.objects["/v2/alerts/SAME1"] = answerOf("alert", alert("Ledger is slow", "west", time.Minute))
	assert.Len(t, h.questions(incidentIO), 1)
	assert.Equal(t, "[]", h.shown(eastOnly))
	a := h.one()
	assert.Equal(t, []string{"firing", "", "Ledger is slow", `Sartor has no cluster "west"`}, []string{a.State, a.Cluster, a.Title, a.Unmatched})

	h.exec("INSERT INTO clusters (name) VALUES ('west')")
	h.placed()
	assert.Equal(t, "west", h.one().Cluster)
	assert.Equal(t, "[]", h.shown(eastOnly))
}

// When only the attributes are gone, the alert stays, with its old text.
func TestIncidentIO_AttributesGone(t *testing.T) {
	for _, gone := range []string{"Cluster", "Namespace"} {
		t.Run(gone, func(t *testing.T) {
			h := newHosted(t, ioSettings("SARTOR_INCIDENTIO_API_KEY", inventedAPIKey))
			h.agent("east", true)
			h.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
			h.hook("east", "east")
			alert := func(status, title string, updated time.Duration, without string) object {
				a, list := ioAlert(status, updated), []object{}
				for name, value := range map[string]string{"Cluster": "east", "Namespace": "shop", "Deployment": "web"} {
					if name != without {
						list = append(list, object{"attribute": object{"name": name}, "value": object{"literal": value}})
					}
				}
				a["title"], a["attributes"] = title, list
				return a
			}
			require.NoError(t, h.io(ioSecret(1), "m1", time.Now(), "public_alert.alert_created_v1", alert("firing", "Checkout is slow", time.Hour, "")))
			require.Equal(t, "web", h.one().Name)
			h.objects["/v2/alerts/SAME1"] = answerOf("alert", alert("firing", "Ledger is slow", 30*time.Minute, gone))
			assert.Len(t, h.questions(incidentIO), 1)
			assert.Contains(t, h.shown(shopOnly), "firing unknown Checkout is slow")
			assert.NotContains(t, h.shown(shopOnly), "Ledger")
			require.NoError(t, h.io(ioSecret(1), "m2", time.Now(), "public_alert.alert_resolved_v1", alert("resolved", "Ledger is slow", time.Minute, gone)))
			assert.Contains(t, h.shown(shopOnly), "resolved unknown Checkout is slow")
			assert.NotContains(t, h.shown(shopOnly), "Ledger")
			assert.Equal(t, []string{"alert.fired east firing Checkout is slow", "alert.resolved east resolved Checkout is slow"}, h.sent("east"))
		})
	}
}

// Without a key for the API, everything that is sent is still there.
func TestHosted_WithoutAPI(t *testing.T) {
	h := newHosted(t, ioSettings())
	assert.Empty(t, h.asking)
	require.NoError(t, h.io(ioSecret(1), "m1", time.Now(), "public_incident.incident_created_v2", ioIncident("triage", 0)))
	assert.Equal(t, "firing", h.incidents()["SAME1"].State)
	assert.Empty(t, h.asked)
}

// The service sends an alert once, so its cluster has to be found again without it.
func TestIncidentIO_PlacedLater(t *testing.T) {
	h := newHosted(t, ioSettings("SARTOR_INCIDENTIO_CLUSTER_LABEL", "Kubernetes cluster", "SARTOR_INCIDENTIO_CLUSTER", "home"))
	alert := func(id string, attributes ...string) object {
		a, list := ioAlert("firing", time.Hour), []object{}
		for i := 0; i < len(attributes); i += 2 {
			list = append(list, object{"attribute": object{"name": attributes[i]}, "value": object{"literal": attributes[i+1]}})
		}
		a["id"], a["title"], a["attributes"] = id, "Alert "+id, list
		return a
	}
	const created = "public_alert.alert_created_v1"
	require.NoError(t, h.io(ioSecret(1), "m1", time.Now(), created, alert("NAMED", "Kubernetes cluster", "east", "Namespace", "shop", "Deployment", "web")))
	require.NoError(t, h.io(ioSecret(1), "m2", time.Now(), created, alert("DEFAULT", "Namespace", "shop")))
	require.NoError(t, h.io(ioSecret(1), "m3", time.Now(), "private_alert.alert_created_v1", object{"id": "PRIVATE"}))
	before := map[string]string{}
	for _, a := range h.list() {
		assert.Empty(t, a.Cluster)
		before[a.Title] = a.ID
	}
	require.Len(t, before, 3)

	h.exec("INSERT INTO clusters (name) VALUES ('east'), ('home')")
	h.exec("INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters")
	h.placed()
	places := map[string]string{}
	for _, a := range h.list() {
		assert.Equal(t, before[a.Title], a.ID)
		places[a.Title] = a.Cluster
	}
	assert.Equal(t, map[string]string{"Alert NAMED": "east", "Alert DEFAULT": "home", "Restricted alert": ""}, places)
	named := h.detail(before["Alert NAMED"])
	assert.Equal(t, "web", named.Name)
	assert.Empty(t, named.Unmatched)
}
