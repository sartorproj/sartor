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
	"net/http"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/service"
)

// DashboardStats contains dashboard statistics.
type DashboardStats struct {
	TotalTailorings  int `json:"totalTailorings"`
	ActiveTailorings int `json:"activeTailorings"`
	PausedTailorings int `json:"pausedTailorings"`
	TotalFitProfiles int `json:"totalFitProfiles"`
	OpenPRs          int `json:"openPRs"`
	MergedPRs        int `json:"mergedPRs"`
	ClosedPRs        int `json:"closedPRs"`
	IgnoredPRs       int `json:"ignoredPRs"`
	// UnderProvisioned counts the Tailorings whose workload has too little
	// cpu or memory.
	UnderProvisioned int `json:"underProvisioned"`
}

// ListTailorings returns all Tailorings.
func (h *Handler) ListTailorings(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	items, err := h.service.Tailorings(ctx, r.URL.Query().Get("namespace"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	summaries := make([]service.TailoringSummary, 0, len(items))
	for i := range items {
		summaries = append(summaries, service.SummaryOf(&items[i]))
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    summaries,
	})
}

// GetTailoring returns a specific Tailoring.
func (h *Handler) GetTailoring(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Extract namespace and name from path
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/tailorings/"), "/")
	explanation := len(parts) == 3 && parts[2] == "explanation"
	if (len(parts) != 2 && !explanation) || parts[0] == "" || parts[1] == "" {
		writeError(w, http.StatusBadRequest,
			"Invalid path. Expected /api/v1/tailorings/{namespace}/{name} or /api/v1/tailorings/{namespace}/{name}/explanation")
		return
	}
	if explanation && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	namespace, name := parts[0], parts[1]

	tailoring, err := h.service.Tailoring(ctx, namespace, name)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	var data any = tailoring
	if explanation {
		data = service.ExplanationOf(tailoring)
	}
	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    data,
	})
}

// GetDashboardStats returns dashboard statistics.
func (h *Handler) GetDashboardStats(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	stats := DashboardStats{}

	// Count Tailorings
	tailorings, err := h.service.Tailorings(ctx, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	stats.TotalTailorings = len(tailorings)
	for _, t := range tailorings {
		if t.Spec.Paused {
			stats.PausedTailorings++
		} else {
			stats.ActiveTailorings++
		}
		if t.Status.Provisioning == autoscalingv1alpha1.ProvisioningUnder && !service.TargetGone(&t) {
			stats.UnderProvisioned++
		}
	}

	// Count PRs from Tailorings
	for _, t := range tailorings {
		switch t.Status.PRState {
		case autoscalingv1alpha1.PRStateOpen:
			stats.OpenPRs++
		case autoscalingv1alpha1.PRStateMerged:
			stats.MergedPRs++
		case autoscalingv1alpha1.PRStateClosed:
			if t.Status.Ignored {
				stats.IgnoredPRs++
			} else {
				stats.ClosedPRs++
			}
		}
	}

	// Count FitProfiles
	fitProfiles, err := h.service.Store.FitProfiles(ctx, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stats.TotalFitProfiles = len(fitProfiles)

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    stats,
	})
}

// GetRecommendations returns current recommendations for a Tailoring.
func (h *Handler) GetRecommendations(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/recommendations/"), "/")
	if len(parts) != 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/recommendations/{namespace}/{tailoring}")
		return
	}
	namespace, name := parts[0], parts[1]

	tailoring, err := h.service.Tailoring(ctx, namespace, name)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	if tailoring.Status.LastAnalysis == nil {
		writeJSON(w, http.StatusOK, Response{
			Success: true,
			Message: "No analysis available yet",
			Data:    nil,
		})
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    tailoring.Status.LastAnalysis,
	})
}

// FitProfileSummary is a summary of a FitProfile resource.
type FitProfileSummary struct {
	Name        string `json:"name"`
	Namespace   string `json:"namespace"`
	Strategy    string `json:"strategy"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
	UsageCount  int    `json:"usageCount"`
	Valid       bool   `json:"valid"`
}

// ListFitProfiles returns all FitProfiles.
func (h *Handler) ListFitProfiles(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	namespace := r.URL.Query().Get("namespace")

	fitProfiles, err := h.service.Store.FitProfiles(ctx, namespace)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Return full FitProfile objects for UI compatibility
	profiles := make([]*autoscalingv1alpha1.FitProfile, 0, len(fitProfiles))
	for i := range fitProfiles {
		profiles = append(profiles, &fitProfiles[i])
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    profiles,
	})
}

// GetFitProfile returns a specific FitProfile.
func (h *Handler) GetFitProfile(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/fitprofiles/"), "/")
	if len(parts) != 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/fitprofiles/{namespace}/{name}")
		return
	}
	namespace, name := parts[0], parts[1]

	fitProfile, err := h.service.Store.FitProfile(ctx, types.NamespacedName{Namespace: namespace, Name: name})
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    fitProfile,
	})
}
