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
	"errors"
	"net/http"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/redact"
	"github.com/sartorproj/sartor/internal/service"
)

// AtelierSummary is a summary of an Atelier resource. The URLs are for showing,
// not for connecting: see redact.URL.
type AtelierSummary struct {
	Name string `json:"name"`
	// MetricsSource is the metrics backend in use.
	MetricsSource service.MetricsSourceSummary `json:"metricsSource"`
	// PrometheusURL and PrometheusConnected describe spec.prometheus.
	// PrometheusConnected is false when Prometheus is not the backend, and
	// absent when MetricsSource.Connected is.
	PrometheusURL       string `json:"prometheusUrl"`
	PrometheusConnected *bool  `json:"prometheusConnected,omitempty"`
	GitProviderType     string `json:"gitProviderType"`
	// GitProviderConnected is absent when nobody knows.
	GitProviderConnected *bool `json:"gitProviderConnected,omitempty"`
	// GitProviderReason and GitProviderMessage tell why the Git provider is not
	// connected, or what needs attention although it is, such as a token that
	// expires soon. They hold no credentials and are absent when there is
	// nothing to tell.
	GitProviderReason  string `json:"gitProviderReason,omitempty"`
	GitProviderMessage string `json:"gitProviderMessage,omitempty"`
	ArgoCDEnabled      bool   `json:"argoCDEnabled"`
	ArgoCDConnected    bool   `json:"argoCDConnected"`
	FluxEnabled        bool   `json:"fluxEnabled"`
	OpenCostEnabled    bool   `json:"openCostEnabled"`
	OpenCostConnected  bool   `json:"openCostConnected"`
	OpenCostURL        string `json:"openCostUrl,omitempty"`
	ManagedTailorings  int    `json:"managedTailorings"`
	// TargetKinds are the kinds that Tailorings can target besides Deployment,
	// StatefulSet and DaemonSet, with their state in the cluster.
	TargetKinds []autoscalingv1alpha1.TargetKindStatus `json:"targetKinds,omitempty"`
	BatchMode   bool                                   `json:"batchMode"`
}

// GetAtelier returns the Atelier configuration.
func (h *Handler) GetAtelier(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	atelier, err := h.service.Atelier(ctx)
	if err != nil {
		status := http.StatusInternalServerError
		var notFound *service.NotFoundError
		if errors.As(err, &notFound) {
			status = http.StatusNotFound
		}
		writeError(w, status, err.Error())
		return
	}

	git := service.GitConnectionOf(atelier)
	source, prometheus := service.MetricsSourceSummaryOf(atelier), &atelier.Status.PrometheusConnected
	if h.fleet != nil {
		// Every route of this version needs the right to everything.
		if source, err = h.fleet.MetricsSource(ctx, atelier, access.Everything()); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if git, err = h.fleet.GitConnection(ctx, atelier, access.Everything()); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		prometheus = source.Connected
		if atelier.Spec.MetricsSourceType() != autoscalingv1alpha1.MetricsSourcePrometheus {
			prometheus = new(bool)
		}
	}
	summary := AtelierSummary{
		Name:                 atelier.Name,
		MetricsSource:        source,
		PrometheusURL:        redact.URL(atelier.Spec.Prometheus.URL),
		PrometheusConnected:  prometheus,
		GitProviderType:      string(atelier.Spec.GitProvider.Type),
		GitProviderConnected: git.Connected, GitProviderReason: git.Reason, GitProviderMessage: git.Message,
		ArgoCDEnabled:     atelier.Spec.ArgoCD != nil && atelier.Spec.ArgoCD.Enabled,
		ArgoCDConnected:   atelier.Status.ArgoCDConnected,
		FluxEnabled:       atelier.Spec.Flux != nil && atelier.Spec.Flux.Enabled,
		OpenCostEnabled:   atelier.Spec.OpenCost != nil && atelier.Spec.OpenCost.Enabled,
		OpenCostConnected: atelier.Status.OpenCostConnected,
		ManagedTailorings: int(atelier.Status.ManagedTailorings),
		TargetKinds:       atelier.Status.TargetKinds,
		BatchMode:         atelier.Spec.BatchMode,
	}
	if atelier.Spec.OpenCost != nil {
		summary.OpenCostURL = redact.URL(atelier.Spec.OpenCost.URL)
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    summary,
	})
}
