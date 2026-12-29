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

// TargetKindState tells whether Tailorings can target a kind.
// +kubebuilder:validation:Enum=Active;NotInstalled;VersionNotServed;Forbidden;Disabled;Unknown
type TargetKindState string

// TargetKindStatus is the state of one kind besides Deployment, StatefulSet and
// DaemonSet.
type TargetKindStatus struct {
	// Definition is the name of the preset, or of the definition in the
	// configuration, that describes the kind.
	Definition string `json:"definition"`

	// Preset is true for a built-in definition.
	// +optional
	Preset bool `json:"preset,omitempty"`

	// Group is the API group of the kind.
	Group string `json:"group"`

	// Kind is the name of the kind.
	Kind string `json:"kind"`

	// Version is the API version that is read; empty when there is none.
	// +optional
	Version string `json:"version,omitempty"`

	// State is Active when resources of the kind can be read, NotInstalled when
	// the cluster doesn't have the kind, VersionNotServed when it has other
	// versions than the definition is for, Forbidden when the permission to read
	// it is missing, Disabled when the preset is turned off, and Unknown when
	// the check failed.
	State TargetKindState `json:"state"`

	// Message says what is wrong; empty when nothing is.
	// +optional
	Message string `json:"message,omitempty"`
}
