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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

func sourceStep(v strategy.Value, val string) autoscalingv1alpha1.CalculationStep {
	return strategy.NewStep("p95", "P95", autoscalingv1alpha1.StepBasisBusiestPod, strategy.QuantityValue("", v.Resource(), q(val)))
}

func TestBuildExplanation(t *testing.T) {
	app := strategy.Recommendation{ContainerName: "app", Requests: strategy.ResourceValues{CPU: q("120m")}}
	app.Explanation.Add(strategy.CPURequest, sourceStep(strategy.CPURequest, "120m"))
	recs := []strategy.Recommendation{app}
	current := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app": {}, "sidecar": {}, "debug": {},
	}
	summary := &autoscalingv1alpha1.ScalingSummary{Containers: []autoscalingv1alpha1.ContainerScaling{{
		Name: "app", CPU: &autoscalingv1alpha1.ResourceScaling{Reason: "sized per pod"},
	}}}
	fit := &autoscalingv1alpha1.AutoscalingFit{Rule: "noChange"}

	ex := buildExplanation("percentile", recs, current, []string{"debug"}, summary, fit)
	assert.Equal(t, "percentile", ex.Strategy)
	assert.Same(t, fit, ex.AutoscalingFit)
	require.Len(t, ex.Containers, 3)
	assert.Equal(t, []string{"app", "debug", "sidecar"}, []string{ex.Containers[0].Name, ex.Containers[1].Name, ex.Containers[2].Name}, "sorted")

	a := ex.Containers[0]
	assert.Equal(t, "120m", a.CPU.Request.Value.String())
	require.Len(t, a.CPU.Request.Steps, 1)
	assert.Empty(t, a.CPU.Request.Reason)
	assert.Equal(t, "sized per pod", a.CPU.Reason)
	assert.Nil(t, a.CPU.Limit.Value)
	assert.Equal(t, "No cpu usage was measured for this container in the analysis window, so no cpu limit is recommended.", a.CPU.Limit.Reason)
	assert.Nil(t, a.Memory.Request.Value)
	assert.Contains(t, a.Memory.Request.Reason, "No memory usage")
	assert.Empty(t, a.Memory.Reason)

	assert.Contains(t, ex.Containers[1].CPU.Request.Reason, "excluded by spec.excludeContainers")
	assert.Contains(t, ex.Containers[2].Memory.Limit.Reason, "No usage samples were found for this container")
	assert.Nil(t, ex.Containers[2].Memory.Limit.Value)

	recs[0].Requests.CPU.Set(1)
	assert.Equal(t, "120m", a.CPU.Request.Value.String(), "the status does not alias the recommendation")
}

// TestEnvtest_ExplanationRoundTrips stores a full explanation through the
// API server, so a schema that prunes or rejects any field fails.
func TestEnvtest_ExplanationRoundTrips(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; envtest binaries unavailable")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: unitScheme(t)})
	require.NoError(t, err)
	ctx := context.Background()

	tl := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: "example-api", Namespace: "default"},
		Spec: autoscalingv1alpha1.TailoringSpec{
			Target:        autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "example-api"},
			FitProfileRef: autoscalingv1alpha1.FitProfileRef{Name: "balanced", Namespace: "default"},
			WriteBack: autoscalingv1alpha1.WriteBackConfig{
				Type: autoscalingv1alpha1.WriteBackTypeRaw, Repository: "org/repo", Path: "apps/example-api.yaml", Branch: "main",
			},
		},
	}
	require.NoError(t, c.Create(ctx, tl))

	steady, pct := true, int32(60)
	explanation := &autoscalingv1alpha1.RecommendationExplanation{
		Strategy: "percentile",
		Containers: []autoscalingv1alpha1.ContainerExplanation{{
			Name: "app",
			CPU: autoscalingv1alpha1.ResourceExplanation{
				Request: autoscalingv1alpha1.ValueDerivation{Value: q("100m"), Steps: []autoscalingv1alpha1.CalculationStep{
					strategy.NewStep("totalMedian", "Median of the summed usage", autoscalingv1alpha1.StepBasisTotal,
						autoscalingv1alpha1.StepValue{Value: "780", Unit: autoscalingv1alpha1.StepUnitMillicores}),
					strategy.NewStep("divideByReplicas", "Divided by 20 typical replicas", autoscalingv1alpha1.StepBasisAveragePerPod,
						autoscalingv1alpha1.StepValue{Value: "39", Unit: autoscalingv1alpha1.StepUnitMillicores},
						autoscalingv1alpha1.StepValue{Name: "total", Value: "780", Unit: autoscalingv1alpha1.StepUnitMillicores},
						autoscalingv1alpha1.StepValue{Name: "typicalReplicas", Value: "20", Unit: autoscalingv1alpha1.StepUnitReplicas}),
					strategy.NewStep("minCPU", "Raised to the MinCPU safety rail", autoscalingv1alpha1.StepBasisRule,
						autoscalingv1alpha1.StepValue{Value: "100", Unit: autoscalingv1alpha1.StepUnitMillicores}),
				}},
				Limit:  autoscalingv1alpha1.ValueDerivation{Reason: "No cpu usage was measured."},
				Reason: "Sized for the HPA.",
			},
			Memory: autoscalingv1alpha1.ResourceExplanation{
				Request: autoscalingv1alpha1.ValueDerivation{Value: q("512Mi"), Steps: []autoscalingv1alpha1.CalculationStep{
					strategy.NewStep("p95", "P95", autoscalingv1alpha1.StepBasisBusiestPod,
						autoscalingv1alpha1.StepValue{Value: "536870912", Unit: autoscalingv1alpha1.StepUnitBytes}),
				}},
			},
		}},
		AutoscalingFit: &autoscalingv1alpha1.AutoscalingFit{
			Rule: "hpaCPUWithSteadyMemory",
			CPU: autoscalingv1alpha1.ResourceFit{
				CurrentController:   autoscalingv1alpha1.ControllerRef{Kind: "keda", Name: "example-api", Metric: "cpu Utilization", TargetUtilization: &pct},
				SuggestedController: autoscalingv1alpha1.ControllerRef{Kind: "keda", Name: "example-api", Metric: "cpu Utilization", TargetUtilization: &pct},
				Reason:              "Keep it.",
				Evidence:            autoscalingv1alpha1.FitEvidence{PeakToBaseline: "3.10", Container: "app", SpikeThreshold: "2.00"},
			},
			Memory: autoscalingv1alpha1.ResourceFit{
				CurrentController: autoscalingv1alpha1.ControllerRef{Kind: "none"},
				SuggestedController: autoscalingv1alpha1.ControllerRef{Kind: "vpa", ControlledResources: []string{"memory"},
					UpdateMode: "Auto", Containers: []string{"app"}},
				Change:   true,
				Reason:   "Add a VPA on memory.",
				Evidence: autoscalingv1alpha1.FitEvidence{PeakToBaseline: "1.07", Container: "app", SpikeThreshold: "2.00", Steady: &steady},
			},
		},
	}
	tl.Status.LastAnalysis = &autoscalingv1alpha1.AnalysisResult{
		Timestamp: metav1.NewTime(time.Now().Truncate(time.Second)), AnalysisWindow: metav1.Duration{Duration: time.Hour},
		Explanation: explanation,
	}
	require.NoError(t, c.Status().Update(ctx, tl))

	got := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(tl), got))
	require.NotNil(t, got.Status.LastAnalysis)
	want, err := json.Marshal(explanation)
	require.NoError(t, err)
	stored, err := json.Marshal(got.Status.LastAnalysis.Explanation)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(stored))

	bad := got.DeepCopy()
	bad.Status.LastAnalysis.Explanation.Containers[0].CPU.Request.Steps[0].Basis = "median"
	assert.Error(t, c.Status().Update(ctx, bad), "an unknown basis is rejected")
}

func TestApplyOOMFloor_RecordsSteps(t *testing.T) {
	recs := []strategy.Recommendation{
		{ContainerName: "app", Requests: strategy.ResourceValues{Memory: q("100Mi")}, Limits: strategy.ResourceValues{Memory: q("300Mi")}},
		{ContainerName: "unmeasured"},
		{ContainerName: "kept", Requests: strategy.ResourceValues{Memory: q("1Gi")}},
	}
	for i := range recs {
		for _, v := range strategy.Values {
			if val := v.Get(&recs[i]); val != nil {
				recs[i].Explanation.Add(v, sourceStep(v, val.String()))
			}
		}
	}
	current := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app":        {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("512Mi")}},
		"unmeasured": {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("64Mi")}},
		"kept":       {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("512Mi")}},
	}
	applyOOMFloor(recs, current, []string{"app", "unmeasured", "kept"})

	keys := func(steps []autoscalingv1alpha1.CalculationStep) []string {
		out := make([]string, 0, len(steps))
		for _, s := range steps {
			out = append(out, s.Key+"="+s.Output.Value)
		}
		return out
	}
	assert.Equal(t, []string{"p95=104857600", "oomFloor=536870912"}, keys(recs[0].Explanation.Steps(strategy.MemoryRequest)))
	assert.Equal(t, []string{"p95=314572800", "limitCoversRequest=536870912"}, keys(recs[0].Explanation.Steps(strategy.MemoryLimit)))
	assert.Equal(t, []string{"oomFloor=67108864"}, keys(recs[1].Explanation.Steps(strategy.MemoryRequest)),
		"a request set from the current value alone is explained")
	assert.Equal(t, []string{"p95=1073741824"}, keys(recs[2].Explanation.Steps(strategy.MemoryRequest)), "a higher value is not floored")
}
