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

package api

import (
	"context"
	"fmt"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
)

// maxTimeSeriesWindow bounds the range of time series queries.
const maxTimeSeriesWindow = 31 * 24 * time.Hour

// bytesPerMiB converts memory usage to the MiB returned by the API.
const bytesPerMiB = 1024 * 1024

// containerRequest names a container and a window as a client does. Kind and
// Window can be empty.
type containerRequest struct {
	namespace, kind, name, component, cluster string
	containerName, resourceType, window       string
}

// containerQuery identifies the container usage queried by the Prometheus
// time series endpoints.
type containerQuery struct {
	namespace     string
	workload      metrics.Workload
	containerName string
	resourceType  string
	window        time.Duration
}

// newContainerQuery validates a request. The window defaults to defaultWindow.
// found replaces the workload that name and kind select, if given. Every error
// is a client error.
func newContainerQuery(req containerRequest, defaultWindow time.Duration, found *metrics.Workload) (containerQuery, error) {
	kind := req.kind
	if kind == "" {
		kind = metrics.KindDeployment
	}
	q := containerQuery{
		namespace:     req.namespace,
		workload:      metrics.Workload{Kind: kind, Name: req.name, Cluster: req.cluster},
		containerName: req.containerName,
		resourceType:  req.resourceType,
		window:        defaultWindow,
	}
	if found != nil {
		q.workload = *found
	}

	if q.namespace == "" || req.name == "" || q.containerName == "" || q.resourceType == "" {
		return q, fmt.Errorf("missing required parameters: namespace, name (or podNamePrefix), containerName, resourceType")
	}
	if _, err := metrics.PodNameRegex(q.workload); err != nil {
		return q, err
	}
	if err := metrics.ValidateQueryTarget(q.namespace, q.workload, q.containerName); err != nil {
		return q, err
	}
	if q.resourceType != metrics.ResourceTypeCPU && q.resourceType != metrics.ResourceTypeMemory {
		return q, fmt.Errorf("resourceType must be cpu or memory")
	}

	if req.window != "" {
		var err error
		q.window, err = time.ParseDuration(req.window)
		if err != nil {
			return q, fmt.Errorf("invalid window duration: %v", err)
		}
		if q.window <= 0 || q.window > maxTimeSeriesWindow {
			return q, fmt.Errorf("window must be between 0 and %s", maxTimeSeriesWindow)
		}
	}
	return q, nil
}

// usageSeriesOptions are the GetPrometheusMetrics parameters that select the
// aggregated response. Unset, the legacy response is returned.
type usageSeriesOptions struct {
	aggregation string
	podCount    bool
}

// UsageSeriesResponse is the data returned by GetPrometheusMetrics when
// aggregation or include is set. Points has one entry per step and is null
// at steps without samples; PodCount is the number of pods with samples at
// each step and is null unless include=podCount. Both are empty, with a
// Reason, when no pod has samples in the window.
type UsageSeriesResponse struct {
	Aggregation  string                    `json:"aggregation"`
	ResourceType string                    `json:"resourceType"`
	Unit         string                    `json:"unit"`
	RateWindow   string                    `json:"rateWindow,omitempty"`
	StepSeconds  int64                     `json:"stepSeconds"`
	Points       []metrics.NullablePoint   `json:"points"`
	PodCount     []metrics.TimeSeriesPoint `json:"podCount"`
	Reason       string                    `json:"reason,omitempty"`
}

// usageSeries queries the usage of a container aggregated across the pods of
// its workload, as returned by GetPrometheusMetrics with aggregation set.
func (s *Service) usageSeries(ctx context.Context, q containerQuery, opts usageSeriesOptions) (UsageSeriesResponse, error) {
	promClient, err := s.prometheusClientFor(ctx, q.workload.Cluster)
	if err != nil {
		return UsageSeriesResponse{}, err
	}
	series, err := promClient.GetUsageSeries(ctx, q.namespace, q.workload, q.containerName, q.resourceType,
		opts.aggregation, q.window, opts.podCount)
	if err != nil {
		return UsageSeriesResponse{}, internalError("Failed to get time series metrics: %v", err)
	}
	resp := UsageSeriesResponse{
		Aggregation:  series.Aggregation,
		ResourceType: q.resourceType,
		Unit:         "cores",
		StepSeconds:  int64(series.Step / time.Second),
		Points:       series.Points,
		PodCount:     series.PodCount,
		Reason:       series.Reason,
	}
	switch {
	case q.resourceType == metrics.ResourceTypeMemory:
		resp.Unit = "MiB"
	case series.RateWindow > 0:
		resp.RateWindow = series.RateWindow.String()
	}
	return resp, nil
}
