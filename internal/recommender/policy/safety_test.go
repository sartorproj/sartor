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

package policy

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

func current(cpuReq, cpuLim, memReq, memLim string) autoscalingv1alpha1.ResourceRequirements {
	set := func(cpu, mem string) *autoscalingv1alpha1.ResourceValues {
		v := &autoscalingv1alpha1.ResourceValues{}
		if cpu != "" {
			v.CPU = q(cpu)
		}
		if mem != "" {
			v.Memory = q(mem)
		}
		return v
	}
	return autoscalingv1alpha1.ResourceRequirements{Requests: set(cpuReq, memReq), Limits: set(cpuLim, memLim)}
}

func TestApply_Safety(t *testing.T) {
	const killed = "was OOM-killed once in the last 7 days"
	headroom := Resolve(nil, nil)
	headroom.MemoryLimit, headroom.MemoryHeadroomPercent = autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom, 25

	// Without evidence the recommendation is 300m, no cpu limit, 800Mi/800Mi.
	tests := []struct {
		name    string
		cfg     *Config
		safety  *Safety
		rails   Rails
		lr      *autoscalingv1alpha1.LimitRangeConstraints
		want    [4]string
		guard   autoscalingv1alpha1.GuardKind
		clamped bool
		warning string
	}{
		{
			name:   "OOM: raised above the limit it was killed at, the request follows",
			safety: &Safety{Current: current("500m", "", "1Gi", "1Gi"), OOMKilled: killed, OOMMemory: q("1Gi")},
			want:   [4]string{"300m", "none", "1229Mi", "1229Mi"}, guard: autoscalingv1alpha1.GuardOOMHistory, clamped: true,
		},
		{
			name:   "OOM: a limit raised since then is kept, not raised again",
			safety: &Safety{Current: current("", "", "2Gi", "2Gi"), OOMKilled: killed, OOMMemory: q("1Gi")},
			want:   [4]string{"300m", "none", "2Gi", "2Gi"}, guard: autoscalingv1alpha1.GuardOOMHistory, clamped: true,
		},
		{
			name:   "OOM: the usage already asks for more",
			safety: &Safety{Current: current("", "", "256Mi", "512Mi"), OOMKilled: killed, OOMMemory: q("512Mi")},
			want:   [4]string{"300m", "none", "800Mi", "800Mi"}, guard: autoscalingv1alpha1.GuardOOMHistory,
		},
		{
			name:   "OOM: unknown memory at the kill only keeps the current values",
			safety: &Safety{Current: current("", "", "1Gi", "2Gi"), OOMKilled: killed},
			want:   [4]string{"300m", "none", "2Gi", "2Gi"}, guard: autoscalingv1alpha1.GuardOOMHistory, clamped: true,
		},
		{
			name: "OOM: with headroom only the limit is raised", cfg: &headroom,
			safety: &Safety{Current: current("", "", "512Mi", "1Gi"), OOMKilled: killed, OOMMemory: q("1Gi")},
			want:   [4]string{"300m", "none", "512Mi", "1229Mi"}, guard: autoscalingv1alpha1.GuardOOMHistory, clamped: true,
		},
		{
			name: "OOM: without a limit the request is raised", cfg: &headroom,
			safety: &Safety{Current: current("", "", "1Gi", ""), OOMKilled: killed, OOMMemory: q("1Gi")},
			want:   [4]string{"300m", "none", "1229Mi", "1229Mi"}, guard: autoscalingv1alpha1.GuardOOMHistory, clamped: true,
		},
		{
			name:   "OOM: the raise stops at the rail",
			safety: &Safety{Current: current("", "", "1Gi", "1Gi"), OOMKilled: killed, OOMMemory: q("1Gi")},
			rails:  Rails{MaxMemory: q("1100Mi")},
			want:   [4]string{"300m", "none", "1100Mi", "1100Mi"}, guard: autoscalingv1alpha1.GuardOOMHistory, clamped: true,
		},
		{
			name:   "OOM: a rail below the current value does not lower it",
			safety: &Safety{Current: current("", "", "1Gi", "1Gi"), OOMKilled: killed, OOMMemory: q("1Gi")},
			rails:  Rails{MaxMemory: q("900Mi")},
			want:   [4]string{"300m", "none", "1Gi", "1Gi"}, guard: autoscalingv1alpha1.GuardOOMHistory, clamped: true,
		},
		{
			name:   "OOM: a LimitRange maximum wins and is reported",
			safety: &Safety{Current: current("", "", "1Gi", "1Gi"), OOMKilled: killed, OOMMemory: q("1Gi")},
			lr:     &autoscalingv1alpha1.LimitRangeConstraints{Names: []string{"example"}, Max: &autoscalingv1alpha1.ResourceValues{Memory: q("900Mi")}},
			want:   [4]string{"300m", "none", "900Mi", "900Mi"}, guard: autoscalingv1alpha1.GuardOOMHistory, clamped: true,
			warning: "The memory request had to be lowered from 1Gi to 900Mi although the container ran short of it; write-back skips the container.",
		},
		{
			name:   "throttled: a higher limit is recommended although the policy is no-limit",
			safety: &Safety{Current: current("500m", "1", "", ""), ThrottledPercent: 25, ThrottledLimit: q("1")},
			want:   [4]string{"500m", "1500m", "800Mi", "800Mi"}, guard: autoscalingv1alpha1.GuardCPUThrottling, clamped: true,
			warning: "the P95 is a lower bound of what it needs",
		},
		{
			name:   "throttled: a limit raised since then is kept, not raised again",
			safety: &Safety{Current: current("100m", "2", "", ""), ThrottledPercent: 60, ThrottledLimit: q("1")},
			want:   [4]string{"300m", "2", "800Mi", "800Mi"}, guard: autoscalingv1alpha1.GuardCPUThrottling, clamped: true,
		},
		{
			name:   "throttled: the raise stops at the rail",
			safety: &Safety{Current: current("100m", "1", "", ""), ThrottledPercent: 60, ThrottledLimit: q("1")},
			rails:  Rails{MaxCPU: q("1200m")},
			want:   [4]string{"300m", "1200m", "800Mi", "800Mi"}, guard: autoscalingv1alpha1.GuardCPUThrottling, clamped: true,
		},
		{
			name:   "throttled: an unknown limit is not raised",
			safety: &Safety{Current: current("100m", "1", "", ""), ThrottledPercent: 60},
			want:   [4]string{"300m", "1", "800Mi", "800Mi"}, guard: autoscalingv1alpha1.GuardCPUThrottling, clamped: true,
			warning: "raise or remove the cpu limit 1 by hand",
		},
		{
			name:   "throttled by a LimitRange default",
			safety: &Safety{Current: current("100m", "", "", ""), ThrottledPercent: 60, ThrottledLimit: q("1"), DefaultCPULimit: q("1")},
			want:   [4]string{"300m", "1500m", "800Mi", "800Mi"}, guard: autoscalingv1alpha1.GuardCPUThrottling, clamped: true,
			warning: "The cpu limit 1 that throttles the container is a LimitRange default.",
		},
		{
			name:    "some throttling is only reported",
			safety:  &Safety{Current: current("500m", "1", "", ""), ThrottledPercent: 24, ThrottledLimit: q("1")},
			want:    [4]string{"300m", "none", "800Mi", "800Mi"},
			warning: "The container was throttled in 24% of its cpu periods",
		},
		{
			name:   "little throttling is ignored",
			safety: &Safety{Current: current("500m", "1", "", ""), ThrottledPercent: 4},
			want:   [4]string{"300m", "none", "800Mi", "800Mi"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recs, cfg := perPod(), Resolve(nil, nil)
			if tt.cfg != nil {
				cfg = *tt.cfg
			}
			// The caller floors the requests before the policy runs.
			res := Apply(recs, Input{Config: cfg, Rails: tt.rails, LimitRange: tt.lr, Containers: map[string]ContainerInput{"app": {Safety: tt.safety}}})["app"]
			assert.Equal(t, tt.want, values(recs[0]))
			for _, g := range []autoscalingv1alpha1.GuardKind{autoscalingv1alpha1.GuardOOMHistory, autoscalingv1alpha1.GuardCPUThrottling} {
				assert.Equal(t, g == tt.guard, hasGuard(res, g), g)
			}
			if tt.guard != "" {
				found := false
				for _, g := range res.Guards {
					if g.Guard == tt.guard {
						found = true
						assert.Equal(t, tt.clamped, g.Clamped, g.Message)
					}
				}
				require.True(t, found)
			}
			if tt.warning == "" {
				return
			}
			found := false
			for _, w := range res.Warnings {
				found = found || strings.Contains(w, tt.warning)
			}
			assert.True(t, found, "%q in %q", tt.warning, res.Warnings)
		})
	}
}

// Each case has a request below its limit, or equal to it, that only a floor kept.
func TestApply_Safety_LimitPolicies(t *testing.T) {
	headroom := Resolve(nil, nil)
	headroom.MemoryLimit, headroom.MemoryHeadroomPercent = autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom, 25
	for name, tt := range map[string]struct {
		cfg            Config
		request, limit string
		killed, maybe  [2]string
	}{
		"limit-equals-request, limit above":   {Resolve(nil, nil), "1Gi", "2Gi", [2]string{"2Gi", "2Gi"}, [2]string{"1Gi", "2Gi"}},
		"limit-equals-request, equal":         {Resolve(nil, nil), "1Gi", "1Gi", [2]string{"1Gi", "1Gi"}, [2]string{"1Gi", "1Gi"}},
		"request-plus-headroom, limit above":  {headroom, "1Gi", "2Gi", [2]string{"1Gi", "2Gi"}, [2]string{"1Gi", "2Gi"}},
		"request-plus-headroom, equal":        {headroom, "1Gi", "1Gi", [2]string{"1Gi", "1280Mi"}, [2]string{"1Gi", "1Gi"}},
		"request-plus-headroom, usage higher": {headroom, "300Mi", "350Mi", [2]string{"400Mi", "800Mi"}, [2]string{"400Mi", "800Mi"}},
	} {
		for _, maybe := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, maybe %t", name, maybe), func(t *testing.T) {
				recs, now := perPod(), current("", "", tt.request, tt.limit)
				if r := &recs[0]; r.Requests.Memory.Cmp(*q(tt.request)) < 0 {
					r.Explanation.Add(strategy.MemoryRequest, strategy.OOMFloorStep(strategy.MemoryRequest, r.Requests.Memory, q(tt.request), maybe))
					r.Requests.Memory = q(tt.request)
				}
				s, want := &Safety{Current: now, OOMKilled: "was OOM-killed"}, tt.killed
				if maybe {
					s, want = &Safety{Current: now, MaybeOOMKilled: true}, tt.maybe
				}
				Apply(recs, Input{Config: tt.cfg, Containers: map[string]ContainerInput{"app": {Safety: s}}})
				got := values(recs[0])
				assert.Equal(t, want, [2]string{got[2], got[3]})
				for _, v := range []strategy.Value{strategy.MemoryRequest, strategy.MemoryLimit} {
					steps := recs[0].Explanation.Steps(v)
					assert.Equal(t, strategy.QuantityValue("", v.Resource(), v.Get(&recs[0])).Value, steps[len(steps)-1].Output.Value, v)
				}
			})
		}
	}
}

// TestApply_Safety_StepsEndAtValue checks that the explanation still ends at
// the recommended value.
func TestApply_Safety_StepsEndAtValue(t *testing.T) {
	recs := perPod()
	Apply(recs, Input{Config: Resolve(nil, nil), Containers: map[string]ContainerInput{"app": {Safety: &Safety{
		Current: current("500m", "1", "1Gi", "2Gi"), OOMKilled: "was OOM-killed", OOMMemory: q("2Gi"), ThrottledPercent: 50, ThrottledLimit: q("1"),
	}}}})
	for _, v := range strategy.Values {
		steps := recs[0].Explanation.Steps(v)
		require.NotEmpty(t, steps, v)
		assert.Equal(t, strategy.QuantityValue("", v.Resource(), v.Get(&recs[0])).Value, steps[len(steps)-1].Output.Value, v)
	}
	assert.Empty(t, recs[0].Explanation.Omitted(strategy.CPULimit))
}
