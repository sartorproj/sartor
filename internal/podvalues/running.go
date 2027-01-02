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

package podvalues

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// Why a running container can't get a value.
const (
	// LessMemory can end a running container.
	LessMemory = "a running pod can't be given less memory safely"
	// Restarts means that the container asks for a restart when the value changes.
	Restarts = "the resizePolicy of the container restarts it for that"
	// Removes means that a value would have to go, which the API doesn't allow.
	Removes = "a value can't be removed from a running pod"
	// OtherClass means that the QoS class of the pod would be another one.
	OtherClass = "it would change the QoS class of the pod"
)

func request(v autoscalingv1alpha1.AppliedValues, name corev1.ResourceName) (request, limit *resource.Quantity) {
	if name == corev1.ResourceCPU {
		return v.CPURequest, v.CPULimit
	}
	return v.MemoryRequest, v.MemoryLimit
}

func sameValue(a, b *resource.Quantity) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Cmp(*b) == 0
}

// InPlace returns why a container that runs with from can't be given what to has of cpu or memory
// without a restart, or "" when it can.
func InPlace(c *corev1.Container, name corev1.ResourceName, from, to autoscalingv1alpha1.AppliedValues) string {
	oldRequest, oldLimit := request(from, name)
	newRequest, newLimit := request(to, name)
	if sameValue(oldRequest, newRequest) && sameValue(oldLimit, newLimit) {
		return ""
	}
	less := func(old, now *resource.Quantity) bool { return old != nil && now != nil && now.Cmp(*old) < 0 }
	switch {
	case oldRequest != nil && newRequest == nil || oldLimit != nil && newLimit == nil:
		return Removes
	case name == corev1.ResourceMemory && (less(oldRequest, newRequest) || less(oldLimit, newLimit) || oldLimit == nil && newLimit != nil):
		return LessMemory
	case RestartsFor(c, name):
		return Restarts
	}
	return ""
}

// RestartsFor tells whether a change of this resource restarts the container.
func RestartsFor(c *corev1.Container, name corev1.ResourceName) bool {
	return slices.ContainsFunc(c.ResizePolicy, func(p corev1.ContainerResizePolicy) bool {
		return p.ResourceName == name && p.RestartPolicy == corev1.RestartContainer
	})
}

// QoS returns the class of a pod whose containers have other values, by name. Init containers count
// too, also those that keep running. Kubernetes never lets the class of a pod change, and takes a limit
// as the request that isn't there.
func QoS(spec *corev1.PodSpec, other map[string]autoscalingv1alpha1.AppliedValues) corev1.PodQOSClass {
	set := func(q *resource.Quantity) bool { return q != nil && !q.IsZero() }
	guaranteed, any := true, false
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		v, ok := other[c.Name]
		if !ok {
			v = Of(c.Resources)
		}
		for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			r, l := request(v, name)
			if r == nil {
				r = l
			}
			any = any || set(r) || set(l)
			guaranteed = guaranteed && set(l) && sameValue(r, l)
		}
	}
	switch {
	case !any:
		return corev1.PodQOSBestEffort
	case guaranteed:
		return corev1.PodQOSGuaranteed
	}
	return corev1.PodQOSBurstable
}

// Of returns what a container has.
func Of(r corev1.ResourceRequirements) autoscalingv1alpha1.AppliedValues {
	get := func(l corev1.ResourceList, name corev1.ResourceName) *resource.Quantity {
		if q, ok := l[name]; ok {
			return &q
		}
		return nil
	}
	return autoscalingv1alpha1.AppliedValues{
		CPURequest: get(r.Requests, corev1.ResourceCPU), CPULimit: get(r.Limits, corev1.ResourceCPU),
		MemoryRequest: get(r.Requests, corev1.ResourceMemory), MemoryLimit: get(r.Limits, corev1.ResourceMemory),
	}
}
