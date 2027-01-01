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

// Package opencost provides a client for the OpenCost API.
package opencost

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/httptransport"
	"github.com/sartorproj/sartor/internal/redact"
)

// Config holds configuration for the OpenCost client.
type Config struct {
	// URL is the base URL of the OpenCost API (e.g., "http://opencost:9003")
	URL string
	// InsecureSkipVerify skips TLS certificate verification
	InsecureSkipVerify bool
	// Timeout is the HTTP client timeout
	Timeout time.Duration
}

// Client is an OpenCost API client.
type Client struct {
	httpClient *http.Client
	baseURL    string
}

var transports = httptransport.New(nil)

// NewClient creates a new OpenCost client.
func NewClient(cfg Config) (*Client, error) {
	if cfg.URL == "" {
		return nil, fmt.Errorf("opencost URL is required")
	}

	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}

	transport := transports.Get(cfg.InsecureSkipVerify)
	httpClient := &http.Client{Transport: transport, Timeout: timeout}
	if redact.HasSecret(cfg.URL) {
		httpClient = httptransport.NewClient(transport, timeout)
	}
	return &Client{httpClient: httpClient, baseURL: cfg.URL}, nil
}

// AllocationResponse represents the response from the OpenCost allocation API.
type AllocationResponse struct {
	Code    int                           `json:"code"`
	Status  string                        `json:"status"`
	Data    []map[string]*AllocationEntry `json:"data"`
	Message string                        `json:"message,omitempty"`
}

// AllocationEntry represents a single allocation entry from OpenCost.
type AllocationEntry struct {
	Name       string               `json:"name"`
	Properties AllocationProperties `json:"properties"`
	Window     Window               `json:"window"`
	Start      string               `json:"start"`
	End        string               `json:"end"`
	Minutes    float64              `json:"minutes"`

	// CPU
	CPUCores              float64 `json:"cpuCores"`
	CPUCoreRequestAverage float64 `json:"cpuCoreRequestAverage"`
	CPUCoreUsageAverage   float64 `json:"cpuCoreUsageAverage"`
	CPUCoreHours          float64 `json:"cpuCoreHours"`
	CPUCost               float64 `json:"cpuCost"`
	CPUCostAdjustment     float64 `json:"cpuCostAdjustment"`
	CPUEfficiency         float64 `json:"cpuEfficiency"`

	// GPU
	GPUCount          float64 `json:"gpuCount"`
	GPUHours          float64 `json:"gpuHours"`
	GPUCost           float64 `json:"gpuCost"`
	GPUCostAdjustment float64 `json:"gpuCostAdjustment"`

	// Memory (RAM)
	RAMBytes              float64 `json:"ramBytes"`
	RAMByteRequestAverage float64 `json:"ramByteRequestAverage"`
	RAMByteUsageAverage   float64 `json:"ramByteUsageAverage"`
	RAMByteHours          float64 `json:"ramByteHours"`
	RAMCost               float64 `json:"ramCost"`
	RAMCostAdjustment     float64 `json:"ramCostAdjustment"`
	RAMEfficiency         float64 `json:"ramEfficiency"`

	// Network
	NetworkTransferBytes  float64 `json:"networkTransferBytes"`
	NetworkReceiveBytes   float64 `json:"networkReceiveBytes"`
	NetworkCost           float64 `json:"networkCost"`
	NetworkCostAdjustment float64 `json:"networkCostAdjustment"`

	// Persistent Volume
	PVBytes          float64     `json:"pvBytes"`
	PVByteHours      float64     `json:"pvByteHours"`
	PVCost           float64     `json:"pvCost"`
	PVCostAdjustment float64     `json:"pvCostAdjustment"`
	PVs              interface{} `json:"pvs"`

	// Load Balancer
	LoadBalancerCost           float64 `json:"loadBalancerCost"`
	LoadBalancerCostAdjustment float64 `json:"loadBalancerCostAdjustment"`

	// Totals
	SharedCost      float64     `json:"sharedCost"`
	ExternalCost    float64     `json:"externalCost"`
	TotalCost       float64     `json:"totalCost"`
	TotalEfficiency float64     `json:"totalEfficiency"`
	RawAllocation   interface{} `json:"rawAllocationOnly"`
}

// AllocationProperties contains metadata about the allocation.
type AllocationProperties struct {
	Cluster        string `json:"cluster,omitempty"`
	Node           string `json:"node,omitempty"`
	Namespace      string `json:"namespace,omitempty"`
	Controller     string `json:"controller,omitempty"`
	ControllerKind string `json:"controllerKind,omitempty"`
	Service        string `json:"service,omitempty"`
	Pod            string `json:"pod,omitempty"`
	Container      string `json:"container,omitempty"`
	ProviderID     string `json:"providerID,omitempty"`
}

// Window represents a time window.
type Window struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// AllocationRequest represents parameters for querying allocations.
type AllocationRequest struct {
	// Window is the duration of time to query. Examples: "today", "yesterday", "week", "month", "lastweek", "lastmonth", "7d", "30m", "12h"
	Window string
	// Aggregate is the field to aggregate by. Examples: "cluster", "node", "namespace", "controller", "controllerKind", "service", "pod", "container"
	Aggregate string
	// Step is the duration of a single allocation set (optional)
	Step string
	// Resolution is the Prometheus query resolution (optional, default "1m")
	Resolution string
}

// GetAllocations queries the OpenCost allocation API.
func (c *Client) GetAllocations(ctx context.Context, req AllocationRequest) (*AllocationResponse, error) {
	if req.Window == "" {
		req.Window = "7d"
	}
	if req.Aggregate == "" {
		req.Aggregate = "namespace"
	}

	// Build URL
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid base URL: %w", redact.Error(err))
	}
	u.Path = "/allocation"

	// Add query parameters
	q := u.Query()
	q.Set("window", req.Window)
	q.Set("aggregate", req.Aggregate)
	if req.Step != "" {
		q.Set("step", req.Step)
	}
	if req.Resolution != "" {
		q.Set("resolution", req.Resolution)
	}
	u.RawQuery = q.Encode()

	// Create request
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", redact.Error(err))
	}
	httpReq.Header.Set("Accept", "application/json")

	// Execute request
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to execute request: %w", redact.Error(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	// Parse response
	var allocResp AllocationResponse
	if err := json.NewDecoder(resp.Body).Decode(&allocResp); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &allocResp, nil
}

// HealthCheck checks if OpenCost is reachable.
func (c *Client) HealthCheck(ctx context.Context) error {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return fmt.Errorf("invalid base URL: %w", redact.Error(err))
	}
	u.Path = "/allocation"
	q := u.Query()
	q.Set("window", "1h")
	q.Set("aggregate", "cluster")
	u.RawQuery = q.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", redact.Error(err))
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("failed to connect to OpenCost: %w", redact.Error(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("OpenCost returned status %d", resp.StatusCode)
	}

	return nil
}

// MetricsResponse represents parsed Prometheus metrics from OpenCost.
// Based on OpenCost metrics documentation: https://opencost.io/docs/integrations/metrics
type MetricsResponse struct {
	// Resource Allocation Metrics
	ContainerCPUAllocations    []ContainerAllocation `json:"containerCpuAllocations"`
	ContainerMemoryAllocations []ContainerAllocation `json:"containerMemoryAllocations"`
	ContainerGPUAllocations    []ContainerAllocation `json:"containerGpuAllocations"`
	PodPVCAllocations          []PVCAllocation       `json:"podPvcAllocations"`

	// Node Cost Metrics
	NodeCPUHourlyCosts   []NodeCost `json:"nodeCpuHourlyCosts"`
	NodeRAMHourlyCosts   []NodeCost `json:"nodeRamHourlyCosts"`
	NodeGPUHourlyCosts   []NodeCost `json:"nodeGpuHourlyCosts"`
	NodeTotalHourlyCosts []NodeCost `json:"nodeTotalHourlyCosts"`
	NodeGPUCounts        []NodeGPU  `json:"nodeGpuCounts"`

	// Storage Cost Metrics
	PVHourlyCosts     []PVCost `json:"pvHourlyCosts"`
	LoadBalancerCosts []LBCost `json:"loadBalancerCosts"`

	// Network Cost Metrics
	NetworkZoneEgressCosts     []NetworkCost `json:"networkZoneEgressCosts"`
	NetworkRegionEgressCosts   []NetworkCost `json:"networkRegionEgressCosts"`
	NetworkInternetEgressCosts []NetworkCost `json:"networkInternetEgressCosts"`

	// Cluster Metrics
	ClusterManagementCost float64      `json:"clusterManagementCost"`
	ClusterInfo           *ClusterInfo `json:"clusterInfo"`

	// Kubernetes State Metrics
	NodeCapacity        *NodeCapacity        `json:"nodeCapacity"`
	NodeAllocatable     *NodeAllocatable     `json:"nodeAllocatable"`
	PodResourceRequests []PodResourceRequest `json:"podResourceRequests"`

	// Nodes has the capacity and the allocatable resources of every node by its
	// name. NodeCapacity and NodeAllocatable only have those of one.
	Nodes map[string]*NodeResources `json:"-"`
}

// NodeResources are the capacity and the allocatable resources of a node.
type NodeResources struct {
	Capacity, Allocatable NodeAmounts
}

// NodeAmounts are amounts of the resources of a node.
type NodeAmounts struct {
	CPUCores, MemoryBytes float64
}

func (m *MetricsResponse) node(name string) *NodeResources {
	n := m.Nodes[name]
	if n == nil {
		n = &NodeResources{}
		m.Nodes[name] = n
	}
	return n
}

// ContainerAllocation represents container-level resource allocation.
type ContainerAllocation struct {
	Container string  `json:"container"`
	Namespace string  `json:"namespace"`
	Pod       string  `json:"pod"`
	Node      string  `json:"node"`
	Value     float64 `json:"value"`
}

// NodeCapacity represents node capacity information.
type NodeCapacity struct {
	Node           string  `json:"node"`
	CPUCores       float64 `json:"cpuCores"`
	MemoryBytes    float64 `json:"memoryBytes"`
	Pods           int     `json:"pods"`
	EphemeralBytes float64 `json:"ephemeralBytes"`
}

// NodeAllocatable represents node allocatable resources.
type NodeAllocatable struct {
	Node           string  `json:"node"`
	CPUCores       float64 `json:"cpuCores"`
	MemoryBytes    float64 `json:"memoryBytes"`
	Pods           int     `json:"pods"`
	EphemeralBytes float64 `json:"ephemeralBytes"`
}

// PodResourceRequest represents pod resource requests.
type PodResourceRequest struct {
	Container string  `json:"container"`
	Namespace string  `json:"namespace"`
	Pod       string  `json:"pod"`
	Node      string  `json:"node"`
	Resource  string  `json:"resource"`
	Value     float64 `json:"value"`
}

// ClusterInfo represents cluster information from OpenCost.
type ClusterInfo struct {
	ID             string `json:"id"`
	Provider       string `json:"provider"`
	Version        string `json:"version"`
	Region         string `json:"region"`
	ClusterProfile string `json:"clusterProfile"`
}

// NodeCost represents node-level cost metrics.
type NodeCost struct {
	Node       string  `json:"node"`
	Instance   string  `json:"instance"`
	ProviderID string  `json:"providerId"`
	Value      float64 `json:"value"`
}

// NodeGPU represents node GPU count.
type NodeGPU struct {
	Node       string `json:"node"`
	Instance   string `json:"instance"`
	ProviderID string `json:"providerId"`
	Count      int    `json:"count"`
}

// PVCAllocation represents PVC allocation for a pod.
type PVCAllocation struct {
	PersistentVolume string  `json:"persistentVolume"`
	Namespace        string  `json:"namespace"`
	Pod              string  `json:"pod"`
	Bytes            float64 `json:"bytes"`
}

// PVCost represents persistent volume cost.
type PVCost struct {
	PersistentVolume string  `json:"persistentVolume"`
	HourlyCost       float64 `json:"hourlyCost"`
}

// LBCost represents load balancer cost.
type LBCost struct {
	Namespace  string  `json:"namespace"`
	Service    string  `json:"service"`
	HourlyCost float64 `json:"hourlyCost"`
}

// NetworkCost represents network egress cost.
type NetworkCost struct {
	Namespace string  `json:"namespace"`
	Service   string  `json:"service"`
	CostPerGB float64 `json:"costPerGb"`
}

// GetMetrics fetches and parses OpenCost Prometheus metrics.
func (c *Client) GetMetrics(ctx context.Context) (*MetricsResponse, error) {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid base URL: %w", redact.Error(err))
	}
	u.Path = "/metrics"

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", redact.Error(err))
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to execute request: %w", redact.Error(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	return parsePrometheusMetrics(resp.Body)
}

// parsePrometheusMetrics parses Prometheus text format metrics from OpenCost.
func parsePrometheusMetrics(reader io.Reader) (*MetricsResponse, error) {
	metrics := newMetricsResponse()

	// Regex patterns for parsing Prometheus metrics
	metricLineRegex := regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{([^}]*)\})?\s+(.+)$`)
	labelRegex := regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="([^"]*)"`)

	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		// Skip comments and empty lines
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		matches := metricLineRegex.FindStringSubmatch(line)
		if matches == nil {
			continue
		}

		metricName := matches[1]
		labelsStr := matches[3]
		valueStr := matches[4]

		// Parse value
		value, err := strconv.ParseFloat(valueStr, 64)
		if err != nil {
			continue
		}

		// Parse labels
		labels := parseLabels(labelRegex, labelsStr)

		// Process the metric
		processMetric(metrics, metricName, labels, value)
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading metrics: %w", err)
	}

	return metrics, nil
}

// newMetricsResponse creates a new initialized MetricsResponse.
func newMetricsResponse() *MetricsResponse {
	return &MetricsResponse{
		ContainerCPUAllocations:    []ContainerAllocation{},
		ContainerMemoryAllocations: []ContainerAllocation{},
		ContainerGPUAllocations:    []ContainerAllocation{},
		PodPVCAllocations:          []PVCAllocation{},
		NodeCPUHourlyCosts:         []NodeCost{},
		NodeRAMHourlyCosts:         []NodeCost{},
		NodeGPUHourlyCosts:         []NodeCost{},
		NodeTotalHourlyCosts:       []NodeCost{},
		NodeGPUCounts:              []NodeGPU{},
		PVHourlyCosts:              []PVCost{},
		LoadBalancerCosts:          []LBCost{},
		NetworkZoneEgressCosts:     []NetworkCost{},
		NetworkRegionEgressCosts:   []NetworkCost{},
		NetworkInternetEgressCosts: []NetworkCost{},
		PodResourceRequests:        []PodResourceRequest{},
		Nodes:                      map[string]*NodeResources{},
	}
}

// parseLabels parses Prometheus labels from a label string.
func parseLabels(labelRegex *regexp.Regexp, labelsStr string) map[string]string {
	labels := make(map[string]string)
	labelMatches := labelRegex.FindAllStringSubmatch(labelsStr, -1)
	for _, lm := range labelMatches {
		labels[lm[1]] = lm[2]
	}
	return labels
}

// processMetric processes a single Prometheus metric and adds it to the response.
func processMetric(metrics *MetricsResponse, metricName string, labels map[string]string, value float64) {
	switch metricName {
	case "container_cpu_allocation", "container_memory_allocation_bytes", "container_gpu_allocation":
		processContainerAllocation(metrics, metricName, labels, value)
	case "pod_pvc_allocation":
		metrics.PodPVCAllocations = append(metrics.PodPVCAllocations, PVCAllocation{
			PersistentVolume: labels["persistentvolume"],
			Namespace:        labels["namespace"],
			Pod:              labels["pod"],
			Bytes:            value,
		})
	case "node_cpu_hourly_cost", "node_ram_hourly_cost", "node_gpu_hourly_cost", "node_total_hourly_cost":
		processNodeCost(metrics, metricName, labels, value)
	case "node_gpu_count":
		metrics.NodeGPUCounts = append(metrics.NodeGPUCounts, NodeGPU{
			Node:       labels["node"],
			Instance:   labels["instance"],
			ProviderID: labels["provider_id"],
			Count:      int(value),
		})
	case "pv_hourly_cost":
		metrics.PVHourlyCosts = append(metrics.PVHourlyCosts, PVCost{
			PersistentVolume: labels["persistentvolume"],
			HourlyCost:       value,
		})
	case "kubecost_load_balancer_cost":
		metrics.LoadBalancerCosts = append(metrics.LoadBalancerCosts, LBCost{
			Namespace:  labels["namespace"],
			Service:    labels["service"],
			HourlyCost: value,
		})
	case "kubecost_network_zone_egress_cost", "kubecost_network_region_egress_cost", "kubecost_network_internet_egress_cost":
		processNetworkCost(metrics, metricName, labels, value)
	case "kubecost_cluster_management_cost":
		metrics.ClusterManagementCost = value
	case "kubecost_cluster_info":
		metrics.ClusterInfo = &ClusterInfo{
			ID:             labels["id"],
			Provider:       labels["provider"],
			Version:        labels["version"],
			Region:         labels["region"],
			ClusterProfile: labels["clusterprofile"],
		}
	case "kube_node_status_capacity_cpu_cores", "kube_node_status_capacity_memory_bytes":
		processNodeCapacity(metrics, metricName, labels, value)
	case "kube_node_status_allocatable_cpu_cores", "kube_node_status_allocatable_memory_bytes":
		processNodeAllocatable(metrics, metricName, labels, value)
	case "kube_pod_container_resource_requests":
		metrics.PodResourceRequests = append(metrics.PodResourceRequests, PodResourceRequest{
			Container: labels["container"],
			Namespace: labels["namespace"],
			Pod:       labels["pod"],
			Node:      labels["node"],
			Resource:  labels["resource"],
			Value:     value,
		})
	}
}

// processContainerAllocation handles container allocation metrics.
func processContainerAllocation(metrics *MetricsResponse, metricName string, labels map[string]string, value float64) {
	alloc := ContainerAllocation{
		Container: labels["container"],
		Namespace: labels["namespace"],
		Pod:       labels["pod"],
		Node:      labels["node"],
		Value:     value,
	}
	switch metricName {
	case "container_cpu_allocation":
		metrics.ContainerCPUAllocations = append(metrics.ContainerCPUAllocations, alloc)
	case "container_memory_allocation_bytes":
		metrics.ContainerMemoryAllocations = append(metrics.ContainerMemoryAllocations, alloc)
	case "container_gpu_allocation":
		metrics.ContainerGPUAllocations = append(metrics.ContainerGPUAllocations, alloc)
	}
}

// processNodeCost handles node cost metrics.
func processNodeCost(metrics *MetricsResponse, metricName string, labels map[string]string, value float64) {
	cost := NodeCost{
		Node:       labels["node"],
		Instance:   labels["instance"],
		ProviderID: labels["provider_id"],
		Value:      value,
	}
	switch metricName {
	case "node_cpu_hourly_cost":
		metrics.NodeCPUHourlyCosts = append(metrics.NodeCPUHourlyCosts, cost)
	case "node_ram_hourly_cost":
		metrics.NodeRAMHourlyCosts = append(metrics.NodeRAMHourlyCosts, cost)
	case "node_gpu_hourly_cost":
		metrics.NodeGPUHourlyCosts = append(metrics.NodeGPUHourlyCosts, cost)
	case "node_total_hourly_cost":
		metrics.NodeTotalHourlyCosts = append(metrics.NodeTotalHourlyCosts, cost)
	}
}

// processNetworkCost handles network egress cost metrics.
func processNetworkCost(metrics *MetricsResponse, metricName string, labels map[string]string, value float64) {
	cost := NetworkCost{
		Namespace: labels["namespace"],
		Service:   labels["service"],
		CostPerGB: value,
	}
	switch metricName {
	case "kubecost_network_zone_egress_cost":
		metrics.NetworkZoneEgressCosts = append(metrics.NetworkZoneEgressCosts, cost)
	case "kubecost_network_region_egress_cost":
		metrics.NetworkRegionEgressCosts = append(metrics.NetworkRegionEgressCosts, cost)
	case "kubecost_network_internet_egress_cost":
		metrics.NetworkInternetEgressCosts = append(metrics.NetworkInternetEgressCosts, cost)
	}
}

// processNodeCapacity handles node capacity metrics.
func processNodeCapacity(metrics *MetricsResponse, metricName string, labels map[string]string, value float64) {
	if metrics.NodeCapacity == nil {
		metrics.NodeCapacity = &NodeCapacity{Node: labels["node"]}
	}
	switch metricName {
	case "kube_node_status_capacity_cpu_cores":
		metrics.NodeCapacity.CPUCores = value
		metrics.node(labels["node"]).Capacity.CPUCores = value
	case "kube_node_status_capacity_memory_bytes":
		metrics.NodeCapacity.MemoryBytes = value
		metrics.node(labels["node"]).Capacity.MemoryBytes = value
	}
}

// processNodeAllocatable handles node allocatable metrics.
func processNodeAllocatable(metrics *MetricsResponse, metricName string, labels map[string]string, value float64) {
	if metrics.NodeAllocatable == nil {
		metrics.NodeAllocatable = &NodeAllocatable{Node: labels["node"]}
	}
	switch metricName {
	case "kube_node_status_allocatable_cpu_cores":
		metrics.NodeAllocatable.CPUCores = value
		metrics.node(labels["node"]).Allocatable.CPUCores = value
	case "kube_node_status_allocatable_memory_bytes":
		metrics.NodeAllocatable.MemoryBytes = value
		metrics.node(labels["node"]).Allocatable.MemoryBytes = value
	}
}
