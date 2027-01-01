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
	"math"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

const mib = int64(1) << 20

// ContainerInput is what the policy knows about one container.
type ContainerInput struct {
	// PeakPodMemory is the configured percentile of the busiest pod's
	// memory working set; nil when unknown.
	PeakPodMemory *resource.Quantity
	// Runs is set when the usage is the highest of that many runs.
	Runs int
	// VPABaseline is true when the memory request was lowered to a VPA
	// baseline: the VPA covers the peaks, so no peak floor applies to the
	// request and the limit stays above it.
	VPABaseline bool
	// Caps are the runtime memory caps of the container.
	Caps []runtimecap.Cap
	// Safety is the evidence that the container ran short of cpu or memory;
	// nil without evidence.
	Safety *Safety
	// LimitFloors are the limits that a horizontal autoscaler with a fixed
	// target needs, by resource.
	LimitFloors map[string]LimitFloor
	// Warnings are passed through to the result (for example settings
	// the runtime cap detection could not read).
	Warnings []string
}

// LimitFloor is a limit that leaves room above the usage at which an autoscaler
// adds pods. With a lower one the container is throttled or OOM-killed first.
type LimitFloor struct {
	Limit resource.Quantity
	// Target is the usage at which Autoscaler adds pods, as far as this
	// container causes it.
	Target     resource.Quantity
	Autoscaler string
}

// Rails are the safety rails.
type Rails struct {
	MinCPU, MaxCPU, MinMemory, MaxMemory *resource.Quantity
}

// Input is what Apply works from.
type Input struct {
	Config     Config
	Containers map[string]ContainerInput
	LimitRange *autoscalingv1alpha1.LimitRangeConstraints
	// NodeMemory is the largest allocatable memory of any node; nil when
	// unknown.
	NodeMemory *resource.Quantity
	Rails      Rails
}

// Result is what the policy did to one container.
type Result struct {
	Guards   []autoscalingv1alpha1.AppliedGuard
	Warnings []string
	Caps     []autoscalingv1alpha1.RuntimeMemoryCap
	// MinimumMemoryLimit is the largest cap plus overhead; nil without caps.
	MinimumMemoryLimit *resource.Quantity
}

// Apply adjusts recs in place to the policy and returns, per container,
// the guards that applied and the warnings. It runs after the strategy and
// the autoscaler adjustment, so it sees the final requests.
func Apply(recs []strategy.Recommendation, in Input) map[string]*Result {
	out := make(map[string]*Result, len(recs))
	for i := range recs {
		rec := &recs[i]
		c := &container{rec: rec, in: in, ci: in.Containers[rec.ContainerName], res: &Result{}}
		c.res.Warnings = append(c.res.Warnings, c.ci.Warnings...)
		c.memory()
		c.cpu()
		c.scalingTarget(ResourceCPU)
		c.scalingTarget(ResourceMemory)
		c.oomHistory()
		c.cpuThrottling()
		c.limitRange(ResourceCPU)
		c.limitRange(ResourceMemory)
		c.nodeMemory()
		strategy.EnsureLimitsCoverRequests(rec)
		c.checkSafety()
		c.res.MinimumMemoryLimit = copyQ(c.limitFloor)
		out[rec.ContainerName] = c.res
	}
	return out
}

type container struct {
	rec *strategy.Recommendation
	in  Input
	ci  ContainerInput
	res *Result
	// limitFloor is the lowest memory limit the runtime cap allows.
	limitFloor *resource.Quantity
	capSetting string
	// observedPeak is the busiest pod's P99 working set plus the limits
	// buffer, as the strategy sized the memory limit.
	observedPeak *resource.Quantity
	// oomLimit is the lowest memory limit after an OOM kill.
	oomLimit *resource.Quantity
	// scalingLimit is the lowest limit for a fixed scaling target by resource.
	scalingLimit map[string]*resource.Quantity
}

func (c *container) guard(g autoscalingv1alpha1.GuardKind, res string, clamped bool, format string, args ...interface{}) {
	c.res.Guards = append(c.res.Guards, autoscalingv1alpha1.AppliedGuard{
		Guard: g, Resource: res, Clamped: clamped, Message: fmt.Sprintf(format, args...),
	})
}

func (c *container) warn(format string, args ...interface{}) {
	c.res.Warnings = append(c.res.Warnings, fmt.Sprintf(format, args...))
}

func (c *container) lerApplies() bool {
	return c.in.Config.MemoryLimit == autoscalingv1alpha1.MemoryLimitEqualsRequest && !c.ci.VPABaseline
}

// setMemory sets a memory value and records the step that set it.
func (c *container) setMemory(v strategy.Value, q *resource.Quantity, key, label, boundName string, bound *resource.Quantity) {
	before := v.Get(c.rec)
	c.rec.Explanation.Add(v, strategy.RuleStep(v, key, label, before, q, boundName, bound))
	if v == strategy.MemoryRequest {
		c.rec.Requests.Memory = copyQ(q)
	} else {
		c.rec.Limits.Memory = copyQ(q)
	}
}

// followLimit raises the request to the limit under limit-equals-request,
// but not past the MaxMemory rail.
func (c *container) followLimit() {
	lim, req := c.rec.Limits.Memory, c.rec.Requests.Memory
	if !c.lerApplies() || lim == nil || req == nil || req.Cmp(*lim) >= 0 || c.onlyKept() {
		return
	}
	if rail := c.in.Rails.MaxMemory; rail != nil && lim.Cmp(*rail) > 0 {
		if req.Cmp(*rail) >= 0 {
			return
		}
		c.setMemory(strategy.MemoryRequest, rail, "limitEqualsRequest",
			"Raised towards the memory limit (memory limit policy limit-equals-request), up to the MaxMemory safety rail", "rail", rail)
		return
	}
	c.setMemory(strategy.MemoryRequest, lim, "limitEqualsRequest",
		"Raised to the memory limit (memory limit policy limit-equals-request)", "limit", lim)
}

func (c *container) memory() {
	req := c.rec.Requests.Memory
	if req == nil {
		return
	}
	cfg := c.in.Config
	observedPeak := copyQ(c.rec.Limits.Memory)
	c.observedPeak = observedPeak

	c.peakPodFloor()
	req = c.rec.Requests.Memory

	switch cfg.MemoryLimit {
	case autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom:
		lim := ceilMiB(float64(req.Value()) * (1 + float64(cfg.MemoryHeadroomPercent)/100))
		c.rec.Explanation.Reset(strategy.MemoryLimit, strategy.NewStep("requestPlusHeadroom",
			fmt.Sprintf("Memory request plus the %d%% headroom (memory limit policy request-plus-headroom)", cfg.MemoryHeadroomPercent),
			autoscalingv1alpha1.StepBasisRule, strategy.QuantityValue("", ResourceMemory, lim),
			strategy.QuantityValue("request", ResourceMemory, req), strategy.PercentValue("headroom", float64(cfg.MemoryHeadroomPercent))))
		c.rec.Limits.Memory = lim
		if s := c.ci.Safety; c.onlyKept() {
			if now := memoryOf(s.Current.Limits); now != nil && lim.Cmp(*now) > 0 {
				c.rec.Explanation.Add(strategy.MemoryLimit, strategy.OOMFloorStep(strategy.MemoryLimit, lim, now, true))
				c.rec.Limits.Memory = copyQ(now)
			}
		}
	default:
		c.rec.Explanation.Reset(strategy.MemoryLimit, strategy.NewStep("limitEqualsRequest",
			"Set to the memory request (memory limit policy limit-equals-request)",
			autoscalingv1alpha1.StepBasisRule, strategy.QuantityValue("", ResourceMemory, req), strategy.QuantityValue("request", ResourceMemory, req)))
		c.rec.Limits.Memory = copyQ(req)
	}

	if observedPeak != nil {
		if c.rec.Limits.Memory.Cmp(*observedPeak) < 0 {
			before := copyQ(c.rec.Limits.Memory)
			c.setMemory(strategy.MemoryLimit, observedPeak, "observedPeakFloor",
				"Raised to the strategy's memory limit ("+c.peakName(99)+" plus the limits buffer, "+
					"within the change rails), so usage peaks stay below the limit", "observedPeak", observedPeak)
			c.followLimit()
			c.guard(autoscalingv1alpha1.GuardObservedPeak, ResourceMemory, true,
				"The memory limit was raised from %s to %s, the strategy's memory limit "+
					"(%s plus the limits buffer, within the change rails)%s.",
				quantityText(before), quantityText(observedPeak), c.peakName(99), c.lerSuffix())
		} else {
			c.guard(autoscalingv1alpha1.GuardObservedPeak, ResourceMemory, false,
				"The memory limit %s covers the strategy's memory limit "+
					"(%s plus the limits buffer, within the change rails: %s).",
				quantityText(c.rec.Limits.Memory), c.peakName(99), quantityText(observedPeak))
		}
	}
	c.memoryLimitRail()
	c.runtimeCap()
}

func (c *container) lerSuffix() string {
	switch {
	case c.lerApplies():
		return "; under limit-equals-request the request follows"
	case c.in.Config.MemoryLimit == autoscalingv1alpha1.MemoryLimitEqualsRequest && c.ci.VPABaseline:
		return "; the limit stays above the request because the request is the VPA baseline and the VPA covers the peaks"
	}
	return ""
}

// peakName names the usage of the busiest pod.
func (c *container) peakName(percentile int32) string {
	if c.ci.Runs > 0 {
		return "highest working set of a pod in " + metrics.RunsText(c.ci.Runs)
	}
	return fmt.Sprintf("P%d working set of the busiest pod", percentile)
}

// UsageName names the cpu usage that a request is calculated from.
func UsageName(runs int) string {
	if runs > 0 {
		return "highest usage"
	}
	return "P95"
}

// peakPodFloor keeps the memory request at least at the configured
// percentile of the busiest pod: memory cannot be throttled, so sizing
// from an average over pods leaves the busiest pod short.
func (c *container) peakPodFloor() {
	peak, req := c.ci.PeakPodMemory, c.rec.Requests.Memory
	name := c.peakName(c.in.Config.MemoryRequestPercentile)
	if peak == nil {
		return
	}
	if c.ci.VPABaseline {
		c.guard(autoscalingv1alpha1.GuardPeakPodMemory, ResourceMemory, false,
			"The memory request is the VPA baseline (%s); the VPA raises it towards the %s (%s) when usage grows.",
			quantityText(req), name, quantityText(peak))
		return
	}
	floor := peak
	if rail := c.in.Rails.MaxMemory; rail != nil && floor.Cmp(*rail) > 0 {
		floor = rail
	}
	if req.Cmp(*floor) >= 0 {
		c.guard(autoscalingv1alpha1.GuardPeakPodMemory, ResourceMemory, false,
			"The memory request %s covers the %s (%s).", quantityText(req), name, quantityText(peak))
		return
	}
	c.setMemory(strategy.MemoryRequest, floor, "peakPodFloor",
		fmt.Sprintf("Raised to the %s: memory cannot be throttled, so the busiest pod must fit, not the average pod", name),
		"peakPod", peak)
	c.guard(autoscalingv1alpha1.GuardPeakPodMemory, ResourceMemory, true,
		"The memory request was raised from %s to %s, the %s.", quantityText(req), quantityText(floor), name)
}

// memoryLimitRail keeps a limit derived from the policy within the
// MaxMemory rail (the runtime cap may exceed it later).
func (c *container) memoryLimitRail() {
	rail, lim := c.in.Rails.MaxMemory, c.rec.Limits.Memory
	if rail == nil || lim == nil || lim.Cmp(*rail) <= 0 {
		return
	}
	floor := rail
	if req := c.rec.Requests.Memory; req != nil && req.Cmp(*floor) > 0 {
		floor = req
	}
	if lim.Cmp(*floor) > 0 {
		c.rec.Explanation.Add(strategy.MemoryLimit, strategy.RailStep(strategy.MemoryLimit, "max", lim, floor))
		c.rec.Limits.Memory = copyQ(floor)
	}
}

func (c *container) runtimeCap() {
	cfg := c.in.Config
	if !cfg.RuntimeCap || len(c.ci.Caps) == 0 {
		return
	}
	var need int64
	var needCap runtimecap.Cap
	for _, rc := range c.ci.Caps {
		m := rc.MinimumLimit(cfg.Overhead(rc.Runtime))
		c.res.Caps = append(c.res.Caps, autoscalingv1alpha1.RuntimeMemoryCap{
			Runtime: string(rc.Runtime), Setting: rc.Setting, Source: rc.Source,
			Cap: runtimecap.Quantity(rc.Bytes), MinimumLimit: runtimecap.Quantity(m),
		})
		if m > need {
			need, needCap = m, rc
		}
	}
	floor := runtimecap.Quantity(need)
	c.limitFloor, c.capSetting = &floor, needCap.Setting
	capQ := runtimecap.Quantity(needCap.Bytes)
	lim := c.rec.Limits.Memory
	if lim != nil && lim.Cmp(floor) >= 0 {
		c.guard(autoscalingv1alpha1.GuardRuntimeMemoryCap, ResourceMemory, false,
			"The memory limit %s leaves room for %s (%s): it needs at least %s.", quantityText(lim), needCap.Setting, needCap.Source, quantityText(&floor))
		return
	}
	before := copyQ(lim)
	c.setMemory(strategy.MemoryLimit, &floor, "runtimeMemoryCap",
		fmt.Sprintf("Raised to the %s memory cap %s (%s) plus overhead: a lower limit OOM-kills the container before the runtime frees memory",
			runtimeName(needCap.Runtime), needCap.Setting, needCap.Source), "minimumLimit", &floor)
	c.followLimit()
	c.guard(autoscalingv1alpha1.GuardRuntimeMemoryCap, ResourceMemory, true,
		"The memory limit was raised from %s to %s to fit %s (%s).", quantityText(before), quantityText(&floor), needCap.Setting, needCap.Source)
	c.warn("%s (%s) caps the %s at %s, which needs a memory limit of at least %s; the limit was raised from %s to %s. "+
		"To lower the memory limit, lower %s together with it.",
		needCap.Setting, needCap.Source, capTarget(needCap.Runtime), quantityText(&capQ), quantityText(&floor), quantityText(before), quantityText(&floor), needCap.Setting)
	if rail := c.in.Rails.MaxMemory; rail != nil && floor.Cmp(*rail) > 0 {
		c.warn("The memory limit %s needed by %s exceeds the MaxMemory safety rail %s; the runtime cap takes precedence for the limit, the request stays within the rail.",
			quantityText(&floor), needCap.Setting, quantityText(rail))
		if req := c.rec.Requests.Memory; req.Cmp(*rail) > 0 {
			c.rec.Explanation.Add(strategy.MemoryRequest, strategy.RailStep(strategy.MemoryRequest, "max", req, rail))
			c.rec.Requests.Memory = copyQ(rail)
		}
	}
}

func runtimeName(r runtimecap.Runtime) string {
	switch r {
	case runtimecap.NodeJS:
		return "Node.js"
	case runtimecap.JVM:
		return "JVM"
	case runtimecap.PostgreSQL:
		return "PostgreSQL"
	}
	return "Go"
}

func capTarget(r runtimecap.Runtime) string {
	switch r {
	case runtimecap.NodeJS:
		return "Node.js old-space heap"
	case runtimecap.JVM:
		return "JVM heap"
	case runtimecap.PostgreSQL:
		return "PostgreSQL shared memory"
	}
	return "Go runtime's memory"
}

func (c *container) cpu() {
	cfg := c.in.Config
	req := c.rec.Requests.CPU
	if req == nil {
		return
	}
	switch cfg.CPULimit {
	case autoscalingv1alpha1.CPULimitRatio:
		ratio := cfg.CPULimitRatio.AsApproximateFloat64()
		lim := scaleUp(ResourceCPU, req, ratio)
		c.rec.Explanation.Reset(strategy.CPULimit, strategy.NewStep("cpuLimitRatio",
			fmt.Sprintf("CPU request times the cpu limit ratio %s (cpu limit policy limit-ratio)", quantityText(&cfg.CPULimitRatio)),
			autoscalingv1alpha1.StepBasisRule, strategy.QuantityValue("", ResourceCPU, lim),
			strategy.QuantityValue("request", ResourceCPU, req), strategy.PercentValue("ratio", ratio*100)))
		c.rec.Limits.CPU = lim
		if rail := c.in.Rails.MaxCPU; rail != nil && lim.Cmp(*rail) > 0 {
			bound := rail
			if req.Cmp(*bound) > 0 {
				bound = req
			}
			c.rec.Explanation.Add(strategy.CPULimit, strategy.RailStep(strategy.CPULimit, "max", lim, bound))
			c.rec.Limits.CPU = copyQ(bound)
		}
	default:
		c.rec.Limits.CPU = nil
		c.rec.Explanation.Omit(strategy.CPULimit,
			"No cpu limit is recommended (cpu limit policy no-limit): cpu is throttled rather than OOM-killed, and a limit only caps bursts. "+
				"Write-back leaves an existing cpu limit in place, raising it only to keep it at or above the request.")
	}
}

// scalingTarget keeps a limit above the usage at which an autoscaler with a
// fixed target adds pods. It adds no limit where the policy recommends none.
func (c *container) scalingTarget(res string) {
	f, ok := c.ci.LimitFloors[res]
	limV, rail := strategy.CPULimit, c.in.Rails.MaxCPU
	if res == ResourceMemory {
		limV, rail = strategy.MemoryLimit, c.in.Rails.MaxMemory
	}
	lim := limV.Get(c.rec)
	if !ok || lim == nil {
		return
	}
	floor := &f.Limit
	if rail != nil && floor.Cmp(*rail) > 0 {
		floor = rail
	}
	c.scalingLimit = map[string]*resource.Quantity{ResourceCPU: c.scalingLimit[ResourceCPU], ResourceMemory: c.scalingLimit[ResourceMemory], res: floor}
	if lim.Cmp(*floor) >= 0 {
		c.guard(autoscalingv1alpha1.GuardScalingTarget, res, false, "The %s limit %s leaves room above the %s at which %s adds pods.",
			res, quantityText(lim), quantityText(&f.Target), f.Autoscaler)
		return
	}
	before := copyQ(lim)
	c.rec.Explanation.Add(limV, strategy.RuleStep(limV, "scalingTargetFloor",
		"Raised to leave room above the "+res+" usage at which "+f.Autoscaler+" adds pods, but not above the current limit",
		before, floor, "scalingTarget", &f.Target))
	setValue(c.rec, limV, copyQ(floor))
	suffix := ""
	if res == ResourceMemory {
		c.followLimit()
		suffix = c.lerSuffix()
	}
	c.guard(autoscalingv1alpha1.GuardScalingTarget, res, true,
		"The %s limit was raised from %s to %s: %s adds pods at %s, and with a lower limit the container could run out of %s first%s.",
		res, quantityText(before), quantityText(floor), f.Autoscaler, quantityText(&f.Target), res, suffix)
}

func (c *container) limitRange(res string) {
	b := BoundsFor(c.in.LimitRange, res)
	if b.Empty() {
		return
	}
	reqV, limV := strategy.CPURequest, strategy.CPULimit
	floor := c.scalingLimit[res]
	if res == ResourceMemory {
		reqV, limV = strategy.MemoryRequest, strategy.MemoryLimit
		for _, q := range []*resource.Quantity{c.limitFloor, c.observedPeak, c.oomLimit} {
			if q != nil && (floor == nil || q.Cmp(*floor) > 0) {
				floor = q
			}
		}
	}
	if reqV.Get(c.rec) == nil {
		return
	}
	e := EnforceLimitRange(reqV.Get(c.rec), limV.Get(c.rec), b, floor)
	for _, a := range e.Adjustments {
		v := reqV
		if a.Limit {
			v = limV
		}
		label := a.Label
		if len(b.Names) > 0 {
			label += " (" + strings.Join(b.Names, ", ") + ")"
		}
		c.rec.Explanation.Add(v, strategy.RuleStep(v, a.Key, label, a.Before, a.After, a.BoundName, a.Bound))
	}
	setValue(c.rec, reqV, e.Request)
	setValue(c.rec, limV, e.Limit)
	if res == ResourceMemory {
		c.followLimitWithin(b)
	}
	c.res.Warnings = append(c.res.Warnings, e.Warnings...)
	if len(e.Adjustments) == 0 {
		c.guard(autoscalingv1alpha1.GuardLimitRange, res, false, "The %s request and limit satisfy the LimitRanges %s.", res, strings.Join(b.Names, ", "))
		return
	}
	parts := make([]string, 0, len(e.Adjustments))
	for _, a := range e.Adjustments {
		what := "request"
		if a.Limit {
			what = "limit"
		}
		parts = append(parts, fmt.Sprintf("%s %s -> %s", what, quantityText(a.Before), quantityText(a.After)))
	}
	c.guard(autoscalingv1alpha1.GuardLimitRange, res, true, "Adjusted to satisfy the LimitRanges %s: %s.",
		strings.Join(b.Names, ", "), strings.Join(parts, ", "))
}

// followLimitWithin keeps limit-equals-request after a LimitRange changed
// the limit, as far as the maximum allows.
func (c *container) followLimitWithin(b Bounds) {
	if !c.lerApplies() {
		return
	}
	lim, req := c.rec.Limits.Memory, c.rec.Requests.Memory
	if lim == nil || req == nil || req.Cmp(*lim) >= 0 || (b.Max != nil && lim.Cmp(*b.Max) > 0) {
		return
	}
	c.followLimit()
}

// nodeMemory keeps the memory request schedulable on the largest node.
func (c *container) nodeMemory() {
	node, req := c.in.NodeMemory, c.rec.Requests.Memory
	if node == nil || req == nil {
		return
	}
	if c.limitFloor != nil && c.limitFloor.Cmp(*node) > 0 {
		c.warn("%s needs a memory limit of %s, more than the largest node's allocatable memory %s: the runtime can never get that much memory; lower %s below %s.",
			c.capSetting, quantityText(c.limitFloor), quantityText(node), c.capSetting, quantityText(node))
	}
	if req.Cmp(*node) <= 0 {
		c.guard(autoscalingv1alpha1.GuardNodeAllocatable, ResourceMemory, false,
			"The memory request %s fits the largest node (%s allocatable).", quantityText(req), quantityText(node))
		return
	}
	capped := resource.NewQuantity(node.Value()/mib*mib, resource.BinarySI)
	if mn := BoundsFor(c.in.LimitRange, ResourceMemory).Min; mn != nil && capped.Cmp(*mn) < 0 {
		c.warn("The LimitRange memory minimum %s is above the largest node's allocatable memory %s: no pod of this workload can be scheduled.",
			quantityText(mn), quantityText(node))
		return
	}
	c.rec.Explanation.Add(strategy.MemoryRequest, strategy.RuleStep(strategy.MemoryRequest, "nodeAllocatable",
		"Lowered to the allocatable memory of the largest node, so the pod can be scheduled", req, capped, "nodeAllocatable", node))
	c.rec.Requests.Memory = capped
	c.guard(autoscalingv1alpha1.GuardNodeAllocatable, ResourceMemory, true,
		"The memory request was lowered from %s to %s, the allocatable memory of the largest node.", quantityText(req), quantityText(capped))
	c.warn("The memory request %s does not fit on any node; it was lowered to %s (the largest node's allocatable memory), so the memory limit stays above the request.",
		quantityText(req), quantityText(capped))
}

func setValue(rec *strategy.Recommendation, v strategy.Value, q *resource.Quantity) {
	switch v {
	case strategy.CPURequest:
		rec.Requests.CPU = q
	case strategy.CPULimit:
		rec.Limits.CPU = q
	case strategy.MemoryRequest:
		rec.Requests.Memory = q
	default:
		rec.Limits.Memory = q
	}
}

func ceilMiB(b float64) *resource.Quantity {
	if math.IsNaN(b) || b < 0 {
		b = 0
	}
	n := int64(math.Ceil(math.Min(b, 1<<50)/float64(mib) - 1e-9))
	return resource.NewQuantity(n*mib, resource.BinarySI)
}

// FormatQuantity renders q for messages, with byte counts in MiB or GiB.
func FormatQuantity(q *resource.Quantity) string { return quantityText(q) }

// quantityText renders q for messages; byte counts the strategy computed
// are shown in MiB or GiB instead of as raw numbers.
func quantityText(q *resource.Quantity) string {
	if q == nil {
		return "none"
	}
	s := q.String()
	if strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) >= 0 || q.Value() < 1<<20 {
		return s
	}
	b := float64(q.Value())
	if b >= 10<<30 {
		return strconv.FormatFloat(math.Round(b/(1<<30)*10)/10, 'f', -1, 64) + "Gi"
	}
	return strconv.FormatFloat(math.Round(b/(1<<20)*10)/10, 'f', -1, 64) + "Mi"
}
