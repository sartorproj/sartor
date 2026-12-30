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
	"net/http"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/opencost"
)

// OpenCostAllocationRequest represents parameters for OpenCost allocation queries.
type OpenCostAllocationRequest struct {
	Window     string `json:"window"`
	Aggregate  string `json:"aggregate"`
	Step       string `json:"step,omitempty"`
	Resolution string `json:"resolution,omitempty"`
}

// OpenCostAllocationSummary is a simplified view of allocation data for the UI.
type OpenCostAllocationSummary struct {
	Name             string  `json:"name"`
	Cluster          string  `json:"cluster,omitempty"`
	Namespace        string  `json:"namespace,omitempty"`
	Controller       string  `json:"controller,omitempty"`
	ControllerKind   string  `json:"controllerKind,omitempty"`
	Pod              string  `json:"pod,omitempty"`
	Container        string  `json:"container,omitempty"`
	CPUCores         float64 `json:"cpuCores"`
	CPUCost          float64 `json:"cpuCost"`
	CPUEfficiency    float64 `json:"cpuEfficiency"`
	RAMBytes         float64 `json:"ramBytes"`
	RAMCost          float64 `json:"ramCost"`
	RAMEfficiency    float64 `json:"ramEfficiency"`
	GPUCost          float64 `json:"gpuCost"`
	PVCost           float64 `json:"pvCost"`
	NetworkCost      float64 `json:"networkCost"`
	LoadBalancerCost float64 `json:"loadBalancerCost"`
	SharedCost       float64 `json:"sharedCost"`
	TotalCost        float64 `json:"totalCost"`
	TotalEfficiency  float64 `json:"totalEfficiency"`
}

// OpenCostSummary is the overall cost summary.
type OpenCostSummary struct {
	TotalCost        float64            `json:"totalCost"`
	CPUCost          float64            `json:"cpuCost"`
	RAMCost          float64            `json:"ramCost"`
	GPUCost          float64            `json:"gpuCost"`
	PVCost           float64            `json:"pvCost"`
	NetworkCost      float64            `json:"networkCost"`
	LoadBalancerCost float64            `json:"loadBalancerCost"`
	SharedCost       float64            `json:"sharedCost"`
	Efficiency       float64            `json:"efficiency"`
	CPUEfficiency    float64            `json:"cpuEfficiency"`
	RAMEfficiency    float64            `json:"ramEfficiency"`
	ByNamespace      map[string]float64 `json:"byNamespace,omitempty"`
}

// GetOpenCostAllocations returns cost allocations from OpenCost.
func (h *Handler) GetOpenCostAllocations(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.service.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.service.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Parse query parameters
	window := r.URL.Query().Get("window")
	if window == "" {
		window = "7d"
	}
	aggregate := r.URL.Query().Get("aggregate")
	if aggregate == "" {
		aggregate = "namespace"
	}
	step := r.URL.Query().Get("step")
	resolution := r.URL.Query().Get("resolution")

	// Query OpenCost
	resp, err := ocClient.GetAllocations(ctx, opencost.AllocationRequest{
		Window:     window,
		Aggregate:  aggregate,
		Step:       step,
		Resolution: resolution,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get allocations: %v", err))
		return
	}

	// Convert to UI-friendly format
	allocations := make([]OpenCostAllocationSummary, 0)
	for _, dataSet := range resp.Data {
		for name, entry := range dataSet {
			if entry == nil {
				continue
			}
			alloc := OpenCostAllocationSummary{
				Name:             name,
				Cluster:          entry.Properties.Cluster,
				Namespace:        entry.Properties.Namespace,
				Controller:       entry.Properties.Controller,
				ControllerKind:   entry.Properties.ControllerKind,
				Pod:              entry.Properties.Pod,
				Container:        entry.Properties.Container,
				CPUCores:         entry.CPUCores,
				CPUCost:          entry.CPUCost,
				CPUEfficiency:    entry.CPUEfficiency,
				RAMBytes:         entry.RAMBytes,
				RAMCost:          entry.RAMCost,
				RAMEfficiency:    entry.RAMEfficiency,
				GPUCost:          entry.GPUCost,
				PVCost:           entry.PVCost,
				NetworkCost:      entry.NetworkCost,
				LoadBalancerCost: entry.LoadBalancerCost,
				SharedCost:       entry.SharedCost,
				TotalCost:        entry.TotalCost,
				TotalEfficiency:  entry.TotalEfficiency,
			}
			allocations = append(allocations, alloc)
		}
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    allocations,
	})
}

// GetOpenCostSummary returns a summary of costs from OpenCost.
func (h *Handler) GetOpenCostSummary(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.service.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.service.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Parse window parameter
	window := r.URL.Query().Get("window")
	if window == "" {
		window = "7d"
	}

	// Get cost summary
	summary, err := ocClient.GetCostSummary(ctx, window)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get cost summary: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data: OpenCostSummary{
			TotalCost:        summary.TotalCost,
			CPUCost:          summary.CPUCost,
			RAMCost:          summary.RAMCost,
			GPUCost:          summary.GPUCost,
			PVCost:           summary.PVCost,
			NetworkCost:      summary.NetworkCost,
			LoadBalancerCost: summary.LoadBalancerCost,
			SharedCost:       summary.SharedCost,
			Efficiency:       summary.Efficiency,
			CPUEfficiency:    summary.CPUEfficiency,
			RAMEfficiency:    summary.RAMEfficiency,
			ByNamespace:      summary.ByNamespace,
		},
	})
}

// GetOpenCostNamespaceCosts returns costs grouped by namespace.
func (h *Handler) GetOpenCostNamespaceCosts(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.service.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.service.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	window := r.URL.Query().Get("window")
	if window == "" {
		window = "7d"
	}

	resp, err := ocClient.GetAllocations(ctx, opencost.AllocationRequest{
		Window:    window,
		Aggregate: "namespace",
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get namespace costs: %v", err))
		return
	}

	// Convert to UI-friendly format
	allocations := make([]OpenCostAllocationSummary, 0)
	for _, dataSet := range resp.Data {
		for name, entry := range dataSet {
			if entry == nil {
				continue
			}
			alloc := OpenCostAllocationSummary{
				Name:            name,
				Namespace:       entry.Properties.Namespace,
				CPUCores:        entry.CPUCores,
				CPUCost:         entry.CPUCost,
				CPUEfficiency:   entry.CPUEfficiency,
				RAMBytes:        entry.RAMBytes,
				RAMCost:         entry.RAMCost,
				RAMEfficiency:   entry.RAMEfficiency,
				GPUCost:         entry.GPUCost,
				PVCost:          entry.PVCost,
				NetworkCost:     entry.NetworkCost,
				SharedCost:      entry.SharedCost,
				TotalCost:       entry.TotalCost,
				TotalEfficiency: entry.TotalEfficiency,
			}
			allocations = append(allocations, alloc)
		}
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    allocations,
	})
}

// GetOpenCostControllerCosts returns costs grouped by controller.
func (h *Handler) GetOpenCostControllerCosts(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.service.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.service.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	window := r.URL.Query().Get("window")
	if window == "" {
		window = "7d"
	}

	namespace := r.URL.Query().Get("namespace")

	resp, err := ocClient.GetAllocations(ctx, opencost.AllocationRequest{
		Window:    window,
		Aggregate: "controller",
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get controller costs: %v", err))
		return
	}

	// Convert to UI-friendly format
	allocations := make([]OpenCostAllocationSummary, 0)
	for _, dataSet := range resp.Data {
		for name, entry := range dataSet {
			if entry == nil {
				continue
			}
			// Filter by namespace if provided
			if namespace != "" && entry.Properties.Namespace != namespace {
				continue
			}
			alloc := OpenCostAllocationSummary{
				Name:            name,
				Namespace:       entry.Properties.Namespace,
				Controller:      entry.Properties.Controller,
				ControllerKind:  entry.Properties.ControllerKind,
				CPUCores:        entry.CPUCores,
				CPUCost:         entry.CPUCost,
				CPUEfficiency:   entry.CPUEfficiency,
				RAMBytes:        entry.RAMBytes,
				RAMCost:         entry.RAMCost,
				RAMEfficiency:   entry.RAMEfficiency,
				GPUCost:         entry.GPUCost,
				PVCost:          entry.PVCost,
				NetworkCost:     entry.NetworkCost,
				SharedCost:      entry.SharedCost,
				TotalCost:       entry.TotalCost,
				TotalEfficiency: entry.TotalEfficiency,
			}
			allocations = append(allocations, alloc)
		}
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    allocations,
	})
}

// CheckOpenCostHealth checks if OpenCost is reachable.
func (h *Handler) CheckOpenCostHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.service.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.service.createOpenCostClient(atelier)
	if err != nil {
		writeJSON(w, http.StatusOK, Response{Success: true, Data: openCostStatus(false, false, err)})
		return
	}

	// Check health
	err = ocClient.HealthCheck(ctx)
	if err != nil {
		writeJSON(w, http.StatusOK, Response{Success: true, Data: openCostStatus(false, true, err)})
		return
	}

	writeJSON(w, http.StatusOK, Response{Success: true, Data: openCostStatus(true, true, nil)})
}

// openCostStatus builds the OpenCost status payload returned by the API.
func openCostStatus(connected, enabled bool, err error) map[string]interface{} {
	status := map[string]interface{}{
		"connected": connected,
		"enabled":   enabled,
	}
	if err != nil {
		status["error"] = err.Error()
	}
	return status
}

// GetOpenCostResourceAnalytics returns resource analytics from OpenCost metrics.
func (h *Handler) GetOpenCostResourceAnalytics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.service.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.service.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Get resource analytics
	analytics, err := ocClient.GetResourceAnalytics(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get resource analytics: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    analytics,
	})
}

// GetOpenCostCostAnalytics returns cost analytics from OpenCost metrics.
func (h *Handler) GetOpenCostCostAnalytics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.service.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.service.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Get cost analytics
	analytics, err := ocClient.GetCostAnalytics(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get cost analytics: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    analytics,
	})
}

// GetOpenCostClusterSummary returns cluster resource summary from OpenCost.
func (h *Handler) GetOpenCostClusterSummary(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.service.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.service.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Get cluster summary
	summary, err := ocClient.GetClusterResourceSummary(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get cluster summary: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    summary,
	})
}

// GetOpenCostNamespaceBreakdown returns namespace resource breakdown from OpenCost.
func (h *Handler) GetOpenCostNamespaceBreakdown(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Parse namespace from path
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/opencost/namespace/"), "/")
	if len(parts) < 1 || parts[0] == "" {
		writeError(w, http.StatusBadRequest, "Namespace is required")
		return
	}
	namespace := parts[0]

	// Get Atelier
	atelier, err := h.service.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.service.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Get namespace breakdown
	breakdown, err := ocClient.GetNamespaceBreakdown(ctx, namespace)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get namespace breakdown: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    breakdown,
	})
}

// GetOpenCostMetrics returns raw metrics from OpenCost Prometheus exporter.
func (h *Handler) GetOpenCostMetrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.service.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.service.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Get metrics
	costMetrics, err := ocClient.GetMetrics(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get metrics: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    costMetrics,
	})
}
