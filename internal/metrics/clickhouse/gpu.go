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

package clickhouse

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.GPUReader = (*Client)(nil)

const (
	// gpuClustersWindow is how far back a cluster with GPUs is found.
	gpuClustersWindow = 7 * 24 * time.Hour
	gpuClustersStep   = time.Hour
)

// GetGPUClusters implements metrics.GPUReader. Without GPUs it is one query.
func (c *Client) GetGPUClusters(ctx context.Context) (*metrics.GPUClusters, error) {
	attribute := c.config.ClusterAttribute
	if attribute != "" {
		// Checks the attribute itself; any cluster will do.
		if err := metrics.ValidateClusterAttribute(attribute, "any"); err != nil {
			return nil, err
		}
	}
	now := c.now().Truncate(metrics.GPUStep)
	p := params{}
	p.setString("clusterAttribute", attribute)
	p.setGrid(gpuGrid(now, gpuClustersWindow, gpuClustersStep))
	found, err := c.gpuSamples(ctx, queryGPUClusters, p)
	if err != nil {
		return nil, fmt.Errorf("failed to find the clusters with GPUs: %w", err)
	}
	out := &metrics.GPUClusters{Names: []string{}}
	for _, s := range found {
		if name := s.Labels[columnCluster]; name != "" || attribute == "" {
			out.Names = append(out.Names, name)
		}
	}
	slices.Sort(out.Names)
	out.Names = slices.Compact(out.Names)
	if attribute == "" || len(found) == 0 {
		return out, nil
	}

	p.setGrid(gpuGrid(now, metrics.GPUStep, metrics.GPUStep))
	unlabelled, err := c.gpuSamples(ctx, queryGPUUnlabelled, p)
	if err != nil {
		return nil, fmt.Errorf("failed to find data points without the cluster attribute: %w", err)
	}
	for _, s := range unlabelled {
		out.Unlabelled = append(out.Unlabelled, s.Labels[metrics.GPULabelMetric])
	}
	slices.Sort(out.Unlabelled)
	return out, nil
}

// GetGPUSnapshot implements metrics.GPUReader. The queries return the parts with
// the labels of the Prometheus client's queries.
func (c *Client) GetGPUSnapshot(ctx context.Context, q metrics.GPUQuery) (*metrics.GPUSnapshot, error) {
	if err := metrics.ValidateClusterAttribute(c.config.ClusterAttribute, q.Cluster); err != nil {
		return nil, err
	}
	return metrics.ReadGPUSnapshot(ctx, q, c.readGPUPart)
}

func (c *Client) readGPUPart(ctx context.Context, part metrics.GPUPart, scope metrics.GPUScope) ([]metrics.GPUSample, error) {
	window := gpuGrid(scope.At, scope.Window, metrics.GPUStep)
	longer := gpuGrid(scope.At, scope.Longer, metrics.GPULongerStep)
	now := gpuGrid(scope.At, metrics.GPUStep, metrics.GPUStep)
	type query struct {
		name string
		grid grid
	}
	var queries []query
	switch part {
	case metrics.GPUPartRequests:
		queries = []query{{queryGPURequests, window}}
	case metrics.GPUPartDevices:
		queries = []query{{queryGPUDevices, window}}
	case metrics.GPUPartUsage:
		queries = []query{{queryGPUUsage, window}}
	case metrics.GPUPartPods:
		queries = []query{{queryGPUPods, window}}
	case metrics.GPUPartLonger:
		queries = []query{{queryGPUUsage, longer}}
	case metrics.GPUPartNodes:
		// The first step is the one GPUAtBefore stands for.
		before := gpuGrid(scope.At, metrics.GPUNodeOverlap+metrics.GPUStep, metrics.GPUStep)
		queries = []query{{queryGPUNodes, before}}
	case metrics.GPUPartNodePods:
		queries = []query{{queryGPUNodePods, now}}
	case metrics.GPUPartRoom:
		queries = []query{{queryGPURoom, now}}
	case metrics.GPUPartOwners:
		queries = []query{{queryGPUOwners, window}}
		if scope.Longer > 0 {
			queries = append(queries, query{queryGPUOwners, longer})
		}
	case metrics.GPUPartStates:
		queries = []query{{queryGPUStates, now}, {queryGPURunning, window}, {queryGPUInitContainers, window}}
	}

	var out []metrics.GPUSample
	for _, q := range queries {
		p := params{}
		p.setString("clusterAttribute", c.config.ClusterAttribute)
		p.setString("cluster", scope.Cluster)
		p.setStrings("namespaces", scope.Namespaces)
		p.setStrings("nodeLabels", metrics.GPUNodeLabels)
		p.setFloat("busyShare", metrics.GPUBusyShare)
		p.setFloat("idleMemoryShare", metrics.GPUIdleMemoryShare)
		p.setGrid(q.grid)
		samples, err := c.gpuSamples(ctx, q.name, p)
		if err != nil {
			return nil, err
		}
		out = append(out, samples...)
	}
	return out, nil
}

// gpuGrid returns the multiples of step after now-window until now.
func gpuGrid(now time.Time, window, step time.Duration) grid {
	g := newGrid(now, window, step)
	g.start = newGrid(now.Add(-window), step, step).end + int64(step/time.Second)
	return g
}

func (c *Client) gpuSamples(ctx context.Context, query string, p params) ([]metrics.GPUSample, error) {
	rows, err := run[struct {
		Labels map[string]string `json:"labels"`
		Value  number            `json:"value"`
	}](ctx, c, query, p)
	if err != nil {
		return nil, err
	}
	out := make([]metrics.GPUSample, len(rows))
	for i, r := range rows {
		out[i] = metrics.GPUSample{Labels: r.Labels, Value: math.NaN()}
		if r.Value.valid {
			out[i].Value = r.Value.value
		}
	}
	return out, nil
}
