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

// MemoryLimitPolicy says how the recommended memory limit is derived from
// the recommended memory request.
// +kubebuilder:validation:Enum=limit-equals-request;request-plus-headroom
type MemoryLimitPolicy string

const (
	// MemoryLimitEqualsRequest sets the memory limit to the memory request.
	MemoryLimitEqualsRequest MemoryLimitPolicy = "limit-equals-request"
	// MemoryLimitRequestPlusHeadroom sets the memory limit to the memory
	// request plus memoryHeadroomPercent.
	MemoryLimitRequestPlusHeadroom MemoryLimitPolicy = "request-plus-headroom"
)

// CPULimitPolicy says whether and how a cpu limit is recommended.
// +kubebuilder:validation:Enum=no-limit;limit-ratio
type CPULimitPolicy string

const (
	// CPUNoLimit recommends no cpu limit.
	CPUNoLimit CPULimitPolicy = "no-limit"
	// CPULimitRatio sets the cpu limit to the cpu request times cpuLimitRatio.
	CPULimitRatio CPULimitPolicy = "limit-ratio"
)

// Defaults of RecommendationPolicy.
const (
	DefaultMemoryLimitPolicy       = MemoryLimitEqualsRequest
	DefaultCPULimitPolicy          = CPUNoLimit
	DefaultMemoryHeadroomPercent   = 25
	DefaultCPULimitRatio           = "2"
	DefaultMemoryRequestPercentile = 95
)

// LimitPolicy controls how the recommended limits are derived from the
// recommended requests. A namespace LimitRange always takes precedence.
type LimitPolicy struct {
	// Memory is the memory limit policy: limit-equals-request (default) or
	// request-plus-headroom.
	// +optional
	Memory MemoryLimitPolicy `json:"memory,omitempty"`

	// MemoryHeadroomPercent is added to the memory request to get the memory
	// limit under request-plus-headroom. Defaults to 25.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000
	// +optional
	MemoryHeadroomPercent *int32 `json:"memoryHeadroomPercent,omitempty"`

	// CPU is the cpu limit policy: no-limit (default) or limit-ratio.
	// +optional
	CPU CPULimitPolicy `json:"cpu,omitempty"`

	// CPULimitRatio is the cpu limit as a multiple of the cpu request under
	// limit-ratio, for example "2" or "1.5". Defaults to 2; values below 1
	// are treated as 1.
	// +optional
	CPULimitRatio *resource.Quantity `json:"cpuLimitRatio,omitempty"`
}

// RuntimeMemoryCapPolicy controls the detection of runtime heap and memory
// caps (Node.js --max-old-space-size, JVM -Xmx, GOMEMLIMIT) in the pod
// template. The memory limit is never recommended below a detected cap
// plus the overhead.
type RuntimeMemoryCapPolicy struct {
	// Enabled turns the detection on. Defaults to true.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// OverheadPercent is the share of the detected cap added for memory the
	// runtime uses outside it (stacks, code, native buffers). Defaults to 25
	// for Node.js and JVM heaps and to 10 for GOMEMLIMIT, which already
	// covers the whole Go runtime.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000
	// +optional
	OverheadPercent *int32 `json:"overheadPercent,omitempty"`

	// MinOverhead is the smallest overhead added to a detected cap. Defaults
	// to 64Mi for Node.js, 128Mi for the JVM and 32Mi for Go.
	// +optional
	MinOverhead *resource.Quantity `json:"minOverhead,omitempty"`
}

// RecommendationPolicy controls the recommended limits, the memory request
// percentile and the runtime memory cap guard.
type RecommendationPolicy struct {
	// Limits is the limit policy.
	// +optional
	Limits *LimitPolicy `json:"limits,omitempty"`

	// MemoryRequestPercentile is the percentile of the busiest pod's memory
	// working set the memory request is sized from and never drops below
	// (memory is not compressible, so the average over pods is not used).
	// Defaults to 95.
	// +kubebuilder:validation:Minimum=50
	// +kubebuilder:validation:Maximum=100
	// +optional
	MemoryRequestPercentile *int32 `json:"memoryRequestPercentile,omitempty"`

	// RuntimeMemoryCap controls the runtime memory cap guard.
	// +optional
	RuntimeMemoryCap *RuntimeMemoryCapPolicy `json:"runtimeMemoryCap,omitempty"`
}
