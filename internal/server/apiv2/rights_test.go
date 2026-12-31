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
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/visible"
)

// addAlertsAndChanges adds what integrations and agents store to the clusters of
// newHidingTester. Only the first row of each table is for a key for the namespace shop.
func addAlertsAndChanges(t *testing.T, db *database.DB) {
	t.Helper()
	const east, remote = "(SELECT id FROM clusters WHERE name = 'east')", "(SELECT id FROM clusters WHERE name = 'zzhidden-cluster')"
	for _, sql := range []string{
		`INSERT INTO alerts (id, receiver, group_key, cluster_id, namespace, api_group, kind, name, state, severity, title, opened_at, last_seen_at) VALUES
			('shop-alert', 'example', sha256('1'), ` + east + `, 'shop', 'apps', 'Deployment', 'web', 'firing', 'critical', 'web is slow', now(), now()),
			('zzhidden-alert', 'example', sha256('2'), ` + east + `, 'zzhidden', 'apps', 'Deployment', 'zzhidden-web', 'firing', 'critical', 'zzhidden', now(), now()),
			('zzhidden-cluster-wide', 'example', sha256('3'), ` + east + `, '', '', '', '', 'firing', 'critical', 'zzhidden', now(), now()),
			('zzhidden-remote', 'example', sha256('4'), ` + remote + `, 'shop', 'apps', 'Deployment', 'zzhidden-web', 'firing', 'critical', 'zzhidden', now(), now()),
			('zzhidden-nowhere', 'example', sha256('5'), NULL, '', '', '', '', 'firing', 'critical', 'zzhidden', now(), now())`,
		`INSERT INTO alert_signals (alert_id, fingerprint, state, severity, title, last_seen_at) SELECT id, id, state, severity, title, now() FROM alerts`,
		`INSERT INTO alert_evidence (alert_id, kind, generation, status, message) SELECT id, 'changes', 1, 'failed', title FROM alerts`,
		`INSERT INTO alert_logs (alert_id, pod, container, previous, generation, source, sealed, line_count, truncated, redacted, expires_at)
			SELECT id, title, 'app', false, 1, 'agent', 'x', 31337, false, 0, now() + interval '1 day' FROM alerts WHERE id <> 'shop-alert'`,
		`INSERT INTO messages (key, alert_id, integration, content, error) SELECT id, id, 'example', '{}', 'zzhidden' FROM alerts`,
		`INSERT INTO incidents (id, receiver, external_id, state, severity, title, started_at, last_seen_at) VALUES ('zzhidden', 'example', 'zzhidden', 'firing', 'critical', 'zzhidden', now(), now())`,
		`INSERT INTO alert_routes (name, position, settings, enabled, created_by) VALUES ('zzhidden', 1, '{"match": {"clusters": ["zzhidden-cluster"]}}', true, '{}')`,
		`INSERT INTO cluster_changes (cluster_id, change_id, at, kind, object_group, object_kind, object_namespace, object_name, workload_group, workload_kind, workload_name) VALUES
			(` + east + `, gen_random_uuid(), now(), 'rollout', 'apps', 'Deployment', 'shop', 'web', 'apps', 'Deployment', 'web'),
			(` + east + `, gen_random_uuid(), now(), 'rollout', 'apps', 'Deployment', 'zzhidden', 'zzhidden-web', 'apps', 'Deployment', 'zzhidden-web'),
			(` + east + `, gen_random_uuid(), now(), 'node', '', 'Node', '', 'zzhidden-node', '', '', ''),
			(` + remote + `, gen_random_uuid(), now(), 'rollout', 'apps', 'Deployment', 'shop', 'zzhidden-web', 'apps', 'Deployment', 'zzhidden-web')`,
		`INSERT INTO recorders (cluster_id, recording_since) VALUES (` + east + `, now()), (` + remote + `, now())`,
		`INSERT INTO recorder_gaps (cluster_id, from_at, reason, dropped) VALUES (` + east + `, now(), 'bufferFull', 31337), (` + remote + `, now(), 'zzhidden', 31337)`,
	} {
		_, err := db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
}

// Rows are read with the scope of the caller, so that totals can't tell more than lists.
func TestScopeOfTables(t *testing.T) {
	_, db := newHidingTester(t)
	read := func(scope visible.Scope, columns, from, cluster, namespace string) []string {
		t.Helper()
		var arguments []any
		where := scope.SQL(cluster, namespace, func(v any) string {
			arguments = append(arguments, v)
			return "$" + strconv.Itoa(len(arguments))
		})
		out := []string{}
		require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error {
			var s string
			err := rows.Scan(&s)
			out = append(out, s)
			return err
		}, "SELECT "+columns+" FROM "+from+" WHERE "+where, arguments...))
		return out
	}
	shop := access.In(access.Place{Clusters: []string{"east"}, Namespaces: []string{"shop"}})
	for name, test := range map[string]struct {
		scope                 visible.Scope
		alerts, changes, gaps []string
	}{
		"nowhere":       {visible.Scope{}, []string{}, []string{}, []string{}},
		"one namespace": {shop, []string{"shop-alert"}, []string{"web"}, []string{"bufferFull"}},
		"any namespace": {
			access.In(access.Place{Clusters: []string{"east"}, Namespaces: []string{"*"}}),
			[]string{"shop-alert", hidden + "-alert"}, []string{"web", hidden + "-web"}, []string{"bufferFull"},
		},
		"one cluster": {
			visible.Exactly([]string{"east"}),
			[]string{"shop-alert", hidden + "-alert", hidden + "-cluster-wide"}, []string{"web", hidden + "-web", hidden + "-node"}, []string{"bufferFull"},
		},
		"any cluster": {
			access.In(access.Place{Clusters: []string{"*"}}),
			[]string{"shop-alert", hidden + "-alert", hidden + "-cluster-wide", hidden + "-remote"},
			[]string{"web", hidden + "-web", hidden + "-node", hidden + "-web"}, []string{"bufferFull", hidden},
		},
		"everything": {
			visible.Everything(),
			[]string{"shop-alert", hidden + "-alert", hidden + "-cluster-wide", hidden + "-remote", hidden + "-nowhere"},
			[]string{"web", hidden + "-web", hidden + "-node", hidden + "-web"}, []string{"bufferFull", hidden},
		},
	} {
		const alerts, changes = "alerts a LEFT JOIN clusters c ON c.id = a.cluster_id", "cluster_changes h JOIN clusters c ON c.id = h.cluster_id"
		assert.ElementsMatch(t, test.alerts, read(test.scope, "a.id", alerts, "c.name", "a.namespace"), name)
		assert.Equal(t, []string{strconv.Itoa(len(test.alerts))}, read(test.scope, "count(*)::text", alerts, "c.name", "a.namespace"), name)
		assert.ElementsMatch(t, test.changes, read(test.scope, "h.object_name", changes, "c.name", "h.object_namespace"), name)
		// A gap is about all namespaces, so whoever sees some of the cluster has to know about it.
		var gaps []string
		known, err := clusters.NewStore(db).List(t.Context(), test.scope)
		require.NoError(t, err)
		for _, c := range known {
			gaps = append(gaps, read(visible.Exactly([]string{c.Name}), "g.reason", "recorder_gaps g JOIN clusters c ON c.id = g.cluster_id", "c.name", "''")...)
		}
		assert.ElementsMatch(t, test.gaps, gaps, name)
	}
}

// TestRightsForAlertsAndChanges asks each operation with keys of all kinds. Those that may use
// it get further, to the answer that it doesn't work yet.
func TestRightsForAlertsAndChanges(t *testing.T) {
	c, db := newHidingTester(t)
	keys := map[string][]string{}
	for role, of := range map[access.Role][]string{
		access.Viewer: {"namespace", "cluster", "all"}, access.Operator: {"namespace", "cluster", "all"}, access.Admin: {"cluster", "all"},
	} {
		for _, where := range of {
			k := apikey.Key{Role: role}
			if where != "all" {
				k.Clusters = []string{"east"}
			}
			if where == "namespace" {
				k.Namespaces = []string{"shop"}
			}
			keys[string(role)+" "+where] = keyFor(t, db, k)
		}
	}
	const (
		anybody  = "viewer namespace, viewer cluster, viewer all, operator namespace, operator cluster, operator all, admin cluster, admin all"
		logs     = "operator namespace, operator cluster, operator all, admin cluster, admin all"
		everyone = "viewer all, operator all, admin all"
		admin    = "admin all"
	)
	for _, test := range []struct{ method, path, body, allowed string }{
		{http.MethodGet, "/alerts", "", anybody},
		{http.MethodGet, "/alerts/shop-alert", "", anybody},
		{http.MethodGet, "/alerts/shop-alert/evidence", "", anybody},
		{http.MethodGet, "/alerts/shop-alert/logs", "", logs},
		{http.MethodPost, "/alerts/shop-alert/fix", `{"version": "x"}`, logs},
		{http.MethodGet, "/incidents", "", everyone},
		{http.MethodGet, "/incidents/a", "", everyone},
		{http.MethodGet, "/alert-routes", "", everyone},
		{http.MethodGet, "/alert-routes/a", "", everyone},
		{http.MethodPut, "/alert-routes/a", `{"position": 1, "destinations": []}`, admin},
		{http.MethodDelete, "/alert-routes/a", "", admin},
		{http.MethodPost, "/alert-routes/a/test", "", admin},
		{http.MethodGet, "/messages", "", admin},
		{http.MethodGet, "/cluster-changes", "", anybody},
		{http.MethodGet, "/promotions", "", anybody},
		{http.MethodGet, "/promotion-stages", "", anybody},
		{http.MethodGet, "/integrations", "", anybody},
		{http.MethodGet, "/integrations/prometheus", "", anybody},
		{http.MethodPost, "/integrations/prometheus/test", "", admin},
	} {
		allowed := strings.Split(test.allowed, ", ")
		for name, key := range keys {
			code := c.sendBody(test.method, test.path, test.body, key...).Code
			if assert.NotEqual(t, http.StatusUnauthorized, code); slices.Contains(allowed, name) {
				assert.NotEqual(t, http.StatusForbidden, code, "%s %s as %s", test.method, test.path, name)
			} else {
				assert.Equal(t, http.StatusForbidden, code, "%s %s as %s", test.method, test.path, name)
			}
		}
	}
	// A proxy that limits everybody to viewer also keeps the logs away.
	c.problem("/alerts/shop-alert/logs", http.StatusForbidden, auth.CodeForbidden, append(slices.Clone(keys["admin all"]), "X-Sartor-Max-Role", "viewer")...)
}
