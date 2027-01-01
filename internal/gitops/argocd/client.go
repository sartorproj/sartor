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

package argocd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/httptransport"
)

const (
	// ApplicationGVR is the GroupVersionResource for ArgoCD Applications.
	ApplicationGroup   = "argoproj.io"
	ApplicationVersion = "v1alpha1"
	ApplicationKind    = "Application"
)

// Config holds configuration for the ArgoCD client.
type Config struct {
	// ServerURL is the ArgoCD server URL (e.g., "https://argocd.example.com").
	ServerURL string
	// Token is the ArgoCD API token.
	Token string
	// InsecureSkipVerify skips TLS verification.
	InsecureSkipVerify bool
	// Timeout is the request timeout.
	Timeout time.Duration
}

// Client provides methods to interact with ArgoCD.
type Client struct {
	config     Config
	httpClient *http.Client
	k8sClient  client.Client
}

var transports = httptransport.New(nil)

// NewClient creates a new ArgoCD client.
func NewClient(cfg Config, k8sClient client.Client) *Client {
	if cfg.Timeout == 0 {
		cfg.Timeout = 30 * time.Second
	}

	return &Client{
		config:     cfg,
		httpClient: httptransport.NewClient(transports.Get(cfg.InsecureSkipVerify), cfg.Timeout),
		k8sClient:  k8sClient,
	}
}

// Application represents an ArgoCD Application.
type Application struct {
	Name           string            `json:"name"`
	Namespace      string            `json:"namespace"`
	Project        string            `json:"project"`
	RepoURL        string            `json:"repoURL"`
	Path           string            `json:"path"`
	TargetRevision string            `json:"targetRevision"`
	SyncStatus     string            `json:"syncStatus"`
	HealthStatus   string            `json:"healthStatus"`
	Labels         map[string]string `json:"labels,omitempty"`
}

// ListApplications lists all ArgoCD applications.
func (c *Client) ListApplications(ctx context.Context) ([]Application, error) {
	if c.config.ServerURL == "" {
		return c.listApplicationsFromCluster(ctx)
	}

	url := fmt.Sprintf("%s/api/v1/applications", strings.TrimSuffix(c.config.ServerURL, "/"))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+c.config.Token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to list applications: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ArgoCD API returned %d: %s", resp.StatusCode, string(body))
	}

	var response struct {
		Items []struct {
			Metadata struct {
				Name      string            `json:"name"`
				Namespace string            `json:"namespace"`
				Labels    map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Project string `json:"project"`
				Source  struct {
					RepoURL        string `json:"repoURL"`
					Path           string `json:"path"`
					TargetRevision string `json:"targetRevision"`
				} `json:"source"`
			} `json:"spec"`
			Status struct {
				Sync struct {
					Status string `json:"status"`
				} `json:"sync"`
				Health struct {
					Status string `json:"status"`
				} `json:"health"`
			} `json:"status"`
		} `json:"items"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	apps := make([]Application, 0, len(response.Items))
	for _, item := range response.Items {
		apps = append(apps, Application{
			Name:           item.Metadata.Name,
			Namespace:      item.Metadata.Namespace,
			Project:        item.Spec.Project,
			RepoURL:        item.Spec.Source.RepoURL,
			Path:           item.Spec.Source.Path,
			TargetRevision: item.Spec.Source.TargetRevision,
			SyncStatus:     item.Status.Sync.Status,
			HealthStatus:   item.Status.Health.Status,
			Labels:         item.Metadata.Labels,
		})
	}

	return apps, nil
}

// listApplicationsFromCluster lists applications directly from the cluster.
func (c *Client) listApplicationsFromCluster(ctx context.Context) ([]Application, error) {
	if c.k8sClient == nil {
		return nil, fmt.Errorf("no Kubernetes client available")
	}

	appList := &unstructured.UnstructuredList{}
	appList.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   ApplicationGroup,
		Version: ApplicationVersion,
		Kind:    "ApplicationList",
	})

	if err := c.k8sClient.List(ctx, appList); err != nil {
		return nil, fmt.Errorf("failed to list ArgoCD applications: %w", err)
	}

	apps := make([]Application, 0, len(appList.Items))
	for _, item := range appList.Items {
		app := Application{
			Name:      item.GetName(),
			Namespace: item.GetNamespace(),
			Labels:    item.GetLabels(),
		}

		// Extract spec fields
		if spec, ok := item.Object["spec"].(map[string]interface{}); ok {
			if project, ok := spec["project"].(string); ok {
				app.Project = project
			}
			if source, ok := spec["source"].(map[string]interface{}); ok {
				if repoURL, ok := source["repoURL"].(string); ok {
					app.RepoURL = repoURL
				}
				if path, ok := source["path"].(string); ok {
					app.Path = path
				}
				if targetRevision, ok := source["targetRevision"].(string); ok {
					app.TargetRevision = targetRevision
				}
			}
		}

		// Extract status fields
		if status, ok := item.Object["status"].(map[string]interface{}); ok {
			if sync, ok := status["sync"].(map[string]interface{}); ok {
				if syncStatus, ok := sync["status"].(string); ok {
					app.SyncStatus = syncStatus
				}
			}
			if health, ok := status["health"].(map[string]interface{}); ok {
				if healthStatus, ok := health["status"].(string); ok {
					app.HealthStatus = healthStatus
				}
			}
		}

		apps = append(apps, app)
	}

	return apps, nil
}
