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
	"fmt"
	"math"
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
	// InParts is set when the percentiles are the highest of those of several parts of
	// the window, see ReadInParts.
	InParts bool `json:"-"`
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

// Resource types accepted by GetUsageSeries.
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
	// Gap is set between the runs of a job, and for other kinds where no pod has
	// samples for longer than GapThreshold. Without it, samples are missing during
	// a run or for a shorter time.
	Gap bool `json:"gap,omitempty"`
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

// MarkGaps sets Gap of the points between the runs of a job. resumed has the
// steps in which pods have samples, with the number of those pods that also have
// one in an earlier step: they were running since then, so they count as pods
// where their samples are missing.
func (s *UsageSeries) MarkGaps(resumed map[int64]float64) {
	running := 0.0
	for i := len(s.Points) - 1; i >= 0; i-- {
		p := &s.Points[i]
		n, sampled := resumed[p.Timestamp]
		if sampled || p.Value != nil {
			running = n
		}
		if p.Value != nil {
			continue
		}
		p.Gap = running == 0
		if len(s.PodCount) > 0 {
			s.PodCount[i].Value = max(s.PodCount[i].Value, running)
		}
	}
}

// GapThreshold is how long no pod of a workload that is not a job has to be
// without samples for a gap. Missed scrapes, and a container that waits up to 5
// minutes to be restarted, take less. A gap that is shorter than a step would look
// longer than it is.
func GapThreshold(step time.Duration) time.Duration {
	return max(15*time.Minute, step)
}

// Missing returns the first and the last step without a value.
func (s *UsageSeries) Missing() (first, last time.Time, ok bool) {
	for _, p := range s.Points {
		if p.Value != nil {
			continue
		}
		if !ok {
			first, ok = time.Unix(p.Timestamp, 0), true
		}
		last = time.Unix(p.Timestamp, 0)
	}
	return first, last, ok
}

// MarkLongGaps sets Gap of the points without a value where no pod has samples
// for longer than GapThreshold. sampled has the steps with samples in the
// GapThreshold before them.
func (s *UsageSeries) MarkLongGaps(sampled map[int64]float64) {
	threshold := int64(GapThreshold(s.Step) / time.Second)
	// There are no samples after this time until the last step that is not sampled.
	since := int64(math.MaxInt64)
	for i := len(s.Points) - 1; i >= 0; i-- {
		p := &s.Points[i]
		if p.Value != nil {
			continue
		}
		if _, ok := sampled[p.Timestamp]; !ok {
			since = p.Timestamp - threshold
		}
		p.Gap = p.Timestamp > since
	}
}

// RunSampling returns how often GetUsageSeries looks at the pods of a job between
// two of its points, and how old a sample may be then. A run can fall between two
// points, so a point is the highest value since the point before.
func RunSampling(step time.Duration) (every, recent time.Duration) {
	every = max(step/100, 15*time.Second).Round(time.Second)
	return every, max(every, time.Minute)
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

// WindowText says how long a window is, for a sentence: "7 days", "24 hours", "90 minutes".
func WindowText(window time.Duration) string {
	const day = 24 * time.Hour
	for _, u := range []struct {
		length time.Duration
		name   string
	}{{day, "day"}, {time.Hour, "hour"}, {time.Minute, "minute"}} {
		switch n := window / u.length; {
		case window <= 0 || window%u.length != 0 || u.length == day && n == 1:
		case n == 1:
			return "1 " + u.name
		default:
			return fmt.Sprintf("%d %ss", n, u.name)
		}
	}
	return window.String()
}
