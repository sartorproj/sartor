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

// Package metricstest provides a fake metrics.Source for tests.
package metricstest

import (
	"context"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/metrics"
)

// Source is a metrics.Source whose methods call the matching function field.
// A method without one returns metrics.ErrNotSupported, except
// CheckConnection, which succeeds. The zero value is ready to use.
type Source struct {
	CheckConnectionFunc      func(ctx context.Context) error
	GetContainerMetricsFunc  func(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) ([]metrics.ContainerMetrics, error)
	GetPeakPodMemoryFunc     func(ctx context.Context, namespace string, w metrics.Workload, window time.Duration, percentile int32) (map[string]*resource.Quantity, error)
	GetContainerHistoryFunc  func(ctx context.Context, namespace string, w metrics.Workload, window, step time.Duration) (map[string]metrics.ContainerHistory, error)
	GetTimeSeriesMetricsFunc func(ctx context.Context, namespace string, w metrics.Workload, container, resourceType string, window time.Duration) ([]metrics.TimeSeriesPoint, error)
	GetUsageSeriesFunc       func(ctx context.Context, namespace string, w metrics.Workload, container, resourceType, agg string, window time.Duration, podCount bool) (*metrics.UsageSeries, error)
	GetCPULoadFunc           func(ctx context.Context, namespace string, w metrics.Workload, container string, start, end time.Time) ([]metrics.TimeSeriesPoint, error)
	GetScalingSignalsFunc    func(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) (*metrics.ScalingSignals, error)
	GetWorkloadStateFunc     func(ctx context.Context, namespace string, w metrics.Workload) (*metrics.WorkloadState, error)
	GetReplicasFunc          func(ctx context.Context, namespace string, w metrics.Workload) (*int32, error)
	GetSafetySignalsFunc     func(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) (map[string]metrics.SafetySignals, error)
	GetPodRequestsFunc       func(ctx context.Context, namespace string, w metrics.Workload) (*metrics.PodRequests, error)
	GetWindowSignalsFunc     func(ctx context.Context, namespace string, w metrics.Workload, window, longer time.Duration) (*metrics.WindowSignals, error)
	GetLargestNodeMemoryFunc func(ctx context.Context, cluster string) (*resource.Quantity, error)
	GetRunsFunc              func(ctx context.Context, namespace string, w metrics.Workload, window time.Duration, last int) (*metrics.RunHistory, error)
	GetRunSignalsFunc        func(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) (map[string]metrics.SafetySignals, error)

	mu    sync.Mutex
	calls []Call
}

var (
	_ metrics.Source             = (*Source)(nil)
	_ metrics.FleetReader        = (*FleetSource)(nil)
	_ metrics.SafetySignalReader = (*Source)(nil)
	_ metrics.WindowSignalReader = (*Source)(nil)
	_ metrics.PodRequestReader   = (*Source)(nil)
	_ metrics.RunReader          = (*Source)(nil)
	_ metrics.LoadReader         = (*Source)(nil)
)

// FleetSource is a Source that is also a metrics.FleetReader.
type FleetSource struct {
	Source
	GetFleetSeriesFunc func(ctx context.Context, q metrics.FleetQuery) (*metrics.FleetSeries, error)
}

// GetFleetSeries implements metrics.FleetReader.
func (s *FleetSource) GetFleetSeries(ctx context.Context, q metrics.FleetQuery) (*metrics.FleetSeries, error) {
	s.record("GetFleetSeries", "", metrics.Workload{})
	if s.GetFleetSeriesFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetFleetSeriesFunc(ctx, q)
}

// Call is a recorded call. Fields a method does not take are empty.
type Call struct {
	Method    string
	Namespace string
	Workload  metrics.Workload
}

// Calls returns the calls made so far, in order.
func (s *Source) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

func (s *Source) record(method, namespace string, w metrics.Workload) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, Call{Method: method, Namespace: namespace, Workload: w})
}

// GetCPULoad implements metrics.LoadReader.
func (s *Source) GetCPULoad(
	ctx context.Context, namespace string, w metrics.Workload, container string, start, end time.Time,
) ([]metrics.TimeSeriesPoint, error) {
	s.record("GetCPULoad", namespace, w)
	if s.GetCPULoadFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetCPULoadFunc(ctx, namespace, w, container, start, end)
}

// CheckConnection implements metrics.Source.
func (s *Source) CheckConnection(ctx context.Context) error {
	s.record("CheckConnection", "", metrics.Workload{})
	if s.CheckConnectionFunc == nil {
		return nil
	}
	return s.CheckConnectionFunc(ctx)
}

// GetContainerMetrics implements metrics.Source.
func (s *Source) GetContainerMetrics(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) ([]metrics.ContainerMetrics, error) {
	s.record("GetContainerMetrics", namespace, w)
	if s.GetContainerMetricsFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetContainerMetricsFunc(ctx, namespace, w, window)
}

// GetPeakPodMemory implements metrics.Source.
func (s *Source) GetPeakPodMemory(ctx context.Context, namespace string, w metrics.Workload, window time.Duration, percentile int32) (map[string]*resource.Quantity, error) {
	s.record("GetPeakPodMemory", namespace, w)
	if s.GetPeakPodMemoryFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetPeakPodMemoryFunc(ctx, namespace, w, window, percentile)
}

// GetContainerHistory implements metrics.Source.
func (s *Source) GetContainerHistory(ctx context.Context, namespace string, w metrics.Workload, window, step time.Duration) (map[string]metrics.ContainerHistory, error) {
	s.record("GetContainerHistory", namespace, w)
	if s.GetContainerHistoryFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetContainerHistoryFunc(ctx, namespace, w, window, step)
}

// GetTimeSeriesMetrics implements metrics.Source.
func (s *Source) GetTimeSeriesMetrics(
	ctx context.Context, namespace string, w metrics.Workload, container, resourceType string, window time.Duration,
) ([]metrics.TimeSeriesPoint, error) {
	s.record("GetTimeSeriesMetrics", namespace, w)
	if s.GetTimeSeriesMetricsFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetTimeSeriesMetricsFunc(ctx, namespace, w, container, resourceType, window)
}

// GetUsageSeries implements metrics.Source.
func (s *Source) GetUsageSeries(
	ctx context.Context, namespace string, w metrics.Workload, container, resourceType, agg string, window time.Duration, podCount bool,
) (*metrics.UsageSeries, error) {
	s.record("GetUsageSeries", namespace, w)
	if s.GetUsageSeriesFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetUsageSeriesFunc(ctx, namespace, w, container, resourceType, agg, window, podCount)
}

// GetScalingSignals implements metrics.Source.
func (s *Source) GetScalingSignals(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) (*metrics.ScalingSignals, error) {
	s.record("GetScalingSignals", namespace, w)
	if s.GetScalingSignalsFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetScalingSignalsFunc(ctx, namespace, w, window)
}

// GetWorkloadState implements metrics.Source.
func (s *Source) GetWorkloadState(ctx context.Context, namespace string, w metrics.Workload) (*metrics.WorkloadState, error) {
	s.record("GetWorkloadState", namespace, w)
	if s.GetWorkloadStateFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetWorkloadStateFunc(ctx, namespace, w)
}

// GetReplicas implements metrics.Source.
func (s *Source) GetReplicas(ctx context.Context, namespace string, w metrics.Workload) (*int32, error) {
	s.record("GetReplicas", namespace, w)
	if s.GetReplicasFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetReplicasFunc(ctx, namespace, w)
}

// GetLargestNodeMemory implements metrics.Source.
func (s *Source) GetLargestNodeMemory(ctx context.Context, cluster string) (*resource.Quantity, error) {
	s.record("GetLargestNodeMemory", "", metrics.Workload{Cluster: cluster})
	if s.GetLargestNodeMemoryFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetLargestNodeMemoryFunc(ctx, cluster)
}

// GetSafetySignals implements metrics.SafetySignalReader.
func (s *Source) GetSafetySignals(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) (map[string]metrics.SafetySignals, error) {
	s.record("GetSafetySignals", namespace, w)
	if s.GetSafetySignalsFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetSafetySignalsFunc(ctx, namespace, w, window)
}

// GetPodRequests implements metrics.PodRequestReader.
func (s *Source) GetPodRequests(ctx context.Context, namespace string, w metrics.Workload) (*metrics.PodRequests, error) {
	s.record("GetPodRequests", namespace, w)
	if s.GetPodRequestsFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetPodRequestsFunc(ctx, namespace, w)
}

// GetWindowSignals implements metrics.WindowSignalReader.
func (s *Source) GetWindowSignals(ctx context.Context, namespace string, w metrics.Workload, window, longer time.Duration) (*metrics.WindowSignals, error) {
	s.record("GetWindowSignals", namespace, w)
	if s.GetWindowSignalsFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetWindowSignalsFunc(ctx, namespace, w, window, longer)
}

// GetRuns implements metrics.RunReader.
func (s *Source) GetRuns(ctx context.Context, namespace string, w metrics.Workload, window time.Duration, last int) (*metrics.RunHistory, error) {
	s.record("GetRuns", namespace, w)
	if s.GetRunsFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetRunsFunc(ctx, namespace, w, window, last)
}

// GetRunSignals implements metrics.RunReader.
func (s *Source) GetRunSignals(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) (map[string]metrics.SafetySignals, error) {
	s.record("GetRunSignals", namespace, w)
	if s.GetRunSignalsFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetRunSignalsFunc(ctx, namespace, w, window)
}
