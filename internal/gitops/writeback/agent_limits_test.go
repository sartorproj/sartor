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

package writeback

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/podvalues"
)

// TestBuildPlan_AgentLimits has cpu requests that an agent doesn't give as they are recommended.
func TestBuildPlan_AgentLimits(t *testing.T) {
	limits := podvalues.Limits{
		MaxDecreasePercent: 30, Floor: corev1.ResourceList{corev1.ResourceCPU: *q("50m")}, Ceiling: corev1.ResourceList{corev1.ResourceCPU: *q("2")},
	}
	for name, tt := range map[string]struct{ live, recommended, want string }{
		"in the limits":                 {"200m", "150m", "150m"},
		"much less":                     {"200m", "20m", "140m"},
		"below the floor":               {"60m", "20m", "50m"},
		"less, and below the floor now": {"40m", "20m", "40m"},
		"still below the floor":         {"40m", "45m", "40m"},
		"from below the floor":          {"40m", "80m", "80m"},
		"above the ceiling":             {"1500m", "3", "2"},
		"more, and above it now":        {"3", "4", "3"},
		"less, but still above it":      {"4", "3", "4"},
		"from above it":                 {"2500m", "1", "1750m"},
		"new, and too little":           {"", "20m", "50m"},
		"new, and too much":             {"", "3", "2"},
	} {
		t.Run(name, func(t *testing.T) {
			live := autoscalingv1alpha1.ResourceRequirements{Requests: reqs(tt.live, "1Gi")}
			plan := BuildPlan([]autoscalingv1alpha1.ContainerRecommendation{{
				Name: "app", Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: reqs(tt.recommended, "1Gi")},
			}}, map[string]autoscalingv1alpha1.ResourceRequirements{"app": live}, Guard{Agent: &limits})
			require.Len(t, plan.Updates, 1)
			assert.Equal(t, tt.want, str(plan.Updates[0].Requests.CPU))
		})
	}
}

// TestBuildPlan_AgentTakesAll has any values and limits. The agent gives whatever comes out, and
// that never goes further than it would without the limits.
func TestBuildPlan_AgentTakesAll(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	cpu := func() *resource.Quantity { return resource.NewMilliQuantity(1+r.Int64N(4000), resource.DecimalSI) }
	memory := func() *resource.Quantity { return resource.NewQuantity(1+r.Int64N(4<<30), resource.BinarySI) }
	pair := func(amount func() *resource.Quantity) (request, limit *resource.Quantity) {
		if request, limit = amount(), amount(); request.Cmp(*limit) > 0 {
			request, limit = limit, request
		}
		return request, limit
	}
	values := func() (v autoscalingv1alpha1.AppliedValues) {
		v.CPURequest, v.CPULimit = pair(cpu)
		v.MemoryRequest, v.MemoryLimit = pair(memory)
		return v
	}
	requirements := func(v autoscalingv1alpha1.AppliedValues) autoscalingv1alpha1.ResourceRequirements {
		return autoscalingv1alpha1.ResourceRequirements{
			Requests: &autoscalingv1alpha1.ResourceValues{CPU: v.CPURequest, Memory: v.MemoryRequest},
			Limits:   &autoscalingv1alpha1.ResourceValues{CPU: v.CPULimit, Memory: v.MemoryLimit},
		}
	}
	for range 20000 {
		live, recommended := values(), values()
		floorCPU, ceilingCPU := pair(cpu)
		floorMemory, ceilingMemory := pair(memory)
		limits := podvalues.Limits{MaxDecreasePercent: r.IntN(101)}
		if r.IntN(4) > 0 {
			limits.Floor = corev1.ResourceList{corev1.ResourceCPU: *floorCPU, corev1.ResourceMemory: *floorMemory}
		}
		if r.IntN(4) > 0 {
			limits.Ceiling = corev1.ResourceList{corev1.ResourceCPU: *ceilingCPU, corev1.ResourceMemory: *ceilingMemory}
		}
		plan := func(guard Guard) autoscalingv1alpha1.AppliedValues {
			u := BuildPlan([]autoscalingv1alpha1.ContainerRecommendation{{Name: "app", Recommended: requirements(recommended)}},
				map[string]autoscalingv1alpha1.ResourceRequirements{"app": requirements(live)}, guard).Updates[0]
			return autoscalingv1alpha1.AppliedValues{
				CPURequest: u.Requests.CPU, MemoryRequest: u.Requests.Memory, CPULimit: u.Limits.CPU, MemoryLimit: u.Limits.Memory,
			}
		}
		free, limited := plan(Guard{}), plan(Guard{Agent: &limits})
		at := fmt.Sprintf("live %s\nfree %s\nlimited %s\nlimits %+v", text(live), text(free), text(limited), limits.Message())
		require.NoError(t, limits.Check(live, limited), at)
		for _, v := range [][3]*resource.Quantity{
			{live.CPURequest, limited.CPURequest, free.CPURequest}, {live.CPULimit, limited.CPULimit, free.CPULimit},
			{live.MemoryRequest, limited.MemoryRequest, free.MemoryRequest}, {live.MemoryLimit, limited.MemoryLimit, free.MemoryLimit},
		} {
			require.True(t, v[0].Cmp(*v[1])*v[1].Cmp(*v[2]) >= 0, "%s isn't from %s to %s\n%s", v[1], v[0], v[2], at)
		}
	}
}

func text(v autoscalingv1alpha1.AppliedValues) string {
	return fmt.Sprintf("%s/%s %s/%s", v.CPURequest, v.CPULimit, v.MemoryRequest, v.MemoryLimit)
}
