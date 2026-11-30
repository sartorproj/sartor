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

import "k8s.io/apimachinery/pkg/api/resource"

// StepBasis says what the output of a calculation step is based on.
// +kubebuilder:validation:Enum=total;averagePerPod;busiestPod;rule
type StepBasis string

const (
	// StepBasisTotal is usage summed over all pods of the workload.
	StepBasisTotal StepBasis = "total"
	// StepBasisAveragePerPod is usage summed over all pods divided by a
	// replica count.
	StepBasisAveragePerPod StepBasis = "averagePerPod"
	// StepBasisBusiestPod is the usage of the busiest pod at each point in
	// time (the per-step maximum over pods).
	StepBasisBusiestPod StepBasis = "busiestPod"
	// StepBasisRule is a value set by a rule (safety rail, quota, maximum
	// change, OOM floor, ...) rather than by usage.
	StepBasisRule StepBasis = "rule"
)

// Units of step values.
const (
	StepUnitMillicores = "millicores"
	StepUnitBytes      = "bytes"
	StepUnitPercent    = "percent"
	StepUnitReplicas   = "replicas"
)

// StepValue is a number used or produced by a calculation step.
type StepValue struct {
	// Name identifies an input, for example usage or typicalReplicas.
	// +optional
	Name string `json:"name,omitempty"`

	// Value is a decimal number in Unit, for example "39" or "433.333".
	Value string `json:"value"`

	// Unit is millicores, bytes, percent or replicas.
	Unit string `json:"unit"`
}

// CalculationStep is one step of the calculation of a recommended value.
type CalculationStep struct {
	// Key identifies the kind of step, for example p95, requestsBuffer,
	// divideByReplicas or minCPU.
	Key string `json:"key"`

	// Label describes the step in plain English.
	Label string `json:"label"`

	// Basis says what the output is based on.
	Basis StepBasis `json:"basis"`

	// Inputs are the values the step used.
	// +optional
	Inputs []StepValue `json:"inputs,omitempty"`

	// Output is the value the step produced.
	Output StepValue `json:"output"`
}

// ValueDerivation is how one recommended value was calculated.
type ValueDerivation struct {
	// Value is the recommended value. Unset when none is recommended.
	// +optional
	Value *resource.Quantity `json:"value,omitempty"`

	// Steps are the calculation steps in the order they ran; the output of
	// the last step is Value.
	// +optional
	Steps []CalculationStep `json:"steps,omitempty"`

	// Reason explains why no value is recommended.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// ResourceExplanation is how the request and limit of one resource were
// calculated.
type ResourceExplanation struct {
	Request ValueDerivation `json:"request"`
	Limit   ValueDerivation `json:"limit"`

	// Reason explains how the workload's autoscalers affected the request
	// (status.scaling); empty without autoscalers.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// ContainerExplanation is how the recommendation of one container was
// calculated.
type ContainerExplanation struct {
	// Name is the container name.
	Name string `json:"name"`

	CPU    ResourceExplanation `json:"cpu"`
	Memory ResourceExplanation `json:"memory"`
}

// ControllerKind is the kind of autoscaler that controls a resource.
// +kubebuilder:validation:Enum=hpa;vpa;keda;none
type ControllerKind string

const (
	ControllerKindHPA  ControllerKind = "hpa"
	ControllerKindVPA  ControllerKind = "vpa"
	ControllerKindKEDA ControllerKind = "keda"
	ControllerKindNone ControllerKind = "none"
)

// ControllerRef describes the autoscaler that controls, or is suggested to
// control, one resource of a workload.
type ControllerRef struct {
	// Kind is hpa, vpa, keda or none.
	Kind ControllerKind `json:"kind"`

	// Name is the autoscaler name; empty for a suggestion or none.
	// +optional
	Name string `json:"name,omitempty"`

	// Metric is what a horizontal autoscaler scales on for this resource,
	// for example "cpu Utilization" or "cpu AverageValue".
	// +optional
	Metric string `json:"metric,omitempty"`

	// TargetUtilization is the Utilization target in percent of the
	// requests, when the metric has one.
	// +optional
	TargetUtilization *int32 `json:"targetUtilization,omitempty"`

	// UpdateMode is the VPA update mode (Off, Initial, Recreate, Auto, ...).
	// +optional
	UpdateMode string `json:"updateMode,omitempty"`

	// ControlledResources are the resources a VPA controls.
	// +optional
	ControlledResources []string `json:"controlledResources,omitempty"`

	// Containers lists the containers a VPA controls this resource of,
	// when it does not control it for all of them.
	// +optional
	Containers []string `json:"containers,omitempty"`
}

// FitEvidence is the usage pattern an autoscaling suggestion is based on.
type FitEvidence struct {
	// PeakToBaseline is the highest ratio of the P99 to the P50 usage of
	// the busiest pod over the containers, as a decimal string such as
	// "1.40". For memory it is the memory variability. Unset when unknown.
	// +optional
	PeakToBaseline string `json:"peakToBaseline,omitempty"`

	// Container is the container with that ratio.
	// +optional
	Container string `json:"container,omitempty"`

	// SpikeThreshold is the ratio from which usage counts as spiky.
	// +optional
	SpikeThreshold string `json:"spikeThreshold,omitempty"`

	// Steady is true when no container's usage is spiky, false when one is,
	// and unset when it is not known.
	// +optional
	Steady *bool `json:"steady,omitempty"`
}

// ResourceFit is the autoscaling advice for one resource.
type ResourceFit struct {
	CurrentController   ControllerRef `json:"currentController"`
	SuggestedController ControllerRef `json:"suggestedController"`

	// Change is true when the suggested controller differs from the current one.
	Change bool `json:"change"`

	// Reason explains the suggestion in one sentence.
	Reason string `json:"reason"`

	// +optional
	Evidence FitEvidence `json:"evidence,omitempty"`
}

// AutoscalingFit is advice on which autoscaler suits each resource of the
// workload. It is advice only: Sartor never creates or modifies
// autoscalers.
type AutoscalingFit struct {
	// Rule names the rule that produced the suggestion; noChange when no
	// rule suggests a change.
	Rule string `json:"rule"`

	CPU    ResourceFit `json:"cpu"`
	Memory ResourceFit `json:"memory"`
}

// RecommendationExplanation records how the last recommendation was
// calculated.
type RecommendationExplanation struct {
	// Strategy is the strategy that produced the per-pod recommendation.
	// +optional
	Strategy string `json:"strategy,omitempty"`

	// Containers explains every analysed container, sorted by name.
	// +optional
	Containers []ContainerExplanation `json:"containers,omitempty"`

	// AutoscalingFit is advice on the autoscalers of the workload.
	// +optional
	AutoscalingFit *AutoscalingFit `json:"autoscalingFit,omitempty"`
}
