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

package scaling

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

func currentCPU(cpu string) map[string]autoscalingv1alpha1.ResourceRequirements {
	return map[string]autoscalingv1alpha1.ResourceRequirements{"app": {
		Requests: &autoscalingv1alpha1.ResourceValues{CPU: q(cpu), Memory: q("400Mi")},
	}}
}

// applyWithImpact runs Apply, lets mutate change the final requests (as the
// limit policy and LimitRanges do), then estimates the impact.
func applyWithImpact(in Input, mutate func(*strategy.Recommendation)) (*autoscalingv1alpha1.ScalingSummary, []strategy.Recommendation) {
	recs := perPod()
	s := Apply(recs, in)
	if mutate != nil {
		mutate(&recs[0])
	}
	EstimateImpact(recs, in, s)
	return s, recs
}

func TestEstimateImpact_AlignedHPA(t *testing.T) {
	s, recs := applyWithImpact(Input{
		WorkloadKind: "Deployment", HPAs: []HPA{cpuHPA(70)}, Signals: steadySignals(), Current: currentCPU("1"),
	}, nil)
	require.Equal(t, "500m", recs[0].Requests.CPU.String())
	im := appScaling(t, s).CPU.Impact
	require.NotNil(t, im)
	assert.Equal(t, "HorizontalPodAutoscaler/web", im.Autoscaler)
	assert.Equal(t, int32(70), im.TargetUtilization)
	assert.Equal(t, "350m", im.PerPodUsage.String())
	assert.Equal(t, "1", im.CurrentRequest.String())
	assert.Equal(t, int32(35), *im.CurrentUtilization)
	assert.Equal(t, int32(70), *im.RecommendedUtilization)
	assert.Equal(t, int32(4), im.TypicalReplicas)
	assert.Equal(t, int32(4), *im.EstimatedReplicas, "at the target the HPA keeps the typical count")
	assert.Equal(t, "With the recommended cpu request 500m, the estimated cpu utilization goes from 35% to 70% against the 70% target "+
		"of HorizontalPodAutoscaler/web; at 4 typical replicas it is estimated to settle at 4.", im.Message)
	assert.Nil(t, appScaling(t, s).Memory.Impact, "the HPA does not scale on memory")
}

func TestEstimateImpact_LoweredRequestScalesOut(t *testing.T) {
	s, _ := applyWithImpact(Input{
		WorkloadKind: "Deployment", HPAs: []HPA{cpuHPA(70)}, Signals: steadySignals(), Current: currentCPU("500m"),
	}, func(r *strategy.Recommendation) { r.Requests.CPU = q("250m") })
	im := appScaling(t, s).CPU.Impact
	require.NotNil(t, im)
	assert.Equal(t, int32(140), *im.RecommendedUtilization)
	assert.Equal(t, int32(8), *im.EstimatedReplicas, "ceil(4 * 140/70)")
	assert.Contains(t, im.Message, "scale-out")

	s, _ = applyWithImpact(Input{
		WorkloadKind: "Deployment", HPAs: []HPA{cpuHPA(70)}, Signals: steadySignals(),
	}, func(r *strategy.Recommendation) { r.Requests.CPU = q("50m") })
	im = appScaling(t, s).CPU.Impact
	assert.Equal(t, int32(10), *im.EstimatedReplicas, "bounded by maxReplicas")
	assert.Nil(t, im.CurrentUtilization, "no current request")
	assert.Contains(t, im.Message, "is 700% against")
}

func TestEstimateImpact_RaisedRequestStopsAtMinReplicas(t *testing.T) {
	s, _ := applyWithImpact(Input{
		WorkloadKind: "Deployment", HPAs: []HPA{cpuHPA(70)}, Signals: steadySignals(),
	}, func(r *strategy.Recommendation) { r.Requests.CPU = q("2") })
	im := appScaling(t, s).CPU.Impact
	assert.Equal(t, int32(18), *im.RecommendedUtilization)
	assert.Equal(t, int32(2), *im.EstimatedReplicas, "ceil(4 * 18/70) = 2 = minReplicas")
}

func TestEstimateImpact_OnlyResourceUtilizationMatters(t *testing.T) {
	h := cpuHPA(60)
	h.OtherMetrics = []string{"External queue_depth", "memory AverageValue"}
	s, recs := applyWithImpact(Input{WorkloadKind: "Deployment", HPAs: []HPA{h}, Signals: steadySignals()}, nil)
	assert.Equal(t, "584m", recs[0].Requests.CPU.String(), "350m / 60%")
	assert.Equal(t, "400Mi", recs[0].Requests.Memory.String(), "a memory AverageValue target does not depend on the request")
	c := appScaling(t, s)
	require.NotNil(t, c.CPU.Impact)
	assert.Contains(t, c.CPU.Impact.Message, "(it scales on External queue_depth, memory AverageValue)")
	assert.Nil(t, c.Memory.Impact)
}

func TestEstimateImpact_ContainerResourceTarget(t *testing.T) {
	other := HPA{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", Targets: []autoscalingv1alpha1.UtilizationTarget{
		{Resource: "cpu", Container: "sidecar", AverageUtilization: 50},
	}}
	s, recs := applyWithImpact(Input{WorkloadKind: "Deployment", HPAs: []HPA{other}, Signals: steadySignals()}, nil)
	assert.Equal(t, "300m", recs[0].Requests.CPU.String(), "a target of another container does not apply")
	assert.Nil(t, appScaling(t, s).CPU.Impact)

	mine := other
	mine.Targets = []autoscalingv1alpha1.UtilizationTarget{{Resource: "memory", Container: "app", AverageUtilization: 80}}
	s, _ = applyWithImpact(Input{WorkloadKind: "Deployment", HPAs: []HPA{mine}, Signals: steadySignals()}, nil)
	im := appScaling(t, s).Memory.Impact
	require.NotNil(t, im)
	assert.Equal(t, int32(80), im.TargetUtilization)
}

func TestEstimateImpact_ScaledObject(t *testing.T) {
	so := HPA{Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: "web", MinReplicas: i32(0), MaxReplicas: i32(100),
		Targets: []autoscalingv1alpha1.UtilizationTarget{{Resource: "cpu", AverageUtilization: 70}}}
	s, _ := applyWithImpact(Input{WorkloadKind: "Deployment", HPAs: []HPA{so}, Signals: steadySignals()},
		func(r *strategy.Recommendation) { r.Requests.CPU = q("350m") })
	im := appScaling(t, s).CPU.Impact
	require.NotNil(t, im)
	assert.Equal(t, "ScaledObject/web", im.Autoscaler)
	assert.Equal(t, int32(6), *im.EstimatedReplicas, "ceil(4 * 100/70)")
}

func TestUtilizationGuard_CompetingAutoscalers(t *testing.T) {
	a, b := cpuHPA(80), cpuHPA(50)
	a.Name, b.Name = "web-a", "web-b"
	s, recs := applyWithImpact(Input{WorkloadKind: "Deployment", HPAs: []HPA{a, b}, Signals: steadySignals()}, nil)
	require.NotEmpty(t, s.Conflicts)
	assert.Equal(t, "700m", recs[0].Requests.CPU.String(), "350m per pod / 50%, the lowest target")
	steps := recs[0].Explanation.Steps(strategy.CPURequest)
	assert.Equal(t, StepUtilizationGuard, steps[len(steps)-1].Key)
	c := appScaling(t, s)
	assert.Equal(t, autoscalingv1alpha1.ScalingSizingPerPod, c.CPU.Sizing)
	assert.Contains(t, c.CPU.Reason, "Several horizontal autoscalers compete")
	assert.Contains(t, c.CPU.Reason, "50% target of HorizontalPodAutoscaler web-b")
	require.NotNil(t, c.CPU.Impact)
	assert.Equal(t, "HorizontalPodAutoscaler/web-b", c.CPU.Impact.Autoscaler)
	assert.Equal(t, int32(50), *c.CPU.Impact.RecommendedUtilization)
	assert.Nil(t, c.Memory.Impact)
}

func TestUtilizationGuard_NotNeeded(t *testing.T) {
	a, b := cpuHPA(20), cpuHPA(30)
	a.Name, b.Name = "web-a", "web-b"
	low := steadySignals()
	u := low.Containers["app"]
	u.CPU.TotalMedian = f(0.2)
	low.Containers["app"] = u
	_, recs := applyWithImpact(Input{WorkloadKind: "Deployment", HPAs: []HPA{a, b}, Signals: low}, nil)
	assert.Equal(t, "300m", recs[0].Requests.CPU.String(), "50m per pod / 20% = 250m is below the per-pod request")
}

func TestUtilizationGuard_RespectsMaxRail(t *testing.T) {
	a, b := cpuHPA(80), cpuHPA(50)
	a.Name, b.Name = "web-a", "web-b"
	_, recs := applyWithImpact(Input{WorkloadKind: "Deployment", HPAs: []HPA{a, b}, Signals: steadySignals(),
		Rails: Rails{MaxCPU: q("450m")}}, nil)
	assert.Equal(t, "450m", recs[0].Requests.CPU.String())
}

func TestEstimateImpact_NoEstimate(t *testing.T) {
	fixed := cpuHPA(70)
	fixed.MinReplicas, fixed.MaxReplicas = i32(3), i32(3)
	vpaHPA := cpuHPA(70)

	t.Run("no autoscaler", func(t *testing.T) {
		s, _ := applyWithImpact(Input{Signals: steadySignals()}, nil)
		assert.Empty(t, s.Containers)
	})
	t.Run("DaemonSet", func(t *testing.T) {
		s, _ := applyWithImpact(Input{WorkloadKind: "DaemonSet", HPAs: []HPA{cpuHPA(70)}, Signals: steadySignals()}, nil)
		for _, c := range s.Containers {
			assert.Nil(t, c.CPU.Impact)
		}
	})
	t.Run("VPA and HPA on cpu", func(t *testing.T) {
		s, _ := applyWithImpact(Input{WorkloadKind: "Deployment", HPAs: []HPA{vpaHPA}, VPAs: []VPA{vpa("Auto")}, Signals: steadySignals()}, nil)
		assert.Nil(t, appScaling(t, s).CPU.Impact)
	})
	t.Run("fixed replicas", func(t *testing.T) {
		s, recs := applyWithImpact(Input{WorkloadKind: "Deployment", HPAs: []HPA{fixed}, Signals: steadySignals()}, nil)
		assert.Equal(t, "300m", recs[0].Requests.CPU.String(), "no guard with fixed replicas")
		im := appScaling(t, s).CPU.Impact
		require.NotNil(t, im)
		assert.Equal(t, int32(3), *im.EstimatedReplicas)
		assert.Contains(t, im.Message, "replicas are fixed at 3")
	})
	t.Run("no usage", func(t *testing.T) {
		s, _ := applyWithImpact(Input{WorkloadKind: "Deployment", HPAs: []HPA{cpuHPA(70)}, CurrentReplicas: i32(3)}, nil)
		im := appScaling(t, s).CPU.Impact
		require.NotNil(t, im)
		assert.Nil(t, im.RecommendedUtilization)
		assert.Contains(t, im.Message, "no cpu usage is known")
	})
	t.Run("no request", func(t *testing.T) {
		s, _ := applyWithImpact(Input{WorkloadKind: "Deployment", HPAs: []HPA{cpuHPA(70)}, Signals: steadySignals()},
			func(r *strategy.Recommendation) { r.Requests.CPU = nil })
		assert.Contains(t, appScaling(t, s).CPU.Impact.Message, "No cpu request is recommended")
	})
	t.Run("nil summary", func(t *testing.T) {
		EstimateImpact(perPod(), Input{}, nil)
	})
}

func TestEstimateReplicas(t *testing.T) {
	h := &HPA{MinReplicas: i32(2), MaxReplicas: i32(20)}
	assert.Equal(t, int32(10), estimateReplicas(10, 75, 70, h), "within the 10% tolerance")
	assert.Equal(t, int32(12), estimateReplicas(10, 80, 70, h))
	assert.Equal(t, int32(5), estimateReplicas(10, 35, 70, h))
	assert.Equal(t, int32(2), estimateReplicas(10, 1, 70, h))
	assert.Equal(t, int32(20), estimateReplicas(10, 7000, 70, h))
	assert.Equal(t, int32(1), estimateReplicas(3, 1, 70, &HPA{}), "minReplicas defaults to 1")
	assert.Equal(t, int32(5), estimateReplicas(3, 1, 70, &HPA{MinReplicas: i32(5), MaxReplicas: i32(4)}), "inverted bounds keep the minimum")
}
