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

package apply

import (
	"bytes"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	resourcehelper "k8s.io/component-helpers/resource"

	"github.com/sartorproj/sartor/internal/podvalues"
)

// fieldManager is the name under which pods are changed. It tells the agent's own changes
// from those of others, also after a restart.
const fieldManager = "sartor-apply"

// The reasons why a running pod doesn't get the values, or not all of them.
const (
	reasonNextPod      = "MemoryWithNextPod"
	reasonNeedsRestart = "NeedsRestart"
	reasonNoRoom       = "NoRoom"
	reasonNodesHidden  = "NodesNotReadable"
	reasonOthers       = "ChangedByOthers"
	reasonRefused      = "Refused"
	reasonNotRunning   = "NotRunning"
	reasonNoAnswer     = "NoAnswer"
	reasonOldNode      = "NodeCannotResize"
	// reasonInfeasible is that of a node that can never give a pod the values.
	reasonInfeasible = "Infeasible"
	// reasonStays is that of a request that the node can't grant and Kubernetes doesn't let
	// the agent take back.
	reasonStays = "RequestStays"
	// reasonNodeGone is that the node of a pod doesn't exist any more. The pod is replaced then,
	// so it is an interruption, not a node that can never give it the values.
	reasonNodeGone = "NodeGone"
	// reasonResizeAskFailed is that the agent couldn't ask for a change, for example because
	// Kubernetes didn't answer. It is not a refusal, and the pod is tried again later.
	reasonResizeAskFailed = "ResizeAskFailed"
)

// podValues are what the containers of a pod should have now.
func podValues(p *corev1.Pod) map[string]values {
	out := make(map[string]values, len(p.Spec.Containers))
	for _, c := range p.Spec.Containers {
		out[c.Name] = valuesOf(c.Resources)
	}
	return out
}

// plan returns what a running pod can be given without a restart on the way to its goal,
// and nil when there is nothing. The reasons say what has to wait for a new pod.
func plan(p *corev1.Pod, goals map[string]values) (next map[string]values, reasons []string) {
	have := podValues(p)
	wait := func(reason string) {
		if !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}
	if p.Status.Phase != corev1.PodRunning || resourcehelper.IsPodLevelResourcesSet(p) {
		for name, goal := range goals {
			if v, ok := have[name]; ok && !equal(v, goal) {
				wait(reasonNotRunning)
			}
		}
		return nil, reasons
	}
	next = map[string]values{}
	for _, c := range p.Spec.Containers {
		goal, ok := goals[c.Name]
		if !ok || equal(have[c.Name], goal) {
			continue
		}
		cpu, memory := cpuOf(have[c.Name]), memoryOf(have[c.Name])
		if to := cpuOf(goal); !to.equal(cpu) {
			if to.drops(cpu) || podvalues.RestartsFor(&c, corev1.ResourceCPU) {
				wait(reasonNeedsRestart)
			} else {
				cpu = to
			}
		}
		if to := memoryOf(goal); !to.equal(memory) {
			switch {
			case to.lower(memory):
				wait(reasonNextPod)
			case podvalues.RestartsFor(&c, corev1.ResourceMemory):
				wait(reasonNeedsRestart)
			default:
				memory = to
			}
		}
		if v := join(cpu, memory); !equal(v, have[c.Name]) {
			next[c.Name] = v
		}
	}
	if len(next) > 0 && qos(p, next) != qos(p, nil) {
		next = nil
		wait(reasonNeedsRestart)
	}
	if len(next) > 0 && oldNode(p) {
		next = nil
		wait(reasonOldNode)
	}
	if len(next) == 0 {
		return nil, reasons
	}
	return next, reasons
}

// qos returns the class of a pod with other values. Kubernetes never lets it change.
func qos(p *corev1.Pod, other map[string]values) corev1.PodQOSClass {
	return podvalues.QoS(&p.Spec, other)
}

// oldNode reports whether the kubelet doesn't say what running containers have. One that can change
// them always does, so this one is older than the API server, or has that turned off.
func oldNode(p *corev1.Pod) bool {
	return slices.ContainsFunc(p.Status.ContainerStatuses, func(s corev1.ContainerStatus) bool {
		return s.State.Running != nil && s.Resources == nil
	})
}

// resize is what the kubelet does with a change of a pod.
type resize int

const (
	resizeDone resize = iota
	resizeGoing
	// resizeDeferred has to wait until there is room on the node.
	resizeDeferred
	// resizeImpossible can never happen on this node.
	resizeImpossible
	resizeFailed
)

// resizeMessage is what the kubelet says about a change that it hasn't made.
func resizeMessage(p *corev1.Pod) string {
	for _, t := range []corev1.PodConditionType{corev1.PodResizePending, corev1.PodResizeInProgress} {
		if c := condition(p, t); c != nil && c.Status == corev1.ConditionTrue && c.Message != "" {
			return strings.Join(strings.Fields(c.Message), " ")
		}
	}
	return ""
}

// resizing returns what the last change of a pod has come to, and since when.
func resizing(p *corev1.Pod) (resize, time.Time) {
	state, since := resizeDone, time.Time{}
	for _, c := range p.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch {
		case c.Type == corev1.PodResizePending && c.Reason == corev1.PodReasonInfeasible:
			return resizeImpossible, c.LastTransitionTime.Time
		case c.Type == corev1.PodResizePending:
			return resizeDeferred, c.LastTransitionTime.Time
		case c.Type == corev1.PodResizeInProgress && c.Reason == corev1.PodReasonError:
			state, since = resizeFailed, c.LastTransitionTime.Time
		case c.Type == corev1.PodResizeInProgress:
			state, since = resizeGoing, c.LastTransitionTime.Time
		}
	}
	if state == resizeDone && p.Status.ObservedGeneration > 0 && p.Status.ObservedGeneration < p.Generation {
		return resizeGoing, time.Time{}
	}
	if state == resizeDone && !settled(p) {
		return resizeGoing, time.Time{}
	}
	return state, since
}

// settled reports whether the containers have what the pod asks for, as far as the kubelet says it.
// Until it has looked at a change, no condition tells that there is one, and before Kubernetes 1.34
// no generation does either. What it has reserved is exactly that, and only what runs is rounded.
func settled(p *corev1.Pod) bool {
	want := podValues(p)
	for _, s := range p.Status.ContainerStatuses {
		w, ok := want[s.Name]
		if !ok || s.Resources == nil {
			continue
		}
		given := valuesOf(corev1.ResourceRequirements{Requests: s.AllocatedResources})
		has := valuesOf(*s.Resources)
		if !reserved(given.CPURequest, w.CPURequest) || !reserved(given.MemoryRequest, w.MemoryRequest) ||
			!about(has.CPURequest, w.CPURequest, cpuSlack) || !about(has.CPULimit, w.CPULimit, cpuSlack) ||
			!about(has.MemoryRequest, w.MemoryRequest, memorySlack) || !about(has.MemoryLimit, w.MemoryLimit, memorySlack) {
			return false
		}
	}
	return true
}

const (
	// cpuSlack is in millicores. The kernel gives shares and not millicores, and the kubelet
	// never sets a limit below 10m.
	cpuSlack = 10
	// memorySlack is a page, which can have up to 64 KiB. It is in thousandths of a byte.
	memorySlack = 64 << 10 * 1000
)

// reserved is about without a tolerance.
func reserved(has, want *resource.Quantity) bool {
	return has == nil || want == nil || has.Cmp(*want) == 0
}

// about reports whether a container has what it should, in thousandths. What the kubelet doesn't
// say counts as right. Below the slack, only values that are as small are the same.
func about(has, want *resource.Quantity, slack int64) bool {
	if has == nil || want == nil {
		return true
	}
	h, w := has.MilliValue(), want.MilliValue()
	if h == w {
		return true
	}
	if slack == cpuSlack {
		return h <= slack && w <= slack || max(h-w, w-h) <= max(w/100, 1)
	}
	return max(h-w, w-h) < slack
}

// actual returns what the kubelet has given the containers, to take back a change that it
// can't make.
func actual(p *corev1.Pod, cs containers) map[string]values {
	out := map[string]values{}
	have := podValues(p)
	for _, s := range p.Status.ContainerStatuses {
		if _, ok := cs[s.Name]; !ok || s.Resources == nil {
			continue
		}
		v := valuesOf(*s.Resources)
		if s.AllocatedResources != nil {
			v.CPURequest, v.MemoryRequest = valuesOf(corev1.ResourceRequirements{Requests: s.AllocatedResources}).CPURequest,
				valuesOf(corev1.ResourceRequirements{Requests: s.AllocatedResources}).MemoryRequest
		}
		// A value can't be removed again.
		v = filled(v, have[s.Name])
		if !equal(v, have[s.Name]) {
			out[s.Name] = v
		}
	}
	return out
}

// resizedAt returns when the agent has changed the pod last, and when somebody else has.
func resizedAt(p *corev1.Pod) (own, others time.Time) {
	for _, f := range p.ManagedFields {
		if f.Subresource != "resize" || f.Time == nil || f.FieldsV1 == nil || !bytes.Contains(f.FieldsV1.GetRawBytes(), []byte(`"f:resources"`)) {
			continue
		}
		if f.Manager == fieldManager {
			own = latest(own, f.Time.Time)
		} else {
			others = latest(others, f.Time.Time)
		}
	}
	return own, others
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func condition(p *corev1.Pod, t corev1.PodConditionType) *corev1.PodCondition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == t {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

func ready(p *corev1.Pod) bool {
	c := condition(p, corev1.PodReady)
	return p.Status.Phase == corev1.PodRunning && c != nil && c.Status == corev1.ConditionTrue
}
