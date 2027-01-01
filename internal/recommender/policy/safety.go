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
	"cmp"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

const (
	// ThrottledPercent is the share of throttled cpu periods from which a
	// container counts as short of cpu.
	ThrottledPercent = metrics.ThrottledPercent
	// ThrottleWarnPercent is the share from which throttling is only reported.
	ThrottleWarnPercent = 5

	oomIncreasePercent      = 20
	throttleIncreasePercent = 50
)

// Safety is the evidence that a container ran short of cpu or memory.
type Safety struct {
	// Current are the values the workload has now.
	Current autoscalingv1alpha1.ResourceRequirements

	// OOMKilled is what is known about OOM kills, for example "was OOM-killed
	// 3 times in the last 7 days"; empty without any.
	OOMKilled string
	// MaybeOOMKilled is true when that could not be read. The memory is then kept,
	// but not raised.
	MaybeOOMKilled bool
	// OOMMemory is the highest memory limit, or request without a limit, the
	// container had when it was OOM-killed; nil when unknown.
	OOMMemory *resource.Quantity

	// ThrottledPercent is the share of throttled cpu periods.
	ThrottledPercent int32
	// ThrottledLimit is the average cpu limit over the window; nil when unknown.
	ThrottledLimit *resource.Quantity
	// DefaultCPULimit is the LimitRange default that applies to a container
	// without a cpu limit of its own.
	DefaultCPULimit *resource.Quantity
}

const (
	neverLowered = "the memory request and limit are never lowered below the current values"
	raisedTo     = "were raised to"

	limitRaised    = "; the limit was raised from "
	requestLowered = " does not fit on any node; it was lowered to "
)

// WrittenOnly returns the message of a guard for a pull request that can have less than what was
// recommended, without the values that aren't written. It is "" when nothing is left to say.
func WrittenOnly(g autoscalingv1alpha1.AppliedGuard, request, limit *resource.Quantity) string {
	about := "The " + g.Resource + " "
	if request == nil && limit == nil || request == nil && strings.HasPrefix(g.Message, about+"request was ") ||
		limit == nil && strings.HasPrefix(g.Message, about+"limit was ") {
		return ""
	}
	before, _, found := strings.Cut(g.Message, neverLowered+" and "+raisedTo+" ")
	if g.Guard != autoscalingv1alpha1.GuardOOMHistory || !found {
		return g.Message
	}
	var sets []string
	if request != nil {
		sets = append(sets, "the request to "+quantityText(request))
	}
	if limit != nil {
		sets = append(sets, "the limit to "+quantityText(limit))
	}
	return before + neverLowered + ". This change sets " + strings.Join(sets, " and ") + "."
}

// WarnsAboutWritten is false for a warning about a change of the memory request or limit that isn't written.
func WarnsAboutWritten(warning string, request, limit *resource.Quantity) bool {
	return (limit != nil || !strings.Contains(warning, limitRaised)) && (request != nil || !strings.Contains(warning, requestLowered))
}

// oomHistory keeps the memory of an OOM-killed container at least at its
// current values and raises the limit it was killed at. The raise starts from
// the memory at the OOM kill, not from the current one, so the same OOM kill
// does not raise the limit again at every analysis.
func (c *container) oomHistory() {
	s := c.ci.Safety
	if s == nil || (s.OOMKilled == "" && !s.MaybeOOMKilled) || c.rec.Requests.Memory == nil {
		return
	}
	killed := cmp.Or(s.OOMKilled, strategy.OOMText(true))
	before := *c.rec
	curReq, curLim := memoryOf(s.Current.Requests), memoryOf(s.Current.Limits)
	c.oomFloor(strategy.MemoryRequest, curReq)
	c.oomFloor(strategy.MemoryLimit, curLim)

	// Without a limit the request is what the kernel and the kubelet go by.
	target := strategy.MemoryLimit
	if curLim == nil {
		target = strategy.MemoryRequest
	}
	if s.OOMMemory != nil {
		need := ceilMiB(s.OOMMemory.AsApproximateFloat64() * (1 + oomIncreasePercent/100.0))
		if rail := c.in.Rails.MaxMemory; rail != nil && need.Cmp(*rail) > 0 {
			need = rail
		}
		if v := target.Get(c.rec); v == nil || v.Cmp(*need) < 0 {
			c.setMemory(target, need, "oomIncrease",
				fmt.Sprintf("Raised to %d%% above the memory the container had when it was OOM-killed, within the MaxMemory safety rail", oomIncreasePercent),
				"memoryAtOOMKill", s.OOMMemory)
		}
	}
	strategy.EnsureLimitsCoverRequests(c.rec)
	if s.OOMKilled != "" {
		c.followLimit()
	}
	c.oomLimit = copyQ(c.rec.Limits.Memory)

	raised := c.earlierFloor(strategy.MemoryRequest, "oomFloor") ||
		differs(before.Requests.Memory, c.rec.Requests.Memory) || differs(before.Limits.Memory, c.rec.Limits.Memory)
	verb := "stay at"
	if raised {
		verb = raisedTo
	}
	c.guard(autoscalingv1alpha1.GuardOOMHistory, ResourceMemory, raised,
		"The container %s: "+neverLowered+" and %s %s and %s.",
		killed, verb, quantityText(c.rec.Requests.Memory), quantityText(c.rec.Limits.Memory))
}

// onlyKept reports whether the memory request is the current one only because the OOM kills
// could not be read. That is no reason to raise the limit to fit it, or it to fit the limit.
func (c *container) onlyKept() bool {
	s := c.ci.Safety
	if s == nil || s.OOMKilled != "" || !s.MaybeOOMKilled || !c.earlierFloor(strategy.MemoryRequest, "oomFloor") {
		return false
	}
	now := memoryOf(s.Current.Requests)
	return now != nil && c.rec.Requests.Memory.Cmp(*now) <= 0
}

func (c *container) oomFloor(v strategy.Value, current *resource.Quantity) {
	q := v.Get(c.rec)
	if current == nil || (q != nil && q.Cmp(*current) >= 0) {
		return
	}
	c.rec.Explanation.Add(v, strategy.OOMFloorStep(v, q, current, c.ci.Safety.OOMKilled == ""))
	setValue(c.rec, v, copyQ(current))
}

// cpuThrottling keeps the cpu of a throttled container at least at its current
// values and recommends a higher cpu limit where one is set, also under the
// no-limit policy: write-back would otherwise leave the throttling limit in
// place.
func (c *container) cpuThrottling() {
	s := c.ci.Safety
	if s == nil || s.ThrottledPercent < ThrottleWarnPercent || c.rec.Requests.CPU == nil {
		return
	}
	c.warn("The container was throttled in %d%% of its cpu periods: its measured cpu usage is capped by the cpu limit, so the %s is a lower bound of what it needs.",
		s.ThrottledPercent, UsageName(c.ci.Runs))
	if s.ThrottledPercent < ThrottledPercent {
		return
	}

	before := *c.rec
	if cur := cpuOf(s.Current.Requests); cur != nil && c.rec.Requests.CPU.Cmp(*cur) < 0 {
		c.rec.Explanation.Add(strategy.CPURequest, strategy.ThrottleFloorStep(c.rec.Requests.CPU, cur))
		c.rec.Requests.CPU = copyQ(cur)
	}
	limit := cpuOf(s.Current.Limits)
	if limit == nil && s.DefaultCPULimit != nil {
		limit = s.DefaultCPULimit
		c.warn("The cpu limit %s that throttles the container is a LimitRange default. Write-back does not add a limit to a container without one: set a higher cpu limit, or raise the default.",
			quantityText(limit))
	}
	if limit != nil {
		c.throttledLimit(limit, s.ThrottledLimit)
	}

	raised := c.earlierFloor(strategy.CPURequest, "throttleFloor") ||
		differs(before.Requests.CPU, c.rec.Requests.CPU) || differs(before.Limits.CPU, c.rec.Limits.CPU)
	limitText := ""
	if limit != nil {
		limitText = fmt.Sprintf(" The recommended cpu limit is %s (now %s).", quantityText(c.rec.Limits.CPU), quantityText(limit))
	}
	c.guard(autoscalingv1alpha1.GuardCPUThrottling, ResourceCPU, raised,
		"The container was throttled in %d%% of its cpu periods: the cpu request and limit are never lowered below the current values.%s",
		s.ThrottledPercent, limitText)
}

// throttledLimit recommends a cpu limit above the average one the throttling
// was measured under, so the same throttling does not raise it again at every
// analysis.
func (c *container) throttledLimit(current, measured *resource.Quantity) {
	need, label := current, "Kept at the current cpu limit because the container was throttled"
	if measured == nil {
		c.warn("The cpu limit during the throttling is not known, so no value for a higher limit is recommended: raise or remove the cpu limit %s by hand.",
			quantityText(current))
	} else {
		raised := scaleUp(ResourceCPU, measured, 1+throttleIncreasePercent/100.0)
		if rail := c.in.Rails.MaxCPU; rail != nil && raised.Cmp(*rail) > 0 {
			raised = rail
		}
		if raised.Cmp(*current) > 0 {
			need = raised
			label = fmt.Sprintf("Raised to %d%% above the average cpu limit the container was throttled at, within the MaxCPU safety rail", throttleIncreasePercent)
		}
	}
	lim := c.rec.Limits.CPU
	if lim != nil && lim.Cmp(*need) >= 0 {
		return
	}
	bound := measured
	if bound == nil {
		bound = current
	}
	step := strategy.NewStep("throttleIncrease", label, autoscalingv1alpha1.StepBasisRule,
		strategy.QuantityValue("", ResourceCPU, need), strategy.QuantityValue("throttledLimit", ResourceCPU, bound))
	if lim == nil {
		c.rec.Explanation.Reset(strategy.CPULimit, step)
	} else {
		c.rec.Explanation.Add(strategy.CPULimit, step)
	}
	c.rec.Limits.CPU = copyQ(need)
	strategy.EnsureLimitsCoverRequests(c.rec)
}

// checkSafety warns when a LimitRange or the node size pushed a protected
// value below the current one: write-back refuses to write it.
func (c *container) checkSafety() {
	s := c.ci.Safety
	if s == nil {
		return
	}
	check := func(what string, now, final *resource.Quantity) {
		if now != nil && final != nil && final.Cmp(*now) < 0 {
			c.warn("The %s had to be lowered from %s to %s although the container ran short of it; write-back skips the container.",
				what, quantityText(now), quantityText(final))
		}
	}
	if s.OOMKilled != "" || s.MaybeOOMKilled {
		check("memory request", memoryOf(s.Current.Requests), c.rec.Requests.Memory)
		check("memory limit", memoryOf(s.Current.Limits), c.rec.Limits.Memory)
	}
	if s.ThrottledPercent >= ThrottledPercent {
		check("cpu request", cpuOf(s.Current.Requests), c.rec.Requests.CPU)
		check("cpu limit", cpuOf(s.Current.Limits), c.rec.Limits.CPU)
	}
}

func (c *container) earlierFloor(v strategy.Value, key string) bool {
	for _, s := range c.rec.Explanation.Steps(v) {
		if s.Key == key {
			return true
		}
	}
	return false
}

func differs(a, b *resource.Quantity) bool {
	if a == nil || b == nil {
		return a != b
	}
	return a.Cmp(*b) != 0
}

func cpuOf(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity { return get(v, ResourceCPU) }

func memoryOf(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity {
	return get(v, ResourceMemory)
}
