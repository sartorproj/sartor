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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AnalysisConfidence tells how far the measured usage can be trusted to
// represent the workload.
type AnalysisConfidence struct {
	// Score is 100 minus the impact of every reason, and at least 0.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	Score int32 `json:"score"`

	// Level is high from a score of 80, medium from 50 and low below. Sartor
	// does not lower requests or limits by itself while it is low.
	Level ConfidenceLevel `json:"level"`

	// Reasons are what lowered the score, the largest impact first. Empty
	// when nothing did.
	// +listType=atomic
	// +optional
	Reasons []ConfidenceReason `json:"reasons,omitempty"`

	// Windows holds the usage over the analysis window and, when it could be
	// read, over the longer window it was compared with.
	// +listType=atomic
	// +optional
	Windows []WindowUsage `json:"windows,omitempty"`
}

// ConfidenceLevel groups the confidence scores.
// +kubebuilder:validation:Enum=high;medium;low
type ConfidenceLevel string

const (
	ConfidenceHigh   ConfidenceLevel = "high"
	ConfidenceMedium ConfidenceLevel = "medium"
	ConfidenceLow    ConfidenceLevel = "low"
)

// Codes of a ConfidenceReason.
const (
	// ConfidenceShortHistory means that the usage does not go back far enough.
	ConfidenceShortHistory = "ShortHistory"
	// ConfidenceRecentRollout means that much of the usage is from pods of an
	// earlier version.
	ConfidenceRecentRollout = "RecentRollout"
	// ConfidenceShortLivedPods means that most pods lived for less than an hour.
	ConfidenceShortLivedPods = "ShortLivedPods"
	// ConfidenceQuietWindow means that the usage was higher before the
	// analysis window.
	ConfidenceQuietWindow = "QuietWindow"
	// ConfidenceWindowsDisagree means that the usage in the analysis window is
	// far above the usage before it.
	ConfidenceWindowsDisagree = "WindowsDisagree"
	// ConfidenceMissingSignals means that something could not be read.
	ConfidenceMissingSignals = "MissingSignals"

	// ConfidenceFewRuns means that too few runs were measured completely.
	ConfidenceFewRuns = "FewRuns"
	// ConfidenceRunsWithoutSamples means that some runs were too short to be
	// measured.
	ConfidenceRunsWithoutSamples = "RunsWithoutSamples"
	// ConfidenceFailedRuns means that some runs failed.
	ConfidenceFailedRuns = "FailedRuns"
	// ConfidenceEarlierRuns means that a run before the last ones used more.
	ConfidenceEarlierRuns = "EarlierRunsHigher"
)

// ConfidenceReason is one thing that lowered the confidence.
type ConfidenceReason struct {
	// Code identifies the reason: ShortHistory, RecentRollout, ShortLivedPods,
	// QuietWindow, WindowsDisagree or MissingSignals, and for pods that run to
	// completion FewRuns, RunsWithoutSamples, FailedRuns or EarlierRunsHigher.
	// More may be added.
	Code string `json:"code"`

	// Message names the evidence.
	Message string `json:"message"`

	// Impact is the number of points this took off the score.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	Impact int32 `json:"impact"`
}

// WindowUsage is the usage over one window that ends at the analysis.
type WindowUsage struct {
	// Window is the length of the window.
	Window metav1.Duration `json:"window"`

	// DataFrom is the first usage sample in the window, of the container whose
	// usage starts last. Unset when unknown.
	// +optional
	DataFrom *metav1.Time `json:"dataFrom,omitempty"`

	// Containers holds the usage of each analyzed container.
	// +listType=atomic
	// +optional
	Containers []ContainerWindowUsage `json:"containers,omitempty"`
}

// ContainerWindowUsage is the usage of the busiest pod's container over a
// window. An absent value is unknown.
type ContainerWindowUsage struct {
	// Name is the container name.
	Name string `json:"name"`

	// +optional
	P95CPU *resource.Quantity `json:"p95CPU,omitempty"`
	// +optional
	P99CPU *resource.Quantity `json:"p99CPU,omitempty"`
	// +optional
	P95Memory *resource.Quantity `json:"p95Memory,omitempty"`
	// +optional
	P99Memory *resource.Quantity `json:"p99Memory,omitempty"`
}
