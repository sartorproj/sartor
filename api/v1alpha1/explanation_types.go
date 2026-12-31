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

	// Role is set for init containers, as in the recommendation.
	// +optional
	Role ContainerRole `json:"role,omitempty"`

	CPU    ResourceExplanation `json:"cpu"`
	Memory ResourceExplanation `json:"memory"`

	// RuntimeMemoryCaps are the runtime heap and memory caps found in the
	// container's command, args and environment.
	// +optional
	RuntimeMemoryCaps []RuntimeMemoryCap `json:"runtimeMemoryCaps,omitempty"`

	// Guards lists the guards that applied to this container's values.
	// +optional
	Guards []AppliedGuard `json:"guards,omitempty"`

	// Warnings need attention, for example a runtime cap that must be
	// lowered together with the memory limit or a setting Sartor could not
	// read.
	// +optional
	Warnings []string `json:"warnings,omitempty"`
}

// GuardKind names a guard that protects a recommended value.
// +kubebuilder:validation:Enum=PeakPodMemory;ObservedPeak;RuntimeMemoryCap;Autoscaler;LimitRange;NodeAllocatable;OOMHistory;CPUThrottling;ScalingTarget
type GuardKind string

const (
	// GuardPeakPodMemory keeps the memory request at least at the configured
	// percentile of the busiest pod's working set.
	GuardPeakPodMemory GuardKind = "PeakPodMemory"
	// GuardObservedPeak keeps the memory limit at least at the busiest pod's
	// P99 working set.
	GuardObservedPeak GuardKind = "ObservedPeak"
	// GuardRuntimeMemoryCap keeps the memory limit at least at a runtime
	// heap or memory cap plus overhead.
	GuardRuntimeMemoryCap GuardKind = "RuntimeMemoryCap"
	// GuardAutoscaler keeps a request from pushing the estimated utilization
	// past a horizontal autoscaler's Utilization target.
	GuardAutoscaler GuardKind = "Autoscaler"
	// GuardLimitRange keeps values within the namespace LimitRanges.
	GuardLimitRange GuardKind = "LimitRange"
	// GuardNodeAllocatable keeps the memory request schedulable on the
	// largest node.
	GuardNodeAllocatable GuardKind = "NodeAllocatable"
	// GuardOOMHistory keeps the memory of an OOM-killed container at least at
	// its current values. Write-back never lowers them.
	GuardOOMHistory GuardKind = "OOMHistory"
	// GuardCPUThrottling keeps the CPU of a throttled container at least at
	// its current values. Write-back never lowers them.
	GuardCPUThrottling GuardKind = "CPUThrottling"
	// GuardScalingTarget keeps a limit above the fixed usage at which a
	// horizontal autoscaler adds pods, but not above the current limit.
	GuardScalingTarget GuardKind = "ScalingTarget"
)

// AppliedGuard is a guard that was in effect for one resource of a container.
type AppliedGuard struct {
	// Guard is the kind of guard.
	Guard GuardKind `json:"guard"`

	// Resource is cpu or memory.
	Resource string `json:"resource"`

	// Clamped is true when the guard changed a recommended value.
	Clamped bool `json:"clamped"`

	// Message explains what the guard checked or changed.
	Message string `json:"message"`
}

// RuntimeMemoryCap is a runtime heap or memory cap set in the pod template.
type RuntimeMemoryCap struct {
	// Runtime is nodejs, jvm, go or postgresql.
	Runtime string `json:"runtime"`

	// Setting is the flag or variable as written, for example
	// "--max-old-space-size=4096" or "GOMEMLIMIT=900MiB".
	Setting string `json:"setting"`

	// Source is where the setting was found, for example "args",
	// "command" or "env NODE_OPTIONS".
	Source string `json:"source"`

	// Cap is the cap in bytes.
	Cap resource.Quantity `json:"cap"`

	// MinimumLimit is the cap plus the overhead: the lowest memory limit
	// Sartor recommends for the container.
	MinimumLimit resource.Quantity `json:"minimumLimit"`
}

// AppliedPolicy is the effective recommendation policy of an analysis.
type AppliedPolicy struct {
	// MemoryLimit is the memory limit policy.
	MemoryLimit MemoryLimitPolicy `json:"memoryLimit"`

	// MemoryHeadroomPercent is set under request-plus-headroom.
	// +optional
	MemoryHeadroomPercent *int32 `json:"memoryHeadroomPercent,omitempty"`

	// CPULimit is the cpu limit policy.
	CPULimit CPULimitPolicy `json:"cpuLimit"`

	// CPULimitRatio is set under limit-ratio.
	// +optional
	CPULimitRatio string `json:"cpuLimitRatio,omitempty"`

	// MemoryRequestPercentile is the percentile of the busiest pod's memory
	// working set the memory request is sized from.
	MemoryRequestPercentile int32 `json:"memoryRequestPercentile"`

	// RuntimeMemoryCap is enabled, disabled, or unavailable when the pod
	// template is not read (metrics-only workload source).
	RuntimeMemoryCap string `json:"runtimeMemoryCap"`

	// Source says where the policy was configured: default, Atelier,
	// Tailoring, or Atelier+Tailoring.
	Source string `json:"source"`
}

// LimitRangeConstraints are the Container constraints of the namespace's
// LimitRanges, combined into the strictest of each.
type LimitRangeConstraints struct {
	// Names are the LimitRanges with Container constraints on cpu or memory.
	Names []string `json:"names"`

	// Min is the highest minimum of each resource.
	// +optional
	Min *ResourceValues `json:"min,omitempty"`

	// Max is the lowest maximum of each resource.
	// +optional
	Max *ResourceValues `json:"max,omitempty"`

	// Default is the default limit admission applies to a container that
	// sets none.
	// +optional
	Default *ResourceValues `json:"default,omitempty"`

	// MaxLimitRequestRatio is the lowest maximum limit to request ratio of
	// each resource.
	// +optional
	MaxLimitRequestRatio *ResourceValues `json:"maxLimitRequestRatio,omitempty"`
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

	// Policy is the effective recommendation policy.
	// +optional
	Policy *AppliedPolicy `json:"policy,omitempty"`

	// LimitRange holds the namespace LimitRange constraints the
	// recommendation satisfies; write-back enforces them too.
	// +optional
	LimitRange *LimitRangeConstraints `json:"limitRange,omitempty"`
}
