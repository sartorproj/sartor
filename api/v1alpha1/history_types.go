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

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RecommendationPoint is the recommendation of one UTC day: the requests of
// one pod if the recommendation were applied, summed over the containers of
// the day's last analysis.
type RecommendationPoint struct {
	// Time is when the day's last analysis was performed.
	Time metav1.Time `json:"time"`

	// Replicas is the target workload's desired replica count at that
	// analysis. Unset when the metrics backend did not report it.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// PodSecondsPerDay is lastAnalysis.podSecondsPerDay at the same time as
	// Replicas, for pods that run to completion.
	// +kubebuilder:validation:Minimum=0
	// +optional
	PodSecondsPerDay *int64 `json:"podSecondsPerDay,omitempty"`

	// CPURequestMilli is the CPU request per pod in millicores. A container
	// without a recommended request counts at its current one; unset when a
	// container has neither.
	// +optional
	CPURequestMilli *int64 `json:"cpuRequestMilli,omitempty"`

	// MemoryRequestMiB is the memory request per pod in MiB, rounded up. A
	// container without a recommended request counts at its current one;
	// unset when a container has neither.
	// +optional
	MemoryRequestMiB *int64 `json:"memoryRequestMiB,omitempty"`
}
