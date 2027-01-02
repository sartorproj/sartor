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

package apiv2

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/integration/incidentio"
	"github.com/sartorproj/sartor/internal/integration/pagerduty"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const hostedSecret = "an-invented-signing-secret"

// hosted receives what incident.io and PagerDuty send.
type hosted struct{ *tester }

// hostedTester has both receivers, except those that are off.
func hostedTester(t *testing.T, db *database.DB, off ...string) hosted {
	t.Helper()
	settings := map[string]string{
		"SARTOR_INCIDENTIO_SIGNING_SECRET": "whsec_" + base64.StdEncoding.EncodeToString([]byte(hostedSecret)),
		"SARTOR_INCIDENTIO_CLUSTER":        "east", "SARTOR_INCIDENTIO_CLUSTER_LABEL": "Zone cluster", "SARTOR_PAGERDUTY_SIGNING_SECRET": hostedSecret,
	}
	for _, name := range off {
		delete(settings, name)
	}
	set := integration.Load([]integration.Provider{incidentio.Provider, pagerduty.Provider},
		func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, integration.Deps{})
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	return hosted{newTester(t, Options{
		Database: db, Integrations: checks.New(set, db, logr.Discard()),
		Alerts: alerts.New(alerts.Options{DB: db, Integrations: set, TargetKinds: kinds, Log: logr.Discard()}),
	})}
}

func signature(content string) []byte {
	mac := hmac.New(sha256.New, []byte(hostedSecret))
	_, _ = mac.Write([]byte(content))
	return mac.Sum(nil)
}

// incidentIOBody is the body of a delivery, as incidentIO sends it.
func (h hosted) incidentIOBody(event string, content any) string {
	h.Helper()
	body, err := json.Marshal(map[string]any{"event_type": event, event: content})
	require.NoError(h, err)
	return string(body)
}

// incidentIOHeaders are the headers of a delivery. With wrong, the signature is
// well-formed but doesn't belong to the body.
func incidentIOHeaders(id, body string, wrong bool) []string {
	at := fmt.Sprint(time.Now().Unix())
	sig := signature(id + "." + at + "." + body)
	if wrong {
		sig = make([]byte, sha256.Size)
	}
	return []string{"webhook-id", id, "webhook-timestamp", at, "webhook-signature", "v1," + base64.StdEncoding.EncodeToString(sig)}
}

func (h hosted) incidentIO(id, event string, content any) *httptest.ResponseRecorder {
	h.Helper()
	body := h.incidentIOBody(event, content)
	return h.sendBody(http.MethodPost, "/alert-receivers/incidentio", body, incidentIOHeaders(id, body, false)...)
}

// pagerDutyBody is the body of a delivery, as pagerDuty sends it.
func (h hosted) pagerDutyBody(id, incident string) string {
	h.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	body, err := json.Marshal(map[string]any{"event": map[string]any{
		"id": id, "event_type": "incident.triggered", "occurred_at": now, "data": map[string]any{
			"id": incident, "type": "incident", "status": "triggered", "title": "Checkout is down", "urgency": "high", "created_at": now,
		},
	}})
	require.NoError(h, err)
	return string(body)
}

// pagerDutyHeaders are the headers of a delivery. With wrong, the signature is
// well-formed but doesn't belong to the body.
func pagerDutyHeaders(body string, wrong bool) []string {
	sig := hex.EncodeToString(signature(body))
	if wrong {
		sig = strings.Repeat("0", sha256.Size*2)
	}
	return []string{"X-PagerDuty-Signature", "v1=" + sig}
}

func (h hosted) pagerDuty(id, incident string) *httptest.ResponseRecorder {
	h.Helper()
	body := h.pagerDutyBody(id, incident)
	return h.sendBody(http.MethodPost, "/alert-receivers/pagerduty", body, pagerDutyHeaders(body, false)...)
}

// postRaw sends a body to a receiver with the headers that are given.
func (h hosted) postRaw(receiver, body, query string, headers ...string) *httptest.ResponseRecorder {
	h.Helper()
	req := httptest.NewRequest(http.MethodPost, auth.PathV2+"/alert-receivers/"+receiver+query, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// hostedAlert is an alert of incident.io with more attributes than are kept. Without a
// cluster, it has only a few and is about the default one.
func hostedAlert(id, status, cluster string) map[string]any {
	attributes := make([]any, 0, 103)
	add := func(name, value string) {
		attributes = append(attributes, map[string]any{"attribute": map[string]any{"name": name}, "value": map[string]any{"literal": value}})
	}
	if cluster != "" {
		add("Zone cluster", cluster)
		for n := range 100 {
			add(fmt.Sprintf("Another %03d", n), "x")
		}
	}
	add("Namespace", "shop")
	add("Deployment", "web")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return map[string]any{"id": id, "title": "Checkout is slow", "status": status, "attributes": attributes, "created_at": now, "updated_at": now}
}

func TestHosted_Access(t *testing.T) {
	db := databasetest.New(t)
	h := hostedTester(t, db)
	_, err := db.Exec(t.Context(), "INSERT INTO clusters (name) VALUES ('east'), ('west')")
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), `INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component)
		SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters`)
	require.NoError(t, err)
	for id, cluster := range map[string]string{"NAMED": "west", "DEFAULT": ""} {
		require.Equal(t, http.StatusAccepted, h.incidentIO(id, "public_alert.alert_created_v1", hostedAlert(id, "firing", cluster)).Code)
	}
	require.Equal(t, http.StatusAccepted, h.incidentIO("i1", "private_incident.incident_created_v2", map[string]any{"id": "SECRET1"}).Code)
	require.Equal(t, http.StatusAccepted, h.pagerDuty("p1", "P1").Code)

	key := func(cluster string, namespaces ...string) []string {
		return keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{cluster}, Namespaces: namespaces})
	}
	for name, c := range map[string]struct {
		key  []string
		want []string
	}{
		"all":            {newKey(t, db, access.Viewer), []string{"DEFAULT", "NAMED"}},
		"east":           {key("east"), []string{"DEFAULT"}},
		"west":           {key("west"), []string{"NAMED"}},
		"shop in west":   {key("west", "shop"), []string{"NAMED"}},
		"others in west": {key("west", "bank"), nil},
	} {
		var list AlertList
		h.get("/alerts", &list, c.key...)
		got := make([]string, 0, len(list.Items))
		for _, a := range list.Items {
			var detail AlertDetail
			h.get("/alerts/"+a.ID, &detail, c.key...)
			for _, s := range detail.Signals {
				got = append(got, s.Fingerprint)
			}
		}
		assert.ElementsMatch(t, c.want, got, name)
		assert.Equal(t, len(c.want), list.Total, name)
		if name == "all" {
			var incidents IncidentList
			h.get("/incidents", &incidents, c.key...)
			assert.Equal(t, 2, incidents.Total)
			continue
		}
		h.problem("/incidents", http.StatusForbidden, auth.CodeForbidden, c.key...)
	}
}

// Only a signature counts for the hosted receivers. A session, an API key or a
// cookie never does, and a body whose signature is wrong is neither read as a
// delivery nor stored.
func TestHosted_Credentials(t *testing.T) {
	db := databasetest.New(t)
	h := hostedTester(t, db)
	_, err := db.Exec(t.Context(), "INSERT INTO clusters (name) VALUES ('east'), ('west')")
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), `INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component)
		SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters`)
	require.NoError(t, err)
	key := newKey(t, db, access.Admin)
	rawKey := strings.TrimPrefix(key[1], "Bearer ")

	bodies := map[string]string{
		"incidentio": h.incidentIOBody("public_alert.alert_created_v1", hostedAlert("FORGED-I", "firing", "east")),
		"pagerduty":  h.pagerDutyBody("forged-p", "FORGED-P"),
	}
	signed := func(receiver, body string, wrong bool) []string {
		if receiver == "incidentio" {
			return incidentIOHeaders("FORGED-I", body, wrong)
		}
		return pagerDutyHeaders(body, wrong)
	}
	before := contents(t, db)

	for name, headers := range map[string][]string{
		"API key":         {"Authorization", key[1]},
		"X-API-Key":       {"X-API-Key", rawKey},
		"session cookie":  {"Cookie", "__Host-sartor_session=" + rawKey, "Origin", "https://evil.example.com", "Sec-Fetch-Site", "cross-site"},
		"token in cookie": {"Cookie", "secret=" + hostedSecret},
	} {
		for receiver, body := range bodies {
			for _, query := range []string{"", "?api_key=" + rawKey} {
				rec := h.postRaw(receiver, body, query, headers...)
				h.problemOf(rec, name+" "+receiver, http.StatusUnauthorized, auth.CodeForbidden)
			}
		}
	}

	// A wrong signature is refused before the body is parsed: what isn't JSON
	// gets a 401, and the same body signed rightly gets a 400.
	for receiver, body := range bodies {
		rec := h.postRaw(receiver, body, "", signed(receiver, body, true)...)
		h.problemOf(rec, receiver+" wrong signature", http.StatusUnauthorized, auth.CodeForbidden)
		rec = h.postRaw(receiver, "not JSON", "", signed(receiver, "not JSON", true)...)
		h.problemOf(rec, receiver+" wrong signature, not JSON", http.StatusUnauthorized, auth.CodeForbidden)
		rec = h.postRaw(receiver, "not JSON", "", signed(receiver, "not JSON", false)...)
		h.problemOf(rec, receiver+" signed, not JSON", http.StatusBadRequest, auth.CodeInvalidParameter)
	}

	large := strings.Repeat("x", maxDelivery+1)
	for receiver := range bodies {
		rec := h.postRaw(receiver, large, "", signed(receiver, large, true)...)
		h.problemOf(rec, receiver+" huge", http.StatusRequestEntityTooLarge, auth.CodeRequestTooLarge)
	}
	assert.Equal(t, before, contents(t, db), "nothing of it was stored")

	// Up to that size, they are accepted.
	for receiver, body := range bodies {
		body += strings.Repeat(" ", maxDelivery-len(body))
		assert.Equal(t, http.StatusAccepted, h.postRaw(receiver, body, "", signed(receiver, body, false)...).Code, receiver)
	}
	assert.NotEqual(t, before["alerts"], contents(t, db)["alerts"])
	assert.NotEqual(t, before["incidents"], contents(t, db)["incidents"])
}

// The settings of a receiver say which cluster a signal is from. Without them, a
// limited key sees no signals.
func TestHosted_TurnedOff(t *testing.T) {
	db := databasetest.New(t)
	h := hostedTester(t, db)
	_, err := db.Exec(t.Context(), "INSERT INTO clusters (name) VALUES ('east')")
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), `INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component)
		SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters`)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, h.incidentIO("A1", "public_alert.alert_created_v1", hostedAlert("A1", "firing", "east")).Code)
	require.Equal(t, http.StatusAccepted, h.pagerDuty("p1", "P1").Code)

	all := newKey(t, db, access.Viewer)
	limited := map[string][]string{
		"cluster":   keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{"east"}}),
		"namespace": keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{"east"}, Namespaces: []string{"shop"}}),
	}
	signals := func(h hosted, name string, want int, key []string) {
		t.Helper()
		var list AlertList
		h.get("/alerts", &list, key...)
		require.Len(t, list.Items, 1, name)
		assert.Equal(t, want, list.Items[0].SignalCount, name)
		var detail AlertDetail
		h.get("/alerts/"+list.Items[0].ID, &detail, key...)
		assert.Equal(t, want, detail.SignalCount, name)
		assert.Len(t, detail.Signals, want, name)
	}
	for name, key := range limited {
		signals(h, name, 1, key)
	}

	for receiver, secret := range map[string]string{"incidentio": "SARTOR_INCIDENTIO_SIGNING_SECRET", "pagerduty": "SARTOR_PAGERDUTY_SIGNING_SECRET"} {
		// PagerDuty has no alerts yet, but the rule is the same for all receivers.
		_, err := db.Exec(t.Context(), "UPDATE alerts SET receiver = $1", receiver)
		require.NoError(t, err)
		off := hostedTester(t, db, secret)
		for name, key := range limited {
			signals(off, receiver+" "+name, 0, key)
			off.problem("/incidents", http.StatusForbidden, auth.CodeForbidden, key...)
		}
		signals(off, receiver+" all", 1, all)
		var incidents IncidentList
		off.get("/incidents", &incidents, all...)
		assert.Equal(t, 1, incidents.Total, receiver)
	}
}

// With only an API key there is no address for webhooks, and the API says what is set.
func TestHosted_Polling(t *testing.T) {
	db := databasetest.New(t)
	settings := map[string]string{"SARTOR_INCIDENTIO_API_KEY": "invented-api-key"}
	set := integration.Load([]integration.Provider{incidentio.Provider}, func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, integration.Deps{})
	h := hosted{newTester(t, Options{
		Database: db, Integrations: checks.New(set, db, logr.Discard()),
		Alerts: alerts.New(alerts.Options{DB: db, Integrations: set, Log: logr.Discard()}),
	})}
	assert.Equal(t, http.StatusNotFound, h.incidentIO("m1", "public_incident.incident_created_v2", map[string]any{"id": "1"}).Code)
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error { return checks.Polled(t.Context(), tx, "incidentio", "", nil) }))
	i := h.integration("incidentio", keyFor(t, db, apikey.Key{Role: access.Viewer})...)
	assert.Equal(t, IntegrationConnected, i.State)
	assert.NotNil(t, i.LastPollAt)
	assert.Nil(t, i.LastSignalAt)
	alternatives := map[string]bool{}
	for _, s := range i.Settings {
		if s.Alternative {
			alternatives[s.Name] = s.Set
		}
	}
	assert.Equal(t, map[string]bool{"SARTOR_INCIDENTIO_API_KEY": true, "SARTOR_INCIDENTIO_SIGNING_SECRET": false}, alternatives)
}
