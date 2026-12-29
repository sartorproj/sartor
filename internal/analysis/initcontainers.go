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
	"slices"
	"sort"

	corev1 "k8s.io/api/core/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// RoleOf returns the role of an init container.
func RoleOf(c *corev1.Container) autoscalingv1alpha1.ContainerRole {
	if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
		return autoscalingv1alpha1.ContainerRoleSidecar
	}
	return autoscalingv1alpha1.ContainerRoleInit
}

// CurrentResources returns the cpu and memory requests and limits of a container.
func CurrentResources(c *corev1.Container) autoscalingv1alpha1.ResourceRequirements {
	convert := func(list corev1.ResourceList) *autoscalingv1alpha1.ResourceValues {
		if list == nil {
			return nil
		}
		v := &autoscalingv1alpha1.ResourceValues{}
		if q, ok := list[corev1.ResourceCPU]; ok {
			v.CPU = &q
		}
		if q, ok := list[corev1.ResourceMemory]; ok {
			v.Memory = &q
		}
		return v
	}
	return autoscalingv1alpha1.ResourceRequirements{Requests: convert(c.Resources.Requests), Limits: convert(c.Resources.Limits)}
}

// IncludeSidecars treats the native sidecars like the other containers, for a
// Tailoring that writes them to Git.
func (v *WorkloadView) IncludeSidecars() {
	for i := range v.InitContainers {
		c := &v.InitContainers[i]
		if RoleOf(c) != autoscalingv1alpha1.ContainerRoleSidecar {
			continue
		}
		v.Current[c.Name] = CurrentResources(c)
		v.Containers = append(slices.Clip(v.Containers), *c)
	}
}

// Resources returns the current requests and limits of a container or init
// container, and whether the workload has it.
func (v *WorkloadView) Resources(name string) (autoscalingv1alpha1.ResourceRequirements, bool) {
	if r, ok := v.Current[name]; ok {
		return r, true
	}
	for i := range v.InitContainers {
		if v.InitContainers[i].Name == name {
			return CurrentResources(&v.InitContainers[i]), true
		}
	}
	return autoscalingv1alpha1.ResourceRequirements{}, false
}

// reportInitContainers adds the role and the current values of the init
// containers to the result, and an explanation for those without usage samples.
func reportInitContainers(result *autoscalingv1alpha1.AnalysisResult, initContainers []corev1.Container, excluded []string) {
	for i := range initContainers {
		c := &initContainers[i]
		role := RoleOf(c)
		for j := range result.Containers {
			if r := &result.Containers[j]; r.Name == c.Name {
				r.Role, r.Current = role, CurrentResources(c)
			}
		}
		if result.Explanation == nil {
			continue
		}
		at := slices.IndexFunc(result.Explanation.Containers, func(e autoscalingv1alpha1.ContainerExplanation) bool { return e.Name == c.Name })
		if at < 0 {
			at = len(result.Explanation.Containers)
			result.Explanation.Containers = append(result.Explanation.Containers, unmeasured(c.Name, excluded))
		}
		result.Explanation.Containers[at].Role = role
	}
	if len(initContainers) > 0 && result.Explanation != nil {
		sort.Slice(result.Explanation.Containers, func(i, j int) bool {
			return result.Explanation.Containers[i].Name < result.Explanation.Containers[j].Name
		})
	}
}
