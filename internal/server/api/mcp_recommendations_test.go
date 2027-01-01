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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

const (
	recCredentialsNS = "sartor-system"
	recNamespace     = "example-namespace"
	recRepository    = "example-org/example-manifests"
	recClusterA      = "example-cluster-a"
	recClusterB      = "example-cluster-b"
	recClusterC      = "example-cluster-c"
)

var recClusters = []string{recClusterA, recClusterB, recClusterC}

// recManifest is the Git file of one workload, with the requests and
// limits recTailoring reports as current.
func recManifest(name string) string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
spec:
  template:
    spec:
      containers:
      - name: app
        resources:
          requests:
            cpu: 500m
            memory: 512Mi
          limits:
            cpu: "1"
            memory: 1Gi
`, name)
}

func recPath(cluster, workload string) string {
	return cluster + "/" + workload + ".yaml"
}

// recTailoring returns an analyzed Tailoring of the Deployment workload in
// cluster, recommending 200m/256Mi requests and 400m/512Mi limits for 500m/512Mi
// requests and 1/1Gi limits.
func recTailoring(cluster, workload string, mutate ...func(*autoscalingv1alpha1.Tailoring)) *autoscalingv1alpha1.Tailoring {
	replicas := int32(2)
	t := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{
			Name: workload + "-" + cluster, Namespace: recNamespace,
			Labels: map[string]string{"team": "example"},
		},
		Spec: autoscalingv1alpha1.TailoringSpec{
			Target:        autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: workload, Cluster: cluster},
			FitProfileRef: autoscalingv1alpha1.FitProfileRef{Name: "example-profile"},
			WriteBack: autoscalingv1alpha1.WriteBackConfig{
				Type: autoscalingv1alpha1.WriteBackTypeRaw, Repository: recRepository, Path: recPath(cluster, workload),
			},
		},
		Status: autoscalingv1alpha1.TailoringStatus{
			TargetFound: true,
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
	for _, m := range mutate {
		m(t)
	}
	return t
}

func recAtelier() *autoscalingv1alpha1.Atelier {
	return &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: autoscalingv1alpha1.AtelierSpec{
			Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: "http://prometheus.example.invalid"},
			GitProvider: autoscalingv1alpha1.GitProviderConfig{
				Type:      autoscalingv1alpha1.GitProviderGitHub,
				SecretRef: corev1.SecretReference{Name: "example-git-token"},
			},
			PRSettings: &autoscalingv1alpha1.PRSettingsConfig{BaseBranch: "main", BranchPrefix: "sartor/"},
		},
	}
}

func recSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "example-git-token", Namespace: recCredentialsNS},
		Data:       map[string][]byte{"token": []byte("example-token")},
	}
}

// recEnv is a server with apply_recommendations backed by a fake Kubernetes
// client that counts writes and an in-memory Git provider.
type recEnv struct {
	writes    atomic.Int32
	providers atomic.Int32
	git       *fakegit.Provider
	client    client.Client
	h         *Handler
	// failStatusFor makes status updates of these Tailorings fail.
	failStatusFor map[string]bool
}

func newRecEnv(t *testing.T, objs ...client.Object) *recEnv {
	t.Helper()
	env := &recEnv{failStatusFor: map[string]bool{}}
	files := map[string]string{}
	for _, o := range objs {
		if tl, ok := o.(*autoscalingv1alpha1.Tailoring); ok {
			files[tl.Spec.WriteBack.Path] = recManifest(tl.Spec.Target.Name)
		}
	}
	env.git = fakegit.New("main", files)

	scheme := runtime.NewScheme()
	require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	count := func() { env.writes.Add(1) }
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
				if env.failStatusFor[o.GetName()] {
					return errors.New("status update rejected")
				}
				return c.SubResource(sub).Update(ctx, o, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				count()
				return c.SubResource(sub).Patch(ctx, o, p, opts...)
			},
		}).
		Build()
	env.h = NewHandler(env.client)
	return env
}

func (e *recEnv) writeOptions() *service.ApplyOptions {
	return &service.ApplyOptions{
		ControllerNamespace: recCredentialsNS,
		WorkloadSource:      engine.WorkloadSourceKubernetes,
		NewGitProvider: func(cfg provider.Config) (provider.Provider, error) {
			e.providers.Add(1)
			if string(cfg.Secret["token"]) != "example-token" {
				return nil, errors.New("unexpected credentials")
			}
			return e.git, nil
		},
	}
}

func (e *recEnv) connect(t *testing.T) *recSession {
	t.Helper()
	return &recSession{t: t, cs: connectMCPWithWrites(t, e.h, e.writeOptions())}
}

func (e *recEnv) requireNoWrites(t *testing.T) {
	t.Helper()
	assert.Zero(t, e.writes.Load(), "no Kubernetes write may happen")
	assert.Zero(t, e.providers.Load(), "no Git provider may be created")
	assert.Empty(t, e.git.Calls, "no Git call may happen")
}

type recSession struct {
	t  *testing.T
	cs *mcp.ClientSession
}

func (s *recSession) list(args map[string]any) service.RecommendationList {
	s.t.Helper()
	return decodeTool[service.RecommendationList](s.t, callTool(s.t, s.session(), toolListRecommendations, args))
}

func (s *recSession) apply(args map[string]any) service.ApplyResult {
	s.t.Helper()
	return decodeTool[service.ApplyResult](s.t, callTool(s.t, s.session(), toolApplyRecommendations, args))
}

func (s *recSession) session() *mcp.ClientSession {
	return s.cs
}

func clustersOf(recs []service.Recommendation) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Cluster+"/"+r.Target.Name)
	}
	return out
}

func recFleet() []client.Object {
	objs := make([]client.Object, 0, 2+len(recClusters)+3)
	objs = append(objs, recAtelier(), recSecret())
	for _, c := range recClusters {
		objs = append(objs, recTailoring(c, "web"))
	}
	objs = append(objs,
		recTailoring(recClusterA, "api", func(t *autoscalingv1alpha1.Tailoring) { t.Labels = map[string]string{"team": "other"} }),
		recTailoring(recClusterB, "worker", func(t *autoscalingv1alpha1.Tailoring) {
			t.Spec.Paused = true
			t.Spec.Target.Namespace = "example-jobs"
		}),
		recTailoring("", "web", func(t *autoscalingv1alpha1.Tailoring) {
			t.Name = "web-unclustered"
			t.Labels = nil
		}),
	)
	return objs
}

func TestMCP_ListRecommendations_Filters(t *testing.T) {
	env := newRecEnv(t, recFleet()...)
	s := env.connect(t)

	tests := []struct {
		name string
		args map[string]any
		want []string
	}{
		{"no filter lists all clusters", nil, []string{
			"/web", "example-cluster-a/api", "example-cluster-a/web", "example-cluster-b/worker", "example-cluster-b/web", "example-cluster-c/web",
		}},
		{"one cluster", map[string]any{"cluster": recClusterA}, []string{"example-cluster-a/api", "example-cluster-a/web"}},
		{"cluster glob", map[string]any{"cluster": "*-b"}, []string{"example-cluster-b/worker", "example-cluster-b/web"}},
		{"cluster class glob", map[string]any{"cluster": "example-cluster-[ac]"}, []string{
			"example-cluster-a/api", "example-cluster-a/web", "example-cluster-c/web",
		}},
		{"cluster * includes Tailorings without a cluster", map[string]any{"cluster": "*"}, []string{
			"/web", "example-cluster-a/api", "example-cluster-a/web", "example-cluster-b/worker", "example-cluster-b/web", "example-cluster-c/web",
		}},
		{"workload alone matches it in every cluster", map[string]any{"workload": "web"}, []string{
			"/web", "example-cluster-a/web", "example-cluster-b/web", "example-cluster-c/web",
		}},
		{"workload glob", map[string]any{"workload": "w*r"}, []string{"example-cluster-b/worker"}},
		{"workload in clusters", map[string]any{"workload": "web", "cluster": "example-cluster-?"}, []string{
			"example-cluster-a/web", "example-cluster-b/web", "example-cluster-c/web",
		}},
		{"namespace is the target namespace", map[string]any{"namespace": "example-jobs"}, []string{"example-cluster-b/worker"}},
		{"namespace glob", map[string]any{"namespace": "example-j*"}, []string{"example-cluster-b/worker"}},
		{"namespace * matches every namespace", map[string]any{"namespace": "*"}, []string{
			"/web", "example-cluster-a/api", "example-cluster-a/web", "example-cluster-b/worker", "example-cluster-b/web", "example-cluster-c/web",
		}},
		{"label selector", map[string]any{"labelSelector": "team=example"}, []string{
			"example-cluster-a/web", "example-cluster-b/worker", "example-cluster-b/web", "example-cluster-c/web",
		}},
		{"set-based selector", map[string]any{"labelSelector": "team in (other)"}, []string{"example-cluster-a/api"}},
		{"selector without the label", map[string]any{"labelSelector": "!team"}, []string{"/web"}},
		{"all filters", map[string]any{"cluster": "*a", "namespace": recNamespace, "workload": "*", "labelSelector": "team"}, []string{
			"example-cluster-a/api", "example-cluster-a/web",
		}},
		{"no match", map[string]any{"cluster": "example-cluster-z"}, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := s.list(tt.args)
			assert.Equal(t, tt.want, clustersOf(got.Recommendations))
			assert.Equal(t, len(tt.want), got.Total)
			assert.True(t, got.ApplyEnabled)
		})
	}
	env.requireNoWrites(t)
}

func TestMCP_ListRecommendations_Content(t *testing.T) {
	env := newRecEnv(t,
		recTailoring(recClusterA, "web", func(t *autoscalingv1alpha1.Tailoring) {
			t.Status.PRNumber, t.Status.PRUrl, t.Status.PRState = 4, "https://github.example/pull/4", autoscalingv1alpha1.PRStateOpen
		}),
		recTailoring(recClusterA, "paused", func(t *autoscalingv1alpha1.Tailoring) { t.Spec.Paused = true }),
		recTailoring(recClusterA, "ignored", func(t *autoscalingv1alpha1.Tailoring) { t.Status.Ignored = true }),
		recTailoring(recClusterA, "pending", func(t *autoscalingv1alpha1.Tailoring) { t.Status = autoscalingv1alpha1.TailoringStatus{} }),
		recTailoring(recClusterA, "gone", func(t *autoscalingv1alpha1.Tailoring) { t.Status.TargetFound = false }),
		recTailoring(recClusterA, "rolling", func(t *autoscalingv1alpha1.Tailoring) {
			t.Status.Conditions = []metav1.Condition{{
				Type: engine.ConditionTypeReady, Status: metav1.ConditionFalse, Reason: engine.ReasonPodsDisagree,
				LastTransitionTime: metav1.Now(),
			}}
		}),
	)
	got := connectMCPWithWrites(t, env.h, nil)
	list := decodeTool[service.RecommendationList](t, callTool(t, got, toolListRecommendations, map[string]any{"cluster": recClusterA}))
	assert.False(t, list.ApplyEnabled, "apply_recommendations is not registered")
	byName := map[string]service.Recommendation{}
	for _, r := range list.Recommendations {
		byName[r.Target.Name] = r
	}

	web := byName["web"]
	assert.Equal(t, recClusterA, web.Cluster)
	assert.Equal(t, service.TailoringRef{Namespace: recNamespace, Name: "web-" + recClusterA}, web.Tailoring)
	assert.Equal(t, service.Target{Kind: "Deployment", Name: "web", Namespace: recNamespace, Cluster: recClusterA}, web.Target)
	require.Len(t, web.Containers, 1)
	assert.Equal(t, "500m", web.Containers[0].Current.Requests.CPU.String())
	assert.Equal(t, "200m", web.Containers[0].Recommended.Requests.CPU.String())
	assert.Equal(t, "512Mi", web.Containers[0].Recommended.Limits.Memory.String())
	require.Len(t, web.Containers[0].Guards, 1)
	assert.Equal(t, autoscalingv1alpha1.GuardRuntimeMemoryCap, web.Containers[0].Guards[0].Guard)
	assert.True(t, web.Containers[0].Guards[0].Clamped)
	assert.Equal(t, []string{"To lower the memory limit, lower --max-old-space-size=384 together with it."}, web.Containers[0].Warnings)
	require.NotNil(t, web.Policy)
	assert.Equal(t, autoscalingv1alpha1.MemoryLimitEqualsRequest, web.Policy.MemoryLimit)
	require.NotNil(t, web.LimitRange)
	assert.Equal(t, []string{"example-limits"}, web.LimitRange.Names)
	require.NotNil(t, web.EstimatedSaving.CPUCores)
	assert.InDelta(t, 0.6, *web.EstimatedSaving.CPUCores, 1e-9, "(500m - 200m) x 2 replicas")
	assert.InDelta(t, 0.5, *web.EstimatedSaving.MemoryGiB, 1e-9, "(512Mi - 256Mi) x 2 replicas")
	assert.Equal(t, "percentile strategy over 168h0m0s; app cpu request from median cpu usage of all pods together", web.Reason)
	assert.True(t, web.Applicable)
	assert.Empty(t, web.NotApplicableReason)
	require.NotNil(t, web.PullRequest)
	assert.Equal(t, 4, web.PullRequest.Number)

	for name, reason := range map[string]string{
		"paused": service.SkipPaused, "ignored": service.SkipIgnored, "pending": service.SkipNoRecommendation, "gone": service.SkipTargetNotFound, "rolling": service.SkipPodsDisagree,
	} {
		r := byName[name]
		assert.False(t, r.Applicable, name)
		assert.Equal(t, reason, r.NotApplicableReason, name)
		assert.NotEmpty(t, r.NotApplicableMessage, name)
	}
	pending := byName["pending"]
	assert.Empty(t, pending.Containers)
	assert.NotNil(t, pending.Containers)
	assert.Equal(t, service.ExcludedNoAnalysis, pending.EstimatedSaving.Unavailable)
	assert.Equal(t, "The Tailoring has not been analyzed yet.", pending.Reason)
	env.requireNoWrites(t)
}

func TestMCP_ListRecommendations_InvalidInput(t *testing.T) {
	env := newRecEnv(t, recFleet()...)
	s := env.connect(t)
	tests := []struct {
		name     string
		args     map[string]any
		contains string
	}{
		{"invalid selector", map[string]any{"labelSelector": "=example"}, "invalid labelSelector"},
		{"glob in selector", map[string]any{"labelSelector": "team=*"}, "invalid labelSelector"},
		{"shell in selector", map[string]any{"labelSelector": "team=$(id)"}, "invalid labelSelector"},
		{"unbalanced selector", map[string]any{"labelSelector": "team in (example"}, "invalid labelSelector"},
		{"selector injection", map[string]any{"labelSelector": "team=example;rm -rf /"}, "invalid labelSelector"},
		{"oversized selector", map[string]any{"labelSelector": strings.Repeat("a", 5000)}, "labelSelector is longer than 1024 characters"},
		{"malformed cluster glob", map[string]any{"cluster": "example-cluster-["}, "invalid cluster pattern"},
		{"malformed workload glob", map[string]any{"workload": "web["}, "invalid workload pattern"},
		{"promql in workload", map[string]any{"workload": `web"} or vector(1) #`}, "invalid workload"},
		{"regex in workload", map[string]any{"workload": "web.+|api"}, "invalid workload"},
		{"path traversal workload", map[string]any{"workload": "../../secrets"}, "invalid workload"},
		{"upper case workload", map[string]any{"workload": "Web"}, "invalid workload"},
		{"shell negation in workload", map[string]any{"workload": "[!a-z]*"}, "invalid workload"},
		{"control character in cluster", map[string]any{"cluster": "example\x00cluster"}, "invalid cluster"},
		{"newline in cluster", map[string]any{"cluster": "example-cluster-a\nexample-cluster-b"}, "invalid cluster"},
		{"oversized cluster", map[string]any{"cluster": strings.Repeat("c", 100000)}, "cluster is longer than 253 characters"},
		{"malformed namespace glob", map[string]any{"namespace": "example-["}, "invalid namespace pattern"},
		{"upper case namespace", map[string]any{"namespace": "Example-*"}, "invalid namespace"},
		{"dot in namespace", map[string]any{"namespace": "example.*"}, "invalid namespace"},
		{"path traversal namespace", map[string]any{"namespace": "../example-other"}, "invalid namespace"},
		{"zero limit", map[string]any{"limit": -1}, "limit must be from 1 to 200"},
		{"limit too high", map[string]any{"limit": 201}, "limit must be from 1 to 200"},
		{"negative offset", map[string]any{"offset": -5}, "offset must not be negative"},
		{"wrong type", map[string]any{"cluster": 7}, "cluster"},
		{"unknown argument", map[string]any{"clusters": "a"}, "clusters"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := callTool(t, s.session(), toolListRecommendations, tt.args)
			requireToolError(t, res, tt.contains)
			assert.Less(t, len(toolText(res)), 600, "errors must not echo oversized input")
		})
	}
	env.requireNoWrites(t)
}

func TestMCP_ListRecommendations_Pagination(t *testing.T) {
	const n = 450
	objs := make([]client.Object, 0, n)
	for i := range n {
		objs = append(objs, recTailoring(recClusters[i%3], fmt.Sprintf("web-%03d", i)))
	}
	env := newRecEnv(t, objs...)
	s := env.connect(t)

	first := s.list(map[string]any{"cluster": "*", "workload": "*"})
	assert.Equal(t, n, first.Total)
	assert.Len(t, first.Recommendations, defaultRecommendationsLimit)
	require.NotNil(t, first.NextOffset)
	assert.Equal(t, defaultRecommendationsLimit, *first.NextOffset)

	seen := map[string]bool{}
	offset := 0
	for pages := 0; ; pages++ {
		require.Less(t, pages, 10)
		page := s.list(map[string]any{"limit": maxRecommendationsLimit, "offset": offset})
		for _, r := range page.Recommendations {
			key := r.Tailoring.Namespace + "/" + r.Tailoring.Name
			assert.False(t, seen[key], "listed twice: %s", key)
			seen[key] = true
		}
		if page.NextOffset == nil {
			break
		}
		offset = *page.NextOffset
	}
	assert.Len(t, seen, n)

	past := s.list(map[string]any{"offset": 1 << 30})
	assert.Equal(t, n, past.Total)
	assert.Empty(t, past.Recommendations)
	assert.Nil(t, past.NextOffset)
	env.requireNoWrites(t)
}

func TestMCP_ApplyRecommendations_RefusesEmptyFilter(t *testing.T) {
	env := newRecEnv(t, recFleet()...)
	s := env.connect(t)
	for _, args := range []map[string]any{
		nil,
		{},
		{"dryRun": false, "confirm": true},
		{"cluster": "", "namespace": "", "workload": "", "labelSelector": ""},
		{"cluster": "*"},
		{"workload": "***"},
		{"namespace": "**"},
		{"cluster": "*", "workload": "*", "labelSelector": "  ", "dryRun": false, "confirm": true},
	} {
		requireToolError(t, callTool(t, s.session(), toolApplyRecommendations, args), "refusing to apply without a filter")
	}
	requireToolError(t, callTool(t, s.session(), toolApplyRecommendations, map[string]any{"labelSelector": "team in example"}), "invalid labelSelector")
	requireToolError(t, callTool(t, s.session(), toolApplyRecommendations, map[string]any{"workload": "web", "offset": -1}),
		"offset must not be negative")
	env.requireNoWrites(t)
}

func TestMCP_ApplyRecommendations_ExplicitAllNamespaces(t *testing.T) {
	env := newRecEnv(t, recFleet()...)
	s := env.connect(t)

	for _, args := range []map[string]any{
		{"namespace": "*"},
		{"namespace": "*", "cluster": "*", "workload": "*", "dryRun": false},
	} {
		got := s.apply(args)
		assert.True(t, got.DryRun, args)
		assert.Equal(t, 6, got.Matched, args)
		assert.Equal(t, 5, got.Planned, args)
		assert.Equal(t, map[string]int{service.SkipPaused: 1}, got.SkippedByReason, args)
		assert.Nil(t, got.NextOffset, args)
	}
	env.requireNoWrites(t)

	got := s.apply(map[string]any{"namespace": "*", "dryRun": false, "confirm": true})
	assert.Equal(t, 5, got.Applied)
	assert.Len(t, env.git.PullRequests(), 5)
}

func TestMCP_ApplyRecommendations_DryRunWritesNothing(t *testing.T) {
	env := newRecEnv(t, recFleet()...)
	s := env.connect(t)
	for _, args := range []map[string]any{
		{"workload": "web"},
		{"workload": "web", "dryRun": true},
		{"workload": "web", "dryRun": true, "confirm": true},
		{"workload": "web", "dryRun": false},
		{"workload": "web", "dryRun": false, "confirm": false},
	} {
		got := s.apply(args)
		assert.True(t, got.DryRun, args)
		assert.Contains(t, got.Message, "nothing was changed", args)
		assert.Equal(t, 4, got.Matched, args)
		assert.Equal(t, 4, got.Planned, args)
		assert.Zero(t, got.Applied, args)
		require.Len(t, got.Workloads, 4, args)
		for _, w := range got.Workloads {
			assert.Equal(t, service.ResultPlanned, w.Result)
			assert.Empty(t, w.PullRequest)
			assert.Equal(t, []service.ResourceChange{
				{Container: "app", Field: "requests", Resource: "cpu", From: "500m", To: "250m"},
				{Container: "app", Field: "requests", Resource: "memory", From: "512Mi", To: "256Mi"},
				{Container: "app", Field: "limits", Resource: "cpu", From: "1", To: "500m"},
				{Container: "app", Field: "limits", Resource: "memory", From: "1Gi", To: "512Mi"},
			}, w.Changes)
		}
	}
	assert.Contains(t, s.apply(map[string]any{"workload": "web", "dryRun": false}).Message, "confirm is not true")
	env.requireNoWrites(t)
}

func TestMCP_ApplyRecommendations_AcrossClusters(t *testing.T) {
	env := newRecEnv(t, recFleet()...)
	s := env.connect(t)

	got := s.apply(map[string]any{"workload": "web", "cluster": "example-cluster-*", "dryRun": false, "confirm": true})
	assert.False(t, got.DryRun)
	assert.Equal(t, 3, got.Applied)
	assert.Zero(t, got.Failed)
	require.Len(t, got.Workloads, 3)
	for i, w := range got.Workloads {
		assert.Equal(t, recClusters[i], w.Cluster)
		assert.Equal(t, service.ResultApplied, w.Result, w.Message)
		assert.Equal(t, "Created", w.Outcome)
		assert.NotEmpty(t, w.CommitSHA)
		require.NotNil(t, w.PullRequest)
		assert.Equal(t, "sartor/"+recNamespace+"/web-"+recClusters[i], w.PullRequest.Branch)
		assert.Contains(t, w.PullRequest.URL, "https://github.example/"+recRepository+"/pull/")
		assert.Empty(t, w.Warning)

		content, ok := env.git.File(w.PullRequest.Branch, recPath(recClusters[i], "web"))
		require.True(t, ok)
		assert.Contains(t, content, "cpu: 250m")
		assert.Contains(t, content, "memory: 256Mi")
		base, _ := env.git.File("main", recPath(recClusters[i], "web"))
		assert.Equal(t, recManifest("web"), base, "the base branch is never written")

		stored := &autoscalingv1alpha1.Tailoring{}
		require.NoError(t, env.client.Get(context.Background(), client.ObjectKey{Namespace: recNamespace, Name: "web-" + recClusters[i]}, stored))
		assert.Equal(t, w.PullRequest.URL, stored.Status.PRUrl, "the pull request is recorded like the controller does")
		assert.Equal(t, autoscalingv1alpha1.PRStateOpen, stored.Status.PRState)
		assert.Equal(t, w.PullRequest.Branch, stored.Status.BranchName)
		assert.NotNil(t, stored.Status.LastPRUpdateTime)
	}
	assert.Len(t, env.git.PullRequests(), 3)
	assert.Equal(t, int32(1), env.providers.Load(), "one Git provider per call")
	unclustered, _ := env.git.File("sartor/"+recNamespace+"/web-unclustered", recPath("", "web"))
	assert.Empty(t, unclustered, "workloads outside the filter are not written")

	// Applying again does not open duplicate pull requests.
	commits := env.git.Commits()
	again := s.apply(map[string]any{"workload": "web", "cluster": "example-cluster-*", "dryRun": false, "confirm": true})
	assert.Equal(t, 3, again.Applied)
	for _, w := range again.Workloads {
		assert.Equal(t, "Unchanged", w.Outcome)
		assert.Empty(t, w.CommitSHA)
		require.NotNil(t, w.PullRequest)
		assert.NotZero(t, w.PullRequest.Number, "the open pull request is reported")
	}
	assert.Len(t, env.git.PullRequests(), 3)
	assert.Equal(t, commits, env.git.Commits())
}

// TestAttack_MCP_ApplyRecommendations_Removed takes away the key of the caller while the first of
// three workloads is written.
func TestAttack_MCP_ApplyRecommendations_Removed(t *testing.T) {
	env := newRecEnv(t, recFleet()...)
	keys := auth.Keys{Secret: map[string]bool{"example-key": true}, Required: true}
	env.git.BeforeCommit = func() { delete(keys.Secret, "example-key") }
	server := httptest.NewServer(auth.Middleware(keys, env.h.MCPHandler("test", env.writeOptions())))
	defer server.Close()
	body := `{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": "apply_recommendations",
		"arguments": {"workload": "web", "cluster": "example-cluster-*", "dryRun": false, "confirm": true}}}`
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer example-key")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	text, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	start := bytes.IndexByte(text, '{')
	require.GreaterOrEqual(t, start, 0, string(text))
	var answer struct {
		Result struct {
			StructuredContent service.ApplyResult `json:"structuredContent"`
		} `json:"result"`
	}
	require.NoError(t, json.NewDecoder(bytes.NewReader(text[start:])).Decode(&answer))

	got := answer.Result.StructuredContent
	assert.Equal(t, 1, got.Applied, "what had begun")
	assert.Equal(t, 2, got.Failed)
	require.Len(t, got.Workloads, 3)
	for _, w := range got.Workloads[1:] {
		assert.Equal(t, service.ResultFailed, w.Result)
		assert.Contains(t, w.Message, "nothing was written: ")
		assert.Nil(t, w.PullRequest)
	}
	assert.Len(t, env.git.PullRequests(), 1)
}

func TestMCP_ApplyRecommendations_Labels(t *testing.T) {
	atelier := recAtelier()
	atelier.Spec.PRSettings.Labels = []string{"automation"}
	apply := map[string]any{"workload": "web", "dryRun": false, "confirm": true}

	env := newRecEnv(t, atelier, recSecret(), recTailoring(recClusterA, "web"))
	got := env.connect(t).apply(apply)
	require.Equal(t, 1, got.Applied, got.Message)
	assert.Empty(t, got.Workloads[0].Warning)
	assert.Equal(t, []string{"automation"}, env.git.PullRequests()[0].Labels)

	env = newRecEnv(t, atelier.DeepCopy(), recSecret(), recTailoring(recClusterA, "web"))
	env.git.LabelErr = errors.New("could not add the labels automation: forbidden")
	got = env.connect(t).apply(apply)
	require.Equal(t, 1, got.Applied, "a label failure does not fail the write-back")
	assert.Zero(t, got.Failed)
	assert.Equal(t, "the pull request was opened, but Sartor could not add the labels automation: forbidden", got.Workloads[0].Warning)
	stored := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, env.client.Get(context.Background(), client.ObjectKeyFromObject(recTailoring(recClusterA, "web")), stored))
	assert.Equal(t, "Pull request #1 was opened, but Sartor could not add the labels automation: forbidden", stored.Status.PRMessage)
}

func TestMCP_ApplyRecommendations_SkipsIneligible(t *testing.T) {
	invalid := recTailoring(recClusterA, "invalid", func(t *autoscalingv1alpha1.Tailoring) { t.Spec.WriteBack.Repository = "not a repository" })
	same := recTailoring(recClusterA, "same", func(t *autoscalingv1alpha1.Tailoring) {
		c := &t.Status.LastAnalysis.Containers[0]
		c.Recommended = *c.Current.DeepCopy()
	})
	env := newRecEnv(t, recAtelier(), recSecret(),
		recTailoring(recClusterA, "web"),
		recTailoring(recClusterA, "paused", func(t *autoscalingv1alpha1.Tailoring) { t.Spec.Paused = true }),
		recTailoring(recClusterA, "ignored", func(t *autoscalingv1alpha1.Tailoring) { t.Status.Ignored = true }),
		recTailoring(recClusterA, "pending", func(t *autoscalingv1alpha1.Tailoring) { t.Status = autoscalingv1alpha1.TailoringStatus{} }),
		recTailoring(recClusterA, "gone", func(t *autoscalingv1alpha1.Tailoring) { t.Status.TargetFound = false }),
		recTailoring(recClusterA, "job", func(t *autoscalingv1alpha1.Tailoring) {
			t.Status.Conditions = append(t.Status.Conditions, metav1.Condition{Type: engine.ConditionTypeReady, Status: metav1.ConditionTrue,
				Reason: engine.ReasonTargetImmutable, Message: "It can't be changed."})
		}),
		invalid, same,
	)
	s := env.connect(t)

	got := s.apply(map[string]any{"cluster": recClusterA, "dryRun": false, "confirm": true})
	assert.Equal(t, 8, got.Matched)
	assert.Equal(t, 1, got.Applied)
	assert.Equal(t, 7, got.Skipped)
	assert.Equal(t, map[string]int{
		service.SkipPaused: 1, service.SkipIgnored: 1, service.SkipNoRecommendation: 1, service.SkipTargetNotFound: 1, service.SkipInvalidWriteBack: 1, service.SkipNoChange: 1,
		service.SkipImmutable: 1,
	}, got.SkippedByReason)
	for _, w := range got.Workloads {
		if w.Target.Name == "web" {
			assert.Equal(t, service.ResultApplied, w.Result)
			continue
		}
		assert.Equal(t, service.ResultSkipped, w.Result, w.Target.Name)
		assert.NotEmpty(t, w.Message, w.Target.Name)
		assert.Empty(t, w.Changes, w.Target.Name)
		assert.Nil(t, w.PullRequest, w.Target.Name)
	}
	assert.Len(t, env.git.PullRequests(), 1, "only the eligible workload is written")
	assert.Equal(t, int32(1), env.writes.Load(), "only the status of the written Tailoring is updated")
}

// TestMCP_ApplyRecommendations_Flux: the tool writes the types for Flux too, but
// not when it is unknown which containers the workload has.
func TestMCP_ApplyRecommendations_Flux(t *testing.T) {
	const release = "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {name: web}\nspec:\n  values:\n    resources: {requests: {cpu: 500m}}\n"
	const kustomization = "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata: {name: apps}\nspec: {}\n"
	for name, tt := range map[string]struct {
		wb         autoscalingv1alpha1.WriteBackConfig
		file       string
		noAnalysis bool
		wantReason string
	}{
		"HelmRelease": {wb: autoscalingv1alpha1.WriteBackConfig{Type: autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, HelmValuePath: "resources"}, file: release},
		"HelmRelease, unknown containers": {wb: autoscalingv1alpha1.WriteBackConfig{Type: autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, HelmValuePath: "resources"},
			file: release, noAnalysis: true, wantReason: service.SkipNoRecommendation},
		"HelmRelease, unknown containers with their paths": {wb: autoscalingv1alpha1.WriteBackConfig{Type: autoscalingv1alpha1.WriteBackTypeFluxHelmRelease,
			Containers: []autoscalingv1alpha1.ContainerValuePath{{Name: "app", ValuePath: "resources"}}}, file: release, noAnalysis: true},
		"Kustomization": {wb: autoscalingv1alpha1.WriteBackConfig{Type: autoscalingv1alpha1.WriteBackTypeFluxKustomization}, file: kustomization},
		"Kustomization, unknown containers": {wb: autoscalingv1alpha1.WriteBackConfig{Type: autoscalingv1alpha1.WriteBackTypeFluxKustomization},
			file: kustomization, noAnalysis: true, wantReason: service.SkipNoRecommendation},
	} {
		t.Run(name, func(t *testing.T) {
			tl := recTailoring(recClusterA, "web")
			wb := &tl.Spec.WriteBack
			wb.Type, wb.HelmValuePath, wb.Containers = tt.wb.Type, tt.wb.HelmValuePath, tt.wb.Containers
			if tt.noAnalysis {
				tl.Status.LastAnalysis.Explanation = nil
			}
			env := newRecEnv(t, recAtelier(), recSecret(), tl)
			env.git.SetFile("main", wb.Path, tt.file)
			s := &recSession{t: t, cs: connectMCPWithWrites(t, env.h, env.writeOptions())}
			got := s.apply(map[string]any{"cluster": recClusterA, "dryRun": false, "confirm": true})
			require.Len(t, got.Workloads, 1)
			assert.Equal(t, tt.wantReason, got.Workloads[0].Reason, got.Workloads[0].Message)
			assert.Len(t, env.git.PullRequests(), map[bool]int{true: 1}[tt.wantReason == ""])
		})
	}
}

// TestMCP_ApplyRecommendations_HelmNeedsOneContainer: the last analysis only
// has values for containers with a recommendation, but a Helm write-back must
// also count the ones without, and the dry run must already report the refusal.
func TestMCP_ApplyRecommendations_HelmNeedsOneContainer(t *testing.T) {
	const values = "resources:\n  requests:\n    cpu: 500m\n    memory: 512Mi\n"
	const refused = "the pods run agent, app; list the other containers in spec.excludeContainers"
	agentRecommended := func(t *autoscalingv1alpha1.Tailoring) {
		c := t.Status.LastAnalysis.Containers[0].DeepCopy()
		c.Name, c.Recommended.Requests.CPU = "agent", qty("10m")
		t.Status.LastAnalysis.Containers = append([]autoscalingv1alpha1.ContainerRecommendation{*c}, t.Status.LastAnalysis.Containers...)
	}
	agentUnmeasured := func(t *autoscalingv1alpha1.Tailoring) {
		ex := t.Status.LastAnalysis.Explanation
		ex.Containers = append(ex.Containers, autoscalingv1alpha1.ContainerExplanation{Name: "agent"})
	}
	excludeAgent := func(t *autoscalingv1alpha1.Tailoring) { t.Spec.ExcludeContainers = []string{"agent"} }
	tests := []struct {
		name        string
		mutate      []func(*autoscalingv1alpha1.Tailoring)
		wantReason  string
		wantMessage string
	}{
		{name: "single container"},
		{name: "two recommendations", mutate: []func(*autoscalingv1alpha1.Tailoring){agentRecommended},
			wantReason: service.SkipInvalidWriteBack, wantMessage: refused},
		{name: "one recommendation but two containers", mutate: []func(*autoscalingv1alpha1.Tailoring){agentUnmeasured},
			wantReason: service.SkipInvalidWriteBack, wantMessage: refused},
		{name: "the other container is excluded", mutate: []func(*autoscalingv1alpha1.Tailoring){agentUnmeasured, excludeAgent}},
		{name: "excluded since the last analysis", mutate: []func(*autoscalingv1alpha1.Tailoring){agentRecommended, excludeAgent}},
		{name: "analysis without an explanation", mutate: []func(*autoscalingv1alpha1.Tailoring){
			func(t *autoscalingv1alpha1.Tailoring) { t.Status.LastAnalysis.Explanation = nil },
		}, wantReason: service.SkipNoRecommendation, wantMessage: "wait for the next analysis"},
	}
	for _, source := range []engine.WorkloadSource{engine.WorkloadSourceKubernetes, engine.WorkloadSourceMetrics} {
		for _, tt := range tests {
			t.Run(string(source)+"/"+tt.name, func(t *testing.T) {
				tl := recTailoring(recClusterA, "web", tt.mutate...)
				tl.Spec.WriteBack.Type, tl.Spec.WriteBack.HelmValuePath = autoscalingv1alpha1.WriteBackTypeHelm, "resources"
				env := newRecEnv(t, recAtelier(), recSecret(), tl)
				env.git.SetFile("main", tl.Spec.WriteBack.Path, values)
				opts := env.writeOptions()
				opts.WorkloadSource = source
				s := &recSession{t: t, cs: connectMCPWithWrites(t, env.h, opts)}

				dry := s.apply(map[string]any{"cluster": recClusterA})
				require.Len(t, dry.Workloads, 1)
				got := s.apply(map[string]any{"cluster": recClusterA, "dryRun": false, "confirm": true})
				require.Len(t, got.Workloads, 1)
				if tt.wantReason != "" {
					for _, w := range []service.ApplyItem{dry.Workloads[0], got.Workloads[0]} {
						assert.Equal(t, service.ResultSkipped, w.Result)
						assert.Equal(t, tt.wantReason, w.Reason)
						assert.Contains(t, w.Message, tt.wantMessage)
					}
					env.requireNoWrites(t)
					return
				}
				assert.Equal(t, service.ResultPlanned, dry.Workloads[0].Result)
				for _, c := range got.Workloads[0].Changes {
					assert.Equal(t, "app", c.Container)
				}
				require.Equal(t, service.ResultApplied, got.Workloads[0].Result, got.Workloads[0].Message)
				content, _ := env.git.File(got.Workloads[0].PullRequest.Branch, tl.Spec.WriteBack.Path)
				assert.Contains(t, content, "cpu: 250m")
			})
		}
	}
}

func TestMCP_ApplyRecommendations_PartialFailure(t *testing.T) {
	wrongKind := recTailoring(recClusterB, "web", func(t *autoscalingv1alpha1.Tailoring) { t.Spec.Target.Kind = "StatefulSet" })
	env := newRecEnv(t, recAtelier(), recSecret(), recTailoring(recClusterA, "web"), wrongKind, recTailoring(recClusterC, "web"))
	env.failStatusFor["web-"+recClusterC] = true
	s := env.connect(t)

	got := s.apply(map[string]any{"workload": "web", "dryRun": false, "confirm": true})
	assert.Equal(t, 2, got.Applied)
	assert.Equal(t, 1, got.Failed)
	assert.Equal(t, "Applied 2, failed 1, skipped 0.", got.Message)
	require.Len(t, got.Workloads, 3)

	assert.Equal(t, service.ResultApplied, got.Workloads[0].Result)
	assert.Empty(t, got.Workloads[0].Warning)

	failed := got.Workloads[1]
	assert.Equal(t, recClusterB, failed.Cluster)
	assert.Equal(t, service.ResultFailed, failed.Result)
	assert.Contains(t, failed.Message, recPath(recClusterB, "web"))
	assert.Nil(t, failed.PullRequest)

	noStatus := got.Workloads[2]
	assert.Equal(t, service.ResultApplied, noStatus.Result, "the pull request exists even though the status was not recorded")
	assert.Contains(t, noStatus.Warning, "status update rejected")
	require.NotNil(t, noStatus.PullRequest)
	assert.NotEmpty(t, noStatus.PullRequest.URL)
	assert.Len(t, env.git.PullRequests(), 2)
}

func TestMCP_ApplyRecommendations_GuardedValues(t *testing.T) {
	profile := &autoscalingv1alpha1.FitProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "example-profile", Namespace: recNamespace},
		Spec: autoscalingv1alpha1.FitProfileSpec{
			Strategy:   "percentile",
			Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": 50}`)},
		},
	}
	atelier := recAtelier()
	atelier.Spec.SafetyRails = &autoscalingv1alpha1.SafetyRailsConfig{MinMemory: qty("300Mi")}
	env := newRecEnv(t, atelier, recSecret(), profile, recTailoring(recClusterA, "web"))
	s := env.connect(t)

	got := s.apply(map[string]any{"cluster": recClusterA})
	require.Len(t, got.Workloads, 1)
	assert.Equal(t, []service.ResourceChange{
		{Container: "app", Field: "requests", Resource: "cpu", From: "500m", To: "250m"},
		{Container: "app", Field: "requests", Resource: "memory", From: "512Mi", To: "300Mi"},
		{Container: "app", Field: "limits", Resource: "cpu", From: "1", To: "500m"},
		{Container: "app", Field: "limits", Resource: "memory", From: "1Gi", To: "512Mi"},
	}, got.Workloads[0].Changes, "the plan shows the values after maxChangePercent and the safety rails")
	env.requireNoWrites(t)
}

func TestMCP_ApplyRecommendations_Limits(t *testing.T) {
	objs := make([]client.Object, 0, 2+service.MaxApplyWorkloads+1+300)
	objs = append(objs, recAtelier(), recSecret())
	for i := range service.MaxApplyWorkloads + 1 {
		objs = append(objs, recTailoring(recClusterA, fmt.Sprintf("web-%02d", i)))
	}
	for i := range 300 {
		objs = append(objs, recTailoring(recClusterB, fmt.Sprintf("paused-%03d", i), func(t *autoscalingv1alpha1.Tailoring) { t.Spec.Paused = true }))
	}
	env := newRecEnv(t, objs...)
	s := env.connect(t)

	plan := s.apply(map[string]any{"cluster": recClusterA})
	assert.Equal(t, service.MaxApplyWorkloads+1, plan.Matched)
	assert.Equal(t, service.MaxApplyWorkloads, plan.Planned)
	require.NotNil(t, plan.NextOffset)
	assert.Equal(t, service.MaxApplyWorkloads, *plan.NextOffset)
	assert.Contains(t, plan.Message, "call again with offset=20")
	env.requireNoWrites(t)

	// Writing in pages: the first call stops after 20 changed workloads,
	// the second one continues from nextOffset.
	args := map[string]any{"labelSelector": "team=example", "dryRun": false, "confirm": true}
	first := s.apply(args)
	assert.Equal(t, service.MaxApplyWorkloads, first.Applied)
	require.NotNil(t, first.NextOffset)
	assert.Equal(t, service.MaxApplyWorkloads, *first.NextOffset)
	assert.Zero(t, first.Skipped, "workloads after the 20th change are not examined")
	assert.Len(t, env.git.PullRequests(), service.MaxApplyWorkloads)

	args["offset"] = *first.NextOffset
	second := s.apply(args)
	assert.Equal(t, service.MaxApplyWorkloads, second.Offset)
	assert.Equal(t, 1, second.Applied)
	assert.Equal(t, 300, second.Skipped)
	assert.Nil(t, second.NextOffset)
	assert.Equal(t, "web-20", second.Workloads[0].Target.Name)
	assert.Len(t, env.git.PullRequests(), service.MaxApplyWorkloads+1)

	again := s.apply(map[string]any{"cluster": recClusterA, "dryRun": false, "confirm": true})
	assert.Equal(t, service.MaxApplyWorkloads, again.Applied, "re-applying a page is safe")
	assert.Len(t, env.git.PullRequests(), service.MaxApplyWorkloads+1, "no duplicate pull requests")
	writes := env.writes.Load()

	skipped := s.apply(map[string]any{"cluster": recClusterB, "dryRun": false, "confirm": true})
	assert.Equal(t, 300, skipped.Matched)
	assert.Equal(t, 300, skipped.Skipped)
	assert.Equal(t, map[string]int{service.SkipPaused: 300}, skipped.SkippedByReason)
	assert.Len(t, skipped.Workloads, service.MaxListedSkips)
	assert.Equal(t, 300-service.MaxListedSkips, skipped.UnlistedSkipped)
	assert.Contains(t, skipped.Message, "Nothing was changed")
	assert.Equal(t, writes, env.writes.Load(), "skipped workloads are not written")
}

func TestMCP_ApplyRecommendations_Errors(t *testing.T) {
	t.Run("no Atelier", func(t *testing.T) {
		env := newRecEnv(t, recTailoring(recClusterA, "web"))
		requireToolError(t, callTool(t, env.connect(t).session(), toolApplyRecommendations, map[string]any{"workload": "web"}), "no Atelier found")
		env.requireNoWrites(t)
	})
	t.Run("Git credentials missing", func(t *testing.T) {
		env := newRecEnv(t, recAtelier(), recTailoring(recClusterA, "web"))
		res := callTool(t, env.connect(t).session(), toolApplyRecommendations, map[string]any{"workload": "web", "dryRun": false, "confirm": true})
		requireToolError(t, res, "nothing was changed", "example-git-token")
		env.requireNoWrites(t)
	})
	t.Run("credentials outside the controller namespace", func(t *testing.T) {
		atelier := recAtelier()
		atelier.Spec.GitProvider.SecretRef.Namespace = "example-other"
		env := newRecEnv(t, atelier, recSecret(), recTailoring(recClusterA, "web"))
		res := callTool(t, env.connect(t).session(), toolApplyRecommendations, map[string]any{"workload": "web", "dryRun": false, "confirm": true})
		requireToolError(t, res, "nothing was changed")
		env.requireNoWrites(t)
	})
}

func TestMCP_RecommendationToolAnnotations(t *testing.T) {
	env := newRecEnv(t)
	res, err := env.connect(t).session().ListTools(context.Background(), nil)
	require.NoError(t, err)
	found := map[string]bool{}
	for _, tool := range res.Tools {
		found[tool.Name] = true
		require.NotNil(t, tool.Annotations, tool.Name)
		if tool.Name != toolApplyRecommendations {
			assert.True(t, tool.Annotations.ReadOnlyHint, tool.Name)
			continue
		}
		assert.False(t, tool.Annotations.ReadOnlyHint)
		require.NotNil(t, tool.Annotations.DestructiveHint)
		assert.True(t, *tool.Annotations.DestructiveHint)
		assert.False(t, tool.Annotations.IdempotentHint)
	}
	assert.True(t, found[toolListRecommendations])
	assert.True(t, found[toolApplyRecommendations])
}

func TestMCP_ApplyRecommendations_SkipsContainersThatRanShort(t *testing.T) {
	atelier := recAtelier()
	atelier.Spec.SafetyRails = &autoscalingv1alpha1.SafetyRailsConfig{MaxMemory: qty("256Mi")}
	env := newRecEnv(t, atelier, recSecret(), recTailoring(recClusterA, "web", func(t *autoscalingv1alpha1.Tailoring) {
		c := &t.Status.LastAnalysis.Explanation.Containers[0]
		c.Name = "app"
		c.Guards = append(c.Guards, autoscalingv1alpha1.AppliedGuard{Guard: autoscalingv1alpha1.GuardOOMHistory, Resource: "memory"})
	}))
	got := env.connect(t).apply(map[string]any{"cluster": recClusterA, "dryRun": false, "confirm": true})
	assert.Equal(t, map[string]int{service.SkipRanShort: 1}, got.SkippedByReason)
	require.Len(t, got.Workloads, 1)
	require.Len(t, got.Workloads[0].Notes["app"], 1)
	assert.Contains(t, got.Workloads[0].Notes["app"][0], "not written: a safety rail or LimitRange would lower the memory request from 512Mi to 256Mi")
	assert.Empty(t, env.git.PullRequests())
}

// TestMCP_ApplyRecommendations_WarnsAboutLoweredValues: somebody lowered a
// container that ran short in the open pull request.
func TestMCP_ApplyRecommendations_WarnsAboutLoweredValues(t *testing.T) {
	atelier := recAtelier()
	atelier.Spec.SafetyRails = &autoscalingv1alpha1.SafetyRailsConfig{MaxMemory: qty("256Mi")}
	env := newRecEnv(t, atelier, recSecret(), recTailoring(recClusterA, "web", func(t *autoscalingv1alpha1.Tailoring) {
		a := t.Status.LastAnalysis
		current := autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{Memory: qty("512Mi")}}
		a.Containers = append(a.Containers, autoscalingv1alpha1.ContainerRecommendation{Name: "sidecar", Current: current, Recommended: current})
		a.Explanation.Containers = append(a.Explanation.Containers, autoscalingv1alpha1.ContainerExplanation{
			Name: "sidecar", Guards: []autoscalingv1alpha1.AppliedGuard{{Guard: autoscalingv1alpha1.GuardOOMHistory, Resource: "memory"}},
		})
	}))
	apply := map[string]any{"cluster": recClusterA, "dryRun": false, "confirm": true}
	sidecar := "      - name: sidecar\n        resources:\n          requests:\n            memory: "
	env.git.SetFile("main", recPath(recClusterA, "web"), recManifest("web")+sidecar+"512Mi\n")
	got := env.connect(t).apply(apply)
	require.Len(t, got.Workloads, 1)
	assert.Empty(t, got.Workloads[0].Warning)
	require.Len(t, env.git.PullRequests(), 1)

	branch := "sartor/" + recNamespace + "/web-" + recClusterA
	file, ok := env.git.File(branch, recPath(recClusterA, "web"))
	require.True(t, ok)
	env.git.SetFile(branch, recPath(recClusterA, "web"), strings.Replace(file, sidecar+"512Mi", sidecar+"128Mi", 1))
	got = env.connect(t).apply(apply)
	require.Len(t, got.Workloads, 1)
	assert.Contains(t, got.Workloads[0].Warning, "Check pull request #1 before merging it: it lowers the memory request of container sidecar from 512Mi to 128Mi")
}

func TestMCP_ApplyRecommendations_KeepsHigherGitValues(t *testing.T) {
	env := newRecEnv(t, recAtelier(), recSecret(), recTailoring(recClusterA, "web"))
	path := recPath(recClusterA, "web")
	env.git.SetFile("main", path, strings.Replace(recManifest("web"), "memory: 1Gi", "memory: 2Gi", 1))
	got := env.connect(t).apply(map[string]any{"cluster": recClusterA, "dryRun": false, "confirm": true})
	require.Len(t, got.Workloads, 1)
	item := got.Workloads[0]
	assert.Equal(t, service.ResultApplied, item.Result, item.Message)
	assert.Equal(t, "The memory limit of container app stays at 2Gi in Git and isn't lowered to 512Mi, because Git is ahead of the 1Gi that is running", item.Warning)
	file, _ := env.git.File(item.PullRequest.Branch, path)
	assert.Contains(t, file, "memory: 2Gi")
	assert.Contains(t, file, "memory: 256Mi")
}

// TestMCP_Confidence: the tools report the confidence, and an explicit request
// writes the decreases the controller holds back while it is low.
func TestMCP_Confidence(t *testing.T) {
	reasons := []autoscalingv1alpha1.ConfidenceReason{{Code: autoscalingv1alpha1.ConfidenceQuietWindow, Message: "example", Impact: 55}}
	env := newRecEnv(t, recAtelier(), recSecret(), recTailoring(recClusterA, "web", func(t *autoscalingv1alpha1.Tailoring) {
		t.Status.LastAnalysis.Confidence = &autoscalingv1alpha1.AnalysisConfidence{
			Score: 45, Level: autoscalingv1alpha1.ConfidenceLow, Reasons: reasons,
			Windows: []autoscalingv1alpha1.WindowUsage{{Window: metav1.Duration{Duration: time.Hour}}},
		}
	}), recTailoring(recClusterA, "old"))
	want := &service.Confidence{Score: 45, Level: "low", Reasons: reasons}
	s := env.connect(t)
	for _, r := range s.list(map[string]any{}).Recommendations {
		if r.Target.Name == "web" {
			assert.Equal(t, want, r.Confidence)
		} else {
			assert.Nil(t, r.Confidence, "analyzed before confidence was introduced")
		}
	}
	got := s.apply(map[string]any{"workload": "web"})
	require.Len(t, got.Workloads, 1)
	assert.Equal(t, service.ResultPlanned, got.Workloads[0].Result)
	assert.Equal(t, want, got.Workloads[0].Confidence)
	assert.NotEmpty(t, got.Workloads[0].Changes)
}

func TestMCP_ApplyRecommendations_GitHubErrorsHaveNoToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "no access with " + strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")})
	}))
	defer server.Close()
	atelier := recAtelier()
	atelier.Spec.GitProvider.BaseURL = server.URL
	env := newRecEnv(t, atelier, recSecret(), recTailoring(recClusterA, "web"))
	options := env.writeOptions()
	options.NewGitProvider = nil

	res := callTool(t, connectMCPWithWrites(t, env.h, options), toolApplyRecommendations,
		map[string]any{"workload": "web", "dryRun": false, "confirm": true})
	answer, err := json.Marshal(res)
	require.NoError(t, err)
	assert.Contains(t, string(answer), "no access with REDACTED")
	assert.NotContains(t, string(answer), "example-token")
}

// Clients only know the reasons that the description names.
func TestMCP_ListRecommendations_DescribesEveryReason(t *testing.T) {
	tools, err := connectMCP(t, NewHandler(newFakeClient())).ListTools(t.Context(), nil)
	require.NoError(t, err)
	i := slices.IndexFunc(tools.Tools, func(tool *mcp.Tool) bool { return tool.Name == toolListRecommendations })
	require.GreaterOrEqual(t, i, 0)
	for _, reason := range []string{
		service.SkipNoRecommendation, service.SkipPaused, service.SkipIgnored, service.SkipTargetNotFound,
		service.SkipPodsDisagree, service.SkipKillsUnread, service.SkipTargetChanged, service.SkipTargetUnknown, service.SkipOtherTargetPR,
		service.SkipOwnerTargeted, service.SkipOverridden, service.SkipImmutable, service.SkipRecommendOnly,
	} {
		assert.Contains(t, tools.Tools[i].Description, reason)
	}
}
