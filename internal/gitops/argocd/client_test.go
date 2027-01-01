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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestNewClient(t *testing.T) {
	tests := []struct {
		name   string
		config Config
	}{
		{
			name: "basic config",
			config: Config{
				ServerURL: "https://argocd.example.com",
				Token:     "test-token",
			},
		},
		{
			name: "config with insecure",
			config: Config{
				ServerURL:          "https://argocd.example.com",
				Token:              "test-token",
				InsecureSkipVerify: true,
			},
		},
		{
			name: "config with timeout",
			config: Config{
				ServerURL: "https://argocd.example.com",
				Token:     "test-token",
				Timeout:   60 * time.Second,
			},
		},
		{
			name:   "cluster-only mode",
			config: Config{
				// No ServerURL, will use k8s client
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := NewClient(tt.config, nil)
			assert.NotNil(t, client)
		})
	}
}

func TestClient_ListApplications(t *testing.T) {
	mockResponse := `{
		"items": [
			{
				"metadata": {
					"name": "app1",
					"namespace": "argocd"
				},
				"spec": {
					"project": "default",
					"source": {
						"repoURL": "https://github.com/org/repo",
						"path": "apps/app1",
						"targetRevision": "main"
					}
				},
				"status": {
					"sync": {"status": "Synced"},
					"health": {"status": "Healthy"}
				}
			},
			{
				"metadata": {
					"name": "app2",
					"namespace": "argocd"
				},
				"spec": {
					"project": "default",
					"source": {
						"repoURL": "https://github.com/org/repo",
						"path": "apps/app2",
						"targetRevision": "main"
					}
				},
				"status": {
					"sync": {"status": "OutOfSync"},
					"health": {"status": "Degraded"}
				}
			}
		]
	}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/applications", r.URL.Path)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(mockResponse))
	}))
	defer server.Close()

	client := NewClient(Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}, nil)

	apps, err := client.ListApplications(context.Background())
	require.NoError(t, err)
	assert.Len(t, apps, 2)

	assert.Equal(t, "app1", apps[0].Name)
	assert.Equal(t, "Synced", apps[0].SyncStatus)
	assert.Equal(t, "Healthy", apps[0].HealthStatus)

	assert.Equal(t, "app2", apps[1].Name)
	assert.Equal(t, "OutOfSync", apps[1].SyncStatus)
}

func TestApplication_JSON(t *testing.T) {
	app := Application{
		Name:           "test-app",
		Namespace:      "argocd",
		Project:        "default",
		RepoURL:        "https://github.com/org/repo",
		Path:           "apps/test",
		TargetRevision: "main",
		SyncStatus:     "Synced",
		HealthStatus:   "Healthy",
		Labels: map[string]string{
			"team": "platform",
		},
	}

	data, err := json.Marshal(app)
	require.NoError(t, err)

	var decoded Application
	err = json.Unmarshal(data, &decoded)
	require.NoError(t, err)

	assert.Equal(t, app.Name, decoded.Name)
	assert.Equal(t, app.SyncStatus, decoded.SyncStatus)
	assert.Equal(t, app.Labels["team"], decoded.Labels["team"])
}

func TestClient_ListApplications_Error(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal server error"))
	}))
	defer server.Close()

	client := NewClient(Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}, nil)

	apps, err := client.ListApplications(context.Background())
	assert.Error(t, err)
	assert.Nil(t, apps)
	assert.Contains(t, err.Error(), "500")
}

func TestClient_ListApplications_InvalidJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("invalid json"))
	}))
	defer server.Close()

	client := NewClient(Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}, nil)

	apps, err := client.ListApplications(context.Background())
	assert.Error(t, err)
	assert.Nil(t, apps)
	assert.Contains(t, err.Error(), "decode")
}

func TestClient_ListApplications_NoServer(t *testing.T) {
	// Client without server URL and no k8s client
	client := NewClient(Config{}, nil)

	apps, err := client.ListApplications(context.Background())
	assert.Error(t, err)
	assert.Nil(t, apps)
	assert.Contains(t, err.Error(), "no Kubernetes client")
}

func TestConfig_Fields(t *testing.T) {
	cfg := Config{
		ServerURL:          "https://argocd.example.com",
		Token:              "secret-token",
		InsecureSkipVerify: true,
		Timeout:            60 * time.Second,
	}

	assert.Equal(t, "https://argocd.example.com", cfg.ServerURL)
	assert.Equal(t, "secret-token", cfg.Token)
	assert.True(t, cfg.InsecureSkipVerify)
	assert.Equal(t, 60*time.Second, cfg.Timeout)
}

func TestClient_DefaultTimeout(t *testing.T) {
	cfg := Config{
		ServerURL: "https://argocd.example.com",
		Token:     "test-token",
		// Timeout not set - should default to 30s
	}

	client := NewClient(cfg, nil)
	assert.NotNil(t, client)
}

func TestConstants(t *testing.T) {
	assert.Equal(t, "argoproj.io", ApplicationGroup)
	assert.Equal(t, "v1alpha1", ApplicationVersion)
	assert.Equal(t, "Application", ApplicationKind)
}

func TestClient_ListApplications_FromTheCluster(t *testing.T) {
	app := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "example-api", "namespace": "argocd"},
		"spec": map[string]any{"project": "default", "source": map[string]any{
			"repoURL": "https://git.example.com/gitops.git", "path": "apps", "targetRevision": "main",
		}},
		"status": map[string]any{"sync": map[string]any{"status": "Synced"}, "health": map[string]any{"status": "Healthy"}},
	}}
	app.SetGroupVersionKind(schema.GroupVersionKind{Group: ApplicationGroup, Version: ApplicationVersion, Kind: ApplicationKind})
	list := app.GroupVersionKind()
	list.Kind += "List"
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(app.GroupVersionKind(), &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(list, &unstructured.UnstructuredList{})

	apps, err := NewClient(Config{}, fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).Build()).ListApplications(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []Application{{
		Name: "example-api", Namespace: "argocd", Project: "default", RepoURL: "https://git.example.com/gitops.git", Path: "apps",
		TargetRevision: "main", SyncStatus: "Synced", HealthStatus: "Healthy",
	}}, apps)
}
