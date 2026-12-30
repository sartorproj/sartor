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
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sartorproj/sartor/internal/scan"
)

type gpuReportInput struct{}

// MCPGPUReport is the get_gpu_report result.
type MCPGPUReport struct {
	GeneratedAt   time.Time `json:"generatedAt"`
	Window        string    `json:"window"`
	MetricsSource string    `json:"metricsSource,omitempty"`
	// Message is set when there is no GPU.
	Message  string   `json:"message,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// GPU is that of the discovery report.
	GPU *scan.GPUReport `json:"gpu,omitempty"`
}

func (h *Handler) addGPUReportTool(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:  toolGetGPUReport,
		Title: "Get GPU report",
		Description: "Get how the GPUs of every cluster in the metrics are used, from the last discovery scan: per workload " +
			"the usage, a recommendation (idle, mostlyIdle, fewerGPUs, smallerGPU, mig, timeSlicing, fits, neverRan or " +
			"notMeasured) with its confidence, message and notes, and per node whether it is freed, replaced by a smaller " +
			"machine or stays, with what blocks it. savings are amounts of money for whole nodes that are removed or " +
			"replaced. efficiency is GPU hours that become free on nodes that stay, which doesn't lower the bill: never " +
			"report it as money. Do not add the amounts to CPU and memory savings, because they overlap. " +
			"Nothing is applied. Needs a server with --auto-discover.",
		InputSchema: mustInputSchema[gpuReportInput](nil),
		Annotations: readOnlyAnnotations("Get GPU report"),
	}, h.mcpGetGPUReport)
}

func (h *Handler) mcpGetGPUReport(context.Context, *mcp.CallToolRequest, gpuReportInput) (*mcp.CallToolResult, any, error) {
	if h.discovery == nil {
		return nil, nil, errors.New("discovery is off; start the server with --auto-discover")
	}
	report, err := h.discovery.last()
	if err != nil {
		return nil, nil, err
	}
	out := MCPGPUReport{
		GeneratedAt: report.GeneratedAt, Window: report.Window, MetricsSource: report.MetricsSource,
		Warnings: report.Warnings, GPU: report.GPU,
	}
	if out.GPU == nil {
		out.Message = "No workload with GPUs was found."
	}
	return nil, out, nil
}
