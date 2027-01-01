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

// Package metrics defines what Sartor reads from a metrics backend: the
// Source interface and the types it returns. Backends live in subpackages
// (prometheus, clickhouse) and are created by the factory subpackage;
// metricstest has a fake Source for tests.
package metrics

import (
	"context"
	"errors"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

// ErrNotSupported is returned when a backend cannot provide a signal.
// Callers report the signal as unknown; they never treat it as healthy.
var ErrNotSupported = errors.New("not supported by this metrics source")

// Source is a metrics backend holding the usage of workloads and, where it
// is collected, their state.
//
// Implementations validate their input with ValidateQueryTarget and
// ValidateCluster (or ValidateClusterAttribute) before building a query, and
// are safe for concurrent use.
type Source interface {
	// CheckConnection verifies that the backend answers queries with the
	// configured address and credentials.
	CheckConnection(ctx context.Context) error

	// GetContainerMetrics returns the P95 and P99 CPU and memory usage of
	// every container of the workload over window, sorted by container name.
	// The percentiles are those of the busiest pod at each step. The result
	// is empty when there are no samples.
	GetContainerMetrics(ctx context.Context, namespace string, w Workload, window time.Duration) ([]ContainerMetrics, error)

	// GetPeakPodMemory returns, by container, the given percentile (50-100)
	// of the busiest pod's memory working set over window.
	GetPeakPodMemory(ctx context.Context, namespace string, w Workload, window time.Duration, percentile int32) (map[string]*resource.Quantity, error)

	// GetContainerHistory returns, by container, the usage of the busiest
	// pod over window, one sample per step and at most MaxHistoryPoints.
	GetContainerHistory(ctx context.Context, namespace string, w Workload, window, step time.Duration) (map[string]ContainerHistory, error)

	// GetTimeSeriesMetrics returns the usage of one container of the busiest
	// pod over window. CPU is in cores, memory in MiB.
	GetTimeSeriesMetrics(ctx context.Context, namespace string, w Workload, container, resourceType string, window time.Duration) ([]TimeSeriesPoint, error)

	// GetUsageSeries returns the usage of one container over window,
	// aggregated over the workload's pods with agg (AggregationMax,
	// AggregationAvg or AggregationSum), and with podCount the number of
	// pods with samples.
	GetUsageSeries(ctx context.Context, namespace string, w Workload, container, resourceType, agg string, window time.Duration, podCount bool) (*UsageSeries, error)

	// GetScalingSignals returns the usage and replica statistics over window
	// that autoscaler-aware recommendations work from.
	GetScalingSignals(ctx context.Context, namespace string, w Workload, window time.Duration) (*ScalingSignals, error)

	// GetWorkloadState returns the workload's current requests, limits,
	// replicas and autoscalers.
	GetWorkloadState(ctx context.Context, namespace string, w Workload) (*WorkloadState, error)

	// GetReplicas returns the workload's desired replica count, or nil
	// without an error when it is not reported.
	GetReplicas(ctx context.Context, namespace string, w Workload) (*int32, error)

	// GetLargestNodeMemory returns the largest allocatable memory of any node
	// of the cluster, or nil without an error when it is not reported.
	GetLargestNodeMemory(ctx context.Context, cluster string) (*resource.Quantity, error)
}

// SafetySignalReader is implemented by sources that can tell whether a
// workload ran short of CPU or memory. It is optional: check for it with a
// type assertion and report the signals as unknown when it is missing.
type SafetySignalReader interface {
	// GetSafetySignals returns, by container, the CPU throttling, OOM kills
	// and restarts of the workload's pods over window. A container without
	// an entry has no signals. When only a part could be read, it returns that
	// together with the error: OOMKills is then nil or OOMKillsAtLeast is true for a
	// container that can have been killed more often.
	GetSafetySignals(ctx context.Context, namespace string, w Workload, window time.Duration) (map[string]SafetySignals, error)
}

// ThrottledPercent is the share of throttled CPU periods from which a container
// counts as short of CPU.
const ThrottledPercent = 25

// SafetySignals are the signs that a container ran short of a resource. Nil
// fields mean unknown, never zero.
type SafetySignals struct {
	// ThrottledPercent is the share of CPU scheduling periods in which the
	// container was throttled, over all pods. Only a container with a CPU
	// limit can be throttled, and backends report nothing for the others: a
	// source that knows the container has no CPU limit returns 0 and sets
	// NoCPULimit, so nil always means that throttling could not be read. It
	// is nil too when the counters say too little to rule throttling out.
	ThrottledPercent *float64
	// NoCPULimit is true when the container is known to have no CPU limit.
	NoCPULimit bool
	// CPULimit is the average CPU limit in cores over the window: the limit
	// the throttling was measured under. Without it the limit of a throttled
	// container is kept but not raised.
	CPULimit *float64
	// OOMKills is the number of OOM kills, over all pods.
	OOMKills *int32
	// OOMKillsAtLeast is true when there can be more than OOMKills: a container
	// restarted several times in a short time and not each time because of memory,
	// or a part could not be read.
	OOMKillsAtLeast bool
	// LastOOMKill is the time of the latest one, to within five minutes, or exact
	// if the source knows it.
	LastOOMKill *time.Time
	// OOMKillMemory is the highest memory limit (or request, without a
	// limit) in bytes a pod had when it was OOM-killed. Without it the memory
	// of an OOM-killed container is kept but not raised.
	OOMKillMemory *float64
	// Restarts is the number of container restarts, over all pods.
	Restarts *int32
	// OldestSample is the time of the first usage sample in the window.
	OldestSample *time.Time
}
