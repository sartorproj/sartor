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

package service

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestAutoscalerSummary(t *testing.T) {
	tests := []struct {
		name          string
		status        autoscalingv1alpha1.TailoringStatus
		wantKinds     []string
		wantConflicts int
	}{
		{name: "none", wantKinds: []string{}},
		{name: "plain HPA", status: autoscalingv1alpha1.TailoringStatus{
			Autoscalers: []autoscalingv1alpha1.DetectedAutoscaler{hpa("example-app", "")},
		}, wantKinds: []string{"HPA"}},
		{name: "HPA managed by KEDA counts as KEDA only", status: autoscalingv1alpha1.TailoringStatus{
			Autoscalers: []autoscalingv1alpha1.DetectedAutoscaler{hpa("keda-hpa-example-app", "example-app"), scaledObject("example-app")},
		}, wantKinds: []string{"KEDA"}},
		{name: "KEDA-managed HPA without its ScaledObject", status: autoscalingv1alpha1.TailoringStatus{
			Autoscalers: []autoscalingv1alpha1.DetectedAutoscaler{hpa("keda-hpa-example-app", "example-app")},
		}, wantKinds: []string{"KEDA"}},
		{name: "ScaledObject without its HPA", status: autoscalingv1alpha1.TailoringStatus{
			Autoscalers: []autoscalingv1alpha1.DetectedAutoscaler{scaledObject("example-app")},
		}, wantKinds: []string{"KEDA"}},
		{name: "several autoscalers, with conflicts", status: withAutoscalers(autoscalingv1alpha1.Tailoring{}, 2,
			vpa("example-app"), hpa("example-app", ""), hpa("keda-hpa-example-app", "example-app"), vpa("other")).Status,
			wantKinds: []string{"HPA", "KEDA", "VPA"}, wantConflicts: 2},
		{name: "unknown kinds are ignored", status: autoscalingv1alpha1.TailoringStatus{
			Autoscalers: []autoscalingv1alpha1.DetectedAutoscaler{{Kind: "ExampleAutoscaler", Name: "example-app"}, {Kind: ""}},
		}, wantKinds: []string{}},
		{name: "vpaDetected without an autoscaler entry", status: autoscalingv1alpha1.TailoringStatus{VPADetected: true},
			wantKinds: []string{"VPA"}},
		{name: "scaling summary without conflicts", status: autoscalingv1alpha1.TailoringStatus{
			Scaling: &autoscalingv1alpha1.ScalingSummary{Reason: "No autoscalers."},
		}, wantKinds: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kinds, conflicts := autoscalerSummary(&tt.status)
			assert.Equal(t, tt.wantKinds, kinds)
			assert.Equal(t, tt.wantConflicts, conflicts)
		})
	}
}

func TestWorkloadDirection(t *testing.T) {
	tests := []struct {
		cpu, mem float64
		want     string
	}{
		{0, 0, DirectionUnchanged},
		{1, 0, DirectionOver},
		{0, 1, DirectionOver},
		{1, 1, DirectionOver},
		{-1, 0, DirectionUnder},
		{0, -1, DirectionUnder},
		{-1, -1, DirectionUnder},
		{1, -1, DirectionMixed},
		{-1, 1, DirectionMixed},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, workloadDirection(tt.cpu, tt.mem), "cpu %v, memory %v", tt.cpu, tt.mem)
	}
}

func TestBuildWorkloadRow(t *testing.T) {
	type want struct {
		excluded                 string
		replicas                 *int32
		direction                string
		cpuCurPod, cpuRecPod     float64
		cpuCur, cpuRec, cpuNet   float64
		memCurPod, memRecPod     float64
		memCur, memRec, memNet   float64
		cpuPercent, memPercent   *float64
		cpuReclaim, cpuIncrease  float64
		memReclaim, memIncreased float64
	}
	tests := []struct {
		name string
		item autoscalingv1alpha1.Tailoring
		want want
	}{
		{name: "no last analysis", item: notAnalyzed("example-namespace", "example-app"), want: want{excluded: ExcludedNoAnalysis}},
		{
			name: "no replica count",
			item: analyzed("example-namespace", "example-app", "", nil, ctr("app", "1", "1Gi", "500m", "512Mi")),
			want: want{excluded: ExcludedNoReplicas},
		},
		{
			name: "negative replicas",
			item: analyzed("example-namespace", "example-app", "", replicas(-3), ctr("app", "1", "1Gi", "500m", "512Mi")),
			want: want{excluded: ExcludedNoReplicas},
		},
		{
			name: "no containers",
			item: analyzed("example-namespace", "example-app", "", replicas(2)),
			want: want{excluded: ExcludedNoCurrentRequest, replicas: replicas(2)},
		},
		{
			name: "no recommendation",
			item: analyzed("example-namespace", "example-app", "", replicas(2), ctr("app", "1", "1Gi", "", "")),
			want: want{excluded: ExcludedNoCurrentRequest, replicas: replicas(2)},
		},
		{
			name: "zero replicas: zero totals, null percentages, direction from the per-pod change",
			item: analyzed("example-namespace", "example-app", "", replicas(0), ctr("app", "1", "1Gi", "500m", "512Mi")),
			want: want{
				replicas: replicas(0), direction: DirectionOver,
				cpuCurPod: 1, cpuRecPod: 0.5, memCurPod: 1, memRecPod: 0.5,
			},
		},
		{
			name: "CPU recommendation only: memory keeps its current request",
			item: analyzed("example-namespace", "example-app", "", replicas(2), ctr("app", "1", "1Gi", "250m", "")),
			want: want{
				replicas: replicas(2), direction: DirectionOver,
				cpuCurPod: 1, cpuRecPod: 0.25, cpuCur: 2, cpuRec: 0.5, cpuNet: 1.5, cpuReclaim: 1.5, cpuPercent: ptrFloat(75),
				memCurPod: 1, memRecPod: 1, memCur: 2, memRec: 2, memPercent: ptrFloat(0),
			},
		},
		{
			name: "memory recommendation only, no CPU request at all",
			item: analyzed("example-namespace", "example-app", "", replicas(4), ctr("app", "", "1Gi", "", "1536Mi")),
			want: want{
				replicas: replicas(4), direction: DirectionUnder,
				memCurPod: 1, memRecPod: 1.5, memCur: 4, memRec: 6, memNet: -2, memIncreased: 2, memPercent: ptrFloat(-50),
			},
		},
		{
			name: "zero current requests: null percentages",
			item: analyzed("example-namespace", "example-app", "", replicas(2), ctr("app", "0", "0", "500m", "512Mi")),
			want: want{
				replicas: replicas(2), direction: DirectionUnder,
				cpuRecPod: 0.5, cpuRec: 1, cpuNet: -1, cpuIncrease: 1,
				memRecPod: 0.5, memRec: 1, memNet: -1, memIncreased: 1,
			},
		},
		{
			name: "mixed: CPU down, memory up; a container without a recommendation keeps its request",
			item: analyzed("example-namespace", "example-app", "", replicas(2),
				ctr("app", "1", "1Gi", "500m", "2Gi"),
				ctr("sidecar", "500m", "1Gi", "", ""),
			),
			want: want{
				replicas: replicas(2), direction: DirectionMixed,
				cpuCurPod: 1.5, cpuRecPod: 1, cpuCur: 3, cpuRec: 2, cpuNet: 1, cpuReclaim: 1, cpuPercent: ptrFloat(100.0 / 3),
				memCurPod: 2, memRecPod: 3, memCur: 4, memRec: 6, memNet: -2, memIncreased: 2, memPercent: ptrFloat(-50),
			},
		},
		{
			name: "opposite container changes cancel out: unchanged net, but reclaimable and increase are kept",
			item: analyzed("example-namespace", "example-app", "", replicas(1),
				ctr("app", "1", "1Gi", "500m", "1Gi"),
				ctr("sidecar", "500m", "1Gi", "1", "1Gi"),
			),
			want: want{
				replicas: replicas(1), direction: DirectionUnchanged,
				cpuCurPod: 1.5, cpuRecPod: 1.5, cpuCur: 1.5, cpuRec: 1.5, cpuReclaim: 0.5, cpuIncrease: 0.5, cpuPercent: ptrFloat(0),
				memCurPod: 2, memRecPod: 2, memCur: 2, memRec: 2, memPercent: ptrFloat(0),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, reason := evaluateSavings(&tt.item)
			row := buildWorkloadRow(&tt.item, ts, reason, SavingsPricing{})
			assert.Equal(t, tt.want.replicas, row.Replicas)
			assert.NotNil(t, row.AutoscalerKinds)
			if tt.want.excluded != "" {
				assert.False(t, row.Included)
				require.NotNil(t, row.ExcludedReason)
				assert.Equal(t, tt.want.excluded, *row.ExcludedReason)
				assert.Nil(t, row.Direction)
				assert.Nil(t, row.CPU)
				assert.Nil(t, row.Memory)
				assert.Nil(t, row.Cost)
				return
			}
			assert.True(t, row.Included)
			assert.Nil(t, row.ExcludedReason)
			require.NotNil(t, row.Direction)
			assert.Equal(t, tt.want.direction, *row.Direction)
			require.NotNil(t, row.CPU)
			require.NotNil(t, row.Memory)
			c, m := row.CPU, row.Memory
			for _, f := range []struct {
				name      string
				want, got float64
			}{
				{"cpu.currentPerPodCores", tt.want.cpuCurPod, c.CurrentPerPodCores},
				{"cpu.recommendedPerPodCores", tt.want.cpuRecPod, c.RecommendedPerPodCores},
				{"cpu.totalRequestedCores", tt.want.cpuCur, c.TotalRequestedCores},
				{"cpu.totalRecommendedCores", tt.want.cpuRec, c.TotalRecommendedCores},
				{"cpu.netCores", tt.want.cpuNet, c.NetCores},
				{"cpu.reclaimableCores", tt.want.cpuReclaim, c.ReclaimableCores},
				{"cpu.increaseCores", tt.want.cpuIncrease, c.IncreaseCores},
				{"memory.currentPerPodGiB", tt.want.memCurPod, m.CurrentPerPodGiB},
				{"memory.recommendedPerPodGiB", tt.want.memRecPod, m.RecommendedPerPodGiB},
				{"memory.totalRequestedGiB", tt.want.memCur, m.TotalRequestedGiB},
				{"memory.totalRecommendedGiB", tt.want.memRec, m.TotalRecommendedGiB},
				{"memory.netGiB", tt.want.memNet, m.NetGiB},
				{"memory.reclaimableGiB", tt.want.memReclaim, m.ReclaimableGiB},
				{"memory.increaseGiB", tt.want.memIncreased, m.IncreaseGiB},
			} {
				assert.InDelta(t, f.want, f.got, delta, f.name)
			}
			assert.InDelta(t, c.TotalRequestedCores-c.TotalRecommendedCores, c.NetCores, delta, "cpu net is requested - recommended")
			assert.InDelta(t, m.TotalRequestedGiB-m.TotalRecommendedGiB, m.NetGiB, delta, "memory net is requested - recommended")
			for _, p := range []struct {
				name      string
				want, got *float64
			}{{"cpu.netPercent", tt.want.cpuPercent, c.NetPercent}, {"memory.netPercent", tt.want.memPercent, m.NetPercent}} {
				if p.want == nil {
					assert.Nil(t, p.got, p.name)
					continue
				}
				require.NotNil(t, p.got, p.name)
				assert.InDelta(t, *p.want, *p.got, delta, p.name)
			}
		})
	}
}

func TestBuildWorkloadRow_Identity(t *testing.T) {
	item := analyzed("example-namespace", "example-app", "example-cluster", replicas(3), ctr("app", "1", "1Gi", "500m", "512Mi"))
	item.Spec.Target = autoscalingv1alpha1.TargetRef{Kind: "ExampleKind", Name: "example-workload", Namespace: "workload-namespace", Cluster: "example-cluster"}
	item = withAutoscalers(item, 1, hpa("example-app", ""), vpa("example-app"))
	ts, reason := evaluateSavings(&item)
	row := buildWorkloadRow(&item, ts, reason, SavingsPricing{})

	assert.Equal(t, "example-cluster", row.Cluster)
	assert.Equal(t, "example-namespace", row.Namespace)
	assert.Equal(t, "example-app", row.Tailoring)
	assert.Equal(t, "ExampleKind", row.WorkloadKind, "unknown workload kinds are passed through")
	assert.Equal(t, "example-workload", row.WorkloadName)
	assert.Equal(t, "workload-namespace", row.WorkloadNamespace)
	assert.Equal(t, []string{"HPA", "VPA"}, row.AutoscalerKinds)
	assert.Equal(t, 1, row.AutoscalerConflicts)
}

// sumDataset has several clusters, namespaces (one overridden by
// spec.target.namespace), increases, decreases, zero replicas, partial
// recommendations and excluded Tailorings.
func sumDataset() []autoscalingv1alpha1.Tailoring {
	overridden := analyzed("example-namespace", "overridden", "example-cluster", replicas(3), ctr("app", "2", "3Gi", "1", "1Gi"))
	overridden.Spec.Target.Namespace = "workload-namespace"
	return []autoscalingv1alpha1.Tailoring{
		analyzed("example-namespace", "a-app", "example-cluster", replicas(2),
			ctr("app", "1", "1Gi", "500m", "512Mi"), ctr("sidecar", "100m", "64Mi", "200m", "128Mi")),
		analyzed("example-namespace", "b-app", "example-cluster", replicas(5), ctr("app", "250m", "256Mi", "750m", "1Gi")),
		analyzed("example-namespace", "c-app", "example-cluster", replicas(0), ctr("app", "4", "8Gi", "1", "1Gi")),
		analyzed("another-namespace", "d-app", "example-cluster", replicas(1), ctr("app", "1", "", "300m", "")),
		analyzed("another-namespace", "e-app", "other-cluster", replicas(7), ctr("app", "", "2Gi", "", "1Gi")),
		analyzed("another-namespace", "f-app", "other-cluster", replicas(1),
			ctr("app", "3", "1Gi", "1", "4Gi"), ctr("extra", "1", "1Gi", "", "")),
		analyzed("example-namespace", "g-app", "", replicas(2), ctr("app", "1500m", "1536Mi", "1", "1Gi")),
		overridden,
		notAnalyzed("example-namespace", "pending"),
		analyzed("example-namespace", "no-replicas", "example-cluster", nil, ctr("app", "8", "8Gi", "1", "1Gi")),
		analyzed("another-namespace", "no-recommendation", "other-cluster", replicas(3), ctr("app", "8", "8Gi", "", "")),
	}
}

func addAmounts(sum *SavingsAmounts, w WorkloadSavings) {
	sum.CPU.ReclaimableCores += w.CPU.ReclaimableCores
	sum.CPU.IncreaseCores += w.CPU.IncreaseCores
	sum.CPU.NetCores += w.CPU.NetCores
	sum.CPU.TotalRequestedCores += w.CPU.TotalRequestedCores
	sum.Memory.ReclaimableGiB += w.Memory.ReclaimableGiB
	sum.Memory.IncreaseGiB += w.Memory.IncreaseGiB
	sum.Memory.NetGiB += w.Memory.NetGiB
	sum.Memory.TotalRequestedGiB += w.Memory.TotalRequestedGiB
	if w.Cost != nil {
		if sum.Cost == nil {
			sum.Cost = &CostSavings{}
		}
		sum.Cost.ReclaimablePerHour += w.Cost.ReclaimablePerHour
		sum.Cost.IncreasePerHour += w.Cost.IncreasePerHour
		sum.Cost.NetPerHour += w.Cost.NetPerHour
		sum.Cost.ReclaimablePerMonth += w.Cost.ReclaimablePerMonth
		sum.Cost.IncreasePerMonth += w.Cost.IncreasePerMonth
		sum.Cost.NetPerMonth += w.Cost.NetPerMonth
	}
}

func assertAmountsEqual(t *testing.T, want, got SavingsAmounts, msg string) {
	t.Helper()
	assert.InDelta(t, want.CPU.ReclaimableCores, got.CPU.ReclaimableCores, delta, msg)
	assert.InDelta(t, want.CPU.IncreaseCores, got.CPU.IncreaseCores, delta, msg)
	assert.InDelta(t, want.CPU.NetCores, got.CPU.NetCores, delta, msg)
	assert.InDelta(t, want.CPU.TotalRequestedCores, got.CPU.TotalRequestedCores, delta, msg)
	assert.InDelta(t, want.Memory.ReclaimableGiB, got.Memory.ReclaimableGiB, delta, msg)
	assert.InDelta(t, want.Memory.IncreaseGiB, got.Memory.IncreaseGiB, delta, msg)
	assert.InDelta(t, want.Memory.NetGiB, got.Memory.NetGiB, delta, msg)
	assert.InDelta(t, want.Memory.TotalRequestedGiB, got.Memory.TotalRequestedGiB, delta, msg)
	require.Equal(t, want.Cost == nil, got.Cost == nil, msg)
	if want.Cost != nil {
		assert.InDelta(t, want.Cost.ReclaimablePerHour, got.Cost.ReclaimablePerHour, delta, msg)
		assert.InDelta(t, want.Cost.IncreasePerHour, got.Cost.IncreasePerHour, delta, msg)
		assert.InDelta(t, want.Cost.NetPerHour, got.Cost.NetPerHour, delta, msg)
		assert.InDelta(t, want.Cost.ReclaimablePerMonth, got.Cost.ReclaimablePerMonth, delta, msg)
		assert.InDelta(t, want.Cost.IncreasePerMonth, got.Cost.IncreasePerMonth, delta, msg)
		assert.InDelta(t, want.Cost.NetPerMonth, got.Cost.NetPerMonth, delta, msg)
	}
}

// TestSavingsOf_AddUpToSavingsReport checks that the workload rows add
// up to the totals, byCluster and byNamespace of the savings report.
func TestSavingsOf_AddUpToSavingsReport(t *testing.T) {
	cpuPrice, memPrice := 0.04, 0.005
	pricing := SavingsPricing{CPUPricePerCoreHour: &cpuPrice, MemPricePerGiBHour: &memPrice}
	items := sumDataset()
	report := BuildSavings(items, pricing)
	type nsKey struct{ cluster, namespace string }
	var total SavingsAmounts
	clusters := map[string]*SavingsAmounts{}
	namespaces := map[nsKey]*SavingsAmounts{}
	included := 0
	for i := range items {
		w := SavingsOf(&items[i], pricing)
		if !w.Included {
			continue
		}
		included++
		key := nsKey{w.Cluster, w.WorkloadNamespace}
		if clusters[w.Cluster] == nil {
			clusters[w.Cluster] = &SavingsAmounts{}
		}
		if namespaces[key] == nil {
			namespaces[key] = &SavingsAmounts{}
		}
		addAmounts(&total, w)
		addAmounts(clusters[w.Cluster], w)
		addAmounts(namespaces[key], w)
	}
	assert.Equal(t, report.Tailorings.Included, included)
	assertAmountsEqual(t, report.Totals, total, "totals")

	require.Len(t, clusters, len(report.ByCluster))
	for _, g := range report.ByCluster {
		require.Contains(t, clusters, g.Cluster)
		assertAmountsEqual(t, g.SavingsAmounts, *clusters[g.Cluster], "cluster "+g.Cluster)
	}
	require.Len(t, namespaces, len(report.ByNamespace))
	for _, g := range report.ByNamespace {
		key := nsKey{g.Cluster, g.Namespace}
		require.Contains(t, namespaces, key)
		assertAmountsEqual(t, g.SavingsAmounts, *namespaces[key], "namespace "+g.Cluster+"/"+g.Namespace)
	}
}

// TestSavingsOf_ExtremeValuesStayEncodable checks that the largest
// accepted quantities, replica count and prices give finite row figures.
func TestSavingsOf_ExtremeValuesStayEncodable(t *testing.T) {
	item := analyzed("example-namespace", "example-app", "", replicas(math.MaxInt32),
		ctr("max", "1048576", "1Pi", "0", "0"),
		ctr("min", "0", "0", "1048576", "1Pi"),
		ctr("absurd", "1e30", "999999Ei", "1m", "1Ki"),
	)
	w := SavingsOf(&item, SavingsPricing{CPUPricePerCoreHour: ptrFloat(1e9), MemPricePerGiBHour: ptrFloat(1e9)})
	for _, v := range []float64{
		w.CPU.TotalRequestedCores, w.CPU.TotalRecommendedCores, w.CPU.ReclaimableCores,
		w.Memory.TotalRequestedGiB, w.Memory.TotalRecommendedGiB, w.Memory.ReclaimableGiB,
		w.Cost.ReclaimablePerHour, w.Cost.NetPerHour,
	} {
		assert.False(t, math.IsInf(v, 0) || math.IsNaN(v), "value %v", v)
	}
	assert.Equal(t, DirectionUnchanged, *w.Direction, "the max and min containers cancel out")
	_, err := json.Marshal(w)
	require.NoError(t, err)
}
