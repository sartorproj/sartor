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
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/server/auth"
)

// contents returns what is in every table.
func contents(t *testing.T, db *database.DB) map[string]string {
	t.Helper()
	var tables []string
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error {
		var name string
		err := rows.Scan(&name)
		tables = append(tables, name)
		return err
	}, "SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'"))
	require.Contains(t, tables, "audit_events")
	all := map[string]string{}
	for _, table := range tables {
		require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error {
			var text string
			err := rows.Scan(&text)
			all[table] = text
			return err
		}, "SELECT coalesce(string_agg(r::text, E'\\n' ORDER BY r::text), '') FROM "+pgx.Identifier{table}.Sanitize()+" r"))
	}
	return all
}

// TestAttack_NoEvent has a database that can't store events. Whatever would change something
// then changes nothing, and works again afterwards. A new operation has to be added here.
func TestAttack_NoEvent(t *testing.T) {
	c, db := newHidingTester(t)
	admin := keyFor(t, db, apikey.Key{Role: access.Admin})
	const override = "/clusters/east/namespaces/shop/workloads/Deployment/web/override"
	rule := fmt.Sprintf(`{"role": "viewer", "subject": {"type": "apiKey", "id": %q}}`, idOf(keyFor(t, db, apikey.Key{Role: access.Viewer})))
	previews := map[string]bool{}
	tried := map[string]bool{}
	for _, step := range []struct{ method, path, body string }{
		{http.MethodPost, "/clusters", `{"name": "new"}`},
		{http.MethodPost, "/clusters/east/bootstrap-tokens", `{}`},
		{http.MethodPut, "/policies/new", `{"priority": 77}`},
		{http.MethodPut, "/policies/new", `{"priority": 78, "description": "changed"}`},
		{http.MethodPost, "/policies:preview", `{"name": "new", "policy": {"priority": 79}}`},
		{http.MethodDelete, "/policies/new", ""},
		{http.MethodPut, override, `{"paused": false, "reason": "x"}`},
		{http.MethodPost, override + ":preview", `{"override": {"paused": true}}`},
		{http.MethodDelete, override, ""},
		{http.MethodPut, override, `{"paused": true}`},
		{http.MethodPut, "/access-rules/new", rule},
		{http.MethodPut, "/access-rules/new", strings.Replace(rule, "viewer", "operator", 1)},
		{http.MethodDelete, "/access-rules/new", ""},
		{http.MethodPut, "/webhooks/new", `{"url": "https://example.com", "secret": "whsec_MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3"}`},
		{http.MethodPut, "/webhooks/new", `{"url": "https://example.org"}`},
		{http.MethodPost, "/webhooks/new/test", ""},
		{http.MethodDelete, "/webhooks/new", ""},
		{http.MethodPut, "/clusters/east/brake?namespace=shop", `{"level": "stop"}`},
		{http.MethodDelete, "/clusters/east/brake?namespace=shop&id={brake}", ""},
		{http.MethodPost, "/changes/chg_shop/undo", `{}`},
		{http.MethodGet, "/audit-events:export", ""},
	} {
		step.path = withBrake(t, db, step.path)
		name := step.method + " " + step.path
		op := c.operation(step.method, step.path)
		require.NotNil(t, op, name)
		tried[op.OperationID] = true
		preview := strings.HasPrefix(op.OperationID, "preview")
		header := admin
		if tag := c.send(http.MethodGet, step.path, admin...).Header().Get("ETag"); tag != "" && step.method != http.MethodPost {
			header = append(slices.Clone(admin), "If-Match", tag)
		}

		_, err := db.Exec(t.Context(), `CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
			CREATE TRIGGER refuse BEFORE INSERT ON audit_events FOR EACH STATEMENT EXECUTE FUNCTION refuse()`)
		require.NoError(t, err)
		before := contents(t, db)
		rec := c.sendBody(step.method, step.path, step.body, header...)
		if preview {
			previews[op.OperationID] = true
			assert.Equal(t, http.StatusOK, rec.Code, "%s: %s", name, rec.Body)
		} else {
			assert.Equal(t, http.StatusInternalServerError, rec.Code, "%s: %s", name, rec.Body)
			assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"), name)
		}
		assert.Equal(t, before, contents(t, db), name)
		_, err = db.Exec(t.Context(), "DROP TRIGGER refuse ON audit_events")
		require.NoError(t, err)

		rec = c.sendBody(step.method, step.path, step.body, header...)
		assert.Less(t, rec.Code, 300, "%s: %s", name, rec.Body)
		after := contents(t, db)
		assert.Equal(t, preview, before["audit_events"] == after["audit_events"], "%s has an event", name)
	}
	// It changes nothing that somebody has set.
	tried["testIntegration"] = true
	// This one needs the token of a receiver. TestAttack_NoEventOfAlerts has it.
	tried["receiveAlerts"] = true
	// Whoever makes one of these work moves it to the steps above.
	for _, step := range []struct{ operation, method, path, body string }{
		{"proposeAlertFix", http.MethodPost, "/alerts/shop-alert/fix", `{"version": "x"}`},
		{"putAlertRoute", http.MethodPut, "/alert-routes/new", `{"position": 7, "destinations": []}`},
		{"deleteAlertRoute", http.MethodDelete, "/alert-routes/new", ""},
		{"testAlertRoute", http.MethodPost, "/alert-routes/new/test", ""},
	} {
		tried[step.operation] = true
		rec := c.sendBody(step.method, step.path, step.body, admin...)
		assert.Equal(t, http.StatusNotImplemented, rec.Code, "%s works now, so it needs a step above", step.operation)
	}
	// TestAttack_SignIn_NoEvent in cmd/server has the first one and those for signing in, and
	// TestApprovals_NoEvent there those for approvals. Those of a pull request are tested in internal/fleet.
	elsewhere := map[string]bool{"endUserSessions": true, "approveChange": true, "rejectChange": true, "openPullRequest": true}
	for template, item := range c.spec.Paths.Map() {
		for method, op := range item.Operations() {
			assert.True(t, method == http.MethodGet || op.Tags[0] == "sign-in" || elsewhere[op.OperationID] || tried[op.OperationID],
				"%s %s isn't tested", method, template)
		}
	}
	assert.Len(t, previews, 2)
}

// TestAttack_NoEventOfAlerts is the same for the receivers. The service has to try again.
func TestAttack_NoEventOfAlerts(t *testing.T) {
	db := databasetest.New(t)
	c := alertTester(t, db, senderToken)
	for _, status := range []string{"firing", "resolved"} {
		refuse(t, db)
		before := contents(t, db)
		rec := c.sendBody(http.MethodPost, receiverPath, delivery("a", "east", status), "Authorization", "Bearer "+senderToken)
		assert.GreaterOrEqual(t, rec.Code, 500, rec.Body)
		assert.Equal(t, before, contents(t, db), status)
		_, err := db.Exec(t.Context(), "DROP TRIGGER refuse ON audit_events")
		require.NoError(t, err)

		c.deliver(delivery("a", "east", status))
		assert.NotEqual(t, before["audit_events"], contents(t, db)["audit_events"], status)
	}

	// Those of hosted services have a signature.
	h := hostedTester(t, db)
	for _, status := range []string{"firing", "resolved"} {
		refuse(t, db)
		before := contents(t, db)
		rec := h.incidentIO("hosted-"+status, "public_alert.alert_created_v1", hostedAlert("A1", status, "east"))
		assert.GreaterOrEqual(t, rec.Code, 500, rec.Body)
		assert.Equal(t, before, contents(t, db), status)
		_, err := db.Exec(t.Context(), "DROP TRIGGER refuse ON audit_events")
		require.NoError(t, err)

		rec = h.incidentIO("hosted-"+status, "public_alert.alert_created_v1", hostedAlert("A1", status, "east"))
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body)
		assert.NotEqual(t, before["audit_events"], contents(t, db)["audit_events"], status)
	}

	// Incidents have no events, so nothing is lost without them.
	before := contents(t, db)
	require.Equal(t, http.StatusAccepted, h.pagerDuty("p1", "P1").Code)
	after := contents(t, db)
	assert.NotEqual(t, before["incidents"], after["incidents"])
	assert.Equal(t, before["audit_events"], after["audit_events"])
}

// refuse makes the database refuse all audit events.
func refuse(t *testing.T, db *database.DB) {
	t.Helper()
	_, err := db.Exec(t.Context(), `CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
		CREATE TRIGGER refuse BEFORE INSERT ON audit_events FOR EACH STATEMENT EXECUTE FUNCTION refuse()`)
	require.NoError(t, err)
}

// TestAttack_PageTokens uses the page tokens of an admin with a limited key, and looks for
// hidden rows with filters and sort orders.
func TestAttack_PageTokens(t *testing.T) {
	c, db := newHidingTester(t)
	admin := keyFor(t, db, apikey.Key{Role: access.Admin})
	limited := keyFor(t, db, apikey.Key{Role: access.Admin, Clusters: []string{"east"}})
	reader := keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{"east"}, Namespaces: []string{"shop"}})
	type page struct {
		Items         []any
		Total         *int
		NextPageToken *string
	}
	tokens := 0
	for template, item := range c.spec.Paths.Map() {
		op := item.Get
		if op == nil || strings.Contains(template, "{") || template == "/users" || template == "/groups" || op.Parameters.GetByInAndName("query", "pageToken") == nil {
			continue
		}
		if c.send(http.MethodGet, template, admin...).Code == http.StatusNotImplemented {
			continue // It's tested as soon as it works.
		}
		sorts := []string{""}
		if p := op.Parameters.GetByInAndName("query", "sort"); p != nil {
			for _, value := range p.Schema.Value.Enum {
				sorts = append(sorts, "&order=asc&sort="+value.(string), "&order=desc&sort="+value.(string))
			}
		}
		for _, sort := range sorts {
			own := map[string][]any{}
			for name, key := range map[string][]string{"limited": limited, "reader": reader} {
				if rec := c.send(http.MethodGet, template+"?pageSize=200"+sort, key...); rec.Code == http.StatusOK {
					var all page
					c.get(template+"?pageSize=200"+sort, &all, key...)
					own[name] = all.Items
				} else {
					require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", template, rec.Body)
				}
			}
			for next := ""; ; {
				var one page
				c.get(template+"?pageSize=1"+sort+next, &one, admin...)
				if one.NextPageToken == nil {
					break
				}
				tokens++
				next = "&pageToken=" + url.QueryEscape(*one.NextPageToken)
				for name, items := range own {
					var got page
					key := map[string][]string{"limited": limited, "reader": reader}[name]
					c.get(template+"?pageSize=200"+sort+next, &got, key...)
					assert.LessOrEqual(t, len(got.Items), len(items), template)
					if template != "/audit-events" { // Those get more while this asks.
						assert.Subset(t, items, got.Items, "%s%s as %s", template, sort, name)
						if got.Total != nil {
							assert.Equal(t, len(items), *got.Total, "%s%s: the number of what it can see", template, sort)
						}
					}
				}
			}
		}
	}
	assert.Greater(t, tokens, 50)

	// Whatever is searched for that is hidden looks like something that isn't there.
	for _, template := range []string{
		"/workloads?search=%s", "/workloads?name=%s", "/workloads?namespace=%s", "/changes?name=%s", "/changes?namespace=%s", "/changes?tailoring=%s",
		"/overrides?name=%s", "/fit-profiles?namespace=%s", "/discovery/workloads?search=%s", "/discovery/workloads?namespace=%s", "/discovery/skipped?namespace=%s",
		"/analytics/savings?namespace=%s", "/analytics/top-gains?namespace=%s", "/analytics/fleet?namespace=%s", "/analytics/verified-savings?namespace=%s",
		"/policies?search=%s", "/clusters?search=%s", "/alerts?namespace=%s", "/alerts?name=%s",
		"/promotions?name=%s", "/promotions?namespace=%s", "/promotion-stages?name=%s", "/promotion-stages?namespace=%s",
	} {
		ask := func(what string) string {
			rec := c.send(http.MethodGet, fmt.Sprintf(template, what), reader...)
			return fmt.Sprint(rec.Code, strings.ReplaceAll(rec.Body.String(), what, "WHAT"))
		}
		assert.Equal(t, ask("zznothing"), ask(hidden), template)
	}
}

// TestAttack_Export has the log of an admin of one cluster.
func TestAttack_Export(t *testing.T) {
	c, db := newHidingTester(t)
	limited := keyFor(t, db, apikey.Key{Role: access.Admin, Clusters: []string{"east"}})
	for _, query := range []string{"", "?format=csv", "?object=" + hidden, "?actor=test", "?result=succeeded", "?namespace=" + hidden + "x"} {
		rec := c.send(http.MethodGet, "/audit-events:export"+query, limited...)
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", query, rec.Body)
		body := rec.Body.String()
		assert.NotContains(t, body, hidden+"-cluster", query)
		assert.NotContains(t, body, "api_key", query)
		assert.NotContains(t, body, "webhook.", query)
	}
	c.problem("/audit-events:export?cluster="+hidden+"-cluster", http.StatusForbidden, auth.CodeForbidden, limited...)
}

// TestAttack_SameName has the namespace shop in two clusters, and a cluster that is removed and
// comes back with the same name.
func TestAttack_SameName(t *testing.T) {
	fleets := newFleetTester(t)
	db := fleets.db
	c := newTesterFor(t, Options{Database: db, Agents: clusters.NewStore(db), Fleet: fleets.fleet}, fleets.k8s)
	one, two := analyzed("", "shop", "web", "250m"), analyzed("", "shop", "other", "250m")
	fleettest.NewCluster(t, db, "east", one, deployment("shop", "web")).Results(t, one)
	fleettest.NewCluster(t, db, "west", two, deployment("shop", "other")).Results(t, two)
	key := keyFor(t, db, apikey.Key{Role: access.Operator, Clusters: []string{"east"}, Namespaces: []string{"shop"}})
	names := func() (list []string) {
		t.Helper()
		var workloads WorkloadList
		c.get("/workloads", &workloads, key...)
		for _, w := range workloads.Items {
			list = append(list, w.Cluster+"/"+w.Name)
		}
		return list
	}
	assert.Equal(t, []string{"east/web"}, names())
	const at = "/clusters/%s/namespaces/shop/workloads/Deployment/%s/override"
	put := func(cluster, name string) int {
		return c.sendBody(http.MethodPut, fmt.Sprintf(at, cluster, name), `{"paused": true}`, key...).Code
	}
	assert.Equal(t, http.StatusForbidden, put("west", "other"))
	assert.Equal(t, http.StatusCreated, put("east", "web"))

	by := actor.Actor{Kind: actor.System, Name: "test"}
	require.NoError(t, clusters.NewStore(db).Remove(t.Context(), "east", by))
	assert.Empty(t, names())
	three := analyzed("", "bank", "secret", "250m")
	fleettest.NewCluster(t, db, "east", three, deployment("bank", "secret")).Results(t, three)
	assert.Empty(t, names(), "only the name of the namespace counts, which this one doesn't have")
	other := keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{"east"}, Namespaces: []string{"bank"}})
	// Rights and overrides go by names, so both are for the new one as well, each in its namespace.
	var list OverrideList
	c.get("/overrides", &list, other...)
	assert.Empty(t, list.Items)
	c.get("/overrides", &list, key...)
	assert.Len(t, list.Items, 1)
}

// TestAttack_CachedCharts has an admin ask first, so that everything that is kept in memory is
// from a request that may see all.
func TestAttack_CachedCharts(t *testing.T) {
	c, db := newHidingTester(t)
	admin := keyFor(t, db, apikey.Key{Role: access.Admin})
	key := keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{"east"}, Namespaces: []string{"shop"}})
	paths := []string{
		"/analytics/fleet", "/analytics/fleet?window=720h", "/analytics/savings", "/analytics/top-gains", "/analytics/verified-savings", "/workloads", "/discovery",
		"/discovery/workloads", "/clusters", "/changes",
	}
	first := map[string]string{}
	for _, path := range paths {
		first[path] = c.send(http.MethodGet, path, key...).Body.String()
	}
	c.handler.listAge = time.Hour
	for range 2 {
		for _, path := range paths {
			all := c.send(http.MethodGet, path, admin...).Body.String()
			assert.NotContains(t, first[path], hidden, path)
			assert.NotEqual(t, all, first[path], path)
			c.problem("/costs", http.StatusForbidden, auth.CodeForbidden, key...)
			rec := c.send(http.MethodGet, path, key...)
			assert.NotContains(t, rec.Body.String(), hidden, path)
			assert.NotRegexp(t, hiddenNumber, rec.Body.String(), path)
		}
	}
}
