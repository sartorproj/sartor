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

package scan

import (
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gpu"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
)

// Values of GPUCluster.Machines: where the machine types come from.
const (
	MachinesFromLabels = "labels"
	MachinesFromAPI    = "api"
	MachinesEstimated  = "estimated"
	MachinesUnknown    = "unknown"
)

// GPUReport tells how the GPUs of all clusters in the metrics are used. Its
// amounts are for whole nodes, with their CPU and memory, so they overlap with
// Report.Totals and must not be added to them.
type GPUReport struct {
	Clusters []GPUCluster `json:"clusters"`
	// Warnings affect all clusters.
	Warnings []GPUMessage `json:"warnings"`
	// Savings and Efficiency leave out recommendations with low confidence.
	Savings    GPUSavings    `json:"savings"`
	Efficiency GPUEfficiency `json:"efficiency"`
	// Nodes are those the listed workloads have GPUs on, without what
	// recommendations with low confidence would change.
	Nodes []GPUNode `json:"nodes"`
	// Workloads request GPUs or use them now, or did in the window as jobs.
	Workloads []GPUWorkload `json:"workloads"`
}

// GPUCluster is a cluster with GPUs.
type GPUCluster struct {
	// Name is the value of the cluster label; empty without one.
	Name string `json:"name"`
	// Machines is labels, api, estimated or unknown.
	Machines string       `json:"machines"`
	Warnings []GPUMessage `json:"warnings"`
}

// GPUMessage is a code with its text.
type GPUMessage struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// GPUSavings are what the bill is lower once nodes are removed or replaced.
type GPUSavings struct {
	// Amounts has one entry per currency; none when no node with a price is
	// freed or replaced.
	Amounts []GPUAmount `json:"amounts"`
	// NodesFreed also counts nodes without a price.
	NodesFreed   int `json:"nodesFreed"`
	NodesSmaller int `json:"nodesSmaller"`
}

// GPUAmount is an amount of money.
type GPUAmount struct {
	// Currency is empty when only prices of spec.pricing were used.
	Currency string  `json:"currency"`
	PerMonth float64 `json:"perMonth"`
	// LowConfidencePerMonth is how much more it is with the recommendations
	// that have low confidence.
	LowConfidencePerMonth float64 `json:"lowConfidencePerMonth"`
}

// GPUEfficiency is the GPU time that becomes free without lowering the bill.
type GPUEfficiency struct {
	GPUHoursPerMonth float64 `json:"gpuHoursPerMonth"`
	// GPUs is the same as an average number of GPUs.
	GPUs                          float64 `json:"gpus"`
	LowConfidenceGPUHoursPerMonth float64 `json:"lowConfidenceGPUHoursPerMonth"`
}

// GPUNode is a node with GPUs, and what happens to it.
type GPUNode struct {
	Cluster  string `json:"cluster,omitempty"`
	Name     string `json:"name"`
	NodePool string `json:"nodePool,omitempty"`
	// Model is the name in the metrics; empty when it is unknown.
	Model string `json:"model,omitempty"`
	GPUs  int32  `json:"gpus"`
	// Machine is the machine type, an estimate when PriceBasis is estimated.
	Machine string `json:"machine,omitempty"`
	// PriceBasis is own, machineType or estimated; empty without a price.
	PriceBasis string      `json:"priceBasis,omitempty"`
	Outcome    gpu.Outcome `json:"outcome"`
	// Target is the machine type that replaces the node, TargetCount how many.
	Target      *GPUMachine `json:"target,omitempty"`
	TargetCount int         `json:"targetCount,omitempty"`
	// PerMonth is how much less the node costs; absent without an amount.
	PerMonth *float64 `json:"perMonth,omitempty"`
	Currency string   `json:"currency,omitempty"`
	// BlockedBy tells why a node stays although its workloads need less.
	BlockedBy []GPUMessage `json:"blockedBy"`
	Notes     []string     `json:"notes"`
}

// GPUMachine is a machine type.
type GPUMachine struct {
	Machine string `json:"machine"`
	Model   string `json:"model"`
	GPUs    int32  `json:"gpus"`
}

// GPUWorkload is a workload with GPUs.
type GPUWorkload struct {
	Cluster    string   `json:"cluster,omitempty"`
	Namespace  string   `json:"namespace"`
	Kind       string   `json:"kind"`
	Name       string   `json:"name"`
	Containers []string `json:"containers"`
	// Resource is the requested resource, for example nvidia.com/gpu.
	Resource string `json:"resource,omitempty"`
	// GPUsPerPod is zero when it is unknown.
	GPUsPerPod int32 `json:"gpusPerPod"`
	// Pods are running. A job may have none now.
	Pods        int32    `json:"pods"`
	PendingPods int32    `json:"pendingPods,omitempty"`
	Models      []string `json:"models"`
	// Usage is absent when there are no GPU metrics of the workload.
	Usage          *metricsapi.GPUUsage `json:"usage,omitempty"`
	Recommendation GPURecommendation    `json:"recommendation"`
	// Nodes are those PerMonth comes from, Together the workloads that must
	// change too to free or replace them.
	Nodes    []string         `json:"nodes"`
	Together []GPUWorkloadRef `json:"together"`
	// PerMonth is the workload's part of the amounts. With low confidence it is
	// not in Savings, and applies when all other recommendations are applied.
	PerMonth *float64 `json:"perMonth,omitempty"`
	Currency string   `json:"currency,omitempty"`
	// GPUHoursPerMonth become free without lowering the bill.
	GPUHoursPerMonth float64 `json:"gpuHoursPerMonth"`
}

// GPUWorkloadRef names a workload of the same cluster.
type GPUWorkloadRef struct {
	Namespace string `json:"namespace"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
}

// GPURecommendation is what to change about the GPUs of a workload.
type GPURecommendation struct {
	Kind gpu.Kind `json:"kind"`
	// Reason is a code for the kinds notMeasured and fits.
	Reason string `json:"reason,omitempty"`
	// Message says the same as the other fields.
	Message string `json:"message"`
	// GPUsPerPod, Model, MIGProfile and PodsPerGPU describe a pod afterwards.
	GPUsPerPod int32  `json:"gpusPerPod"`
	Model      string `json:"model,omitempty"`
	MIGProfile string `json:"migProfile,omitempty"`
	PodsPerGPU int32  `json:"podsPerGPU,omitempty"`
	// Confidence is absent when nothing is recommended.
	Confidence *autoscalingv1alpha1.AnalysisConfidence `json:"confidence,omitempty"`
	Notes      []string                                `json:"notes"`
	// Alternatives can be done instead, not in addition. They have no amount.
	Alternatives []GPURecommendation `json:"alternatives,omitempty"`
}

// GPUOptions configure the GPU part of a scan.
type GPUOptions struct {
	// ClusterLabel is the label or attribute of the metrics source that holds
	// the cluster. It is only used in texts.
	ClusterLabel string
	// Prices are what the nodes are priced with; nil gives no amounts.
	Prices *gpu.Prices
	// PriceNotes tell which prices of spec.pricing.gpus are not used as given.
	PriceNotes []string
	// ReadNodes reads the nodes of Options.MetricsCluster from the Kubernetes
	// API when the metrics don't tell their machine type.
	ReadNodes bool
}

// gpuData is all that is read for the GPU part. The report is built from it
// without any further request.
type gpuData struct {
	clusters   []gpuClusterData
	unlabelled []string
}

type gpuClusterData struct {
	name string
	// snapshot is nil when err is set.
	snapshot *metricsapi.GPUSnapshot
	err      error
	// fromAPI tells that nodes were completed from the Kubernetes API, and
	// nodesErr why they could not be read.
	fromAPI  bool
	nodesErr error
}

// gpuComparison is the longer period the usage of GPUs is compared with.
const gpuComparison = 30 * 24 * time.Hour
