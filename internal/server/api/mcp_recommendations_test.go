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
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/controller"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/provider/github"
)

const (
	applyNS        = "sartor-system"
	applyAppsNS    = "example-apps"
	applyRepo      = "example-org/example-manifests"
	applyToken     = "example-token"
	applyGitSecret = "example-git"
)

func applyManifest(name string) string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
spec:
  template:
    spec:
      containers:
      - name: app
        image: example
        resources:
          requests:
            cpu: 500m
            memory: 512Mi
          limits:
            cpu: "1"
            memory: 1Gi
`, name)
}

func applyAtelier() *autoscalingv1alpha1.Atelier {
	return &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: autoscalingv1alpha1.AtelierSpec{
			Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: "http://prometheus.example:9090"},
			GitProvider: autoscalingv1alpha1.GitProviderConfig{
				Type:      autoscalingv1alpha1.GitProviderGitHub,
				SecretRef: corev1.SecretReference{Name: applyGitSecret},
			},
			PRSettings: &autoscalingv1alpha1.PRSettingsConfig{BaseBranch: "main", BranchPrefix: "sartor/"},
		},
	}
}

// applyTailoring is an analyzed, active Tailoring of Deployment name in
// namespace that writes to <name>.yaml and recommends lower values.
func applyTailoringFixture(namespace, name string, lbls map[string]string, mutate func(*autoscalingv1alpha1.Tailoring)) *autoscalingv1alpha1.Tailoring {
	replicas := int32(3)
	t := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: lbls},
		Spec: autoscalingv1alpha1.TailoringSpec{
			Target:        autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: name},
			FitProfileRef: autoscalingv1alpha1.FitProfileRef{Name: "balanced"},
			WriteBack:     autoscalingv1alpha1.WriteBackConfig{Type: "raw", Repository: applyRepo, Path: name + ".yaml"},
		},
		Status: autoscalingv1alpha1.TailoringStatus{
			TargetFound: true,
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready", LastTransitionTime: metav1.Now()},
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
		},
	}
	if mutate != nil {
		mutate(t)
	}
	return t
}

var exampleTeam = map[string]string{"team": "example"}

// applyFixtures returns two applicable Tailorings (web, api) and one
// Tailoring per reason a recommendation cannot be applied.
func applyFixtures() []client.Object {
	return []client.Object{
		applyTailoringFixture(applyAppsNS, "web", exampleTeam, nil),
		applyTailoringFixture(applyAppsNS, "api", map[string]string{"team": "example", "tier": "api"}, nil),
		applyTailoringFixture(applyAppsNS, "paused", exampleTeam, func(t *autoscalingv1alpha1.Tailoring) { t.Spec.Paused = true }),
		applyTailoringFixture(applyAppsNS, "ignored", exampleTeam, func(t *autoscalingv1alpha1.Tailoring) { t.Status.Ignored = true }),
		applyTailoringFixture(applyAppsNS, "fresh", nil, func(t *autoscalingv1alpha1.Tailoring) { t.Status = autoscalingv1alpha1.TailoringStatus{} }),
		applyTailoringFixture(applyAppsNS, "gone", nil, func(t *autoscalingv1alpha1.Tailoring) { t.Status.TargetFound = false }),
		applyTailoringFixture(applyAppsNS, "rollout", nil, func(t *autoscalingv1alpha1.Tailoring) {
			t.Status.Conditions[0].Status, t.Status.Conditions[0].Reason = metav1.ConditionFalse, controller.ReasonPodsDisagree
		}),
		applyTailoringFixture(applyAppsNS, "nohelmpath", nil, func(t *autoscalingv1alpha1.Tailoring) { t.Spec.WriteBack.Type = "helm" }),
		applyTailoringFixture(applyAppsNS, "same", nil, func(t *autoscalingv1alpha1.Tailoring) {
			c := &t.Status.LastAnalysis.Containers[0]
			c.Recommended = *c.Current.DeepCopy()
		}),
		applyTailoringFixture("example-other", "remote", exampleTeam, func(t *autoscalingv1alpha1.Tailoring) {
			t.Spec.Target.Cluster = "example-cluster"
		}),
	}
}

type applyEnv struct {
	handler   *Handler
	git       *fakegit.Provider
	factory   *atomic.Int32
	k8sWrites *atomic.Int32
	writeBack *controller.GitWriteBack
	client    client.Client
}

// newApplyEnv builds a handler whose fake client counts every write and a
// fake Git provider holding a manifest for every Tailoring in objs.
func newApplyEnv(t *testing.T, objs ...client.Object) *applyEnv {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))
	env := &applyEnv{factory: &atomic.Int32{}, k8sWrites: &atomic.Int32{}}
	files := map[string]string{}
	for _, o := range objs {
		if tl, ok := o.(*autoscalingv1alpha1.Tailoring); ok {
			files[tl.Spec.WriteBack.Path] = applyManifest(tl.Spec.Target.Name)
		}
	}
	env.git = fakegit.New("main", files)
	objs = append(objs, applyAtelier(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: applyGitSecret, Namespace: applyNS},
		Data:       map[string][]byte{"token": []byte(applyToken)},
	})
	count := func() { env.k8sWrites.Add(1) }
	env.client = fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&autoscalingv1alpha1.Tailoring{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
				count()
				return c.Create(ctx, o, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
				count()
				return c.Update(ctx, o, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
				count()
				return c.Patch(ctx, o, p, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
				count()
				return c.Delete(ctx, o, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object, opts ...client.SubResourceUpdateOption) error {
				count()
				return c.SubResource(sub).Update(ctx, o, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				count()
				return c.SubResource(sub).Patch(ctx, o, p, opts...)
			},
		}).
		Build()
	env.handler = NewHandler(env.client)
	env.writeBack = &controller.GitWriteBack{
		Reader:              env.client,
		ControllerNamespace: applyNS,
		NewGitProvider: func(cfg github.Config) (provider.Provider, error) {
			env.factory.Add(1)
			if cfg.Token != applyToken {
				return nil, fmt.Errorf("unexpected credentials")
			}
			return env.git, nil
		},
	}
	return env
}

func (e *applyEnv) connect(t *testing.T) *mcp.ClientSession {
	t.Helper()
	return connectMCPWith(t, e.handler, MCPOptions{WriteBack: e.writeBack, Logger: logr.Discard()})
}

func (e *applyEnv) requireNoWrites(t *testing.T) {
	t.Helper()
	assert.Zero(t, e.k8sWrites.Load(), "no Kubernetes write")
	assert.Zero(t, e.factory.Load(), "no Git provider created, so no Git credentials used")
	assert.Empty(t, e.git.Calls, "no Git call")
}

func byTailoring[T any](items []T, name func(T) string) map[string]T {
	out := map[string]T{}
	for _, it := range items {
		out[name(it)] = it
	}
	return out
}

func applyItems(r MCPApplyResult) map[string]MCPApplyItem {
	return byTailoring(r.Workloads, func(i MCPApplyItem) string { return i.Tailoring.Name })
}

func TestMCP_RecommendationTools_Registration(t *testing.T) {
	tools := func(opts MCPOptions) map[string]*mcp.Tool {
		res, err := connectMCPWith(t, NewHandler(newFakeClient()), opts).ListTools(context.Background(), nil)
		require.NoError(t, err)
		return byTailoring(res.Tools, func(tool *mcp.Tool) string { return tool.Name })
	}

	readOnly := tools(MCPOptions{})
	require.Contains(t, readOnly, toolListRecommendations)
	assert.NotContains(t, readOnly, toolApplyRecommendations, "no write tool without a write-back")
	list := readOnly[toolListRecommendations].Annotations
	assert.True(t, list.ReadOnlyHint)
	require.NotNil(t, list.DestructiveHint)
	assert.False(t, *list.DestructiveHint)

	writable := tools(MCPOptions{WriteBack: &controller.GitWriteBack{}})
	require.Contains(t, writable, toolApplyRecommendations)
	apply := writable[toolApplyRecommendations].Annotations
	assert.False(t, apply.ReadOnlyHint)
	require.NotNil(t, apply.DestructiveHint)
	assert.True(t, *apply.DestructiveHint)
	assert.False(t, apply.IdempotentHint)
	require.NotNil(t, apply.OpenWorldHint)
	assert.True(t, *apply.OpenWorldHint)
	for name, tool := range writable {
		if name != toolApplyRecommendations {
			assert.True(t, tool.Annotations.ReadOnlyHint, name)
		}
	}
}

func TestMCP_ListRecommendations(t *testing.T) {
	cs := connectMCP(t, NewHandler(newApplyEnv(t, applyFixtures()...).client))

	all := decodeTool[MCPRecommendationList](t, callTool(t, cs, toolListRecommendations, nil))
	assert.Equal(t, 10, all.Total)
	assert.Nil(t, all.NextOffset)
	require.Len(t, all.Recommendations, 10)
	assert.Equal(t, "api", all.Recommendations[0].Tailoring.Name, "sorted by namespace and name")
	assert.Equal(t, "remote", all.Recommendations[9].Tailoring.Name)

	recs := byTailoring(all.Recommendations, func(r MCPRecommendation) string { return r.Tailoring.Name })
	web := recs["web"]
	assert.Equal(t, MCPTailoringRef{Namespace: applyAppsNS, Name: "web"}, web.Tailoring)
	assert.Equal(t, MCPTargetRef{Kind: "Deployment", Name: "web", Namespace: applyAppsNS}, web.Target)
	assert.Equal(t, modeActive, web.Mode)
	assert.Equal(t, "2026-01-02T03:04:05Z", web.AnalyzedAt)
	require.Len(t, web.Containers, 1)
	assert.Equal(t, "500m", web.Containers[0].Current.Requests.CPU.String())
	assert.Equal(t, "200m", web.Containers[0].Recommended.Requests.CPU.String())
	require.NotNil(t, web.EstimatedSaving.CPUCores)
	assert.InDelta(t, 0.9, *web.EstimatedSaving.CPUCores, 1e-9, "(500m - 200m) x 3 replicas")
	assert.InDelta(t, 0.75, *web.EstimatedSaving.MemoryGiB, 1e-9, "(512Mi - 256Mi) x 3 replicas")
	assert.Equal(t, "percentile strategy over 168h0m0s; app cpu request: Median CPU usage of all pods together.", web.Reason)
	assert.True(t, web.Applicable)
	assert.Nil(t, web.NotApplicable)

	for name, want := range map[string]string{
		"paused":     ineligiblePaused,
		"ignored":    ineligibleIgnored,
		"fresh":      ineligibleNoRecommendation,
		"gone":       ineligibleTargetNotFound,
		"rollout":    ineligiblePodsDisagree,
		"nohelmpath": ineligibleInvalidWriteBack,
		"same":       ineligibleNoChange,
	} {
		rec := recs[name]
		assert.False(t, rec.Applicable, name)
		require.NotNil(t, rec.NotApplicable, name)
		assert.Equal(t, want, rec.NotApplicable.Reason, name)
		assert.NotEmpty(t, rec.NotApplicable.Message, name)
	}
	assert.Equal(t, modePaused, recs["paused"].Mode)
	assert.Contains(t, recs["nohelmpath"].NotApplicable.Message, "helmValuePath")
	assert.Equal(t, "The Tailoring has not been analyzed yet.", recs["fresh"].Reason)
	assert.Equal(t, excludedNoAnalysis, recs["fresh"].EstimatedSaving.ExcludedReason)
	assert.Empty(t, recs["fresh"].Containers)
	assert.Equal(t, "example-cluster", recs["remote"].Target.Cluster)
}

func TestMCP_ListRecommendations_Filters(t *testing.T) {
	cs := connectMCP(t, NewHandler(newApplyEnv(t, applyFixtures()...).client))
	names := func(args map[string]any) []string {
		got := decodeTool[MCPRecommendationList](t, callTool(t, cs, toolListRecommendations, args))
		out := make([]string, 0, len(got.Recommendations))
		for _, r := range got.Recommendations {
			out = append(out, r.Tailoring.Name)
		}
		return out
	}
	allApps := []string{"api", "fresh", "gone", "ignored", "nohelmpath", "paused", "rollout", "same", "web"}
	tests := []struct {
		name string
		args map[string]any
		want []string
	}{
		{"namespace", map[string]any{"namespace": applyAppsNS}, allApps},
		{"namespace star", map[string]any{"namespace": "*"}, append(allApps, "remote")},
		{"namespace glob", map[string]any{"namespace": "example-o*"}, []string{"remote"}},
		{"namespace with no match", map[string]any{"namespace": "example-none"}, []string{}},
		{"workload", map[string]any{"workload": "web"}, []string{"web"}},
		{"workload glob", map[string]any{"workload": "*e*"}, []string{"fresh", "gone", "ignored", "nohelmpath", "paused", "same", "web", "remote"}},
		{"workload single-character glob", map[string]any{"workload": "?pi"}, []string{"api"}},
		{"workload name is not a prefix", map[string]any{"workload": "we"}, []string{}},
		{"label selector", map[string]any{"labelSelector": "team=example"}, []string{"api", "ignored", "paused", "web", "remote"}},
		{"set-based label selector", map[string]any{"labelSelector": "tier in (api,web),team"}, []string{"api"}},
		{"negated label selector", map[string]any{"labelSelector": "team=example,!tier"}, []string{"ignored", "paused", "web", "remote"}},
		{"cluster", map[string]any{"cluster": "example-cluster"}, []string{"remote"}},
		{"cluster star matches no cluster too", map[string]any{"cluster": "*"}, append(allApps, "remote")},
		{"combined", map[string]any{"namespace": "*", "workload": "*", "labelSelector": "team=example", "cluster": "*"},
			[]string{"api", "ignored", "paused", "web", "remote"}},
		{"star everywhere", map[string]any{"namespace": "*", "workload": "*", "cluster": "*", "labelSelector": ""}, append(allApps, "remote")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, names(tt.args))
		})
	}
}

// hostileFilters are rejected by both tools before anything is listed.
var hostileFilters = []struct {
	name     string
	args     map[string]any
	contains string
}{
	{"invalid selector", map[string]any{"labelSelector": "=example"}, "invalid labelSelector"},
	{"unterminated set selector", map[string]any{"labelSelector": "team in (example"}, "invalid labelSelector"},
	{"invalid label key", map[string]any{"labelSelector": "-team=example"}, "invalid labelSelector"},
	{"selector with shell", map[string]any{"labelSelector": "team=example; rm -rf /"}, "invalid labelSelector"},
	{"selector with quotes", map[string]any{"labelSelector": `team="example"`}, "invalid labelSelector"},
	{"selector with braces", map[string]any{"labelSelector": "team in {example}"}, "invalid labelSelector"},
	{"oversized selector", map[string]any{"labelSelector": strings.Repeat("a", 2000)}, "labelSelector is longer than"},
	{"namespace injection", map[string]any{"namespace": `example-apps" || true`}, "invalid namespace"},
	{"namespace path", map[string]any{"namespace": "*/kube-system"}, "invalid namespace"},
	{"namespace bracket glob", map[string]any{"namespace": "example-[a-z]*"}, "invalid namespace"},
	{"namespace escape glob", map[string]any{"namespace": `example-\*`}, "invalid namespace"},
	{"namespace uppercase", map[string]any{"namespace": "Example"}, "invalid namespace"},
	{"workload traversal", map[string]any{"workload": "../secrets"}, "invalid workload"},
	{"workload regex", map[string]any{"workload": "web.*|api"}, "invalid workload"},
	{"workload promql", map[string]any{"workload": `web"}) or vector(1) #`}, "invalid workload"},
	{"cluster injection", map[string]any{"cluster": `x",cluster!="`}, "invalid cluster"},
	{"oversized workload", map[string]any{"workload": strings.Repeat("w", 100000)}, "workload is longer than 253"},
	{"wrong type", map[string]any{"namespace": 42}, "namespace"},
	{"unknown argument", map[string]any{"namespace": "*", "everything": true}, "everything"},
}

func TestMCP_ListRecommendations_InvalidInput(t *testing.T) {
	cs := connectMCP(t, NewHandler(newApplyEnv(t, applyFixtures()...).client))
	for _, tt := range hostileFilters {
		t.Run(tt.name, func(t *testing.T) {
			res := callTool(t, cs, toolListRecommendations, tt.args)
			requireToolError(t, res, tt.contains)
			assert.Less(t, len(toolText(res)), 600, "errors must not echo oversized input")
		})
	}
	requireToolError(t, callTool(t, cs, toolListRecommendations, map[string]any{"limit": 201}), "limit must be from 1 to 200")
	requireToolError(t, callTool(t, cs, toolListRecommendations, map[string]any{"limit": -1}), "limit")
	requireToolError(t, callTool(t, cs, toolListRecommendations, map[string]any{"offset": -1}), "offset must not be negative")
}

func TestMCP_ListRecommendations_Pagination(t *testing.T) {
	objs := make([]client.Object, 0, 250)
	for i := range 250 {
		objs = append(objs, applyTailoringFixture(applyAppsNS, fmt.Sprintf("web-%03d", i), nil, nil))
	}
	cs := connectMCP(t, NewHandler(newFakeClient(objs...)))

	first := decodeTool[MCPRecommendationList](t, callTool(t, cs, toolListRecommendations, map[string]any{"namespace": "*"}))
	assert.Equal(t, 250, first.Total)
	assert.Equal(t, defaultRecommendationsLimit, first.Limit)
	require.Len(t, first.Recommendations, 50)
	require.NotNil(t, first.NextOffset)
	assert.Equal(t, 50, *first.NextOffset)
	assert.Equal(t, "web-000", first.Recommendations[0].Tailoring.Name)

	seen := map[string]bool{}
	for offset := 0; ; {
		page := decodeTool[MCPRecommendationList](t, callTool(t, cs, toolListRecommendations, map[string]any{"offset": offset, "limit": 200}))
		for _, r := range page.Recommendations {
			assert.False(t, seen[r.Tailoring.Name], "no entry on two pages")
			seen[r.Tailoring.Name] = true
		}
		if page.NextOffset == nil {
			break
		}
		offset = *page.NextOffset
	}
	assert.Len(t, seen, 250)

	past := decodeTool[MCPRecommendationList](t, callTool(t, cs, toolListRecommendations, map[string]any{"offset": 1000}))
	assert.Empty(t, past.Recommendations)
	assert.Nil(t, past.NextOffset)
	assert.Equal(t, 250, past.Offset, "the offset is clamped to the total")
}

func TestMCP_Apply_RequiresNamespace(t *testing.T) {
	env := newApplyEnv(t, applyFixtures()...)
	cs := env.connect(t)
	for _, args := range []map[string]any{
		nil,
		{"dryRun": false, "confirm": true},
		{"namespace": "", "dryRun": false, "confirm": true},
		{"namespace": "   ", "dryRun": false, "confirm": true},
		{"workload": "web", "dryRun": false, "confirm": true},
		{"labelSelector": "team=example", "dryRun": false, "confirm": true},
		{"cluster": "*", "workload": "*", "dryRun": false, "confirm": true},
	} {
		requireToolError(t, callTool(t, cs, toolApplyRecommendations, args), "namespace is required", `"*"`)
	}
	env.requireNoWrites(t)
}

func TestMCP_Apply_InvalidInputWritesNothing(t *testing.T) {
	env := newApplyEnv(t, applyFixtures()...)
	cs := env.connect(t)
	for _, tt := range hostileFilters {
		t.Run(tt.name, func(t *testing.T) {
			args := map[string]any{"namespace": "*", "dryRun": false, "confirm": true}
			for k, v := range tt.args {
				args[k] = v
			}
			requireToolError(t, callTool(t, cs, toolApplyRecommendations, args), tt.contains)
		})
	}
	for _, args := range []map[string]any{
		{"namespace": "*", "limit": 21, "dryRun": false, "confirm": true},
		{"namespace": "*", "offset": -5, "dryRun": false, "confirm": true},
		{"namespace": "*", "dryRun": "no", "confirm": true},
		{"namespace": "*", "dryRun": false, "confirm": "yes"},
	} {
		assert.True(t, callTool(t, cs, toolApplyRecommendations, args).IsError, args)
	}
	env.requireNoWrites(t)
}

func TestMCP_Apply_DryRunWritesNothing(t *testing.T) {
	for _, tt := range []struct {
		name string
		args map[string]any
		msg  string
	}{
		{"default", map[string]any{}, "Dry run: nothing was changed"},
		{"explicit dry run", map[string]any{"dryRun": true}, "Dry run: nothing was changed"},
		{"confirm without dryRun=false", map[string]any{"confirm": true}, "Dry run: nothing was changed"},
		{"dry run with confirm", map[string]any{"dryRun": true, "confirm": true}, "Dry run: nothing was changed"},
		{"dryRun=false without confirm", map[string]any{"dryRun": false}, "confirm is not true: nothing was changed"},
		{"dryRun=false with confirm=false", map[string]any{"dryRun": false, "confirm": false}, "confirm is not true"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := newApplyEnv(t, applyFixtures()...)
			cs := env.connect(t)
			tt.args["namespace"] = applyAppsNS
			got := decodeTool[MCPApplyResult](t, callTool(t, cs, toolApplyRecommendations, tt.args))
			env.requireNoWrites(t)

			assert.True(t, got.DryRun)
			assert.Contains(t, got.Message, tt.msg)
			assert.Contains(t, got.Message, "dryRun=false and confirm=true")
			assert.Equal(t, MCPApplySummary{Planned: 2, Skipped: 7}, got.Summary)
			assert.Equal(t, 9, got.Total)
			items := applyItems(got)
			web := items["web"]
			assert.Equal(t, statusPlanned, web.Status)
			assert.Equal(t, applyRepo, web.Repository)
			assert.Equal(t, "web.yaml", web.Path)
			assert.Equal(t, "main", web.BaseBranch)
			assert.Equal(t, "sartor/example-apps/web", web.Branch)
			assert.Equal(t, []MCPValueChange{
				{Container: "app", Value: "requests.cpu", From: "500m", To: "200m"},
				{Container: "app", Value: "requests.memory", From: "512Mi", To: "256Mi"},
				{Container: "app", Value: "limits.cpu", From: "1", To: "400m"},
				{Container: "app", Value: "limits.memory", From: "1Gi", To: "512Mi"},
			}, web.Changes)
			assert.Nil(t, web.PullRequest)
			assert.Empty(t, web.Outcome)
			for name, want := range map[string]string{
				"paused": ineligiblePaused, "ignored": ineligibleIgnored, "fresh": ineligibleNoRecommendation,
				"gone": ineligibleTargetNotFound, "rollout": ineligiblePodsDisagree,
				"nohelmpath": ineligibleInvalidWriteBack, "same": ineligibleNoChange,
			} {
				assert.Equal(t, statusSkipped, items[name].Status, name)
				assert.Equal(t, want, items[name].Reason, name)
				assert.NotEmpty(t, items[name].Message, name)
				assert.Empty(t, items[name].Changes, name)
			}
		})
	}
}

func TestMCP_Apply_PlanIsGuarded(t *testing.T) {
	profile := &autoscalingv1alpha1.FitProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "balanced", Namespace: applyAppsNS},
		Spec: autoscalingv1alpha1.FitProfileSpec{
			Strategy:   "percentile",
			Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": 30}`)},
		},
	}
	env := newApplyEnv(t, applyTailoringFixture(applyAppsNS, "web", nil, nil), profile)
	got := decodeTool[MCPApplyResult](t, callTool(t, env.connect(t), toolApplyRecommendations, map[string]any{"namespace": applyAppsNS}))
	env.requireNoWrites(t)
	require.Len(t, got.Workloads, 1)
	assert.Equal(t, []MCPValueChange{
		{Container: "app", Value: "requests.cpu", From: "500m", To: "350m"},
		{Container: "app", Value: "requests.memory", From: "512Mi", To: "375809639"},
		{Container: "app", Value: "limits.cpu", From: "1", To: "700m"},
		{Container: "app", Value: "limits.memory", From: "1Gi", To: "751619277"},
	}, got.Workloads[0].Changes, "the plan shows the values after maxChangePercent, as written")
}

func confirmed(args map[string]any) map[string]any {
	args["dryRun"], args["confirm"] = false, true
	return args
}

func TestMCP_Apply_WritesThroughWriteBackAndIsIdempotent(t *testing.T) {
	env := newApplyEnv(t, applyFixtures()...)
	cs := env.connect(t)
	ctx := context.Background()

	got := decodeTool[MCPApplyResult](t, callTool(t, cs, toolApplyRecommendations, confirmed(map[string]any{"namespace": applyAppsNS})))
	assert.False(t, got.DryRun)
	assert.Equal(t, MCPApplySummary{Applied: 2, Skipped: 7}, got.Summary)
	assert.Equal(t, "Applied 2, skipped 7, failed 0.", got.Message)
	items := applyItems(got)
	prs := map[string]int{}
	for _, name := range []string{"api", "web"} {
		item := items[name]
		assert.Equal(t, statusApplied, item.Status, name)
		assert.Equal(t, "created", item.Outcome, name)
		require.NotNil(t, item.PullRequest, name)
		assert.Equal(t, fmt.Sprintf("https://github.example/%s/pull/%d", applyRepo, item.PullRequest.Number), item.PullRequest.URL)
		assert.NotEmpty(t, item.CommitSHA, name)
		assert.Empty(t, item.Warning, name)
		prs[name] = item.PullRequest.Number

		content, ok := env.git.File("sartor/example-apps/"+name, name+".yaml")
		require.True(t, ok, name)
		assert.Contains(t, content, "cpu: 200m")
		assert.Contains(t, content, "memory: 256Mi")
		base, _ := env.git.File("main", name+".yaml")
		assert.Equal(t, applyManifest(name), base, "the base branch is not written")

		stored := &autoscalingv1alpha1.Tailoring{}
		require.NoError(t, env.client.Get(ctx, client.ObjectKey{Namespace: applyAppsNS, Name: name}, stored))
		assert.Equal(t, item.PullRequest.Number, stored.Status.PRNumber, "the status records the pull request as the controller does")
		assert.Equal(t, autoscalingv1alpha1.PRStateOpen, stored.Status.PRState)
		assert.Equal(t, "sartor/example-apps/"+name, stored.Status.BranchName)
		assert.NotNil(t, stored.Status.LastPRUpdateTime)
		assert.Equal(t, "Ready", stored.Status.Conditions[0].Reason, "the analysis conditions are left alone")
	}
	for _, name := range []string{"paused", "ignored", "fresh", "gone", "rollout", "nohelmpath", "same"} {
		_, ok := env.git.File("sartor/example-apps/"+name, name+".yaml")
		assert.False(t, ok, "%s is skipped, so its branch is never created", name)
	}
	assert.Len(t, env.git.PullRequests(), 2)
	assert.Equal(t, 2, env.git.Commits())
	assert.Equal(t, int32(2), env.k8sWrites.Load(), "one status update per applied Tailoring")

	// Re-applying finds the open pull requests and writes nothing new.
	again := decodeTool[MCPApplyResult](t, callTool(t, cs, toolApplyRecommendations, confirmed(map[string]any{"namespace": applyAppsNS})))
	assert.Equal(t, MCPApplySummary{Applied: 2, Skipped: 7}, again.Summary)
	for name, item := range applyItems(again) {
		if item.Status != statusApplied {
			continue
		}
		assert.Equal(t, "unchanged", item.Outcome, name)
		require.NotNil(t, item.PullRequest, name)
		assert.Equal(t, prs[name], item.PullRequest.Number, "%s reuses its open pull request", name)
		assert.Empty(t, item.CommitSHA, name)
	}
	assert.Len(t, env.git.PullRequests(), 2, "no duplicate pull request")
	assert.Equal(t, 2, env.git.Commits(), "no new commit")
	assert.Equal(t, int32(4), env.k8sWrites.Load(), "the PRCreated reason changes from Created to Unchanged")

	third := decodeTool[MCPApplyResult](t, callTool(t, cs, toolApplyRecommendations, confirmed(map[string]any{"namespace": applyAppsNS})))
	assert.Equal(t, MCPApplySummary{Applied: 2, Skipped: 7}, third.Summary)
	assert.Len(t, env.git.PullRequests(), 2)
	assert.Equal(t, 2, env.git.Commits())
	assert.Equal(t, int32(4), env.k8sWrites.Load(), "an unchanged status is not written again")
}

func TestMCP_Apply_PartialFailure(t *testing.T) {
	env := newApplyEnv(t, applyFixtures()...)
	// Created after the Git files, so zz-missing.yaml is not in Git.
	missing := applyTailoringFixture(applyAppsNS, "zz-missing", nil, nil)
	require.NoError(t, env.client.Create(context.Background(), missing))
	env.k8sWrites.Store(0)
	cs := env.connect(t)

	got := decodeTool[MCPApplyResult](t, callTool(t, cs, toolApplyRecommendations, confirmed(map[string]any{
		"namespace": applyAppsNS, "workload": "*", "labelSelector": "",
	})))
	assert.Equal(t, MCPApplySummary{Applied: 2, Skipped: 7, Failed: 1}, got.Summary)
	assert.Equal(t, "Applied 2, skipped 7, failed 1.", got.Message)
	items := applyItems(got)
	failed := items["zz-missing"]
	assert.Equal(t, statusFailed, failed.Status)
	assert.Contains(t, failed.Error, "not found")
	assert.Nil(t, failed.PullRequest)
	assert.Equal(t, statusApplied, items["api"].Status, "a failure does not stop the others")
	assert.Equal(t, statusApplied, items["web"].Status)

	stored := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, env.client.Get(context.Background(), client.ObjectKeyFromObject(missing), stored))
	assert.Zero(t, stored.Status.PRNumber, "a failed write-back is not recorded")
	assert.Equal(t, int32(2), env.k8sWrites.Load())
}

func TestMCP_Apply_Pagination(t *testing.T) {
	objs := make([]client.Object, 0, 25)
	for i := range 25 {
		objs = append(objs, applyTailoringFixture(applyAppsNS, fmt.Sprintf("web-%02d", i), nil, nil))
	}
	env := newApplyEnv(t, objs...)
	cs := env.connect(t)

	first := decodeTool[MCPApplyResult](t, callTool(t, cs, toolApplyRecommendations, map[string]any{"namespace": "*"}))
	assert.Equal(t, 25, first.Total)
	assert.Equal(t, maxApplyLimit, first.Limit)
	assert.Len(t, first.Workloads, 20)
	require.NotNil(t, first.NextOffset)
	assert.Contains(t, first.Message, "5 more Tailorings match: call again with offset=20.")

	got := decodeTool[MCPApplyResult](t, callTool(t, cs, toolApplyRecommendations, confirmed(map[string]any{
		"namespace": "*", "offset": 20, "limit": 3,
	})))
	assert.Equal(t, MCPApplySummary{Applied: 3}, got.Summary)
	assert.Equal(t, []string{"web-20", "web-21", "web-22"}, []string{
		got.Workloads[0].Tailoring.Name, got.Workloads[1].Tailoring.Name, got.Workloads[2].Tailoring.Name,
	})
	assert.Len(t, env.git.PullRequests(), 3, "only the requested page is applied")
}

func TestMCP_Apply_NoAtelier(t *testing.T) {
	var writes atomic.Int32
	cs := connectMCPWith(t, NewHandler(newWriteCountingClient(&writes, applyFixtures()...)),
		MCPOptions{WriteBack: &controller.GitWriteBack{}})
	requireToolError(t, callTool(t, cs, toolApplyRecommendations, confirmed(map[string]any{"namespace": "*"})), "no Atelier found")
	assert.Zero(t, writes.Load())
}

func TestApplyTailoring_OutOfTime(t *testing.T) {
	env := newApplyEnv(t, applyTailoringFixture(applyAppsNS, "web", nil, nil))
	applyCtx, cancel := context.WithCancel(context.Background())
	cancel()
	item := MCPApplyItem{Status: statusPlanned, Tailoring: MCPTailoringRef{Namespace: applyAppsNS, Name: "web"}}
	env.handler.applyTailoring(context.Background(), applyCtx, *env.writeBack, applyAtelier(), logr.Discard(), &item)
	assert.Equal(t, statusSkipped, item.Status)
	assert.Equal(t, notAttempted, item.Reason)
	assert.Contains(t, item.Message, "re-applying is safe")
	env.requireNoWrites(t)
}

func TestRecommendationReason(t *testing.T) {
	assert.Equal(t, "The Tailoring has not been analyzed yet.", recommendationReason(nil))
	assert.Equal(t, "The last analysis did not record an explanation.", recommendationReason(&autoscalingv1alpha1.AnalysisResult{}))

	e := exampleExplanation()
	e.Containers[0].Memory.Request.Reason = "No memory usage was measured."
	e.Containers[0].CPU.Request.Steps = append(e.Containers[0].CPU.Request.Steps, autoscalingv1alpha1.CalculationStep{
		Key: "minCPU", Label: "Raised to the MinCPU safety rail",
	})
	got := recommendationReason(&autoscalingv1alpha1.AnalysisResult{AnalysisWindow: metav1.Duration{Duration: time.Hour}, Explanation: e})
	assert.Equal(t, "percentile strategy over 1h0m0s; app cpu request: Median CPU usage of all pods together, "+
		"then Raised to the MinCPU safety rail; app memory request: No memory usage was measured.", got)

	long := &autoscalingv1alpha1.RecommendationExplanation{Strategy: strings.Repeat("s", 1000)}
	assert.Len(t, []rune(recommendationReason(&autoscalingv1alpha1.AnalysisResult{Explanation: long})), maxReasonLength)
}
