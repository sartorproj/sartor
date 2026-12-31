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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/alertmanager"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	receiverPath = "/alert-receivers/alertmanager"
	senderToken  = "invented-token-of-an-alertmanager"
)

// alertTester returns a tester that receives alerts of an Alertmanager with this token.
func alertTester(t *testing.T, db *database.DB, token string, cluster ...string) *tester {
	t.Helper()
	set := integration.Load([]integration.Provider{alertmanager.Provider}, func(name string) (string, bool) {
		if name == "SARTOR_ALERTMANAGER_CLUSTER" && len(cluster) > 0 {
			return cluster[0], true
		}
		if name != "SARTOR_ALERTMANAGER_TOKEN" {
			return "", false
		}
		return token, true
	}, integration.Deps{})
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	return newTester(t, Options{
		Database: db, Integrations: checks.New(set, db, logr.Discard()),
		Alerts: alerts.New(alerts.Options{DB: db, Integrations: set, TargetKinds: kinds, Log: logr.Discard()}),
	})
}

func delivery(name, cluster, status string, ago ...time.Duration) string {
	started := time.Now().Add(-time.Minute)
	for _, d := range ago {
		started = time.Now().Add(-d)
	}
	return fmt.Sprintf(`{"version": "4", "groupKey": %[1]q, "alerts": [{"status": %[3]q, "fingerprint": %[1]q, "startsAt": %[4]q,
		"labels": {"alertname": %[1]q, "cluster": %[2]q, "namespace": "shop", "deployment": "web", "severity": "critical"}}]}`,
		name, cluster, status, started.UTC().Format(time.RFC3339))
}

func (t *tester) deliver(body string) {
	t.Helper()
	rec := t.sendBody(http.MethodPost, receiverPath, body, "Authorization", "Bearer "+senderToken)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Empty(t, rec.Body.String())
}

func TestAlertReceivers(t *testing.T) {
	db := databasetest.New(t)
	c := alertTester(t, db, senderToken)
	c.deliver(delivery("a", "east", "firing"))
	for _, r := range []struct {
		name, token, body string
		status            int
		code              string
	}{
		{"no token", "", delivery("b", "east", "firing"), http.StatusUnauthorized, auth.CodeForbidden},
		{"another token", "Bearer x", "not JSON", http.StatusUnauthorized, auth.CodeForbidden},
		{"another token and huge", "Bearer x", strings.Repeat("x", maxDelivery+1), http.StatusUnauthorized, auth.CodeForbidden},
		{"not JSON", "Bearer " + senderToken, "not JSON", http.StatusBadRequest, auth.CodeInvalidParameter},
		{"huge", "Bearer " + senderToken, strings.Repeat("x", maxDelivery+1), http.StatusRequestEntityTooLarge, auth.CodeRequestTooLarge},
	} {
		rec := c.sendBody(http.MethodPost, receiverPath, r.body, "Authorization", r.token)
		p := c.problemOf(rec, r.name, r.status, r.code)
		assert.NotContains(t, p.Detail, senderToken)
		assert.Equal(t, "close", rec.Header().Get("Connection"))
	}
	c.problemOf(c.sendBody(http.MethodPost, "/alert-receivers/other", "{}"), "other", http.StatusNotFound, auth.CodeNotFound)
	c.deliver(delivery("large", "east", "firing") + strings.Repeat(" ", maxBody))

	key, admin := newKey(t, db, access.Viewer), newKey(t, db, access.Admin)
	rawKey := strings.TrimPrefix(admin[1], "Bearer ")
	for name, h := range map[string][]string{
		"API key":         admin,
		"X-API-Key":       {"X-API-Key", rawKey},
		"session cookie":  {"Cookie", "__Host-sartor_session=" + rawKey, "Origin", "https://evil.example.com", "Sec-Fetch-Site", "cross-site"},
		"token in cookie": {"Cookie", "a=" + senderToken},
	} {
		for _, query := range []string{"", "?api_key=" + rawKey} {
			b := &watchedBody{r: strings.NewReader(delivery("forged", "east", "firing"))}
			req := httptest.NewRequest(http.MethodPost, auth.PathV2+receiverPath+query, b)
			for i := 0; i < len(h); i += 2 {
				req.Header.Set(h[i], h[i+1])
			}
			rec := httptest.NewRecorder()
			c.ServeHTTP(rec, req)
			c.problemOf(rec, name, http.StatusUnauthorized, auth.CodeForbidden)
			assert.Zero(t, b.reads, "%s: nothing is read", name)
		}
	}
	var list AlertList
	c.get("/alerts", &list, key...)
	assert.Equal(t, 2, list.Total)
	i := c.integration("alertmanager", key...)
	assert.Equal(t, IntegrationConnected, i.State)
	assert.NotNil(t, i.LastSignalAt)
	assert.False(t, i.Testable)
}

func TestAlertReceivers_UnknownCluster(t *testing.T) {
	db := databasetest.New(t)
	c := alertTester(t, db, senderToken, "home")
	key := newKey(t, db, access.Viewer)
	c.deliver(delivery("a", "", "firing"))
	i := c.integration("alertmanager", key...)
	assert.Equal(t, IntegrationFailed, i.State)
	assert.Contains(t, *i.Message, "SARTOR_ALERTMANAGER_CLUSTER")
	assert.NotContains(t, *i.Message, "home", "settings have no values here")
	assert.NotNil(t, i.LastSignalAt)

	_, err := db.Exec(t.Context(), "INSERT INTO clusters (name) VALUES ('home')")
	require.NoError(t, err)
	assert.Equal(t, IntegrationConnected, c.integration("alertmanager", key...).State)
}

// Alertmanager only sends something again after an answer from 500 on.
func TestAlertReceivers_SendAgain(t *testing.T) {
	again := func(c *tester, body, code string) {
		t.Helper()
		rec := c.sendBody(http.MethodPost, receiverPath, body, "Authorization", "Bearer "+senderToken)
		c.problemOf(rec, receiverPath, http.StatusServiceUnavailable, code)
		assert.Equal(t, "10", rec.Header().Get("Retry-After"))
	}
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	db := databasetest.Connect(t, proxy.URL)
	again(alertTester(t, db, "short"), "{}", auth.CodeTimeout)

	c := alertTester(t, db, senderToken)
	r := httptest.NewRequest(http.MethodPost, auth.PathV2+receiverPath, brokenBody{})
	r.Header.Set("Authorization", "Bearer "+senderToken)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, r)
	c.problemOf(rec, "the connection broke", http.StatusServiceUnavailable, auth.CodeTimeout)

	proxy.Cut()
	again(c, delivery("a", "east", "firing"), auth.CodeDatabaseUnavailable)
}

type watchedBody struct {
	r     *strings.Reader
	reads int
}

func (w *watchedBody) Read(p []byte) (int, error) { w.reads++; return w.r.Read(p) }

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestAlertReceivers_NoDatabase(t *testing.T) {
	h := newHandler(Options{}).routes()
	for method, status := range map[string]int{http.MethodPost: http.StatusNotImplemented, http.MethodGet: http.StatusMethodNotAllowed} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, auth.PathReceivers+"a", nil))
		assert.Equal(t, status, rec.Code)
	}
	c := newTester(t, Options{})
	for _, path := range []string{"/alerts", "/alerts/a", "/incidents", "/incidents/a", "/alerts?state=firing&state=lost&severity=critical&since=2026-01-02T03:04:05Z&kind=Deployment&name=web"} {
		c.problem(path, http.StatusNotImplemented, auth.CodeDatabaseRequired)
	}
	c.problem("/alerts?state=on", http.StatusBadRequest, auth.CodeInvalidParameter)
}

func TestAlerts(t *testing.T) {
	db := databasetest.New(t)
	c := alertTester(t, db, senderToken)
	_, err := db.Exec(t.Context(), `WITH c AS (INSERT INTO clusters (name) VALUES ('east') RETURNING id)
		INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM c`)
	require.NoError(t, err)
	for i := range 3 {
		c.deliver(delivery(fmt.Sprint("n", i), "east", "firing", time.Duration(10-i)*time.Minute))
	}
	c.deliver(delivery("w", "west", "firing"))
	c.deliver(delivery("n0", "east", "resolved", 10*time.Minute))

	admin, east := newKey(t, db, access.Admin), newKey(t, db, access.Viewer, "east")
	titles := func(query string, key []string) (out []string) {
		t.Helper()
		var token string
		for {
			var list AlertList
			c.get("/alerts?pageSize=2"+query+token, &list, key...)
			for _, a := range list.Items {
				out = append(out, a.Title)
			}
			if list.NextPageToken == nil {
				return out
			}
			token = "&pageToken=" + *list.NextPageToken
		}
	}
	assert.Equal(t, []string{"w", "n2", "n1", "n0"}, titles("", admin))
	assert.Equal(t, []string{"n2", "n1", "n0"}, titles("", east))
	assert.Equal(t, []string{"n0"}, titles("&state=resolved", admin))
	assert.Equal(t, []string{"n2", "n1"}, titles("&state=firing&cluster=east&kind=Deployment&name=web&severity=critical", admin))
	assert.Empty(t, titles("&kind=StatefulSet", admin))
	in := func(namespace string) []string {
		return keyFor(t, db, apikey.Key{Role: access.Operator, Clusters: []string{"east"}, Namespaces: []string{namespace}})
	}
	shop, bank := in("shop"), in("bank")
	assert.Equal(t, []string{"n2", "n1", "n0"}, titles("", shop))
	assert.Empty(t, titles("", bank))
	var none AlertList
	c.get("/alerts", &none, bank...)
	assert.Zero(t, none.Total)
	c.problem("/alerts?cluster=west", http.StatusForbidden, auth.CodeForbidden, east...)
	c.problem("/alerts?pageToken=x", http.StatusBadRequest, auth.CodeInvalidPageToken, admin...)

	var list AlertList
	c.get("/alerts", &list, admin...)
	west, own := list.Items[0], list.Items[1]
	assert.Nil(t, west.Workload)
	assert.Contains(t, *west.Unmatched, `"west"`)
	assert.Nil(t, own.Unmatched)
	assert.Equal(t, WorkloadIdentity{Cluster: "east", Namespace: "shop", Group: "apps", Kind: "Deployment", Name: "web"}, *own.Workload)
	c.problem("/alerts/"+west.ID, http.StatusNotFound, auth.CodeNotFound, east...)
	missing := c.problem("/alerts/none", http.StatusNotFound, auth.CodeNotFound, bank...)
	assert.Equal(t, missing.Detail, c.problem("/alerts/"+own.ID, http.StatusNotFound, auth.CodeNotFound, bank...).Detail)
	c.problem("/alerts/none", http.StatusNotFound, auth.CodeNotFound, admin...)

	_, err = db.Exec(t.Context(), `INSERT INTO messages (key, alert_id, integration, destination, content, state, error)
		VALUES ('k', $1, 'chat', 'C1', '{}', 'failed', 'no permission')`, own.ID)
	require.NoError(t, err)
	var detail AlertDetail
	c.get("/alerts/"+own.ID, &detail, admin...)
	require.Len(t, detail.Signals, 1)
	assert.Equal(t, "web", detail.Signals[0].Labels["deployment"])
	assert.Equal(t, FixNotPossible, detail.ProposedFix.State)
	assert.Equal(t, "no permission", *detail.Messages[0].Error)
	c.get("/alerts/"+own.ID, &detail, east...)
	assert.Nil(t, detail.Messages[0].Error, "only for admins")
	c.get("/alerts/"+own.ID, &detail, newKey(t, db, access.Admin, "east")...)
	assert.Equal(t, "no permission", *detail.Messages[0].Error)

	var incidents IncidentList
	c.get("/incidents", &incidents, admin...)
	assert.Empty(t, incidents.Items)
	c.problem("/incidents/none", http.StatusNotFound, auth.CodeNotFound, admin...)
	for _, key := range [][]string{east, shop} {
		c.problem("/incidents", http.StatusForbidden, auth.CodeForbidden, key...)
		c.problem("/incidents/none", http.StatusForbidden, auth.CodeForbidden, key...)
	}
}

func TestIncidents(t *testing.T) {
	db := databasetest.New(t)
	c := alertTester(t, db, senderToken)
	_, err := db.Exec(t.Context(), `INSERT INTO incidents (id, receiver, external_id, state, severity, title, started_at, last_seen_at)
		SELECT 'i' || i, 'example', 'e' || i, CASE i WHEN 1 THEN 'resolved' ELSE 'firing' END, 'critical', 'n' || i, now() - i * interval '1 hour', now() FROM generate_series(1, 3) i`)
	require.NoError(t, err)
	key := newKey(t, db, access.Viewer)
	var list IncidentList
	c.get("/incidents?pageSize=2", &list, key...)
	require.Len(t, list.Items, 2)
	assert.Equal(t, 3, list.Total)
	assert.Equal(t, "i1", list.Items[0].ID)
	c.get("/incidents?pageSize=2&pageToken="+*list.NextPageToken, &list, key...)
	require.Len(t, list.Items, 1)
	assert.Equal(t, "i3", list.Items[0].ID)
	c.get("/incidents?state=resolved", &list, key...)
	assert.Equal(t, 1, list.Total)
	var one Incident
	c.get("/incidents/i2", &one, key...)
	assert.Equal(t, []string{"n2", "e2", "firing"}, []string{one.Title, *one.ExternalID, string(one.State)})
	for _, path := range []string{"/incidents?pageSize=0", "/incidents?pageToken=x", "/alerts?pageSize=0"} {
		assert.Equal(t, http.StatusBadRequest, c.send(http.MethodGet, path, key...).Code, path)
	}
}
