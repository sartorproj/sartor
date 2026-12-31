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
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// TestMCP_Fleet asks a server about several clusters, with keys for all and for some.
func TestMCP_Fleet(t *testing.T) {
	db := databasetest.New(t)
	at := time.Now().UTC().Truncate(time.Hour)
	own := analyzedWith(256, at)
	atelier := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(own, atelier).WithStatusSubresource(own).Build()
	analyses := fleet.New(fleet.Options{
		DB: db, Clusters: clusters.NewStore(db), Agents: fleettest.NewAgents(), Kubernetes: kube,
		Own: store.Kubernetes{Client: kube}, Cluster: "home", Log: logr.Discard(),
	})
	for _, name := range []string{"east", "west"} {
		tl := analyzedWith(512, at)
		fleettest.NewCluster(t, db, name, tl).Results(t, tl)
	}
	h := api.NewHandler(kube)
	h.SetFleet(analyses)
	keys := apikey.NewStore(db)
	srv := httptest.NewServer(newHandler(h, handlerOptions{
		database: db, databaseKeys: keys, fleet: analyses, agents: clusters.NewStore(db),
		clusterName: "home", enableMCP: true, mcpWrites: &service.ApplyOptions{},
	}))
	defer srv.Close()
	newKey := func(role apikey.Role, only ...string) string {
		token, _, err := keys.Create(t.Context(), apikey.Key{
			Name: "test", Role: role, Clusters: only, CreatedBy: actor.Actor{Kind: actor.System},
		}, time.Hour)
		require.NoError(t, err)
		return token
	}
	as := func(key string) answers {
		session, err := connect(t, srv.URL+mcpPath, bearer(key))
		require.NoError(t, err)
		return answers{T: t, mcp: session}
	}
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
	refused := func(a answers, tool string, arguments map[string]any, why string) {
		t.Helper()
		result := a.call(tool, arguments)
		require.True(t, result.IsError, tool)
		assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, why)
	}
	canApply := func(a answers) bool { return slices.Contains(listToolNames(t, a.mcp), applyTool) }
	web := func(cluster string) map[string]any {
		arguments := map[string]any{"namespace": "apps", "name": "web"}
		if cluster != "" {
			arguments["cluster"] = cluster
		}
		return arguments
	}
	usage := func(cluster string) map[string]any {
		return map[string]any{
			"namespace": "apps", "workload": "web", "container": "app", "resource": "cpu", "cluster": cluster,
		}
	}

	everywhere := as(newKey(apikey.Operator))
	assert.Equal(t, []string{"home", "east", "west"}, seen(everywhere))
	assert.True(t, canApply(everywhere))
	refused(everywhere, "get_tailoring", web(""), "set cluster to one of home, east, west")
	refused(everywhere, "get_tailoring", web("north"), "no Tailoring apps/web found")
	assert.Contains(t, everywhere.tool("get_tailoring", web("west")), `"cluster":"west"`)

	eastKey := newKey(apikey.Operator, "east")
	east := as(eastKey)
	assert.Equal(t, []string{"east"}, seen(east))
	assert.True(t, canApply(east))
	assert.Contains(t, east.tool("get_tailoring", web("")), `"cluster":"east"`)
	refused(east, "get_tailoring", web("west"), "no Tailoring apps/web found")
	for _, other := range []string{"", "home", "west", "north"} {
		refused(east, "get_workload_metrics", usage(other), "can't be used for the cluster")
	}
	refused(east, "get_workload_metrics", usage("east"), "the agent of the cluster is not connected")
	refused(east, "get_gpu_report", nil, "needs an API key for all clusters")
	var plan service.ApplyResult
	home := as(newKey(apikey.Operator, "home"))
	require.NoError(t, json.Unmarshal([]byte(home.tool(applyTool, map[string]any{"workload": "web"})), &plan))
	assert.Equal(t, 1, plan.Matched, "those of other clusters don't match")

	viewer := as(newKey(apikey.Viewer, "east"))
	assert.Equal(t, []string{"east"}, seen(viewer))
	assert.False(t, canApply(viewer))

	request := httptest.NewRequest(http.MethodGet, "/api/v1/tailorings", nil)
	request.Header.Set("Authorization", "Bearer "+eastKey)
	w := httptest.NewRecorder()
	srv.Config.Handler.ServeHTTP(w, request)
	assert.Equal(t, http.StatusForbidden, w.Code, "the API v1 knows no limited keys")
}
