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
	"fmt"
	"math"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// hpaTolerance is the default HPA tolerance: no scaling while the ratio of
// the utilization to its target is within 10% of 1.
const hpaTolerance = 0.1

// StepUtilizationGuard is the calculation step key of the utilization guard.
const StepUtilizationGuard = "utilizationGuard"

func (a *applier) boundsText() string {
	if a.hpa == nil {
		return ""
	}
	return fmt.Sprintf(", within the bounds of %s %s", a.hpa.Kind, a.hpa.Name)
}

// competingTarget returns the lowest Utilization target on res of the
// horizontal autoscalers when several compete for the replica count: the
// one that scales out first.
func (a *applier) competingTarget(container, res string) (string, int32, bool) {
	if a.hpa != nil || len(a.in.HPAs) < 2 || a.in.WorkloadKind == kindDaemonSet {
		return "", 0, false
	}
	var name string
	var best int32
	for i := range a.in.HPAs {
		h := &a.in.HPAs[i]
		if t := targetOf(h, container, res); t != nil && (best == 0 || t.AverageUtilization < best) {
			name, best = string(h.Kind)+" "+h.Name, t.AverageUtilization
		}
	}
	return name, best, best > 0
}

func targetOf(h *HPA, container, res string) *autoscalingv1alpha1.UtilizationTarget {
	return (&applier{hpa: h}).target(container, res)
}

// guardUtilization raises a request sized per pod when it would push the
// estimated utilization past an autoscaler's Utilization target: lowering
// the request raises the utilization the autoscaler sees and scales the
// workload out.
func (a *applier) guardUtilization(rec *strategy.Recommendation, res string, rs *autoscalingv1alpha1.ResourceScaling, name string, pct int32) {
	replicas := a.replicas
	if replicas != nil && (replicas.Source == autoscalingv1alpha1.ReplicaSourceFixed || replicas.Typical < 1) {
		return
	}
	rs.TargetUtilization = &pct
	pu := a.perPodUsage(rec.ContainerName, res, replicas)
	req := request(rec, res)
	if pu.usage <= 0 || req == nil {
		return
	}
	minimum := a.clamp(res, pu.usage*100/float64(pct), nil)
	if req.Cmp(*minimum) >= 0 {
		return
	}
	usage := quantity(res, pu.usage)
	v := strategy.RequestValue(res)
	rec.Explanation.Add(v, strategy.RuleStep(v, StepUtilizationGuard,
		fmt.Sprintf("Raised so the estimated %s utilization (%s per pod, %s) stays within the %d%% Utilization target of %s",
			res, usage.String(), pu.source, pct, name),
		req, minimum, "minimum", minimum))
	setRequest(rec, res, minimum)
	rs.Request = copyQ(minimum)
	rs.PerPodUsage = usage
	a.guarded[res] = true
	rs.Reason += fmt.Sprintf(" Raised to %s so the estimated utilization stays within the %d%% target of %s.",
		minimum.String(), pct, name)
}

// EstimateImpact fills the Impact of every sized resource that a horizontal
// autoscaler scales on, from the final recommended requests. It runs after
// every later adjustment (limit policy, LimitRange, rails), so it reports
// what is actually recommended.
func EstimateImpact(recs []strategy.Recommendation, in Input, out *autoscalingv1alpha1.ScalingSummary) {
	if out == nil || len(out.Containers) == 0 {
		return
	}
	a := &applier{in: in, out: &autoscalingv1alpha1.ScalingSummary{}}
	a.pickAutoscalers()
	a.replicas = out.Replicas
	byName := map[string]*strategy.Recommendation{}
	for i := range recs {
		byName[recs[i].ContainerName] = &recs[i]
	}
	for i := range out.Containers {
		cs := &out.Containers[i]
		rec := byName[cs.Name]
		if rec == nil {
			continue
		}
		for _, r := range []struct {
			res string
			rs  *autoscalingv1alpha1.ResourceScaling
		}{{ResourceCPU, cs.CPU}, {ResourceMemory, cs.Memory}} {
			if r.rs != nil {
				r.rs.Impact = a.impact(rec, r.res)
			}
		}
	}
}

// impact estimates the utilization and replica count of the autoscaler
// that scales on res, or returns nil when none does.
func (a *applier) impact(rec *strategy.Recommendation, res string) *autoscalingv1alpha1.AutoscalerImpact {
	h, t := a.impactTarget(rec.ContainerName, res)
	if h == nil {
		return nil
	}
	pct := t.AverageUtilization
	name := string(h.Kind) + "/" + h.Name
	out := &autoscalingv1alpha1.AutoscalerImpact{Autoscaler: name, TargetUtilization: pct}
	if a.replicas != nil {
		out.TypicalReplicas = a.replicas.Typical
	}
	pu := a.perPodUsage(rec.ContainerName, res, a.replicas)
	if pu.usage <= 0 {
		out.Message = fmt.Sprintf("%s scales on %s Utilization (target %d%%), but no %s usage is known to estimate the effect of the request.",
			name, res, pct, res)
		return out
	}
	out.PerPodUsage = quantity(res, pu.usage)
	if cur := currentRequest(a.in.Current, rec.ContainerName, res); cur != nil && !cur.IsZero() {
		out.CurrentRequest = copyQ(cur)
		out.CurrentUtilization = utilization(pu.usage, cur)
	}
	newReq := request(rec, res)
	if newReq == nil || newReq.IsZero() {
		out.Message = fmt.Sprintf("No %s request is recommended, so %s cannot compute a %s utilization.", res, name, res)
		return out
	}
	out.RecommendedUtilization = utilization(pu.usage, newReq)
	recUtil := *out.RecommendedUtilization

	var b strings.Builder
	fmt.Fprintf(&b, "With the recommended %s request %s, the estimated %s utilization", res, newReq.String(), res)
	if out.CurrentUtilization != nil {
		fmt.Fprintf(&b, " goes from %d%% to %d%%", *out.CurrentUtilization, recUtil)
	} else {
		fmt.Fprintf(&b, " is %d%%", recUtil)
	}
	fmt.Fprintf(&b, " against the %d%% target of %s", pct, name)
	switch {
	case a.replicas == nil || a.replicas.Typical < 1:
		b.WriteString("; the replica count is not known, so no replica change is estimated")
	case a.replicas.Source == autoscalingv1alpha1.ReplicaSourceFixed:
		fmt.Fprintf(&b, "; replicas are fixed at %d", a.replicas.Typical)
		n := a.replicas.Typical
		out.EstimatedReplicas = &n
	default:
		n := estimateReplicas(a.replicas.Typical, float64(recUtil), float64(pct), h)
		out.EstimatedReplicas = &n
		fmt.Fprintf(&b, "; at %d typical replicas it is estimated to settle at %d", a.replicas.Typical, n)
		if n > a.replicas.Typical {
			b.WriteString(" (scale-out: the request is below what the target needs; a guard such as a LimitRange maximum or a rail lowered it)")
		}
	}
	b.WriteString(otherMetrics(h))
	b.WriteString(".")
	out.Message = b.String()
	return out
}

// impactTarget returns the autoscaler and target the impact of res is
// estimated for: the selected HPA, else the competing autoscaler with the
// lowest target. A VPA that also acts on res makes the estimate moot.
func (a *applier) impactTarget(container, res string) (*HPA, *autoscalingv1alpha1.UtilizationTarget) {
	if a.in.WorkloadKind == kindDaemonSet {
		return nil, nil
	}
	if a.hpa != nil {
		t := a.target(container, res)
		if t == nil || (a.vpaPolicy(container, res) != nil && a.vpa.UpdateMode != updateModeOff) {
			return nil, nil
		}
		return a.hpa, t
	}
	var bestH *HPA
	var best *autoscalingv1alpha1.UtilizationTarget
	for i := range a.in.HPAs {
		h := &a.in.HPAs[i]
		if t := targetOf(h, container, res); t != nil && (best == nil || t.AverageUtilization < best.AverageUtilization) {
			bestH, best = h, t
		}
	}
	return bestH, best
}

// estimateReplicas applies the HPA algorithm: desired = ceil(current *
// utilization / target), unchanged within the tolerance, within the bounds.
func estimateReplicas(typical int32, util, target float64, h *HPA) int32 {
	ratio := util / target
	n := int64(typical)
	if math.Abs(ratio-1) > hpaTolerance {
		n = int64(math.Ceil(float64(typical)*ratio - 1e-9))
	}
	lo, hi := int64(1), int64(math.MaxInt32)
	if h.MinReplicas != nil && *h.MinReplicas > 0 {
		lo = int64(*h.MinReplicas)
	}
	if h.MaxReplicas != nil && *h.MaxReplicas >= int32(lo) {
		hi = int64(*h.MaxReplicas)
	}
	return int32(min(max(n, lo), hi))
}

func utilization(usage float64, req *resource.Quantity) *int32 {
	r := req.AsApproximateFloat64()
	if r <= 0 {
		return nil
	}
	pct := math.Round(usage / r * 100)
	if math.IsNaN(pct) || math.IsInf(pct, 0) || pct > math.MaxInt32 {
		return nil
	}
	n := int32(pct)
	return &n
}

func currentRequest(cur map[string]autoscalingv1alpha1.ResourceRequirements, container, res string) *resource.Quantity {
	c, ok := cur[container]
	if !ok || c.Requests == nil {
		return nil
	}
	if res == ResourceCPU {
		return c.Requests.CPU
	}
	return c.Requests.Memory
}
