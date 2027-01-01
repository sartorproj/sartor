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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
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
}
