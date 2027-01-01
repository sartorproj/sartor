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
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// DefaultMinChangePercent is the change from which a recommendation is worth
// writing when none is configured.
const DefaultMinChangePercent = 20

// ThrottlingNotDetected is the warning of a container with a cpu limit whose
// throttling is unknown.
const ThrottlingNotDetected = "CPU throttling was not detected due to lack of signal: the metrics source has no usable throttling counters for this container. " +
	"If its cpu limit throttles it, the measured cpu usage is too low and so is the recommendation."

// safetyState is what is known about containers that ran short of cpu or
// memory.
type safetyState struct {
	signals map[string]metricsapi.SafetySignals
	// throttledBefore holds the throttling of containers whose cpu limit is
	// gone: it can't happen again, but it kept the measured usage low.
	throttledBefore map[string]int32
	// oomKilled and throttled are sorted.
	oomKilled, throttled []string
	// maybeKilled holds the other containers whose OOM kills could not be read,
	// sorted. Their memory is not lowered.
	maybeKilled []string
	// undetected holds the containers with a cpu limit whose throttling is
	// unknown.
	undetected      map[string]bool
	defaultCPULimit *resource.Quantity
}

// readSafety reads the safety signals. Without signals they stay unknown. A source
// can return what it knows together with an error.
func readSafety(ctx context.Context, src metricsapi.Source, in *Input, metrics []metricsapi.ContainerMetrics, logger logr.Logger) safetyState {
	var read map[string]metricsapi.SafetySignals
	failed := false
	if r, ok := src.(metricsapi.SafetySignalReader); ok {
		var err error
		read, err = r.GetSafetySignals(ctx, in.Namespace, in.Workload, in.Window)
		if failed = err != nil && !errors.Is(err, metricsapi.ErrNotSupported); failed {
			logger.Error(err, "Failed to get all throttling and OOM signals, not lowering the memory of containers whose OOM kills are unknown")
		}
	}
	return settleSafety(read, in, metrics, failed)
}

// settleSafety settles what the signals mean for the limits the workload has
// now. failed is true when some could not be read.
func settleSafety(read map[string]metricsapi.SafetySignals, in *Input, metrics []metricsapi.ContainerMetrics, failed bool) safetyState {
	st := safetyState{signals: map[string]metricsapi.SafetySignals{}, throttledBefore: map[string]int32{}, undetected: map[string]bool{}}
	if lrc, _ := policy.Combine(in.View.LimitRanges); lrc != nil && lrc.Default != nil {
		st.defaultCPULimit = lrc.Default.CPU
	}
	names := map[string]bool{}
	for name := range in.View.Current {
		names[name] = true
	}
	for _, m := range metrics {
		names[m.ContainerName] = true
	}
	for name := range names {
		if slices.Contains(in.ExcludeContainers, name) {
			continue
		}
		sig := read[name]
		if cur, ok := in.View.Current[name]; ok {
			hasLimit := st.defaultCPULimit != nil || (cur.Limits != nil && cur.Limits.CPU != nil)
			switch {
			case !hasLimit:
				if p := throttledPercent(sig); p != nil && *p >= policy.ThrottleWarnPercent {
					st.throttledBefore[name] = *p
				}
				sig.ThrottledPercent, sig.NoCPULimit = new(float64), true
			case sig.NoCPULimit:
				// The limit is newer than the series.
				sig.ThrottledPercent, sig.NoCPULimit = nil, false
			}
			st.undetected[name] = throttledPercent(sig) == nil
		}
		st.signals[name] = sig
		if (sig.OOMKills != nil && *sig.OOMKills > 0) || slices.Contains(in.View.OOMKilled, name) {
			st.oomKilled = append(st.oomKilled, name)
		} else if failed && sig.OOMKills == nil {
			st.maybeKilled = append(st.maybeKilled, name)
		}
		if p := throttledPercent(sig); p != nil && *p >= policy.ThrottledPercent {
			st.throttled = append(st.throttled, name)
		}
	}
	sort.Strings(st.oomKilled)
	sort.Strings(st.throttled)
	sort.Strings(st.maybeKilled)
	return st
}

// throttledPercent rounds the throttled share, so thresholds, messages and
// the status agree.
func throttledPercent(s metricsapi.SafetySignals) *int32 {
	if s.ThrottledPercent == nil || math.IsNaN(*s.ThrottledPercent) {
		return nil
	}
	p := int32(math.Round(min(max(*s.ThrottledPercent, 0), 100)))
	return &p
}

// containerSignals returns the signals for the status, without the containers
// nothing is known about.
func (st *safetyState) containerSignals() []autoscalingv1alpha1.ContainerSignals {
	var out []autoscalingv1alpha1.ContainerSignals
	for name, s := range st.signals {
		c := autoscalingv1alpha1.ContainerSignals{
			Name: name, CPUThrottledPercent: throttledPercent(s), NoCPULimit: s.NoCPULimit, OOMKills: s.OOMKills, OOMKillsAtLeast: s.OOMKillsAtLeast, Restarts: s.Restarts,
		}
		if s.LastOOMKill != nil {
			c.LastOOMKill = &metav1.Time{Time: *s.LastOOMKill}
		}
		if c != (autoscalingv1alpha1.ContainerSignals{Name: name}) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// explainUnread adds the guard for unread OOM kills to the containers that the policy has no
// memory for, for example because they have no usage samples. Write-back waits for them too.
func (st *safetyState) explainUnread(ex *autoscalingv1alpha1.RecommendationExplanation) {
	for i := range ex.Containers {
		c := &ex.Containers[i]
		if !slices.Contains(st.maybeKilled, c.Name) || slices.ContainsFunc(c.Guards, func(g autoscalingv1alpha1.AppliedGuard) bool {
			return g.Guard == autoscalingv1alpha1.GuardOOMHistory
		}) {
			continue
		}
		c.Guards = append(c.Guards, autoscalingv1alpha1.AppliedGuard{
			Guard: autoscalingv1alpha1.GuardOOMHistory, Resource: policy.ResourceMemory,
			Message: "The container " + strategy.OOMText(true) + ".",
		})
	}
}

// policyInput returns the evidence for the policy; nil without any.
func (st *safetyState) policyInput(name string, current autoscalingv1alpha1.ResourceRequirements, window time.Duration) *policy.Safety {
	s := st.signals[name]
	out := &policy.Safety{Current: current, DefaultCPULimit: st.defaultCPULimit}
	if slices.Contains(st.oomKilled, name) {
		out.OOMKilled = oomText(s, window)
		if s.OOMKillMemory != nil && *s.OOMKillMemory > 0 {
			out.OOMMemory = resource.NewQuantity(int64(*s.OOMKillMemory), resource.BinarySI)
		}
	}
	out.MaybeOOMKilled = slices.Contains(st.maybeKilled, name)
	if p := throttledPercent(s); p != nil {
		out.ThrottledPercent = *p
		if s.CPULimit != nil && *s.CPULimit > 0 {
			out.ThrottledLimit = resource.NewMilliQuantity(int64(math.Round(*s.CPULimit*1000)), resource.DecimalSI)
		}
	}
	if out.OOMKilled == "" && !out.MaybeOOMKilled && out.ThrottledPercent < policy.ThrottleWarnPercent {
		return nil
	}
	return out
}

func oomText(s metricsapi.SafetySignals, window time.Duration) string {
	if s.OOMKills == nil || *s.OOMKills == 0 {
		return "was OOM-killed at its last termination"
	}
	text := fmt.Sprintf("was OOM-killed %s in the last %s", pattern.Times(*s.OOMKills, s.OOMKillsAtLeast), windowText(window))
	if s.LastOOMKill != nil {
		text += fmt.Sprintf(" (last at %s)", s.LastOOMKill.UTC().Format("2006-01-02 15:04 UTC"))
	}
	return text
}

func windowText(d time.Duration) string {
	const day = 24 * time.Hour
	switch {
	case d == day:
		return "24 hours"
	case d > 0 && d%day == 0:
		return fmt.Sprintf("%d days", d/day)
	case d == time.Hour:
		return "hour"
	case d > 0 && d%time.Hour == 0:
		return fmt.Sprintf("%d hours", d/time.Hour)
	}
	return d.String()
}

// Reasons of a Provisioning.
const (
	ReasonOOMKilled          = "OOMKilled"
	ReasonCPUThrottled       = "CPUThrottled"
	ReasonRequestsTooLow     = "RequestsTooLow"
	ReasonSufficient         = "Sufficient"
	ReasonSignalsUnavailable = "SignalsUnavailable"
)

// Provisioning compares what the workload requests with what it needs.
type Provisioning struct {
	State autoscalingv1alpha1.ProvisioningState
	// Under is whether the workload has too little; nil when unknown.
	Under *bool
	// Reason and Message describe Under.
	Reason, Message string
}

// provisioning derives the state from the final recommendations.
func (st *safetyState) provisioning(recs []strategy.Recommendation, current map[string]autoscalingv1alpha1.ResourceRequirements,
	minChange int32, window time.Duration) Provisioning {
	var low, unknown []string
	ooms := make([]string, 0, len(st.oomKilled))
	for _, name := range st.oomKilled {
		ooms = append(ooms, fmt.Sprintf("Container %s %s.", name, oomText(st.signals[name], window)))
	}
	throttled := make([]string, 0, len(st.throttled))
	for _, name := range st.throttled {
		throttled = append(throttled, fmt.Sprintf("Container %s was throttled in %d%% of its cpu periods in the last %s.",
			name, *throttledPercent(st.signals[name]), windowText(window)))
	}
	over := false
	for i := range recs {
		rec := &recs[i]
		cur := current[rec.ContainerName]
		for _, v := range strategy.Values {
			if v == strategy.CPULimit {
				continue
			}
			from, to := currentValue(cur, v), v.Get(rec)
			change, ok := changePercent(from, to)
			switch {
			case !ok:
			case change+1e-9 >= float64(minChange):
				low = append(low, fmt.Sprintf("Container %s needs a %s of %s, it has %s.", rec.ContainerName, v, policy.FormatQuantity(to), policy.FormatQuantity(from)))
			case change-1e-9 <= -float64(minChange) && !v.IsLimit():
				over = true
			}
		}
		if s := st.signals[rec.ContainerName]; s.OOMKills == nil || s.ThrottledPercent == nil {
			unknown = append(unknown, rec.ContainerName)
		}
	}
	sort.Strings(low)
	sort.Strings(unknown)

	yes, no := true, false
	if evidence := slices.Concat(ooms, throttled, low); len(evidence) > 0 {
		reason := ReasonRequestsTooLow
		switch {
		case len(ooms) > 0:
			reason = ReasonOOMKilled
		case len(throttled) > 0:
			reason = ReasonCPUThrottled
		}
		return Provisioning{State: autoscalingv1alpha1.ProvisioningUnder, Under: &yes, Reason: reason, Message: strings.Join(evidence, " ")}
	}
	out := Provisioning{State: autoscalingv1alpha1.ProvisioningOK, Under: &no, Reason: ReasonSufficient,
		Message: fmt.Sprintf("No OOM kills and no relevant cpu throttling in the last %s, and no request or memory limit is too low.", windowText(window))}
	if len(unknown) > 0 {
		out = Provisioning{State: autoscalingv1alpha1.ProvisioningUnknown, Reason: ReasonSignalsUnavailable,
			Message: fmt.Sprintf("No request or memory limit is too low for the measured usage, but the metrics don't tell whether %s ran out of memory or was throttled.",
				strings.Join(unknown, ", "))}
	}
	if over {
		out.State = autoscalingv1alpha1.ProvisioningOver
	}
	return out
}

// needsHigherLimit reports whether a container that ran short needs a cpu or
// memory limit at least minChange percent above the current one. The requests
// alone don't show that.
func (st *safetyState) needsHigherLimit(recs []strategy.Recommendation, current map[string]autoscalingv1alpha1.ResourceRequirements, minChange int32) bool {
	for i := range recs {
		for v, short := range map[strategy.Value][]string{strategy.CPULimit: st.throttled, strategy.MemoryLimit: st.oomKilled} {
			if !slices.Contains(short, recs[i].ContainerName) {
				continue
			}
			if change, ok := changePercent(currentValue(current[recs[i].ContainerName], v), v.Get(&recs[i])); ok && change+1e-9 >= float64(minChange) {
				return true
			}
		}
	}
	return false
}

func currentValue(cur autoscalingv1alpha1.ResourceRequirements, v strategy.Value) *resource.Quantity {
	values := cur.Requests
	if v.IsLimit() {
		values = cur.Limits
	}
	switch {
	case values == nil:
		return nil
	case v == strategy.CPURequest || v == strategy.CPULimit:
		return values.CPU
	}
	return values.Memory
}

// changePercent returns the change from one quantity to another; false when
// either is not set.
func changePercent(from, to *resource.Quantity) (float64, bool) {
	if from == nil || to == nil || from.IsZero() {
		return 0, false
	}
	f := from.AsApproximateFloat64()
	return (to.AsApproximateFloat64() - f) / f * 100, true
}

// applySafetyFloors keeps the memory request of containers that were or may have
// been OOM-killed and the cpu request of throttled ones at least at their current values, before the
// autoscaler adjustment and the policy work from them.
func applySafetyFloors(recs []strategy.Recommendation, current map[string]autoscalingv1alpha1.ResourceRequirements, safety *safetyState) {
	for i := range recs {
		rec := &recs[i]
		cur := current[rec.ContainerName].Requests
		if cur == nil {
			continue
		}
		maybe := slices.Contains(safety.maybeKilled, rec.ContainerName)
		if maybe || slices.Contains(safety.oomKilled, rec.ContainerName) {
			floorRequest(rec, strategy.MemoryRequest, &rec.Requests.Memory, cur.Memory, maybe)
			strategy.EnsureLimitsCoverRequests(rec)
		}
		if slices.Contains(safety.throttled, rec.ContainerName) {
			floorRequest(rec, strategy.CPURequest, &rec.Requests.CPU, cur.CPU, false)
			strategy.EnsureLimitsCoverRequests(rec)
		}
	}
}

// floorRequest raises the request v of rec to floor and records the step. maybe is
// true when it is only possible that the container was OOM-killed.
func floorRequest(rec *strategy.Recommendation, v strategy.Value, q **resource.Quantity, floor *resource.Quantity, maybe bool) {
	raised := maxQuantity(*q, floor)
	switch {
	case raised == *q:
	case *q == nil:
		key, why := "oomFloor", strategy.OOMText(maybe)
		if v == strategy.CPURequest {
			key, why = "throttleFloor", "was throttled"
		}
		rec.Explanation.Add(v, strategy.NewStep(key, "Set to the current "+v.String()+" because the container "+why,
			autoscalingv1alpha1.StepBasisRule, strategy.QuantityValue("", v.Resource(), raised),
			strategy.QuantityValue("current", v.Resource(), raised)))
	case v == strategy.CPURequest:
		rec.Explanation.Add(v, strategy.ThrottleFloorStep(*q, raised))
	default:
		rec.Explanation.Add(v, strategy.OOMFloorStep(v, *q, raised, maybe))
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
