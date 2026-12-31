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

package database_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database/databasetest"
)

// What the tables for alerts promise to those who use them.
func TestIntegrationTables(t *testing.T) {
	db := databasetest.New(t)
	exec := func(query string, arguments ...any) error {
		_, err := db.Exec(t.Context(), query, arguments...)
		return err
	}
	require.NoError(t, exec("INSERT INTO clusters (name) VALUES ('a')"))
	cluster := count(t, db, "SELECT id FROM clusters")
	key := make([]byte, 32)
	const alert = `INSERT INTO alerts (id, receiver, group_key, cluster_id, state, severity, title, opened_at, ended_at, last_seen_at)
		VALUES ($1, 'r', $2, $3, $4, 'critical', 'x', now(), CASE WHEN $4 <> 'firing' THEN now() END, now())`
	require.NoError(t, exec(alert, "old", key, cluster, "resolved"))
	require.NoError(t, exec(alert, "a", key, cluster, "firing"))
	require.ErrorContains(t, exec(alert, "b", key, cluster, "firing"), "alerts_firing", "one of a group at a time")
	require.NoError(t, exec("INSERT INTO messages (key, alert_id, integration, content) VALUES ('k', 'a', 'slack', '{}')"))
	require.ErrorContains(t, exec("INSERT INTO messages (key, integration, content) VALUES ('k', 'slack', '{}')"), "messages_key_key")

	require.NoError(t, exec(`INSERT INTO alert_routes (name, position, settings, enabled, created_by)
		VALUES ('one', 1, '{}', true, '{}'), ('two', 2, '{}', true, '{}')`))
	require.NoError(t, exec("UPDATE alert_routes SET position = 3 - position"), "two can change places")
	require.ErrorContains(t, exec("UPDATE alert_routes SET position = 1"), "alert_routes_position")

	require.NoError(t, exec("INSERT INTO agents (cluster_id, created_by) VALUES ($1, '{}')", cluster))
	const change = `INSERT INTO cluster_changes (cluster_id, change_id, at, kind, object_group, object_kind, object_namespace, object_name)
		VALUES ($1, '018f0000-0000-7000-8000-000000000000', now(), 'rollout', 'apps', 'Deployment', 'n', 'web')`
	require.NoError(t, exec(change, cluster))
	require.Error(t, exec(change, cluster))
	require.NoError(t, exec(change+" ON CONFLICT DO NOTHING", cluster))

	require.NoError(t, exec("DELETE FROM clusters WHERE id = $1", cluster))
	for _, table := range []string{"alerts", "messages", "cluster_changes"} {
		assert.Zero(t, count(t, db, "SELECT count(*) FROM "+table), table)
	}
}
