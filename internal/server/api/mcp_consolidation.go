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
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/server/auth"
)

const (
	defaultBlockers = 20
	maxBlockers     = 100
)

type consolidationInput struct {
	Cluster string `json:"cluster,omitempty" jsonschema:"only this cluster; all clusters with an agent when omitted"`
	Limit   int    `json:"limit,omitempty" jsonschema:"how many blockers of each cluster to return, the largest saving first (default 20, at most 100)"`
}

// MCPConsolidation is the get_consolidation_blockers result.
type MCPConsolidation struct {
	Clusters []MCPClusterConsolidation `json:"clusters"`
}

// MCPClusterConsolidation is what is known about the nodes of one cluster.
type MCPClusterConsolidation struct {
	Cluster string                   `json:"cluster"`
	State   fleet.ConsolidationState `json:"state"`
	// Message says why nothing new is known.
	Message string `json:"message,omitempty"`
	// The rest is absent without a report.
	CollectedAt *time.Time                     `json:"collectedAt,omitempty"`
	Partial     bool                           `json:"partial,omitempty"`
	Missing     []string                       `json:"missing,omitempty"`
	Notes       []string                       `json:"notes,omitempty"`
	Autoscalers []consolidation.AutoscalerInfo `json:"autoscalers,omitempty"`
	Pricing     *consolidation.Pricing         `json:"pricing,omitempty"`
	Totals      *consolidation.Totals          `json:"totals,omitempty"`
	Blockers    []consolidation.Blocker        `json:"blockers,omitempty"`
	// BlockerCount is how many there are, also beyond the limit.
	BlockerCount int `json:"blockerCount"`
}

func (h *Handler) addConsolidationTool(server *mcp.Server) {
	const title = "Get consolidation blockers"
	mcp.AddTool(server, &mcp.Tool{
		Name:  toolGetConsolidation,
		Title: title,
		Description: "Get what keeps Karpenter or the Cluster Autoscaler from removing nodes whose pods would fit elsewhere, per " +
			"cluster with an agent: the object to change (such as a PodDisruptionBudget or a NodePool), the workloads, the number of " +
			"nodes, a fix with its warning, and the monthly price of the nodes that could go. alone is what fixing only this blocker " +
			"brings, and totals.removable what fixing all of them brings, with each node counted once: never add up the blockers. " +
			"reason says why there is no amount, for example because the pods fit nowhere else or it has lasted less than a day. " +
			"Do not add the amounts to CPU, memory or GPU savings, because they can be about the same nodes. A state other than " +
			"ready means that nothing new is known, not that nothing blocks. Nothing is ever changed in a cluster.",
		InputSchema: mustInputSchema[consolidationInput](func(s *jsonschema.Schema) {
			low, high := 1.0, float64(maxBlockers)
			s.Properties["limit"].Minimum, s.Properties["limit"].Maximum = &low, &high
		}),
		Annotations: readOnlyAnnotations(title),
	}, h.mcpGetConsolidation)
}

func (h *Handler) mcpGetConsolidation(ctx context.Context, _ *mcp.CallToolRequest, in consolidationInput) (*mcp.CallToolResult, any, error) {
	if h.fleet == nil {
		return nil, nil, errors.New("nodes are not checked; start the server with --enable-analysis")
	}
	list, err := h.fleet.Consolidations(ctx)
	if err != nil {
		return nil, nil, err
	}
	limit := in.Limit
	if limit == 0 {
		limit = defaultBlockers
	}
	out := MCPConsolidation{Clusters: []MCPClusterConsolidation{}}
	caller := auth.CallerOf(ctx)
	for _, c := range list {
		if in.Cluster != "" && c.Cluster != in.Cluster || !caller.May(auth.Read, auth.Object{Cluster: c.Cluster}) {
			continue
		}
		item := MCPClusterConsolidation{Cluster: c.Cluster, State: c.State, Message: c.Message}
		if c.Result != nil {
			r := c.Report
			item.CollectedAt, item.Partial, item.Missing, item.Notes = &r.CollectedAt, r.Partial, r.Missing, r.Notes
			item.Autoscalers, item.Pricing, item.Totals = r.Autoscalers, &r.Pricing, &r.Totals
			item.Blockers, item.BlockerCount = r.Blockers[:min(limit, len(r.Blockers))], len(r.Blockers)
		}
		out.Clusters = append(out.Clusters, item)
	}
	if in.Cluster != "" && len(out.Clusters) == 0 {
		return nil, nil, fmt.Errorf("there is no cluster %q with an agent", in.Cluster)
	}
	return nil, out, nil
}
