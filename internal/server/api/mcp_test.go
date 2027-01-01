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

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

var errWriteAttempt = errors.New("write attempted through a read-only MCP tool")

// newWriteCountingClient is a fake client that fails and counts every write.
func newWriteCountingClient(writes *atomic.Int32, objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = autoscalingv1alpha1.AddToScheme(scheme)
	write := func() error { writes.Add(1); return errWriteAttempt }
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&autoscalingv1alpha1.Tailoring{}, &autoscalingv1alpha1.FitProfile{}, &autoscalingv1alpha1.Atelier{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return write() },
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return write() },
			DeleteAllOf: func(context.Context, client.WithWatch, client.Object, ...client.DeleteAllOfOption) error {
				return write()
			},
			Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error { return write() },
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return write()
			},
			Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
				return write()
			},
			SubResourceCreate: func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
				return write()
			},
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return write()
			},
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				return write()
			},
			SubResourceApply: func(context.Context, client.Client, string, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
				return write()
			},
		}).
		Build()
}

// connectMCP connects an in-memory MCP client to the read-only MCP server of h.
func connectMCP(t *testing.T, h *Handler) *mcp.ClientSession {
	t.Helper()
	return connectMCPWithWrites(t, h, nil)
}

// connectMCPWithWrites connects an in-memory MCP client to the MCP server of
// h with the given write options.
func connectMCPWithWrites(t *testing.T, h *Handler, writes *service.ApplyOptions) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	admin := auth.Caller{Grants: []access.Grant{{Role: access.Admin}}, Authenticated: true}
	ss, err := h.newMCPServer("test", writes).Connect(auth.WithCaller(ctx, admin), serverTransport, nil)
	require.NoError(t, err)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0"}, nil).Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = cs.Close()
		_ = ss.Wait()
	})
	return cs
}

// callTool calls a tool and returns its result; protocol errors fail the test.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	return res
}

// toolText returns the text content of a tool result.
func toolText(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// decodeTool decodes the structured content of a successful tool result.
func decodeTool[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	require.False(t, res.IsError, toolText(res))
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out T
	require.NoError(t, json.Unmarshal(raw, &out), string(raw))
	return out
}

func requireToolError(t *testing.T, res *mcp.CallToolResult, contains ...string) {
	t.Helper()
	require.True(t, res.IsError, "expected a tool error, got %s", toolText(res))
	for _, c := range contains {
		assert.Contains(t, toolText(res), c)
	}
}

func qty(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

func mcpTestTailorings() []client.Object {
	replicas := int32(3)
	analyzed := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "example-apps"},
		Spec: autoscalingv1alpha1.TailoringSpec{
			Target:        autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"},
			FitProfileRef: autoscalingv1alpha1.FitProfileRef{Name: "balanced"},
			WriteBack:     autoscalingv1alpha1.WriteBackConfig{Type: "raw", Repository: "example-org/example-manifests", Path: "web.yaml"},
		},
		Status: autoscalingv1alpha1.TailoringStatus{
			TargetFound: true,
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Analyzed", LastTransitionTime: metav1.Now()},
			},
			LastAnalysis: &autoscalingv1alpha1.AnalysisResult{
				Timestamp:      metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
				AnalysisWindow: metav1.Duration{Duration: 168 * time.Hour},
				Replicas:       &replicas,
				Containers: []autoscalingv1alpha1.ContainerRecommendation{{
					Name: "app",
					Current: autoscalingv1alpha1.ResourceRequirements{
						Requests: &autoscalingv1alpha1.ResourceValues{CPU: qty("500m"), Memory: qty("512Mi")},
						Limits:   &autoscalingv1alpha1.ResourceValues{CPU: qty("1"), Memory: qty("1Gi")},
					},
					Recommended: autoscalingv1alpha1.ResourceRequirements{
						Requests: &autoscalingv1alpha1.ResourceValues{CPU: qty("200m"), Memory: qty("256Mi")},
						Limits:   &autoscalingv1alpha1.ResourceValues{CPU: qty("400m"), Memory: qty("512Mi")},
					},
				}},
				Explanation: exampleExplanation(),
			},
			RecommendationHistory: []autoscalingv1alpha1.RecommendationPoint{{
				Time: metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)), Replicas: &replicas,
			}},
		},
	}
	paused := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "example-batch"},
		Spec: autoscalingv1alpha1.TailoringSpec{
			Target: autoscalingv1alpha1.TargetRef{Kind: "StatefulSet", Name: "worker", Namespace: "example-jobs"},
			Paused: true,
		},
	}
	return []client.Object{analyzed, paused}
}

// fakePrometheus answers range queries with one sample at the start of the
// range: 0.25 for usage queries and 3 for pod count queries.
func fakePrometheus(t *testing.T, queries *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if queries != nil {
			queries.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "query_range") {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
			return
		}
		start, err := strconv.ParseFloat(r.FormValue("start"), 64)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		value := "0.25"
		if strings.HasPrefix(r.FormValue("query"), "count(") {
			value = "3"
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[%d,"%s"]]}]}}`,
			int64(start), value)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func atelierFor(promURL string) *autoscalingv1alpha1.Atelier {
	return &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: promURL}},
	}
}

func TestMCP_ListTools(t *testing.T) {
	cs := connectMCP(t, NewHandler(newFakeClient()))
	res, err := cs.ListTools(context.Background(), nil)
	require.NoError(t, err)
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		assert.NotEmpty(t, tool.Description, tool.Name)
		require.NotNil(t, tool.Annotations, tool.Name)
		assert.True(t, tool.Annotations.ReadOnlyHint, tool.Name)
	}
	assert.ElementsMatch(t, []string{
		toolListTailorings, toolGetTailoring, toolGetWorkloadMetrics, toolGetSavingsSummary, toolListRecommendations, toolGetGPUReport,
		toolGetConsolidation, toolListAlerts, toolGetAlert, toolListClusterChanges,
	}, names)
}

func TestMCP_ListTailorings(t *testing.T) {
	cs := connectMCP(t, NewHandler(newFakeClient(mcpTestTailorings()...)))

	all := decodeTool[MCPTailoringList](t, callTool(t, cs, toolListTailorings, nil))
	require.Equal(t, 2, all.Count)
	require.Len(t, all.Tailorings, 2)

	byName := map[string]MCPTailoringItem{}
	for _, item := range all.Tailorings {
		byName[item.Name] = item
	}
	web := byName["web"]
	assert.Equal(t, "example-apps", web.Namespace)
	assert.Equal(t, "Deployment", web.TargetKind)
	assert.Equal(t, "web", web.TargetName)
	assert.Equal(t, "example-apps", web.TargetNamespace)
	assert.Equal(t, "active", web.Mode)
	assert.Equal(t, "True", web.ReadyCondition)
	assert.Equal(t, "raw", web.WriteBackType)
	require.NotNil(t, web.Replicas)
	assert.Equal(t, int32(3), *web.Replicas)
	require.Len(t, web.Containers, 1)
	c := web.Containers[0]
	assert.Equal(t, "app", c.Name)
	assert.Equal(t, "500m", c.Current.Requests.CPU.String())
	assert.Equal(t, "1Gi", c.Current.Limits.Memory.String())
	assert.Equal(t, "200m", c.Recommended.Requests.CPU.String())
	assert.Equal(t, "512Mi", c.Recommended.Limits.Memory.String())

	worker := byName["worker"]
	assert.Equal(t, "paused", worker.Mode)
	assert.Equal(t, "example-jobs", worker.TargetNamespace)
	assert.Empty(t, worker.Containers)

	filtered := decodeTool[MCPTailoringList](t, callTool(t, cs, toolListTailorings, map[string]any{"namespace": "example-batch"}))
	require.Equal(t, 1, filtered.Count)
	assert.Equal(t, "worker", filtered.Tailorings[0].Name)

	empty := decodeTool[MCPTailoringList](t, callTool(t, cs, toolListTailorings, map[string]any{"namespace": "example-none"}))
	assert.Equal(t, 0, empty.Count)
	assert.NotNil(t, empty.Tailorings)
}

func TestMCP_GetTailoring(t *testing.T) {
	cs := connectMCP(t, NewHandler(newFakeClient(mcpTestTailorings()...)))

	got := decodeTool[MCPTailoringDetail](t, callTool(t, cs, toolGetTailoring, map[string]any{"namespace": "example-apps", "name": "web"}))
	assert.Equal(t, "web", got.Name)
	assert.Equal(t, "Deployment", got.Spec.Target.Kind)
	require.NotNil(t, got.Status.LastAnalysis)
	assert.Len(t, got.Status.LastAnalysis.Containers, 1)
	assert.Nil(t, got.Status.LastAnalysis.Explanation, "the explanation is returned once, in explanation")
	assert.Empty(t, got.Status.RecommendationHistory, "chart data is left out")
	assert.Equal(t, "percentile", got.Explanation.Strategy)
	assert.Equal(t, "168h0m0s", got.Explanation.Window)
	require.Len(t, got.Explanation.Containers, 1)
	assert.Equal(t, "totalMedian", got.Explanation.Containers[0].CPU.Request.Steps[0].Key)
	require.NotNil(t, got.AutoscalingFit)
	assert.Equal(t, "noChange", got.AutoscalingFit.Rule)

	notAnalyzed := decodeTool[MCPTailoringDetail](t, callTool(t, cs, toolGetTailoring, map[string]any{"namespace": "example-batch", "name": "worker"}))
	assert.Nil(t, notAnalyzed.Status.LastAnalysis)
	assert.Equal(t, "The Tailoring has not been analyzed yet.", notAnalyzed.Explanation.Reason)
	assert.Nil(t, notAnalyzed.AutoscalingFit)
}

func TestMCP_GetTailoring_InvalidInput(t *testing.T) {
	cs := connectMCP(t, NewHandler(newFakeClient(mcpTestTailorings()...)))
	tests := []struct {
		name     string
		args     map[string]any
		contains []string
	}{
		{"no arguments", nil, []string{"namespace"}},
		{"empty name", map[string]any{"namespace": "example-apps", "name": ""}, []string{"namespace and name are required"}},
		{"missing namespace", map[string]any{"name": "web"}, []string{"namespace"}},
		{"not found", map[string]any{"namespace": "example-apps", "name": "missing"}, []string{"no Tailoring example-apps/missing found", toolListTailorings}},
		{"path traversal name", map[string]any{"namespace": "example-apps", "name": "../../secrets/x"}, []string{"invalid name"}},
		{"path traversal namespace", map[string]any{"namespace": "..", "name": "web"}, []string{"invalid namespace"}},
		{"slash in namespace", map[string]any{"namespace": "example-apps/web", "name": "web"}, []string{"invalid namespace"}},
		{"oversized name", map[string]any{"namespace": "example-apps", "name": strings.Repeat("a", 100000)}, []string{"name is longer than 253 characters"}},
		{"wrong type", map[string]any{"namespace": "example-apps", "name": 42}, []string{"name"}},
		{"unknown argument", map[string]any{"namespace": "example-apps", "name": "web", "verbose": true}, []string{"verbose"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireToolError(t, callTool(t, cs, toolGetTailoring, tt.args), tt.contains...)
		})
	}
}

func TestMCP_ListTailorings_InvalidNamespace(t *testing.T) {
	cs := connectMCP(t, NewHandler(newFakeClient(mcpTestTailorings()...)))
	for _, ns := range []string{"../kube-system", "UPPER", strings.Repeat("n", 100), "a b"} {
		requireToolError(t, callTool(t, cs, toolListTailorings, map[string]any{"namespace": ns}), "invalid namespace")
	}
	res := callTool(t, cs, toolListTailorings, map[string]any{"namespace": strings.Repeat("n", 100000)})
	requireToolError(t, res, "namespace is longer than 253 characters")
	assert.Less(t, len(toolText(res)), 200, "errors must not echo oversized input")
}

func TestMCP_GetWorkloadMetrics(t *testing.T) {
	var queries atomic.Int32
	prom := fakePrometheus(t, &queries)
	cs := connectMCP(t, NewHandler(newFakeClient(atelierFor(prom.URL))))

	got := decodeTool[MCPWorkloadMetrics](t, callTool(t, cs, toolGetWorkloadMetrics, map[string]any{
		"namespace": "example-apps", "workload": "web", "container": "app", "resource": "cpu",
		"window": "6h", "aggregation": "avg", "include": []string{"podCount"},
	}))
	assert.Equal(t, "example-apps", got.Namespace)
	assert.Equal(t, "web", got.Workload)
	assert.Equal(t, "Deployment", got.Kind)
	assert.Equal(t, "6h0m0s", got.Window)
	assert.Equal(t, "avg", got.Aggregation)
	assert.Equal(t, "cores", got.Unit)
	assert.Equal(t, "5m0s", got.RateWindow)
	require.NotEmpty(t, got.Points)
	require.NotNil(t, got.Points[0].Value)
	assert.InDelta(t, 0.25, *got.Points[0].Value, 1e-9)
	require.Len(t, got.PodCount, len(got.Points))
	assert.InDelta(t, 3, got.PodCount[0].Value, 1e-9)

	defaults := decodeTool[MCPWorkloadMetrics](t, callTool(t, cs, toolGetWorkloadMetrics, map[string]any{
		"namespace": "example-apps", "workload": "db", "kind": "StatefulSet", "container": "postgres", "resource": "memory",
	}))
	assert.Equal(t, "max", defaults.Aggregation)
	assert.Equal(t, "1h0m0s", defaults.Window)
	assert.Equal(t, "MiB", defaults.Unit)
	assert.Nil(t, defaults.PodCount)
}

func TestMCP_GetWorkloadMetrics_InvalidInput(t *testing.T) {
	var queries atomic.Int32
	prom := fakePrometheus(t, &queries)
	cs := connectMCP(t, NewHandler(newFakeClient(atelierFor(prom.URL))))

	valid := func(overrides map[string]any) map[string]any {
		args := map[string]any{"namespace": "example-apps", "workload": "web", "container": "app", "resource": "cpu"}
		for k, v := range overrides {
			if v == nil {
				delete(args, k)
			} else {
				args[k] = v
			}
		}
		return args
	}
	tests := []struct {
		name     string
		args     map[string]any
		contains []string
	}{
		{"bad aggregation", valid(map[string]any{"aggregation": "median"}), []string{"aggregation"}},
		{"bad include", valid(map[string]any{"include": []string{"pods"}}), []string{"include"}},
		{"bad resource", valid(map[string]any{"resource": "disk"}), []string{"resource"}},
		{"bad kind", valid(map[string]any{"kind": "CronJob"}), []string{"kind"}},
		{"missing workload", valid(map[string]any{"workload": nil}), []string{"workload"}},
		{"empty container", valid(map[string]any{"container": ""}), []string{"namespace, workload, container and resource are required"}},
		{"oversized window", valid(map[string]any{"window": "100000h"}), []string{"window must be between"}},
		{"just above max window", valid(map[string]any{"window": "745h"}), []string{"window must be between"}},
		{"negative window", valid(map[string]any{"window": "-1h"}), []string{"window must be between"}},
		{"zero window", valid(map[string]any{"window": "0s"}), []string{"window must be between"}},
		{"unparsable window", valid(map[string]any{"window": "7d"}), []string{"invalid window duration"}},
		{"overflowing window", valid(map[string]any{"window": "99999999999999999h"}), []string{"invalid window duration"}},
		{"promql injection in workload", valid(map[string]any{"workload": `web"}) or vector(1) #`}), []string{"invalid"}},
		{"regex in workload", valid(map[string]any{"workload": "web.*"}), []string{"invalid"}},
		{"path traversal namespace", valid(map[string]any{"namespace": "../../etc"}), []string{"invalid namespace"}},
		{"injection in container", valid(map[string]any{"container": `app",container!="`}), []string{"invalid"}},
		{"oversized workload", valid(map[string]any{"workload": strings.Repeat("w", 100000)}), []string{"workload is longer than 253 characters"}},
		{"oversized window string", valid(map[string]any{"window": strings.Repeat("9", 1000) + "h"}), []string{"window is longer than 253 characters"}},
		{"cluster without clusterLabel", valid(map[string]any{"cluster": "example-cluster"}), []string{"cluster"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := queries.Load()
			requireToolError(t, callTool(t, cs, toolGetWorkloadMetrics, tt.args), tt.contains...)
			assert.Equal(t, before, queries.Load(), "rejected input must not reach Prometheus")
		})
	}
}

func TestMCP_GetWorkloadMetrics_PrometheusUnreachable(t *testing.T) {
	prom := httptest.NewServer(http.NotFoundHandler())
	promURL := prom.URL
	prom.Close()
	cs := connectMCP(t, NewHandler(newFakeClient(atelierFor(promURL))))

	res := callTool(t, cs, toolGetWorkloadMetrics, map[string]any{
		"namespace": "example-apps", "workload": "web", "container": "app", "resource": "cpu",
	})
	requireToolError(t, res, "Failed to get time series metrics", "connection refused")
}

func TestMCP_GetWorkloadMetrics_NoAtelier(t *testing.T) {
	cs := connectMCP(t, NewHandler(newFakeClient()))
	res := callTool(t, cs, toolGetWorkloadMetrics, map[string]any{
		"namespace": "example-apps", "workload": "web", "container": "app", "resource": "cpu",
	})
	requireToolError(t, res, "no Atelier found")
}

func TestMCP_GetSavingsSummary(t *testing.T) {
	cs := connectMCP(t, NewHandler(newFakeClient(mcpTestTailorings()...)))

	got := decodeTool[service.SavingsReport](t, callTool(t, cs, toolGetSavingsSummary, nil))
	assert.Equal(t, 2, got.Tailorings.Total)
	assert.Equal(t, 1, got.Tailorings.Included)
	assert.Equal(t, 1, got.Tailorings.SkippedNoAnalysis)
	// (500m - 200m) x 3 replicas and (512Mi - 256Mi) x 3 replicas.
	assert.InDelta(t, 0.9, got.Totals.CPU.NetCores, 1e-9)
	assert.InDelta(t, 0.75, got.Totals.Memory.NetGiB, 1e-9)
	assert.Nil(t, got.Totals.Cost)
	require.Len(t, got.ByNamespace, 1)
	assert.Equal(t, "example-apps", got.ByNamespace[0].Namespace)

	priced := decodeTool[service.SavingsReport](t, callTool(t, cs, toolGetSavingsSummary, map[string]any{
		"cpuPricePerCoreHour": 0.04, "memPricePerGiBHour": 0.005,
	}))
	require.NotNil(t, priced.Totals.Cost)
	assert.InDelta(t, 0.9*0.04+0.75*0.005, priced.Totals.Cost.NetPerHour, 1e-9)
}

func TestMCP_GetSavingsSummary_AtelierPricing(t *testing.T) {
	atelier := atelierFor("http://prometheus.example:9090")
	atelier.Spec.Pricing = &autoscalingv1alpha1.PricingConfig{Provider: "gcp"}
	cs := connectMCP(t, NewHandler(newFakeClient(append(mcpTestTailorings(), atelier)...)))
	want := builtinPricing(mustLookup(t, "gcp", ""))

	got := decodeTool[service.SavingsReport](t, callTool(t, cs, toolGetSavingsSummary, nil))
	assert.Equal(t, &want, got.Pricing)
	require.NotNil(t, got.Totals.Cost)
	assert.InDelta(t, 0.9**want.CPUPricePerCoreHour+0.75**want.MemPricePerGiBHour, got.Totals.Cost.NetPerHour, 1e-9)

	got = decodeTool[service.SavingsReport](t, callTool(t, cs, toolGetSavingsSummary, map[string]any{"cpuPricePerCoreHour": 0.5}))
	want.CPUPricePerCoreHour = ptrFloat(0.5)
	assert.Equal(t, &want, got.Pricing)
}

func TestMCP_GetSavingsSummary_InvalidInput(t *testing.T) {
	cs := connectMCP(t, NewHandler(newFakeClient(mcpTestTailorings()...)))
	requireToolError(t, callTool(t, cs, toolGetSavingsSummary, map[string]any{"cpuPricePerCoreHour": -1}), "cpuPricePerCoreHour")
	requireToolError(t, callTool(t, cs, toolGetSavingsSummary, map[string]any{"memPricePerGiBHour": 1e300}), "memPricePerGiBHour")
	requireToolError(t, callTool(t, cs, toolGetSavingsSummary, map[string]any{"cpuPricePerCoreHour": "cheap"}), "cpuPricePerCoreHour")
}

func TestMCP_ToolsNeverWrite(t *testing.T) {
	prom := fakePrometheus(t, nil)
	var writes atomic.Int32
	objs := append(mcpTestTailorings(), atelierFor(prom.URL))
	cs := connectMCP(t, NewHandler(newWriteCountingClient(&writes, objs...)))

	calls := []struct {
		tool string
		args map[string]any
	}{
		{toolListTailorings, nil},
		{toolListTailorings, map[string]any{"namespace": "example-apps"}},
		{toolGetTailoring, map[string]any{"namespace": "example-apps", "name": "web"}},
		{toolGetTailoring, map[string]any{"namespace": "example-apps", "name": "missing"}},
		{toolGetWorkloadMetrics, map[string]any{
			"namespace": "example-apps", "workload": "web", "container": "app", "resource": "memory", "include": []string{"podCount"},
		}},
		{toolGetSavingsSummary, map[string]any{"cpuPricePerCoreHour": 0.04}},
		{toolListRecommendations, nil},
		{toolListRecommendations, map[string]any{"workload": "w*", "labelSelector": "team=example"}},
	}
	for _, c := range calls {
		res := callTool(t, cs, c.tool, c.args)
		assert.NotContains(t, toolText(res), errWriteAttempt.Error(), c.tool)
	}
	assert.Zero(t, writes.Load(), "MCP tools must not write to the Kubernetes API")
}

func TestMCP_UnknownTool(t *testing.T) {
	cs := connectMCP(t, NewHandler(newFakeClient()))
	_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "delete_tailoring"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "delete_tailoring")
}

// summariesOf returns what list_tailorings answers for each Tailoring, as a client sees it.
func summariesOf(t *testing.T, objs ...client.Object) map[string]map[string]any {
	t.Helper()
	list := decodeTool[struct{ Tailorings []map[string]any }](t, callTool(t, connectMCP(t, NewHandler(newFakeClient(objs...))), toolListTailorings, nil))
	out := map[string]map[string]any{}
	for _, item := range list.Tailorings {
		out[item["name"].(string)] = item
	}
	require.Len(t, out, len(objs))
	return out
}

func statusOf(name string, status autoscalingv1alpha1.TailoringStatus) *autoscalingv1alpha1.Tailoring {
	return &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps"}, Status: status}
}

// TestMCP_ListTailorings_Signals checks the fields for a workload with too little cpu or memory.
func TestMCP_ListTailorings_Signals(t *testing.T) {
	list := summariesOf(t,
		statusOf("example-api", autoscalingv1alpha1.TailoringStatus{
			Provisioning: autoscalingv1alpha1.ProvisioningUnder,
			LastAnalysis: &autoscalingv1alpha1.AnalysisResult{Signals: []autoscalingv1alpha1.ContainerSignals{
				{Name: "app", CPUThrottledPercent: ptr.To[int32](41), OOMKills: ptr.To[int32](2)},
			}},
		}),
		statusOf("pending", autoscalingv1alpha1.TailoringStatus{}),
		statusOf("unlimited", autoscalingv1alpha1.TailoringStatus{LastAnalysis: &autoscalingv1alpha1.AnalysisResult{
			Containers: []autoscalingv1alpha1.ContainerRecommendation{{Name: "app"}},
			Signals:    []autoscalingv1alpha1.ContainerSignals{{Name: "app", CPUThrottledPercent: ptr.To[int32](0), NoCPULimit: true}},
		}}),
	)
	app := list["example-api"]
	assert.Equal(t, "underProvisioned", app["provisioning"])
	assert.InDelta(t, 2, app["oomKills"], 0)
	assert.InDelta(t, 41, app["maxCpuThrottledPercent"], 0)
	for _, field := range []string{"provisioning", "oomKills", "oomKillsAtLeast", "maxCpuThrottledPercent", "noCPULimit", "signalsUnknown"} {
		assert.NotContains(t, list["pending"], field, "unknown is absent")
	}
	assert.NotContains(t, app, "noCPULimit")
	assert.NotContains(t, app, "signalsUnknown")
	assert.NotContains(t, app, "oomKillsAtLeast")
	assert.Equal(t, true, list["unlimited"]["noCPULimit"])
	assert.Equal(t, true, list["unlimited"]["signalsUnknown"], "the OOM kills are unknown")
}

// TestMCP_ListTailorings_ZeroIsAValue has zero values that are known, and unknown ones.
func TestMCP_ListTailorings_ZeroIsAValue(t *testing.T) {
	list := summariesOf(t,
		statusOf("known", autoscalingv1alpha1.TailoringStatus{
			ProfileRecommendation: &autoscalingv1alpha1.ProfileRecommendation{Pattern: "unknown", Strategy: "percentile", Reason: "The usage pattern is not known yet."},
			LastAnalysis:          &autoscalingv1alpha1.AnalysisResult{Confidence: &autoscalingv1alpha1.AnalysisConfidence{Score: 0, Level: autoscalingv1alpha1.ConfidenceLow}},
		}),
		statusOf("unknown", autoscalingv1alpha1.TailoringStatus{LastAnalysis: &autoscalingv1alpha1.AnalysisResult{}}),
	)
	for field, want := range map[string]any{
		"confidenceScore": 0.0, "confidenceLevel": "low",
		"workloadPattern": "unknown", "recommendedStrategy": "percentile", "profileConfidence": 0.0, "profileMatchesActive": false,
	} {
		assert.Equal(t, want, list["known"][field], field)
		assert.NotContains(t, list["unknown"], field)
	}
}

func TestMCP_GetTailoring_NoExplanation(t *testing.T) {
	cs := connectMCP(t, NewHandler(newFakeClient(
		statusOf("never-analyzed", autoscalingv1alpha1.TailoringStatus{}),
		statusOf("old-status", autoscalingv1alpha1.TailoringStatus{LastAnalysis: &autoscalingv1alpha1.AnalysisResult{}}),
		statusOf("no-samples", autoscalingv1alpha1.TailoringStatus{LastAnalysis: &autoscalingv1alpha1.AnalysisResult{
			Explanation: &autoscalingv1alpha1.RecommendationExplanation{Strategy: "percentile"},
		}}),
	)))
	for name, reason := range map[string]string{
		"never-analyzed": "not been analyzed", "old-status": "did not record an explanation", "no-samples": "no usage samples",
	} {
		got := decodeTool[MCPTailoringDetail](t, callTool(t, cs, toolGetTailoring, map[string]any{"namespace": "apps", "name": name}))
		assert.Contains(t, got.Explanation.Reason, reason, name)
		assert.NotNil(t, got.Explanation.Containers, name)
		assert.Empty(t, got.Explanation.Containers, name)
	}
}

func TestMCP_GetSavingsSummary_OpenCostPricing(t *testing.T) {
	var broken atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() || r.URL.Path != "/allocation" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"code":200,"data":[{"example-cluster":{"cpuCost":3,"cpuCoreHours":100,"ramCost":2,"ramByteHours":1073741824000}}]}`))
	}))
	defer server.Close()
	pricingWith := func(pricing autoscalingv1alpha1.PricingConfig, openCost bool) service.SavingsPricing {
		t.Helper()
		atelier := atelierFor("http://prometheus.example:9090")
		atelier.Spec.Pricing, atelier.Spec.OpenCost = &pricing, &autoscalingv1alpha1.OpenCostConfig{Enabled: openCost, URL: server.URL}
		cs := connectMCP(t, NewHandler(newFakeClient(append(mcpTestTailorings(), atelier)...)))
		report := decodeTool[service.SavingsReport](t, callTool(t, cs, toolGetSavingsSummary, nil))
		require.NotNil(t, report.Pricing)
		assert.Equal(t, report.Pricing.Priced(), report.Totals.Cost != nil)
		return *report.Pricing
	}
	fromOpenCost := autoscalingv1alpha1.PricingConfig{Source: "opencost", Provider: "aws"}

	got := pricingWith(fromOpenCost, true)
	assert.Equal(t, "opencost", got.Source)
	assert.InDelta(t, 0.03, *got.CPUPricePerCoreHour, 1e-9)
	assert.InDelta(t, 0.002, *got.MemPricePerGiBHour, 1e-9)
	assert.Empty(t, got.Note)

	broken.Store(true)
	want := builtinPricing(mustLookup(t, "aws", ""))
	want.Note = "OpenCost prices are not available: unexpected status code: 503"
	assert.Equal(t, want, pricingWith(fromOpenCost, true))
	want.Note = "OpenCost prices are not available: OpenCost integration is not enabled"
	assert.Equal(t, want, pricingWith(fromOpenCost, false))

	got = pricingWith(autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "mars-1"}, false)
	assert.False(t, got.Priced())
	assert.Contains(t, got.Note, `no built-in aws price for region "mars-1"`)

	want = builtinPricing(mustLookup(t, "azure", "westeurope"))
	want.MemPricePerGiBHour = ptrFloat(0.002)
	assert.Equal(t, want, pricingWith(autoscalingv1alpha1.PricingConfig{Provider: "azure", Region: "westeurope", MemoryPerGiBHour: "0.002"}, false))
}

// TestMCP_GetWorkloadMetrics_ClickHouse also checks which Secrets are read for it.
func TestMCP_GetWorkloadMetrics_ClickHouse(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		got = r
		_, _ = fmt.Fprintf(w, `{"ts":%d,"value":0.25,"pods":2}`, time.Now().Unix()/18*18)
	}))
	defer srv.Close()
	secret := func(namespace, user string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: namespace}, Data: map[string][]byte{"username": []byte(user)}}
	}
	ask := func(ref *corev1.SecretReference, attribute, controllerNamespace, cluster string) *mcp.CallToolResult {
		t.Helper()
		h := NewHandler(readOnlyClient(t,
			clickHouseAtelier(autoscalingv1alpha1.ClickHouseConfig{URL: srv.URL, SecretRef: ref, ClusterAttribute: attribute}),
			secret("sartor", "reader"), secret("monitoring", "other"),
		))
		h.SetControllerNamespace(controllerNamespace)
		return callTool(t, connectMCP(t, h), toolGetWorkloadMetrics, map[string]any{
			"namespace": "apps", "workload": "example-api", "container": "app", "resource": "cpu", "cluster": cluster, "include": []string{"podCount"},
		})
	}

	series := decodeTool[MCPWorkloadMetrics](t, ask(&corev1.SecretReference{Name: "creds"}, "k8s.cluster.name", "sartor", "cluster-a"))
	assert.True(t, slices.ContainsFunc(series.Points, func(p metrics.NullablePoint) bool { return p.Value != nil && *p.Value == 0.25 }))
	user, _, _ := got.BasicAuth()
	assert.Equal(t, "reader", user)
	assert.Equal(t, "cluster-a", got.FormValue("param_cluster"))

	got = nil
	requireToolError(t, ask(&corev1.SecretReference{Name: "creds", Namespace: "monitoring"}, "", "sartor", ""),
		"Failed to create ClickHouse client: refusing to read Secret monitoring/creds")
	requireToolError(t, ask(&corev1.SecretReference{Name: "creds", Namespace: "sartor"}, "", "", ""), "controller namespace is unknown")
	requireToolError(t, ask(nil, "k8s.cluster.name", "sartor", ""), "a target cluster is required when the Atelier sets metricsSource.clickhouse.clusterAttribute")
	requireToolError(t, ask(nil, "", "sartor", "cluster-a"), "sets no metricsSource.clickhouse.clusterAttribute")
	assert.Nil(t, got, "nothing was queried")
}
