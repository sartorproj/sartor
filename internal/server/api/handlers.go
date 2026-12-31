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
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// Handler answers the requests of the REST API and of MCP. What both answer
// comes from the Service.
type Handler struct {
	service *service.Service
	// client reads the credentials of Argo CD and the workloads it deploys.
	client     client.Client
	calculator *recommender.Calculator
	audit      *audit.Log
	// fleet has the Tailorings of all clusters for MCP. The API v1 knows only the
	// cluster the server runs in. It is nil without server mode.
	fleet *fleet.Fleet
	// watched has the alerts and the changes in clusters for MCP.
	watched *watched
}

// NewHandler creates a new API Handler that reads the cluster of c.
func NewHandler(c client.Client) *Handler {
	return &Handler{
		service:    service.New(service.Options{Store: store.Kubernetes{Client: c}, Cluster: c}),
		client:     c,
		calculator: recommender.NewCalculator(),
	}
}

// Service returns what the handler gets its answers from. The API v2 shares it,
// with its caches and limits.
func (h *Handler) Service() *service.Service { return h.service }

// SetFleet takes the Tailorings from where f keeps them, unless it is nil. Call it
// before MCPHandler.
func (h *Handler) SetFleet(f *fleet.Fleet) {
	if f != nil {
		h.service.Store, h.fleet = f.OwnStore(), f
	}
}

// SetControllerNamespace sets the namespace Sartor runs in. Without it, a
// ClickHouse metrics source with a secretRef is refused.
func (h *Handler) SetControllerNamespace(namespace string) {
	h.service.ControllerNamespace = namespace
}

// SetTargetKinds sets the kinds that a scan covers besides Deployment,
// StatefulSet and DaemonSet. Call it before StartDiscovery.
func (h *Handler) SetTargetKinds(kinds *targetkind.Registry) {
	h.service.TargetKinds = kinds
}

// SetAudit sets where it is recorded what the handler changes. Without it that
// isn't recorded.
func (h *Handler) SetAudit(log *audit.Log) { h.audit = log }

// StartDiscovery starts the scans of GetDiscoveryReport. Call it after
// SetControllerNamespace and before the handler serves requests.
func (h *Handler) StartDiscovery(ctx context.Context, opts service.DiscoveryOptions) {
	h.service.StartDiscovery(ctx, opts)
}

// Response is a generic API response.
type Response struct {
	Success bool        `json:"success"`
	Data    interface{} `json:"data,omitempty"`
	Error   string      `json:"error,omitempty"`
	Message string      `json:"message,omitempty"`
}

// writeJSON writes a JSON response.
func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

// writeError writes an error response.
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, Response{
		Success: false,
		Error:   message,
	})
}

// statusOf returns the HTTP status of an error of the Service.
func statusOf(err error) int {
	var invalid *service.InvalidError
	var timeout *service.TimeoutError
	switch {
	case errors.As(err, &invalid):
		return http.StatusBadRequest
	case errors.As(err, &timeout):
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}

// knownRoutes serves only what access.V1 has.
type knownRoutes struct{ *http.ServeMux }

func (k knownRoutes) HandleFunc(pattern string, handler http.HandlerFunc) {
	if !slices.Contains(access.V1, pattern) {
		panic("access.V1 doesn't have the route " + pattern)
	}
	k.ServeMux.HandleFunc(pattern, handler)
}

// RegisterRoutes registers API routes on an http.ServeMux.
func (h *Handler) RegisterRoutes(to *http.ServeMux) {
	mux := knownRoutes{to}
	// Tailorings
	mux.HandleFunc("/api/v1/tailorings", h.ListTailorings)
	mux.HandleFunc("/api/v1/tailorings/", h.GetTailoring)

	// Cuts

	// Atelier
	mux.HandleFunc("/api/v1/atelier", h.GetAtelier)

	// Dashboard
	mux.HandleFunc("/api/v1/dashboard/stats", h.GetDashboardStats)

	// Recommendations
	mux.HandleFunc("/api/v1/recommendations/", h.GetRecommendations)

	// Analytics
	mux.HandleFunc("/api/v1/analytics/savings", h.GetSavings)
	mux.HandleFunc("/api/v1/analytics/savings/workloads", h.GetWorkloadSavings)
	mux.HandleFunc("/api/v1/analytics/top-gains", h.GetTopGains)
	mux.HandleFunc("/api/v1/analytics/verified-savings", h.GetVerifiedSavings)
	mux.HandleFunc("/api/v1/analytics/fleet", h.GetFleet)

	// Discovery
	mux.HandleFunc("/api/v1/discovery/report", h.GetDiscoveryReport)

	// FitProfiles
	mux.HandleFunc("/api/v1/fitprofiles", h.ListFitProfiles)
	mux.HandleFunc("/api/v1/fitprofiles/", h.GetFitProfile)

	// ArgoCD
	mux.HandleFunc("/api/v1/argocd/apps", h.ListArgoCDApps)
	mux.HandleFunc("/api/v1/argocd/apps/", func(w http.ResponseWriter, r *http.Request) {
		// Route to specific handlers based on path suffix
		path := r.URL.Path
		if strings.HasSuffix(path, "/sync") {
			h.SyncArgoCDApp(w, r)
		} else if strings.HasSuffix(path, "/refresh") {
			h.RefreshArgoCDApp(w, r)
		} else {
			h.GetArgoCDApp(w, r)
		}
	})
	mux.HandleFunc("/api/v1/argocd/detect", h.DetectArgoCDApp)

	// Strategies
	mux.HandleFunc("/api/v1/strategies", h.ListStrategies)
	mux.HandleFunc("/api/v1/strategies/", h.GetStrategy)

	// Metrics
	mux.HandleFunc("/api/v1/metrics/", h.GetMetrics)
	mux.HandleFunc("/api/v1/prometheus/metrics", h.GetPrometheusMetrics)
	mux.HandleFunc("/api/v1/prometheus/forecast", h.GetPrometheusForecast)

	// OpenCost
	mux.HandleFunc("/api/v1/opencost/allocations", h.GetOpenCostAllocations)
	mux.HandleFunc("/api/v1/opencost/summary", h.GetOpenCostSummary)
	mux.HandleFunc("/api/v1/opencost/namespaces", h.GetOpenCostNamespaceCosts)
	mux.HandleFunc("/api/v1/opencost/controllers", h.GetOpenCostControllerCosts)
	mux.HandleFunc("/api/v1/opencost/health", h.CheckOpenCostHealth)

	// OpenCost Analytics (based on Prometheus metrics exporter)
	mux.HandleFunc("/api/v1/opencost/analytics/resources", h.GetOpenCostResourceAnalytics)
	mux.HandleFunc("/api/v1/opencost/analytics/costs", h.GetOpenCostCostAnalytics)
	mux.HandleFunc("/api/v1/opencost/analytics/cluster", h.GetOpenCostClusterSummary)
	mux.HandleFunc("/api/v1/opencost/namespace/", h.GetOpenCostNamespaceBreakdown)
	mux.HandleFunc("/api/v1/opencost/metrics", h.GetOpenCostMetrics)
}
