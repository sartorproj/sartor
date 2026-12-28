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

// Package writeback turns Tailoring recommendations into GitOps pull requests.
package writeback

import (
	"fmt"
	"math"
	"sort"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

// Guard bounds the values Sartor is allowed to write to Git. It is applied to
// the final values regardless of which strategy produced the recommendation.
type Guard struct {
	// MaxChangePercent caps the relative change of every value versus the live
	// workload. Zero, or values >= 100, disable the cap, matching the percentile strategy.
	MaxChangePercent float64
	MinCPU           *resource.Quantity
	MaxCPU           *resource.Quantity
	MinMemory        *resource.Quantity
	MaxMemory        *resource.Quantity
	// LimitRange holds the namespace's LimitRange constraints; the written
	// values must pass LimitRanger admission.
	LimitRange *autoscalingv1alpha1.LimitRangeConstraints
	// MemoryLimitFloors holds per container the lowest memory limit its
	// runtime memory cap allows; it takes precedence over MaxMemory.
	MemoryLimitFloors map[string]*resource.Quantity
	// NoShrink holds the containers whose cpu or memory must not be written
	// below the live value.
	NoShrink map[string]NoShrink
}

// NoShrink says per resource why the values of a container must not be
// lowered, for example "the container was OOM-killed". Empty allows it.
type NoShrink struct {
	CPU    string
	Memory string
}

// Plan is the set of resource changes to write for one Tailoring.
type Plan struct {
	Updates []writer.ResourceUpdate
	// Current and CurrentLimits hold the live requests and limits of the
	// containers in Updates, for PR descriptions.
	Current       map[string]*writer.ResourceValues
	CurrentLimits map[string]*writer.ResourceValues
	// Notes holds per container what the LimitRange changed while writing.
	Notes map[string][]string
	// Skipped holds, by container, why it is not written although it has a
	// recommendation.
	Skipped map[string]string
}

// BuildPlan converts analysis results into guarded resource updates.
//
// Safety properties:
//   - only containers present in the live workload spec are written (injected
//     sidecars that only appear in metrics are skipped);
//   - limits are only resized, never introduced where the workload has none,
//     unless the namespace's LimitRange requires one;
//   - every value is capped to MaxChangePercent of the live value, then clamped
//     to the safety rails; a memory limit is not clamped below the floor of
//     the container's runtime memory cap;
//   - a request never ends above its limit;
//   - the values pass the namespace's LimitRange;
//   - a container that ran short of cpu or memory is skipped when these rules
//     would leave it with less of it than it has now.
func BuildPlan(
	recommendations []autoscalingv1alpha1.ContainerRecommendation,
	live map[string]autoscalingv1alpha1.ResourceRequirements,
	guard Guard,
) Plan {
	plan := Plan{
		Current: map[string]*writer.ResourceValues{}, CurrentLimits: map[string]*writer.ResourceValues{},
		Notes: map[string][]string{}, Skipped: map[string]string{},
	}

	recs := append([]autoscalingv1alpha1.ContainerRecommendation(nil), recommendations...)
	sort.SliceStable(recs, func(i, j int) bool { return recs[i].Name < recs[j].Name })

	for _, rec := range recs {
		current, ok := live[rec.Name]
		if !ok {
			continue
		}

		requests := &writer.ResourceValues{}
		limits := &writer.ResourceValues{}
		cur := &writer.ResourceValues{CPU: reqCPU(current.Requests), Memory: reqMemory(current.Requests)}
		curLimits := &writer.ResourceValues{CPU: reqCPU(current.Limits), Memory: reqMemory(current.Limits)}

		requests.CPU = guard.value(reqCPU(rec.Recommended.Requests), cur.CPU, guard.MinCPU, guard.MaxCPU, cpuUnits)
		requests.Memory = guard.value(reqMemory(rec.Recommended.Requests), cur.Memory, guard.MinMemory, guard.MaxMemory, memoryUnits)
		if curLimits.CPU != nil {
			limits.CPU = guard.value(reqCPU(rec.Recommended.Limits), curLimits.CPU, guard.MinCPU, guard.MaxCPU, cpuUnits)
		}
		floor := guard.MemoryLimitFloors[rec.Name]
		if curLimits.Memory != nil {
			limits.Memory = guard.value(reqMemory(rec.Recommended.Limits), curLimits.Memory, guard.MinMemory, maxOf(guard.MaxMemory, floor), memoryUnits)
		}

		keepRequestBelowLimit(requests.CPU, &limits.CPU, curLimits.CPU)
		keepRequestBelowLimit(requests.Memory, &limits.Memory, curLimits.Memory)
		keep := guard.NoShrink[rec.Name]
		if guard.LimitRange != nil {
			if keep.Memory != "" && curLimits.Memory != nil && (floor == nil || curLimits.Memory.Cmp(*floor) > 0) {
				floor = curLimits.Memory
			}
			notes := enforceLimitRange(guard.LimitRange, policy.ResourceCPU, &requests.CPU, &limits.CPU, curLimits.CPU, nil)
			notes = append(notes, enforceLimitRange(guard.LimitRange, policy.ResourceMemory, &requests.Memory, &limits.Memory, curLimits.Memory, floor)...)
			if len(notes) > 0 {
				plan.Notes[rec.Name] = notes
			}
		}
		if why := keep.violatedBy(requests, limits, cur, curLimits); why != "" {
			plan.Skipped[rec.Name] = why
			delete(plan.Notes, rec.Name)
			continue
		}

		update := writer.ResourceUpdate{ContainerName: rec.Name}
		if requests.CPU != nil || requests.Memory != nil {
			update.Requests = requests
		}
		if limits.CPU != nil || limits.Memory != nil {
			update.Limits = limits
		}
		if update.Requests == nil && update.Limits == nil {
			continue
		}
		plan.Updates = append(plan.Updates, update)
		plan.Current[rec.Name], plan.CurrentLimits[rec.Name] = cur, curLimits
	}
	return plan
}

// violatedBy returns why the values must not be written; empty when they may.
func (n NoShrink) violatedBy(requests, limits, liveRequests, liveLimits *writer.ResourceValues) string {
	for _, v := range []struct {
		what, why   string
		value, live *resource.Quantity
	}{
		{"cpu request", n.CPU, requests.CPU, liveRequests.CPU},
		{"cpu limit", n.CPU, limits.CPU, liveLimits.CPU},
		{"memory request", n.Memory, requests.Memory, liveRequests.Memory},
		{"memory limit", n.Memory, limits.Memory, liveLimits.Memory},
	} {
		if v.why != "" && v.value != nil && v.live != nil && v.value.Cmp(*v.live) < 0 {
			return fmt.Sprintf("a safety rail or LimitRange would lower the %s from %s to %s, but %s",
				v.what, v.live.String(), v.value.String(), v.why)
		}
	}
	return ""
}

// units converts between float values and the integer unit a resource is written in.
type units struct {
	perValue float64
	quantity func(n int64) *resource.Quantity
}

var (
	cpuUnits    = units{perValue: 1000, quantity: func(n int64) *resource.Quantity { return resource.NewMilliQuantity(n, resource.DecimalSI) }}
	memoryUnits = units{perValue: 1, quantity: func(n int64) *resource.Quantity { return resource.NewQuantity(n, resource.BinarySI) }}
)

// floatSlack absorbs float error such as 0.1*1.5 = 0.15000000000000002.
const floatSlack = 1e-6

func (u units) ceil(v float64) *resource.Quantity {
	return u.quantity(int64(math.Max(0, math.Ceil(v*u.perValue-floatSlack))))
}

func (u units) floor(v float64) *resource.Quantity {
	return u.quantity(int64(math.Max(0, math.Floor(v*u.perValue+floatSlack))))
}

func (g Guard) value(recommended, current, minRail, maxRail *resource.Quantity, u units) *resource.Quantity {
	if recommended == nil {
		return nil
	}
	q := u.ceil(recommended.AsApproximateFloat64())

	// Bounds are computed in whole units so that rounding can never exceed the cap.
	if current != nil && !current.IsZero() && g.MaxChangePercent > 0 && g.MaxChangePercent < 100 {
		cur := current.AsApproximateFloat64()
		if upper := u.floor(cur * (1 + g.MaxChangePercent/100)); q.Cmp(*upper) > 0 {
			q = upper
		}
		if lower := u.ceil(cur * (1 - g.MaxChangePercent/100)); q.Cmp(*lower) < 0 {
			q = lower
		}
	}

	if minRail != nil && q.Cmp(*minRail) < 0 {
		m := minRail.DeepCopy()
		q = &m
	}
	if maxRail != nil && q.Cmp(*maxRail) > 0 {
		m := maxRail.DeepCopy()
		q = &m
	}
	return q
}

// enforceLimitRange makes the written request and limit pass the LimitRange.
// A limit that is not written is the live one; a limit is only added when
// the LimitRange requires it.
func enforceLimitRange(c *autoscalingv1alpha1.LimitRangeConstraints, res string,
	request, limit **resource.Quantity, liveLimit, floor *resource.Quantity) []string {
	if *request == nil {
		return nil
	}
	effective := *limit
	if effective == nil {
		effective = liveLimit
	}
	e := policy.EnforceLimitRange(*request, effective, policy.BoundsFor(c, res), floor)
	if len(e.Adjustments) == 0 {
		return nil
	}
	*request = e.Request
	if e.Limit != nil && (effective == nil || e.Limit.Cmp(*effective) != 0 || *limit != nil) {
		*limit = e.Limit
	}
	notes := make([]string, 0, len(e.Adjustments)+len(e.Warnings))
	for _, a := range e.Adjustments {
		what := res + " request"
		if a.Limit {
			what = res + " limit"
		}
		notes = append(notes, what+": "+a.Label)
	}
	return append(notes, e.Warnings...)
}

func maxOf(a, b *resource.Quantity) *resource.Quantity {
	if a == nil || b == nil {
		return a
	}
	if b.Cmp(*a) > 0 {
		return b
	}
	return a
}

// keepRequestBelowLimit raises the limit to the request if the request would exceed it.
func keepRequestBelowLimit(request *resource.Quantity, limit **resource.Quantity, liveLimit *resource.Quantity) {
	if request == nil {
		return
	}
	effective := *limit
	if effective == nil {
		effective = liveLimit
	}
	if effective == nil || request.Cmp(*effective) <= 0 {
		return
	}
	r := request.DeepCopy()
	*limit = &r
}

func reqCPU(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity {
	if v == nil {
		return nil
	}
	return v.CPU
}

func reqMemory(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity {
	if v == nil {
		return nil
	}
	return v.Memory
}
