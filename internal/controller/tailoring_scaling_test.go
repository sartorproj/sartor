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
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// signalSamples answers the scaling signal queries of the fake backend.
func signalSamples(cpu, memory, replicas map[string]float64) func(q string) []promSample {
	return func(q string) []promSample {
		values, container := replicas, ""
		switch {
		case strings.Contains(q, "container_memory_working_set_bytes"):
			values, container = memory, "app"
		case strings.Contains(q, "container_cpu_usage_seconds_total"):
			values, container = cpu, "app"
		}
		out := make([]promSample, 0, len(values))
		for agg, v := range values {
			l := map[string]string{"sartor_agg": agg}
			if container != "" {
				l["container"] = container
			}
			out = append(out, promSample{labels: l, value: v})
		}
		return out
	}
}

// TestMetricsMode_HPAAlignedRequests: an HPA (managed by a ScaledObject)
// targets 60% cpu. 3 replicas typically share 270m, so 90m per pod: the cpu
// request is sized to 90m / 60% = 150m, and the cpu trigger is kept as is.
func TestMetricsMode_HPAAlignedRequests(t *testing.T) {
	fx := newMetricsModeFixture(t, mmTailoring("web"))
	snap := agreeing()
	snap.extra = append(hpaSamples("keda-hpa-web", []string{"cpu"}, "web"), vpaSamples("Off")...)
	fx.backend.snapshots[mmTailoringNS] = snap
	fx.backend.signals = signalSamples(
		map[string]float64{"p50": 0.1, "max": 0.2, "total_median": 0.27},
		map[string]float64{"p50": 500 * mi, "max": 560 * mi, "total_median": 1500 * mi},
		map[string]float64{"min": 2, "p50": 3, "max": 6},
	)
	fx.git.SetFile("main", mmPath, strings.Replace(mmManifest, "updateMode: Initial", "updateMode: Off", 1))

	_, tl := fx.reconcile(t, "web")

	require.NotNil(t, tl.Status.Scaling)
	s := tl.Status.Scaling
	assert.Equal(t, []string{"cpu"}, s.AlignedResources)
	assert.Equal(t, &autoscalingv1alpha1.ReplicaRange{Min: 2, Typical: 3, Max: 6, Source: autoscalingv1alpha1.ReplicaSourceHistory}, s.Replicas)
	assert.Empty(t, s.Conflicts, "a VPA with updateMode Off does not fight the HPA")
	require.Len(t, s.Containers, 1)
	assert.Equal(t, "150m", s.Containers[0].CPU.Request.String())
	assert.Equal(t, autoscalingv1alpha1.ScalingSizingHPAUtilization, s.Containers[0].CPU.Sizing)
	assert.Contains(t, s.Reason, "Requests for cpu sized for the Utilization target of HorizontalPodAutoscaler keda-hpa-web at 3 replicas (2-6)")

	require.NotNil(t, tl.Status.LastAnalysis.Explanation)
	ex := tl.Status.LastAnalysis.Explanation
	require.Len(t, ex.Containers, 1)
	cpu := ex.Containers[0].CPU
	assert.Equal(t, "150m", cpu.Request.Value.String())
	keys := make([]string, 0, len(cpu.Request.Steps))
	for _, st := range cpu.Request.Steps {
		keys = append(keys, st.Key+"="+st.Output.Value+":"+string(st.Basis))
	}
	assert.Equal(t, []string{
		"totalMedian=270:total", "divideByReplicas=90:averagePerPod", "divideByTargetUtilization=150:averagePerPod",
	}, keys)
	assert.Equal(t, s.Containers[0].CPU.Reason, cpu.Reason)
	require.NotNil(t, ex.AutoscalingFit)
	assert.Equal(t, autoscalingv1alpha1.ControllerKindKEDA, ex.AutoscalingFit.CPU.CurrentController.Kind)
	assert.Equal(t, autoscalingv1alpha1.ControllerKindVPA, ex.AutoscalingFit.Memory.CurrentController.Kind, "a VPA in Off mode still targets memory")
	assert.False(t, ex.AutoscalingFit.Memory.Change)

	file, ok := fx.git.File("sartor/apps/web", mmPath)
	require.True(t, ok)
	assert.Contains(t, file, "cpu: 150m")
	assert.Contains(t, file, `value: "60"`, "the cpu trigger is not rescaled for an aligned request")

	conflict := condition(tl, ConditionTypeAutoscalerConflict)
	require.NotNil(t, conflict)
	assert.Equal(t, metav1.ConditionFalse, conflict.Status)
	shifted := condition(tl, ConditionTypeScalingPointShifted)
	require.NotNil(t, shifted)
	assert.Equal(t, metav1.ConditionTrue, shifted.Status, "the request changes and the target doesn't")
	assert.Equal(t, "SizedForUtilizationTarget", shifted.Reason)
	assert.Contains(t, shifted.Message, "pods are added earlier than now")

	body := fx.git.Body(tl.Status.PRNumber)
	assert.Contains(t, body, "The cpu requests are sized so the Utilization target matches the typical per-pod usage")
	assert.Contains(t, body, "pods are added earlier than now")
	assert.NotContains(t, body, "scaling point shifts")
}

// TestMetricsMode_VPASpikyWritesBounds: cpu idles at 100m and peaks at 1
// core. With a VPA in Auto the request is lowered to the baseline and the
// VPA bounds written so it covers the peaks.
func TestMetricsMode_VPASpikyWritesBounds(t *testing.T) {
	fx := newMetricsModeFixture(t, mmTailoring("web"))
	snap := agreeing()
	snap.extra = append(vpaSamples("Auto"), promSample{labels: map[string]string{
		"sartor_source": "vpa_bound", "verticalpodautoscaler": "web", "container": "app", "sartor_bound": "maxallowed_cpu",
	}, value: 0.3})
	fx.backend.snapshots[mmTailoringNS] = snap
	fx.backend.signals = signalSamples(
		map[string]float64{"p50": 0.1, "max": 1, "total_median": 0.3},
		map[string]float64{"p50": 550 * mi, "max": 600 * mi, "total_median": 1650 * mi},
		map[string]float64{"min": 3, "p50": 3, "max": 3},
	)
	fx.git.SetFile("main", mmPath, strings.Replace(mmManifest, "updateMode: Initial", "updateMode: Auto", 1))

	_, tl := fx.reconcile(t, "web")

	s := tl.Status.Scaling
	require.NotNil(t, s)
	require.Len(t, s.VPA, 1)
	v := s.VPA[0]
	assert.Equal(t, "Auto", v.UpdateMode)
	assert.True(t, v.WriteBack)
	require.Len(t, v.Containers, 1)
	assert.Equal(t, "120m", v.Containers[0].MinAllowed.CPU.String())
	assert.Equal(t, "1200m", v.Containers[0].MaxAllowed.CPU.String())
	require.NotNil(t, v.Containers[0].CurrentMaxAllowed)
	assert.Equal(t, "300m", v.Containers[0].CurrentMaxAllowed.CPU.String(), "the current bound reported by kube-state-metrics")
	c := s.Containers[0]
	assert.True(t, c.CPU.Spiky)
	assert.Equal(t, autoscalingv1alpha1.ScalingSizingVPABaseline, c.CPU.Sizing)
	assert.False(t, c.Memory.Spiky)

	file, ok := fx.git.File("sartor/apps/web", mmPath)
	require.True(t, ok)
	assert.Contains(t, file, "cpu: 125m", "the baseline 120m, limited by maxChangePercent to 50% of 250m")
	assert.Contains(t, file, "maxAllowed:\n          cpu: 1200m")
	assert.Contains(t, file, "minAllowed:\n          cpu: 120m")
	body := fx.git.Body(tl.Status.PRNumber)
	assert.Contains(t, body, "maxAllowed.cpu 300m -> 1200m")
}

const scalerFile = "hpa.yaml"

// TestScalingSettings has spec.autoscaling with a target of 80% of 250m, or with
// one of 200m. By default it only changes what status.scaling.conversion shows.
func TestScalingSettings(t *testing.T) {
	percent := autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptrTo(int32(80))}
	for name, target := range map[string]autoscalingv2.MetricTarget{
		"percentage":  percent,
		"fixed value": {Type: autoscalingv2.AverageValueMetricType, AverageValue: q("200m")},
	} {
		t.Run(name, func(t *testing.T) {
			shared := false
			run := func(policy *autoscalingv1alpha1.AutoscalingPolicy, place *autoscalingv1alpha1.AutoscalerWriteBack) (status autoscalingv1alpha1.TailoringStatus, file, body string, git *fakegit.Provider) {
				backend := goldenBackend(func(b *metricsBackend, _ *workloadSnapshot) {
					b.signals = signalSamples(
						map[string]float64{"p50": 0.15, "max": 0.2, "total_median": 0.45},
						map[string]float64{"p50": 280 * mi, "max": 310 * mi, "total_median": 850 * mi},
						map[string]float64{"min": 2, "p50": 3, "max": 6},
					)
				})
				server := httptest.NewServer(backend)
				defer server.Close()
				scaler := &autoscalingv2.HorizontalPodAutoscaler{
					ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: wbAppNS},
					Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
						ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "api"},
						MinReplicas:    ptrTo(int32(2)), MaxReplicas: 10,
						Metrics: []autoscalingv2.MetricSpec{{
							Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU, Target: target},
						}},
					},
					Status: autoscalingv2.HorizontalPodAutoscalerStatus{CurrentMetrics: []autoscalingv2.MetricStatus{{
						Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricStatus{
							Name: corev1.ResourceCPU, Current: autoscalingv2.MetricValueStatus{AverageUtilization: ptrTo(int32(50)), AverageValue: q("125m")},
						},
					}}},
				}
				tl := wbTailoring("150m")
				tl.Status = autoscalingv1alpha1.TailoringStatus{}
				tl.Spec.Autoscaling, tl.Spec.WriteBack.Autoscaler = policy, place
				other := wbTailoring("150m")
				other.Name, other.Spec.Target.Name, other.Spec.WriteBack = "other", "other", *tl.Spec.WriteBack.DeepCopy()
				other.Spec.WriteBack.Path = "other.yaml"
				if shared {
					other.Status.Autoscalers = []autoscalingv1alpha1.DetectedAutoscaler{{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "api"}}
				}
				atelier := wbAtelier(server.URL, wbControllerNS)
				atelier.Spec.PRSettings.MinChangePercent = ptrTo(int32(10))
				f := newWBFixture(t, true, atelier, tl, other, scaler,
					policyDeployment(corev1.PodSpec{Containers: []corev1.Container{container("app", res("250m", "512Mi"), res("1", "1Gi"))}}))
				f.git.SetFile("main", scalerFile, scalerManifest)
				f.reconciler.now = func() time.Time { return goldenNow }
				f.reconciler.jitter = func(*autoscalingv1alpha1.Tailoring) float64 { return 0 }
				key := client.ObjectKeyFromObject(tl)
				_, err := f.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
				got := &autoscalingv1alpha1.Tailoring{}
				require.NoError(t, f.client.Get(context.Background(), key, got))
				require.Equal(t, 1, got.Status.PRNumber, "%+v", got.Status.Conditions)
				file, _ = f.git.File(got.Status.BranchName, wbValuesPath)
				return got.Status, file, f.git.Body(got.Status.PRNumber), f.git
			}

			const (
				keep, convert       = autoscalingv1alpha1.UtilizationTargetsKeep, autoscalingv1alpha1.UtilizationTargetsConvert
				scalingPoint, usage = autoscalingv1alpha1.CPURequestFloorScalingPoint, autoscalingv1alpha1.CPURequestFloorUsage
			)
			fixed := target != percent
			inFile := &autoscalingv1alpha1.AutoscalerWriteBack{Path: scalerFile}
			status, file, body, _ := run(nil, nil)
			shown := status.Scaling.Conversion
			require.NotNil(t, shown)
			assert.Empty(t, shown.Message)
			if !fixed {
				assert.Equal(t, autoscalingv1alpha1.TargetConvertible, shown.Targets[0].State, shown.Targets[0].Message)
				assert.Equal(t, "200m", shown.Containers[0].Recommended.Requests.CPU.String())
			}
			recommended := status.LastAnalysis.Containers[0].Recommended.Requests.CPU
			assert.Negative(t, recommended.Cmp(resource.MustParse("200m")))

			same := func(p autoscalingv1alpha1.AutoscalingPolicy, place *autoscalingv1alpha1.AutoscalerWriteBack) *autoscalingv1alpha1.TargetConversion {
				t.Helper()
				s, f, b, git := run(&p, place)
				assert.Equal(t, file, f)
				assert.Equal(t, body, b)
				assert.Equal(t, status.LastAnalysis.Containers, s.LastAnalysis.Containers)
				hpa, _ := git.File(s.BranchName, scalerFile)
				assert.Equal(t, scalerManifest, hpa)
				return s.Scaling.Conversion
			}
			same(autoscalingv1alpha1.AutoscalingPolicy{UtilizationTargets: keep}, inFile)
			same(autoscalingv1alpha1.AutoscalingPolicy{UtilizationTargets: convert, CPURequestFloor: usage}, nil)
			if !fixed {
				same(autoscalingv1alpha1.AutoscalingPolicy{CPURequestFloor: scalingPoint}, inFile)
				got := same(autoscalingv1alpha1.AutoscalingPolicy{UtilizationTargets: convert}, nil).Targets[0]
				assert.Equal(t, autoscalingv1alpha1.TargetNotConvertible, got.State)
				assert.Equal(t, writer.ReasonAutoscalerNotInGit, got.Reason)
				assert.NotEmpty(t, got.Message)

				shared = true
				got = same(autoscalingv1alpha1.AutoscalingPolicy{UtilizationTargets: convert}, inFile).Targets[0]
				assert.Equal(t, writer.ReasonSharedFile, got.Reason)
				assert.Contains(t, got.Message, "/other")
				shared = false
			}

			for _, p := range []autoscalingv1alpha1.AutoscalingPolicy{{UtilizationTargets: convert}, {CPURequestFloor: scalingPoint}} {
				if !fixed && p.UtilizationTargets != convert {
					continue
				}
				s, f, b, git := run(&p, inFile)
				assert.Equal(t, "200m", s.LastAnalysis.Containers[0].Recommended.Requests.CPU.String(), "%+v", p)
				assert.Contains(t, f, "cpu: 200m")
				hpa, _ := git.File(s.BranchName, scalerFile)
				if fixed {
					assert.Equal(t, autoscalingv1alpha1.TargetFixed, s.Scaling.Conversion.Targets[0].State)
					assert.Equal(t, scalerManifest, hpa)
					assert.Nil(t, s.Changes[0].Autoscaling)
					continue
				}
				assert.Equal(t, autoscalingv1alpha1.TargetConverted, s.Scaling.Conversion.Targets[0].State)
				assert.Contains(t, hpa, "averageValue: 200m")
				assert.Contains(t, b, scalerFile)
				assert.Equal(t, 1, git.Commits())
				require.NotNil(t, s.Changes[0].Autoscaling)
				assert.Equal(t, scalerFile, s.Changes[0].Autoscaling.Path)
			}
		})
	}
}

const scalerManifest = `apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata: {name: api}
spec:
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: 80
`

// TestMetricsMode_HPASignalsUnread: the request is right for the 60% target. Without the signals it
// would be sized for one pod, which is lower.
func TestMetricsMode_HPASignalsUnread(t *testing.T) {
	for _, failing := range []string{`"total_median"`, `min_over_time((`} {
		t.Run(failing, func(t *testing.T) {
			fx := newMetricsModeFixture(t, mmTailoring("web"))
			snap := agreeing()
			snap.extra = hpaSamples("web", []string{"cpu"}, "")
			fx.backend.snapshots[mmTailoringNS] = snap
			fx.backend.cpuUsage = 0.15
			fx.backend.memUsage = 430 * mi
			fx.backend.signals = signalSamples(
				map[string]float64{"p50": 0.15, "max": 0.15, "total_median": 0.45},
				map[string]float64{"p50": 430 * mi, "max": 430 * mi, "total_median": 1290 * mi},
				map[string]float64{"min": 3, "p50": 3, "max": 3},
			)
			fx.backend.failing = failing
			_, tl := fx.reconcile(t, "web")
			assert.Nil(t, tl.Status.LastAnalysis)
			assert.Zero(t, tl.Status.PRNumber)
			assert.Empty(t, fx.git.PullRequests())
			c := meta.FindStatusCondition(tl.Status.Conditions, engine.ConditionTypeAnalyzed)
			require.NotNil(t, c)
			assert.Equal(t, metav1.ConditionFalse, c.Status)
			assert.Equal(t, engine.ReasonMetricsQueryError, c.Reason)
			assert.Contains(t, c.Message, "the usage and replicas for the HorizontalPodAutoscaler web can't be read: ")

			fx.backend.set(func(b *metricsBackend) { b.failing = "" })
			fx.now = fx.now.Add(time.Hour)
			_, tl = fx.reconcile(t, "web")
			require.NotNil(t, tl.Status.LastAnalysis)
			assert.Equal(t, "250m", tl.Status.LastAnalysis.Containers[0].Recommended.Requests.CPU.String())
		})
	}
}
