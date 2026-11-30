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
)

// fit runs Apply then Fit, as the controller does.
func fit(in Input) *autoscalingv1alpha1.AutoscalingFit {
	if in.Metrics == nil {
		in.Metrics = metrics("450m", "480Mi")
	}
	s := Apply(perPod(), in)
	return Fit(in, s)
}

// spikyMemory has a memory baseline of 400Mi; with a 1200Mi P99 the
// P99/P50 ratio is 3.
func spikyMemory() *prometheus.ScalingSignals {
	sig := steadySignals()
	u := sig.Containers["app"]
	u.Memory = prometheus.UsageStats{P50: f(400 * mi), Max: f(1500 * mi), TotalMedian: f(1600 * mi)}
	sig.Containers["app"] = u
	return sig
}

func TestFit(t *testing.T) {
	memHPA := cpuHPA(70)
	memHPA.Targets = []autoscalingv1alpha1.UtilizationTarget{{Resource: "memory", AverageUtilization: 80}}
	external := HPA{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", MaxReplicas: i32(10), OtherMetrics: []string{"External queue_depth"}}
	customCPU := HPA{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", MaxReplicas: i32(10), OtherMetrics: []string{"cpu AverageValue"}}
	keda := cpuHPA(70)
	keda.ManagedBy = "web-so"
	scaledObject := HPA{Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: "web-so", MinReplicas: i32(0), MaxReplicas: i32(20),
		Targets: []autoscalingv1alpha1.UtilizationTarget{{Resource: "cpu", AverageUtilization: 70}}}
	fixed := cpuHPA(70)
	fixed.MinReplicas, fixed.MaxReplicas = i32(3), i32(3)
	memoryVPA := vpa("Auto", VPAPolicy{ContainerName: "*", ControlledResources: []string{"memory"}})
	cpuVPA := vpa("Auto", VPAPolicy{ContainerName: "*", ControlledResources: []string{"cpu"}})

	tests := []struct {
		name        string
		in          Input
		wantRule    string
		wantCPU     autoscalingv1alpha1.ControllerRef // current; the suggestion is the same unless wantMemory changes
		wantMemory  autoscalingv1alpha1.ControllerRef // current
		suggestVPA  bool
		wantReason  string // part of the memory reason
		wantSteady  *bool
		wantPeakMem string
	}{
		{
			name: "HPA on cpu, steady memory: VPA on memory", in: Input{HPAs: []HPA{cpuHPA(70)}, Signals: steadySignals()},
			wantRule:   "hpaCPUWithSteadyMemory",
			wantCPU:    autoscalingv1alpha1.ControllerRef{Kind: "hpa", Name: "web", Metric: "cpu Utilization", TargetUtilization: i32(70)},
			wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			suggestVPA: true, wantReason: "controlledResources [memory]", wantSteady: ptrBool(true), wantPeakMem: "1.07",
		},
		{
			name: "fixed replicas still scale on cpu by definition", in: Input{HPAs: []HPA{fixed}, Signals: steadySignals()},
			wantRule:   "hpaCPUWithSteadyMemory",
			wantCPU:    autoscalingv1alpha1.ControllerRef{Kind: "hpa", Name: "web", Metric: "cpu Utilization", TargetUtilization: i32(70)},
			wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			suggestVPA: true, wantSteady: ptrBool(true),
		},
		{
			name: "KEDA-managed HPA on cpu", in: Input{HPAs: []HPA{keda}, Signals: steadySignals()},
			wantRule:   "hpaCPUWithSteadyMemory",
			wantCPU:    autoscalingv1alpha1.ControllerRef{Kind: "keda", Name: "web-so", Metric: "cpu Utilization", TargetUtilization: i32(70)},
			wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			suggestVPA: true,
		},
		{
			name: "ScaledObject with scale to zero", in: Input{HPAs: []HPA{scaledObject}, Signals: steadySignals()},
			wantRule:   "hpaCPUWithSteadyMemory",
			wantCPU:    autoscalingv1alpha1.ControllerRef{Kind: "keda", Name: "web-so", Metric: "cpu Utilization", TargetUtilization: i32(70)},
			wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			suggestVPA: true,
		},
		{
			name: "HPA on a cpu AverageValue metric", in: Input{HPAs: []HPA{customCPU}, Signals: steadySignals()},
			wantRule:   "hpaCPUWithSteadyMemory",
			wantCPU:    autoscalingv1alpha1.ControllerRef{Kind: "hpa", Name: "web", Metric: "cpu AverageValue"},
			wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			suggestVPA: true,
		},
		{
			name: "no autoscaler", in: Input{Signals: steadySignals()},
			wantRule: FitRuleNoChange, wantCPU: autoscalingv1alpha1.ControllerRef{Kind: "none"}, wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			wantReason: "no HPA or KEDA ScaledObject scales the workload on cpu",
		},
		{
			name: "HPA on cpu, spiky memory", in: Input{HPAs: []HPA{cpuHPA(70)}, Signals: spikyMemory(), Metrics: metrics("450m", "1200Mi")},
			wantRule:   FitRuleNoChange,
			wantCPU:    autoscalingv1alpha1.ControllerRef{Kind: "hpa", Name: "web", Metric: "cpu Utilization", TargetUtilization: i32(70)},
			wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			wantReason: "memory usage is spiky (P99/P50 3.00", wantSteady: ptrBool(false), wantPeakMem: "3.00",
		},
		{
			name: "HPA on cpu, memory variability unknown", in: Input{HPAs: []HPA{cpuHPA(70)}},
			wantRule:   FitRuleNoChange,
			wantCPU:    autoscalingv1alpha1.ControllerRef{Kind: "hpa", Name: "web", Metric: "cpu Utilization", TargetUtilization: i32(70)},
			wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			wantReason: "memory variability is unknown",
		},
		{
			name: "HPA on memory", in: Input{HPAs: []HPA{memHPA}, Signals: steadySignals()},
			wantRule:   FitRuleNoChange,
			wantCPU:    autoscalingv1alpha1.ControllerRef{Kind: "none"},
			wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "hpa", Name: "web", Metric: "memory Utilization", TargetUtilization: i32(80)},
			wantReason: "no HPA or KEDA ScaledObject scales the workload on cpu",
		},
		{
			name: "HPA on external metrics only", in: Input{HPAs: []HPA{external}, Signals: steadySignals()},
			wantRule: FitRuleNoChange, wantCPU: autoscalingv1alpha1.ControllerRef{Kind: "none"}, wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			wantReason: "no HPA or KEDA ScaledObject scales the workload on cpu",
		},
		{
			name: "two HPAs", in: Input{HPAs: []HPA{cpuHPA(70), external}, Signals: steadySignals()},
			wantRule:   FitRuleNoChange,
			wantCPU:    autoscalingv1alpha1.ControllerRef{Kind: "hpa", Name: "web", Metric: "cpu Utilization", TargetUtilization: i32(70)},
			wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			wantReason: "2 horizontal autoscalers",
		},
		{
			name: "existing VPA on memory alongside the HPA", in: Input{HPAs: []HPA{cpuHPA(70)}, VPAs: []VPA{memoryVPA}, Signals: steadySignals()},
			wantRule:   FitRuleNoChange,
			wantCPU:    autoscalingv1alpha1.ControllerRef{Kind: "hpa", Name: "web", Metric: "cpu Utilization", TargetUtilization: i32(70)},
			wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "vpa", Name: "web", UpdateMode: "Auto", ControlledResources: []string{"memory"}},
			wantReason: "memory is already controlled by VPA web (updateMode Auto)",
		},
		{
			name: "existing VPA on cpu only", in: Input{HPAs: []HPA{cpuHPA(70)}, VPAs: []VPA{cpuVPA}, Signals: steadySignals()},
			wantRule:   FitRuleNoChange,
			wantCPU:    autoscalingv1alpha1.ControllerRef{Kind: "hpa", Name: "web", Metric: "cpu Utilization", TargetUtilization: i32(70)},
			wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			wantReason: "a VPA already targets the workload",
		},
		{
			name: "DaemonSet ignores HPAs", in: Input{WorkloadKind: "DaemonSet", HPAs: []HPA{cpuHPA(70)}, Signals: steadySignals()},
			wantRule: FitRuleNoChange, wantCPU: autoscalingv1alpha1.ControllerRef{Kind: "none"}, wantMemory: autoscalingv1alpha1.ControllerRef{Kind: "none"},
			wantReason: "a DaemonSet cannot be scaled horizontally",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fit(tt.in)
			require.NotNil(t, got)
			assert.Equal(t, tt.wantRule, got.Rule)
			assert.Equal(t, tt.wantCPU, got.CPU.CurrentController, "cpu current")
			assert.Equal(t, tt.wantCPU, got.CPU.SuggestedController, "cpu is never changed")
			assert.False(t, got.CPU.Change)
			assert.NotEqual(t, autoscalingv1alpha1.ControllerKindVPA, got.CPU.SuggestedController.Kind, "no VPA on cpu")
			assert.Equal(t, tt.wantMemory, got.Memory.CurrentController, "memory current")
			if tt.suggestVPA {
				assert.True(t, got.Memory.Change)
				assert.Equal(t, autoscalingv1alpha1.ControllerRef{Kind: "vpa", ControlledResources: []string{"memory"}}, got.Memory.SuggestedController)
			} else {
				assert.False(t, got.Memory.Change)
				assert.Equal(t, tt.wantMemory, got.Memory.SuggestedController)
				assert.Contains(t, got.Memory.Reason, "No change suggested: ")
				assert.Contains(t, got.CPU.Reason, "No change suggested: ")
			}
			assert.Contains(t, got.Memory.Reason, tt.wantReason)
			if tt.wantSteady != nil {
				require.NotNil(t, got.Memory.Evidence.Steady)
				assert.Equal(t, *tt.wantSteady, *got.Memory.Evidence.Steady)
			}
			if tt.wantPeakMem != "" {
				assert.Equal(t, tt.wantPeakMem, got.Memory.Evidence.PeakToBaseline)
				assert.Equal(t, "app", got.Memory.Evidence.Container)
			}
			assert.Equal(t, "2.00", got.Memory.Evidence.SpikeThreshold)
		})
	}
}

func TestFit_VPAModesAndPartialPolicies(t *testing.T) {
	for _, mode := range []string{"Off", "Initial", "Auto"} {
		t.Run(mode, func(t *testing.T) {
			got := fit(Input{VPAs: []VPA{vpa(mode)}, Signals: steadySignals()})
			want := autoscalingv1alpha1.ControllerRef{Kind: "vpa", Name: "web", UpdateMode: mode, ControlledResources: []string{"cpu", "memory"}}
			assert.Equal(t, want, got.CPU.CurrentController)
			assert.Equal(t, want, got.Memory.CurrentController)
			assert.Equal(t, FitRuleNoChange, got.Rule)
			assert.False(t, got.CPU.Change || got.Memory.Change)
		})
	}
	t.Run("only some containers", func(t *testing.T) {
		in := Input{
			VPAs:    []VPA{vpa("Auto", VPAPolicy{ContainerName: "*", Mode: "Off"}, VPAPolicy{ContainerName: "app"})},
			Signals: steadySignals(),
			Metrics: []prometheus.ContainerMetrics{{ContainerName: "app"}, {ContainerName: "sidecar"}},
		}
		got := Fit(in, Apply(perPod(), in))
		assert.Equal(t, []string{"app"}, got.Memory.CurrentController.Containers)
	})
	t.Run("off for every container", func(t *testing.T) {
		got := fit(Input{HPAs: []HPA{cpuHPA(70)}, VPAs: []VPA{vpa("Auto", VPAPolicy{ContainerName: "*", Mode: "Off"})}, Signals: steadySignals()})
		assert.Equal(t, autoscalingv1alpha1.ControllerKindNone, got.Memory.CurrentController.Kind)
		assert.Contains(t, got.Memory.Reason, "a VPA already targets the workload")
	})
}

func TestFit_NoContainers(t *testing.T) {
	assert.Nil(t, Fit(Input{}, nil))
}

func TestFit_SpikyWithoutRatio(t *testing.T) {
	sig := steadySignals()
	u := sig.Containers["app"]
	u.Memory = prometheus.UsageStats{P50: f(0), Max: f(500 * mi), TotalMedian: f(1600 * mi)}
	sig.Containers["app"] = u
	got := fit(Input{HPAs: []HPA{cpuHPA(70)}, Signals: sig})
	require.NotNil(t, got.Memory.Evidence.Steady)
	assert.False(t, *got.Memory.Evidence.Steady, "a zero baseline with a peak is spiky")
	assert.Equal(t, FitRuleNoChange, got.Rule)
}

// A rule that suggests a VPA on cpu is overridden while a horizontal
// autoscaler scales on cpu.
func TestFit_NeverSuggestsVPAOnCPUWithHPA(t *testing.T) {
	f := &fitFacts{
		horizontals: 1,
		current: map[string]autoscalingv1alpha1.ControllerRef{
			ResourceCPU:    {Kind: autoscalingv1alpha1.ControllerKindHPA, Name: "web", Metric: "cpu Utilization"},
			ResourceMemory: {Kind: autoscalingv1alpha1.ControllerKindNone},
		},
		evidence: map[string]autoscalingv1alpha1.FitEvidence{},
	}
	bad := []fitRule{{
		name: "bad",
		suggest: func(*fitFacts) map[string]fitSuggestion {
			return map[string]fitSuggestion{ResourceCPU: {controller: autoscalingv1alpha1.ControllerRef{Kind: autoscalingv1alpha1.ControllerKindVPA}}}
		},
	}}
	got := applyFitRules(f, bad)
	assert.Equal(t, autoscalingv1alpha1.ControllerKindHPA, got.CPU.SuggestedController.Kind)
	assert.False(t, got.CPU.Change)
	assert.Equal(t, FitRuleNoChange, got.Rule)
	assert.Contains(t, got.CPU.Reason, "a VPA must not control cpu while HPA web scales on it")
}

func ptrBool(b bool) *bool { return &b }
