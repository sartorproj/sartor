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
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

// ContainerMetrics holds the metrics for a container.
type ContainerMetrics struct {
	// ContainerName is the name of the container.
	ContainerName string
	// P95CPU is the P95 CPU usage.
	P95CPU *resource.Quantity
	// P99CPU is the P99 CPU usage.
	P99CPU *resource.Quantity
	// P95Memory is the P95 memory usage.
	P95Memory *resource.Quantity
	// P99Memory is the P99 memory usage.
	P99Memory *resource.Quantity
	// PeakPodMemory is the MemoryRequestPercentile percentile of the
	// busiest pod's memory working set: the memory request is sized from it
	// and never drops below it. Nil means P95Memory is used.
	PeakPodMemory *resource.Quantity
	// MemoryRequestPercentile is the percentile of PeakPodMemory.
	MemoryRequestPercentile int32
	// Runs is set when all values are the highest of that many runs.
	Runs int `json:"-"`
	// CPUHistory is the CPU usage over time in cores. It is only filled for
	// strategies that forecast from history (see GetContainerHistory).
	CPUHistory []TimeSeriesPoint `json:"-"`
	// MemoryHistory is the memory usage over time in bytes. It is only
	// filled for strategies that forecast from history.
	MemoryHistory []TimeSeriesPoint `json:"-"`
}

// TimeSeriesPoint represents a single data point in a time series.
type TimeSeriesPoint struct {
	Timestamp int64   `json:"timestamp"`
	Value     float64 `json:"value"`
}

// Resource types accepted by GetTimeSeriesMetrics.
const (
	ResourceTypeCPU    = "cpu"
	ResourceTypeMemory = "memory"
)

// Aggregations of GetUsageSeries over the pods of a workload.
const (
	// AggregationMax is the usage of the busiest pod at each step.
	AggregationMax = "max"
	// AggregationAvg is the usage summed over the pods with samples at each
	// step, divided by the number of those pods.
	AggregationAvg = "avg"
	// AggregationSum is the usage summed over the pods with samples at each step.
	AggregationSum = "sum"
)

// UsageRateWindow is the CPU rate window of GetUsageSeries, the same as the
// analysis queries.
const UsageRateWindow = 5 * time.Minute

// NullablePoint is a sample whose value is null when there is none.
type NullablePoint struct {
	Timestamp int64    `json:"timestamp"`
	Value     *float64 `json:"value"`
}

// UsageSeries is a container's usage over time, aggregated over the pods of
// a workload. Points and PodCount have one entry per step; both are empty
// when no pod has samples in the window, and Reason says so.
type UsageSeries struct {
	Aggregation string
	Step        time.Duration
	// RateWindow is the window of the CPU rate. It is 0 for the rate between two
	// samples.
	RateWindow time.Duration
	// Points is null at steps where no pod has samples. CPU is in cores,
	// memory in MiB.
	Points []NullablePoint
	// PodCount is the number of pods with samples at each step; only filled
	// when requested.
	PodCount []TimeSeriesPoint
	Reason   string
}

// ValidAggregation reports whether agg is an aggregation of GetUsageSeries.
func ValidAggregation(agg string) bool {
	return agg == AggregationMax || agg == AggregationAvg || agg == AggregationSum
}

// MaxHistoryPoints bounds the samples per series of GetContainerHistory,
// below the 11,000 points per series a Prometheus range query allows.
const MaxHistoryPoints = 10000

// ContainerHistory holds a container's usage over time.
type ContainerHistory struct {
	// CPU is the CPU usage in cores.
	CPU []TimeSeriesPoint
	// Memory is the memory working set in bytes.
	Memory []TimeSeriesPoint
}

// UsageStats are usage statistics of one container and resource over the
// analysis window, in cores or bytes. Nil means not reported.
type UsageStats struct {
	// P50 and Max are the median and the maximum over time of the usage of
	// the busiest pod (the same per-step reduction as the P95/P99).
	P50, Max *float64
	// TotalMedian is the median over time of the usage summed over all pods.
	TotalMedian *float64
}

// UsageSignals are the usage statistics of one container.
type UsageSignals struct {
	CPU, Memory UsageStats
}

// ReplicaHistory is the desired replica count over the analysis window. Nil
// fields mean no history (for example a new workload or missing series).
type ReplicaHistory struct {
	Min, Median, Max *float64
}

// ScalingSignals are the usage and replica statistics autoscaler-aware
// recommendations work from.
type ScalingSignals struct {
	Containers map[string]UsageSignals
	Replicas   ReplicaHistory
}
