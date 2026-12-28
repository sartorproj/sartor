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

package metrics

import "k8s.io/apimachinery/pkg/api/resource"

// ResourceValues holds CPU and memory quantities; nil means not set.
type ResourceValues struct {
	CPU    *resource.Quantity
	Memory *resource.Quantity
}

// ContainerResources holds a container's requests and limits.
type ContainerResources struct {
	Requests ResourceValues
	Limits   ResourceValues
}

// HPAInfo is a HorizontalPodAutoscaler that targets the workload.
type HPAInfo struct {
	Name string
	// UtilizationResources are the resources (cpu, memory) with a Utilization target.
	UtilizationResources []string
	// UtilizationTargets maps those resources to their target in percent.
	UtilizationTargets map[string]int32
	// OtherMetrics lists the other target metrics as "name type"
	// (for example "queue_length value").
	OtherMetrics []string
	// MinReplicas and MaxReplicas are nil when not reported.
	MinReplicas, MaxReplicas *int32
	// ScaledObject is the KEDA ScaledObject that owns the HPA, when the
	// scaledobject.keda.sh/name label is exposed by kube-state-metrics.
	ScaledObject string
}

// VPAInfo is a VerticalPodAutoscaler that targets the workload.
type VPAInfo struct {
	Name       string
	UpdateMode string
	// MinAllowed and MaxAllowed hold the container policy bounds by
	// container name ("*" for the default policy), when kube-state-metrics
	// exposes them.
	MinAllowed, MaxAllowed map[string]ResourceValues
}

// Quota is the first ResourceQuota (by name) of the namespace.
type Quota struct {
	Name        string
	CPULimit    *resource.Quantity
	MemoryLimit *resource.Quantity
}

// LimitRangeInfo holds the Container constraints of a LimitRange on cpu
// and memory. Ratio values are plain numbers (for example 2).
type LimitRangeInfo struct {
	Name                 string
	Min, Max, Default    ResourceValues
	MaxLimitRequestRatio ResourceValues
}

// WorkloadState is what kube-state-metrics reports about a workload.
type WorkloadState struct {
	// Exists is true when the workload object exists (even with no pods).
	Exists bool
	// Pods is the number of Pending or Running pods owned by the workload.
	Pods int
	// Containers holds the requests and limits reported by those pods.
	Containers map[string]ContainerResources
	// Disagreeing lists containers whose pods report different requests,
	// limits or container sets, e.g. during a rollout.
	Disagreeing []string
	// OOMKilled lists containers whose last termination was an OOM kill.
	OOMKilled []string
	// Quota is the namespace's first ResourceQuota, if any.
	Quota *Quota
	HPAs  []HPAInfo
	VPAs  []VPAInfo
	// Replicas is the desired replica count; nil when not reported.
	Replicas *int32
	// LimitRanges are the namespace's LimitRanges with Container
	// constraints on cpu or memory, by name.
	LimitRanges []LimitRangeInfo
}
