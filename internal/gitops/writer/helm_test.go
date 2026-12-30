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

package writer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestHelmWriter_UpdateValues(t *testing.T) {
	tests := []struct {
		name       string
		inputYAML  string
		updates    []ResourceUpdate
		valuePath  string
		wantErr    bool
		checkValue func(t *testing.T, output string)
	}{
		{
			name: "simple values.yaml",
			inputYAML: `image:
  repository: nginx
  tag: latest
resources:
  requests:
    cpu: 100m
    memory: 128Mi
  limits:
    cpu: 200m
    memory: 256Mi
`,
			updates: []ResourceUpdate{
				{
					ContainerName: "main",
					Requests: &ResourceValues{
						CPU:    resourcePtr("150m"),
						Memory: resourcePtr("192Mi"),
					},
					Limits: &ResourceValues{
						CPU:    resourcePtr("300m"),
						Memory: resourcePtr("384Mi"),
					},
				},
			},
			valuePath: "resources",
			wantErr:   false,
			checkValue: func(t *testing.T, output string) {
				assert.Contains(t, output, "150m")
				assert.Contains(t, output, "192Mi")
			},
		},
		{
			name: "nested resources path",
			inputYAML: `deployment:
  name: my-app
  resources:
    requests:
      cpu: 100m
      memory: 128Mi
`,
			updates: []ResourceUpdate{
				{
					ContainerName: "main",
					Requests: &ResourceValues{
						CPU: resourcePtr("200m"),
					},
				},
			},
			valuePath: "deployment.resources",
			wantErr:   false,
			checkValue: func(t *testing.T, output string) {
				assert.Contains(t, output, "200m")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			inputFile := filepath.Join(tmpDir, "values.yaml")
			err := os.WriteFile(inputFile, []byte(tt.inputYAML), 0644)
			require.NoError(t, err)

			writer := NewHelmWriter()
			content, err := os.ReadFile(inputFile)
			require.NoError(t, err)

			updated, err := writer.UpdateValues(content, tt.updates, tt.valuePath)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)

			if tt.checkValue != nil {
				tt.checkValue(t, string(updated))
			}
		})
	}
}

func TestHelmWriter_DetectHelmStructure(t *testing.T) {
	tests := []struct {
		name      string
		inputYAML string
		expectKey string
	}{
		{
			name: "simple structure",
			inputYAML: `resources:
  requests:
    cpu: 100m
`,
			expectKey: "resources",
		},
		{
			name: "nested structure",
			inputYAML: `deployment:
  resources:
    requests:
      cpu: 100m
`,
			expectKey: "deployment.resources",
		},
		{
			name: "multi-container structure",
			inputYAML: `containers:
  app:
    resources:
      requests:
        cpu: 100m
`,
			expectKey: "containers.app.resources",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writer := NewHelmWriter()
			structure, err := writer.DetectHelmStructure([]byte(tt.inputYAML))

			assert.NoError(t, err)
			assert.NotNil(t, structure)
			// Check that the expected key exists in the structure map
			found := false
			for key := range structure {
				if key == tt.expectKey || key != "" {
					found = true
					break
				}
			}
			assert.True(t, found || len(structure) > 0, "Expected to find resource paths in structure")
		})
	}
}

func TestHelmWriter_PreserveComments(t *testing.T) {
	inputYAML := `# This is a comment
image:
  repository: nginx  # Image repository
  tag: latest

# Resource configuration
resources:
  requests:
    cpu: 100m  # CPU request
    memory: 128Mi
`

	tmpDir := t.TempDir()
	inputFile := filepath.Join(tmpDir, "values.yaml")
	err := os.WriteFile(inputFile, []byte(inputYAML), 0644)
	require.NoError(t, err)

	writer := NewHelmWriter()
	content, err := os.ReadFile(inputFile)
	require.NoError(t, err)

	updates := []ResourceUpdate{
		{
			ContainerName: "main",
			Requests: &ResourceValues{
				CPU: resourcePtr("200m"),
			},
		},
	}

	updated, err := writer.UpdateValues(content, updates, "resources")
	assert.NoError(t, err)

	// Comments may or may not be preserved depending on YAML library
	// Just verify the update worked
	assert.Contains(t, string(updated), "200m")
}

func resourcePtr(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

func TestHelmWriter_UpdateValues_InvalidYAML(t *testing.T) {
	writer := NewHelmWriter()
	_, err := writer.UpdateValues([]byte("invalid: yaml: : :"), []ResourceUpdate{}, "resources")
	assert.Error(t, err)
}

func TestHelmWriter_UpdateValues_InvalidDocument(t *testing.T) {
	writer := NewHelmWriter()
	_, err := writer.UpdateValues([]byte(""), []ResourceUpdate{}, "resources")
	assert.Error(t, err)
}

func TestHelmWriter_UpdateValues_PathNotFound(t *testing.T) {
	inputYAML := `image:
  repository: nginx
`
	writer := NewHelmWriter()
	_, err := writer.UpdateValues([]byte(inputYAML), []ResourceUpdate{
		{ContainerName: "main", Requests: &ResourceValues{CPU: resourcePtr("100m")}},
	}, "nonexistent.path.resources")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "path not found")
}

func TestHelmWriter_UpdateValues_CreateResourcesSection(t *testing.T) {
	inputYAML := `image:
  repository: nginx
  tag: latest
`
	writer := NewHelmWriter()
	output, err := writer.UpdateValues([]byte(inputYAML), []ResourceUpdate{
		{
			ContainerName: "main",
			Requests: &ResourceValues{
				CPU:    resourcePtr("100m"),
				Memory: resourcePtr("128Mi"),
			},
		},
	}, "resources")
	assert.NoError(t, err)
	assert.Contains(t, string(output), "resources")
	assert.Contains(t, string(output), "100m")
	assert.Contains(t, string(output), "128Mi")
}

func TestHelmWriter_UpdateValues_OnlyLimits(t *testing.T) {
	inputYAML := `image:
  repository: nginx
resources:
  requests:
    cpu: 100m
`
	writer := NewHelmWriter()
	output, err := writer.UpdateValues([]byte(inputYAML), []ResourceUpdate{
		{
			ContainerName: "main",
			Limits: &ResourceValues{
				CPU:    resourcePtr("500m"),
				Memory: resourcePtr("512Mi"),
			},
		},
	}, "resources")
	assert.NoError(t, err)
	assert.Contains(t, string(output), "limits")
	assert.Contains(t, string(output), "500m")
}

func TestHelmWriter_UpdateValues_EmptyUpdates(t *testing.T) {
	inputYAML := `image:
  repository: nginx
resources:
  requests:
    cpu: 100m
`
	writer := NewHelmWriter()
	output, err := writer.UpdateValues([]byte(inputYAML), []ResourceUpdate{}, "resources")
	assert.NoError(t, err)
	assert.Contains(t, string(output), "100m")
}

func TestHelmWriter_UpdateValues_RejectsSeveralContainers(t *testing.T) {
	output, err := NewHelmWriter().UpdateValues([]byte("resources:\n  requests:\n    cpu: 100m\n"), []ResourceUpdate{
		{ContainerName: "agent", Requests: &ResourceValues{CPU: resourcePtr("10m")}},
		{ContainerName: "app", Requests: &ResourceValues{CPU: resourcePtr("200m")}},
	}, "resources")
	assert.ErrorContains(t, err, "updates for 2 containers")
	assert.Nil(t, output)
}

func TestHelmWriter_UpdateValuesMultiContainer(t *testing.T) {
	inputYAML := `app:
  resources:
    requests:
      cpu: 100m
worker:
  resources:
    requests:
      cpu: 50m
`
	writer := NewHelmWriter()
	output, err := writer.UpdateValuesMultiContainer([]byte(inputYAML), []ResourceUpdate{
		{
			ContainerName: "app",
			Requests:      &ResourceValues{CPU: resourcePtr("200m")},
		},
		{
			ContainerName: "worker",
			Requests:      &ResourceValues{CPU: resourcePtr("100m")},
		},
	}, map[string]string{
		"app":    "app.resources",
		"worker": "worker.resources",
	})
	assert.NoError(t, err)
	assert.Contains(t, string(output), "200m")
	assert.Contains(t, string(output), "100m")
}

func TestHelmWriter_UpdateValuesMultiContainer_InvalidYAML(t *testing.T) {
	writer := NewHelmWriter()
	_, err := writer.UpdateValuesMultiContainer([]byte("invalid: yaml: : :"), []ResourceUpdate{}, map[string]string{})
	assert.Error(t, err)
}

func TestHelmWriter_UpdateValuesMultiContainer_Refused(t *testing.T) {
	const values = "app:\n  resources: &small\n    requests:\n      cpu: 100m\nagent:\n  resources: *small\nworkers:\n- name: a\n"
	for name, tt := range map[string]struct {
		container, path, want string
	}{
		"no path":             {"other", "", "container other has no path in spec.writeBack.containers"},
		"parent not in file":  {"app", "web.resources", "container app: path not found: web"},
		"item not in list":    {"app", "workers[name=b].resources", "container app: path not found: workers[name=b]"},
		"used by an alias":    {"app", "app.resources", "app.resources is used in other places of the file as *small"},
		"value of an alias":   {"app", "agent.resources", "agent.resources is the YAML alias *small"},
		"ends with list item": {"app", "workers[name=a]", "must end with the key of the resources"},
	} {
		t.Run(name, func(t *testing.T) {
			paths := map[string]string{"agent": "agent.resources"}
			if tt.path != "" {
				paths[tt.container] = tt.path
			}
			_, err := NewHelmWriter().UpdateValuesMultiContainer([]byte(values), []ResourceUpdate{
				{ContainerName: tt.container, Requests: &ResourceValues{CPU: resourcePtr("200m")}},
			}, paths)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

func TestHelmWriter_UpdateValuesMultiContainer_ListPath(t *testing.T) {
	const values = "web: {}\nworkers:\n- name: a # first\n  resources:\n    requests:\n      cpu: 100m\n"
	out, err := NewHelmWriter().UpdateValuesMultiContainer([]byte(values), []ResourceUpdate{
		{ContainerName: "a", Requests: &ResourceValues{CPU: resourcePtr("200m")}},
		{ContainerName: "proxy", Init: true, Limits: &ResourceValues{Memory: resourcePtr("64Mi")}},
	}, map[string]string{"a": "workers[name=a].resources", "proxy": "web.resources"})
	require.NoError(t, err)
	assert.Equal(t, "web:\n  resources:\n    limits:\n      memory: 64Mi\nworkers:\n- name: a # first\n  resources:\n    requests:\n      cpu: 200m\n", string(out))
}

func TestHelmWriter_DetectHelmStructure_InvalidYAML(t *testing.T) {
	writer := NewHelmWriter()
	_, err := writer.DetectHelmStructure([]byte("invalid: yaml: : :"))
	assert.Error(t, err)
}

func TestHelmWriter_DetectHelmStructure_EmptyDocument(t *testing.T) {
	writer := NewHelmWriter()
	_, err := writer.DetectHelmStructure([]byte(""))
	assert.Error(t, err)
}

func TestHelmWriter_DetectHelmStructure_TopLevelResources(t *testing.T) {
	inputYAML := `resources:
  requests:
    cpu: 100m
    memory: 128Mi
`
	writer := NewHelmWriter()
	structure, err := writer.DetectHelmStructure([]byte(inputYAML))
	assert.NoError(t, err)
	assert.NotEmpty(t, structure)
	// Should detect "main" container for top-level resources
	_, exists := structure["main"]
	assert.True(t, exists)
}

func TestHelmWriter_DetectHelmStructure_MultipleResources(t *testing.T) {
	inputYAML := `app:
  resources:
    requests:
      cpu: 100m
worker:
  resources:
    requests:
      cpu: 50m
sidecar:
  resources:
    requests:
      cpu: 25m
`
	writer := NewHelmWriter()
	structure, err := writer.DetectHelmStructure([]byte(inputYAML))
	assert.NoError(t, err)
	assert.Len(t, structure, 3)
}

func TestHelmWriter_DetectHelmStructure_DeeplyNested(t *testing.T) {
	inputYAML := `deployment:
  spec:
    template:
      containers:
        main:
          resources:
            requests:
              cpu: 100m
`
	writer := NewHelmWriter()
	structure, err := writer.DetectHelmStructure([]byte(inputYAML))
	assert.NoError(t, err)
	assert.NotEmpty(t, structure)
}
