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
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/accessrule"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// newMCPFleet starts a server in the cluster home that knows the Tailorings of others, and
// scans them. It returns how to connect with a new key for some clusters, or for all.
func newMCPFleet(t *testing.T, own *autoscalingv1alpha1.Tailoring, others map[string]*autoscalingv1alpha1.Tailoring) (
	as func(role access.Role, only ...string) (answers, string), db *database.DB, handler http.Handler,
) {
	t.Helper()
	db = databasetest.New(t)
	atelier := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(own, atelier).WithStatusSubresource(own).Build()
	scans := service.DiscoveryOptions{Interval: time.Hour}
	analyses := fleet.New(fleet.Options{
		DB: db, Clusters: clusters.NewStore(db), Agents: fleettest.NewAgents(), Kubernetes: kube,
		Own: store.Kubernetes{Client: kube}, Cluster: "home", Log: logr.Discard(), Discovery: &scans,
	})
	for _, name := range slices.Sorted(maps.Keys(others)) {
		fleettest.NewCluster(t, db, name, others[name]).Results(t, others[name])
	}
	h := api.NewHandler(kube)
	h.SetFleet(analyses)
	h.SetAlerts(db, receivedAlerts(db, nil, nil), "home")
	h.StartDiscovery(t.Context(), scans)
	keys := apikey.NewStore(db)
	handler = newHandler(h, handlerOptions{
		database: db, databaseKeys: keys, fleet: analyses, agents: clusters.NewStore(db),
		clusterName: "home", enableMCP: true, mcpWrites: &service.ApplyOptions{},
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return func(role access.Role, only ...string) (answers, string) {
		t.Helper()
		token, _, err := keys.Create(t.Context(), apikey.Key{
			Name: "test", Role: role, Clusters: only, CreatedBy: actor.Actor{Kind: actor.System},
		}, time.Hour)
		require.NoError(t, err)
		session, err := connect(t, srv.URL+mcpPath, bearer(token))
		require.NoError(t, err)
		return answers{T: t, mcp: session}, token
	}, db, handler
}

// TestMCP_NamespaceKey calls every tool with a key for one namespace.
func TestMCP_NamespaceKey(t *testing.T) {
	const hidden = "zzhidden"
	at := time.Now().UTC().Truncate(time.Hour)
	in := func(namespace string) *autoscalingv1alpha1.Tailoring {
		out := analyzedWith(512, at)
		out.Namespace = namespace
		return out
	}
	_, db, handler := newMCPFleet(t, in(hidden), map[string]*autoscalingv1alpha1.Tailoring{
		"east": in("shop"), hidden: in("shop"), "west": in(hidden),
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	token, _, err := apikey.NewStore(db).Create(t.Context(), apikey.Key{
		Name: "test", Role: access.Operator, Clusters: []string{"east", "west"}, Namespaces: []string{"shop"},
		CreatedBy: actor.Actor{Kind: actor.System},
	}, time.Hour)
	require.NoError(t, err)
	session, err := connect(t, srv.URL+mcpPath, bearer(token))
	require.NoError(t, err)
	a := answers{T: t, mcp: session}

	text := func(r *mcp.CallToolResult) string {
		content, err := json.Marshal(r)
		require.NoError(t, err)
		return string(content)
	}
	assert.Contains(t, a.tool("list_tailorings", nil), `"shop"`)
	assert.Contains(t, a.tool("get_tailoring", map[string]any{"namespace": "shop", "name": "web"}), `"cluster":"east"`)
	tools := listToolNames(t, session)
	assert.ElementsMatch(t, slices.Collect(maps.Keys(access.Tools)), tools)
	usage := usageIn("west")
	arguments := map[string]map[string]any{
		"get_tailoring":         {"namespace": "", "name": "web"},
		"get_workload_metrics":  usage,
		"apply_recommendations": {"namespace": ""},
	}
	for _, tool := range tools {
		if arguments[tool]["name"] == nil && tool != "get_workload_metrics" {
			assert.NotContains(t, text(a.call(tool, nil)), hidden, tool)
		}
		if arguments[tool] == nil {
			continue
		}
		ask := func(namespace string) string {
			arguments[tool]["namespace"] = namespace
			return strings.ReplaceAll(text(a.call(tool, arguments[tool])), namespace, "NAMESPACE")
		}
		assert.Equal(t, ask("zznothing"), ask(hidden), tool)
	}
	a.refused("get_gpu_report", nil, "all clusters")
	for _, cluster := range []string{"", "east", "west", hidden} {
		a.refused("get_consolidation_blockers", map[string]any{"cluster": cluster}, "whole clusters")
	}
}

// refused checks that a tool answers with an error that says why.
func (a answers) refused(tool string, arguments map[string]any, why string) {
	a.Helper()
	result := a.call(tool, arguments)
	require.True(a, result.IsError, tool)
	assert.Contains(a, result.Content[0].(*mcp.TextContent).Text, why)
}

func usageIn(cluster string) map[string]any {
	return map[string]any{
		"namespace": "apps", "workload": "web", "container": "app", "resource": "cpu", "cluster": cluster,
	}
}

// TestMCP_Fleet asks a server about several clusters, with keys for all and for some.
func TestMCP_Fleet(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Hour)
	as, _, handler := newMCPFleet(t, analyzedWith(256, at), map[string]*autoscalingv1alpha1.Tailoring{
		"east": analyzedWith(512, at), "west": analyzedWith(512, at),
	})
	seen := func(a answers) (names []string) {
		var list api.MCPTailoringList
		require.NoError(t, json.Unmarshal([]byte(a.tool("list_tailorings", nil)), &list))
		for _, item := range list.Tailorings {
			assert.Equal(t, item.Cluster, item.TargetCluster)
			names = append(names, item.Cluster)
		}
		var recommendations service.RecommendationList
		require.NoError(t, json.Unmarshal([]byte(a.tool("list_recommendations", nil)), &recommendations))
		assert.Len(t, recommendations.Recommendations, len(names))
		var savings service.SavingsReport
		require.NoError(t, json.Unmarshal([]byte(a.tool("get_savings_summary", nil)), &savings))
		return names
	}
	canApply := func(a answers) bool { return slices.Contains(listToolNames(t, a.mcp), applyTool) }
	web := func(cluster string) map[string]any {
		arguments := map[string]any{"namespace": "apps", "name": "web"}
		if cluster != "" {
			arguments["cluster"] = cluster
		}
		return arguments
	}
	everywhere, _ := as(access.Operator)
	assert.Equal(t, []string{"home", "east", "west"}, seen(everywhere))
	assert.True(t, canApply(everywhere))
	everywhere.refused("get_tailoring", web(""), "set cluster to one of home, east, west")
	everywhere.refused("get_tailoring", web("north"), "no Tailoring apps/web found")
	assert.Contains(t, everywhere.tool("get_tailoring", web("west")), `"cluster":"west"`)

	east, eastKey := as(access.Operator, "east")
	assert.Equal(t, []string{"east"}, seen(east))
	assert.True(t, canApply(east))
	assert.Contains(t, east.tool("get_tailoring", web("")), `"cluster":"east"`)
	east.refused("get_tailoring", web("west"), "no Tailoring apps/web found")
	for _, other := range []string{"", "home", "west", "north"} {
		east.refused("get_workload_metrics", usageIn(other), "can't be used for the cluster")
	}
	east.refused("get_workload_metrics", usageIn("east"), "the agent of the cluster is not connected")
	east.refused("get_gpu_report", nil, "needs an API key for all clusters")
	var plan service.ApplyResult
	home, _ := as(access.Operator, "home")
	require.NoError(t, json.Unmarshal([]byte(home.tool(applyTool, map[string]any{"workload": "web"})), &plan))
	assert.Equal(t, 1, plan.Matched, "those of other clusters don't match")

	viewer, _ := as(access.Viewer, "east")
	assert.Equal(t, []string{"east"}, seen(viewer))
	assert.False(t, canApply(viewer))

	request := httptest.NewRequest(http.MethodGet, "/api/v1/tailorings", nil)
	request.Header.Set("Authorization", "Bearer "+eastKey)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	assert.Equal(t, http.StatusForbidden, w.Code, "the API v1 knows no limited keys")
}

// TestMCP_Forecast has a forecast for one of two workloads.
func TestMCP_Forecast(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Hour)
	as, db, _ := newMCPFleet(t, analyzedWith(256, at), map[string]*autoscalingv1alpha1.Tailoring{
		"east": analyzedWith(512, at),
	})
	fleettest.Forecast(t, db, "east", "apps", "Deployment", "web")
	a, _ := as(access.Viewer)
	detail := func(cluster string) (out api.MCPTailoringDetail) {
		arguments := map[string]any{"namespace": "apps", "name": "web", "cluster": cluster}
		require.NoError(t, json.Unmarshal([]byte(a.tool("get_tailoring", arguments)), &out))
		return out
	}
	require.NotNil(t, detail("east").ScalingForecast)
	assert.Equal(t, forecast.StateReady, detail("east").ScalingForecast.State)
	assert.Nil(t, detail("home").ScalingForecast)
}

// TestMCP_FleetScope has a Tailoring in one cluster for a workload in another. Only the
// cluster of the workload counts for a limited key.
func TestMCP_FleetScope(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Hour)
	remote := analyzedWith(512, at)
	remote.Spec.Target.Cluster, remote.Status.ObservedTarget.Cluster = "west", "west"
	as, _, _ := newMCPFleet(t, analyzedWith(256, at), map[string]*autoscalingv1alpha1.Tailoring{
		"east": remote, "north": analyzedWith(512, at),
	})
	matched := func(a answers) int {
		t.Helper()
		var plan service.ApplyResult
		require.NoError(t, json.Unmarshal([]byte(a.tool(applyTool, map[string]any{"workload": "web"})), &plan))
		return plan.Matched
	}
	get := map[string]any{"namespace": "apps", "name": "web"}

	west, _ := as(access.Operator, "west")
	assert.Contains(t, west.tool("get_tailoring", get), `"cluster":"east"`)
	assert.Equal(t, 1, matched(west))
	east, _ := as(access.Operator, "east")
	east.refused("get_tailoring", get, "no Tailoring apps/web found")
	assert.Zero(t, matched(east), "it can't change a workload of another cluster through its own Tailoring")
	both, _ := as(access.Operator, "north", "west")
	assert.Equal(t, 2, matched(both))
	all, _ := as(access.Operator)
	assert.Equal(t, 3, matched(all))
	viewer, _ := as(access.Viewer, "west")
	result, err := viewer.mcp.CallTool(t.Context(), &mcp.CallToolParams{
		Name: applyTool, Arguments: map[string]any{"workload": "web"},
	})
	assert.True(t, err != nil || result.IsError, "a viewer can't, also when it knows the name of the tool")

	// What needs the metrics of the cluster of the server.
	home, _ := as(access.Viewer, "home")
	home.refused("get_workload_metrics", usageIn("west"), "can't be used for the cluster \"west\"")
	home.refused("get_workload_metrics", usageIn(""), "")
	all.refused("get_workload_metrics", usageIn("nowhere"), "")
}

func TestMCP_FleetGPUReport(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Hour)
	as, db, _ := newMCPFleet(t, analyzedWith(256, at), map[string]*autoscalingv1alpha1.Tailoring{
		"east": analyzedWith(512, at), "north": analyzedWith(512, at), "west": analyzedWith(512, at),
	})
	for _, sql := range []string{
		`INSERT INTO discovery_reports (cluster_id, report, generated_at)
			SELECT id, '{"metricsSource": "that of east"}', now() FROM clusters WHERE name = 'east'`,
		`INSERT INTO discovery_reports (cluster_id, error, failed_at)
			SELECT id, 'no usage', now() FROM clusters WHERE name = 'west'`,
	} {
		_, err := db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	in := func(cluster string) map[string]any { return map[string]any{"cluster": cluster} }
	all, _ := as(access.Viewer)
	assert.Contains(t, all.tool("get_gpu_report", in("east")), "that of east")
	all.refused("get_gpu_report", in("west"), "no usage")
	all.refused("get_gpu_report", in("north"), "no finished scan")
	assert.NotContains(t, all.call("get_gpu_report", in("home")).Content[0].(*mcp.TextContent).Text, "that of east")
	for _, cluster := range []string{"", "east", "home"} {
		east, _ := as(access.Admin, "east")
		east.refused("get_gpu_report", in(cluster), "needs an API key for all clusters")
	}
}

// TestMCP_ConsolidationBlockers has nodes in two clusters, and none of a third.
func TestMCP_ConsolidationBlockers(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Hour)
	as, db, handler := newMCPFleet(t, analyzedWith(256, at), nil)
	for i, name := range []string{"east", "north", "west"} {
		cluster := fleettest.NewCluster(t, db, name)
		if name != "north" {
			cluster.SendNodes(t, collecttest.KarpenterNodes(t, 4+i, 0, 1, 2), collecttest.NodesAt)
		}
	}
	server := fleet.New(fleet.Options{
		DB: db, Clusters: clusters.NewStore(db), Agents: fleettest.NewAgents(),
		Own:        store.Kubernetes{Client: fake.NewClientBuilder().WithScheme(scheme).Build()},
		Kubernetes: fake.NewClientBuilder().WithScheme(scheme).Build(), Cluster: "home", Log: logr.Discard(),
	})
	go server.Run(t.Context())
	const tool = "get_consolidation_blockers"
	ask := func(a answers, arguments map[string]any) []api.MCPClusterConsolidation {
		t.Helper()
		var out api.MCPConsolidation
		require.NoError(t, json.Unmarshal([]byte(a.tool(tool, arguments)), &out))
		return out.Clusters
	}
	all, _ := as(access.Viewer)
	var got []api.MCPClusterConsolidation
	require.Eventually(t, func() bool {
		got = ask(all, nil)
		require.Len(t, got, 3)
		return got[0].BlockerCount > 0 && got[2].BlockerCount > 0
	}, 40*time.Second, 50*time.Millisecond)
	assert.Equal(t, "east", got[0].Cluster)
	assert.Equal(t, fleet.ConsolidationReady, got[0].State)
	assert.Equal(t, 3, got[0].Totals.Blocked)
	assert.Equal(t, fleet.ConsolidationOff, got[1].State)
	assert.Contains(t, got[1].Message, "--collect-nodes")
	assert.Nil(t, got[1].Totals)

	got = ask(all, map[string]any{"cluster": "west", "limit": 1})
	require.Len(t, got, 1)
	assert.Len(t, got[0].Blockers, 1)
	assert.Equal(t, 3, got[0].BlockerCount)
	all.refused(tool, map[string]any{"cluster": "nowhere"}, "no cluster \"nowhere\"")
	all.refused(tool, map[string]any{"limit": 101}, "limit")

	east, _ := as(access.Viewer, "east")
	got = ask(east, nil)
	require.Len(t, got, 1)
	assert.Equal(t, "east", got[0].Cluster)
	east.refused(tool, map[string]any{"cluster": "west"}, "no cluster \"west\"")

	// A namespace of another cluster adds nothing.
	token, id, err := apikey.NewStore(db).Create(t.Context(), apikey.Key{
		Name: "both", Role: access.Viewer, Clusters: []string{"east"}, CreatedBy: actor.Actor{Kind: actor.System},
	}, time.Hour)
	require.NoError(t, err)
	rules := accessrule.NewStore(db, true)
	_, _, err = rules.Put(t.Context(), access.Everything(), "west", policies.Condition{}, accessrule.Content{
		Subject: accessrule.Subject{Type: accessrule.SubjectAPIKey, ID: id.ID},
		Grant:   access.Grant{Role: access.Viewer, Clusters: []string{"west"}, Namespaces: []string{"shop"}},
	})
	require.NoError(t, err)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	session, err := connect(t, srv.URL+mcpPath, bearer(token))
	require.NoError(t, err)
	both := answers{T: t, mcp: session}
	assert.Equal(t, got, ask(both, nil))
	both.refused(tool, map[string]any{"cluster": "west"}, "no cluster \"west\"")
}
