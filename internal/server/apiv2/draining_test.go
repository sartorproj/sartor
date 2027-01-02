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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/auth"
)

// TestDraining_Answers compares the answers with the specification. What people can do is in cmd/server.
func TestDraining_Answers(t *testing.T) {
	rig := newFleetTester(t)
	rig.cluster("east", nil).Set(t, "capabilities = array_append(capabilities, 'drain/v1')")
	c := newTesterFor(t, Options{Agents: rig.handler.Agents, Fleet: rig.fleet, Database: rig.db}, rig.k8s)
	admin := keyFor(t, rig.db, apikey.Key{Role: access.Admin})
	var d ClusterDraining
	c.get("/clusters/east/draining", &d, admin...)
	assert.Equal(t, DrainMode("off"), d.Settings.Mode)
	assert.NotEmpty(t, d.Settings.ReadyTimeoutSeconds)
	assert.Empty(t, d.Last)

	exec := func(sql string) {
		_, err := rig.db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	exec(`INSERT INTO node_drains (id, cluster_id, node, state, plan, dry_run, sent_at, requested_by, stop_at, stop_by, stop_message, progress)
		SELECT 'd1', id, 'node-a', 'running', '{"node": "node-a", "nodeUid": "u", "collectedAt": "2026-01-01T00:00:00Z", "stay": [], "blockers": [],
			"evict": [{"namespace": "shop", "name": "example-1", "uid": "p", "fitsOn": "node-b"}]}', false, now(), '{"kind": "user", "name": "Ann"}',
			now(), '{"kind": "user", "name": "Bob"}', 'not now',
			'{"drain": "d1", "node": "node-a", "phase": "evicting", "startedAt": "2026-01-01T00:00:00Z", "cordonedAt": "2026-01-01T00:00:01Z",
			"updatedAt": "2026-01-01T00:00:02Z", "pods": [{"namespace": "shop", "name": "example-1", "state": "gone"}]}' FROM clusters WHERE name = 'east'`)
	c.get("/clusters/east/draining", &d, admin...)
	require.NotNil(t, d.Current)
	assert.Equal(t, "evicting", d.Current.Progress.Phase)
	assert.Equal(t, "gone", d.Current.Progress.Pods[0].State)
	assert.Equal(t, "Bob", d.Current.Stop.By.Name)
	var one NodeDrain
	c.get("/clusters/east/drains/d1", &one, admin...)
	assert.Equal(t, *d.Current, one)
	rig.fleet.WriteToGit = true
	c.problemOf(c.sendBody(http.MethodPut, "/clusters/east/draining", `{"mode": "on", "maxNodesPerDay": 3, "readyTimeoutSeconds": 300, "removalTimeoutSeconds": 1800, "allowSelfApproval": false}`, admin...),
		"/clusters/east/draining", http.StatusConflict, auth.CodeNoApprovals)
	c.problem("/clusters/east/drains/none", http.StatusNotFound, auth.CodeNotFound, admin...)
	c.problem("/clusters/nowhere/draining", http.StatusNotFound, auth.CodeNotFound, admin...)

	exec("UPDATE node_drains SET state = 'ended', ended_at = now(), result = 'rolledBack', reason = 'notReady', message = 'A pod did not get ready.'")
	c.get("/clusters/east/draining", &d, admin...)
	require.Len(t, d.Last, 1)
	assert.Equal(t, "rolledBack", *d.Last[0].Result)

	key := keyFor(t, rig.db, apikey.Key{Role: access.Operator, Namespaces: []string{"shop"}})
	for _, path := range []string{"/clusters/east/draining", "/clusters/east/drains/d1"} {
		c.problem(path, http.StatusForbidden, auth.CodeForbidden, key...)
	}
	newTester(t, Options{}).problem("/clusters/east/draining", http.StatusNotImplemented, auth.CodeAgentsRequired)
	recommends := newTesterFor(t, Options{Agents: rig.handler.Agents, Database: rig.db}, rig.k8s)
	recommends.problem("/clusters/east/draining", http.StatusNotImplemented, auth.CodeAgentsRequired, admin...)
	const fixes = "/clusters/east/blocker-fixes"
	recommends.problemOf(recommends.sendBody(http.MethodPost, fixes, `{"code": "doNotDisrupt", "object": {"kind": "Deployment", "namespace": "shop", "name": "example"}}`, admin...),
		fixes, http.StatusNotImplemented, auth.CodeAgentsRequired)
}

// TestDraining_DatabaseAway loses the database at every message. The answer is complete or says so, and
// what was asked for happens once.
func TestDraining_DatabaseAway(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	db := databasetest.Connect(t, proxy.URL)
	c := newHidingTesterOn(t, db)
	admin := keyFor(t, db, apikey.Key{Role: access.Admin})
	exec := func(sql string) {
		_, err := db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	const settings, nodes = "/clusters/east/draining", "/clusters/east/drains"
	assert.Equal(t, auth.CodeDrainingOff, c.problemOf(c.sendBody(http.MethodPost, nodes, `{"node": "node-a"}`, admin...), nodes, http.StatusConflict, auth.CodeDrainingOff).Code)
	exec("UPDATE agents SET capabilities = array_append(capabilities, 'drain/v1') WHERE cluster_id = (SELECT id FROM clusters WHERE name = 'east')")
	again := func(method, path, body string, ok int) {
		t.Run(method+" "+path, func(t *testing.T) {
			lost := 0
			for n := 1; n <= 40; n++ {
				proxy.CutAt(n)
				code := c.sendBody(method, path, body, admin...).Code
				proxy.Restore()
				if code != ok {
					assert.Equal(t, http.StatusServiceUnavailable, code)
					lost++
				}
			}
			assert.NotZero(t, lost)
			require.Eventually(t, func() bool { return c.sendBody(method, path, body, admin...).Code == ok }, 10*time.Second, 10*time.Millisecond)
		})
	}
	again(http.MethodPut, settings, `{"mode": "dryRun", "maxNodesPerDay": 3, "readyTimeoutSeconds": 300, "removalTimeoutSeconds": 1800, "allowSelfApproval": false}`, http.StatusOK)
	again(http.MethodPost, nodes, `{"node": "node-a"}`, http.StatusAccepted)
	exec(`INSERT INTO node_drains (id, cluster_id, node, state, plan, dry_run, sent_at)
		SELECT 'd1', id, 'node-a', 'running', '{"node": "node-a", "nodeUid": "u", "collectedAt": "2026-01-01T00:00:00Z", "stay": [], "blockers": [], "evict": []}', false, now() FROM clusters WHERE name = 'east'`)
	again(http.MethodGet, settings, "", http.StatusOK)
	again(http.MethodGet, nodes+"/d1", "", http.StatusOK)
	again(http.MethodPost, nodes+"/d1/stop", `{"message": "not now"}`, http.StatusOK)
	assert.Equal(t, 1, countOf(t, db, "audit_events WHERE action = 'drain.stop'"))
}
