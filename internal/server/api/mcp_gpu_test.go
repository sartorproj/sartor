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
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/scan"
	"github.com/sartorproj/sartor/internal/service"
)

func TestMCP_GPUReport(t *testing.T) {
	cs := connectMCP(t, NewHandler(newFakeClient()))
	requireToolError(t, callTool(t, cs, toolGetGPUReport, nil), "discovery is off; start the server with --auto-discover")

	var down atomic.Bool
	h := NewHandler(readOnlyClient(t, atelierFor(usageBackend(t, &down, nil).URL), discoveryDeployment("apps", "example-api")))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.StartDiscovery(ctx, service.DiscoveryOptions{Interval: time.Hour})
	cs = connectMCP(t, h)
	var res *mcp.CallToolResult
	require.Eventually(t, func() bool {
		res = callTool(t, cs, toolGetGPUReport, nil)
		return !res.IsError
	}, 10*time.Second, 10*time.Millisecond)
	got := decodeTool[MCPGPUReport](t, res)
	assert.Nil(t, got.GPU)
	assert.Equal(t, "No workload with GPUs was found.", got.Message)
	assert.Equal(t, "168h", got.Window)
}

func TestGPUReportOf(t *testing.T) {
	got := gpuReportOf(&scan.Report{
		Window: "168h", MetricsSource: "Atelier default", Warnings: []string{"This report is out of date"},
		GPU: &scan.GPUReport{Clusters: []scan.GPUCluster{{Name: "east", Machines: scan.MachinesFromLabels}}},
	})
	assert.Empty(t, got.Message)
	assert.Equal(t, "Atelier default", got.MetricsSource)
	require.Len(t, got.GPU.Clusters, 1)
	assert.Equal(t, "east", got.GPU.Clusters[0].Name)
	assert.Equal(t, []string{"This report is out of date"}, got.Warnings)
}
