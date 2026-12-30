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

package prometheus

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

// The clickhouse package runs these queries on whole clusters and compares the
// results with those of its own.

// gpuBackend answers the queries with answer and records them.
func gpuBackend(t *testing.T, cfg Config, answer func(query string) []sample) (*Client, *[]string) {
	t.Helper()
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.FormValue("query"))
		writeVector(w, answer(r.FormValue("query"))...)
	}))
	t.Cleanup(server.Close)
	cfg.URL = server.URL
	c, err := NewClient(cfg)
	require.NoError(t, err)
	return c, &queries
}

func noGPUs(string) []sample { return nil }

func TestGetGPUClusters(t *testing.T) {
	c, queries := gpuBackend(t, Config{ClusterLabel: "cluster"}, noGPUs)
	got, err := c.GetGPUClusters(t.Context())
	require.NoError(t, err)
	assert.Equal(t, &metrics.GPUClusters{Names: []string{}}, got)
	assert.Len(t, *queries, 1, "one query when no cluster has GPUs")

	c, queries = gpuBackend(t, Config{ClusterLabel: "cluster"}, func(query string) []sample {
		if strings.Contains(query, `cluster=""`) {
			return []sample{{labels: map[string]string{"gpu_metric": "kube_node_info"}, value: "3"}, {labels: map[string]string{"gpu_metric": "DCGM_FI_DEV_FB_USED"}, value: "3"}}
		}
		return []sample{{labels: map[string]string{"cluster": "west"}, value: "1"}, {labels: map[string]string{"cluster": "east"}, value: "1"}, {labels: map[string]string{}, value: "1"}}
	})
	got, err = c.GetGPUClusters(t.Context())
	require.NoError(t, err)
	assert.Equal(t, &metrics.GPUClusters{Names: []string{"east", "west"}, Unlabelled: []string{"DCGM_FI_DEV_FB_USED", "kube_node_info"}}, got)
	assert.Len(t, *queries, 2)

	// Without a cluster label there is one cluster, without a name.
	c, queries = gpuBackend(t, Config{}, func(string) []sample { return []sample{{labels: map[string]string{}, value: "1"}} })
	got, err = c.GetGPUClusters(t.Context())
	require.NoError(t, err)
	assert.Equal(t, &metrics.GPUClusters{Names: []string{""}}, got)
	assert.Len(t, *queries, 1)
}

// VictoriaMetrics rejects queries above 16 KiB, its default -search.maxQueryLen.
func TestGPUQueriesFitVictoriaMetrics(t *testing.T) {
	namespaces := make([]string, 1000)
	for i := range namespaces {
		namespaces[i] = fmt.Sprintf("team-%03d", i)
	}
	for name, scope := range map[string]struct {
		label      string
		cluster    string
		namespaces []string
	}{
		"no label":          {namespaces: []string{"ml"}},
		"namespaces":        {namespaces: namespaces[:20]},
		"long cluster name": {label: "cluster", cluster: strings.Repeat("c", 253), namespaces: namespaces[:220]},
		"many namespaces":   {label: "cluster", cluster: "west", namespaces: namespaces},
	} {
		t.Run(name, func(t *testing.T) {
			c, queries := gpuBackend(t, Config{ClusterLabel: scope.label}, func(query string) []sample {
				if strings.Contains(query, "min_over_time") {
					device := map[string]string{"gpu_metric": "DCGM_FI_DEV_GPU_UTIL", "gpu_uuid": "GPU-0", "gpu_stat": "first"}
					return []sample{{device, "1799999000"}}
				}
				if strings.Contains(query, "kube_node_created") {
					capacity := map[string]string{"gpu_metric": "kube_node_status_capacity", "node": "n", "resource": "nvidia_com_gpu"}
					return []sample{{capacity, "8"}}
				}
				if !strings.Contains(query, "kube_pod_container_resource_requests") || strings.Contains(query, "kube_pod_status_phase") {
					return nil
				}
				var requests []sample
				for _, namespace := range scope.namespaces {
					requests = append(requests, sample{map[string]string{"namespace": namespace, "pod": "a", "container": "app", "resource": "nvidia_com_gpu", "node": "n"}, "1"})
				}
				return requests
			})
			_, err := c.GetGPUSnapshot(t.Context(), metrics.GPUQuery{
				Cluster: scope.cluster, Now: time.Unix(1_800_000_000, 0), Window: 14 * 24 * time.Hour, Longer: 30 * 24 * time.Hour,
			})
			require.NoError(t, err)
			assert.Len(t, *queries, 11)
			longest := 0
			for _, q := range *queries {
				longest = max(longest, len(q))
				_, err := metricsql.Parse(q)
				assert.NoError(t, err, "VictoriaMetrics parses %s", q)
				if scope.label != "" {
					assert.Contains(t, q, `cluster="`+scope.cluster+`"`)
				} else {
					assert.NotContains(t, q, "cluster=")
				}
			}
			assert.LessOrEqual(t, longest, 16<<10)
			t.Logf("the longest query has %d bytes", longest)
		})
	}
}

func TestGetGPUSnapshotCluster(t *testing.T) {
	q := metrics.GPUQuery{Cluster: "west", Now: time.Unix(1_800_000_000, 0), Window: time.Hour}
	c, queries := gpuBackend(t, Config{}, noGPUs)
	_, err := c.GetGPUSnapshot(t.Context(), q)
	require.Error(t, err, "a cluster without a cluster label")
	assert.Empty(t, *queries)

	c, queries = gpuBackend(t, Config{ClusterLabel: "cluster"}, noGPUs)
	_, err = c.GetGPUSnapshot(t.Context(), q)
	require.NoError(t, err)
	assert.Len(t, *queries, 3, "a cluster without GPUs")
}
