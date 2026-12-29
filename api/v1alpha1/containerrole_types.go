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

package v1alpha1

// ContainerRole tells an init container from the other containers of a pod.
// +kubebuilder:validation:Enum=Init;Sidecar
type ContainerRole string

const (
	// ContainerRoleInit is an init container that ends before the containers
	// of the pod start.
	ContainerRoleInit ContainerRole = "Init"
	// ContainerRoleSidecar is an init container with restartPolicy Always,
	// which runs as long as the pod.
	ContainerRoleSidecar ContainerRole = "Sidecar"
)

// WritesRole reports whether the recommendation for a container of this role is
// written to Git.
func (t *Tailoring) WritesRole(role ContainerRole) bool {
	return role == "" || role == ContainerRoleSidecar && t.Spec.WriteBack.IncludeInitContainers
}
