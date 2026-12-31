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

// Package scan analyzes the workloads of a cluster without configuration and
// reports what their recommended requests would save. It only reads: from the
// Kubernetes API and from the metrics source.
package scan

import (
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/savings"
)

// SchemaVersion is the version of the report's JSON format. It changes when a
// field is removed or changes its meaning, not when one is added.
const SchemaVersion = 1

// Values of Skipped.Reason.
const (
	// SkippedNoMetrics workloads have no usage samples in the window.
	SkippedNoMetrics = "noMetrics"
	// SkippedScaledToZero workloads have no replicas, so nothing to save.
	SkippedScaledToZero = "scaledToZero"
	// SkippedSuspended workloads start no new runs, so there is nothing to save.
	SkippedSuspended = "suspended"
	// SkippedTimeout workloads were not analyzed before the time ran out.
	SkippedTimeout = "timeout"
	// SkippedNoPermission workloads belong to a resource that can't be read, or
	// can't be read themselves; Message names it.
	SkippedNoPermission = "noPermission"
	// SkippedNotSupported resources can't be sized as they are; Message says why.
	SkippedNotSupported = "notSupported"
	// SkippedFailed workloads could not be analyzed; Message says why.
	SkippedFailed = "failed"
)

// Report is the result of a scan.
type Report struct {
	SchemaVersion int       `json:"schemaVersion"`
	GeneratedAt   time.Time `json:"generatedAt"`
	Cluster       string    `json:"cluster"`
	// Window is the analyzed usage window, for example 168h.
	Window string `json:"window"`
	// ComparisonWindow is the longer window the confidence compares the usage
	// with, for example 720h. Absent when no workload was compared.
	ComparisonWindow string `json:"comparisonWindow,omitempty"`
	// Partial is true when workloads are missing because the time ran out or
	// a query failed.
	Partial bool `json:"partial"`
	// MetricsSource is where the usage was read from.
	MetricsSource string         `json:"metricsSource,omitempty"`
	Totals        Totals         `json:"totals"`
	Pricing       pricing.Prices `json:"pricing"`
	// Warnings are problems that affect the whole report.
	Warnings  []string   `json:"warnings,omitempty"`
	Workloads []Workload `json:"workloads"`
	Skipped   []Skipped  `json:"skipped"`
	// GPU is absent when no workload has GPUs.
	GPU *GPUReport `json:"gpu,omitempty"`
	// Consolidation is absent when the scan was not asked for it.
	Consolidation *Consolidation `json:"consolidation,omitempty"`
}

// Totals sums the analyzed workloads.
type Totals struct {
	// Workloads is the number of workloads found, Analyzed how many of them
	// are in Report.Workloads.
	Workloads int `json:"workloads"`
	Analyzed  int `json:"analyzed"`
	// UnderProvisioned workloads have too little, Protected ones among them
	// were OOM-killed or throttled.
	UnderProvisioned int `json:"underProvisioned"`
	Protected        int `json:"protected"`
	// SignalsUnknown counts the workloads of which the metrics do not tell
	// whether they were OOM-killed or throttled.
	SignalsUnknown int `json:"signalsUnknown"`
	// Savings leaves out what LowConfidence holds.
	Savings
	LowConfidence LowConfidence `json:"lowConfidence"`
}

// LowConfidence is what requests would shrink in workloads whose usage may not
// represent them. Sartor does not lower them automatically.
type LowConfidence struct {
	// Workloads is the number of workloads with such requests.
	Workloads int     `json:"workloads"`
	CPUCores  float64 `json:"cpuCores"`
	MemoryGiB float64 `json:"memoryGiB"`
	// Cost is absent when neither resource has a price.
	Cost *savings.Cost `json:"cost,omitempty"`
}

// Savings is a request change multiplied by the replica count, or by the average
// number of running pods if they run to completion: positive when requests
// shrink, negative when they grow.
type Savings struct {
	CPUCores  float64 `json:"cpuCores"`
	MemoryGiB float64 `json:"memoryGiB"`
	// RequestedCPUCores and RequestedMemoryGiB are the current requests.
	RequestedCPUCores  float64 `json:"requestedCpuCores"`
	RequestedMemoryGiB float64 `json:"requestedMemoryGiB"`
	// Cost is absent when neither resource has a price.
	Cost *savings.Cost `json:"cost,omitempty"`
}

// Workload is an analyzed workload.
type Workload struct {
	Namespace string `json:"namespace"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	// Group is the API group of the kind, unless that is apps.
	Group string `json:"group,omitempty"`
	// Component is the part of the workload, for kinds that run several.
	Component string `json:"component,omitempty"`
	// Replicas is 0 for pods that run to completion.
	Replicas int32 `json:"replicas"`
	// PodSecondsPerDay is how long pods that run to completion ran per day, on
	// average over the window. The savings count only this time. Absent for
	// other pods, and when it is unknown.
	PodSecondsPerDay *int64 `json:"podSecondsPerDay,omitempty"`
	// Containers are the current and recommended resources of one pod.
	Containers   []autoscalingv1alpha1.ContainerRecommendation `json:"containers"`
	Provisioning autoscalingv1alpha1.ProvisioningState         `json:"provisioning"`
	// Reason and Message say why the workload has too little, or that the
	// signals for it are unavailable.
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// Protected is true when a container was OOM-killed or throttled. Such a
	// workload never counts as a saving, only with what it needs more.
	Protected bool `json:"protected"`
	// Signals are the OOM kills and the throttling by container. A missing
	// value is unknown, not zero.
	Signals []autoscalingv1alpha1.ContainerSignals `json:"signals,omitempty"`
	// Confidence tells how far the figures can be trusted, without the usage
	// it compared.
	Confidence *autoscalingv1alpha1.AnalysisConfidence `json:"confidence,omitempty"`
	Savings
	Notes []string `json:"notes"`
}

// Skipped is a workload that is not part of the totals.
type Skipped struct {
	Namespace string `json:"namespace"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	// Group and Component are those of Workload.
	Group     string `json:"group,omitempty"`
	Component string `json:"component,omitempty"`
	Reason    string `json:"reason"`
	Message   string `json:"message,omitempty"`
}
