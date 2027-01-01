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

package opencost

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewClient(t *testing.T) {
	tests := []struct {
		name    string
		config  Config
		wantErr bool
	}{
		{
			name: "valid config",
			config: Config{
				URL: "http://opencost:9003",
			},
			wantErr: false,
		},
		{
			name: "config with insecure skip verify",
			config: Config{
				URL:                "https://opencost:9003",
				InsecureSkipVerify: true,
			},
			wantErr: false,
		},
		{
			name: "config with custom timeout",
			config: Config{
				URL:     "http://opencost:9003",
				Timeout: 60 * time.Second,
			},
			wantErr: false,
		},
		{
			name: "empty URL",
			config: Config{
				URL: "",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := NewClient(tt.config)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, client)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, client)
			}
		})
	}
}

func TestClient_GetAllocations(t *testing.T) {
	// Create a mock server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/allocation" {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		// Check query params
		window := r.URL.Query().Get("window")
		aggregate := r.URL.Query().Get("aggregate")

		if window == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		response := AllocationResponse{
			Code:   200,
			Status: "success",
			Data: []map[string]*AllocationEntry{
				{
					"default": {
						Name: "default",
						Properties: AllocationProperties{
							Namespace: "default",
							Cluster:   "test-cluster",
						},
						CPUCores:        0.5,
						CPUCost:         0.025,
						CPUEfficiency:   0.8,
						RAMBytes:        536870912,
						RAMCost:         0.01,
						RAMEfficiency:   0.7,
						TotalCost:       0.035,
						TotalEfficiency: 0.75,
					},
				},
			},
		}

		// Use aggregate to filter response
		_ = aggregate

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()

	client, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)

	ctx := context.Background()

	t.Run("basic allocation request", func(t *testing.T) {
		resp, err := client.GetAllocations(ctx, AllocationRequest{
			Window:    "7d",
			Aggregate: "namespace",
		})
		require.NoError(t, err)
		assert.Equal(t, 200, resp.Code)
		assert.Equal(t, "success", resp.Status)
		assert.Len(t, resp.Data, 1)
		assert.NotNil(t, resp.Data[0]["default"])
	})

	t.Run("default window and aggregate", func(t *testing.T) {
		resp, err := client.GetAllocations(ctx, AllocationRequest{})
		require.NoError(t, err)
		assert.Equal(t, 200, resp.Code)
	})

	t.Run("with step and resolution", func(t *testing.T) {
		resp, err := client.GetAllocations(ctx, AllocationRequest{
			Window:     "7d",
			Aggregate:  "namespace",
			Step:       "1d",
			Resolution: "1m",
		})
		require.NoError(t, err)
		assert.Equal(t, 200, resp.Code)
	})
}

func TestClient_GetAllocations_Error(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)

	ctx := context.Background()
	resp, err := client.GetAllocations(ctx, AllocationRequest{Window: "7d"})

	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "unexpected status code: 500")
}

func TestClient_HealthCheck(t *testing.T) {
	t.Run("healthy server", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code": 200, "status": "success", "data": []}`))
		}))
		defer server.Close()

		client, err := NewClient(Config{URL: server.URL})
		require.NoError(t, err)

		ctx := context.Background()
		err = client.HealthCheck(ctx)
		assert.NoError(t, err)
	})

	t.Run("unhealthy server", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer server.Close()

		client, err := NewClient(Config{URL: server.URL})
		require.NoError(t, err)

		ctx := context.Background()
		err = client.HealthCheck(ctx)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "returned status 503")
	})
}

func TestClient_GetMetrics(t *testing.T) {
	metricsData := `# HELP container_cpu_allocation container_cpu_allocation Percent of a single CPU used
# TYPE container_cpu_allocation gauge
container_cpu_allocation{container="app",namespace="default",pod="test-pod",node="node1"} 0.5
# HELP container_memory_allocation_bytes container_memory_allocation_bytes Bytes of RAM used
# TYPE container_memory_allocation_bytes gauge
container_memory_allocation_bytes{container="app",namespace="default",pod="test-pod",node="node1"} 536870912
# HELP kube_node_status_capacity_cpu_cores kube_node_status_capacity_cpu_cores Node Capacity CPU Cores
# TYPE kube_node_status_capacity_cpu_cores gauge
kube_node_status_capacity_cpu_cores{node="node1"} 8
# HELP kube_node_status_capacity_memory_bytes kube_node_status_capacity_memory_bytes Node Capacity Memory Bytes
# TYPE kube_node_status_capacity_memory_bytes gauge
kube_node_status_capacity_memory_bytes{node="node1"} 17179869184
# HELP node_cpu_hourly_cost node_cpu_hourly_cost Hourly cost per vCPU
# TYPE node_cpu_hourly_cost gauge
node_cpu_hourly_cost{node="node1",instance="node1"} 0.05
# HELP node_ram_hourly_cost node_ram_hourly_cost Hourly cost per GiB of memory
# TYPE node_ram_hourly_cost gauge
node_ram_hourly_cost{node="node1",instance="node1"} 0.01
# HELP node_total_hourly_cost node_total_hourly_cost Total node cost per hour
# TYPE node_total_hourly_cost gauge
node_total_hourly_cost{node="node1",instance="node1"} 0.15
`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(metricsData))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	client, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)

	ctx := context.Background()
	metrics, err := client.GetMetrics(ctx)

	require.NoError(t, err)
	assert.Len(t, metrics.ContainerCPUAllocations, 1)
	assert.Len(t, metrics.ContainerMemoryAllocations, 1)
	assert.NotNil(t, metrics.NodeCapacity)
	assert.Equal(t, 8.0, metrics.NodeCapacity.CPUCores)
	assert.Len(t, metrics.NodeCPUHourlyCosts, 1)
}

func TestParsePrometheusMetrics(t *testing.T) {
	sampleMetrics := `# HELP container_cpu_allocation container_cpu_allocation Percent of a single CPU used in a minute
# TYPE container_cpu_allocation gauge
container_cpu_allocation{container="app",instance="node1",namespace="default",node="node1",pod="sample-app-1-abc123"} 0.05
container_cpu_allocation{container="controller",instance="node1",namespace="sartor-system",node="node1",pod="sartor-controller-xyz789"} 0.1
# HELP container_memory_allocation_bytes container_memory_allocation_bytes Bytes of RAM used
# TYPE container_memory_allocation_bytes gauge
container_memory_allocation_bytes{container="app",instance="node1",namespace="default",node="node1",pod="sample-app-1-abc123"} 67108864
container_memory_allocation_bytes{container="controller",instance="node1",namespace="sartor-system",node="node1",pod="sartor-controller-xyz789"} 134217728
# HELP container_gpu_allocation container_gpu_allocation GPU used
# TYPE container_gpu_allocation gauge
container_gpu_allocation{container="app",instance="node1",namespace="default",node="node1",pod="sample-app-1-abc123"} 0
# HELP kube_node_status_capacity_cpu_cores kube_node_status_capacity_cpu_cores Node Capacity CPU Cores
# TYPE kube_node_status_capacity_cpu_cores gauge
kube_node_status_capacity_cpu_cores{node="node1",uid="abc123"} 10
# HELP kube_node_status_capacity_memory_bytes kube_node_status_capacity_memory_bytes Node Capacity Memory Bytes
# TYPE kube_node_status_capacity_memory_bytes gauge
kube_node_status_capacity_memory_bytes{node="node1",uid="abc123"} 8383180800
# HELP kubecost_cluster_info kubecost_cluster_info ClusterInfo
# TYPE kubecost_cluster_info gauge
kubecost_cluster_info{id="default-cluster",provider="custom",version="1.34",clusterprofile="development"} 1
# HELP node_cpu_hourly_cost node_cpu_hourly_cost Hourly cost per vCPU
# TYPE node_cpu_hourly_cost gauge
node_cpu_hourly_cost{node="node1",instance="node1",provider_id=""} 0.05
# HELP node_ram_hourly_cost node_ram_hourly_cost Hourly cost per GiB of memory
# TYPE node_ram_hourly_cost gauge
node_ram_hourly_cost{node="node1",instance="node1",provider_id=""} 0.01
# HELP node_total_hourly_cost node_total_hourly_cost Total node cost per hour
# TYPE node_total_hourly_cost gauge
node_total_hourly_cost{node="node1",instance="node1",provider_id=""} 0.15
# HELP kube_node_status_allocatable_cpu_cores kube_node_status_allocatable_cpu_cores Node Allocatable CPU Cores
# TYPE kube_node_status_allocatable_cpu_cores gauge
kube_node_status_allocatable_cpu_cores{node="node1"} 9.5
# HELP kube_node_status_allocatable_memory_bytes kube_node_status_allocatable_memory_bytes Node Allocatable Memory Bytes
# TYPE kube_node_status_allocatable_memory_bytes gauge
kube_node_status_allocatable_memory_bytes{node="node1"} 8000000000
# HELP pod_pvc_allocation pod_pvc_allocation PVC allocation
# TYPE pod_pvc_allocation gauge
pod_pvc_allocation{persistentvolume="pv1",namespace="default",pod="pod1"} 10737418240
# HELP pv_hourly_cost pv_hourly_cost PV hourly cost
# TYPE pv_hourly_cost gauge
pv_hourly_cost{persistentvolume="pv1"} 0.005
# HELP kubecost_load_balancer_cost kubecost_load_balancer_cost LB cost
# TYPE kubecost_load_balancer_cost gauge
kubecost_load_balancer_cost{namespace="default",service="my-svc"} 0.01
# HELP kubecost_network_zone_egress_cost kubecost_network_zone_egress_cost Network zone egress cost
# TYPE kubecost_network_zone_egress_cost gauge
kubecost_network_zone_egress_cost{namespace="default",service="my-svc"} 0.001
# HELP kubecost_network_region_egress_cost kubecost_network_region_egress_cost Network region egress cost
# TYPE kubecost_network_region_egress_cost gauge
kubecost_network_region_egress_cost{namespace="default",service="my-svc"} 0.005
# HELP kubecost_network_internet_egress_cost kubecost_network_internet_egress_cost Network internet egress cost
# TYPE kubecost_network_internet_egress_cost gauge
kubecost_network_internet_egress_cost{namespace="default",service="my-svc"} 0.01
# HELP kubecost_cluster_management_cost kubecost_cluster_management_cost Cluster management cost
# TYPE kubecost_cluster_management_cost gauge
kubecost_cluster_management_cost 0.05
# HELP node_gpu_count node_gpu_count Node GPU count
# TYPE node_gpu_count gauge
node_gpu_count{node="node1",instance="node1",provider_id=""} 2
# HELP kube_pod_container_resource_requests kube_pod_container_resource_requests Pod resource requests
# TYPE kube_pod_container_resource_requests gauge
kube_pod_container_resource_requests{container="app",namespace="default",pod="pod1",node="node1",resource="cpu"} 0.1
`

	reader := strings.NewReader(sampleMetrics)
	metrics, err := parsePrometheusMetrics(reader)
	require.NoError(t, err)

	// Verify container allocations
	assert.Len(t, metrics.ContainerCPUAllocations, 2)
	assert.Len(t, metrics.ContainerMemoryAllocations, 2)
	assert.Len(t, metrics.ContainerGPUAllocations, 1)

	// Verify node capacity
	require.NotNil(t, metrics.NodeCapacity)
	assert.Equal(t, 10.0, metrics.NodeCapacity.CPUCores)
	assert.Equal(t, 8383180800.0, metrics.NodeCapacity.MemoryBytes)

	// Verify node allocatable
	require.NotNil(t, metrics.NodeAllocatable)
	assert.Equal(t, 9.5, metrics.NodeAllocatable.CPUCores)

	// Verify cluster info
	require.NotNil(t, metrics.ClusterInfo)
	assert.Equal(t, "default-cluster", metrics.ClusterInfo.ID)
	assert.Equal(t, "custom", metrics.ClusterInfo.Provider)
	assert.Equal(t, "1.34", metrics.ClusterInfo.Version)
	assert.Equal(t, "development", metrics.ClusterInfo.ClusterProfile)

	// Verify node costs
	assert.Len(t, metrics.NodeCPUHourlyCosts, 1)
	assert.Len(t, metrics.NodeRAMHourlyCosts, 1)
	assert.Len(t, metrics.NodeTotalHourlyCosts, 1)
	assert.Len(t, metrics.NodeGPUCounts, 1)
	assert.Equal(t, 2, metrics.NodeGPUCounts[0].Count)

	// Verify PVC and PV
	assert.Len(t, metrics.PodPVCAllocations, 1)
	assert.Len(t, metrics.PVHourlyCosts, 1)

	// Verify network costs
	assert.Len(t, metrics.NetworkZoneEgressCosts, 1)
	assert.Len(t, metrics.NetworkRegionEgressCosts, 1)
	assert.Len(t, metrics.NetworkInternetEgressCosts, 1)

	// Verify load balancer costs
	assert.Len(t, metrics.LoadBalancerCosts, 1)

	// Verify cluster management cost
	assert.Equal(t, 0.05, metrics.ClusterManagementCost)

	// Verify pod resource requests
	assert.Len(t, metrics.PodResourceRequests, 1)
}

func TestParsePrometheusMetrics_EmptyAndComments(t *testing.T) {
	metricsData := `# This is a comment
# Another comment

# Empty line above


`
	reader := strings.NewReader(metricsData)
	metrics, err := parsePrometheusMetrics(reader)

	require.NoError(t, err)
	assert.Empty(t, metrics.ContainerCPUAllocations)
}

func TestParsePrometheusMetrics_InvalidValues(t *testing.T) {
	metricsData := `container_cpu_allocation{container="app",namespace="default"} invalid
container_cpu_allocation{container="app2",namespace="default"} 0.5
`
	reader := strings.NewReader(metricsData)
	metrics, err := parsePrometheusMetrics(reader)

	require.NoError(t, err)
	// Should skip the invalid value and parse the valid one
	assert.Len(t, metrics.ContainerCPUAllocations, 1)
}

func TestAllocationResponse_Structures(t *testing.T) {
	t.Run("AllocationEntry", func(t *testing.T) {
		entry := AllocationEntry{
			Name: "test",
			Properties: AllocationProperties{
				Namespace:      "default",
				Controller:     "my-deployment",
				ControllerKind: "Deployment",
			},
			CPUCores:         0.5,
			CPUCost:          0.025,
			CPUEfficiency:    0.8,
			RAMBytes:         536870912,
			RAMCost:          0.01,
			RAMEfficiency:    0.7,
			GPUCount:         1,
			GPUCost:          0.5,
			NetworkCost:      0.001,
			PVCost:           0.005,
			LoadBalancerCost: 0.01,
			SharedCost:       0.002,
			TotalCost:        0.603,
			TotalEfficiency:  0.75,
		}

		data, err := json.Marshal(entry)
		require.NoError(t, err)

		var decoded AllocationEntry
		err = json.Unmarshal(data, &decoded)
		require.NoError(t, err)

		assert.Equal(t, entry.Name, decoded.Name)
		assert.Equal(t, entry.CPUCores, decoded.CPUCores)
		assert.Equal(t, entry.TotalCost, decoded.TotalCost)
	})
}

// TestLiveOpenCostAPI tests against a live OpenCost instance.
// Run with: go test -v -run TestLiveOpenCostAPI -tags=integration
// Requires OpenCost to be port-forwarded to localhost:9003
func TestLiveOpenCostAPI(t *testing.T) {
	// Skip if not running integration tests
	if os.Getenv("OPENCOST_INTEGRATION_TEST") != "true" {
		t.Skip("Skipping integration test. Set OPENCOST_INTEGRATION_TEST=true to run")
	}

	// Default to localhost if not specified
	opencostURL := os.Getenv("OPENCOST_URL")
	if opencostURL == "" {
		opencostURL = "http://localhost:9003"
	}

	client, err := NewClient(Config{
		URL:     opencostURL,
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	ctx := context.Background()

	t.Run("HealthCheck", func(t *testing.T) {
		err := client.HealthCheck(ctx)
		if err != nil {
			t.Errorf("HealthCheck failed: %v", err)
		}
	})

	t.Run("GetMetrics", func(t *testing.T) {
		metrics, err := client.GetMetrics(ctx)
		if err != nil {
			t.Errorf("GetMetrics failed: %v", err)
			return
		}

		t.Logf("Container CPU Allocations: %d", len(metrics.ContainerCPUAllocations))
		t.Logf("Container Memory Allocations: %d", len(metrics.ContainerMemoryAllocations))
	})
}

// Helper test for newMetricsResponse
func TestNewMetricsResponse(t *testing.T) {
	metrics := newMetricsResponse()

	assert.NotNil(t, metrics)
	assert.NotNil(t, metrics.ContainerCPUAllocations)
	assert.NotNil(t, metrics.ContainerMemoryAllocations)
	assert.NotNil(t, metrics.ContainerGPUAllocations)
	assert.NotNil(t, metrics.PodPVCAllocations)
	assert.NotNil(t, metrics.NodeCPUHourlyCosts)
	assert.NotNil(t, metrics.NodeRAMHourlyCosts)
	assert.NotNil(t, metrics.NodeGPUHourlyCosts)
	assert.NotNil(t, metrics.NodeTotalHourlyCosts)
	assert.NotNil(t, metrics.NodeGPUCounts)
	assert.NotNil(t, metrics.PVHourlyCosts)
	assert.NotNil(t, metrics.LoadBalancerCosts)
	assert.NotNil(t, metrics.NetworkZoneEgressCosts)
	assert.NotNil(t, metrics.NetworkRegionEgressCosts)
	assert.NotNil(t, metrics.NetworkInternetEgressCosts)
	assert.NotNil(t, metrics.PodResourceRequests)
}

// Test context cancellation
func TestClient_ContextCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate slow response
		time.Sleep(2 * time.Second)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, err := NewClient(Config{URL: server.URL, Timeout: 5 * time.Second})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err = client.GetAllocations(ctx, AllocationRequest{Window: "7d"})
	assert.Error(t, err)
}

// Test URL parsing error
func TestClient_InvalidBaseURL(t *testing.T) {
	client, err := NewClient(Config{URL: "://invalid-url"})
	require.NoError(t, err)

	ctx := context.Background()
	_, err = client.GetAllocations(ctx, AllocationRequest{Window: "7d"})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid base URL")
}

// TestClient_ErrorsWithoutCredentials asks addresses with a user, a password and a token.
func TestClient_ErrorsWithoutCredentials(t *testing.T) {
	const secret = "hunter2"
	for _, rest := range []string{"127.0.0.1:1/?token=" + secret, "[::1"} {
		client, err := NewClient(Config{URL: "http://" + secret + "-user:" + secret + "@" + rest})
		if err != nil {
			assert.NotContains(t, err.Error(), secret)
			continue
		}
		_, allocations := client.GetAllocations(t.Context(), AllocationRequest{Window: "7d"})
		_, metrics := client.GetMetrics(t.Context())
		for _, err := range []error{allocations, metrics, client.HealthCheck(t.Context())} {
			require.Error(t, err)
			assert.NotContains(t, err.Error(), secret)
		}
	}
}

// Ensure _ = fmt is used
var _ = fmt.Sprint
