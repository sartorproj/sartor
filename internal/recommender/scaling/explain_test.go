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
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// assertExplained checks that every recommended value has steps and that
// the output of the last step is the value.
func assertExplained(t *testing.T, recs []strategy.Recommendation) {
	t.Helper()
	for i := range recs {
		for _, v := range strategy.Values {
			val := v.Get(&recs[i])
			if val == nil {
				continue
			}
			steps := recs[i].Explanation.Steps(v)
			if !assert.NotEmpty(t, steps, "%s of %s has steps", v, recs[i].ContainerName) {
				continue
			}
			want := strategy.QuantityValue("", v.Resource(), val)
			assert.Equal(t, want, steps[len(steps)-1].Output, "the last step of the %s of %s is the value %s", v, recs[i].ContainerName, val)
			for _, s := range steps {
				assert.NotEmpty(t, s.Key)
				assert.NotEmpty(t, s.Label)
				assert.NotEmpty(t, s.Basis)
			}
		}
	}
}

type stepView struct {
	key, out string
	basis    autoscalingv1alpha1.StepBasis
}

func viewSteps(steps []autoscalingv1alpha1.CalculationStep) []stepView {
	out := make([]stepView, 0, len(steps))
	for _, s := range steps {
		out = append(out, stepView{s.Key, s.Output.Value, s.Basis})
	}
	return out
}

func input(steps []autoscalingv1alpha1.CalculationStep, key, name string) string {
	for _, s := range steps {
		if s.Key != key {
			continue
		}
		for _, in := range s.Inputs {
			if in.Name == name {
				return in.Value + " " + in.Unit
			}
		}
	}
	return ""
}

// The HPA example: 780m summed over pods at 20 typical replicas is 39m per
// pod; at a 60% target that is 65m, raised to the 100m MinCPU rail.
func TestExplain_HPAAveragePerPod(t *testing.T) {
	sig := steadySignals()
	u := sig.Containers["app"]
	u.CPU.TotalMedian = f(0.78)
	sig.Containers["app"] = u
	sig.Replicas = prometheus.ReplicaHistory{Min: f(12), Median: f(20), Max: f(28)}
	h := cpuHPA(60)
	h.MinReplicas, h.MaxReplicas = i32(2), i32(30)

	recs := perPod()
	Apply(recs, Input{HPAs: []HPA{h}, Signals: sig, Rails: Rails{MinCPU: q("100m")}})
	assert.Equal(t, "100m", recs[0].Requests.CPU.String())
	steps := recs[0].Explanation.Steps(strategy.CPURequest)
	assert.Equal(t, []stepView{
		{"totalMedian", "780", autoscalingv1alpha1.StepBasisTotal},
		{"divideByReplicas", "39", autoscalingv1alpha1.StepBasisAveragePerPod},
		{"divideByTargetUtilization", "65", autoscalingv1alpha1.StepBasisAveragePerPod},
		{"minCPU", "100", autoscalingv1alpha1.StepBasisRule},
	}, viewSteps(steps))
	assert.Equal(t, "20 replicas", input(steps, "divideByReplicas", "typicalReplicas"))
	assert.Equal(t, "60 percent", input(steps, "divideByTargetUtilization", "targetUtilization"))
	assert.Equal(t, "65 millicores", input(steps, "minCPU", "value"))
	assert.Contains(t, steps[1].Label, "20 typical replicas (the median replica count over the analysis window")
	assert.Equal(t, autoscalingv1alpha1.StepUnitMillicores, steps[0].Output.Unit)

	assert.Equal(t, []stepView{{"p95", "419430400", autoscalingv1alpha1.StepBasisBusiestPod}},
		viewSteps(recs[0].Explanation.Steps(strategy.MemoryRequest)), "memory has no target: the strategy's steps are kept")
	assertExplained(t, recs)
}

func TestExplain_HPARoundsUpAndRaisesLimit(t *testing.T) {
	recs := perPod()
	Apply(recs, Input{HPAs: []HPA{cpuHPA(30)}, Signals: steadySignals()})
	// 1.4 cores / 4 = 350m; / 30% = 1166.667m, rounded up to 1167m.
	assert.Equal(t, "1167m", recs[0].Requests.CPU.String())
	assert.Equal(t, []stepView{
		{"totalMedian", "1400", autoscalingv1alpha1.StepBasisTotal},
		{"divideByReplicas", "350", autoscalingv1alpha1.StepBasisAveragePerPod},
		{"divideByTargetUtilization", "1166.667", autoscalingv1alpha1.StepBasisAveragePerPod},
		{"roundUp", "1167", autoscalingv1alpha1.StepBasisRule},
	}, viewSteps(recs[0].Explanation.Steps(strategy.CPURequest)))
	limit := viewSteps(recs[0].Explanation.Steps(strategy.CPULimit))
	assert.Equal(t, stepView{"limitCoversRequest", "1167", autoscalingv1alpha1.StepBasisRule}, limit[len(limit)-1])
	assertExplained(t, recs)
}

func TestExplain_HPAMemoryTargetAndMaxRail(t *testing.T) {
	h := cpuHPA(10)
	h.Targets = append(h.Targets, autoscalingv1alpha1.UtilizationTarget{Resource: "memory", AverageUtilization: 80})
	recs := perPod()
	Apply(recs, Input{HPAs: []HPA{h}, Signals: steadySignals(), Rails: Rails{MaxCPU: q("1")}})
	cpu := viewSteps(recs[0].Explanation.Steps(strategy.CPURequest))
	assert.Equal(t, stepView{"maxCPU", "1000", autoscalingv1alpha1.StepBasisRule}, cpu[len(cpu)-1])
	assert.Equal(t, []stepView{
		{"totalMedian", "1677721600", autoscalingv1alpha1.StepBasisTotal},
		{"divideByReplicas", "419430400", autoscalingv1alpha1.StepBasisAveragePerPod},
		{"divideByTargetUtilization", "524288000", autoscalingv1alpha1.StepBasisAveragePerPod},
	}, viewSteps(recs[0].Explanation.Steps(strategy.MemoryRequest)))
	assertExplained(t, recs)
}

func TestExplain_CurrentReplicaCount(t *testing.T) {
	sig := steadySignals()
	sig.Replicas = prometheus.ReplicaHistory{}
	recs := perPod()
	Apply(recs, Input{HPAs: []HPA{cpuHPA(70)}, Signals: sig, CurrentReplicas: i32(7)})
	steps := recs[0].Explanation.Steps(strategy.CPURequest)
	require.Len(t, steps, 4)
	assert.Contains(t, steps[1].Label, "7 typical replicas (the current replica count")
	assert.Equal(t, "roundUp", steps[3].Key, "200m / 70% = 285.714m")
	assertExplained(t, recs)
}

func TestExplain_BusiestPodFallback(t *testing.T) {
	sig := steadySignals()
	u := sig.Containers["app"]
	u.CPU.TotalMedian = nil
	sig.Containers["app"] = u
	recs := perPod()
	Apply(recs, Input{HPAs: []HPA{cpuHPA(80)}, Signals: sig})
	assert.Equal(t, []stepView{
		{"busiestPodMedian", "400", autoscalingv1alpha1.StepBasisBusiestPod},
		{"divideByTargetUtilization", "500", autoscalingv1alpha1.StepBasisBusiestPod},
	}, viewSteps(recs[0].Explanation.Steps(strategy.CPURequest)))
	assertExplained(t, recs)
}

// Without an HPA adjustment the strategy's busiest-pod steps are kept and
// no step is an average per pod.
func TestExplain_NoAveragePerPodWithoutHPA(t *testing.T) {
	scaledToZero := steadySignals()
	scaledToZero.Replicas = prometheus.ReplicaHistory{Min: f(0), Median: f(0), Max: f(3)}
	fixed := cpuHPA(70)
	fixed.MinReplicas, fixed.MaxReplicas = i32(3), i32(3)
	zeroable := cpuHPA(70)
	zeroable.MinReplicas = i32(0)
	externalOnly := HPA{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", OtherMetrics: []string{"External queue_depth"}}

	for name, in := range map[string]Input{
		"no autoscaler":    {Signals: steadySignals()},
		"fixed replicas":   {HPAs: []HPA{fixed}, Signals: steadySignals()},
		"scaled to zero":   {HPAs: []HPA{zeroable}, Signals: scaledToZero},
		"external metrics": {HPAs: []HPA{externalOnly}, Signals: steadySignals()},
		"no replica history, request above the guard": {HPAs: []HPA{cpuHPA(30)}, Signals: &prometheus.ScalingSignals{Containers: map[string]prometheus.UsageSignals{
			"app": {CPU: prometheus.UsageStats{P50: f(0.05)}, Memory: prometheus.UsageStats{P50: f(100 * mi)}},
		}}},
		"VPA steady": {VPAs: []VPA{vpa("Auto")}, Signals: steadySignals(), Metrics: metrics("450m", "480Mi")},
	} {
		t.Run(name, func(t *testing.T) {
			recs := perPod()
			Apply(recs, in)
			for _, v := range strategy.Values {
				assert.Equal(t, []stepView{{"p95", strategy.QuantityValue("", v.Resource(), v.Get(&recs[0])).Value, autoscalingv1alpha1.StepBasisBusiestPod}},
					viewSteps(recs[0].Explanation.Steps(v)), v.String())
			}
		})
	}
}

func TestExplain_VPABaseline(t *testing.T) {
	recs := perPod()
	Apply(recs, Input{VPAs: []VPA{vpa("Auto")}, Signals: spikySignals(), Metrics: metrics("600m", "410Mi"), Rails: Rails{MinCPU: q("125m")}})
	assert.Equal(t, "125m", recs[0].Requests.CPU.String())
	steps := recs[0].Explanation.Steps(strategy.CPURequest)
	assert.Equal(t, []stepView{
		{"baselineP50", "100", autoscalingv1alpha1.StepBasisBusiestPod},
		{"baselineBuffer", "120", autoscalingv1alpha1.StepBasisBusiestPod},
		{"minCPU", "125", autoscalingv1alpha1.StepBasisRule},
		{"lowerToBaseline", "125", autoscalingv1alpha1.StepBasisRule},
	}, viewSteps(steps))
	assert.Equal(t, "300 millicores", input(steps, "lowerToBaseline", "value"), "the per-pod request it replaced")
	assertExplained(t, recs)
}

func TestExplain_OOMFloor(t *testing.T) {
	current := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app": {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("1Gi")}},
	}
	h := cpuHPA(70)
	h.Targets = []autoscalingv1alpha1.UtilizationTarget{{Resource: "memory", AverageUtilization: 90}}
	recs := perPod()
	Apply(recs, Input{HPAs: []HPA{h}, Signals: steadySignals(), Current: current, OOMKilled: []string{"app"}})
	steps := viewSteps(recs[0].Explanation.Steps(strategy.MemoryRequest))
	assert.Equal(t, stepView{"oomFloor", "1073741824", autoscalingv1alpha1.StepBasisRule}, steps[len(steps)-1])
	assertExplained(t, recs)
}

func TestExplain_ThrottleFloor(t *testing.T) {
	current := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app": {Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("800m")}},
	}
	want := stepView{"throttleFloor", "800", autoscalingv1alpha1.StepBasisRule}

	recs := perPod()
	Apply(recs, Input{HPAs: []HPA{cpuHPA(70)}, Signals: steadySignals(), Current: current, Throttled: []string{"app"}})
	assert.Equal(t, "800m", recs[0].Requests.CPU.String(), "not the 500m of the utilization target")
	steps := viewSteps(recs[0].Explanation.Steps(strategy.CPURequest))
	assert.Equal(t, want, steps[len(steps)-1])
	assertExplained(t, recs)

	recs = perPod()
	s := Apply(recs, Input{VPAs: []VPA{vpa("Auto")}, Signals: spikySignals(), Metrics: metrics("600m", "410Mi"), Current: current, Throttled: []string{"app"}})
	require.Len(t, s.VPA, 1)
	assert.Equal(t, "800m", s.VPA[0].Containers[0].MinAllowed.CPU.String(), "the VPA must not lower it either")

	recs = perPod()
	Apply(recs, Input{HPAs: []HPA{cpuHPA(70)}, Signals: steadySignals(), Current: current, Throttled: []string{"other"}})
	assert.Equal(t, "500m", recs[0].Requests.CPU.String())
}

func TestExplain_MultipleContainers(t *testing.T) {
	sig := steadySignals()
	sig.Containers["sidecar"] = prometheus.UsageSignals{CPU: prometheus.UsageStats{P50: f(0.01), Max: f(0.02), TotalMedian: f(0.04)}}
	recs := withSourceSteps([]strategy.Recommendation{
		perPod()[0],
		{ContainerName: "sidecar", Requests: strategy.ResourceValues{CPU: q("20m")}},
	})
	Apply(recs, Input{HPAs: []HPA{cpuHPA(50)}, Signals: sig})
	assert.Equal(t, "700m", recs[0].Requests.CPU.String())
	assert.Equal(t, "20m", recs[1].Requests.CPU.String(), "40m / 4 / 50%")
	sidecar := viewSteps(recs[1].Explanation.Steps(strategy.CPURequest))
	assert.Equal(t, []stepView{
		{"totalMedian", "40", autoscalingv1alpha1.StepBasisTotal},
		{"divideByReplicas", "10", autoscalingv1alpha1.StepBasisAveragePerPod},
		{"divideByTargetUtilization", "20", autoscalingv1alpha1.StepBasisAveragePerPod},
	}, sidecar)
	assert.Equal(t, "1400 millicores", input(recs[0].Explanation.Steps(strategy.CPURequest), "divideByReplicas", "total"))
	assertExplained(t, recs)
}

func TestExplain_CopiesAreIndependent(t *testing.T) {
	recs := perPod()
	cp := recs[0]
	Apply(recs, Input{HPAs: []HPA{cpuHPA(70)}, Signals: steadySignals()})
	assert.Len(t, cp.Explanation.Steps(strategy.CPURequest), 1, "a copy taken before Apply keeps its steps")
	cp.Explanation.Add(strategy.CPULimit, strategy.NewStep("x", "x", autoscalingv1alpha1.StepBasisRule, autoscalingv1alpha1.StepValue{}))
	assert.Len(t, recs[0].Explanation.Steps(strategy.CPULimit), 1, "appending to a copy does not change the original")
}
