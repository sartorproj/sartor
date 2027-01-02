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

package engine

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/podvalues"
)

// AutomaticFailed tells whether the last change was one that the agent applied automatically, and
// pods couldn't get its values: some of them, after one had shown that they are good, or all of them,
// because a resize wasn't possible. The next one goes to Git then, and doesn't wait for its cooldown.
// When a pod did badly with the values, or the trial was only interrupted, Git gets nothing: the
// agent tries again after the hold for a failure.
func AutomaticFailed(s *autoscalingv1alpha1.TailoringStatus) bool {
	i := slices.IndexFunc(s.Changes, func(c autoscalingv1alpha1.ChangeRecord) bool { return !c.OnlyTrigger() })
	if i < 0 {
		return false
	}
	a := s.Changes[i].Applied
	if a == nil || !a.Automatic || a.Phase != autoscalingv1alpha1.AppliedFailed {
		return false
	}
	if a.TriedAt != nil {
		return true
	}
	// A resize wasn't possible for these values. But if a pod already ran with about the same
	// values and that went badly, or was interrupted, a pull request must not say that nothing
	// has tried them. The agent tries again after its hold instead.
	return a.Reason == autoscalingv1alpha1.AppliedResizeNotPossible && !triedSameBefore(s.Changes, i)
}

// triedSameBefore reports whether a pod is known to have run with about the same values as
// changes[i], and that change then failed or was undone.
func triedSameBefore(changes []autoscalingv1alpha1.ChangeRecord, i int) bool {
	for _, c := range changes[i+1:] {
		a := c.Applied
		if a == nil || a.Untried || !SameTarget(c.Target, changes[i].Target) || !nearWritten(c.Written, changes[i].Written) {
			continue
		}
		switch a.Phase {
		case autoscalingv1alpha1.AppliedUndone, autoscalingv1alpha1.AppliedUndoing:
			return true
		case autoscalingv1alpha1.AppliedFailed:
			if a.Reason != autoscalingv1alpha1.AppliedResizeNotPossible && !neverBegan[a.Reason] {
				return true
			}
		}
	}
	return false
}

// neverBegan are reasons of a change that ended before a pod could be asked. They also read as
// tried (untried=false) in records of agents from before that field existed.
var neverBegan = map[string]bool{
	reasonExpired: true, "Refused": true, "AgentLimits": true, "NeedsNewPods": true, "Quota": true,
	"LimitRange": true, "HorizontalPodAutoscaler": true, "OtherAutoscaler": true, "OptedOut": true,
	"PodResources": true, "Windows": true, "OtherValues": true, "TemplateChanged": true,
	"WorkloadGone": true, "NoPods": true, "NotHealthy": true, "Rollout": true, "Paused": true, "OtherChanges": true,
}

const reasonExpired = "Expired"

const nearPercent = 10

func nearQuantity(a, b *resource.Quantity) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Cmp(*b) == 0 || !a.IsZero() && 100*math.Abs(b.AsApproximateFloat64()/a.AsApproximateFloat64()-1)+1e-9 < nearPercent
}

func nearWritten(a, b []autoscalingv1alpha1.ContainerResourcesRecord) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	matched := 0
	for _, w := range a {
		j := slices.IndexFunc(b, func(x autoscalingv1alpha1.ContainerResourcesRecord) bool { return x.Name == w.Name })
		if j < 0 {
			continue
		}
		if !nearValues(w.Requests, b[j].Requests) || !nearValues(w.Limits, b[j].Limits) {
			return false
		}
		matched++
	}
	return matched > 0
}

func nearValues(a, b *autoscalingv1alpha1.ResourceValues) bool {
	a, b = orEmpty(a), orEmpty(b)
	return nearQuantity(a.CPU, b.CPU) && nearQuantity(a.Memory, b.Memory)
}

func orEmpty(v *autoscalingv1alpha1.ResourceValues) *autoscalingv1alpha1.ResourceValues {
	if v == nil {
		return &autoscalingv1alpha1.ResourceValues{}
	}
	return v
}

// untriedWhy says why no pod could try what a pull request with updates has, or "". When the pull
// request comes directly from the failed change, it always warns, even if the recommendation moved
// slightly. When looking past pull requests that weren't merged, it only warns for about the same
// values.
func untriedWhy(s *autoscalingv1alpha1.TailoringStatus, updates []writer.ResourceUpdate) string {
	skippedPR := false
	for i := range s.Changes {
		c := &s.Changes[i]
		if c.OnlyTrigger() {
			continue
		}
		if c.Applied == nil {
			if c.State == provider.StateMerged {
				return ""
			}
			if c.State != provider.StateOpen {
				skippedPR = true
			}
			continue
		}
		a := c.Applied
		if a.Phase == autoscalingv1alpha1.AppliedFailed && a.Reason == autoscalingv1alpha1.AppliedResizeNotPossible &&
			!triedSameBefore(s.Changes, i) && (!skippedPR || nearUpdates(c.Written, updates)) {
			return strings.Join(strings.Fields(strings.TrimPrefix(a.Message, autoscalingv1alpha1.AppliedNoneTried)), " ")
		}
		return ""
	}
	return ""
}

func nearUpdates(written []autoscalingv1alpha1.ContainerResourcesRecord, updates []writer.ResourceUpdate) bool {
	if len(written) == 0 || len(updates) == 0 {
		return false
	}
	same := func(got, want *resource.Quantity) bool {
		return got == nil || want != nil && nearQuantity(want, got)
	}
	for _, u := range updates {
		if u.Requests == nil && u.Limits == nil {
			continue
		}
		j := slices.IndexFunc(written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool { return w.Name == u.ContainerName })
		if j < 0 {
			return false
		}
		req, lim := orEmpty(written[j].Requests), orEmpty(written[j].Limits)
		if u.Requests != nil && (!same(u.Requests.CPU, req.CPU) || !same(u.Requests.Memory, req.Memory)) ||
			u.Limits != nil && (!same(u.Limits.CPU, lim.CPU) || !same(u.Limits.Memory, lim.Memory)) {
			return false
		}
	}
	return true
}

// decideForGit decides once more for a change that the agent can't apply automatically to running
// pods. It returns false when that is the only way.
func (e *Engine) decideForGit(ctx context.Context, t *autoscalingv1alpha1.Tailoring) (bool, error) {
	if a := e.agent(); a == nil || !a.Automatic || e.ToGit == nil {
		return false, nil
	}
	d, err := e.ToGit(ctx)
	if err != nil || d == nil || d.Agent != nil {
		return false, err
	}
	e.ApplyDecided(t, d)
	return true, nil
}

// onlyInPlace takes out of updates what running pods can't get, or what somebody else decides, and
// returns why. Approved changes on clusters that give values to new pods keep the rest for those.
func onlyInPlace(
	updates []writer.ResourceUpdate, target *writeback.AgentTarget,
	autoscalers []autoscalingv1alpha1.DetectedAutoscaler, signals []autoscalingv1alpha1.ContainerSignals,
) (kept []writer.ResourceUpdate, why []string) {
	if !target.RunningOnly && !target.Automatic {
		return updates, nil
	}
	for _, a := range autoscalers {
		if a.Kind == autoscalingv1alpha1.AutoscalerKindVPA && a.UpdateMode != "Off" && len(updates) > 0 {
			return nil, []string{fmt.Sprintf("the VerticalPodAutoscaler %s sets the values of the pods, and both would undo what the other does", a.Name)}
		}
	}
	scales := func(name corev1.ResourceName) string {
		for _, a := range autoscalers {
			if a.Kind != autoscalingv1alpha1.AutoscalerKindVPA && slices.Contains(a.UtilizationResources, string(name)) {
				return fmt.Sprintf("the %s %s scales on the use of what is requested, so another request would change the number of pods", a.Kind, a.Name)
			}
		}
		return ""
	}
	for _, u := range updates {
		live := AppliedValuesOf(target.Live[u.ContainerName])
		for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			if !sets(u, name) {
				continue
			}
			reason := scales(name)
			if reason == "" && target.Automatic {
				reason = unseen(signals, u, name, live)
			}
			if c := containerOf(target.Pod, u.ContainerName); reason == "" && target.RunningOnly && c != nil {
				to := AppliedValuesOf(ValuesOf(complete(u, target.Live[u.ContainerName])))
				if reason = podvalues.InPlace(c, name, live, to); reason == "" {
					reason = podvalues.InPlace(c, name, podvalues.Of(c.Resources), to) // New pods start with these.
				}
			}
			if reason != "" {
				u = without(u, name)
				why = append(why, fmt.Sprintf("%s of %s: %s", name, u.ContainerName, reason))
			}
		}
		if sets(u, corev1.ResourceCPU) || sets(u, corev1.ResourceMemory) {
			kept = append(kept, u)
		}
	}
	kept, other := sameClass(kept, target)
	return kept, append(why, other...)
}

// unseen returns why nobody but a person may lower a resource of u, or "": the metrics don't tell
// whether the container has too little of it already. Who approves a change sees a warning then.
func unseen(signals []autoscalingv1alpha1.ContainerSignals, u writer.ResourceUpdate, name corev1.ResourceName, live autoscalingv1alpha1.AppliedValues) string {
	to := AppliedValuesOf(ValuesOf(u))
	less := func(to, from *resource.Quantity) bool { return to != nil && from != nil && to.Cmp(*from) < 0 }
	var has autoscalingv1alpha1.ContainerSignals
	if i := slices.IndexFunc(signals, func(s autoscalingv1alpha1.ContainerSignals) bool { return s.Name == u.ContainerName }); i >= 0 {
		has = signals[i]
	}
	switch {
	case name == corev1.ResourceCPU && has.CPUThrottledPercent == nil && (less(to.CPURequest, live.CPURequest) || less(to.CPULimit, live.CPULimit)):
		return "the metrics don't tell whether it is throttled, so somebody has to look before it gets less"
	case name == corev1.ResourceMemory && has.OOMKills == nil && (less(to.MemoryRequest, live.MemoryRequest) || less(to.MemoryLimit, live.MemoryLimit)):
		return "the metrics don't tell whether it ran out of memory, so somebody has to look before it gets less"
	}
	return ""
}

// sameClass takes out the updates that would give a pod another QoS class.
func sameClass(updates []writer.ResourceUpdate, target *writeback.AgentTarget) (kept []writer.ResourceUpdate, why []string) {
	if target.Pod == nil {
		return updates, nil
	}
	has := map[string]autoscalingv1alpha1.AppliedValues{}
	for name, v := range target.Live {
		has[name] = AppliedValuesOf(v)
	}
	class := podvalues.QoS(target.Pod, nil)
	with := func(all map[string]autoscalingv1alpha1.AppliedValues, u writer.ResourceUpdate) map[string]autoscalingv1alpha1.AppliedValues {
		all = maps.Clone(all)
		all[u.ContainerName] = AppliedValuesOf(ValuesOf(complete(u, target.Live[u.ContainerName])))
		return all
	}
	all := has
	for _, u := range updates {
		if podvalues.QoS(target.Pod, with(has, u)) != class {
			why = append(why, u.ContainerName+": "+podvalues.OtherClass)
			continue
		}
		kept, all = append(kept, u), with(all, u)
	}
	if podvalues.QoS(target.Pod, all) != class {
		return nil, append(why, "all containers together: "+podvalues.OtherClass)
	}
	return kept, why
}

func containerOf(pod *corev1.PodSpec, name string) *corev1.Container {
	if pod == nil {
		return nil
	}
	if i := slices.IndexFunc(pod.Containers, func(c corev1.Container) bool { return c.Name == name }); i >= 0 {
		return &pod.Containers[i]
	}
	return nil
}

func sets(u writer.ResourceUpdate, name corev1.ResourceName) bool {
	in := func(v *writer.ResourceValues) bool {
		return v != nil && (name == corev1.ResourceCPU && v.CPU != nil || name == corev1.ResourceMemory && v.Memory != nil)
	}
	return in(u.Requests) || in(u.Limits)
}

// without returns u with nothing for a resource.
func without(u writer.ResourceUpdate, name corev1.ResourceName) writer.ResourceUpdate {
	drop := func(v *writer.ResourceValues) *writer.ResourceValues {
		if v == nil {
			return nil
		}
		out := *v
		if name == corev1.ResourceCPU {
			out.CPU = nil
		} else {
			out.Memory = nil
		}
		return &out
	}
	u.Requests, u.Limits = drop(u.Requests), drop(u.Limits)
	return u
}

// notInPlaceText says what the agent leaves out, or "".
func notInPlaceText(plan writeback.Plan) string {
	if len(plan.NotInPlace) == 0 {
		return ""
	}
	return ". Not applied to running pods: " + strings.Join(plan.NotInPlace, "; ")
}
