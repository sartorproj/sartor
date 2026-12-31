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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// analyzedWith is a Tailoring whose last analysis recommends this much memory.
func analyzedWith(memoryMiB int64, at time.Time) *autoscalingv1alpha1.Tailoring {
	requests := func(mib int64) autoscalingv1alpha1.ResourceRequirements {
		return autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{
			CPU: ptr.To(resource.MustParse("1")), Memory: resource.NewQuantity(mib<<20, resource.BinarySI),
		}}
	}
	t := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "web", UID: "web", Generation: 1},
	}
	t.Spec.Target = autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"}
	t.Spec.WriteBack = autoscalingv1alpha1.WriteBackConfig{
		Type: autoscalingv1alpha1.WriteBackTypeRaw, Repository: "example-org/example-manifests", Path: "web.yaml",
	}
	target, analyzedAt := t.TargetIdentity(), metav1.NewTime(at)
	t.Status = autoscalingv1alpha1.TailoringStatus{
		ObservedGeneration: 1, TargetFound: true, ObservedTarget: &target,
		LastAnalysis: &autoscalingv1alpha1.AnalysisResult{
			Timestamp: analyzedAt, AnalysisWindow: metav1.Duration{Duration: 7 * 24 * time.Hour}, Replicas: ptr.To[int32](2),
			Containers: []autoscalingv1alpha1.ContainerRecommendation{{
				Name: "app", Current: requests(1024), Recommended: requests(memoryMiB),
			}},
			Explanation: &autoscalingv1alpha1.RecommendationExplanation{
				Strategy: "Percentile", Containers: []autoscalingv1alpha1.ContainerExplanation{{Name: "app"}},
			},
		},
		RecommendationHistory: []autoscalingv1alpha1.RecommendationPoint{{
			Time: analyzedAt, Replicas: ptr.To[int32](2),
			CPURequestMilli: ptr.To[int64](1000), MemoryRequestMiB: ptr.To(memoryMiB),
		}},
	}
	return t
}

// answers are what the clients of a server see.
type answers struct {
	*testing.T
	handler http.Handler
	mcp     *mcp.ClientSession
}

func answersOf(t *testing.T, own *autoscalingv1alpha1.Tailoring, opts handlerOptions) answers {
	t.Helper()
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(own).WithStatusSubresource(own).Build()
	atelier := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	require.NoError(t, kube.Create(t.Context(), atelier))
	h := api.NewHandler(kube)
	h.SetFleet(opts.fleet)
	opts.clusterName, opts.apiKeys, opts.enableMCP, opts.mcpWrites = "home", testKeys, true, &service.ApplyOptions{}
	a := answers{T: t, handler: newHandler(h, opts)}
	srv := httptest.NewServer(a.handler)
	t.Cleanup(srv.Close)
	var err error
	a.mcp, err = connect(t, srv.URL+mcpPath, bearer(testAPIKey))
	require.NoError(t, err)
	return a
}

var versions = regexp.MustCompile(`"(resourceVersion|creationTimestamp)": ?("[^"]*"|null),?`)

func (a answers) get(path string) string {
	a.Helper()
	r := do(a.handler, http.MethodGet, path, bearer(testAPIKey), "")
	require.Equal(a, http.StatusOK, r.Code, "%s: %s", path, r.Body)
	return versions.ReplaceAllString(r.Body.String(), "")
}

func (a answers) v2(path string, into any) {
	a.Helper()
	require.NoError(a, json.Unmarshal([]byte(a.get("/api/v2"+path)), into))
}

func (a answers) call(tool string, arguments map[string]any) *mcp.CallToolResult {
	a.Helper()
	result, err := a.mcp.CallTool(a.Context(), &mcp.CallToolParams{Name: tool, Arguments: arguments})
	require.NoError(a, err)
	return result
}

func (a answers) tool(name string, arguments map[string]any) string {
	a.Helper()
	result := a.call(name, arguments)
	require.False(a, result.IsError, name)
	content, err := json.Marshal(result.StructuredContent)
	require.NoError(a, err)
	return versions.ReplaceAllString(string(content), "")
}

// record saves the history as the server does.
func record(t *testing.T, db *database.DB, list history.Lister, memoryMiB int64) {
	t.Helper()
	_, err := db.Exec(t.Context(), "DELETE FROM jobs WHERE kind = 'record-history'") // so that it is due
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		jobs.NewRunner(db, logr.Discard()).Run(ctx, history.NewRecorder(list, "home", logr.Discard()).Job())
	}()
	require.Eventually(t, func() bool {
		saved := 0
		require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&saved) },
			`SELECT count(*) FROM recommendation_points p JOIN workloads w ON w.id = p.workload_id
				JOIN clusters c ON c.id = w.cluster_id
				WHERE c.name = 'home' AND p.memory_request_mib = $1`, memoryMiB))
		return saved == 1
	}, 10*time.Second, 10*time.Millisecond)
	cancel()
	<-done
}

// TestSwitchToServer has a cluster whose controller stops because the server takes
// over, and that goes back to a controller later. What the controller found stays
// in the cluster, and must not be shown meanwhile.
func TestSwitchToServer(t *testing.T) {
	const (
		web            = "/namespaces/apps/workloads/Deployment/web"
		controllerMiB  = 256
		serverMiB      = 512
		otherMiB       = 768
		recommendation = "/recommendation"
	)
	noon := time.Now().UTC().Truncate(24 * time.Hour).Add(-12 * time.Hour)
	before, after := analyzedWith(controllerMiB, noon), analyzedWith(serverMiB, noon.Add(time.Hour))
	other := analyzedWith(otherMiB, noon)
	db := databasetest.New(t)
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(before).WithStatusSubresource(before).Build()
	own := store.Kubernetes{Client: kube}
	analyses := fleet.New(fleet.Options{
		DB: db, Clusters: clusters.NewStore(db), Agents: fleettest.NewAgents(), Kubernetes: own.Client, Own: own,
		Cluster: "home", Log: logr.Discard(),
	})

	check := func(memoryMiB int64, applicable bool) {
		t.Helper()
		current := map[int64]*autoscalingv1alpha1.Tailoring{controllerMiB: before, serverMiB: after}[memoryMiB]
		// A new handler, because one keeps its list for some seconds.
		got := answersOf(t, before.DeepCopy(), handlerOptions{database: db, fleet: analyses, agents: clusters.NewStore(db)})
		// An install whose controller found the same answers the same.
		want := answersOf(t, current.DeepCopy(), handlerOptions{})
		for _, path := range []string{
			"/tailorings", "/tailorings/apps/web", "/tailorings/apps/web/explanation", "/recommendations/apps/web",
			"/dashboard/stats",
			"/analytics/savings", "/analytics/savings/workloads", "/analytics/top-gains", "/analytics/verified-savings",
		} {
			assert.JSONEq(t, want.get("/api/v1"+path), got.get("/api/v1"+path), path)
		}
		// MCP knows all clusters, and says which one something is in.
		where := regexp.MustCompile(`"(cluster|targetCluster)": ?"home",?`)
		for tool, arguments := range map[string]map[string]any{
			"list_tailorings": {}, "get_tailoring": {"namespace": "apps", "name": "web"},
		} {
			expected := want.tool(tool, arguments)
			arguments["cluster"] = "home"
			assert.JSONEq(t, expected, where.ReplaceAllString(got.tool(tool, arguments), ""), tool)
		}

		var list service.RecommendationList
		require.NoError(t, json.Unmarshal([]byte(got.tool("list_recommendations", map[string]any{"cluster": "home"})), &list))
		require.Len(t, list.Recommendations, 1)
		assert.EqualValues(t, memoryMiB<<20, list.Recommendations[0].Containers[0].Recommended.Requests.Memory.Value())
		assert.Equal(t, applicable, list.Recommendations[0].Applicable)
		assert.Equal(t, applicable, list.ApplyEnabled)
		if !applicable {
			assert.Equal(t, service.SkipRecommendOnly, list.Recommendations[0].NotApplicableReason)
			for _, arguments := range []map[string]any{
				{"workload": "web", "cluster": "home"}, {"workload": "web", "cluster": "home", "dryRun": false, "confirm": true},
			} {
				refused := got.call(applyTool, arguments)
				assert.True(t, refused.IsError)
				assert.Contains(t, refused.Content[0].(*mcp.TextContent).Text, "also those that an agent applies without Git")
			}
		}

		var r apiv2.Recommendation
		got.v2("/clusters/home"+web+recommendation, &r)
		assert.EqualValues(t, memoryMiB<<20, r.Containers[0].Recommended.Requests.Memory.Value())
		assert.Equal(t, applicable, r.Applicable)
		var cluster apiv2.Cluster
		got.v2("/clusters/home", &cluster)
		assert.WithinDuration(t, current.Status.LastAnalysis.Timestamp.Time, *cluster.LastAnalysis, 0)
		var points apiv2.History
		got.v2("/clusters/home"+web+"/history", &points)
		require.Len(t, points.Items, 1)
		if applicable {
			// The server's analysis was later on the same day.
			assert.Contains(t, []int64{controllerMiB, serverMiB}, *points.Items[0].MemoryRequestMiB)
		} else {
			assert.EqualValues(t, serverMiB, *points.Items[0].MemoryRequestMiB)
		}
		for _, path := range []string{"/analytics/savings", "/analytics/top-gains", "/analytics/verified-savings"} {
			assert.JSONEq(t, want.get("/api/v2"+path+"?cluster=home"), got.get("/api/v2"+path+"?cluster=home"), path)
		}
	}

	everything := func(ctx context.Context) ([]autoscalingv1alpha1.Tailoring, error) {
		return analyses.Tailorings(ctx, access.Everything())
	}
	record(t, db, everything, controllerMiB)
	check(controllerMiB, true)

	home := fleettest.NewCluster(t, db, "home", after)
	home.Results(t, after)
	fleettest.NewCluster(t, db, "east", other).Results(t, other)
	check(serverMiB, false)
	record(t, db, everything, serverMiB)
	check(serverMiB, false)
	var r apiv2.Recommendation
	got := answersOf(t, before.DeepCopy(), handlerOptions{database: db, fleet: analyses})
	got.v2("/clusters/east"+web+recommendation, &r)
	assert.EqualValues(t, otherMiB<<20, r.Containers[0].Recommended.Requests.Memory.Value())
	assert.Equal(t, service.SkipRecommendOnly, *r.NotApplicableReason)

	home.Report(t, "sartor/sartor")
	check(controllerMiB, true)
}
