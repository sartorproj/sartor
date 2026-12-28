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

package controller

import (
	"context"
	"encoding/json"
	"flag"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files in testdata")

// goldenNow is the reconciler's clock in the golden scenarios.
var goldenNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// goldenScenario is one reconcile whose complete status is pinned.
type goldenScenario struct {
	name string
	// backend answers the metrics queries.
	backend http.Handler
	// metricsOnly runs the reconciler with --workload-source=metrics.
	metricsOnly bool
	// fitProfile replaces the fixture's percentile profile.
	fitProfile *autoscalingv1alpha1.FitProfileSpec
	mutate     func(*autoscalingv1alpha1.Atelier, *autoscalingv1alpha1.Tailoring)
	objects    []client.Object
}

// goldenDaily is a usage history with a daily sine. It counts from the first
// sample it is asked for, so the result does not depend on the wall clock.
func goldenDaily() func(ts float64, memory bool) float64 {
	start := map[bool]float64{}
	return func(ts float64, memory bool) float64 {
		if _, ok := start[memory]; !ok {
			start[memory] = ts
		}
		wave := math.Sin(2 * math.Pi * (ts - start[memory]) / 86400)
		if memory {
			return 600*mi + 100*mi*wave
		}
		return 0.5 + 0.3*wave
	}
}

func goldenBackend(mutate func(*metricsBackend, *workloadSnapshot)) *metricsBackend {
	snap := agreeing()
	replicas := 3.0
	snap.replicas = &replicas
	b := &metricsBackend{cpuUsage: 0.15, memUsage: 300 * mi}
	mutate(b, &snap)
	b.snapshots = map[string]workloadSnapshot{wbAppNS: snap}
	return b
}

// safetySamples are the results of the throttling and OOM queries for one
// container.
func safetySamples(signals map[string]float64) []promSample {
	out := make([]promSample, 0, len(signals))
	for name, v := range signals {
		out = append(out, promSample{labels: map[string]string{"container": "app", "sartor_signal": name}, value: v})
	}
	return out
}

func goldenScenarios() []goldenScenario {
	exampleAPI := func() corev1.Container { return container("app", res("250m", "512Mi"), res("1", "1Gi")) }
	runtimeCapped := exampleAPI()
	runtimeCapped.Env = []corev1.EnvVar{{Name: "NODE_OPTIONS", Value: "--max-old-space-size=1024"}}
	limitRange := &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Name: "example-limits", Namespace: wbAppNS},
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type: corev1.LimitTypeContainer, Max: res("2", "320Mi"), Min: res("200m", ""), MaxLimitRequestRatio: res("4", ""),
		}}},
	}
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: wbAppNS},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "api"},
			MinReplicas:    ptrTo(int32(2)), MaxReplicas: 10,
			Metrics: []autoscalingv2.MetricSpec{{
				Type: autoscalingv2.ResourceMetricSourceType,
				Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{
					Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptrTo(int32(60)),
				}},
			}},
		},
	}
	deployment := func(containers ...corev1.Container) client.Object {
		return policyDeployment(corev1.PodSpec{Containers: containers})
	}
	signals := signalSamples(
		map[string]float64{"p50": 0.1, "max": 0.9, "total_median": 0.27},
		map[string]float64{"p50": 280 * mi, "max": 310 * mi, "total_median": 850 * mi},
		map[string]float64{"min": 2, "p50": 3, "max": 6},
	)

	return []goldenScenario{
		{
			name: "percentile",
			backend: &policyProm{
				cpu:    map[string]float64{"app": 0.15, "proxy": 0.02, "injected": 0.01},
				memory: map[string]float64{"app": 300 * mi, "proxy": 40 * mi, "injected": 20 * mi},
			},
			mutate: func(_ *autoscalingv1alpha1.Atelier, tl *autoscalingv1alpha1.Tailoring) {
				tl.Spec.ExcludeContainers = []string{"debug", "proxy"}
			},
			objects: []client.Object{deployment(exampleAPI(), container("proxy", res("50m", "64Mi"), nil), container("debug", nil, nil), container("idle", nil, nil))},
		},
		{
			name:    "arima",
			backend: goldenBackend(func(b *metricsBackend, _ *workloadSnapshot) { b.history = goldenDaily() }),
			fitProfile: &autoscalingv1alpha1.FitProfileSpec{
				Strategy: "arima", Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": 1000}`)},
			},
			objects: []client.Object{deployment(exampleAPI())},
		},
		{
			name:    "hpa",
			backend: goldenBackend(func(b *metricsBackend, _ *workloadSnapshot) { b.signals = signals }),
			objects: []client.Object{deployment(exampleAPI()), hpa},
		},
		{
			name: "vpa",
			backend: goldenBackend(func(b *metricsBackend, s *workloadSnapshot) {
				b.signals, b.cpuUsage = signals, 0.8
				s.extra = vpaSamples("Auto")
			}),
			metricsOnly: true,
			mutate: func(_ *autoscalingv1alpha1.Atelier, tl *autoscalingv1alpha1.Tailoring) {
				tl.Spec.WriteBack.Type = autoscalingv1alpha1.WriteBackTypeRaw
			},
		},
		{
			name: "runtime-cap",
			backend: &policyProm{
				cpu: map[string]float64{"app": 0.15}, memory: map[string]float64{"app": 300 * mi}, nodeMemory: 64 << 30,
			},
			objects: []client.Object{deployment(runtimeCapped)},
		},
		{
			name:    "limit-range",
			backend: &policyProm{cpu: map[string]float64{"app": 0.15}, memory: map[string]float64{"app": 300 * mi}},
			mutate: func(a *autoscalingv1alpha1.Atelier, tl *autoscalingv1alpha1.Tailoring) {
				a.Spec.SafetyRails = &autoscalingv1alpha1.SafetyRailsConfig{MinCPU: q("100m"), MaxMemory: q("4Gi")}
				tl.Spec.RecommendationPolicy = &autoscalingv1alpha1.RecommendationPolicy{MemoryRequestPercentile: ptrTo(int32(90))}
			},
			objects: []client.Object{deployment(exampleAPI()), limitRange},
		},
		{
			name: "metrics-only",
			backend: goldenBackend(func(_ *metricsBackend, s *workloadSnapshot) {
				s.oomKilled = true
				s.extra = []promSample{{labels: map[string]string{
					"sartor_source": "quota", "resourcequota": "example-quota", "resource": "limits.memory",
				}, value: 8192 * mi}}
			}),
			metricsOnly: true,
		},
		{
			name: "oom-killed",
			backend: goldenBackend(func(b *metricsBackend, _ *workloadSnapshot) {
				b.safety = safetySamples(map[string]float64{
					"throttled_percent": 1.2, "cpu_limit": 1, "restarts": 3, "termination_reasons": 900, "oom_kills": 2,
					"oom_last": float64(goldenNow.Add(-6 * time.Hour).Unix()), "oom_memory": 1024 * mi,
				})
			}),
			objects: []client.Object{deployment(exampleAPI())},
		},
		{
			name: "throttled",
			backend: goldenBackend(func(b *metricsBackend, _ *workloadSnapshot) {
				b.safety = safetySamples(map[string]float64{"throttled_percent": 41.3, "cpu_limit": 1, "restarts": 0})
			}),
			objects: []client.Object{deployment(exampleAPI())},
		},
		{
			name: "low-confidence",
			backend: goldenBackend(func(b *metricsBackend, _ *workloadSnapshot) {
				signals := quietSignals(goldenNow)
				signals["last_rollout"] = float64(goldenNow.Add(-48 * time.Hour).Unix())
				signals["pods"], signals["short_lived_pods"] = 5, 3
				b.safety = safetySamples(signals)
			}),
			objects: []client.Object{deployment(exampleAPI())},
		},
		{
			name:    "fitprofile-fallback",
			backend: &policyProm{cpu: map[string]float64{"app": 0.15}, memory: map[string]float64{"app": 300 * mi}},
			fitProfile: &autoscalingv1alpha1.FitProfileSpec{
				Strategy:            "unknown",
				SafetyRailsOverride: &autoscalingv1alpha1.SafetyRailsConfig{MinCPU: q("300m")},
			},
			objects: []client.Object{deployment(exampleAPI())},
		},
		{
			name:       "invalid-parameters",
			backend:    &policyProm{cpu: map[string]float64{"app": 0.15}, memory: map[string]float64{"app": 300 * mi}},
			fitProfile: &autoscalingv1alpha1.FitProfileSpec{Strategy: "arima", Parameters: &runtime.RawExtension{Raw: []byte(`{"confidenceLevel": 7}`)}},
			objects:    []client.Object{deployment(exampleAPI())},
		},
		{
			name:    "no-metrics",
			backend: goldenBackend(func(b *metricsBackend, _ *workloadSnapshot) { b.noUsage = true }),
			objects: []client.Object{deployment(exampleAPI())},
		},
		{
			name:    "query-failure",
			backend: goldenBackend(func(b *metricsBackend, _ *workloadSnapshot) { b.fail = true }),
			objects: []client.Object{deployment(exampleAPI())},
		},
	}
}

// TestTailoringReconcile_Golden compares the complete status an analysis
// writes, and the number of metrics queries it needs, with the files in
// testdata/analysis, so a refactoring cannot change a recommendation, an
// explanation or a condition unnoticed. After an intended change, run the
// test with -update and review the diff.
func TestTailoringReconcile_Golden(t *testing.T) {
	for _, s := range goldenScenarios() {
		t.Run(s.name, func(t *testing.T) {
			if s.name == "arima" && goruntime.GOARCH != "amd64" {
				t.Skip("the forecast is pinned to the byte, which fused multiply-add on other architectures changes")
			}
			var queries int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				queries++
				s.backend.ServeHTTP(w, r)
			}))
			defer server.Close()

			atelier, tl := wbAtelier(server.URL, wbControllerNS), wbTailoring("150m")
			tl.Generation = 1
			tl.Status = autoscalingv1alpha1.TailoringStatus{}
			if s.mutate != nil {
				s.mutate(atelier, tl)
			}
			objects := append([]client.Object{tl}, s.objects...)
			if s.fitProfile != nil {
				tl.Spec.FitProfileRef.Name = "golden"
				objects = append(objects, &autoscalingv1alpha1.FitProfile{
					ObjectMeta: metav1.ObjectMeta{Name: "golden", Namespace: wbAppNS}, Spec: *s.fitProfile,
				})
			}
			f := newWBFixture(t, false, atelier, objects...)
			f.reconciler.now = func() time.Time { return goldenNow }
			f.reconciler.jitter = func(*autoscalingv1alpha1.Tailoring) float64 { return 0 }
			if s.metricsOnly {
				f.reconciler.WorkloadSource = WorkloadSourceMetrics
			}

			key := client.ObjectKeyFromObject(tl)
			_, err := f.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			got := &autoscalingv1alpha1.Tailoring{}
			require.NoError(t, f.client.Get(context.Background(), key, got))
			for i := range got.Status.Conditions {
				got.Status.Conditions[i].LastTransitionTime = metav1.NewTime(goldenNow)
			}
			assertGolden(t, filepath.Join("testdata", "analysis", s.name+".json"), struct {
				Queries int                                 `json:"queries"`
				Status  autoscalingv1alpha1.TailoringStatus `json:"status"`
			}{queries, got.Status})
		})
	}
}

func assertGolden(t *testing.T, path string, v any) {
	t.Helper()
	got, err := json.MarshalIndent(v, "", "  ")
	require.NoError(t, err)
	got = append(got, '\n')
	if *updateGolden {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, got, 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
}
