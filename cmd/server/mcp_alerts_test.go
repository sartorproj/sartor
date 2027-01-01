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

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/alertmanager"
	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// TestMCP_Alerts asks for alerts and changes with keys for all clusters, for one and for a namespace.
func TestMCP_Alerts(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Hour)
	_, db, handler := newMCPFleet(t, analyzedWith(256, at), map[string]*autoscalingv1alpha1.Tailoring{
		"east": analyzedWith(512, at), "west": analyzedWith(512, at),
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := db.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	for i, a := range []struct{ id, cluster, namespace, severity string }{
		{"1", "east", "shop", "critical"}, {"2", "east", "bank", "warning"}, {"3", "west", "shop", "warning"},
	} {
		exec(`INSERT INTO alerts (id, receiver, group_key, cluster_id, namespace, api_group, kind, name,
				state, severity, title, opened_at, last_seen_at)
			SELECT $1, 'alertmanager', sha256($1::text::bytea), id, $3, 'apps', 'Deployment', 'web',
				'firing', $4, 'Title ' || $1, now() - $5::interval, now()
			FROM clusters WHERE name = $2`, a.id, a.cluster, a.namespace, a.severity, time.Duration(i+1)*time.Hour)
		exec(`INSERT INTO alert_signals (alert_id, fingerprint, state, severity, title, labels, starts_at, last_seen_at)
			VALUES ($1, 'x', 'firing', $2, 'x', '{"team": "payments"}', now(), now())`, a.id, a.severity)
		exec(`INSERT INTO cluster_changes (cluster_id, change_id, at, kind, object_group, object_kind,
				object_namespace, object_name, workload_group, workload_kind, workload_name, fields)
			SELECT cluster_id, gen_random_uuid(), now() - $3::interval, 'spec', 'apps', 'Deployment', $2,
				'web', 'apps', 'Deployment', 'web', '[{"path": "spec.replicas", "before": "1", "after": "2"}]'
			FROM agents JOIN clusters ON clusters.id = cluster_id WHERE name = $1`,
			a.cluster, a.namespace, time.Duration(i+1)*time.Minute)
	}
	exec(`INSERT INTO alert_evidence (alert_id, kind, generation, status, message, data)
		VALUES ('1', 'usage', 1, 'partial', 'No CPU',
		'{"containers": [{"container": "app", "oomKills": 2, "oomKillsAtLeast": true, "memory": [{"at": "2026-01-01T00:00:00Z", "value": 1048576},
			{"at": "2026-01-01T00:01:00Z", "value": 3145728}, {"at": "2026-01-01T00:02:00Z"}]}]}'),
		('1', 'changes', 1, 'ready', '', '{"items": [],
			"gaps": [{"Cluster": "east", "Reason": "bufferFull", "Dropped": 7, "Kinds": ["spec"]}]}'),
		('1', 'sartorChanges', 1, 'ready', '', ('{"items": [{"Record": {"prNumber": 7, "prUrl": "https://git.example.com/7",
			"state": "merged", "mergedAt": "2026-01-01T00:00:00Z", "rolledOutAt": "2026-01-01T00:05:00Z"}},
			{"ID": "chg_2", "Proposed": true, "Record": {"createdAt": "2026-01-01T00:10:00Z"}},
			{"ID": "chg_3", "Record": {"state": "merged", "applied": {"phase": "Watching", "message": "All pods have it"}}}],
			"applied": [' || (SELECT jsonb_build_object('at', opened_at - interval '1 minute', 'ChangeID', 'chg_3', 'Kind', 'applied', 'Reason', 'Active',
				'Object', '{"Kind": "Deployment", "Name": "web"}'::jsonb, 'Fields', '[{"path": "spec.template.spec.containers[name=app].resources.limits.cpu",
				"before": "2", "after": "1"}]'::jsonb)::text FROM alerts WHERE id = '1') || ']}')::jsonb),
		('1', 'promotions', 1, 'ready', '', '{"items": [{"Cluster": "west", "Project": "shop", "Stage": "prod",
			"Phase": "Succeeded", "Workloads": [{"Cluster": "east", "Namespace": "shop", "Name": "web"}]}]}')`)

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	as := func(clusters, namespaces []string) answers {
		t.Helper()
		token, _, err := apikey.NewStore(db).Create(t.Context(), apikey.Key{
			Name: "test", Role: access.Viewer, Clusters: clusters, Namespaces: namespaces,
			CreatedBy: actor.Actor{Kind: actor.System},
		}, time.Hour)
		require.NoError(t, err)
		session, err := connect(t, srv.URL+mcpPath, bearer(token))
		require.NoError(t, err)
		return answers{T: t, mcp: session}
	}
	all, east, shop := as(nil, nil), as([]string{"east"}, nil), as([]string{"east"}, []string{"shop"})
	ids := func(a answers, arguments map[string]any) (ids []string) {
		t.Helper()
		var list api.MCPAlerts
		require.NoError(t, json.Unmarshal([]byte(a.tool("list_alerts", arguments)), &list))
		for _, alert := range list.Alerts {
			ids = append(ids, alert.ID)
		}
		if arguments["limit"] == nil {
			assert.Len(t, ids, list.Total)
		}
		return ids
	}
	assert.Equal(t, []string{"1", "2", "3"}, ids(all, nil))
	assert.Equal(t, []string{"1", "2"}, ids(east, nil))
	assert.Equal(t, []string{"1"}, ids(shop, nil))
	assert.Equal(t, []string{"3"}, ids(all, map[string]any{"cluster": "west"}))
	assert.Equal(t, []string{"2"}, ids(all, map[string]any{"namespace": "bank", "workload": "web", "state": "firing"}))
	assert.Equal(t, []string{"1"}, ids(all, map[string]any{"severity": "critical"}))
	assert.Equal(t, []string{"1"}, ids(all, map[string]any{"limit": 1}))
	assert.Empty(t, ids(all, map[string]any{"state": "lost"}))
	exec("UPDATE alerts SET state = 'resolved', ended_at = now() - interval '2 hours' WHERE id = '3'")
	anHourAgo := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	assert.Equal(t, []string{"1", "2"}, ids(all, map[string]any{"since": anHourAgo}), "the other one was over before")
	all.refused("list_alerts", map[string]any{"since": "yesterday"}, "RFC 3339")

	var alert api.MCPAlertDetail
	get := func(a answers, id string) {
		t.Helper()
		alert = api.MCPAlertDetail{}
		require.NoError(t, json.Unmarshal([]byte(a.tool("get_alert", map[string]any{"id": id})), &alert))
	}
	get(all, "1")
	assert.Equal(t, "web", alert.Workload.Name)
	require.Len(t, alert.Signals, 1)
	assert.Equal(t, 1, alert.SignalCount)
	assert.Equal(t, "payments", alert.Signals[0].Labels["team"])
	assert.False(t, alert.Evidence.Complete)
	assert.Equal(t, "ready", alert.Evidence.Promotions.Status)
	require.Len(t, alert.Evidence.Promotions.Items, 1)
	assert.Equal(t, "prod", alert.Evidence.Promotions.Items[0].Stage)
	require.Len(t, alert.Evidence.SartorChanges.Items, 3)
	assert.Equal(t, api.MCPSartorChange{ID: "chg_2", State: "proposed"}, alert.Evidence.SartorChanges.Items[1])
	assert.Equal(t, api.MCPSartorChange{ID: "chg_3", WithoutGit: true, Message: "All pods have it", State: "merged"}, alert.Evidence.SartorChanges.Items[2])
	assert.Equal(t, "chg_3", alert.Cause.SartorChange)
	assert.Equal(t, 7, alert.Evidence.SartorChanges.Items[0].Number)
	assert.NotNil(t, alert.Evidence.SartorChanges.Items[0].MergedAt)
	require.Len(t, alert.Evidence.Usage.Containers, 1)
	usage := alert.Evidence.Usage.Containers[0]
	assert.InDelta(t, 3.0, *usage.MaxMemoryMiB, 0)
	assert.Nil(t, usage.MaxCPUCores, "it isn't known, which isn't 0")
	assert.EqualValues(t, 2, *usage.OOMKills)
	assert.True(t, usage.OOMKillsAtLeast)
	assert.EqualValues(t, 7, alert.Evidence.Changes.Gaps[0].Dropped)
	assert.Equal(t, []string{"spec"}, alert.Evidence.Changes.Gaps[0].Types)
	assert.Equal(t, alert.OpenedAt, *alert.Evidence.StartsAt)
	get(shop, "1")
	assert.Zero(t, alert.Evidence.Changes.Gaps[0].Dropped)
	assert.Empty(t, alert.Evidence.Promotions.Items, "Kargo runs in another cluster")
	exec("UPDATE alerts SET generation = 2 WHERE id = '1'")
	get(all, "1")
	assert.Equal(t, alert.Signals[0].StartsAt.UTC(), *alert.Evidence.StartsAt, "it fired again")
	assert.True(t, alert.Evidence.StartsAt.After(alert.OpenedAt))
	exec("UPDATE alerts SET generation = 1 WHERE id = '1'")
	for _, id := range []string{"2", "3", "nothing"} {
		shop.refused("get_alert", map[string]any{"id": id}, "there is no such alert, or this API key can't see it")
	}

	changes := func(a answers, arguments map[string]any) (list api.MCPChanges) {
		t.Helper()
		require.NoError(t, json.Unmarshal([]byte(a.tool("list_cluster_changes", arguments)), &list))
		return list
	}
	list := changes(all, nil)
	require.Len(t, list.Changes, 3)
	assert.False(t, list.More)
	assert.NotEmpty(t, list.Gaps, "nothing says that the clusters were recorded")
	assert.Equal(t, "spec.replicas", list.Changes[0].Fields[0].Path)
	assert.Equal(t, "web", list.Changes[0].Workload.Name)
	assert.Len(t, changes(east, nil).Changes, 2)
	list = changes(shop, nil)
	require.Len(t, list.Changes, 1)
	assert.Equal(t, "shop", list.Changes[0].Object.Namespace)
	for _, gap := range list.Gaps {
		assert.Equal(t, "east", gap.Cluster)
	}
	assert.True(t, changes(all, map[string]any{"limit": 2}).More)
	assert.Len(t, changes(all, map[string]any{"cluster": "west", "types": []string{"spec"}}).Changes, 1)
	assert.Empty(t, changes(all, map[string]any{"types": []string{"rollout"}}).Changes)
	assert.Empty(t, changes(all, map[string]any{"before": anHourAgo}).Changes)
	backwards := map[string]any{"since": "2026-01-02T00:00:00Z", "before": "2026-01-01T00:00:00Z"}
	all.refused("list_cluster_changes", backwards, "before")

	for _, tool := range []string{"list_alerts", "list_cluster_changes"} {
		for _, cluster := range []string{"west", "nothing"} {
			east.refused(tool, map[string]any{"cluster": cluster}, `this API key can't see the cluster "`+cluster+`"`)
		}
	}
	long := strings.Repeat("x", 10000)
	for tool, name := range map[string]string{"list_alerts": "namespace", "get_alert": "id", "list_cluster_changes": "workload"} {
		all.refused(tool, map[string]any{name: long}, name+" is longer than")
	}
	for _, name := range []string{"since", "before"} {
		all.refused("list_cluster_changes", map[string]any{name: "yesterday"}, name+" has to be a time in RFC 3339")
	}

	// A table that can't be read isn't the same as an empty one.
	for _, c := range []struct {
		table, tool string
		arguments   map[string]any
	}{
		{"alerts", "list_alerts", nil},
		{"alerts", "get_alert", map[string]any{"id": "1"}},
		{"alert_evidence", "get_alert", map[string]any{"id": "1"}},
		{"cluster_changes", "list_cluster_changes", nil},
		{"recorder_gaps", "list_cluster_changes", nil},
	} {
		exec("ALTER TABLE " + c.table + " RENAME TO away")
		assert.True(t, all.call(c.tool, c.arguments).IsError, c.table)
		exec("ALTER TABLE away RENAME TO " + c.table)
	}
}

func TestMCP_AlertsWithoutDatabase(t *testing.T) {
	a := answersOf(t, analyzedWith(256, time.Now()), handlerOptions{})
	for tool, arguments := range map[string]map[string]any{
		"list_alerts": nil, "get_alert": {"id": "1"}, "list_cluster_changes": nil,
	} {
		result := a.call(tool, arguments)
		require.True(t, result.IsError, tool)
		assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, "need a PostgreSQL database")
	}
}

func TestNamesOf(t *testing.T) {
	address, err := namesOf("local", "https://sartor.example.com/")
	require.NoError(t, err)
	assert.Equal(t, "https://sartor.example.com", address)
	_, err = namesOf("", "")
	require.ErrorContains(t, err, "--cluster-name")
	_, err = namesOf("local", "sartor")
	require.ErrorContains(t, err, "--public-url")
}

// The evidence of an alert is for those who see what it was about when it was collected.
func TestMCP_AlertMoves(t *testing.T) {
	_, db, handler := newMCPFleet(t, analyzedWith(256, time.Now()), map[string]*autoscalingv1alpha1.Tailoring{"east": analyzedWith(512, time.Now())})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	in := func(namespace string) answers {
		t.Helper()
		token, _, err := apikey.NewStore(db).Create(t.Context(), apikey.Key{
			Name: namespace, Role: access.Viewer, Clusters: []string{"east"}, Namespaces: []string{namespace}, CreatedBy: actor.Actor{Kind: actor.System},
		}, time.Hour)
		require.NoError(t, err)
		session, err := connect(t, srv.URL+mcpPath, bearer(token))
		require.NoError(t, err)
		return answers{T: t, mcp: session}
	}
	set := integration.Load([]integration.Provider{alertmanager.Provider}, func(name string) (string, bool) {
		if name != "SARTOR_ALERTMANAGER_TOKEN" {
			return "", false
		}
		return "invented-token-of-an-alertmanager", true
	}, integration.Deps{})
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	received := receivedAlerts(db, set, kinds)
	deliver := func(namespace string) {
		t.Helper()
		h := http.Header{"Authorization": {"Bearer invented-token-of-an-alertmanager"}}
		visit, err := received.Begin("alertmanager", "192.0.2.1:1234", h)
		require.NoError(t, err)
		defer visit.End()
		require.NoError(t, visit.Deliver(t.Context(), h, fmt.Appendf(nil, `{"version": "4", "groupKey": "g", "alerts": [{"status": "firing",
			"fingerprint": "f", "startsAt": %q, "labels": {"alertname": "x", "cluster": "east", "namespace": %q}}]}`,
			time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), namespace)))
	}
	is := func(namespace string) {
		t.Helper()
		_, err := db.Exec(t.Context(), `UPDATE alerts SET namespace = $1, api_group = 'apps', kind = 'Deployment',
			name = 'web', unmatched = ''`, namespace)
		require.NoError(t, err)
	}
	save := func(message string) {
		t.Helper()
		_, err := db.Exec(t.Context(), `INSERT INTO alert_evidence (alert_id, kind, generation, status, message, data)
			SELECT id, 'usage', generation, 'partial', $1, '{}' FROM alerts`, message)
		require.NoError(t, err)
	}
	shop, bank := in("shop"), in("bank")
	deliver("shop")
	is("shop")
	save("Of the shop")
	id := ""
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&id) }, "SELECT id FROM alerts"))
	one := map[string]any{"id": id}
	assert.Contains(t, shop.tool("get_alert", one), "Of the shop")
	bank.refused("get_alert", one, "no such alert")

	deliver("bank")
	shop.refused("get_alert", one, "no such alert")
	is("bank") // Its workload becomes known.
	assert.NotContains(t, bank.tool("get_alert", one), "Of the shop")
	save("Of the bank")
	assert.Contains(t, bank.tool("get_alert", one), "Of the bank")
	shop.refused("get_alert", one, "no such alert")
}
