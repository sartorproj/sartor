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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestReadContainers(t *testing.T) {
	content := `apiVersion: v1
kind: Service
metadata:
  name: api
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
      - name: api
        resources:
          requests: {cpu: 250m, memory: "1Gi"}
          limits:
            cpu: invalid
            memory: 2Gi
      - name: sidecar
`
	got, err := ReadContainers([]byte(content), ManifestTarget{Kind: "Deployment", Name: "api"})
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "250m", got["api"].Requests.CPU.String())
	assert.Equal(t, "1Gi", got["api"].Requests.Memory.String())
	assert.Nil(t, got["api"].Limits.CPU)
	assert.Equal(t, "2Gi", got["api"].Limits.Memory.String())
	assert.Equal(t, ResourceUpdate{ContainerName: "sidecar", Requests: &ResourceValues{}, Limits: &ResourceValues{}}, got["sidecar"])

	_, err = ReadContainers([]byte(content), ManifestTarget{Kind: "Deployment", Name: "worker"})
	assert.Error(t, err)
}

func TestReadHelmValues(t *testing.T) {
	content := []byte("api:\n  resources:\n    requests:\n      cpu: 1\n    limits:\n      memory: 512Mi\n")
	got, err := ReadHelmValues(content, "api.resources")
	require.NoError(t, err)
	assert.Equal(t, "1", got.Requests.CPU.String())
	assert.Nil(t, got.Requests.Memory)
	assert.Equal(t, "512Mi", got.Limits.Memory.String())

	got, err = ReadHelmValues(content, "worker.resources")
	require.NoError(t, err)
	assert.Equal(t, ResourceUpdate{Requests: &ResourceValues{}, Limits: &ResourceValues{}}, got)

	_, err = ReadHelmValues([]byte("- a\n"), "api.resources")
	assert.Error(t, err)
}

// TestReadHelmValues_NestedMerges has mappings that merge the one before many times, and loops.
func TestReadHelmValues_NestedMerges(t *testing.T) {
	var b strings.Builder
	b.WriteString("a0: &a0 {x: 1}\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&b, "a%d: &a%d {<<: [%s]}\n", i, i, strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*a%d , ", i-1), 6), ", "))
	}
	b.WriteString("last: &last {memory: 1Gi}\nloop: &loop {<<: *loop }\n")
	b.WriteString("api: {resources: {limits: {<<: [*loop , *a30 , *last ]}, requests: {<<: *a30 }}}\n")
	content := []byte(b.String())
	start := time.Now()
	got, err := ReadHelmValues(content, "api.resources")
	require.NoError(t, err)
	assert.Equal(t, "1Gi", got.Limits.Memory.String())
	assert.Nil(t, got.Requests.Memory)

	f, err := parseYAMLFile(content)
	require.NoError(t, err)
	root, err := f.rootMapping(0)
	require.NoError(t, err)
	for key, has := range map[string]bool{"x": true, "memory": false} {
		assert.Equal(t, has, inMergeKey(findKey(root, "a30"), key, map[*yaml.Node]bool{}))
	}
	assert.False(t, inMergeKey(findKey(root, "loop"), "memory", map[*yaml.Node]bool{}))
	assert.Less(t, time.Since(start), 5*time.Second)
}
