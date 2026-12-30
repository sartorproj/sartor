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
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/workload"
)

// GetMetrics returns usage metrics for a specific tailoring.
func (h *Handler) GetMetrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/metrics/"), "/")
	if len(parts) != 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/metrics/{namespace}/{name}")
		return
	}
	namespace, name := parts[0], parts[1]

	// Get Tailoring
	tailoring, err := h.service.Store.Tailoring(ctx, types.NamespacedName{Namespace: namespace, Name: name})
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	// Get Atelier
	atelier, err := h.service.Atelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	promClient, err := h.service.MetricsSource(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to create %s client: %v", factory.DisplayName(atelier), err))
		return
	}

	// Determine analysis window
	analysisWindow, _ := analysis.ConfiguredWindow(tailoring, atelier)

	// Query Prometheus for metrics
	containerMetrics, err := promClient.GetContainerMetrics(ctx, tailoring.TargetNamespace(), workload.MetricsOf(tailoring), analysisWindow)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get metrics: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    containerMetrics,
	})
}

// containerRequestOf reads the query parameters shared by the Prometheus time
// series endpoints. podNamePrefix is the legacy name of name.
func containerRequestOf(query url.Values) service.ContainerRequest {
	return service.ContainerRequest{
		Namespace:     query.Get("namespace"),
		Kind:          query.Get("kind"),
		Name:          cmp.Or(query.Get("name"), query.Get("podNamePrefix")),
		Component:     query.Get("component"),
		Cluster:       query.Get("cluster"),
		ContainerName: query.Get("containerName"),
		ResourceType:  query.Get("resourceType"),
		Window:        query.Get("window"),
	}
}

// includePodCount is the include value of GetPrometheusMetrics that adds the
// pod count series.
const includePodCount = "podCount"

func parseUsageSeriesOptions(query url.Values) (*service.UsageSeriesOptions, error) {
	if !query.Has("aggregation") && !query.Has("include") {
		return nil, nil
	}
	opts := &service.UsageSeriesOptions{Aggregation: query.Get("aggregation")}
	if opts.Aggregation == "" {
		opts.Aggregation = metrics.AggregationMax
	}
	if !metrics.ValidAggregation(opts.Aggregation) {
		return nil, fmt.Errorf("aggregation must be max, avg or sum")
	}
	for _, values := range query["include"] {
		for v := range strings.SplitSeq(values, ",") {
			switch strings.TrimSpace(v) {
			case includePodCount:
				opts.PodCount = true
			case "":
			default:
				return nil, fmt.Errorf("include must be %s", includePodCount)
			}
		}
	}
	return opts, nil
}

// GetPrometheusMetrics returns time series metrics for a specific container.
// Query parameters: namespace, name (or legacy podNamePrefix), kind
// (default Deployment), component (see Service.ContainerQuery), containerName,
// resourceType (cpu or memory), window and cluster (required when the Atelier
// sets prometheus.clusterLabel or metricsSource.clickhouse.clusterAttribute).
//
// Without aggregation or include, the response is the legacy array of the
// busiest pod's usage. With aggregation (max, avg or sum; default max) or
// include=podCount, it is a UsageSeriesResponse.
func (h *Handler) GetPrometheusMetrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	q, err := h.service.ContainerQuery(ctx, containerRequestOf(r.URL.Query()), time.Hour)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opts, err := parseUsageSeriesOptions(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if opts != nil {
		resp, err := h.service.UsageSeries(ctx, q, *opts)
		if err != nil {
			writeError(w, statusOf(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, Response{Success: true, Data: resp})
		return
	}

	promClient, err := h.service.MetricsSourceFor(ctx, q.Workload.Cluster)
	if err != nil {
		writeError(w, statusOf(err), err.Error())
		return
	}

	points, err := promClient.GetTimeSeriesMetrics(ctx, q.Namespace, q.Workload, q.ContainerName, q.ResourceType, q.Window)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get time series metrics: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    points,
	})
}

const (
	defaultForecastWindow     = 7 * 24 * time.Hour
	defaultForecastHorizon    = 24 * time.Hour
	defaultForecastConfidence = 0.95
)

// GetPrometheusForecast forecasts a container's CPU or memory usage with the
// ARIMA strategy. It accepts the query parameters of GetPrometheusMetrics
// (window defaults to 168h), plus horizon (default 24h, at most 168h, not
// longer than window), confidence (default 0.95, in (0, 1)) and the model
// parameters mode, seasonal, order, seasonalOrder and seasonalPeriod of the
// ARIMA strategy. A history that cannot be forecast is reported in
// fallbackReason, not as an error.
func (h *Handler) GetPrometheusForecast(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q, err := h.service.ContainerQuery(r.Context(), containerRequestOf(r.URL.Query()), defaultForecastWindow)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg, horizon, confidence, err := parseForecastConfig(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	data, err := h.service.Forecast(r.Context(), q, cfg, horizon, confidence)
	if err != nil {
		writeError(w, statusOf(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, Response{Success: true, Data: data})
}

// parseForecastConfig reads and validates the forecast query parameters.
func parseForecastConfig(query url.Values) (strategy.ForecastConfig, time.Duration, float64, error) {
	horizon, confidence := defaultForecastHorizon, defaultForecastConfidence
	if v := query.Get("horizon"); v != "" {
		var err error
		if horizon, err = time.ParseDuration(v); err != nil {
			return strategy.ForecastConfig{}, 0, 0, fmt.Errorf("invalid horizon duration: %v", err)
		}
	}
	if v := query.Get("confidence"); v != "" {
		var err error
		if confidence, err = strconv.ParseFloat(v, 64); err != nil {
			return strategy.ForecastConfig{}, 0, 0, fmt.Errorf("invalid confidence: %q is not a number", v)
		}
	}
	cfg, err := strategy.NewForecastConfig(horizon, confidence, forecastModelParameters(query))
	return cfg, horizon, confidence, err
}

// forecastModelParameters converts the model query parameters to ARIMA
// FitProfile parameters, which the strategy validates: order and
// seasonalOrder are comma-separated integers, seasonal is a boolean.
// Values that do not convert are passed on as strings, so they are rejected.
func forecastModelParameters(query url.Values) map[string]interface{} {
	params := make(map[string]interface{})
	for _, key := range strategy.ARIMAForecastModelKeys {
		if !query.Has(key) {
			continue
		}
		value := query.Get(key)
		params[key] = value
		switch key {
		case "order", "seasonalOrder":
			var order []interface{}
			for _, item := range strings.Split(value, ",") {
				if n, err := strconv.Atoi(strings.TrimSpace(item)); err == nil {
					order = append(order, n)
				} else {
					order = append(order, item)
				}
			}
			params[key] = order
		case "seasonal":
			if b, err := strconv.ParseBool(value); err == nil {
				params[key] = b
			}
		}
	}
	return params
}
