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

package analysis

import (
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// applyOOMFloor keeps the memory request and limit of OOM-killed containers
// at least at their current values: a container that was OOM-killed must not
// get less memory.
func applyOOMFloor(recs []strategy.Recommendation, current map[string]autoscalingv1alpha1.ResourceRequirements, oomKilled []string) {
	for i := range recs {
		if !slices.Contains(oomKilled, recs[i].ContainerName) {
			continue
		}
		cur := current[recs[i].ContainerName]
		if cur.Requests != nil {
			floorMemory(&recs[i], strategy.MemoryRequest, &recs[i].Requests.Memory, cur.Requests.Memory)
		}
		if cur.Limits != nil {
			floorMemory(&recs[i], strategy.MemoryLimit, &recs[i].Limits.Memory, cur.Limits.Memory)
		}
		strategy.EnsureLimitsCoverRequests(&recs[i])
	}
}

// floorMemory raises the memory value v of rec to floor and records the step.
func floorMemory(rec *strategy.Recommendation, v strategy.Value, q **resource.Quantity, floor *resource.Quantity) {
	raised := maxQuantity(*q, floor)
	switch {
	case raised == *q:
	case *q == nil:
		rec.Explanation.Add(v, strategy.NewStep("oomFloor", "Set to the current "+v.String()+" because the container was OOM-killed",
			autoscalingv1alpha1.StepBasisRule, strategy.QuantityValue("", v.Resource(), raised),
			strategy.QuantityValue("current", v.Resource(), raised)))
	default:
		rec.Explanation.Add(v, strategy.OOMFloorStep(v, *q, raised))
	}
	*q = raised
}

func maxQuantity(rec, floor *resource.Quantity) *resource.Quantity {
	if floor == nil || (rec != nil && rec.Cmp(*floor) >= 0) {
		return rec
	}
	q := floor.DeepCopy()
	return &q
}
