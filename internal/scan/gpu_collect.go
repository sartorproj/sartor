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

package scan

import (
	"context"
	"errors"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	metricsapi "github.com/sartorproj/sartor/internal/metrics"
)

// gpuConcurrency is how many clusters are read at a time, at most.
const gpuConcurrency = 4

// collectGPUs reads the GPU nodes and workloads of all clusters. Without GPUs
// it sends one query. It returns nil when src can't tell how GPUs are used.
func collectGPUs(ctx context.Context, reader client.Reader, src metricsapi.Source, opts Options) (*gpuData, error) {
	gpus, ok := src.(metricsapi.GPUReader)
	if opts.GPU == nil || !ok {
		return nil, nil
	}
	found, err := gpus.GetGPUClusters(ctx)
	switch {
	case errors.Is(err, metricsapi.ErrNotSupported):
		return nil, nil
	case err != nil:
		return nil, err
	}

	query := metricsapi.GPUQuery{Now: opts.Now(), Window: opts.Window}
	if opts.Window < gpuComparison {
		query.Longer = gpuComparison
	}
	data := &gpuData{clusters: make([]gpuClusterData, len(found.Names)), unlabelled: found.Unlabelled}
	slots := make(chan struct{}, min(opts.Concurrency, gpuConcurrency))
	var wg sync.WaitGroup
	for i, name := range found.Names {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			c := &data.clusters[i]
			c.name = name
			q := query
			q.Cluster = name
			if c.snapshot, c.err = gpus.GetGPUSnapshot(ctx, q); c.err != nil {
				return
			}
			if opts.GPU.ReadNodes && name == opts.MetricsCluster && needsMachines(c.snapshot) {
				c.fromAPI, c.nodesErr = readMachines(ctx, reader, c.snapshot)
			}
		})
	}
	wg.Wait()
	return data, nil
}

func needsMachines(s *metricsapi.GPUSnapshot) bool {
	for i := range s.Nodes {
		if s.Nodes[i].InstanceType == "" {
			return true
		}
	}
	return false
}

// readMachines fills what the metrics don't tell about the nodes from the
// Kubernetes API. The snapshot may be that of another cluster, for example when
// its name is wrong, so only a node with the same machine ID is used, and none
// at all when most differ. It reports whether anything was filled.
func readMachines(ctx context.Context, reader client.Reader, s *metricsapi.GPUSnapshot) (bool, error) {
	byName := map[string]*corev1.Node{}
	for next := ""; ; {
		page := &corev1.NodeList{}
		if err := reader.List(ctx, page, client.Limit(listPageSize), client.Continue(next)); err != nil {
			return false, err
		}
		for i := range page.Items {
			byName[page.Items[i].Name] = &page.Items[i]
		}
		if next = page.Continue; next == "" {
			break
		}
	}

	var same []int
	var others []string
	differ := 0
	for i := range s.Nodes {
		n := &s.Nodes[i]
		node := byName[n.Name]
		switch {
		case n.ID == "":
		case node == nil:
			// It may just have been removed.
			differ++
		case node.Spec.ProviderID == "" && node.Status.NodeInfo.SystemUUID == "":
		case n.ID == node.Spec.ProviderID || strings.EqualFold(n.ID, node.Status.NodeInfo.SystemUUID):
			same = append(same, i)
		default:
			differ++
			others = append(others, n.Name)
		}
	}
	if differ > len(same) {
		s.Problems = append(s.Problems, metricsapi.GPUProblem{Code: metricsapi.GPUProblemAPIMismatch})
		return false, nil
	}
	if len(others) > 0 {
		s.Problems = append(s.Problems, metricsapi.GPUProblem{Code: metricsapi.GPUProblemAPIMismatch, Detail: someOf(others)})
	}
	filled := false
	for _, i := range same {
		filled = fillMachine(&s.Nodes[i], byName[s.Nodes[i].Name]) || filled
	}
	return filled, nil
}

// Labels of the NVIDIA device plugin and GPU feature discovery.
const (
	labelGPUProduct  = "nvidia.com/gpu.product"
	labelGPUReplicas = "nvidia.com/gpu.replicas"
	labelGPUSharing  = "nvidia.com/gpu.sharing-strategy"
	sharedSuffix     = "-SHARED"
)

var nodePoolLabels = []string{
	"eks.amazonaws.com/nodegroup", "karpenter.sh/nodepool", "cloud.google.com/gke-nodepool", "kubernetes.azure.com/agentpool",
}

// fillMachine fills what is empty in n. It reports whether the machine type was.
func fillMachine(n *metricsapi.GPUNode, node *corev1.Node) bool {
	fill := func(field *string, value string) bool {
		if *field != "" || value == "" {
			return false
		}
		*field = value
		return true
	}
	scheme, _, _ := strings.Cut(node.Spec.ProviderID, "://")
	fill(&n.Provider, providerIDs[scheme])
	fill(&n.Region, node.Labels[corev1.LabelTopologyRegion])
	for _, label := range nodePoolLabels {
		fill(&n.NodePool, node.Labels[label])
	}
	product := node.Labels[labelGPUProduct]
	model, _, _ := strings.Cut(strings.TrimSuffix(product, sharedSuffix), "-MIG-")
	fill(&n.Model, model)
	replicas, sharing := node.Labels[labelGPUReplicas], node.Labels[labelGPUSharing]
	n.Shared = n.Shared || strings.HasSuffix(product, sharedSuffix) ||
		replicas != "" && replicas != "0" && replicas != "1" || sharing != "" && sharing != noneText
	return fill(&n.InstanceType, node.Labels[corev1.LabelInstanceTypeStable])
}
