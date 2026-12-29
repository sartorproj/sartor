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
