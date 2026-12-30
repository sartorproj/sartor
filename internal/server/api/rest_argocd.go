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
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/gitops/argocd"
	"github.com/sartorproj/sartor/internal/redact"
)

// ArgoCDAppSummary is a summary of an ArgoCD Application. RepoURL is for
// showing, not for connecting: see redact.RepoURL.
type ArgoCDAppSummary struct {
	Name           string `json:"name"`
	Namespace      string `json:"namespace"`
	Project        string `json:"project"`
	RepoURL        string `json:"repoUrl"`
	Path           string `json:"path"`
	TargetRevision string `json:"targetRevision"`
	SyncStatus     string `json:"syncStatus"`
	HealthStatus   string `json:"healthStatus"`
}

// ArgoCDSyncRequest is a request to sync an ArgoCD application.
type ArgoCDSyncRequest struct {
	Revision string `json:"revision,omitempty"`
	Prune    bool   `json:"prune,omitempty"`
	DryRun   bool   `json:"dryRun,omitempty"`
}

func argoCDAppSummary(app *argocd.Application) ArgoCDAppSummary {
	return ArgoCDAppSummary{
		Name:           app.Name,
		Namespace:      app.Namespace,
		Project:        app.Project,
		RepoURL:        redact.RepoURL(app.RepoURL),
		Path:           app.Path,
		TargetRevision: app.TargetRevision,
		SyncStatus:     app.SyncStatus,
		HealthStatus:   app.HealthStatus,
	}
}

// ListArgoCDApps returns all ArgoCD applications.
func (h *Handler) ListArgoCDApps(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Get Atelier for ArgoCD configuration
	atelier, err := h.service.Atelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if atelier.Spec.ArgoCD == nil || !atelier.Spec.ArgoCD.Enabled {
		writeError(w, http.StatusBadRequest, "ArgoCD integration is not enabled")
		return
	}

	argoCDClient, err := h.createArgoCDClient(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	apps, err := argoCDClient.ListApplications(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	summaries := make([]ArgoCDAppSummary, 0, len(apps))
	for i := range apps {
		summaries = append(summaries, argoCDAppSummary(&apps[i]))
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    summaries,
	})
}

// GetArgoCDApp returns a specific ArgoCD application.
func (h *Handler) GetArgoCDApp(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/argocd/apps/"), "/")
	if len(parts) != 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/argocd/apps/{namespace}/{name}")
		return
	}
	namespace, name := parts[0], parts[1]

	atelier, err := h.service.Atelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if atelier.Spec.ArgoCD == nil || !atelier.Spec.ArgoCD.Enabled {
		writeError(w, http.StatusBadRequest, "ArgoCD integration is not enabled")
		return
	}

	argoCDClient, err := h.createArgoCDClient(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	app, err := argoCDClient.GetApplication(ctx, name, namespace)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    argoCDAppSummary(app),
	})
}

// SyncArgoCDApp triggers a sync for an ArgoCD application.
func (h *Handler) SyncArgoCDApp(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/argocd/apps/"), "/")
	if len(parts) < 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/argocd/apps/{namespace}/{name}/sync")
		return
	}
	namespace, name := parts[0], parts[1]

	atelier, err := h.service.Atelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if atelier.Spec.ArgoCD == nil || !atelier.Spec.ArgoCD.Enabled {
		writeError(w, http.StatusBadRequest, "ArgoCD integration is not enabled")
		return
	}

	// Parse request body
	var syncReq ArgoCDSyncRequest
	if r.Body != nil {
		// Ignore decode errors, use defaults
		_ = json.NewDecoder(r.Body).Decode(&syncReq)
	}

	argoCDClient, err := h.createArgoCDClient(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	result, err := argoCDClient.Sync(ctx, name, namespace, argocd.SyncRequest{
		Revision: syncReq.Revision,
		Prune:    syncReq.Prune,
		DryRun:   syncReq.DryRun,
	})
	h.recordArgoCD(ctx, audit.ArgoCDSync, namespace, name, err, map[string]any{
		"revision": syncReq.Revision, "prune": syncReq.Prune, "dryRun": syncReq.DryRun,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Message: result.Message,
		Data: map[string]string{
			"status": result.Status,
		},
	})
}

// RefreshArgoCDApp triggers a refresh for an ArgoCD application.
func (h *Handler) RefreshArgoCDApp(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/argocd/apps/"), "/")
	if len(parts) < 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/argocd/apps/{namespace}/{name}/refresh")
		return
	}
	namespace, name := parts[0], parts[1]

	atelier, err := h.service.Atelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if atelier.Spec.ArgoCD == nil || !atelier.Spec.ArgoCD.Enabled {
		writeError(w, http.StatusBadRequest, "ArgoCD integration is not enabled")
		return
	}

	hard := r.URL.Query().Get("hard") == "true"

	argoCDClient, err := h.createArgoCDClient(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	result, err := argoCDClient.Refresh(ctx, name, namespace, hard)
	h.recordArgoCD(ctx, audit.ArgoCDRefresh, namespace, name, err, map[string]any{"hard": hard})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: result.Success,
		Message: result.Message,
	})
}

func (h *Handler) recordArgoCD(ctx context.Context, action audit.Action, namespace, name string, err error, details map[string]any) {
	e := audit.Event{
		Action: action, Object: audit.Object{Type: audit.TypeArgoCDApplication, Namespace: namespace, Name: name}, Details: details,
	}
	if err != nil {
		e.Result, e.Reason = audit.Failed, err.Error()
	}
	h.audit.After(ctx, e)
}

// DetectArgoCDApp detects which ArgoCD application manages a workload.
// With the optional cluster parameter the workload runs in another cluster, so
// its labels are not looked up in this cluster's API.
func (h *Handler) DetectArgoCDApp(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	namespace := r.URL.Query().Get("namespace")
	workloadName := r.URL.Query().Get("workload")
	cluster := r.URL.Query().Get("cluster")

	if namespace == "" || workloadName == "" {
		writeError(w, http.StatusBadRequest, "namespace and workload query parameters are required")
		return
	}

	atelier, err := h.service.Atelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if atelier.Spec.ArgoCD == nil || !atelier.Spec.ArgoCD.Enabled {
		writeError(w, http.StatusBadRequest, "ArgoCD integration is not enabled")
		return
	}

	cfg, err := h.argoCDConfig(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	workloads := h.client
	if cluster != "" {
		workloads = nil
	}
	argoCDClient := argocd.NewClient(cfg, workloads)

	app, err := argoCDClient.DetectApplication(ctx, namespace, workloadName)
	if err != nil {
		writeJSON(w, http.StatusOK, Response{
			Success: true,
			Message: "No ArgoCD application found",
			Data:    nil,
		})
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    argoCDAppSummary(app),
	})
}

// createArgoCDClient creates an ArgoCD client from Atelier configuration.
func (h *Handler) createArgoCDClient(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (*argocd.Client, error) {
	cfg, err := h.argoCDConfig(ctx, atelier)
	if err != nil {
		return nil, err
	}
	return argocd.NewClient(cfg, h.client), nil
}

// argoCDConfig reads the ArgoCD client configuration from the Atelier.
func (h *Handler) argoCDConfig(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (argocd.Config, error) {
	cfg := argocd.Config{
		InsecureSkipVerify: atelier.Spec.ArgoCD.InsecureSkipVerify,
	}

	if atelier.Spec.ArgoCD.ServerURL != "" {
		cfg.ServerURL = atelier.Spec.ArgoCD.ServerURL

		if atelier.Spec.ArgoCD.SecretRef != nil {
			secret := &corev1.Secret{}
			if err := h.client.Get(ctx, types.NamespacedName{
				Name:      atelier.Spec.ArgoCD.SecretRef.Name,
				Namespace: atelier.Spec.ArgoCD.SecretRef.Namespace,
			}, secret); err != nil {
				return cfg, err
			}

			if token, ok := secret.Data["token"]; ok {
				cfg.Token = string(token)
			}
		}
	}

	return cfg, nil
}
