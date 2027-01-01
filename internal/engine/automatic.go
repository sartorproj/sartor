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
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/podvalues"
)

// AutomaticFailed tells whether the last change was one that the agent applied automatically, and
// pods couldn't get its values. The next one goes to Git then, and doesn't wait for its cooldown.
func AutomaticFailed(s *autoscalingv1alpha1.TailoringStatus) bool {
	i := slices.IndexFunc(s.Changes, func(c autoscalingv1alpha1.ChangeRecord) bool { return !c.OnlyTrigger() })
	if i < 0 {
		return false
	}
	a := s.Changes[i].Applied
	return a != nil && a.Automatic && a.Phase == autoscalingv1alpha1.AppliedFailed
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
	updates []writer.ResourceUpdate, target *writeback.AgentTarget, autoscalers []autoscalingv1alpha1.DetectedAutoscaler,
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
