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

package service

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

// ContainerRequest names a container and a window as a client does. Kind and
// Window can be empty.
type ContainerRequest struct {
	Namespace, Kind, Name, Component, Cluster string
	ContainerName, ResourceType, Window       string
}

// ContainerQuery identifies the container usage queried by the Prometheus
// time series endpoints.
type ContainerQuery struct {
	Namespace     string
	Workload      metrics.Workload
	ContainerName string
	ResourceType  string
	Window        time.Duration
	// Source is asked instead of the backend of the Atelier, unless it is nil.
	Source metrics.Source
}

// NewContainerQuery validates a request. The window defaults to defaultWindow.
// found replaces the workload that name and kind select, if given. Every error
// is a client error.
func NewContainerQuery(req ContainerRequest, defaultWindow time.Duration, found *metrics.Workload) (ContainerQuery, error) {
	kind := req.Kind
	if kind == "" {
		kind = metrics.KindDeployment
	}
	q := ContainerQuery{
		Namespace:     req.Namespace,
		Workload:      metrics.Workload{Kind: kind, Name: req.Name, Cluster: req.Cluster},
		ContainerName: req.ContainerName,
		ResourceType:  req.ResourceType,
		Window:        defaultWindow,
	}
	if found != nil {
		q.Workload = *found
	}

	if q.Namespace == "" || req.Name == "" || q.ContainerName == "" || q.ResourceType == "" {
		return q, fmt.Errorf("missing required parameters: namespace, name (or podNamePrefix), containerName, resourceType")
	}
	if _, err := metrics.PodNameRegex(q.Workload); err != nil {
		return q, err
	}
	if err := metrics.ValidateQueryTarget(q.Namespace, q.Workload, q.ContainerName); err != nil {
		return q, err
	}
	if q.ResourceType != metrics.ResourceTypeCPU && q.ResourceType != metrics.ResourceTypeMemory {
		return q, fmt.Errorf("resourceType must be cpu or memory")
	}

	if req.Window != "" {
		var err error
		q.Window, err = time.ParseDuration(req.Window)
		if err != nil {
			return q, fmt.Errorf("invalid window duration: %v", err)
		}
		if q.Window <= 0 || q.Window > maxTimeSeriesWindow {
			return q, fmt.Errorf("window must be between 0 and %s", maxTimeSeriesWindow)
		}
	}
	return q, nil
}

// UsageSeriesOptions are the GetPrometheusMetrics parameters that select the
// aggregated response. Unset, the legacy response is returned.
type UsageSeriesOptions struct {
	Aggregation string
	PodCount    bool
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

// UsageSeries queries the usage of a container aggregated across the pods of
// its workload, as returned by GetPrometheusMetrics with aggregation set.
func (s *Service) UsageSeries(ctx context.Context, q ContainerQuery, opts UsageSeriesOptions) (UsageSeriesResponse, error) {
	promClient, err := q.Source, error(nil)
	if promClient == nil {
		promClient, err = s.MetricsSourceFor(ctx, q.Workload.Cluster)
	}
	if err != nil {
		return UsageSeriesResponse{}, err
	}
	series, err := promClient.GetUsageSeries(ctx, q.Namespace, q.Workload, q.ContainerName, q.ResourceType,
		opts.Aggregation, q.Window, opts.PodCount)
	if err != nil {
		return UsageSeriesResponse{}, internalError("Failed to get time series metrics: %w", err)
	}
	resp := UsageSeriesResponse{
		Aggregation:  series.Aggregation,
		ResourceType: q.ResourceType,
		Unit:         "cores",
		StepSeconds:  int64(series.Step / time.Second),
		Points:       series.Points,
		PodCount:     series.PodCount,
		Reason:       series.Reason,
	}
	switch {
	case q.ResourceType == metrics.ResourceTypeMemory:
		resp.Unit = "MiB"
	case series.RateWindow > 0:
		resp.RateWindow = series.RateWindow.String()
	}
	return resp, nil
}
