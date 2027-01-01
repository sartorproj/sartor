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
	"maps"
	"math"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/podvalues"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

// Guard bounds the values Sartor is allowed to write to Git. It is applied to
// the final values regardless of which strategy produced the recommendation.
type Guard struct {
	// MaxChangePercent caps the relative change of every value versus the live
	// workload. Zero, or values >= 100, disable the cap, matching the percentile strategy.
	MaxChangePercent float64
	// DefaultLimit is set when nobody chose MaxChangePercent for this workload.
	// It then doesn't limit how far the resources in NoShrink are raised, and the
	// plan notes each value it limits.
	DefaultLimit bool
	MinCPU       *resource.Quantity
	MaxCPU       *resource.Quantity
	MinMemory    *resource.Quantity
	MaxMemory    *resource.Quantity
	// LimitRange holds the namespace's LimitRange constraints; the written
	// values must pass LimitRanger admission.
	LimitRange *autoscalingv1alpha1.LimitRangeConstraints
	// MemoryLimitFloors holds per container the lowest memory limit its
	// runtime memory cap allows; it takes precedence over MaxMemory.
	MemoryLimitFloors map[string]*resource.Quantity
	// NoShrink holds the containers whose cpu or memory must not be written
	// below the live value.
	NoShrink map[string]NoShrink
	// Hold keeps values from being lowered; nil allows it.
	Hold *Hold
	// Agent are the limits of the agent that applies the values, or nil without one.
	Agent *podvalues.Limits

	raiseFreely bool
}

// NoShrink says per resource why the values of a container must not be
// lowered, for example "the container was OOM-killed". Empty allows it.
type NoShrink struct {
	CPU    string
	Memory string
}

// Hold keeps requests and limits from being lowered, unlike NoShrink without
// holding back what the container needs more of.
type Hold struct {
	// Why completes "not lowered from 500m to 250m, because ".
	Why string
	// Open is the record of the open pull request, which can lower values
	// already; nil without one. Those stay as they are.
	Open *autoscalingv1alpha1.ChangeRecord
	// MinChangePercent is the change from which what remains of a container's
	// update is worth writing.
	MinChangePercent int32
}

// Plan is the set of resource changes to write for one Tailoring.
type Plan struct {
	Updates []writer.ResourceUpdate
	// Current and CurrentLimits hold the live requests and limits of the
	// containers in Updates, for PR descriptions.
	Current       map[string]*writer.ResourceValues
	CurrentLimits map[string]*writer.ResourceValues
	// Notes holds per container what the LimitRange changed while writing and
	// what Guard.Hold kept.
	Notes map[string][]string
	// Held holds, by container, the resources (cpu, memory) with a value that
	// Guard.Hold kept.
	Held map[string][]string
	// Skipped holds, by container, why it is not written although it has a
	// recommendation.
	Skipped map[string]string
	// NotInPlace says for a change of an agent what pods can't get while they run, and why.
	NotInPlace []string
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
//   - with Guard.Hold, no value is lowered;
//   - a container that ran short of cpu or memory is skipped when these rules
//     would leave it with less of it than it has now.
func BuildPlan(
	recommendations []autoscalingv1alpha1.ContainerRecommendation,
	live map[string]autoscalingv1alpha1.ResourceRequirements,
	guard Guard,
) Plan {
	plan := Plan{
		Current: map[string]*writer.ResourceValues{}, CurrentLimits: map[string]*writer.ResourceValues{},
		Notes: map[string][]string{}, Skipped: map[string]string{}, Held: map[string][]string{},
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

		keep, notes := guard.NoShrink[rec.Name], map[string][]string{}
		cpuGuard, memoryGuard := guard, guard
		cpuGuard.raiseFreely = guard.DefaultLimit && keep.CPU != ""
		memoryGuard.raiseFreely = guard.DefaultLimit && keep.Memory != ""
		requests.CPU = cpuGuard.value(reqCPU(rec.Recommended.Requests), cur.CPU, guard.MinCPU, guard.MaxCPU, cpuUnits)
		requests.Memory = memoryGuard.value(reqMemory(rec.Recommended.Requests), cur.Memory, guard.MinMemory, guard.MaxMemory, memoryUnits)
		if curLimits.CPU != nil {
			limits.CPU = cpuGuard.value(reqCPU(rec.Recommended.Limits), curLimits.CPU, guard.MinCPU, guard.MaxCPU, cpuUnits)
		}
		floor := guard.MemoryLimitFloors[rec.Name]
		if curLimits.Memory != nil {
			limits.Memory = memoryGuard.value(reqMemory(rec.Recommended.Limits), curLimits.Memory, guard.MinMemory, maxOf(guard.MaxMemory, floor), memoryUnits)
		}

		keepRequestBelowLimit(requests.CPU, &limits.CPU, curLimits.CPU)
		keepRequestBelowLimit(requests.Memory, &limits.Memory, curLimits.Memory)
		if guard.LimitRange != nil {
			if keep.Memory != "" && curLimits.Memory != nil && (floor == nil || curLimits.Memory.Cmp(*floor) > 0) {
				floor = curLimits.Memory
			}
			notes[policy.ResourceCPU] = enforceLimitRange(guard.LimitRange, policy.ResourceCPU, &requests.CPU, &limits.CPU, curLimits.CPU, nil)
			notes[policy.ResourceMemory] = enforceLimitRange(guard.LimitRange, policy.ResourceMemory, &requests.Memory, &limits.Memory, curLimits.Memory, floor)
		}
		if guard.Hold != nil {
			held := guard.Hold.apply(rec.Name, requests, limits, cur, curLimits)
			for _, res := range slices.Sorted(maps.Keys(held)) {
				notes[res] = []string{strings.Join(held[res], ", ") + ", because " + guard.Hold.Why}
				plan.Held[rec.Name] = append(plan.Held[rec.Name], res)
			}
			if len(held) > 0 && !guard.Hold.worthWriting(requests, limits, cur, curLimits) {
				plan.Skipped[rec.Name] = strings.Join(slices.Concat(held[policy.ResourceCPU], held[policy.ResourceMemory]), ", ") +
					", because " + guard.Hold.Why
				continue
			}
		}
		if n := slices.Concat(notes[policy.ResourceCPU], notes[policy.ResourceMemory],
			guard.limited(rec.Recommended, requests, limits, cur, curLimits)); len(n) > 0 {
			plan.Notes[rec.Name] = n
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

// apply takes the values out of requests and limits that would be lowered,
// and describes them by resource. A value the open pull request lowers
// already is not lowered further.
func (h *Hold) apply(container string, requests, limits, liveRequests, liveLimits *writer.ResourceValues) map[string][]string {
	openRequests, openLimits := h.open(container)
	out := map[string][]string{}
	for _, v := range []struct {
		res, what  string
		value      **resource.Quantity
		live, open *resource.Quantity
	}{
		{policy.ResourceCPU, whatCPURequest, &requests.CPU, liveRequests.CPU, openRequests.CPU},
		{policy.ResourceCPU, whatCPULimit, &limits.CPU, liveLimits.CPU, openLimits.CPU},
		{policy.ResourceMemory, whatMemoryRequest, &requests.Memory, liveRequests.Memory, openRequests.Memory},
		{policy.ResourceMemory, whatMemoryLimit, &limits.Memory, liveLimits.Memory, openLimits.Memory},
	} {
		if *v.value == nil || v.live == nil || (*v.value).Cmp(*v.live) >= 0 {
			continue
		}
		from, keep := v.live, (*resource.Quantity)(nil)
		if v.open != nil && v.open.Cmp(*v.live) < 0 {
			if (*v.value).Cmp(*v.open) >= 0 {
				continue
			}
			from, keep = v.open, v.open
		}
		out[v.res] = append(out[v.res], fmt.Sprintf("%s not lowered from %s to %s", v.what, from.String(), (*v.value).String()))
		*v.value = keep
	}
	// A limit that is new must fit the request that stays.
	if len(out[policy.ResourceCPU]) > 0 && requests.CPU == nil && liveLimits.CPU == nil && less(limits.CPU, liveRequests.CPU) {
		limits.CPU = nil
	}
	if len(out[policy.ResourceMemory]) > 0 && requests.Memory == nil && liveLimits.Memory == nil && less(limits.Memory, liveRequests.Memory) {
		limits.Memory = nil
	}
	return out
}

func less(a, b *resource.Quantity) bool { return a != nil && b != nil && a.Cmp(*b) < 0 }

// open returns what the open pull request sets for a container.
func (h *Hold) open(container string) (requests, limits *writer.ResourceValues) {
	if h.Open != nil {
		for _, w := range h.Open.Written {
			if w.Name == container {
				return values(w.Requests), values(w.Limits)
			}
		}
	}
	return &writer.ResourceValues{}, &writer.ResourceValues{}
}

// worthWriting reports whether a value still changes by MinChangePercent.
func (h *Hold) worthWriting(requests, limits, liveRequests, liveLimits *writer.ResourceValues) bool {
	for _, v := range [][2]*resource.Quantity{
		{requests.CPU, liveRequests.CPU}, {requests.Memory, liveRequests.Memory},
		{limits.CPU, liveLimits.CPU}, {limits.Memory, liveLimits.Memory},
	} {
		switch value, live := v[0], v[1]; {
		case value == nil:
		case live == nil || live.IsZero():
			return true
		default:
			l := live.AsApproximateFloat64()
			if c := math.Abs(value.AsApproximateFloat64()-l) / l * 100; c > 0 && c+1e-9 >= float64(h.MinChangePercent) {
				return true
			}
		}
	}
	return false
}

// violatedBy returns why the values must not be written; empty when they may.
func (n NoShrink) violatedBy(requests, limits, liveRequests, liveLimits *writer.ResourceValues) string {
	for _, v := range []struct {
		what, why   string
		value, live *resource.Quantity
	}{
		{whatCPURequest, n.CPU, requests.CPU, liveRequests.CPU},
		{whatCPULimit, n.CPU, limits.CPU, liveLimits.CPU},
		{whatMemoryRequest, n.Memory, requests.Memory, liveRequests.Memory},
		{whatMemoryLimit, n.Memory, limits.Memory, liveLimits.Memory},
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
	name     corev1.ResourceName
	perValue float64
	quantity func(n int64) *resource.Quantity
}

const mib = 1 << 20

var (
	cpuUnits    = units{name: corev1.ResourceCPU, perValue: 1000, quantity: func(n int64) *resource.Quantity { return resource.NewMilliQuantity(n, resource.DecimalSI) }}
	memoryUnits = units{name: corev1.ResourceMemory, perValue: 1.0 / mib, quantity: func(n int64) *resource.Quantity { return resource.NewQuantity(n*mib, resource.BinarySI) }}
)

// floatSlack absorbs float error such as 0.1*1.5 = 0.15000000000000002.
const floatSlack = 1e-6

func (u units) ceil(v float64) *resource.Quantity {
	return u.quantity(int64(math.Max(0, math.Ceil(v*u.perValue-floatSlack))))
}

func (u units) floor(v float64) *resource.Quantity {
	return u.quantity(int64(math.Max(0, math.Floor(v*u.perValue+floatSlack))))
}

// The values of a container in notes.
const (
	whatCPURequest    = "cpu request"
	whatCPULimit      = "cpu limit"
	whatMemoryRequest = "memory request"
	whatMemoryLimit   = "memory limit"
)

// StoppedRaise reports whether MaxChangePercent is why the memory request was only
// raised from before to written.
func (g Guard) StoppedRaise(before, written *autoscalingv1alpha1.ResourceValues) bool {
	from, to := reqMemory(before), reqMemory(written)
	return from != nil && to != nil && g.MaxChangePercent > 0 && g.MaxChangePercent < 100 && to.Cmp(*from) > 0 &&
		to.Cmp(*memoryUnits.floor(from.AsApproximateFloat64() * (1 + g.MaxChangePercent/100))) == 0
}

// limited describes the values that the default limit keeps from reaching the
// recommendation in one step.
func (g Guard) limited(recommended autoscalingv1alpha1.ResourceRequirements, requests, limits, live, liveLimits *writer.ResourceValues) (out []string) {
	if !g.DefaultLimit || g.MaxChangePercent <= 0 || g.MaxChangePercent >= 100 {
		return nil
	}
	for _, v := range []struct {
		what                string
		units               units
		want, written, live *resource.Quantity
	}{
		{what: whatCPURequest, units: cpuUnits, want: reqCPU(recommended.Requests), written: requests.CPU, live: live.CPU},
		{what: whatCPULimit, units: cpuUnits, want: reqCPU(recommended.Limits), written: limits.CPU, live: liveLimits.CPU},
		{what: whatMemoryRequest, units: memoryUnits, want: reqMemory(recommended.Requests), written: requests.Memory, live: live.Memory},
		{what: whatMemoryLimit, units: memoryUnits, want: reqMemory(recommended.Limits), written: limits.Memory, live: liveLimits.Memory},
	} {
		if v.want == nil || v.written == nil || v.live == nil || v.live.IsZero() {
			continue
		}
		cur := v.live.AsApproximateFloat64()
		down := v.want.Cmp(*v.written) < 0 && v.written.Cmp(*v.units.ceil(cur * (1 - g.MaxChangePercent/100))) == 0
		up := v.want.Cmp(*v.written) > 0 && v.written.Cmp(*v.units.floor(cur * (1 + g.MaxChangePercent/100))) == 0
		if down || up {
			out = append(out, fmt.Sprintf("%s: %s and not %s yet, because one change moves it by at most %g%%. Later ones continue from there",
				v.what, v.written, v.want, g.MaxChangePercent))
		}
	}
	return out
}

func (g Guard) value(recommended, current, minRail, maxRail *resource.Quantity, u units) *resource.Quantity {
	if recommended == nil {
		return nil
	}
	var q *resource.Quantity
	if recommended.Format == resource.DecimalSI {
		q = cpuUnits.ceil(recommended.AsApproximateFloat64())
	} else {
		m := recommended.DeepCopy()
		q = &m
	}

	// Bounds are computed in whole units so that rounding can never exceed the cap.
	if current != nil && !current.IsZero() && g.MaxChangePercent > 0 && g.MaxChangePercent < 100 {
		cur := current.AsApproximateFloat64()
		if upper := u.floor(cur * (1 + g.MaxChangePercent/100)); !g.raiseFreely && q.Cmp(*current) > 0 && q.Cmp(*upper) > 0 {
			if upper.Cmp(*current) < 0 {
				m := current.DeepCopy()
				upper = &m
			}
			q = upper
		}
		if lower := u.ceil(cur * (1 - g.MaxChangePercent/100)); q.Cmp(*current) < 0 && q.Cmp(*lower) < 0 {
			if lower.Cmp(*current) > 0 {
				m := current.DeepCopy()
				lower = &m
			}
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
	if g.Agent == nil {
		return q
	}
	return g.fit(q, current, u)
}

// fit moves q towards the value now, until the agent gives it. That is the value now itself when
// nothing between them is in the limits of the agent.
func (g Guard) fit(q, current *resource.Quantity, u units) *resource.Quantity {
	least, hasLeast := g.Agent.Floor[u.name]
	most, hasMost := g.Agent.Ceiling[u.name]
	if current == nil {
		return clamp(q, amount(least, hasLeast), amount(most, hasMost))
	}
	if q.Cmp(*current) < 0 {
		q = clamp(q, u.ceil(current.AsApproximateFloat64()*float64(100-g.Agent.MaxDecreasePercent)/100), nil)
		q = clamp(q, amount(least, hasLeast), current)
	} else if hasMost && q.Cmp(most) > 0 {
		q = clamp(&most, current, nil)
	}
	if hasLeast && q.Cmp(least) < 0 || hasMost && q.Cmp(most) > 0 {
		return amount(*current, true)
	}
	return q
}

func amount(q resource.Quantity, there bool) *resource.Quantity {
	if !there {
		return nil
	}
	return new(q.DeepCopy())
}

// clamp returns q, or the bound that it is beyond. The upper one counts more. Both can be nil.
func clamp(q, least, most *resource.Quantity) *resource.Quantity {
	if less(q, least) {
		q = least
	}
	if less(most, q) {
		q = most
	}
	return new(q.DeepCopy())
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
