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
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/integration/slack"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func TestAlertEvidence(t *testing.T) {
	db := databasetest.New(t)
	exec := func(sql string) {
		t.Helper()
		_, err := db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	exec("INSERT INTO clusters (name) VALUES ('east'), ('west'), ('hub')")
	c := alertTester(t, db, senderToken)
	c.deliver(delivery("a", "east", "firing"))
	exec("ALTER TABLE alert_signals DROP CONSTRAINT alert_signals_alert_id_fkey")
	exec("UPDATE alerts SET id = 'a', namespace = 'shop', api_group = 'apps', kind = 'Deployment', name = 'web', unmatched = '', cluster_id = (SELECT id FROM clusters WHERE name = 'east')")
	admin, east, west := newKey(t, db, access.Admin), newKey(t, db, access.Viewer, "east"), newKey(t, db, access.Viewer, "west")
	const path = "/alerts/a/evidence"

	var e AlertEvidence
	c.get(path, &e, admin...)
	assert.False(t, e.Complete)
	assert.Equal(t, EvidenceStatus("pending"), e.Changes.Status)
	assert.Equal(t, EvidenceNotSupported, e.Logs.Status, "the cluster has no agent")
	assert.Equal(t, AlertCauseConfidence("unknown"), e.Cause.Confidence)
	c.problem(path, http.StatusNotFound, auth.CodeNotFound, west...)
	c.problem("/alerts/b/evidence", http.StatusNotFound, auth.CodeNotFound, admin...)

	exec(`INSERT INTO alert_evidence (alert_id, kind, generation, status, message, data) VALUES
		('a', 'changes', 1, 'partial', 'Something is missing', '{"items": [{"ChangeID": "00000000-0000-0000-0000-000000000001", "Cluster": "east", "Kind": "spec", "Count": 1, "At": "2026-01-01T00:00:00Z",
			"Object": {"group": "apps", "kind": "Deployment", "namespace": "shop", "name": "web"}, "Fields": [{"path": "spec.replicas", "before": "1", "after": "2"}]}],
			"gaps": [{"Cluster": "east", "Reason": "bufferFull", "Dropped": 7}]}'),
		('a', 'usage', 1, 'ready', '', '{"from": "2026-01-01T00:00:00Z", "until": "2026-01-01T01:00:00Z", "containers": [{"container": "app", "restarts": 2, "lastOOMKill": "2026-01-01T00:30:00Z",
			"memory": [{"at": "2026-01-01T00:00:00Z", "value": 1073741824}, {"at": "2026-01-01T00:01:00Z"}]}]}'),
		('a', 'sizing', 1, 'ready', '', '{"containers": [{"container": "app", "Current": {"limits": {"memory": "256Mi"}}, "Recommended": {"limits": {"memory": "512Mi"}}}]}'),
		('a', 'sartorChanges', 1, 'ready', '', '{"items": [{"ID": "7", "Workload": {"Cluster": "east", "Namespace": "shop", "Name": "web"},
			"Record": {"prNumber": 7, "state": "open", "createdAt": "2026-01-01T00:00:00Z"}},
			{"ID": "chg_8", "Workload": {"Cluster": "east", "Namespace": "shop", "Name": "web"}, "Record": {"state": "merged", "createdAt": "2026-01-01T00:00:00Z", "applied": {"phase": "Watching"}}}],
			"applied": [{"at": "2026-01-01T00:20:00Z", "ChangeID": "chg_8", "Kind": "applied", "Reason": "Active", "Object": {"kind": "Deployment", "name": "web"},
				"Fields": [{"path": "spec.template.spec.containers[name=app].resources.limits.memory", "before": "512Mi", "after": "256Mi"}]}]}'),
		('a', 'promotions', 1, 'ready', '', '{"items": [{"Cluster": "hub", "Project": "shop", "Name": "web.1", "Stage": "web", "Phase": "Running", "CreatedAt": "2026-01-01T00:00:00Z",
			"workloads": [{"Cluster": "east", "Namespace": "shop", "Group": "apps", "Kind": "Deployment", "Name": "web"}, {"Cluster": "west", "Namespace": "shop", "Group": "apps", "Kind": "Deployment", "Name": "secret"}]}]}'),
		('a', 'newer', 1, 'ready', '', '{}')`)
	exec("UPDATE alerts SET opened_at = '2026-01-01T00:31:00Z'")
	e = AlertEvidence{}
	c.get(path, &e, admin...)
	assert.True(t, e.Complete)
	assert.Equal(t, "2026-01-01T00:31:00Z", e.StartsAt.Format(time.RFC3339), "the evidence is about when it was opened")
	assert.Equal(t, AlertCauseKind("outOfMemory"), *e.Cause.Kind)
	require.Len(t, e.Sizing.Containers, 1)
	assert.Equal(t, "512Mi", e.Sizing.Containers[0].Recommended.Limits.Memory.String())
	require.Len(t, e.SartorChanges.Items, 2)
	assert.Equal(t, ApplyWithAgent, e.SartorChanges.Items[1].ApplyWith)
	assert.Nil(t, e.SartorChanges.Items[1].Number)
	assert.Equal(t, "chg_8", *e.Cause.SartorChange)
	assert.Nil(t, e.Cause.Change)
	assert.Equal(t, 7, *e.SartorChanges.Items[0].Number)
	require.Len(t, e.Changes.Items, 1)
	require.Len(t, *e.Changes.Gaps, 1)
	require.Len(t, e.Usage.Containers, 1)
	memory := *e.Usage.Containers[0].Memory
	assert.InDelta(t, 1.0, *memory[0].Value, 0)
	assert.Nil(t, memory[1].Value)
	require.Len(t, e.Promotions.Items, 1)

	assert.EqualValues(t, 7, *(*e.Changes.Gaps)[0].Dropped)

	limited := AlertEvidence{}
	c.get(path, &limited, east...)
	assert.Empty(t, limited.Promotions.Items, "Kargo is in a cluster that this key can't see")
	assert.Equal(t, EvidenceStatus("partial"), limited.Promotions.Status)
	assert.Len(t, limited.Changes.Items, 1)
	assert.EqualValues(t, 7, *(*limited.Changes.Gaps)[0].Dropped)

	inNamespace := func(name string) []string {
		return keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{"east"}, Namespaces: []string{name}})
	}
	limited = AlertEvidence{}
	c.get(path, &limited, inNamespace("shop")...)
	assert.Len(t, limited.Changes.Items, 1)
	require.Len(t, *limited.Changes.Gaps, 1)
	assert.Nil(t, (*limited.Changes.Gaps)[0].Dropped, "how many are missing in the cluster is only for who sees all of it")
	hidden := c.problem(path, http.StatusNotFound, auth.CodeNotFound, inNamespace("bank")...)
	assert.Equal(t, hidden.Detail, c.problem("/alerts/b/evidence", http.StatusNotFound, auth.CodeNotFound, inNamespace("bank")...).Detail)
}

// routeTester has the chat Slack.
func routeTester(t *testing.T, db *database.DB) *tester {
	set := integration.Load([]integration.Provider{slack.Provider}, func(name string) (string, bool) {
		if name != "SARTOR_SLACK_BOT_TOKEN" {
			return "", false
		}
		return "xoxb-" + "invented-token", true
	}, integration.Deps{})
	return newTester(t, Options{Database: db, Integrations: checks.New(set, db, logr.Discard())})
}

// TestAlertRoutes_WhoChangedIt lets two people work on a route.
func TestAlertRoutes_WhoChangedIt(t *testing.T) {
	db := databasetest.New(t)
	c := routeTester(t, db)
	const path = "/alert-routes/payments"
	const body = `{"position": 10, "destinations": [{"integration": "slack", "channel": "C0123456789"}]}`
	ada, ben := keyFor(t, db, apikey.Key{Name: "Ada", Role: access.Admin}), keyFor(t, db, apikey.Key{Name: "Ben", Role: access.Admin})
	put := func(key []string, body string, status int, header ...string) (string, AlertRoute) {
		t.Helper()
		var r AlertRoute
		rec := c.sendBody(http.MethodPut, path, body, append(key[:2:2], header...)...)
		c.answer(http.MethodPut, path, rec, status, &r)
		return rec.Header().Get("ETag"), r
	}
	is := func(r AlertRoute, created, updated string) {
		t.Helper()
		assert.Equal(t, created, r.CreatedBy.Name)
		require.NotNil(t, r.UpdatedBy)
		assert.Equal(t, updated, r.UpdatedBy.Name)
	}
	revision, r := put(ada, body, http.StatusCreated)
	is(r, "Ada", "Ada")
	_, r = put(ben, body, http.StatusOK)
	is(r, "Ada", "Ada")
	_, r = put(ben, strings.Replace(body, "10", "20", 1), http.StatusOK, "If-Match", revision)
	is(r, "Ada", "Ben")
	r = AlertRoute{}
	c.get(path, &r, ada...)
	is(r, "Ada", "Ben")
	var list AlertRouteList
	c.get("/alert-routes", &list, ada...)
	require.Len(t, list.Items, 1)
	is(list.Items[0], "Ada", "Ben")

	_, err := db.Exec(t.Context(), "UPDATE alert_routes SET updated_by = NULL")
	require.NoError(t, err)
	r = AlertRoute{}
	c.get(path, &r, ada...)
	assert.Nil(t, r.UpdatedBy)
}

// TestAlertRoutes_NoKeys is for a server without any API keys, where everybody has the role admin.
func TestAlertRoutes_NoKeys(t *testing.T) {
	db := databasetest.New(t)
	c := routeTester(t, db)
	const path = "/alert-routes/payments"
	const body = `{"position": 10, "destinations": [{"integration": "slack", "channel": "C0123456789"}]}`
	refused := func() {
		t.Helper()
		for _, r := range [][3]string{
			{http.MethodPut, path, body}, {http.MethodDelete, path, ""}, {http.MethodPost, path + "/test", ""}, {http.MethodGet, "/messages", ""},
		} {
			c.problemOf(c.sendBody(r[0], r[1], r[2]), r[1], http.StatusUnauthorized, auth.CodeKeyRequired)
		}
	}
	refused()
	var list AlertRouteList
	c.get("/alert-routes", &list)
	assert.Empty(t, list.Items)
	exec(t, db, `INSERT INTO alerts (id, receiver, group_key, state, severity, title, opened_at, last_seen_at)
		VALUES ('a', 'r', sha256('a'), 'firing', 'critical', 't', now(), now())`)
	var e AlertEvidence
	c.get("/alerts/a/evidence", &e)
	c.problem("/alerts/a/logs", http.StatusUnauthorized, auth.CodeKeyRequired)

	admin := newKey(t, db, access.Admin)
	require.Equal(t, http.StatusCreated, c.sendBody(http.MethodPut, path, body, admin...).Code)
	refused()
	c.get("/alert-routes", &list, admin...)
	assert.Len(t, list.Items, 1)
}

func TestAlertRoutes(t *testing.T) {
	db := databasetest.New(t)
	_, err := db.Exec(t.Context(), "INSERT INTO clusters (name) VALUES ('east')")
	require.NoError(t, err)
	c := routeTester(t, db)
	admin := newKey(t, db, access.Admin)
	const path = "/alert-routes/payments"
	const body = `{"position": 10, "match": {"namespaces": ["shop"], "severities": ["critical"]}, "destinations": [{"integration": "slack", "channel": "C0123456789"}]}`
	put := func(body string, header ...string) (int, string, AlertRoute) {
		t.Helper()
		rec := c.sendBody(http.MethodPut, path, body, append(admin[:2:2], header...)...)
		var r AlertRoute
		if rec.Code < 300 {
			c.answer(http.MethodPut, path, rec, rec.Code, &r)
		}
		return rec.Code, rec.Header().Get("ETag"), r
	}
	status, first, r := put(body, "If-None-Match", "*")
	require.Equal(t, http.StatusCreated, status)
	assert.Equal(t, []string{"shop"}, *r.Match.Namespaces)
	status, same, _ := put(body)
	assert.Equal(t, http.StatusOK, status, "the same again changes nothing")
	assert.Equal(t, first, same)

	other := strings.Replace(body, "shop", "till", 1)
	status, _, _ = put(other)
	assert.Equal(t, http.StatusPreconditionRequired, status)
	status, _, _ = put(other, "If-None-Match", "*")
	assert.Equal(t, http.StatusPreconditionFailed, status)
	status, second, _ := put(other, "If-Match", first)
	assert.Equal(t, http.StatusOK, status)
	assert.NotEqual(t, first, second)
	status, _, _ = put(body, "If-Match", first)
	assert.Equal(t, http.StatusPreconditionFailed, status)

	for name, wrong := range map[string]string{
		"a channel by name": strings.Replace(body, "C0123456789", "#alerts", 1), "a chat that isn't set up": strings.Replace(body, "slack", "teams", 1),
		"no position": strings.Replace(body, "10", "0", 1), "a severity": strings.Replace(body, `"critical"`, `"bad"`, 1),
	} {
		status, _, _ = put(wrong, "If-Match", second)
		assert.Contains(t, []int{http.StatusBadRequest, http.StatusUnprocessableEntity}, status, name)
	}
	rec := c.sendBody(http.MethodPut, "/alert-routes/other", body, admin...)
	c.problemOf(rec, "/alert-routes/other", http.StatusConflict, auth.CodePositionTaken)

	var got AlertRoute
	c.get(path, &got, admin...)
	assert.Equal(t, []string{"till"}, *got.Match.Namespaces)
	var list AlertRouteList
	c.get("/alert-routes", &list, newKey(t, db, access.Viewer)...)
	assert.Len(t, list.Items, 1)

	// Routes tell of clusters and namespaces, so a key for some clusters sees none.
	c.problem("/alert-routes", http.StatusForbidden, auth.CodeForbidden, newKey(t, db, access.Admin, "east")...)
	for _, key := range [][]string{newKey(t, db, access.Viewer), newKey(t, db, access.Admin, "east")} {
		for _, r := range [][3]string{{http.MethodPut, path, body}, {http.MethodDelete, path, ""}, {http.MethodPost, path + "/test", ""}} {
			c.problemOf(c.sendBody(r[0], r[1], r[2], key...), r[1], http.StatusForbidden, auth.CodeForbidden)
		}
	}

	var sent MessageList
	c.answer(http.MethodPost, path+"/test", c.sendBody(http.MethodPost, path+"/test", "", admin...), http.StatusAccepted, &sent)
	require.Len(t, sent.Items, 1)
	assert.Equal(t, "C0123456789", *sent.Items[0].Destination)
	assert.Nil(t, sent.Items[0].Alert)
	c.problemOf(c.sendBody(http.MethodPost, "/alert-routes/none/test", "", admin...), "/alert-routes/none/test", http.StatusNotFound, auth.CodeNotFound)

	c.problemOf(c.sendBody(http.MethodDelete, path, "", append(admin[:2:2], "If-Match", first)...), path, http.StatusPreconditionFailed, auth.CodeRevisionMismatch)
	assert.Equal(t, http.StatusNoContent, c.sendBody(http.MethodDelete, path, "", append(admin[:2:2], "If-Match", second)...).Code)
	c.problem(path, http.StatusNotFound, auth.CodeNotFound, admin...)

	var actions []string
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error {
		var a string
		err := rows.Scan(&a)
		actions = append(actions, a)
		return err
	}, "SELECT action FROM audit_events WHERE action LIKE 'alertRoute.%' OR action LIKE 'alert_route.%' OR action LIKE '%route%' ORDER BY id"))
	assert.Len(t, actions, 3, "a change that changes nothing isn't one: %v", actions)
}

// TestAlertRoutes_Everything sets all that a route can have, and tells both of its chats.
func TestAlertRoutes_Everything(t *testing.T) {
	db := databasetest.New(t)
	c := routeTester(t, db)
	admin := newKey(t, db, access.Admin)
	const path = "/alert-routes/all"
	const body = `{"description": "All of it", "position": 1, "continue": true, "match": {"labels": {"team": "payments"}},
		"destinations": [{"integration": "slack", "channel": "C0123456789"}], "fallback": {"integration": "slack", "channel": "C9876543210"}}`
	var r AlertRoute
	c.answer(http.MethodPut, path, c.sendBody(http.MethodPut, path, body, admin...), http.StatusCreated, &r)
	assert.Equal(t, map[string]string{"team": "payments"}, *r.Match.Labels)
	assert.Equal(t, "C9876543210", *r.Fallback.Channel)
	assert.True(t, r.Continue)
	assert.Equal(t, "All of it", *r.Description)

	var sent MessageList
	c.answer(http.MethodPost, path+"/test", c.sendBody(http.MethodPost, path+"/test", "", admin...), http.StatusAccepted, &sent)
	require.Len(t, sent.Items, 2)
	assert.ElementsMatch(t, []string{"C0123456789", "C9876543210"}, []string{*sent.Items[0].Destination, *sent.Items[1].Destination})

	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		c.problemOf(c.sendBody(method, path, strings.Replace(body, "All", "Some", 1), append(admin[:2:2], "If-Match", `"x"`)...), path,
			http.StatusPreconditionFailed, auth.CodeRevisionMismatch)
	}
	rec := c.sendBody(http.MethodPut, path, body, append(admin[:2:2], "If-None-Match", "x")...)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body)
}

// TestAlertRoutes_Away has no database, or one that can't answer.
func TestAlertRoutes_Away(t *testing.T) {
	const path = "/alert-routes/payments"
	const body = `{"position": 10, "destinations": [{"integration": "slack", "channel": "C0123456789"}]}`
	requests := [][3]string{
		{http.MethodGet, "/alert-routes", ""}, {http.MethodGet, path, ""}, {http.MethodPut, path, body},
		{http.MethodPost, path + "/test", ""}, {http.MethodDelete, path, ""},
	}
	c := newTester(t, Options{})
	for _, r := range append(requests, [3]string{http.MethodGet, "/alerts/a/evidence", ""}) {
		rec := c.sendBody(r[0], r[1], r[2])
		assert.GreaterOrEqual(t, rec.Code, 400, r)
		assert.Contains(t, rec.Body.String(), "database", r)
	}

	db := databasetest.New(t)
	c = routeTester(t, db)
	admin := newKey(t, db, access.Admin)
	require.Equal(t, http.StatusCreated, c.sendBody(http.MethodPut, path, body, admin...).Code)
	exec(t, db, "ALTER TABLE alert_routes RENAME TO away")
	for _, r := range requests {
		assert.GreaterOrEqual(t, c.sendBody(r[0], r[1], r[2], admin...).Code, 500, r)
	}
	exec(t, db, "ALTER TABLE away RENAME TO alert_routes")
	exec(t, db, "ALTER TABLE alerts RENAME TO away")
	assert.GreaterOrEqual(t, c.send(http.MethodGet, "/alerts/a/evidence", admin...).Code, 500)
}

// The evidence of an alert is for those who see what it was about when it was collected.
func TestAlertEvidence_Moves(t *testing.T) {
	db := databasetest.New(t)
	exec(t, db, "INSERT INTO clusters (name) VALUES ('east')")
	c := alertTester(t, db, senderToken)
	body := delivery("a", "east", "firing")
	c.deliver(body)
	var list AlertList
	c.get("/alerts", &list, newKey(t, db, access.Admin)...)
	require.Len(t, list.Items, 1)
	path := "/alerts/" + list.Items[0].ID + "/evidence"
	in := func(namespace string) []string {
		return keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{"east"}, Namespaces: []string{namespace}})
	}
	shop, bank, admin := in("shop"), in("bank"), newKey(t, db, access.Admin)
	is := func(namespace string) {
		t.Helper()
		exec(t, db, "UPDATE alerts SET namespace = $1, api_group = 'apps', kind = 'Deployment', name = 'web', unmatched = ''", namespace)
	}
	save := func(message string) {
		t.Helper()
		exec(t, db, "INSERT INTO alert_evidence (alert_id, kind, generation, status, message, data) SELECT id, 'usage', generation, 'partial', $1, '{}' FROM alerts", message)
	}
	is("shop")
	save("It is about shop")
	read := func(key []string) string {
		t.Helper()
		var e AlertEvidence
		c.get(path, &e, key...)
		return value(e.Usage.Message, "")
	}
	assert.Equal(t, "It is about shop", read(shop))
	c.problem(path, http.StatusNotFound, auth.CodeNotFound, bank...)

	c.deliver(strings.Replace(body, `"namespace": "shop"`, `"namespace": "bank"`, 1))
	c.problem(path, http.StatusNotFound, auth.CodeNotFound, shop...)
	is("bank") // Its workload becomes known.
	for _, key := range [][]string{bank, admin} {
		assert.NotContains(t, read(key), "shop")
	}
	save("It is about bank")
	assert.Equal(t, "It is about bank", read(bank))
	c.problem(path, http.StatusNotFound, auth.CodeNotFound, shop...)
}
