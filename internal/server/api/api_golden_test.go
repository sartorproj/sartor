/*
Copyright 2025 Sartor Authors.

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
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/service"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files in testdata")

// goldenUpstream stands in for Prometheus, OpenCost and Argo CD and records
// what it is asked.
type goldenUpstream struct {
	*httptest.Server
	mu    sync.Mutex
	calls []string
	down  bool
}

func newGoldenUpstream(t *testing.T) *goldenUpstream {
	t.Helper()
	u := &goldenUpstream{}
	u.Server = httptest.NewServer(u)
	t.Cleanup(u.Close)
	return u
}

func (u *goldenUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	values := r.URL.Query()
	for k, v := range form {
		if len(v) > 0 && v[0] != "" {
			values[k] = v
		}
	}
	call := r.Method + " " + r.URL.Path
	for _, k := range slices.Sorted(maps.Keys(values)) {
		call += " " + k + "=" + strings.Join(values[k], ",")
	}
	if strings.HasPrefix(string(body), "{") {
		call += " " + strings.TrimSpace(string(body))
	}
	if token := r.Header.Get("Authorization"); token != "" {
		call += " Authorization: " + token
	}
	u.mu.Lock()
	u.calls = append(u.calls, call)
	down := u.down
	u.mu.Unlock()
	if down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/v1/query"):
		_, _ = io.WriteString(w, goldenSeries(r.URL.Path, values))
	case r.URL.Path == "/allocation":
		_, _ = io.WriteString(w, `{"code":200,"data":[{"example-namespace":{"name":"example-namespace","properties":{"cluster":"example-cluster","namespace":"example-namespace","controller":"web","controllerKind":"deployment"},`+
			`"cpuCores":2,"cpuCoreHours":100,"cpuCost":3,"cpuEfficiency":0.25,"ramBytes":1073741824,"ramByteHours":1073741824000,"ramCost":2,"ramEfficiency":0.5,"pvCost":1,"networkCost":0.5,"loadBalancerCost":0.25,"sharedCost":0.125,"totalCost":6.875,"totalEfficiency":0.375}}]}`)
	case r.URL.Path == "/metrics":
		_, _ = io.WriteString(w, goldenOpenCostMetrics)
	case strings.HasSuffix(r.URL.Path, "/api/v1/applications"):
		_, _ = io.WriteString(w, `{"items":[`+goldenApplication+`]}`)
	case strings.HasSuffix(r.URL.Path, "/sync"):
		_, _ = io.WriteString(w, `{"status":{"operationState":{"phase":"Running","message":"started"}}}`)
	case strings.HasSuffix(r.URL.Path, "/applications/web"):
		_, _ = io.WriteString(w, goldenApplication)
	default:
		http.NotFound(w, r)
	}
}

// goldenSeries answers a range query with values that fall with the age of a
// point, and an instant query with one value.
func goldenSeries(path string, values url.Values) string {
	query := values.Get("query")
	value := 0.25
	if query == "vector(1)" {
		return `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[0,"1"]}]}}`
	}
	if strings.Contains(query, "memory") {
		value = 300 * 1024 * 1024
	}
	if !strings.HasSuffix(path, "query_range") {
		return fmt.Sprintf(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"container":"app"},"value":[0,"%g"]}]}}`, value)
	}
	start, _ := strconv.ParseFloat(values.Get("start"), 64)
	end, _ := strconv.ParseFloat(values.Get("end"), 64)
	step, _ := strconv.ParseFloat(values.Get("step"), 64)
	now := float64(time.Now().Unix())
	var points []string
	for i := 0; step > 0 && start+float64(i)*step <= end; i++ {
		at := start + float64(i)*step
		// By age, because the server splits long queries at full hours.
		age := int(math.Floor((now - at) / step))
		points = append(points, fmt.Sprintf(`[%f,"%g"]`, at, value*(1+float64(24-age%24)/24)))
	}
	return `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"container":"app"},"values":[` + strings.Join(points, ",") + `]}]}}`
}

const (
	goldenApplication = `{"metadata":{"name":"web","namespace":"argocd","labels":{"team":"example"}},` +
		`"spec":{"project":"default","source":{"repoURL":"https://github.com/example-org/example-manifests","path":"web","targetRevision":"main"},"destination":{"namespace":"example-namespace"}},` +
		`"status":{"sync":{"status":"Synced"},"health":{"status":"Healthy"},"resources":[{"kind":"Deployment","namespace":"example-namespace","name":"web"}]}}`
	goldenOpenCostMetrics = `container_cpu_allocation{container="app",namespace="example-namespace",node="node-1",pod="web-1"} 2
container_memory_allocation_bytes{container="app",namespace="example-namespace",node="node-1",pod="web-1"} 1073741824
kube_node_status_capacity_cpu_cores{node="node-1"} 4
kube_node_status_capacity_memory_bytes{node="node-1"} 17179869184
node_cpu_hourly_cost{instance="node-1",node="node-1"} 0.03
node_ram_hourly_cost{instance="node-1",node="node-1"} 0.004
node_total_hourly_cost{instance="node-1",node="node-1"} 0.2
pv_hourly_cost{persistentvolume="pv-1"} 0.01
kubecost_load_balancer_cost{namespace="example-namespace",service_name="web"} 0.025
`
)

// goldenFleet covers what the endpoints and tools tell apart: applicable
// recommendations, paused, retargeted, deleted and unanalyzed Tailorings,
// autoscalers and written changes.
func goldenFleet(upstream string) []client.Object {
	atelier := recAtelier()
	atelier.Spec.Prometheus = autoscalingv1alpha1.PrometheusConfig{URL: upstream, ClusterLabel: "cluster"}
	atelier.Spec.Pricing = &autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "eu-west-1"}
	atelier.Spec.OpenCost = &autoscalingv1alpha1.OpenCostConfig{Enabled: true, URL: upstream}
	atelier.Spec.ArgoCD = &autoscalingv1alpha1.ArgoCDConfig{
		Enabled: true, ServerURL: upstream, SecretRef: &corev1.SecretReference{Name: "example-argocd-token", Namespace: recCredentialsNS},
	}
	atelier.Status = autoscalingv1alpha1.AtelierStatus{PrometheusConnected: true, ManagedTailorings: 4}
	profile := &autoscalingv1alpha1.FitProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "example-profile", Namespace: recNamespace},
		Spec: autoscalingv1alpha1.FitProfileSpec{
			Strategy: "percentile", DisplayName: "Example", Description: "For examples.",
			Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent":50}`)},
		},
	}
	return []client.Object{
		atelier, recSecret(), profile,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "example-argocd-token", Namespace: recCredentialsNS},
			Data:       map[string][]byte{"token": []byte("example-argocd-token")},
		},
		recTailoring("", "web", observed, func(t *autoscalingv1alpha1.Tailoring) {
			t.Name = "web"
			t.Status.Provisioning = autoscalingv1alpha1.ProvisioningOver
			t.Status.Autoscalers = []autoscalingv1alpha1.DetectedAutoscaler{{
				Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", UtilizationResources: []string{"cpu"},
			}}
			t.Status.Changes = []autoscalingv1alpha1.ChangeRecord{
				verifiedChange(12, time.Now().Add(-72*time.Hour)),
				verifiedChange(3, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
			}
		}),
		recTailoring(recClusterA, "api", observed),
		recTailoring(recClusterB, "worker", observed, func(t *autoscalingv1alpha1.Tailoring) { t.Spec.Paused = true }),
		recTailoring(recClusterB, "renamed", observed, func(t *autoscalingv1alpha1.Tailoring) {
			t.Generation, t.Spec.Target.Name = 2, "other"
		}),
		recTailoring(recClusterC, "deleted", observed, gone),
		recTailoring(recClusterC, "pending", func(t *autoscalingv1alpha1.Tailoring) { t.Status = autoscalingv1alpha1.TailoringStatus{} }),
	}
}

var (
	rfc3339Time = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)`)
	numbers     = regexp.MustCompile(`[\[{](\s+("\w+": )?(-?[\d.e+-]+|null),?)+\s+[\]}]`)
	unixTime    = regexp.MustCompile(`\b1\d{9}(\d{3})?(\.\d+)?\b`)
)

// goldenText replaces the address of the upstream and every time around now.
func (u *goldenUpstream) goldenText(s string) string {
	recent := func(at time.Time) bool { return time.Since(at).Abs() < 60*24*time.Hour }
	s = strings.ReplaceAll(s, u.URL, "http://upstream.example")
	s = rfc3339Time.ReplaceAllStringFunc(s, func(v string) string {
		if at, err := time.Parse(time.RFC3339Nano, v); err == nil && recent(at) {
			return "<time>"
		}
		return v
	})
	return unixTime.ReplaceAllStringFunc(s, func(v string) string {
		seconds, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return v
		}
		if seconds > 1e12 {
			seconds /= 1000
		}
		if recent(time.Unix(int64(seconds), 0)) {
			return "0"
		}
		return v
	})
}

// taken returns the calls since the last time, in a stable order.
func (u *goldenUpstream) taken() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	calls := make([]string, len(u.calls))
	for i, c := range u.calls {
		calls[i] = u.goldenText(c)
	}
	slices.Sort(calls)
	u.calls = nil
	return calls
}

func (u *goldenUpstream) assertGolden(t *testing.T, name string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	var generic any
	require.NoError(t, json.Unmarshal([]byte(u.goldenText(string(raw))), &generic))
	got, err := json.MarshalIndent(generic, "", " ")
	require.NoError(t, err)
	got = numbers.ReplaceAllFunc(got, func(list []byte) []byte { return []byte(strings.Join(strings.Fields(string(list)), " ")) })
	got = append(got, '\n')
	path := filepath.Join("testdata", "golden", name+".json")
	if *updateGolden {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, got, 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
}

func newGoldenEnv(t *testing.T) (*goldenUpstream, *recEnv) {
	t.Helper()
	u := newGoldenUpstream(t)
	env := newRecEnv(t, goldenFleet(u.URL)...)
	env.h.SetControllerNamespace(recCredentialsNS)
	return u, env
}

func TestGolden_Discovery(t *testing.T) {
	u := newGoldenUpstream(t)
	atelier := goldenFleet(u.URL)[0]
	h := NewHandler(readOnlyClient(t, atelier, discoveryDeployment(recNamespace, "web"), discoveryDeployment("other", "web")))
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	h.StartDiscovery(ctx, service.DiscoveryOptions{Interval: time.Hour, Namespaces: []string{recNamespace}, Cluster: recClusterA})
	var report any
	require.Eventually(t, func() bool {
		status, err := h.service.Discovery()
		if err != nil || status.Report == nil {
			return false
		}
		content, err := json.Marshal(status.Report)
		return err == nil && json.Unmarshal(content, &report) == nil
	}, 10*time.Second, 10*time.Millisecond)
	u.assertGolden(t, "discovery", map[string]any{"report": report, "upstream": u.taken()})
}

// TestGolden_MCP compares the tools, their answers and what they write with
// testdata/golden/mcp-*.json.
func TestGolden_MCP(t *testing.T) {
	type answer struct {
		Tool     string         `json:"tool"`
		Args     map[string]any `json:"args,omitempty"`
		Error    string         `json:"error,omitempty"`
		Result   any            `json:"result,omitempty"`
		Upstream []string       `json:"upstream,omitempty"`
	}
	type call struct {
		tool string
		args map[string]any
	}
	run := func(t *testing.T, u *goldenUpstream, s *recSession, calls []call) []answer {
		out := make([]answer, 0, len(calls))
		for _, c := range calls {
			res := callTool(t, s.session(), c.tool, c.args)
			a := answer{Tool: c.tool, Args: c.args, Result: res.StructuredContent, Upstream: u.taken()}
			if res.IsError {
				a.Error, a.Result = toolText(res), nil
			}
			out = append(out, a)
		}
		return out
	}
	name := func(name string) map[string]any { return map[string]any{"namespace": recNamespace, "name": name} }
	write := func(kv ...any) map[string]any {
		args := map[string]any{"dryRun": false, "confirm": true}
		for i := 0; i+1 < len(kv); i += 2 {
			args[kv[i].(string)] = kv[i+1]
		}
		return args
	}

	t.Run("tools", func(t *testing.T) {
		u, env := newGoldenEnv(t)
		tools := map[string]any{}
		for access, s := range map[string]*recSession{"read-only": {t: t, cs: connectMCP(t, env.h)}, "with writes": env.connect(t)} {
			res, err := s.session().ListTools(context.Background(), nil)
			require.NoError(t, err)
			tools[access] = res.Tools
			tools[access+" instructions"] = s.session().InitializeResult().Instructions
		}
		u.assertGolden(t, "mcp-tools", tools)
	})
	t.Run("read", func(t *testing.T) {
		u, env := newGoldenEnv(t)
		metric := func(kv ...any) map[string]any {
			args := map[string]any{"namespace": recNamespace, "workload": "api", "cluster": recClusterA, "container": "app", "resource": "cpu", "window": "30m"}
			for i := 0; i+1 < len(kv); i += 2 {
				args[kv[i].(string)] = kv[i+1]
			}
			return args
		}
		u.assertGolden(t, "mcp-read", run(t, u, env.connect(t), []call{
			{"list_tailorings", nil}, {"list_tailorings", map[string]any{"namespace": "none"}},
			{"get_tailoring", name("web")}, {"get_tailoring", name("renamed-" + recClusterB)}, {"get_tailoring", name("missing")}, {"get_tailoring", name("../x")},
			{"get_workload_metrics", metric()}, {"get_workload_metrics", metric("aggregation", "sum", "resource", "memory")},
			{"get_workload_metrics", metric("aggregation", "none")}, {"get_workload_metrics", metric("window", "9000h")}, {"get_workload_metrics", metric("kind", "Node")}, {"get_workload_metrics", metric("cluster", "")},
			{"get_savings_summary", nil}, {"get_savings_summary", map[string]any{"cpuPricePerCoreHour": 0.03, "memPricePerGiBHour": 0.004}},
			{"get_savings_summary", map[string]any{"cpuPricePerCoreHour": -1}},
			{"list_recommendations", nil}, {"list_recommendations", map[string]any{"cluster": "*-a"}}, {"list_recommendations", map[string]any{"labelSelector": "a b"}},
			{"list_recommendations", map[string]any{"limit": 1}}, {"list_recommendations", map[string]any{"limit": -1}}, {"list_recommendations", map[string]any{"cluster": "["}},
			{"get_gpu_report", nil},
		}))
		env.requireNoWrites(t)
	})
	t.Run("apply", func(t *testing.T) {
		u, env := newGoldenEnv(t)
		answers := run(t, u, env.connect(t), []call{
			{"apply_recommendations", nil},
			{"apply_recommendations", map[string]any{"namespace": "*"}},
			{"apply_recommendations", map[string]any{"namespace": "*", "dryRun": false}},
			{"apply_recommendations", write("namespace", "*", "offset", 9)},
			{"apply_recommendations", write("workload", "web")},
			{"apply_recommendations", write("namespace", "*")},
			{"apply_recommendations", write("workload", "none")},
		})
		stored := map[string]any{}
		tailorings := &autoscalingv1alpha1.TailoringList{}
		require.NoError(t, env.client.List(context.Background(), tailorings))
		for _, tl := range tailorings.Items {
			tl.Status.LastAnalysis = nil
			stored[tl.Name] = tl.Status
		}
		files := map[string][]string{}
		for _, tl := range tailorings.Items {
			if tl.Status.BranchName != "" {
				content, _ := env.git.File(tl.Status.BranchName, tl.Spec.WriteBack.Path)
				files[tl.Status.BranchName] = strings.Split(content, "\n")
			}
		}
		u.assertGolden(t, "mcp-apply", map[string]any{
			"answers": answers, "git": env.git.Calls, "pullRequests": env.git.PullRequests(), "files": files, "status": stored, "writes": env.writes.Load(),
		})
	})
	t.Run("apply fails", func(t *testing.T) {
		u, env := newGoldenEnv(t)
		env.failStatusFor["web"] = true
		calls := []call{{"apply_recommendations", write("workload", "web")}}
		answers := run(t, u, env.connect(t), calls)
		options := env.writeOptions()
		options.NewGitProvider = func(provider.Config) (provider.Provider, error) { return nil, errors.New("bad credentials") }
		answers = append(answers, run(t, u, &recSession{t: t, cs: connectMCPWithWrites(t, env.h, options)}, calls)...)
		u.assertGolden(t, "mcp-apply-fails", map[string]any{"answers": answers, "git": env.git.Calls})
	})
}
