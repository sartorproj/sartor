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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/scan"
)

// TestDiscovery_AllGPUClusters: CPU and memory are those of one cluster, GPUs
// those of all, also when they can't be read.
func TestDiscovery_AllGPUClusters(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.FormValue("query")
		result := `{"metric":{"container":"app"},"value":[0,"0.1"]}`
		switch {
		case query == "vector(1)":
			result = `{"metric":{},"value":[0,"1"]}`
		case strings.HasPrefix(query, "max_over_time((max by (cluster)"):
			result = `{"metric":{"cluster":"east"},"value":[0,"1"]},{"metric":{"cluster":"west"},"value":[0,"1"]}`
		case strings.HasPrefix(query, "count by (gpu_metric)"):
			result = `{"metric":{"gpu_metric":"kube_node_labels"},"value":[0,"1"]}`
		case strings.Contains(query, "DCGM") || strings.Contains(query, "nvidia") || strings.Contains(query, "kube_node"):
			http.Error(w, "too slow", http.StatusBadGateway)
			return
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[%s]}}`, result)
	}))
	t.Cleanup(backend.Close)
	atelier := atelierFor(backend.URL)
	atelier.Spec.Prometheus.ClusterLabel = "cluster"
	atelier.Spec.Pricing = &autoscalingv1alpha1.PricingConfig{Provider: "aws"}
	h := NewHandler(readOnlyClient(t, atelier, discoveryDeployment("apps", "example-api")))
	report, err := h.service.scanCluster(context.Background(), DiscoveryOptions{Cluster: "east"})
	require.NoError(t, err)
	assert.Len(t, report.Workloads, 1)
	require.NotNil(t, report.GPU)
	require.Len(t, report.GPU.Clusters, 2)
	for i, name := range []string{"east", "west"} {
		assert.Equal(t, name, report.GPU.Clusters[i].Name)
		require.NotEmpty(t, report.GPU.Clusters[i].Warnings)
	}
	require.Len(t, report.GPU.Warnings, 1)
	assert.Equal(t, "Series without the cluster label cluster are ignored: kube_node_labels.", report.GPU.Warnings[0].Message)
}

func TestDiscoveryGPUPrices(t *testing.T) {
	noOpenCost := func() (pricing.UnitPrice, error) { return pricing.UnitPrice{}, errors.New("not used") }
	p, notes := discoveryGPUPrices(nil, noOpenCost)
	assert.Nil(t, p, "no amounts without spec.pricing")
	assert.Empty(t, notes)

	p, notes = discoveryGPUPrices(&autoscalingv1alpha1.PricingConfig{Provider: "AWS", GPUs: []autoscalingv1alpha1.GPUPrice{
		{Model: "l4", PerHour: "0.4"}, {Model: "t4", PerHour: "0.0"}, {Model: "a40", PerHour: "1"},
	}}, noOpenCost)
	assert.Equal(t, []string{"aws", "us-east-1"}, []string{p.Provider, p.Region})
	assert.Equal(t, pricing.GPUPrices{"l4": 0.4, "a40": 1}, p.Own)
	require.Len(t, notes, 2)
	assert.Contains(t, notes[0], "not a price above zero for t4")
	assert.Contains(t, notes[1], "a40 is not known")
	east, west := p.Unit("aws", "us-east-1"), p.Unit("aws", "eu-west-1")
	require.True(t, east.Priced())
	require.True(t, west.Priced())
	assert.NotEqual(t, *east.CPUPricePerCoreHour, *west.CPUPricePerCoreHour, "the price where the node runs")
	unknown, nowhere := p.Unit("azure", ""), p.Unit("aws", "moon-1")
	assert.False(t, unknown.Priced(), "never the price of the default region")
	assert.False(t, nowhere.Priced())

	p, _ = discoveryGPUPrices(&autoscalingv1alpha1.PricingConfig{CPUPerCoreHour: "0.01", MemoryPerGiBHour: "0.002"}, noOpenCost)
	assert.Empty(t, p.Provider)
	own := p.Unit("", "")
	require.NotNil(t, own.CPUPricePerCoreHour)
	assert.InDelta(t, 0.01, *own.CPUPricePerCoreHour, 1e-9)
	assert.Empty(t, own.Currency)

	calls := 0
	atelier := atelierFor("http://prometheus.example")
	atelier.Spec.OpenCost = &autoscalingv1alpha1.OpenCostConfig{}
	openCost := NewHandler(newFakeClient()).service.discoveryOpenCost(context.Background(), atelier)
	_, first := openCost()
	_, second := openCost()
	assert.Equal(t, first, second)
	p, _ = discoveryGPUPrices(&autoscalingv1alpha1.PricingConfig{Source: "opencost"}, func() (pricing.UnitPrice, error) {
		calls++
		return pricing.UnitPrice{CPUPerCoreHour: 1, MemoryPerGiBHour: 2, Source: pricing.SourceOpenCost}, nil
	})
	unit := p.Unit("aws", "us-east-1")
	assert.Equal(t, pricing.SourceOpenCost, unit.Source)
	assert.Equal(t, 1, calls)
}

func TestMCP_GPUReport(t *testing.T) {
	h := NewHandler(newFakeClient())
	cs := connectMCP(t, h)
	requireToolError(t, callTool(t, cs, toolGetGPUReport, nil), "--auto-discover")
	h.service.discovery = &discovery{}
	requireToolError(t, callTool(t, cs, toolGetGPUReport, nil), "not finished yet")

	h.service.discovery.report = &scan.Report{Window: "168h", MetricsSource: "Atelier default"}
	got := decodeTool[MCPGPUReport](t, callTool(t, cs, toolGetGPUReport, nil))
	assert.Nil(t, got.GPU)
	assert.Equal(t, "No workload with GPUs was found.", got.Message)

	h.service.discovery.report.GPU = &scan.GPUReport{Clusters: []scan.GPUCluster{{Name: "east", Machines: scan.MachinesFromLabels}}}
	h.service.discovery.err, h.service.discovery.failedAt = errors.New("down"), time.Now()
	got = decodeTool[MCPGPUReport](t, callTool(t, cs, toolGetGPUReport, nil))
	assert.Empty(t, got.Message)
	assert.Equal(t, "Atelier default", got.MetricsSource)
	require.Len(t, got.GPU.Clusters, 1)
	assert.Equal(t, "east", got.GPU.Clusters[0].Name)
	require.Len(t, got.Warnings, 1)
	assert.Contains(t, got.Warnings[0], "out of date")
}
