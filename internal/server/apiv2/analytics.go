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

package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	defaultMetricsWindow   = time.Hour
	defaultForecastWindow  = 7 * 24 * time.Hour
	defaultForecastHorizon = 24 * time.Hour
	defaultConfidence      = 0.95

	defaultTopGains = 20
	maxTopGains     = 200
)

func (h *handler) GetSavings(ctx context.Context, r GetSavingsRequestObject) (GetSavingsResponseObject, error) {
	items, err := h.selected(ctx, r.Params.Cluster, r.Params.Namespace)
	if err != nil {
		return nil, err
	}
	var prices service.SavingsPricing
	h.Service.AddDefaultPrices(ctx, &prices)
	report := service.BuildSavings(items, prices)
	report.Coverage = h.coverage(ctx, items)
	return GetSavings200JSONResponse(report), nil
}

func (h *handler) GetTopGains(ctx context.Context, r GetTopGainsRequestObject) (GetTopGainsResponseObject, error) {
	limit := value(r.Params.Limit, defaultTopGains)
	if limit < 1 || limit > maxTopGains {
		return nil, invalid(fmt.Sprintf("limit must be from 1 to %d", maxTopGains))
	}
	items, err := h.selected(ctx, r.Params.Cluster, r.Params.Namespace)
	if err != nil {
		return nil, err
	}
	return GetTopGains200JSONResponse(service.BuildTopGains(items, limit)), nil
}

func (h *handler) GetVerifiedSavings(ctx context.Context, r GetVerifiedSavingsRequestObject) (GetVerifiedSavingsResponseObject, error) {
	items, err := h.selected(ctx, r.Params.Cluster, r.Params.Namespace)
	if err != nil {
		return nil, err
	}
	var prices service.SavingsPricing
	h.Service.AddDefaultPrices(ctx, &prices)
	report := service.BuildVerifiedSavings(items, prices)
	report.Coverage = h.coverage(ctx, items)
	return GetVerifiedSavings200JSONResponse(report), nil
}

func (h *handler) GetFleet(ctx context.Context, r GetFleetRequestObject) (GetFleetResponseObject, error) {
	scope, err := scopeOf(ctx, r.Params.Cluster, r.Params.Namespace)
	if err != nil {
		return nil, err
	}
	q := service.FleetQuery{
		Scope: string(value(r.Params.Scope, Managed)), Window: service.FleetWindows[0], OwnCluster: h.Cluster,
	}
	if window := r.Params.Window; window != nil {
		i := slices.IndexFunc(service.FleetWindows, func(w service.FleetWindow) bool { return service.Hours(w.Length) == string(*window) })
		if i < 0 {
			return nil, invalid(fmt.Sprintf("window: %q is not supported", *window))
		}
		q.Window = service.FleetWindows[i]
	}
	report, err := h.chart(ctx, q, scope)
	if err != nil {
		return nil, err
	}
	if !readable(ctx).All() {
		items, err := h.tailorings(ctx, scope)
		if err != nil {
			return nil, err
		}
		out := *report // Requests can share it.
		out.Coverage = h.coverage(ctx, items)
		report = &out
	}
	return GetFleet200JSONResponse(*report), nil
}

// coverage says what the caller sees in totals of these Tailorings, or is nil if that is
// everything.
func (h *handler) coverage(ctx context.Context, items []autoscalingv1alpha1.Tailoring) *service.Coverage {
	if readable(ctx).All() {
		return nil
	}
	clusters, namespaces := map[string]bool{}, map[[2]string]bool{}
	for i := range items {
		w := h.identity(&items[i])
		clusters[w.Cluster], namespaces[[2]string{w.Cluster, w.Namespace}] = true, true
	}
	return &service.Coverage{Clusters: len(clusters), Namespaces: len(namespaces)}
}

func setOf(values []string) map[string]bool {
	if len(values) == 0 {
		return nil
	}
	set := make(map[string]bool, len(values))
	for _, v := range values {
		set[v] = true
	}
	return set
}

// containerQuery returns the query for the usage of a container of the workload
// at p.
func (h *handler) containerQuery(
	ctx context.Context, p path, container string, resource Resource, window *string, defaultWindow time.Duration,
) (service.ContainerQuery, error) {
	if container == "" {
		return service.ContainerQuery{}, invalid("container must not be empty")
	}
	found, err := h.workloadAt(ctx, p)
	if err != nil {
		return service.ContainerQuery{}, err
	}
	pods, err := h.Service.AnalyzedPods(found.tailoring)
	if err != nil {
		return service.ContainerQuery{}, &auth.Problem{Status: http.StatusConflict, Code: auth.CodeNotAnalyzed, Detail: err.Error()}
	}
	source, label, err := h.usageOf(ctx, found)
	if err != nil {
		return service.ContainerQuery{}, err
	}
	pods.Cluster = label
	q, err := service.NewContainerQuery(service.ContainerRequest{
		Namespace: found.Namespace, Kind: found.Kind, Name: found.Name, ContainerName: container,
		ResourceType: string(resource), Window: value(window, ""),
	}, defaultWindow, &pods)
	if err != nil {
		return service.ContainerQuery{}, invalid(err.Error())
	}
	q.Source = source
	return q, nil
}

// usageOf returns where the usage of a workload is read from, or nil for the
// backend of the Atelier, and what that calls its cluster.
func (h *handler) usageOf(ctx context.Context, found managed) (metrics.Source, string, error) {
	if h.Fleet != nil {
		view, err := h.Fleet.View(ctx)
		if err != nil {
			return nil, "", err
		}
		if view.OwnHere || store.WithoutTailoring(found.tailoring) || store.ClusterOf(found.tailoring) != h.Cluster {
			atelier, err := h.Service.Atelier(ctx)
			if err != nil {
				return nil, "", err
			}
			return h.Fleet.Metrics(ctx, atelier, view, found.Cluster)
		}
	}
	// A controller analyzes it. The metrics know the cluster by the name in the
	// Tailoring. When it has none, they are not asked about a cluster.
	t, err := h.Service.Tailoring(ctx, found.tailoring.Namespace, found.tailoring.Name)
	if apierrors.IsNotFound(err) {
		return nil, "", notFound(err.Error())
	}
	if err != nil {
		return nil, "", err
	}
	return nil, t.Spec.Target.Cluster, nil
}

func (h *handler) GetMetrics(ctx context.Context, r GetMetricsRequestObject) (GetMetricsResponseObject, error) {
	p := r.Params
	q, err := h.containerQuery(ctx, path{r.Cluster, r.Namespace, r.Kind, r.Name, p.Component}, p.Container, p.Resource, p.Window, defaultMetricsWindow)
	if err != nil {
		return nil, err
	}
	series, err := h.Service.UsageSeries(ctx, q, service.UsageSeriesOptions{
		Aggregation: string(value(p.Aggregation, Max)), PodCount: value(p.PodCount, false),
	})
	if err != nil {
		return nil, err
	}
	return GetMetrics200JSONResponse(series), nil
}

func (h *handler) GetForecast(ctx context.Context, r GetForecastRequestObject) (GetForecastResponseObject, error) {
	p := r.Params
	horizon, confidence := defaultForecastHorizon, value(p.Confidence, defaultConfidence)
	if p.Horizon != nil {
		var err error
		if horizon, err = time.ParseDuration(*p.Horizon); err != nil {
			return nil, invalid("horizon: " + err.Error())
		}
	}
	cfg, err := strategy.NewForecastConfig(horizon, confidence, nil)
	if err != nil {
		return nil, invalid(err.Error())
	}
	q, err := h.containerQuery(ctx, path{r.Cluster, r.Namespace, r.Kind, r.Name, p.Component}, p.Container, p.Resource, p.Window, defaultForecastWindow)
	if err != nil {
		return nil, err
	}
	forecast, err := h.Service.Forecast(ctx, q, cfg, horizon, confidence)
	if err != nil {
		return nil, err
	}
	return GetForecast200JSONResponse(*forecast), nil
}
