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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/sartorproj/sartor/internal/gpu"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
	"github.com/sartorproj/sartor/internal/pricing"
)

const (
	gib       = 1 << 30
	a100      = "NVIDIA A100-SXM4-80GB"
	p4de      = 27.44705 // p4de.24xlarge, 8 A100 of 80 GB, in us-east-1
	nc96ads   = 14.692   // Standard_NC96ads_A100_v4, 4 A100 of 80 GB, in eastus
	gpuMonth  = pricing.HoursPerMonth
	testWatch = 7 * 24 * time.Hour
)

func gpuRef(cluster, name string) metricsapi.GPUWorkloadRef {
	return metricsapi.GPUWorkloadRef{Cluster: cluster, Namespace: "ml", Kind: "Deployment", Name: name}
}

// measured is a workload whose single GPU per pod was measured for 30 days. It
// was busy for a share of the time, with little memory in use.
func measured(cluster, name string, gpus int32, busy float64) metricsapi.GPUWorkload {
	return metricsapi.GPUWorkload{
		GPUWorkloadRef: gpuRef(cluster, name), Containers: []string{"app"}, Resource: "nvidia.com/gpu",
		PerPod: gpus, Replicas: ptr.To[int32](1), Running: 1, Changed: ptr.To(testNow.Add(-30 * 24 * time.Hour)),
		Usage: &metricsapi.GPUUsage{
			Models: []string{a100}, EngineMetric: true, First: testNow.Add(-30 * 24 * time.Hour), Coverage: 1,
			GPUHours: 168 * float64(gpus), BusyShare: busy, ActivityP99: busy, UsedPerPod: gpus,
			MemoryPeakBytes: 70 * gib, MemoryTotalBytes: 80 * gib, LongerBusyShare: ptr.To(busy),
		},
	}
}

func gpuPodOf(w metricsapi.GPUWorkload) metricsapi.NodePod {
	return metricsapi.NodePod{
		Name: w.Name + "-0", Workload: w.GPUWorkloadRef, GPUs: w.PerPod,
		Requests: metricsapi.CPUMemory{CPUCores: 2, MemoryBytes: 8 * gib},
	}
}

// awsGPUNode has the pods of the workloads.
func awsGPUNode(cluster, name string, workloads ...metricsapi.GPUWorkload) metricsapi.GPUNode {
	n := metricsapi.GPUNode{
		GPUNodeRef: metricsapi.GPUNodeRef{Cluster: cluster, Name: name, ID: "aws:///us-east-1a/i-" + name},
		Provider:   "aws", Region: "us-east-1", InstanceType: "p4de.24xlarge", NodePool: "gpu", Model: a100, GPUs: 8, Advertised: 8,
		Capacity:    metricsapi.CPUMemory{CPUCores: 96, MemoryBytes: 1120 * gib},
		Allocatable: metricsapi.CPUMemory{CPUCores: 95, MemoryBytes: 1118 * gib},
	}
	for _, w := range workloads {
		n.Pods = append(n.Pods, gpuPodOf(w))
		n.Holders = append(n.Holders, w.GPUWorkloadRef)
	}
	return n
}

func azureGPUNode(cluster, name string, workloads ...metricsapi.GPUWorkload) metricsapi.GPUNode {
	n := awsGPUNode(cluster, name, workloads...)
	n.Provider, n.Region, n.InstanceType, n.GPUs, n.Advertised = "azure", "eastus", "Standard_NC96ads_A100_v4", 4, 4
	n.Capacity = metricsapi.CPUMemory{CPUCores: 96, MemoryBytes: 880 * gib}
	n.Allocatable = metricsapi.CPUMemory{CPUCores: 95, MemoryBytes: 870 * gib}
	return n
}

func gpuSnapshot(cluster string, nodes []metricsapi.GPUNode, workloads ...metricsapi.GPUWorkload) *metricsapi.GPUSnapshot {
	return &metricsapi.GPUSnapshot{
		Cluster: cluster, CollectedAt: testNow, WindowSeconds: int64(testWatch / time.Second), Nodes: nodes, Workloads: workloads,
	}
}

// gpuSource has the snapshots by their cluster.
func gpuSource(snapshots ...*metricsapi.GPUSnapshot) *metricstest.GPUSource {
	src := &metricstest.GPUSource{Source: *testSource(testUsage())}
	byCluster := map[string]*metricsapi.GPUSnapshot{}
	names := make([]string, 0, len(snapshots))
	for _, s := range snapshots {
		byCluster[s.Cluster] = s
		names = append(names, s.Cluster)
	}
	src.GetGPUClustersFunc = func(context.Context) (*metricsapi.GPUClusters, error) {
		return &metricsapi.GPUClusters{Names: names}, nil
	}
	src.GetGPUSnapshotFunc = func(_ context.Context, q metricsapi.GPUQuery) (*metricsapi.GPUSnapshot, error) {
		if s := byCluster[q.Cluster]; s != nil {
			return s, nil
		}
		return nil, errors.New("no such cluster")
	}
	return src
}

func listPrices() *gpu.Prices { return &gpu.Prices{Provider: "aws", Region: "us-east-1"} }

func gpuScan(t *testing.T, src metricsapi.Source, opts Options, objs ...client.Object) *Report {
	t.Helper()
	opts.Now = func() time.Time { return testNow }
	c := fake.NewClientBuilder().WithObjects(objs...).Build()
	r, err := Run(context.Background(), c, src, testPrices(), opts)
	require.NoError(t, err)
	return r
}

func gpuReportOf(t *testing.T, opts GPUOptions, snapshots ...*metricsapi.GPUSnapshot) *GPUReport {
	t.Helper()
	r := gpuScan(t, gpuSource(snapshots...), Options{GPU: &opts})
	require.NotNil(t, r.GPU)
	return r.GPU
}

func codes(messages []GPUMessage) []string {
	out := make([]string, 0, len(messages))
	for _, m := range messages {
		out = append(out, m.Code)
	}
	return out
}

// TestRun_TwoGPUClusters has the same node, pod and workload names in both, on
// machines with different prices.
func TestRun_TwoGPUClusters(t *testing.T) {
	a, b := measured("prod-a", "notebook", 8, 0), measured("prod-b", "notebook", 4, 0)
	src := gpuSource(
		gpuSnapshot("prod-a", []metricsapi.GPUNode{awsGPUNode("prod-a", "gpu-1", a)}, a),
		gpuSnapshot("prod-b", []metricsapi.GPUNode{azureGPUNode("prod-b", "gpu-1", b)}, b),
	)
	r := gpuScan(t, src, Options{Cluster: "east", MetricsCluster: "prod-a",
		GPU: &GPUOptions{ClusterLabel: "cluster", Prices: listPrices()}}, testObjects()...)
	assert.NotEmpty(t, r.Workloads, "CPU and memory are analyzed as before")

	g := r.GPU
	require.NotNil(t, g)
	require.Len(t, g.Savings.Amounts, 1)
	assert.Equal(t, "USD", g.Savings.Amounts[0].Currency)
	assert.InDelta(t, (p4de+nc96ads)*gpuMonth, g.Savings.Amounts[0].PerMonth, 1e-6)
	assert.Equal(t, 2, g.Savings.NodesFreed)
	assert.Zero(t, g.Efficiency.GPUHoursPerMonth, "the GPUs of a node with an amount aren't counted twice")
	assert.Equal(t, []GPUCluster{
		{Name: "prod-a", Machines: MachinesFromLabels, Warnings: []GPUMessage{}},
		{Name: "prod-b", Machines: MachinesFromLabels, Warnings: []GPUMessage{}},
	}, g.Clusters)
	require.Len(t, g.Nodes, 2)
	require.Len(t, g.Workloads, 2)
	for i, want := range []struct {
		cluster, machine string
		perHour          float64
	}{{"prod-a", "p4de.24xlarge", p4de}, {"prod-b", "Standard_NC96ads_A100_v4", nc96ads}} {
		n, w := g.Nodes[i], g.Workloads[i]
		assert.Equal(t, []string{want.cluster, "gpu-1", want.machine}, []string{n.Cluster, n.Name, n.Machine})
		assert.InDelta(t, want.perHour*gpuMonth, *n.PerMonth, 1e-6)
		assert.Equal(t, []string{want.cluster, "notebook", "gpu-1"}, []string{w.Cluster, w.Name, strings.Join(w.Nodes, ",")})
		assert.InDelta(t, want.perHour*gpuMonth, *w.PerMonth, 1e-6)
		assert.Equal(t, gpu.KindIdle, w.Recommendation.Kind)
	}
	assert.Contains(t, g.Nodes[0].Notes[0], "node pool gpu")

	table := write(t, r, FormatTable)
	assert.Contains(t, table, "$30,762 per month once 2 nodes are removed")
	assert.Contains(t, table, "all 2 clusters in the metrics. CPU and memory are only those of east.")
	assert.Contains(t, table, "prod-b: ml/Deployment/notebook:")
}

func TestRun_NoGPUs(t *testing.T) {
	plain := gpuScan(t, testSource(testUsage()), Options{}, testObjects()...)
	src := gpuSource()
	r := gpuScan(t, src, Options{GPU: &GPUOptions{Prices: listPrices(), PriceNotes: []string{"a note"}, ReadNodes: true}}, testObjects()...)
	for _, format := range []string{FormatTable, FormatJSON, FormatMarkdown} {
		assert.Equal(t, write(t, plain, format), write(t, r, format), "the output without GPUs doesn't change")
	}
	assert.NotContains(t, write(t, r, FormatJSON), `"gpu"`)
	lookups := 0
	for _, c := range src.Calls() {
		assert.NotEqual(t, "GetGPUSnapshot", c.Method)
		if c.Method == "GetGPUClusters" {
			lookups++
		}
	}
	assert.Equal(t, 1, lookups)

	// A cluster that had GPUs, but none in a listed workload.
	src = gpuSource(gpuSnapshot("", nil))
	assert.Nil(t, gpuScan(t, src, Options{GPU: &GPUOptions{}}).GPU)

	src = gpuSource()
	assert.Nil(t, gpuScan(t, src, Options{}).GPU)
	for _, c := range src.Calls() {
		assert.NotContains(t, c.Method, "GPU", "it is off")
	}

	src.GetGPUClustersFunc = nil // ErrNotSupported
	r = gpuScan(t, src, Options{GPU: &GPUOptions{}})
	assert.Nil(t, r.GPU)
	assert.Empty(t, r.Warnings)
}

func TestRun_GPUQuery(t *testing.T) {
	for window, longer := range map[time.Duration]time.Duration{0: gpuComparison, gpuComparison: 0} {
		src := gpuSource(gpuSnapshot("", nil))
		var got metricsapi.GPUQuery
		src.GetGPUSnapshotFunc = func(_ context.Context, q metricsapi.GPUQuery) (*metricsapi.GPUSnapshot, error) {
			got = q
			return gpuSnapshot("", nil), nil
		}
		gpuScan(t, src, Options{Window: window, GPU: &GPUOptions{}})
		if window == 0 {
			window = testWatch
		}
		assert.Equal(t, metricsapi.GPUQuery{Now: testNow, Window: window, Longer: longer}, got)
	}
}

func TestRun_GPUsFail(t *testing.T) {
	w := measured("ok", "notebook", 8, 0)
	src := gpuSource(gpuSnapshot("ok", []metricsapi.GPUNode{awsGPUNode("ok", "gpu-1", w)}, w))
	src.GetGPUClustersFunc = func(context.Context) (*metricsapi.GPUClusters, error) {
		return &metricsapi.GPUClusters{Names: []string{"broken", "ok"}, Unlabelled: []string{"kube_node_info"}}, nil
	}
	r := gpuScan(t, src, Options{GPU: &GPUOptions{ClusterLabel: "cluster", Prices: listPrices()}}, testObjects()...)
	require.NotNil(t, r.GPU)
	require.Len(t, r.GPU.Clusters, 2)
	assert.Equal(t, MachinesUnknown, r.GPU.Clusters[0].Machines)
	assert.Equal(t, []GPUMessage{{Code: "readFailed", Message: "The GPU use could not be read: no such cluster."}}, r.GPU.Clusters[0].Warnings)
	assert.Len(t, r.GPU.Workloads, 1, "the other cluster is reported")
	assert.Equal(t, []GPUMessage{{Code: "unlabelledSeries", Message: "Series without the cluster label cluster are ignored: kube_node_info."}}, r.GPU.Warnings)
	assert.False(t, r.Partial)

	src.GetGPUClustersFunc = func(context.Context) (*metricsapi.GPUClusters, error) { return nil, errors.New("too slow") }
	r = gpuScan(t, src, Options{GPU: &GPUOptions{}}, testObjects()...)
	assert.Nil(t, r.GPU)
	assert.Equal(t, []string{"The use of GPUs could not be read, so they are left out: too slow"}, r.Warnings)
	assert.Len(t, r.Workloads, 5)
}

// TestGPUReport_Namespaces: a workload that isn't listed still keeps its node.
func TestGPUReport_Namespaces(t *testing.T) {
	idle, hidden := measured("", "notebook", 4, 0), measured("", "secret", 4, 0)
	hidden.Namespace = "other"
	lonely := awsGPUNode("", "gpu-2", hidden)
	s := gpuSnapshot("", []metricsapi.GPUNode{awsGPUNode("", "gpu-1", idle, hidden), lonely}, idle, hidden)
	src := gpuSource(s)
	g := gpuScan(t, src, Options{Namespaces: []string{"ml"}, GPU: &GPUOptions{Prices: listPrices()}}).GPU
	require.Len(t, g.Workloads, 1)
	require.Len(t, g.Nodes, 1, "gpu-2 has no listed workload")
	assert.Equal(t, gpu.OutcomeStays, g.Nodes[0].Outcome)
	assert.Equal(t, []string{GPUBlockedStillNeeded}, codes(g.Nodes[0].BlockedBy))
	assert.Empty(t, g.Savings.Amounts)
	assert.InDelta(t, 4*gpuMonth, g.Efficiency.GPUHoursPerMonth, 1e-6)
	assert.InDelta(t, 4, g.Efficiency.GPUs, 1e-9)
	out, err := json.Marshal(g)
	require.NoError(t, err)
	assert.NotContains(t, string(out), "secret")

	assert.Nil(t, gpuScan(t, src, Options{Namespaces: []string{"third"}, GPU: &GPUOptions{}}).GPU)
}

func TestGPUReport_NoPricing(t *testing.T) {
	w := measured("", "notebook", 8, 0)
	small := measured("", "small", 1, 0.3)
	small.Usage.MemoryPeakBytes = 5 * gib
	s := gpuSnapshot("", []metricsapi.GPUNode{awsGPUNode("", "gpu-1", w), awsGPUNode("", "gpu-2", small)}, w, small)
	g := gpuReportOf(t, GPUOptions{}, s)
	assert.Empty(t, g.Savings.Amounts)
	assert.Equal(t, 1, g.Savings.NodesFreed)
	assert.Equal(t, []string{GPUWarnNoPricing}, codes(g.Warnings))
	for _, n := range g.Nodes {
		assert.Nil(t, n.PerMonth)
		assert.Empty(t, n.PriceBasis)
	}
	for _, w := range g.Workloads {
		assert.Nil(t, w.PerMonth)
		assert.NotEqual(t, gpu.KindSmallerGPU, w.Recommendation.Kind)
	}
	assert.InDelta(t, 8*gpuMonth, g.Efficiency.GPUHoursPerMonth, 1e-6)
	assert.Equal(t, "aws", s.Nodes[0].Provider, "the snapshot must not change")
	assert.Contains(t, g.savingsText(), "1 node without a price can be removed")
}

// TestGPUReport_SmallerGPU needs the requests of the pod, also with own prices.
func TestGPUReport_SmallerGPU(t *testing.T) {
	small := measured("", "server", 1, 0.1000001)
	small.Usage.MemoryPeakBytes, small.Usage.BusyShare = 5*gib, 0.3
	unit := func(string, string) pricing.Prices { return testPrices() }
	own := &gpu.Prices{Own: pricing.GPUPrices{"a100-80gb": 4, "l4": 0.5}, Unit: unit}
	for name, tt := range map[string]struct {
		change func(*metricsapi.GPUSnapshot)
		prices *gpu.Prices
		want   gpu.Kind
	}{
		"list prices": {nil, listPrices(), gpu.KindSmallerGPU},
		"own prices":  {func(s *metricsapi.GPUSnapshot) { s.Nodes[0].Provider, s.Nodes[0].Region = "", "" }, own, gpu.KindSmallerGPU},
		"no node":     {func(s *metricsapi.GPUSnapshot) { s.Nodes = nil }, own, gpu.KindMIG},
		"no memory request": {func(s *metricsapi.GPUSnapshot) {
			s.Nodes[0].Pods[0].Requests.MemoryBytes = 0
		}, own, gpu.KindMIG},
		"no CPU request": {func(s *metricsapi.GPUSnapshot) { s.Nodes[0].Pods[0].Requests.CPUCores = 0 }, listPrices(), gpu.KindMIG},
		"too much CPU for the smaller machines": {func(s *metricsapi.GPUSnapshot) {
			s.Nodes[0].Pods[0].Requests.CPUCores = 90
		}, listPrices(), gpu.KindMIG},
		"two places": {func(s *metricsapi.GPUSnapshot) {
			s.Nodes = append(s.Nodes, azureGPUNode("", "gpu-2", small))
		}, listPrices(), gpu.KindMIG},
	} {
		t.Run(name, func(t *testing.T) {
			w := small
			w.Running = 2
			s := gpuSnapshot("", []metricsapi.GPUNode{awsGPUNode("", "gpu-1", small)}, w)
			if tt.change != nil {
				tt.change(s)
			}
			g := gpuReportOf(t, GPUOptions{Prices: tt.prices}, s)
			r := g.Workloads[0].Recommendation
			assert.Equal(t, tt.want, r.Kind)
			if tt.want == gpu.KindSmallerGPU {
				require.Len(t, r.Alternatives, 1)
				assert.Equal(t, gpu.KindMIG, r.Alternatives[0].Kind)
				assert.NotNil(t, r.Alternatives[0].Confidence)
				assert.Contains(t, strings.Join(g.Workloads[0].details(), "\n"), "Or: Its memory and activity fit on a MIG instance")
				assert.Contains(t, r.Notes, gpu.NoteTestFirst)
			}
		})
	}
}

func TestGPUReport_LowConfidence(t *testing.T) {
	w := measured("", "notebook", 8, 0)
	w.Usage.LongerBusyShare = ptr.To(0.9) // it was busy before
	g := gpuReportOf(t, GPUOptions{Prices: listPrices()}, gpuSnapshot("", []metricsapi.GPUNode{awsGPUNode("", "gpu-1", w)}, w))
	require.True(t, g.Workloads[0].lowConfidence(), "%+v", g.Workloads[0].Recommendation)
	require.Len(t, g.Savings.Amounts, 1)
	assert.Zero(t, g.Savings.Amounts[0].PerMonth)
	assert.InDelta(t, p4de*gpuMonth, g.Savings.Amounts[0].LowConfidencePerMonth, 1e-6)
	assert.InDelta(t, p4de*gpuMonth, *g.Workloads[0].PerMonth, 1e-6)
	assert.Zero(t, g.Savings.NodesFreed)
	assert.Equal(t, gpu.OutcomeStays, g.Nodes[0].Outcome)
	assert.Equal(t, "Low confidence", g.summary()[1][0])
	assert.Equal(t, "GPU workloads with low confidence, not in the savings", g.tables()[0].title)
}

// TestGPUReport_Together frees a node only when both workloads change.
func TestGPUReport_Together(t *testing.T) {
	x, y := measured("", "x", 6, 0), measured("", "y", 2, 0)
	g := gpuReportOf(t, GPUOptions{Prices: listPrices()}, gpuSnapshot("", []metricsapi.GPUNode{awsGPUNode("", "gpu-1", x, y)}, x, y))
	require.Len(t, g.Workloads, 2)
	assert.InDelta(t, p4de*gpuMonth*6/8, *g.Workloads[0].PerMonth, 1e-6)
	assert.InDelta(t, p4de*gpuMonth*2/8, *g.Workloads[1].PerMonth, 1e-6)
	assert.Equal(t, []GPUWorkloadRef{{Namespace: "ml", Kind: "Deployment", Name: "y"}}, g.Workloads[0].Together)
	assert.Contains(t, g.Workloads[0].details(), "The amount needs the changes of these workloads too: ml/Deployment/y.")
}

// TestGPUReport_Currencies has a node with an own price without a currency, and
// one with a list price.
func TestGPUReport_Currencies(t *testing.T) {
	w := measured("", "notebook", 8, 0)
	other := awsGPUNode("", "gpu-2", w)
	other.Model = "NVIDIA A40"
	other.InstanceType = ""
	w.Running = 2
	unit := func(string, string) pricing.Prices {
		return pricing.Prices{CPUPricePerCoreHour: ptr.To(0.01), MemPricePerGiBHour: ptr.To(0.01)}
	}
	g := gpuReportOf(t, GPUOptions{
		Prices:     &gpu.Prices{Own: pricing.GPUPrices{"a40": 1}, Unit: unit, Provider: "aws", Region: "us-east-1"},
		PriceNotes: []string{"spec.pricing.gpus: the model a40 is not known, so its price is only used for GPUs with that name"},
	}, gpuSnapshot("", []metricsapi.GPUNode{awsGPUNode("", "gpu-1", w), other}, w))
	require.Len(t, g.Savings.Amounts, 2)
	assert.Equal(t, []string{"", "USD"}, []string{g.Savings.Amounts[0].Currency, g.Savings.Amounts[1].Currency})
	assert.InDelta(t, (8+0.96+11.2)*gpuMonth, g.Savings.Amounts[0].PerMonth, 1e-6)
	assert.InDelta(t, p4de*gpuMonth, g.Savings.Amounts[1].PerMonth, 1e-6)
	assert.Nil(t, g.Workloads[0].PerMonth, "amounts in two currencies are never added up")
	assert.Contains(t, strings.Join(g.Workloads[0].Recommendation.Notes, "\n"), "different currencies")
	assert.Equal(t, []GPUMessage{{Code: GPUWarnPrices, Message: "spec.pricing.gpus: the model a40 is not known, so its price is only used for GPUs with that name."}}, g.Warnings)
	assert.Contains(t, g.savingsText(), " and $20,036 per month once 2 nodes are removed")
	assert.Equal(t, MachinesUnknown, g.Clusters[0].Machines)
	assert.Empty(t, g.Clusters[0].Warnings, "a node with an own price needs no machine type")
}

func TestGPUReport_Problems(t *testing.T) {
	failed := metricsapi.GPUReadFailed + "too many samples"
	for name, tt := range map[string]struct {
		problem metricsapi.GPUProblem
		label   string
		want    string
		money   bool
	}{
		"no nodes":              {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemNoNodes, Detail: "kube_pod_info"}, want: "kube-state-metrics has no node or pod data"},
		"nodes failed":          {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemNoNodes, Detail: failed}, want: "the nodes and their pods could not be read (too many samples)."},
		"no requests":           {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemNoRequests}, want: "GPU requests are missing in kube-state-metrics"},
		"requests failed":       {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemNoRequests, Detail: failed}, want: "GPU requests could not be read. Only"},
		"no pod owners":         {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemNoOwners, Detail: "kube_pod_owner"}, want: "Pods are listed one by one", money: true},
		"no ReplicaSet owners":  {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemNoOwners, Detail: "kube_replicaset_owner"}, want: "ReplicaSets are listed instead of Deployments", money: true},
		"no Job owners":         {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemNoOwners, Detail: "kube_job_owner"}, want: "Jobs are listed instead of CronJobs", money: true},
		"owners failed":         {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemNoOwners, Detail: failed}, want: "The owners of the pods could not be read", money: true},
		"no GPU metrics":        {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemNoUsage}, want: "Check that the DCGM exporter runs", money: true},
		"GPU metrics failed":    {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemNoUsage, Detail: failed}, want: "The GPU metrics could not be read (too many samples).", money: true},
		"no pod labels":         {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemNoPodLabels}, want: "Check that Kubernetes support is on", money: true},
		"unmatched":             {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemUnmatchedGPUs, Detail: "GPU-1 on host-1"}, want: "can't match to a node: GPU-1 on host-1. No savings"},
		"mixed without a label": {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemMixedClusters}, want: "no cluster label is set"},
		"mixed with a label":    {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemMixedClusters}, label: "cluster", want: "share this value of the cluster label"},
		"API, some nodes":       {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemAPIMismatch, Detail: "gpu-1"}, want: "show different machines for gpu-1", money: true},
		"API, most nodes":       {problem: metricsapi.GPUProblem{Code: metricsapi.GPUProblemAPIMismatch}, want: "don't match the metrics of this cluster", money: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := measured("", "notebook", 8, 0)
			s := gpuSnapshot("", []metricsapi.GPUNode{awsGPUNode("", "gpu-1", w)}, w)
			s.Problems = []metricsapi.GPUProblem{tt.problem}
			g := gpuReportOf(t, GPUOptions{ClusterLabel: tt.label, Prices: listPrices()}, s)
			require.Len(t, g.Clusters[0].Warnings, 1)
			warning := g.Clusters[0].Warnings[0]
			assert.Equal(t, string(tt.problem.Code), warning.Code)
			assert.Contains(t, warning.Message, tt.want)
			assert.True(t, strings.HasSuffix(warning.Message, "."), warning.Message)
			assert.Equal(t, tt.money, len(g.Savings.Amounts) > 0)
			if !tt.money {
				assert.Equal(t, []string{GPUBlockedIncomplete}, codes(g.Nodes[0].BlockedBy))
				assert.Positive(t, g.Efficiency.GPUHoursPerMonth)
			}
		})
	}
}

func TestGPUReport_Machines(t *testing.T) {
	w := measured("", "notebook", 8, 0)
	report := func(prices *gpu.Prices, change func(*metricsapi.GPUNode)) *GPUReport {
		n := awsGPUNode("", "gpu-1", w)
		change(&n)
		return gpuReportOf(t, GPUOptions{Prices: prices}, gpuSnapshot("", []metricsapi.GPUNode{n}, w))
	}
	g := report(listPrices(), func(n *metricsapi.GPUNode) { n.InstanceType = "" })
	assert.Equal(t, MachinesEstimated, g.Clusters[0].Machines)
	assert.Contains(t, g.Clusters[0].Warnings[0].Message, "The machine types are estimated")
	assert.Equal(t, []string{"p4de.24xlarge", pricing.BasisEstimated}, []string{g.Nodes[0].Machine, g.Nodes[0].PriceBasis})
	assert.Equal(t, "p4de.24xlarge (estimated)", g.tables()[1].rows[0][3])

	g = report(&gpu.Prices{}, func(n *metricsapi.GPUNode) { n.InstanceType, n.Provider = "", "" })
	assert.Equal(t, MachinesUnknown, g.Clusters[0].Machines)
	assert.Contains(t, g.Clusters[0].Warnings[0].Message, "The machine types are unknown")
	assert.Equal(t, 1, g.Savings.NodesFreed)
	assert.Equal(t, "no price", g.tables()[1].rows[0][5])

	g = report(listPrices(), func(n *metricsapi.GPUNode) { n.InstanceType = "p99.mega" })
	assert.Equal(t, []GPUMessage{{Code: GPUWarnUnpricedNodes, Message: "There is no price for gpu-1, so their savings are only shown as GPU hours. " +
		"Prices for GPU models can be set in spec.pricing.gpus of the Atelier."}}, g.Clusters[0].Warnings)
}

func TestGPUReport_BlockedTexts(t *testing.T) {
	for _, code := range []string{
		gpu.BlockedUnclaimed, gpu.BlockedNoController, gpu.BlockedJob, gpu.BlockedHolder, gpu.BlockedUnknownCapacity,
		gpu.BlockedNoRoom, gpu.BlockedWaiting, GPUBlockedStillNeeded, GPUBlockedIncomplete,
	} {
		assert.NotEmpty(t, gpuBlockedTexts[code], code)
	}
	w, job := measured("", "notebook", 4, 0), gpuRef("", "nightly")
	n := awsGPUNode("", "gpu-1", w)
	n.UnclaimedBusy, n.Holders = true, append(n.Holders, job)
	g := gpuReportOf(t, GPUOptions{Prices: listPrices()}, gpuSnapshot("", []metricsapi.GPUNode{n}, w))
	assert.Equal(t, []string{gpu.BlockedUnclaimed, gpu.BlockedHolder}, codes(g.Nodes[0].BlockedBy))
}

func TestGPURecommendationText(t *testing.T) {
	w := measured("", "x", 4, 0.004)
	job := w
	job.Completes = true
	for _, tt := range []struct {
		w     metricsapi.GPUWorkload
		r     gpu.Recommendation
		text  string
		short string
	}{
		{w, gpu.Recommendation{Kind: gpu.KindIdle}, "busy less than 1% of the time. Remove", "idle, remove the GPU"},
		{job, gpu.Recommendation{Kind: gpu.KindIdle}, "of the time it runs. Remove", "idle, remove the GPU"},
		{w, gpu.Recommendation{Kind: gpu.KindMostlyIdle}, "busy only less than 1% of the time. Scale", "mostly idle"},
		{job, gpu.Recommendation{Kind: gpu.KindMostlyIdle}, "of the time it runs.", "mostly idle"},
		{w, gpu.Recommendation{Kind: gpu.KindFewerGPUs, PerPod: 2}, "more than 2 of its 4 GPUs at the same time. Request 2.", "2 per pod"},
		{w, gpu.Recommendation{Kind: gpu.KindSmallerGPU, Model: "l4"}, "smaller GPU: L4.", "smaller GPU, L4"},
		{w, gpu.Recommendation{Kind: gpu.KindMIG, MIGProfile: "2g.20gb", PodsPerGPU: 3}, "MIG instance 2g.20gb. A GPU has room for 3.", "MIG 2g.20gb"},
		{w, gpu.Recommendation{Kind: gpu.KindTimeSlicing, PodsPerGPU: 4}, "4 of its pods fit on one GPU", "time-slicing, 4 pods per GPU"},
		{w, gpu.Recommendation{Kind: gpu.KindNeverRan}, "No pod has run", "never ran"},
		{w, gpu.Recommendation{Kind: gpu.KindFits}, "No change is recommended.", "none"},
	} {
		got := gpuRecommendation(&tt.w, &tt.r)
		assert.Contains(t, got.Message, tt.text)
		assert.Equal(t, tt.short, got.short())
	}
	for _, reason := range []string{
		gpu.ReasonNoSamples, gpu.ReasonShortHistory, gpu.ReasonLowCoverage, gpu.ReasonSharedGPU, gpu.ReasonMIGWithoutEngineMetric, gpu.ReasonPending,
	} {
		assert.NotEmpty(t, gpuRecommendationText(&w, &gpu.Recommendation{Kind: gpu.KindNotMeasured, Reason: reason}), reason)
	}
	for _, reason := range []string{gpu.ReasonUnknownModel, gpu.ReasonMixedModels} {
		assert.Contains(t, gpuRecommendationText(&w, &gpu.Recommendation{Kind: gpu.KindFits, Reason: reason}), "Smaller GPUs were not looked at")
	}
}

func apiNode(name, providerID, uuid string) *corev1.Node {
	n := node(name, providerID, "us-east-1")
	n.Labels[corev1.LabelInstanceTypeStable] = "p4de.24xlarge"
	n.Labels["karpenter.sh/nodepool"] = "from-api"
	n.Status.NodeInfo.SystemUUID = uuid
	return n
}

// TestRun_ReadNodes fills the machine types of the own cluster only.
func TestRun_ReadNodes(t *testing.T) {
	a, b := measured("prod-a", "notebook", 8, 0), measured("prod-b", "notebook", 8, 0)
	unlabelled := func(cluster string, w metricsapi.GPUWorkload) *metricsapi.GPUSnapshot {
		n := awsGPUNode(cluster, "gpu-1", w)
		n.InstanceType, n.NodePool = "", ""
		return gpuSnapshot(cluster, []metricsapi.GPUNode{n}, w)
	}
	scan := func(node *corev1.Node) *GPUReport {
		src := gpuSource(unlabelled("prod-a", a), unlabelled("prod-b", b))
		return gpuScan(t, src, Options{MetricsCluster: "prod-a",
			GPU: &GPUOptions{ClusterLabel: "cluster", Prices: listPrices(), ReadNodes: true}}, node).GPU
	}
	g := scan(apiNode("gpu-1", "aws:///us-east-1a/i-gpu-1", ""))
	assert.Equal(t, []string{MachinesFromAPI, MachinesEstimated}, []string{g.Clusters[0].Machines, g.Clusters[1].Machines})
	assert.Empty(t, g.Clusters[0].Warnings)
	assert.Equal(t, []string{"from-api", pricing.BasisMachineType}, []string{g.Nodes[0].NodePool, g.Nodes[0].PriceBasis})
	assert.Equal(t, []string{"", pricing.BasisEstimated}, []string{g.Nodes[1].NodePool, g.Nodes[1].PriceBasis})

	g = scan(apiNode("gpu-1", "aws:///us-east-1a/i-other", ""))
	assert.Equal(t, MachinesEstimated, g.Clusters[0].Machines)
	assert.Equal(t, []string{"apiMismatch", "noNodeLabels"}, codes(g.Clusters[0].Warnings))
	assert.Contains(t, g.Clusters[0].Warnings[0].Message, "don't match the metrics of prod-a")
}

func TestReadMachines(t *testing.T) {
	blank := func(name, id string) metricsapi.GPUNode {
		return metricsapi.GPUNode{GPUNodeRef: metricsapi.GPUNodeRef{Name: name, ID: id}}
	}
	objs := []client.Object{
		apiNode("one", "aws:///us-east-1a/i-1", "uuid-1"), apiNode("two", "azure:///x", "uuid-2"),
		apiNode("three", "gce://p/z/i-3", ""), apiNode("four", "", ""),
	}
	objs[1].GetLabels()[labelGPUProduct] = "NVIDIA-A10G-SHARED"
	objs[2].GetLabels()[labelGPUReplicas] = "4"
	c := fake.NewClientBuilder().WithObjects(objs...).Build()

	s := gpuSnapshot("", []metricsapi.GPUNode{
		blank("one", "aws:///us-east-1a/i-1"), blank("two", "UUID-2"), blank("three", "gce://p/z/other"),
		blank("four", "aws:///us-east-1a/i-4"), blank("unknown-id", ""),
	})
	s.Nodes[0].Region = "from-metrics"
	filled, err := readMachines(context.Background(), c, s)
	require.NoError(t, err)
	assert.True(t, filled)
	assert.Equal(t, []string{"aws", "from-metrics", "p4de.24xlarge", "from-api"},
		[]string{s.Nodes[0].Provider, s.Nodes[0].Region, s.Nodes[0].InstanceType, s.Nodes[0].NodePool}, "the metrics win")
	assert.Equal(t, []any{"azure", "NVIDIA-A10G", true}, []any{s.Nodes[1].Provider, s.Nodes[1].Model, s.Nodes[1].Shared})
	assert.Equal(t, []metricsapi.GPUProblem{{Code: metricsapi.GPUProblemAPIMismatch, Detail: "three"}}, s.Problems)
	for _, i := range []int{2, 3, 4} {
		assert.Empty(t, s.Nodes[i].InstanceType, s.Nodes[i].Name)
	}

	s = gpuSnapshot("", []metricsapi.GPUNode{blank("one", "aws:///us-east-1a/i-1"), blank("gone-1", "x"), blank("gone-2", "y")})
	filled, err = readMachines(context.Background(), c, s)
	require.NoError(t, err)
	assert.False(t, filled)
	assert.Empty(t, s.Nodes[0].InstanceType, "most nodes are not in the API")
	assert.Equal(t, []metricsapi.GPUProblem{{Code: metricsapi.GPUProblemAPIMismatch}}, s.Problems)
}

func TestRun_NodesForbidden(t *testing.T) {
	w := measured("", "notebook", 8, 0)
	n := awsGPUNode("", "gpu-1", w)
	lists := 0
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			if _, ok := l.(*corev1.NodeList); ok {
				lists++
				return apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", nil)
			}
			return c.List(ctx, l, opts...)
		},
	}).Build()
	scan := func(read bool) *GPUReport {
		r, err := Run(context.Background(), c, gpuSource(gpuSnapshot("", []metricsapi.GPUNode{n}, w)), pricing.Prices{},
			Options{GPU: &GPUOptions{Prices: listPrices(), ReadNodes: read}})
		require.NoError(t, err)
		return r.GPU
	}
	scan(true)
	assert.Zero(t, lists, "the metrics have the machine type")
	n.InstanceType = ""
	scan(false)
	assert.Zero(t, lists, "it is off")
	g := scan(true)
	assert.Equal(t, 1, lists)
	assert.Equal(t, []string{"noNodeLabels", GPUWarnNodesUnreadable}, codes(g.Clusters[0].Warnings))
	assert.InDelta(t, p4de*gpuMonth, g.Savings.Amounts[0].PerMonth, 1e-6, "the estimate is used")
}

// TestWrite_GPUs shows a node that is freed, one that is replaced and one that
// stays, and a workload with low confidence.
func TestWrite_GPUs(t *testing.T) {
	r := gpuScan(t, gpuSource(exampleGPUs()), Options{Cluster: "example-cluster", GPU: &GPUOptions{Prices: listPrices()}}, testObjects()...)
	for format, file := range map[string]string{FormatTable: "testdata/gpu.txt", FormatMarkdown: "testdata/gpu.md"} {
		out := write(t, r, format)
		i := strings.Index(out, "\nGPUs\n")
		if format == FormatMarkdown {
			i = strings.Index(out, "\n## GPUs\n")
		}
		require.Positive(t, i)
		if os.Getenv("UPDATE_GOLDEN") != "" {
			require.NoError(t, os.WriteFile(file, []byte(out[i+1:]), 0o600))
		}
		want, err := os.ReadFile(file)
		require.NoError(t, err)
		assert.Equal(t, string(want), out[i+1:])
		for _, word := range []string{"could save", "up to", "possible"} {
			assert.NotContains(t, strings.ToLower(out[i:]), word)
		}
	}
}

func exampleGPUs() *metricsapi.GPUSnapshot {
	notebook := measured("", "notebook", 8, 0)
	server := measured("", "server", 1, 0.3)
	server.Usage.MemoryPeakBytes = 5 * gib
	training := measured("", "training", 8, 0.7)
	training.Usage.UsedPerPod = 4
	before := measured("", "batch-server", 2, 0.005)
	before.Usage.LongerBusyShare = ptr.To(0.6)
	fresh := measured("", "new-model", 2, 0)
	fresh.Usage.First = testNow.Add(-24 * time.Hour)
	last := awsGPUNode("", "gpu-4", before, fresh)
	last.NodePool = "shared"
	second, third := awsGPUNode("", "gpu-2", server), awsGPUNode("", "gpu-3", training)
	second.NodePool, third.NodePool = "shared", "shared"
	return gpuSnapshot("", []metricsapi.GPUNode{awsGPUNode("", "gpu-1", notebook), second, third, last},
		notebook, server, training, before, fresh)
}

// TestGPUReport_Snapshots runs what the metrics sources return through the
// rules. The snapshots are those both sources are tested with; the usage is
// stretched, because their window is only a few hours.
func TestGPUReport_Snapshots(t *testing.T) {
	data, err := os.ReadFile("../metrics/clickhouse/testdata/gpu.golden.json")
	require.NoError(t, err)
	var snapshots map[string]*metricsapi.GPUSnapshot
	require.NoError(t, json.Unmarshal(data, &snapshots))

	got := map[string][]string{}
	for name, s := range snapshots {
		s.WindowSeconds = int64(testWatch / time.Second)
		for i := range s.Workloads {
			w := &s.Workloads[i]
			w.Finished *= 5
			if w.Usage != nil {
				w.Usage.First = w.Usage.First.Add(-14 * 24 * time.Hour)
				w.Usage.GPUHours = 9999
			}
		}
		g := buildGPUReport(&gpuData{clusters: []gpuClusterData{{name: s.Cluster, snapshot: s}}},
			Options{GPU: &GPUOptions{Prices: listPrices()}})
		if g == nil {
			got[name] = nil
			continue
		}
		var lines []string
		for _, w := range g.Workloads {
			lines = append(lines, strings.TrimSpace(fmt.Sprintf("%s %s %s", w.Name, w.Recommendation.Kind, w.Recommendation.Reason)))
		}
		for _, n := range g.Nodes {
			lines = append(lines, strings.Join(append([]string{n.Name, string(n.Outcome)}, codes(n.BlockedBy)...), " "))
		}
		lines = append(lines, codes(g.Clusters[0].Warnings)...)
		slices.Sort(lines)
		got[name] = lines
		assert.Empty(t, g.Savings.Amounts, name)
	}
	assert.Equal(t, map[string][]string{
		"claims":                {"claimed fits", "model fits", "node-1 stays"},
		"cpu-only":              nil,
		"incomplete":            {"model-5d4f8c7b9 notMeasured lowCoverage", "noOwners", "node-1 stays", "unmatchedGPUs", "video fits"},
		"jobs":                  {"nightly fits", "node-1 stays", "once notMeasured noSamples"},
		"mig-mixed":             {"node-1 stays", "small fits"},
		"mig-single":            {"model fits", "node-1 stays"},
		"mixed":                 nil,
		"mixed-nodes":           nil,
		"no-exporter":           {"model notMeasured noSamples", "noGPUMetrics", "noNodeLabels", "node-1 stays"},
		"no-kube-state-metrics": {"legacy-0 fits", "model-0 fits", "noNodes", "noOwners", "noRequests"},
		"no-pod-labels":         {"model notMeasured noSamples", "noPodLabels", "node-1 stays"},
		"prod-a":                {"model fits", "node-1 stays"},
		"prod-b":                {"model idle", "node-1 stays noRoomForOtherPods"},
		"replaced":              {"moved fits", "node-2 stays"},
		"room":                  {"bare notMeasured noSamples", "gpu-1 stays", "noGPUMetrics"},
		"sidecars":              {"both idle", "done notMeasured noSamples", "gpu-0 freed", "gpu-1 stays", "gpu-2 freed", "only-init notMeasured noSamples", "only-sidecar idle", "unpricedNodes", "unused idle"},
		"sliced":                {"model notMeasured sharedGPU", "node-1.example.internal stays"},
		"sliced-vgpu":           {"model-0 notMeasured sharedGPU", "model-1 notMeasured sharedGPU", "noNodeLabels", "node-1 stays"},
		"upgrade":               {"model fits", "node-1 stays"},
	}, got)
}

func TestGPUReport_SavingsText(t *testing.T) {
	cluster := func(codes ...string) GPUCluster {
		var c GPUCluster
		for _, code := range codes {
			c.Warnings = append(c.Warnings, GPUMessage{Code: code})
		}
		return c
	}
	stays := cluster(string(metricsapi.GPUProblemNoOwners))
	mixed, failed := cluster(string(metricsapi.GPUProblemMixedClusters)), cluster(GPUWarnReadFailed)
	for want, clusters := range map[string][]GPUCluster{
		"none, because no node": {stays},
		"unknown, because the":  {mixed, failed},
		"1 could not":           {stays, mixed},
	} {
		assert.Contains(t, (&GPUReport{Clusters: clusters}).savingsText(), want)
	}
}
