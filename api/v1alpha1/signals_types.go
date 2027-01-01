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

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ContainerSignals are the signs, over the analysis window, that a container
// ran short of CPU or memory. An absent value is unknown, never zero.
type ContainerSignals struct {
	// Name is the container name.
	Name string `json:"name"`

	// CPUThrottledPercent is the share of CPU scheduling periods in which the
	// container was throttled, over all pods. It is 0 for a container without
	// a CPU limit, which cannot be throttled; noCPULimit is true then.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	CPUThrottledPercent *int32 `json:"cpuThrottledPercent,omitempty"`

	// NoCPULimit is true when the container has no CPU limit, neither its own
	// nor a LimitRange default.
	// +optional
	NoCPULimit bool `json:"noCPULimit,omitempty"`

	// OOMKills is the number of OOM kills over all pods.
	// +kubebuilder:validation:Minimum=0
	// +optional
	OOMKills *int32 `json:"oomKills,omitempty"`

	// OOMKillsAtLeast is true when there can be more OOM kills than oomKills:
	// the container restarted several times in a short time, and not each time
	// because of memory.
	// +optional
	OOMKillsAtLeast bool `json:"oomKillsAtLeast,omitempty"`

	// LastOOMKill is the time of the latest OOM kill, to within five minutes,
	// or exact when the metrics tell it.
	// +optional
	LastOOMKill *metav1.Time `json:"lastOOMKill,omitempty"`

	// Restarts is the number of container restarts over all pods.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Restarts *int32 `json:"restarts,omitempty"`
}

// ProvisioningState compares what a workload requests with what it needs.
// +kubebuilder:validation:Enum=ok;overProvisioned;underProvisioned;unknown
type ProvisioningState string

const (
	// ProvisioningOK means the requests fit and no container ran short.
	ProvisioningOK ProvisioningState = "ok"
	// ProvisioningOver means a request can be lowered by at least
	// minChangePercent.
	ProvisioningOver ProvisioningState = "overProvisioned"
	// ProvisioningUnder means a container was OOM-killed or throttled, or a
	// request or memory limit has to rise by at least minChangePercent.
	ProvisioningUnder ProvisioningState = "underProvisioned"
	// ProvisioningUnknown means the requests fit, but OOM kills or throttling
	// could not be read for every container.
	ProvisioningUnknown ProvisioningState = "unknown"
)
