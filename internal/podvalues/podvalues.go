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

// Package podvalues knows what Kubernetes makes of the CPU and memory in a pod template.
package podvalues

import (
	"cmp"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// Defaulted returns what a container of a new pod gets when its template has v: Kubernetes takes
// the limit for a missing request, and fills in the rest from the LimitRanges of the namespace.
// The server and the agent have to agree about it, so both use this.
func Defaulted(v autoscalingv1alpha1.AppliedValues, ranges []corev1.LimitRange) autoscalingv1alpha1.AppliedValues {
	v = *v.DeepCopy()
	fill := func(to **resource.Quantity, l corev1.ResourceList, name corev1.ResourceName) {
		if q, ok := l[name]; ok && *to == nil {
			*to = new(q.DeepCopy())
		}
	}
	same := func(to **resource.Quantity, limit *resource.Quantity) {
		if *to == nil && limit != nil {
			*to = new(limit.DeepCopy())
		}
	}
	same(&v.CPURequest, v.CPULimit)
	same(&v.MemoryRequest, v.MemoryLimit)
	ranges = slices.Clone(ranges)
	slices.SortFunc(ranges, func(a, b corev1.LimitRange) int { return cmp.Compare(a.Name, b.Name) })
	for _, r := range ranges {
		for _, l := range r.Spec.Limits {
			if l.Type != corev1.LimitTypeContainer {
				continue
			}
			fill(&v.CPURequest, l.DefaultRequest, corev1.ResourceCPU)
			fill(&v.MemoryRequest, l.DefaultRequest, corev1.ResourceMemory)
			fill(&v.CPULimit, l.Default, corev1.ResourceCPU)
			fill(&v.MemoryLimit, l.Default, corev1.ResourceMemory)
		}
	}
	return v
}

// WithDefaults returns a copy of the spec of a pod template with what Defaulted gives each container.
func WithDefaults(spec *corev1.PodSpec, ranges []corev1.LimitRange) *corev1.PodSpec {
	spec = spec.DeepCopy()
	for _, list := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range list {
			r, v := &list[i].Resources, Defaulted(Of(list[i].Resources), ranges)
			set := func(to *corev1.ResourceList, name corev1.ResourceName, q *resource.Quantity) {
				if q == nil {
					return
				}
				if *to == nil {
					*to = corev1.ResourceList{}
				}
				(*to)[name] = *q
			}
			set(&r.Requests, corev1.ResourceCPU, v.CPURequest)
			set(&r.Requests, corev1.ResourceMemory, v.MemoryRequest)
			set(&r.Limits, corev1.ResourceCPU, v.CPULimit)
			set(&r.Limits, corev1.ResourceMemory, v.MemoryLimit)
		}
	}
	return spec
}

// Missing returns the names of the values that want has and v hasn't.
func Missing(v, want autoscalingv1alpha1.AppliedValues) (names []string) {
	for _, x := range []struct {
		name      string
		have, all *resource.Quantity
	}{
		{"cpu request", v.CPURequest, want.CPURequest}, {"cpu limit", v.CPULimit, want.CPULimit},
		{"memory request", v.MemoryRequest, want.MemoryRequest}, {"memory limit", v.MemoryLimit, want.MemoryLimit},
	} {
		if x.have == nil && x.all != nil {
			names = append(names, x.name)
		}
	}
	return names
}
