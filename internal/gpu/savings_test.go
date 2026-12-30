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

package gpu

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/pricing"
)

// List prices per hour in us-east-1 and eastus.
const (
	p4de    = 27.44705 // 8 A100 of 80 GB
	g6Large = 0.8048   // g6.xlarge, 1 L4
	nc24ads = 3.673    // 1 A100 of 80 GB
	nc96ads = 14.692   // 4 A100 of 80 GB
	month   = 730.0
)

func ref(name string) metrics.GPUWorkloadRef {
	return metrics.GPUWorkloadRef{Namespace: "ai", Kind: "Deployment", Name: name}
}

func resources(cpu float64, gibs int64) metrics.CPUMemory {
	return metrics.CPUMemory{CPUCores: cpu, MemoryBytes: gibs * gib}
}

// node is a p4de.24xlarge in us-east-1.
func node(name string, pods ...metrics.NodePod) metrics.GPUNode {
	return metrics.GPUNode{
		GPUNodeRef: metrics.GPUNodeRef{Name: name}, Provider: "aws", Region: "us-east-1", InstanceType: "p4de.24xlarge",
		Model: "NVIDIA A100-SXM4-80GB", GPUs: 8, Advertised: 8,
		Capacity: resources(96, 1120), Allocatable: resources(95, 1118), Pods: pods,
	}
}

// azureNode is a Standard_NC96ads_A100_v4 in eastus.
func azureNode(name string, pods ...metrics.NodePod) metrics.GPUNode {
	n := node(name, pods...)
	n.Provider, n.Region, n.InstanceType, n.GPUs, n.Advertised = "azure", "eastus", "Standard_NC96ads_A100_v4", 4, 4
	n.Capacity, n.Allocatable = resources(96, 860), resources(95, 850)
	return n
}

func gpuPod(workload string, gpus int32) metrics.NodePod {
	return metrics.NodePod{Name: workload + "-pod", Workload: ref(workload), Requests: resources(2, 8), GPUs: gpus}
}

func otherPod(name string, cpu float64, gibs int64) metrics.NodePod {
	return metrics.NodePod{Name: name, Workload: ref(name), Requests: resources(cpu, gibs)}
}

func daemonPod(name string, cpu float64, gibs int64) metrics.NodePod {
	return metrics.NodePod{
		Name: name, Workload: metrics.GPUWorkloadRef{Namespace: "kube-system", Kind: "DaemonSet", Name: name},
		Requests: resources(cpu, gibs), PerNode: true,
	}
}

// snapshot derives the workloads from the pods on the nodes.
func snapshot(nodes ...metrics.GPUNode) *metrics.GPUSnapshot {
	s := &metrics.GPUSnapshot{CollectedAt: now, WindowSeconds: 7 * 24 * 3600, Nodes: nodes}
	index := map[metrics.GPUWorkloadRef]int{}
	for i := range nodes {
		for _, p := range nodes[i].Pods {
			if p.GPUs <= 0 {
				continue
			}
			at, ok := index[p.Workload]
			if !ok {
				at = len(s.Workloads)
				index[p.Workload] = at
				w := workload()
				w.GPUWorkloadRef, w.PerPod, w.Running = p.Workload, p.GPUs, 0
				s.Workloads = append(s.Workloads, w)
			}
			s.Workloads[at].Running++
			s.Nodes[i].Holders = append(s.Nodes[i].Holders, p.Workload)
		}
	}
	return s
}

func find(s *metrics.GPUSnapshot, name string) *metrics.GPUWorkload {
	for i := range s.Workloads {
		if s.Workloads[i].Name == name {
			return &s.Workloads[i]
		}
	}
	panic("no workload " + name)
}

func recommendation(name string, kind Kind, changes ...func(*Recommendation)) Recommendation {
	r := Recommendation{
		Workload: ref(name), Kind: kind, PerPod: 1,
		Confidence: &autoscalingv1alpha1.AnalysisConfidence{Level: autoscalingv1alpha1.ConfidenceMedium},
	}
	for _, change := range changes {
		change(&r)
	}
	return r
}

func low(r *Recommendation) {
	r.Confidence = &autoscalingv1alpha1.AnalysisConfidence{Level: autoscalingv1alpha1.ConfidenceLow}
}
func toL4(r *Recommendation)                   { r.Model = "l4" }
func perGPU(n int32) func(*Recommendation)     { return func(r *Recommendation) { r.PodsPerGPU = n } }
func gpusPerPod(n int32) func(*Recommendation) { return func(r *Recommendation) { r.PerPod = n } }

func room(cpu float64, gibs int64) []metrics.NodeRoom {
	return []metrics.NodeRoom{{Node: "general", Free: resources(cpu, gibs)}}
}

func assertUSD(t *testing.T, want float64, s Savings) {
	t.Helper()
	if want == 0 {
		assert.Empty(t, s.PerMonth)
		return
	}
	assert.InDelta(t, want, s.PerMonth["USD"], 1e-6)
	assert.Len(t, s.PerMonth, 1)
}

// checkSums checks that nothing is counted twice: the parts of the workloads
// and the amounts of the nodes add up to the total.
func checkSums(t *testing.T, s Savings) {
	t.Helper()
	nodes, workloads := map[string]float64{}, map[string]float64{}
	var hours float64
	for _, n := range s.Nodes {
		assert.Equal(t, n.Outcome == OutcomeStays || n.Price == nil, n.PerMonth == 0, "%+v", n)
		assert.GreaterOrEqual(t, n.PerMonth, 0.0)
		if n.PerMonth > 0 {
			nodes[n.Currency] += n.PerMonth
			assert.LessOrEqual(t, n.PerMonth, n.Price.PerHour*month+1e-9, "more than the node costs")
		}
	}
	for _, w := range s.Workloads {
		hours += w.GPUHoursPerMonth
		if w.PerMonth > 0 {
			workloads[w.Currency] += w.PerMonth
		}
	}
	assert.InDelta(t, s.GPUHoursPerMonth, hours, 1e-6)
	assert.Len(t, s.PerMonth, len(nodes))
	for currency, total := range s.PerMonth {
		assert.InDelta(t, total, nodes[currency], 1e-6)
		assert.InDelta(t, total, workloads[currency], 1e-6)
	}
}

func assessed(t *testing.T, s *metrics.GPUSnapshot, p Prices, recs ...Recommendation) Assessment {
	t.Helper()
	a := Assess(s, recs, p)
	checkSums(t, a.Savings)
	checkSums(t, a.WithLow)
	return a
}

func TestAssess_Freed(t *testing.T) {
	s := snapshot(node("a", gpuPod("idle", 8), daemonPod("exporter", 1, 1), otherPod("proxy", 2, 9)))
	s.Room = room(8, 10)
	a := assessed(t, s, Prices{}, recommendation("idle", KindIdle))
	require.Len(t, a.Nodes, 1)
	n := a.Nodes[0]
	assert.Equal(t, OutcomeFreed, n.Outcome)
	assert.InDelta(t, p4de*month, n.PerMonth, 1e-6)
	assert.Equal(t, "p4de.24xlarge", n.Price.Machine.Type)
	assert.Empty(t, n.Blocked)
	assert.Equal(t, []metrics.GPUWorkloadRef{ref("idle")}, n.Workloads)
	assertUSD(t, p4de*month, a.Savings)
	assert.Zero(t, a.GPUHoursPerMonth, "the GPU hours are part of the amount")
	assert.Equal(t, a.Savings, a.WithLow)
	assert.Empty(t, a.LowConfidence)

	t.Run("no room for the other pod", func(t *testing.T) {
		for _, free := range [][]metrics.NodeRoom{nil, room(8, 9), room(2.2, 10)} {
			s.Room = free
			a := assessed(t, s, Prices{}, recommendation("idle", KindIdle))
			assert.Equal(t, OutcomeStays, a.Nodes[0].Outcome, "90%% of %v is not enough", free)
			assert.Equal(t, []string{BlockedNoRoom}, a.Nodes[0].Blocked)
			assertUSD(t, 0, a.Savings)
			assert.InDelta(t, 8*month, a.GPUHoursPerMonth, 1e-6)
		}
	})
}

func TestAssess_Stays(t *testing.T) {
	// The other A100 has no smaller machine type in this region.
	s := snapshot(node("a", gpuPod("idle", 6), gpuPod("busy", 2)))
	a := assessed(t, s, Prices{}, recommendation("idle", KindIdle), Recommendation{Workload: ref("busy"), Kind: KindFits})
	assert.Equal(t, OutcomeStays, a.Nodes[0].Outcome)
	assert.Nil(t, a.Nodes[0].Target)
	assertUSD(t, 0, a.Savings)
	assert.InDelta(t, 6*month, a.GPUHoursPerMonth, 1e-6)

	a = assessed(t, s, Prices{})
	assert.Equal(t, OutcomeStays, a.Nodes[0].Outcome)
	assert.Zero(t, a.GPUHoursPerMonth)
	assert.Empty(t, a.Workloads)

	empty := snapshot(node("a", daemonPod("exporter", 1, 1)))
	assertUSD(t, 0, assessed(t, empty, Prices{}).Savings)
}

func TestAssess_Smaller(t *testing.T) {
	t.Run("one machine", func(t *testing.T) {
		s := snapshot(azureNode("a", gpuPod("idle", 3), gpuPod("busy", 1), daemonPod("exporter", 1, 1), otherPod("proxy", 1, 4)))
		a := assessed(t, s, Prices{}, recommendation("idle", KindIdle))
		n := a.Nodes[0]
		require.Equal(t, OutcomeSmaller, n.Outcome)
		assert.Equal(t, []any{"Standard_NC24ads_A100_v4", 1}, []any{n.Target.Type, n.Count})
		assert.InDelta(t, nc24ads, n.TargetPrice.PerHour, 1e-9)
		assertUSD(t, (nc96ads-nc24ads)*month, a.Savings)
		assert.Zero(t, a.GPUHoursPerMonth)
		assert.Equal(t, ref("idle"), a.Workloads[0].Workload)
		assert.Len(t, a.Workloads, 1, "the busy workload has no part in it")
	})
	t.Run("several machines", func(t *testing.T) {
		s := snapshot(node("a", gpuPod("server", 1), gpuPod("server", 1), gpuPod("server", 1)))
		a := assessed(t, s, Prices{}, recommendation("server", KindSmallerGPU, toL4))
		n := a.Nodes[0]
		require.Equal(t, OutcomeSmaller, n.Outcome)
		assert.Equal(t, []any{"g6.xlarge", 3}, []any{n.Target.Type, n.Count}, "cheaper than one g6.12xlarge")
		assertUSD(t, (p4de-3*g6Large)*month, a.Savings)
	})
	t.Run("fewer GPUs", func(t *testing.T) {
		s := snapshot(azureNode("a", gpuPod("trainer", 4)))
		a := assessed(t, s, Prices{}, recommendation("trainer", KindFewerGPUs, gpusPerPod(2)))
		n := a.Nodes[0]
		require.Equal(t, OutcomeSmaller, n.Outcome)
		assert.Equal(t, []any{"Standard_NC48ads_A100_v4", 1}, []any{n.Target.Type, n.Count}, "one pod can't be divided")
		assertUSD(t, nc96ads/2*month, a.Savings)

		a = assessed(t, s, Prices{}, recommendation("trainer", KindFewerGPUs, gpusPerPod(3)))
		assert.Equal(t, OutcomeStays, a.Nodes[0].Outcome, "no machine has three GPUs")
		assert.InDelta(t, month, a.GPUHoursPerMonth, 1e-6)
	})
	t.Run("one pod keeps the GPU model", func(t *testing.T) {
		s := snapshot(node("a", gpuPod("server", 1), gpuPod("busy", 1)))
		a := assessed(t, s, Prices{}, recommendation("server", KindSmallerGPU, toL4))
		assert.Equal(t, OutcomeStays, a.Nodes[0].Outcome)
		assert.Zero(t, a.GPUHoursPerMonth, "a GPU that is still needed doesn't become free")
	})
	t.Run("requests don't fit", func(t *testing.T) {
		pod := gpuPod("server", 1)
		pod.Requests = resources(80, 900)
		a := assessed(t, snapshot(node("a", pod)), Prices{}, recommendation("server", KindSmallerGPU, toL4))
		assert.Equal(t, OutcomeStays, a.Nodes[0].Outcome)
	})
	t.Run("DaemonSets run on every machine", func(t *testing.T) {
		// A g6.xlarge has 4 CPUs: 1 for the system and 2 for the pod.
		for cpu, want := range map[float64]string{1: "g6.xlarge", 1.1: "g6.2xlarge"} {
			s := snapshot(node("a", gpuPod("server", 1), daemonPod("agent", cpu, 0)))
			s.Nodes[0].Pods[0].Requests = resources(2, 4)
			a := assessed(t, s, Prices{}, recommendation("server", KindSmallerGPU, toL4))
			require.NotNil(t, a.Nodes[0].Target)
			assert.Equal(t, want, a.Nodes[0].Target.Type, "%v CPUs", cpu)
		}
	})
	t.Run("the system reserve is taken from every machine", func(t *testing.T) {
		// A g6.xlarge has 16 GiB, of which 15.2 count: 7.2 for the system and 8 for the pod.
		for reserved, want := range map[int64]string{7: "g6.xlarge", 8: "g6.2xlarge"} {
			s := snapshot(node("a", gpuPod("server", 1)))
			s.Nodes[0].Allocatable.MemoryBytes = s.Nodes[0].Capacity.MemoryBytes - reserved*gib
			a := assessed(t, s, Prices{}, recommendation("server", KindSmallerGPU, toL4))
			require.NotNil(t, a.Nodes[0].Target)
			assert.Equal(t, want, a.Nodes[0].Target.Type, "%d GiB", reserved)
		}
	})
	t.Run("shared or split GPUs", func(t *testing.T) {
		for _, change := range []func(*metrics.GPUNode){
			func(n *metrics.GPUNode) { n.Shared = true }, func(n *metrics.GPUNode) { n.MIG = true },
		} {
			s := snapshot(azureNode("a", gpuPod("idle", 3), gpuPod("busy", 1)))
			change(&s.Nodes[0])
			assert.Equal(t, OutcomeStays, assessed(t, s, Prices{}, recommendation("idle", KindIdle)).Nodes[0].Outcome)
		}
	})
}

// TestAssess_SmallerThreshold prices three machines of one GPU at 3.72 and lets
// the CPUs of the node set its price.
func TestAssess_SmallerThreshold(t *testing.T) {
	cpu, memory := 0.01, 0.0
	p := Prices{Own: pricing.GPUPrices{"a100-80gb": 1}, Unit: func(string, string) pricing.Prices {
		return pricing.Prices{CPUPricePerCoreHour: &cpu, MemPricePerGiBHour: &memory, Currency: "USD"}
	}}
	for cpus, want := range map[float64]Outcome{65.1: OutcomeSmaller, 64.9: OutcomeStays} {
		s := snapshot(azureNode("a", gpuPod("idle", 1), gpuPod("busy", 1), gpuPod("busy", 1), gpuPod("busy", 1)))
		s.Nodes[0].Capacity.CPUCores, s.Nodes[0].Allocatable.CPUCores = cpus, cpus
		a := assessed(t, s, p, recommendation("idle", KindIdle))
		assert.Equal(t, want, a.Nodes[0].Outcome, "3.72 instead of %v", 4+cpus/100)
	}
}

func TestAssess_SeveralRecommendations(t *testing.T) {
	s := snapshot(node("a", gpuPod("one", 6), gpuPod("two", 2)))
	one, two := recommendation("one", KindIdle), recommendation("two", KindIdle)
	for _, alone := range []Recommendation{one, two} {
		a := assessed(t, s, Prices{}, alone)
		assertUSD(t, 0, a.Savings)
	}
	a := assessed(t, s, Prices{}, one, two)
	assertUSD(t, p4de*month, a.Savings)
	assert.Equal(t, []metrics.GPUWorkloadRef{ref("one"), ref("two")}, a.Nodes[0].Workloads, "both are needed")
	assert.InDelta(t, p4de*month*6/8, a.Workloads[0].PerMonth, 1e-6)
	assert.InDelta(t, p4de*month*2/8, a.Workloads[1].PerMonth, 1e-6)
	assert.Zero(t, a.GPUHoursPerMonth)

	t.Run("idle and smaller", func(t *testing.T) {
		a := assessed(t, s, Prices{}, one, recommendation("two", KindFewerGPUs, gpusPerPod(1)))
		assertUSD(t, 0, a.Savings)
		assert.InDelta(t, 7*month, a.GPUHoursPerMonth, 1e-6)

		s := snapshot(node("a", gpuPod("one", 6), gpuPod("two", 1)))
		a = assessed(t, s, Prices{}, one, recommendation("two", KindSmallerGPU, toL4))
		assertUSD(t, (p4de-g6Large)*month, a.Savings)
	})
	t.Run("one workload on two nodes", func(t *testing.T) {
		s := snapshot(node("a", gpuPod("one", 8)), node("b", gpuPod("one", 6), gpuPod("busy", 2)))
		a := assessed(t, s, Prices{}, one)
		assertUSD(t, p4de*month, a.Savings)
		assert.InDelta(t, 6*month, a.GPUHoursPerMonth, 1e-6, "only the GPUs on the node that stays")
		assert.Equal(t, []metrics.GPUNodeRef{{Name: "a"}}, a.Workloads[0].Nodes)
	})
}

func TestAssess_RoomIsUsedOnce(t *testing.T) {
	s := snapshot(
		node("b", gpuPod("one", 8), otherPod("proxy-b", 2, 8)),
		azureNode("a", gpuPod("two", 4), otherPod("proxy-a", 2, 8)),
	)
	idle := []Recommendation{recommendation("one", KindIdle), recommendation("two", KindIdle)}
	s.Room = room(4, 10)
	a := assessed(t, s, Prices{}, idle...)
	assert.Equal(t, []any{"b", OutcomeFreed}, []any{a.Nodes[0].Node.Name, a.Nodes[0].Outcome}, "the most expensive node first")
	assert.Equal(t, []any{"a", OutcomeStays}, []any{a.Nodes[1].Node.Name, a.Nodes[1].Outcome})
	assertUSD(t, p4de*month, a.Savings)
	assert.Equal(t, resources(4, 10), s.Room[0].Free, "the snapshot must not change")

	s.Room = room(8, 20)
	assertUSD(t, (p4de+nc96ads)*month, assessed(t, s, Prices{}, idle...).Savings)
}

func TestAssess_Blocked(t *testing.T) {
	bare := metrics.GPUWorkloadRef{Namespace: "ai", Kind: "Pod", Name: "notebook"}
	job := metrics.GPUWorkloadRef{Namespace: "ai", Kind: "CronJob", Name: "nightly"}
	for name, tt := range map[string]struct {
		change func(*metrics.GPUSnapshot)
		want   string
	}{
		"a busy GPU without a pod": {func(s *metrics.GPUSnapshot) { s.Nodes[0].UnclaimedBusy = true }, BlockedUnclaimed},
		"a pod without a controller": {func(s *metrics.GPUSnapshot) {
			s.Nodes[0].Pods = append(s.Nodes[0].Pods, metrics.NodePod{Name: "notebook", Workload: bare})
		}, BlockedNoController},
		"a pod without a known owner": {func(s *metrics.GPUSnapshot) {
			s.Nodes[0].Pods = append(s.Nodes[0].Pods, metrics.NodePod{Name: "notebook"})
		}, BlockedNoController},
		"a job that ran last week": {func(s *metrics.GPUSnapshot) {
			s.Workloads = append(s.Workloads, metrics.GPUWorkload{GPUWorkloadRef: job, Completes: true})
			s.Nodes[0].Holders = append(s.Nodes[0].Holders, job)
		}, BlockedJob},
		"another workload last week": {func(s *metrics.GPUSnapshot) {
			s.Nodes[0].Holders = append(s.Nodes[0].Holders, ref("scaled-down"))
		}, BlockedHolder},
		"a workload that needs no GPU any more": {func(s *metrics.GPUSnapshot) {
			p := otherPod("scaled-down", 1, 1)
			p.Workload = ref("scaled-down")
			s.Nodes[0].Pods = append(s.Nodes[0].Pods, p)
			s.Nodes[0].Holders = append(s.Nodes[0].Holders, ref("scaled-down"))
		}, BlockedHolder},
		"a GPU pod that is not known": {func(s *metrics.GPUSnapshot) {
			s.Nodes[0].Pods = append(s.Nodes[0].Pods, gpuPod("unknown", 1))
		}, BlockedHolder},
		"a DaemonSet with a GPU": {func(s *metrics.GPUSnapshot) {
			p := daemonPod("encoder", 1, 1)
			p.GPUs = 1
			s.Nodes[0].Pods = append(s.Nodes[0].Pods, p)
		}, BlockedHolder},
		"unknown capacity":       {func(s *metrics.GPUSnapshot) { s.Nodes[0].Capacity = metrics.CPUMemory{} }, BlockedUnknownCapacity},
		"unknown allocatable":    {func(s *metrics.GPUSnapshot) { s.Nodes[0].Allocatable.CPUCores = 0 }, BlockedUnknownCapacity},
		"unknown number of GPUs": {func(s *metrics.GPUSnapshot) { s.Nodes[0].GPUs = 0 }, BlockedUnknownCapacity},
		"another pod needs a GPU": {func(s *metrics.GPUSnapshot) {
			s.Workloads = append(s.Workloads, metrics.GPUWorkload{GPUWorkloadRef: ref("queued"), PerPod: 8, Pending: 1})
		}, BlockedWaiting},
		"a pod on an unknown node": {func(s *metrics.GPUSnapshot) {
			s.Workloads = append(s.Workloads, metrics.GPUWorkload{GPUWorkloadRef: ref("lost"), Running: 1})
		}, BlockedWaiting},
	} {
		t.Run(name, func(t *testing.T) {
			s := snapshot(node("a", gpuPod("idle", 7)))
			tt.change(s)
			a := assessed(t, s, Prices{}, recommendation("idle", KindIdle))
			assert.Equal(t, OutcomeStays, a.Nodes[0].Outcome)
			assert.Equal(t, []string{tt.want}, a.Nodes[0].Blocked)
			assertUSD(t, 0, a.Savings)
			assert.InDelta(t, 7*month, a.GPUHoursPerMonth, 1e-6)
		})
	}
	s := snapshot(node("a", gpuPod("idle", 7)))
	s.Workloads = append(s.Workloads, metrics.GPUWorkload{GPUWorkloadRef: ref("queued"), PerPod: 9, Pending: 1})
	assertUSD(t, p4de*month, assessed(t, s, Prices{}, recommendation("idle", KindIdle)).Savings)

	s = snapshot(node("a", gpuPod("idle", 7)))
	s.Workloads[0].GPUWorkloadRef, s.Nodes[0].Pods[0].Workload, s.Nodes[0].Holders[0] = bare, bare, bare
	r := recommendation("", KindIdle)
	r.Workload = bare
	assertUSD(t, p4de*month, assessed(t, s, Prices{}, r).Savings)
}

// TestAssess_Problems: nobody can tell that a node is free when part of the
// data is missing.
func TestAssess_Problems(t *testing.T) {
	for code, money := range map[metrics.GPUProblemCode]bool{
		metrics.GPUProblemNoNodes: false, metrics.GPUProblemNoRequests: false,
		metrics.GPUProblemMixedClusters: false, metrics.GPUProblemUnmatchedGPUs: false,
		metrics.GPUProblemNoNodeLabels: true, metrics.GPUProblemAPIMismatch: true,
	} {
		s := snapshot(node("a", gpuPod("idle", 8)))
		s.Problems = []metrics.GPUProblem{{Code: code}}
		a := assessed(t, s, Prices{}, recommendation("idle", KindIdle))
		assert.Equal(t, money, len(a.PerMonth) > 0, code)
		if !money {
			assert.InDelta(t, 8*month, a.GPUHoursPerMonth, 1e-6, code)
		}
	}

	t.Run("no nodes at all", func(t *testing.T) {
		s := snapshot(node("a", gpuPod("idle", 8), gpuPod("many", 4), gpuPod("rare", 2), gpuPod("server", 1), gpuPod("server", 1), gpuPod("server", 1)))
		s.Nodes, s.Problems = nil, []metrics.GPUProblem{{Code: metrics.GPUProblemNoNodes}}
		find(s, "rare").Usage.BusyShare = 0.05
		a := assessed(t, s, Prices{}, recommendation("idle", KindIdle), recommendation("many", KindFewerGPUs),
			recommendation("rare", KindMostlyIdle), recommendation("server", KindMIG, perGPU(2)))
		assert.Empty(t, a.Nodes)
		assertUSD(t, 0, a.Savings)
		got := map[string]float64{}
		for _, w := range a.Workloads {
			got[w.Workload.Name] = w.GPUHoursPerMonth / month
		}
		assert.InDeltaMapValues(t, map[string]float64{"idle": 8, "many": 3, "rare": 1.9, "server": 1}, got, 1e-9)
	})
}

// TestAssess_NotRecommended: results without confidence change nothing.
func TestAssess_NotRecommended(t *testing.T) {
	s := snapshot(node("a", gpuPod("w", 8)))
	for _, kind := range []Kind{KindNeverRan, KindNotMeasured, KindFits, KindIdle} {
		a := assessed(t, s, Prices{}, Recommendation{Workload: ref("w"), Kind: kind})
		assertUSD(t, 0, a.Savings)
		assert.Zero(t, a.WithLow.GPUHoursPerMonth, kind)
	}
	a := assessed(t, s, Prices{}, recommendation("not in the snapshot", KindIdle))
	assertUSD(t, 0, a.WithLow)
	assert.Zero(t, a.WithLow.GPUHoursPerMonth)
}

func TestAssess_UnknownPrice(t *testing.T) {
	for name, change := range map[string]func(*metrics.GPUNode){
		"region":       func(n *metrics.GPUNode) { n.Region = "nowhere-1" },
		"machine type": func(n *metrics.GPUNode) { n.InstanceType = "p99.24xlarge" },
		"model":        func(n *metrics.GPUNode) { n.InstanceType, n.Model = "", "NVIDIA A40" },
		"provider":     func(n *metrics.GPUNode) { n.Provider = "example" },
	} {
		s := snapshot(node("a", gpuPod("idle", 8)))
		change(&s.Nodes[0])
		a := assessed(t, s, Prices{Provider: "aws", Region: "us-east-1"}, recommendation("idle", KindIdle))
		assert.Equal(t, OutcomeFreed, a.Nodes[0].Outcome, name)
		assert.Nil(t, a.Nodes[0].Price, name)
		assertUSD(t, 0, a.Savings)
		assert.InDelta(t, 8*month, a.GPUHoursPerMonth, 1e-6, name)
	}
	s := snapshot(node("a", gpuPod("idle", 7), gpuPod("server", 1)))
	s.Nodes[0].Region = "nowhere-1"
	a := assessed(t, s, Prices{}, recommendation("idle", KindIdle), recommendation("server", KindSmallerGPU, toL4))
	assert.Equal(t, OutcomeStays, a.Nodes[0].Outcome)
}

func TestAssess_Place(t *testing.T) {
	price := func(p Prices, change func(*metrics.GPUNode)) *pricing.NodePrice {
		s := snapshot(node("a", gpuPod("idle", 8)))
		change(&s.Nodes[0])
		return assessed(t, s, p, recommendation("idle", KindIdle)).Nodes[0].Price
	}
	spec := Prices{Provider: "AWS", Region: "us-east-1"}
	noRegion := func(n *metrics.GPUNode) { n.Region = "" }
	require.NotNil(t, price(spec, noRegion))
	assert.Nil(t, price(Prices{}, noRegion))
	assert.Nil(t, price(Prices{Provider: "gcp", Region: "us-east-1"}, noRegion), "the region of another provider")

	unlabelled := func(n *metrics.GPUNode) { n.Provider, n.Region, n.InstanceType = "", "", "" }
	got := price(spec, unlabelled)
	require.NotNil(t, got)
	assert.Equal(t, []any{pricing.BasisEstimated, "p4de.24xlarge"}, []any{got.Basis, got.Machine.Type})
	assert.Nil(t, price(Prices{}, unlabelled))
}

func TestAssess_OwnPrices(t *testing.T) {
	cpu, memory := 0.03, 0.004
	unit := func(string, string) pricing.Prices {
		return pricing.Prices{CPUPricePerCoreHour: &cpu, MemPricePerGiBHour: &memory, Currency: "EUR"}
	}
	nodePrice := 8*1.5 + 96*cpu + 1120*memory
	freed := snapshot(node("a", gpuPod("idle", 8)))
	idle := recommendation("idle", KindIdle)

	a := assessed(t, freed, Prices{Own: pricing.GPUPrices{"a100-80gb": 1.5}, Unit: unit}, idle)
	assert.InDelta(t, nodePrice*month, a.PerMonth["EUR"], 1e-6)
	assert.Equal(t, pricing.BasisOwn, a.Nodes[0].Price.Basis)

	onPremises := snapshot(node("a", gpuPod("idle", 8)))
	onPremises.Nodes[0].Provider, onPremises.Nodes[0].Region, onPremises.Nodes[0].InstanceType = "", "", ""
	onPremises.Nodes[0].Model = "NVIDIA A40"
	a = assessed(t, onPremises, Prices{Own: pricing.GPUPrices{"a40": 1.5}, Unit: unit}, idle)
	assert.InDelta(t, nodePrice*month, a.PerMonth["EUR"], 1e-6, "a model without a built-in price")

	a = assessed(t, freed, Prices{Own: pricing.GPUPrices{"a100-80gb": 1.5}}, idle)
	assert.Nil(t, a.Nodes[0].Price, "no price of CPU and memory")
	assert.Empty(t, a.PerMonth)

	for _, invalid := range []float64{0, -2, math.NaN()} {
		a = assessed(t, freed, Prices{Own: pricing.GPUPrices{"a100-80gb": invalid}, Unit: unit}, idle)
		assertUSD(t, p4de*month, a.Savings)
	}

	t.Run("replaced", func(t *testing.T) {
		s := snapshot(node("a", gpuPod("server", 1)))
		smaller := recommendation("server", KindSmallerGPU, toL4)
		inUSD := func(provider, region string) pricing.Prices {
			p := unit(provider, region)
			p.Currency = "USD"
			return p
		}
		a := assessed(t, s, Prices{Own: pricing.GPUPrices{"a100-80gb": 1.5}, Unit: inUSD}, smaller)
		assert.Equal(t, OutcomeStays, a.Nodes[0].Outcome, "an own price can't be compared with a list price")
		a = assessed(t, s, Prices{Own: pricing.GPUPrices{"l4": 0.1}, Unit: inUSD}, smaller)
		assert.Equal(t, OutcomeStays, a.Nodes[0].Outcome, "nor a list price with an own price")

		a = assessed(t, s, Prices{Own: pricing.GPUPrices{"a100-80gb": 1.5, "l4": 0.4}, Unit: unit}, smaller)
		require.Equal(t, OutcomeSmaller, a.Nodes[0].Outcome)
		assert.Equal(t, "g6.xlarge", a.Nodes[0].Target.Type)
		assert.InDelta(t, (nodePrice-(0.4+4*cpu+16*memory))*month, a.PerMonth["EUR"], 1e-6)
	})
}

func TestAssess_Sharing(t *testing.T) {
	server := func(n int) []metrics.NodePod {
		pods := make([]metrics.NodePod, 0, n)
		for range n {
			pods = append(pods, gpuPod("server", 1))
		}
		return pods
	}
	mig := recommendation("server", KindMIG, perGPU(7))

	t.Run("frees a node", func(t *testing.T) {
		s := snapshot(node("a", server(2)...), node("b", server(3)...))
		a := assessed(t, s, Prices{}, mig)
		byName := map[string]NodeResult{}
		for _, n := range a.Nodes {
			byName[n.Node.Name] = n
		}
		assert.Equal(t, OutcomeFreed, byName["a"].Outcome)
		assert.Equal(t, OutcomeStays, byName["b"].Outcome, "it holds most of the pods")
		assertUSD(t, p4de*month, a.Savings)
		assert.InDelta(t, 2*month, a.GPUHoursPerMonth, 1e-6, "five pods on one GPU, of which two GPUs were on the freed node")
	})
	t.Run("prefers a node that stays anyway", func(t *testing.T) {
		s := snapshot(node("a", append(server(2), gpuPod("busy", 6))...), node("b", server(3)...))
		a := assessed(t, s, Prices{}, mig)
		assertUSD(t, p4de*month, a.Savings)
		assert.InDelta(t, month, a.GPUHoursPerMonth, 1e-6)
	})
	t.Run("one GPU is not enough", func(t *testing.T) {
		s := snapshot(node("a", server(1)...), node("b", server(2)...))
		a := assessed(t, s, Prices{}, recommendation("server", KindMIG, perGPU(2)))
		assertUSD(t, p4de*month, a.Savings)
		assert.Zero(t, a.GPUHoursPerMonth)
	})
	t.Run("no CPU for all pods", func(t *testing.T) {
		s := snapshot(node("a", server(2)...), node("b", server(2)...))
		for i := range s.Nodes {
			for j := range s.Nodes[i].Pods {
				s.Nodes[i].Pods[j].Requests.CPUCores = 40
			}
		}
		a := assessed(t, s, Prices{}, mig)
		assertUSD(t, 0, a.Savings)
		assert.InDelta(t, 2*month, a.GPUHoursPerMonth, 1e-6, "one GPU on each node")

		s.Nodes[1].Allocatable.CPUCores = 60
		a = assessed(t, s, Prices{}, mig)
		assertUSD(t, 0, a.Savings)
		assert.Zero(t, a.GPUHoursPerMonth, "nothing moves when a pod has no room")
	})
	t.Run("smaller machine", func(t *testing.T) {
		s := snapshot(azureNode("a", server(4)...))
		a := assessed(t, s, Prices{}, mig)
		require.Equal(t, OutcomeSmaller, a.Nodes[0].Outcome)
		assert.Equal(t, []any{"Standard_NC24ads_A100_v4", 1}, []any{a.Nodes[0].Target.Type, a.Nodes[0].Count})
	})
	t.Run("low confidence is apart", func(t *testing.T) {
		s := snapshot(node("a", server(2)...), node("b", server(3)...), node("c", gpuPod("idle", 8)))
		a := assessed(t, s, Prices{}, recommendation("server", KindTimeSlicing, perGPU(4), low), recommendation("idle", KindIdle))
		assertUSD(t, p4de*month, a.Savings)
		assertUSD(t, 2*p4de*month, a.WithLow)
		assert.InDelta(t, p4de*month, a.LowConfidence["USD"], 1e-6)
		assert.Zero(t, a.GPUHoursPerMonth)
		assert.InDelta(t, month, a.LowConfidenceGPUHours, 1e-6)
	})
}

func TestAssess_EfficiencyOnly(t *testing.T) {
	t.Run("mostly idle", func(t *testing.T) {
		s := snapshot(node("a", gpuPod("rare", 8)))
		s.Workloads[0].Usage.BusyShare = 0.1
		a := assessed(t, s, Prices{}, recommendation("rare", KindMostlyIdle))
		assertUSD(t, 0, a.Savings)
		assert.Equal(t, OutcomeStays, a.Nodes[0].Outcome)
		assert.InDelta(t, 8*0.9*month, a.GPUHoursPerMonth, 1e-6)
	})
	t.Run("mostly idle on a node with an amount", func(t *testing.T) {
		s := snapshot(azureNode("a", gpuPod("rare", 1), gpuPod("idle", 3)))
		s.Workloads[0].Usage.BusyShare = 0.1
		a := assessed(t, s, Prices{}, recommendation("rare", KindMostlyIdle), recommendation("idle", KindIdle))
		assertUSD(t, (nc96ads-nc24ads)*month, a.Savings)
		assert.Zero(t, a.GPUHoursPerMonth)
	})
	t.Run("jobs", func(t *testing.T) {
		s := snapshot(node("a", gpuPod("nightly", 4)))
		w := &s.Workloads[0]
		w.Completes, w.Finished, w.Usage.GPUHours, w.Usage.BusyShare = true, 7, 28, 0
		perMonth := 28 * month / (7 * 24)
		a := assessed(t, s, Prices{}, recommendation("nightly", KindIdle))
		assertUSD(t, 0, a.Savings)
		assert.Equal(t, []string{BlockedJob}, a.Nodes[0].Blocked)
		assert.InDelta(t, perMonth, a.GPUHoursPerMonth, 1e-6)
		assert.InDelta(t, perMonth/4, assessed(t, s, Prices{}, recommendation("nightly", KindFewerGPUs, gpusPerPod(3))).GPUHoursPerMonth, 1e-6)
		assert.Zero(t, assessed(t, s, Prices{}, recommendation("nightly", KindSmallerGPU, toL4)).GPUHoursPerMonth)
		s.WindowSeconds = 0
		assert.Zero(t, assessed(t, s, Prices{}, recommendation("nightly", KindIdle)).GPUHoursPerMonth)
	})
	t.Run("MIG instances", func(t *testing.T) {
		s := snapshot(node("a", gpuPod("idle", 1), gpuPod("busy", 1)))
		s.Nodes[0].MIG = true
		w := &s.Workloads[0]
		w.Resource, w.Usage.MIGProfiles = "nvidia.com/mig-3g.40gb", []string{"3g.40gb"}
		assert.InDelta(t, month/2, assessed(t, s, Prices{}, recommendation("idle", KindIdle)).GPUHoursPerMonth, 1e-6)
		smaller := recommendation("idle", KindMIG, perGPU(7))
		assert.Zero(t, assessed(t, s, Prices{}, smaller).GPUHoursPerMonth, "a smaller instance frees no whole GPU")
		w.Usage.MIGProfiles = []string{"9g.99gb"}
		assert.Zero(t, assessed(t, s, Prices{}, recommendation("idle", KindIdle)).GPUHoursPerMonth, "the size is not known")
		w.Usage.MIGProfiles = nil
		assert.Zero(t, assessed(t, s, Prices{}, recommendation("idle", KindIdle)).GPUHoursPerMonth)
	})
}

// TestAssess_TwoClusters has the same node, pod and workload names in both.
func TestAssess_TwoClusters(t *testing.T) {
	cluster := func(name string, n metrics.GPUNode) (*metrics.GPUSnapshot, Recommendation) {
		s := snapshot(n)
		s.Cluster, s.Nodes[0].Cluster = name, name
		w := ref("idle")
		w.Cluster = name
		s.Workloads[0].GPUWorkloadRef, s.Nodes[0].Pods[0].Workload, s.Nodes[0].Holders[0] = w, w, w
		r := recommendation("idle", KindIdle)
		r.Workload = w
		return s, r
	}
	first, idleInFirst := cluster("first", node("gpu-1", gpuPod("idle", 4)))
	second, idleInSecond := cluster("second", azureNode("gpu-1", gpuPod("idle", 4)))

	assertUSD(t, p4de*month, assessed(t, first, Prices{}, idleInFirst, idleInSecond).Savings)
	a := assessed(t, second, Prices{}, idleInFirst, idleInSecond)
	assertUSD(t, nc96ads*month, a.Savings)
	assert.Equal(t, "second", a.Nodes[0].Node.Cluster)
	assert.Equal(t, "second", a.Workloads[0].Workload.Cluster)
	assertUSD(t, 0, assessed(t, second, Prices{}, idleInFirst).Savings)
}

// TestAssess_FromUsage goes from the usage to the amount.
func TestAssess_FromUsage(t *testing.T) {
	s := snapshot(node("a", gpuPod("idle", 7), gpuPod("server", 1)))
	find(s, "idle").Usage.BusyShare = 0
	find(s, "idle").Usage.LongerBusyShare = ptr(0.0)
	find(s, "idle").Usage.GPUHours = 7 * 168
	quiet(13, 0.1)(find(s, "server"))
	recs := func() []Recommendation {
		out := make([]Recommendation, 0, len(s.Workloads))
		for _, w := range s.Workloads {
			out = append(out, Recommend(w, pricing.Machines("aws", "us-east-1"), input()))
		}
		return out
	}
	assertUSD(t, (p4de-g6Large)*month, assessed(t, s, Prices{}, recs()...).Savings)

	for i := range s.Workloads {
		s.Workloads[i].Usage = nil
	}
	a := assessed(t, s, Prices{}, recs()...)
	assertUSD(t, 0, a.WithLow)
	assert.Zero(t, a.WithLow.GPUHoursPerMonth, "without metrics nothing is recommended")
}

func TestPack(t *testing.T) {
	m := &pricing.Machine{Model: "l4", GPUs: 2, VCPU: 10, MemoryGiB: 100}
	pod := func(gpus int32, cpu float64, gibs int64, models ...string) unit {
		return unit{gpus: gpus, requests: resources(cpu, gibs), models: models}
	}
	for name, tt := range map[string]struct {
		units []unit
		want  int
	}{
		"exactly full":               {[]unit{pod(2, 9, 94, "l4")}, 1},
		"too many CPUs":              {[]unit{pod(2, 9.1, 94, "l4")}, 0},
		"95% of the memory":          {[]unit{pod(2, 9, 95, "l4")}, 0},
		"too many GPUs":              {[]unit{pod(3, 1, 1, "l4")}, 0},
		"another model":              {[]unit{pod(1, 1, 1, "t4")}, 0},
		"one of its models":          {[]unit{pod(1, 1, 1, "t4", "l4")}, 1},
		"by GPUs":                    {[]unit{pod(1, 1, 1, "l4"), pod(1, 1, 1, "l4"), pod(1, 1, 1, "l4")}, 2},
		"by CPUs":                    {[]unit{pod(1, 5, 1, "l4"), pod(1, 5, 1, "l4")}, 2},
		"with a pod that has no GPU": {[]unit{pod(1, 5, 1, "l4"), pod(0, 5, 1)}, 2},
	} {
		assert.Equal(t, tt.want, pack(tt.units, m, resources(1, 1)), name)
	}
}
