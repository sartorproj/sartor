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

import (
	"context"
	"slices"
	"time"
)

// GPUReader is implemented by sources that can tell how GPUs are used. It is
// optional: callers check for it with a type assertion.
type GPUReader interface {
	// GetGPUClusters returns the clusters that have GPU nodes, GPU requests or
	// GPU metrics.
	GetGPUClusters(ctx context.Context) (*GPUClusters, error)
	// GetGPUSnapshot returns the GPU nodes and workloads of one cluster. What
	// cannot be read is named in GPUSnapshot.Problems, never reported as zero.
	// It fails only when nothing can be read.
	GetGPUSnapshot(ctx context.Context, q GPUQuery) (*GPUSnapshot, error)
}

// GPUClusters are the clusters a source has GPU data of.
type GPUClusters struct {
	// Names are the values of the cluster label, sorted. Without a cluster
	// label it holds one empty name when there is GPU data.
	Names []string `json:"names"`
	// Unlabelled are the metric families that have series without the
	// configured cluster label, for example kube_node_info. Those series are
	// ignored.
	Unlabelled []string `json:"unlabelled,omitempty"`
}

// GPUQuery selects the cluster and the period of a GPUSnapshot.
type GPUQuery struct {
	// Cluster is the value of the source's cluster label; empty when the source
	// has none.
	Cluster string
	// Now is the end of the period.
	Now time.Time
	// Window is the analyzed period. Longer is the period it is compared with;
	// zero skips the comparison.
	Window, Longer time.Duration
}

// GPUSnapshot is all that is collected about the GPUs of one cluster. It holds
// facts only, no recommendations and no prices, and can be stored or sent as
// JSON.
type GPUSnapshot struct {
	Cluster       string    `json:"cluster"`
	CollectedAt   time.Time `json:"collectedAt"`
	WindowSeconds int64     `json:"windowSeconds"`
	// Nodes are the nodes with GPUs that exist at CollectedAt.
	Nodes []GPUNode `json:"nodes"`
	// Room is the free capacity of the nodes without GPUs that take any pod:
	// ready, schedulable and without taints. At most MaxNodeRoom nodes, those
	// with the most free memory first.
	Room []NodeRoom `json:"room"`
	// Workloads requested a GPU at any time in the window.
	Workloads []GPUWorkload `json:"workloads"`
	Problems  []GPUProblem  `json:"problems,omitempty"`
}

// MaxNodeRoom bounds GPUSnapshot.Room.
const MaxNodeRoom = 200

// GPUProblem is something that could not be read.
type GPUProblem struct {
	Code GPUProblemCode `json:"code"`
	// Detail names what it is about, for example a metric or a node.
	Detail string `json:"detail,omitempty"`
}

// GPUProblemCode tells what could not be read.
type GPUProblemCode string

const (
	// GPUProblemNoUsage: the cluster has GPU requests but no DCGM metrics.
	GPUProblemNoUsage GPUProblemCode = "noGPUMetrics"
	// GPUProblemNoPodLabels: there are DCGM metrics, but none name a pod.
	GPUProblemNoPodLabels GPUProblemCode = "noPodLabels"
	// GPUProblemNoRequests: kube_pod_container_resource_requests has no GPUs,
	// so the workloads are known from the DCGM metrics only.
	GPUProblemNoRequests GPUProblemCode = "noRequests"
	// GPUProblemNoOwners: kube_pod_owner is missing, so every pod is its own
	// workload.
	GPUProblemNoOwners GPUProblemCode = "noOwners"
	// GPUProblemNoNodes: kube_node_status_capacity or kube_pod_info is missing,
	// so it is unknown what else runs on a node.
	GPUProblemNoNodes GPUProblemCode = "noNodes"
	// GPUProblemNoNodeLabels: kube_node_labels has no instance type.
	GPUProblemNoNodeLabels GPUProblemCode = "noNodeLabels"
	// GPUProblemUnmatchedGPUs: GPUs were busy that belong to no known node.
	GPUProblemUnmatchedGPUs GPUProblemCode = "unmatchedGPUs"
	// GPUProblemMixedClusters: the series of several clusters are mixed.
	GPUProblemMixedClusters GPUProblemCode = "mixedClusters"
	// GPUProblemAPIMismatch: the nodes of the Kubernetes API are not those of
	// the metrics.
	GPUProblemAPIMismatch GPUProblemCode = "apiMismatch"
)

// Has reports whether the snapshot has a problem with the code.
func (s *GPUSnapshot) Has(code GPUProblemCode) bool {
	return slices.ContainsFunc(s.Problems, func(p GPUProblem) bool { return p.Code == code })
}

// GPUWorkloadRef identifies a workload across clusters.
type GPUWorkloadRef struct {
	Cluster   string `json:"cluster,omitempty"`
	Namespace string `json:"namespace"`
	// Kind is that of the topmost owner the metrics know, for example
	// Deployment or CronJob, or Pod.
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// GPUNodeRef identifies a node across clusters and replacements: another
// machine with the same name has another ID.
type GPUNodeRef struct {
	Cluster string `json:"cluster,omitempty"`
	Name    string `json:"name"`
	// ID is the provider ID, or else the system UUID; empty when unknown.
	ID string `json:"id,omitempty"`
}

// GPUNode is a node with GPUs. Zero values and empty strings are unknown.
type GPUNode struct {
	GPUNodeRef
	Created *time.Time `json:"created,omitempty"`
	// InstanceType, Region and NodePool are node labels.
	InstanceType string `json:"instanceType,omitempty"`
	Region       string `json:"region,omitempty"`
	NodePool     string `json:"nodePool,omitempty"`
	// Provider is aws, azure or gcp, from the provider ID.
	Provider string `json:"provider,omitempty"`
	// Model is the GPU model as the DCGM exporter or the node label names it.
	Model string `json:"model,omitempty"`
	// GPUs is the number of physical GPUs, Advertised that of the devices pods
	// can request: more than GPUs when they are shared or split.
	GPUs       int32 `json:"gpus,omitempty"`
	Advertised int32 `json:"advertised,omitempty"`
	Shared     bool  `json:"shared,omitempty"`
	MIG        bool  `json:"mig,omitempty"`
	// Capacity is that of the machine, Allocatable what pods can use.
	Capacity    CPUMemory `json:"capacity"`
	Allocatable CPUMemory `json:"allocatable"`
	// Pods are the pending and running pods on the node at CollectedAt.
	Pods []NodePod `json:"pods"`
	// UnclaimedBusy tells that a GPU of the node was busy in the window while no
	// pod was named for it, for example because it was assigned by a resource
	// claim.
	UnclaimedBusy bool `json:"unclaimedBusy,omitempty"`
	// Holders are the workloads whose pods held a GPU of the node at any time
	// in the window.
	Holders []GPUWorkloadRef `json:"holders,omitempty"`
}

// CPUMemory is an amount of CPU and memory.
type CPUMemory struct {
	CPUCores    float64 `json:"cpuCores"`
	MemoryBytes int64   `json:"memoryBytes"`
}

// NodePod is a pod on a GPU node. Requests and GPUs are what it holds for its
// whole life: the requests of its containers, or of its largest init container
// if that is more, plus those of its native sidecars.
type NodePod struct {
	Name     string         `json:"name"`
	Workload GPUWorkloadRef `json:"workload"`
	Requests CPUMemory      `json:"requests"`
	GPUs     int32          `json:"gpus,omitempty"`
	// PerNode pods run on every node, or belong to this one: those of a
	// DaemonSet and static pods. They don't keep a node.
	PerNode bool `json:"perNode,omitempty"`
}

// NodeRoom is what is free on a node.
type NodeRoom struct {
	Node string    `json:"node"`
	Free CPUMemory `json:"free"`
}

// GPUWorkload is a workload that requests GPUs.
type GPUWorkload struct {
	GPUWorkloadRef
	// Containers are the containers that request GPUs, sorted.
	Containers []string `json:"containers,omitempty"`
	// Resource is the requested resource, for example nvidia.com/gpu.
	Resource string `json:"resource,omitempty"`
	// PerPod is the largest number of devices a pod requests; zero when unknown.
	PerPod int32 `json:"perPod,omitempty"`
	// Replicas is the desired number of pods; nil when not reported.
	Replicas *int32 `json:"replicas,omitempty"`
	// Running and Pending are the pods at CollectedAt.
	Running int32 `json:"running"`
	Pending int32 `json:"pending"`
	// PendingSince is when the oldest pending pod was created.
	PendingSince *time.Time `json:"pendingSince,omitempty"`
	// Completes tells that the pods run to completion. Finished is how many did
	// in the window.
	Completes bool  `json:"completes,omitempty"`
	Finished  int32 `json:"finished,omitempty"`
	// Changed is when the oldest running pod was created; nil when unknown.
	Changed *time.Time `json:"changed,omitempty"`
	// Usage is nil when no DCGM series names a pod of the workload.
	Usage *GPUUsage `json:"usage,omitempty"`
}

// GPUUsage is how the pods of a workload used their GPUs over the window, only
// while they ran. A GPU is busy at a step when its activity is at least
// GPUBusyShare. Shares are from 0 to 1.
type GPUUsage struct {
	// Models are the GPU models as the DCGM exporter names them, sorted.
	Models []string `json:"models"`
	// MIGProfiles are the profiles of the MIG instances, sorted; empty for
	// whole GPUs.
	MIGProfiles []string `json:"migProfiles,omitempty"`
	// Shared tells that other pods used the same GPU at the same time, or that
	// the node shares its GPUs, so the usage may be that of others.
	Shared bool `json:"shared,omitempty"`
	// EngineMetric tells that the activity is DCGM's graphics engine activity;
	// otherwise it is the coarser GPU utilization.
	EngineMetric bool `json:"engineMetric"`
	// First is the oldest sample. Coverage is the share of the time the pods
	// ran that has samples, and GPUHours how long they held GPUs.
	First    time.Time `json:"first"`
	Coverage float64   `json:"coverage"`
	GPUHours float64   `json:"gpuHours"`
	// BusyShare is the share of the held time in which GPUs were busy.
	BusyShare float64 `json:"busyShare"`
	// ActivityP99 is the P99 activity of the busiest GPU.
	ActivityP99 float64 `json:"activityP99"`
	// MemoryPeakBytes is the peak of the fullest GPU, MemoryTotalBytes the
	// memory of the smallest GPU or MIG instance; zero when not reported.
	MemoryPeakBytes  int64 `json:"memoryPeakBytes"`
	MemoryTotalBytes int64 `json:"memoryTotalBytes"`
	// UsedPerPod is the most GPUs that one pod used at the same time: busy, or
	// with more than GPUIdleMemoryShare of their memory in use.
	UsedPerPod int32 `json:"usedPerPod"`
	// LongerBusyShare is BusyShare over GPUQuery.Longer; nil when unknown.
	LongerBusyShare *float64 `json:"longerBusyShare,omitempty"`
}

const (
	// GPUBusyShare is the activity from which a GPU counts as busy.
	GPUBusyShare = 0.05
	// GPUIdleMemoryShare is the memory an unused GPU may hold.
	GPUIdleMemoryShare = 0.1
	// GPUStep is the resolution of GPUUsage over the window.
	GPUStep = 5 * time.Minute
)
