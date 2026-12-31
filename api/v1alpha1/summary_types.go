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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ConditionTypeAgentConnected tells, for a Tailoring with a summary, whether new
// results can arrive. It is False when the server refused the agent, or after 15
// minutes without a connection.
const ConditionTypeAgentConnected = "AgentConnected"

// ResultSummary is the short form of an analysis on a Sartor server.
type ResultSummary struct {
	// AnalyzedAt is when the server analyzed the workload.
	AnalyzedAt metav1.Time `json:"analyzedAt"`

	// ObservedGeneration is the metadata.generation of the spec that the
	// result is for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Confidence tells how far the values can be trusted, from 0 to 100.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	Confidence int32 `json:"confidence"`

	// Containers have the recommended values. A value that is absent is not
	// recommended.
	// +listType=map
	// +listMapKey=name
	// +optional
	Containers []ContainerSummary `json:"containers,omitempty"`
}

// ContainerSummary has the recommended values of one container.
type ContainerSummary struct {
	// Name is the name of the container.
	Name string `json:"name"`

	// Requests are the recommended requests.
	// +optional
	Requests corev1.ResourceList `json:"requests,omitempty"`

	// Limits are the recommended limits.
	// +optional
	Limits corev1.ResourceList `json:"limits,omitempty"`
}

// ConditionTypeHistoryImported tells that a Sartor server has taken over the
// history and the pull requests of the controller that ran in the cluster before.
// The last analysis of the controller was removed from the status then.
const ConditionTypeHistoryImported = "HistoryImported"
