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
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// workloadReport parses rawQuery and builds the report for items.
func workloadReport(t *testing.T, items []autoscalingv1alpha1.Tailoring, rawQuery string) WorkloadSavingsReport {
	t.Helper()
	values, err := url.ParseQuery(rawQuery)
	require.NoError(t, err)
	prices, err := parsePricing(values)
	require.NoError(t, err)
	q, err := parseWorkloadQuery(values, prices)
	require.NoError(t, err)
	return buildWorkloadSavingsReport(items, q)
}

func rowNames(rows []WorkloadSavings) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Namespace+"/"+r.Tailoring)
	}
	return out
}

func withAutoscalers(t autoscalingv1alpha1.Tailoring, conflicts int, autoscalers ...autoscalingv1alpha1.DetectedAutoscaler) autoscalingv1alpha1.Tailoring {
	t.Status.Autoscalers = autoscalers
	if conflicts > 0 {
		t.Status.Scaling = &autoscalingv1alpha1.ScalingSummary{Reason: "example"}
		for range conflicts {
			t.Status.Scaling.Conflicts = append(t.Status.Scaling.Conflicts, autoscalingv1alpha1.ScalingConflict{
				Resource: "cpu", Autoscalers: []string{"HorizontalPodAutoscaler/example-app"}, Message: "example",
			})
		}
	}
	return t
}

func withoutKey(m map[string]interface{}, key string) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		if k != key {
			out[k] = v
		}
	}
	return out
}

func hpa(name, managedBy string) autoscalingv1alpha1.DetectedAutoscaler {
	return autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: name, ManagedBy: managedBy}
}

func scaledObject(name string) autoscalingv1alpha1.DetectedAutoscaler {
	return autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: name}
}

func vpa(name string) autoscalingv1alpha1.DetectedAutoscaler {
	return autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: name, UpdateMode: "Auto"}
}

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
		{0, 0, directionUnchanged},
		{1, 0, directionOver},
		{0, 1, directionOver},
		{1, 1, directionOver},
		{-1, 0, directionUnder},
		{0, -1, directionUnder},
		{-1, -1, directionUnder},
		{1, -1, directionMixed},
		{-1, 1, directionMixed},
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
		{name: "no last analysis", item: notAnalyzed("example-namespace", "example-app"), want: want{excluded: excludedNoAnalysis}},
		{
			name: "no replica count",
			item: analyzed("example-namespace", "example-app", "", nil, ctr("app", "1", "1Gi", "500m", "512Mi")),
			want: want{excluded: excludedNoReplicas},
		},
		{
			name: "negative replicas",
			item: analyzed("example-namespace", "example-app", "", replicas(-3), ctr("app", "1", "1Gi", "500m", "512Mi")),
			want: want{excluded: excludedNoReplicas},
		},
		{
			name: "no containers",
			item: analyzed("example-namespace", "example-app", "", replicas(2)),
			want: want{excluded: excludedNoCurrentRequest, replicas: replicas(2)},
		},
		{
			name: "no recommendation",
			item: analyzed("example-namespace", "example-app", "", replicas(2), ctr("app", "1", "1Gi", "", "")),
			want: want{excluded: excludedNoCurrentRequest, replicas: replicas(2)},
		},
		{
			name: "zero replicas: zero totals, null percentages, direction from the per-pod change",
			item: analyzed("example-namespace", "example-app", "", replicas(0), ctr("app", "1", "1Gi", "500m", "512Mi")),
			want: want{
				replicas: replicas(0), direction: directionOver,
				cpuCurPod: 1, cpuRecPod: 0.5, memCurPod: 1, memRecPod: 0.5,
			},
		},
		{
			name: "CPU recommendation only: memory keeps its current request",
			item: analyzed("example-namespace", "example-app", "", replicas(2), ctr("app", "1", "1Gi", "250m", "")),
			want: want{
				replicas: replicas(2), direction: directionOver,
				cpuCurPod: 1, cpuRecPod: 0.25, cpuCur: 2, cpuRec: 0.5, cpuNet: 1.5, cpuReclaim: 1.5, cpuPercent: ptrFloat(75),
				memCurPod: 1, memRecPod: 1, memCur: 2, memRec: 2, memPercent: ptrFloat(0),
			},
		},
		{
			name: "memory recommendation only, no CPU request at all",
			item: analyzed("example-namespace", "example-app", "", replicas(4), ctr("app", "", "1Gi", "", "1536Mi")),
			want: want{
				replicas: replicas(4), direction: directionUnder,
				memCurPod: 1, memRecPod: 1.5, memCur: 4, memRec: 6, memNet: -2, memIncreased: 2, memPercent: ptrFloat(-50),
			},
		},
		{
			name: "zero current requests: null percentages",
			item: analyzed("example-namespace", "example-app", "", replicas(2), ctr("app", "0", "0", "500m", "512Mi")),
			want: want{
				replicas: replicas(2), direction: directionUnder,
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
				replicas: replicas(2), direction: directionMixed,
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
				replicas: replicas(1), direction: directionUnchanged,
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

// TestWorkloadSavings_AddUpToSavingsReport checks that the workload rows add
// up to the totals, byCluster and byNamespace of the savings report.
func TestWorkloadSavings_AddUpToSavingsReport(t *testing.T) {
	cpuPrice, memPrice := 0.04, 0.005
	pricing := SavingsPricing{CPUPricePerCoreHour: &cpuPrice, MemPricePerGiBHour: &memPrice}
	items := sumDataset()
	report := buildSavingsReport(items, pricing)
	all := workloadReport(t, items, "limit=500&cpuPricePerCoreHour=0.04&memPricePerGiBHour=0.005")

	require.Equal(t, len(items), all.Total)
	require.Len(t, all.Workloads, len(items))
	assert.Equal(t, report.Tailorings, all.Tailorings, "same inclusion rules")
	assert.Equal(t, report.Totals, all.Totals, "same totals, computed identically")

	type nsKey struct{ cluster, namespace string }
	var total SavingsAmounts
	clusters := map[string]*SavingsAmounts{}
	namespaces := map[nsKey]*SavingsAmounts{}
	included := 0
	for _, w := range all.Workloads {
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

		if g.Cluster == "" {
			continue // an empty cluster parameter does not filter
		}
		// The filtered totals are the byCluster entry itself.
		filtered := workloadReport(t, items, "included=true&cpuPricePerCoreHour=0.04&memPricePerGiBHour=0.005&cluster="+g.Cluster)
		assert.Equal(t, g.SavingsAmounts, filtered.Totals, "cluster "+g.Cluster)
		assert.Equal(t, g.Tailorings, filtered.Total)
	}
	require.Len(t, namespaces, len(report.ByNamespace))
	for _, g := range report.ByNamespace {
		key := nsKey{g.Cluster, g.Namespace}
		require.Contains(t, namespaces, key)
		assertAmountsEqual(t, g.SavingsAmounts, *namespaces[key], "namespace "+g.Cluster+"/"+g.Namespace)
		if g.Cluster == "" {
			continue
		}
		filtered := workloadReport(t, items, "included=true&cpuPricePerCoreHour=0.04&memPricePerGiBHour=0.005&cluster="+g.Cluster+"&namespace="+g.Namespace)
		assert.Equal(t, g.SavingsAmounts, filtered.Totals, "namespace "+g.Cluster+"/"+g.Namespace)
		assert.Equal(t, g.Tailorings, filtered.Total)
	}
}

func filterDataset() []autoscalingv1alpha1.Tailoring {
	stateful := analyzed("example-namespace", "db", "example-cluster", replicas(3), ctr("db", "2", "4Gi", "1", "6Gi"))
	stateful.Spec.Target.Kind = "StatefulSet"
	daemon := analyzed("other-namespace", "agent", "other-cluster", replicas(10), ctr("agent", "100m", "128Mi", "200m", "256Mi"))
	daemon.Spec.Target.Kind = "DaemonSet"
	daemon.Spec.Target.Name = "node-agent"
	return []autoscalingv1alpha1.Tailoring{
		withAutoscalers(analyzed("example-namespace", "web", "example-cluster", replicas(4), ctr("app", "1", "1Gi", "500m", "512Mi")),
			1, hpa("web", ""), vpa("web")),
		withAutoscalers(analyzed("example-namespace", "worker", "example-cluster", replicas(2), ctr("app", "1", "1Gi", "1", "1Gi")),
			0, hpa("keda-hpa-worker", "worker"), scaledObject("worker")),
		stateful,
		daemon,
		notAnalyzed("other-namespace", "pending"),
		analyzed("other-namespace", "Example-Web-Frontend", "other-cluster", nil, ctr("app", "1", "1Gi", "500m", "512Mi")),
	}
}

func TestWorkloadSavings_Filters(t *testing.T) {
	items := filterDataset()
	tests := []struct {
		query string
		want  []string
	}{
		{query: "", want: []string{
			"other-namespace/pending", "example-namespace/db", "example-namespace/web", "example-namespace/worker",
			"other-namespace/Example-Web-Frontend", "other-namespace/agent",
		}},
		{query: "cluster=other-cluster", want: []string{"other-namespace/Example-Web-Frontend", "other-namespace/agent"}},
		{query: "cluster=example-cluster,other-cluster&namespace=other-namespace", want: []string{
			"other-namespace/Example-Web-Frontend", "other-namespace/agent",
		}},
		{query: "cluster=example-cluster&cluster=other-cluster&kind=daemonset", want: []string{"other-namespace/agent"}},
		{query: "cluster=", want: []string{
			"other-namespace/pending", "example-namespace/db", "example-namespace/web", "example-namespace/worker",
			"other-namespace/Example-Web-Frontend", "other-namespace/agent",
		}},
		{query: "cluster=unknown-cluster", want: []string{}},
		{query: "kind=StatefulSet,DaemonSet", want: []string{"example-namespace/db", "other-namespace/agent"}},
		{query: "kind=ExampleKind", want: []string{}},
		{query: "direction=over", want: []string{"example-namespace/web"}},
		{query: "direction=under", want: []string{"other-namespace/agent"}},
		{query: "direction=mixed", want: []string{"example-namespace/db"}},
		{query: "direction=unchanged", want: []string{"example-namespace/worker"}},
		{query: "direction=OVER,mixed", want: []string{"example-namespace/db", "example-namespace/web"}},
		{query: "autoscalerKind=KEDA", want: []string{"example-namespace/worker"}},
		// The KEDA-managed HPA of worker does not count as an HPA.
		{query: "autoscalerKind=hpa", want: []string{"example-namespace/web"}},
		{query: "autoscalerKind=VPA,KEDA", want: []string{"example-namespace/web", "example-namespace/worker"}},
		{query: "autoscalerKind=none", want: []string{
			"other-namespace/pending", "example-namespace/db", "other-namespace/Example-Web-Frontend", "other-namespace/agent",
		}},
		{query: "autoscalerKind=none,KEDA&cluster=example-cluster", want: []string{"example-namespace/db", "example-namespace/worker"}},
		{query: "conflicts=true", want: []string{"example-namespace/web"}},
		{query: "conflicts=false&cluster=example-cluster", want: []string{"example-namespace/db", "example-namespace/worker"}},
		{query: "included=false", want: []string{"other-namespace/pending", "other-namespace/Example-Web-Frontend"}},
		{query: "included=TRUE&namespace=other-namespace", want: []string{"other-namespace/agent"}},
		{query: "search=WEB", want: []string{"example-namespace/web", "other-namespace/Example-Web-Frontend"}},
		{query: "search=+web-front+", want: []string{"other-namespace/Example-Web-Frontend"}},
		{query: "search=", want: []string{
			"other-namespace/pending", "example-namespace/db", "example-namespace/web", "example-namespace/worker",
			"other-namespace/Example-Web-Frontend", "other-namespace/agent",
		}},
		{query: "search=%25", want: []string{}},
		{query: "search=node", want: []string{"other-namespace/agent"}},
		{query: "direction=over&included=false", want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			r := workloadReport(t, items, tt.query)
			assert.Equal(t, tt.want, rowNames(r.Workloads))
			assert.Equal(t, len(tt.want), r.Total)
			assert.Equal(t, len(tt.want), r.Tailorings.Total)
		})
	}
}

func TestWorkloadSavings_Sort(t *testing.T) {
	items := filterDataset()
	tests := []struct {
		query string
		want  []string
	}{
		{query: "sort=tailoring", want: []string{
			"other-namespace/Example-Web-Frontend", "other-namespace/agent", "example-namespace/db",
			"other-namespace/pending", "example-namespace/web", "example-namespace/worker",
		}},
		{query: "sort=tailoring&order=desc", want: []string{
			"example-namespace/worker", "example-namespace/web", "other-namespace/pending",
			"example-namespace/db", "other-namespace/agent", "other-namespace/Example-Web-Frontend",
		}},
		// web nets 2 cores, worker 0, db 3, agent -1; excluded rows (null) last in either order.
		{query: "sort=cpu.netCores&order=desc", want: []string{
			"example-namespace/db", "example-namespace/web", "example-namespace/worker", "other-namespace/agent",
			"other-namespace/pending", "other-namespace/Example-Web-Frontend",
		}},
		{query: "sort=CPU.NETCORES&order=ASC", want: []string{
			"other-namespace/agent", "example-namespace/worker", "example-namespace/web", "example-namespace/db",
			"other-namespace/pending", "other-namespace/Example-Web-Frontend",
		}},
		{query: "sort=replicas&order=desc", want: []string{
			"other-namespace/agent", "example-namespace/web", "example-namespace/db", "example-namespace/worker",
			"other-namespace/pending", "other-namespace/Example-Web-Frontend",
		}},
		// Ties (both 0 conflicts) fall back to cluster, workload namespace, namespace and name.
		{query: "sort=autoscalerConflicts&order=desc", want: []string{
			"example-namespace/web", "other-namespace/pending", "example-namespace/db", "example-namespace/worker",
			"other-namespace/Example-Web-Frontend", "other-namespace/agent",
		}},
		{query: "sort=memory.netPercent", want: []string{
			"other-namespace/agent", "example-namespace/db", "example-namespace/worker", "example-namespace/web",
			"other-namespace/pending", "other-namespace/Example-Web-Frontend",
		}},
		{query: "sort=cost.netPerHour&order=desc&cpuPricePerCoreHour=1", want: []string{
			"example-namespace/db", "example-namespace/web", "example-namespace/worker", "other-namespace/agent",
			"other-namespace/pending", "other-namespace/Example-Web-Frontend",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			assert.Equal(t, tt.want, rowNames(workloadReport(t, items, tt.query).Workloads))
		})
	}

	t.Run("null netPercent sorts last", func(t *testing.T) {
		zero := []autoscalingv1alpha1.Tailoring{
			analyzed("example-namespace", "a-zero", "", replicas(0), ctr("app", "1", "1Gi", "500m", "512Mi")),
			analyzed("example-namespace", "b-shrink", "", replicas(1), ctr("app", "1", "1Gi", "500m", "512Mi")),
			analyzed("example-namespace", "c-grow", "", replicas(1), ctr("app", "1", "1Gi", "2", "2Gi")),
		}
		for _, order := range []string{"asc", "desc"} {
			got := rowNames(workloadReport(t, zero, "sort=cpu.netPercent&order="+order).Workloads)
			assert.Equal(t, "example-namespace/a-zero", got[2], order)
		}
	})
}

func TestWorkloadSavings_Pagination(t *testing.T) {
	items := make([]autoscalingv1alpha1.Tailoring, 0, 120)
	for i := range 120 {
		// Many equal values, so the order relies on the tie-break.
		items = append(items, analyzed("example-namespace", "example-app-"+strconv.Itoa(i), "example-cluster", replicas(int32(i%3)),
			ctr("app", "1", "1Gi", "500m", "512Mi")))
	}

	full := workloadReport(t, items, "limit=500&sort=replicas&order=desc")
	require.Len(t, full.Workloads, 120)
	assert.Nil(t, full.NextOffset)

	t.Run("default limit", func(t *testing.T) {
		r := workloadReport(t, items, "")
		assert.Len(t, r.Workloads, 50)
		assert.Equal(t, 50, r.Limit)
		assert.Equal(t, 120, r.Total)
		require.NotNil(t, r.NextOffset)
		assert.Equal(t, 50, *r.NextOffset)
		assert.Equal(t, "cluster", r.Sort)
		assert.Equal(t, "asc", r.Order)
	})

	t.Run("pages concatenate to the full list", func(t *testing.T) {
		var got []WorkloadSavings
		offset := 0
		for pages := 0; pages < 10; pages++ {
			r := workloadReport(t, items, "limit=33&sort=replicas&order=desc&offset="+strconv.Itoa(offset))
			assert.Equal(t, 120, r.Total)
			assert.Equal(t, full.Totals, r.Totals, "totals cover all pages")
			got = append(got, r.Workloads...)
			if r.NextOffset == nil {
				break
			}
			offset = *r.NextOffset
		}
		assert.Equal(t, rowNames(full.Workloads), rowNames(got))
	})

	t.Run("last page", func(t *testing.T) {
		r := workloadReport(t, items, "limit=50&offset=100")
		assert.Len(t, r.Workloads, 20)
		assert.Nil(t, r.NextOffset)
	})

	t.Run("exactly at the end", func(t *testing.T) {
		r := workloadReport(t, items, "limit=60&offset=60")
		assert.Len(t, r.Workloads, 60)
		assert.Nil(t, r.NextOffset)
	})

	t.Run("beyond the end", func(t *testing.T) {
		for _, offset := range []string{"120", "121", "2147483647"} {
			r := workloadReport(t, items, "limit=500&offset="+offset)
			assert.NotNil(t, r.Workloads)
			assert.Empty(t, r.Workloads)
			assert.Equal(t, 120, r.Total)
			assert.Nil(t, r.NextOffset)
			assert.Equal(t, full.Totals, r.Totals)
		}
	})
}

func TestParseWorkloadQuery_Errors(t *testing.T) {
	tests := []struct {
		query   string
		wantErr string
	}{
		{query: "limit=0", wantErr: "invalid limit \"0\": must be an integer from 1 to 500"},
		{query: "limit=501", wantErr: "must be an integer from 1 to 500"},
		{query: "limit=-1", wantErr: "must be an integer from 1 to 500"},
		{query: "limit=ten", wantErr: "must be an integer from 1 to 500"},
		{query: "limit=1.5", wantErr: "must be an integer from 1 to 500"},
		{query: "limit=", wantErr: "must be an integer from 1 to 500"},
		{query: "limit=99999999999999999999999", wantErr: "must be an integer from 1 to 500"},
		{query: "limit=10&limit=20", wantErr: "limit must be given at most once"},
		{query: "offset=-1", wantErr: "invalid offset \"-1\": must be an integer from 0 to 2147483647"},
		{query: "offset=2147483648", wantErr: "must be an integer from 0 to 2147483647"},
		{query: "offset=abc", wantErr: "must be an integer from 0"},
		{query: "offset=", wantErr: "must be an integer from 0"},
		{query: "sort=bogus", wantErr: "invalid sort \"bogus\": must be one of cluster, namespace, tailoring"},
		{query: "sort=", wantErr: "invalid sort \"\""},
		{query: "sort=cpu", wantErr: "invalid sort \"cpu\""},
		{query: "sort=cpu.netCores,replicas", wantErr: "invalid sort"},
		{query: "sort=name&sort=replicas", wantErr: "sort must be given at most once"},
		{query: "sort=cost.netPerHour", wantErr: "sort cost.netPerHour needs cpuPricePerCoreHour or memPricePerGiBHour"},
		{query: "sort=cost.netPerMonth", wantErr: "needs cpuPricePerCoreHour or memPricePerGiBHour, or pricingProvider"},
		{query: "order=up", wantErr: "invalid order \"up\": must be asc or desc"},
		{query: "order=", wantErr: "invalid order \"\""},
		{query: "direction=sideways", wantErr: "invalid direction \"sideways\": must be one of over, under, unchanged, mixed"},
		{query: "direction=over,sideways", wantErr: "invalid direction \"sideways\""},
		{query: "autoscalerKind=HorizontalPodAutoscaler", wantErr: "invalid autoscalerKind \"HorizontalPodAutoscaler\": must be one of HPA, KEDA, VPA, none"},
		{query: "conflicts=yes", wantErr: "invalid conflicts \"yes\": must be true or false"},
		{query: "conflicts=", wantErr: "invalid conflicts \"\""},
		{query: "conflicts=1", wantErr: "must be true or false"},
		{query: "included=maybe", wantErr: "invalid included \"maybe\": must be true or false"},
		{query: "included=true&included=false", wantErr: "included must be given at most once"},
		{query: "namespace=Example_Namespace", wantErr: "invalid namespace \"Example_Namespace\": must be a Kubernetes namespace name"},
		{query: "namespace=" + strings.Repeat("a", 64), wantErr: "invalid namespace"},
		{query: "namespace=../etc", wantErr: "invalid namespace"},
		{query: "kind=Deploy+ment", wantErr: "invalid kind \"Deploy ment\": must be a Kubernetes kind"},
		{query: "kind=1Deployment", wantErr: "invalid kind"},
		{query: "kind=%3Cscript%3E", wantErr: "invalid kind \"<script>\""},
		{query: "search=" + strings.Repeat("x", 254), wantErr: "invalid search: must be at most 253 characters"},
		{query: "search=a&search=b", wantErr: "search must be given at most once"},
		{query: "cpuPricePerCoreHour=-1", wantErr: "invalid cpuPricePerCoreHour"},
		{query: "memPricePerGiBHour=Inf", wantErr: "invalid memPricePerGiBHour"},
		{query: "pricingProvider=example", wantErr: "unknown pricing provider \"example\": must be one of aws, azure, gcp"},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			values, err := url.ParseQuery(tt.query)
			require.NoError(t, err)
			prices, err := parsePricing(values)
			if err == nil {
				_, err = parseWorkloadQuery(values, prices)
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestParseWorkloadQuery_Valid(t *testing.T) {
	for _, query := range []string{
		"",
		"limit=1", "limit=500", "offset=0", "offset=2147483647",
		"sort=cluster", "sort=workloadNamespace", "sort=memory.totalRecommendedGiB", "sort=Replicas&order=Desc",
		"sort=cost.reclaimablePerHour&memPricePerGiBHour=0", "sort=cost.netPerMonth&pricingProvider=aws",
		"direction=", "direction=,", "direction=over,,under", "autoscalerKind=none", "autoscalerKind=keda,vpa",
		"kind=Deployment", "kind=ExampleKind", "namespace=example-namespace,another-namespace",
		"cluster=example-cluster", "cluster=Example Cluster/1",
		"conflicts=false", "included=False",
		"search=" + strings.Repeat("x", 253), "search=%00%FF",
		"unknown=parameter&api_key=example",
	} {
		t.Run(query, func(t *testing.T) {
			values, err := url.ParseQuery(query)
			require.NoError(t, err)
			prices, err := parsePricing(values)
			require.NoError(t, err)
			_, err = parseWorkloadQuery(values, prices)
			assert.NoError(t, err)
		})
	}
}

func TestGetWorkloadSavings_StatusCodes(t *testing.T) {
	items := filterDataset()
	objs := make([]client.Object, 0, len(items))
	for i := range items {
		objs = append(objs, &items[i])
	}
	tests := []struct {
		name   string
		method string
		target string
		client client.Client
		want   int
	}{
		{name: "default", target: "/api/v1/analytics/savings/workloads", want: http.StatusOK},
		{name: "all parameters", target: "/api/v1/analytics/savings/workloads?cluster=example-cluster&namespace=example-namespace" +
			"&kind=Deployment&direction=over&autoscalerKind=HPA&conflicts=true&included=true&search=web&sort=cpu.netCores&order=desc" +
			"&limit=10&offset=0&cpuPricePerCoreHour=0.03&memPricePerGiBHour=0.004", want: http.StatusOK},
		{name: "empty result", target: "/api/v1/analytics/savings/workloads?search=nothing-matches", want: http.StatusOK},
		{name: "beyond the end", target: "/api/v1/analytics/savings/workloads?offset=1000", want: http.StatusOK},
		{name: "invalid limit", target: "/api/v1/analytics/savings/workloads?limit=100000", want: http.StatusBadRequest},
		{name: "invalid sort", target: "/api/v1/analytics/savings/workloads?sort=cpu.bogus", want: http.StatusBadRequest},
		{name: "invalid direction", target: "/api/v1/analytics/savings/workloads?direction=down", want: http.StatusBadRequest},
		{name: "invalid price", target: "/api/v1/analytics/savings/workloads?cpuPricePerCoreHour=NaN", want: http.StatusBadRequest},
		{name: "malformed escape", target: "/api/v1/analytics/savings/workloads?limit=%zz", want: http.StatusBadRequest},
		{name: "semicolon separator", target: "/api/v1/analytics/savings/workloads?limit=10;offset=5", want: http.StatusBadRequest},
		{name: "POST", method: http.MethodPost, target: "/api/v1/analytics/savings/workloads", want: http.StatusMethodNotAllowed},
		{name: "list error", target: "/api/v1/analytics/savings/workloads", client: failingListClient(), want: http.StatusInternalServerError},
		{name: "invalid parameters are rejected before listing", target: "/api/v1/analytics/savings/workloads?limit=0",
			client: failingListClient(), want: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.client
			if c == nil {
				c = newFakeClient(objs...)
			}
			mux := http.NewServeMux()
			NewHandler(c).RegisterRoutes(mux)
			method := tt.method
			if method == "" {
				method = http.MethodGet
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(method, tt.target, nil))

			assert.Equal(t, tt.want, rec.Code, rec.Body.String())
			var resp Response
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp), "always a JSON envelope")
			assert.Equal(t, tt.want == http.StatusOK, resp.Success)
			if tt.want != http.StatusOK {
				assert.NotEmpty(t, resp.Error)
			}
		})
	}
}

// TestGetWorkloadSavings_GarbageParameters sends odd parameter values and
// checks that the endpoint answers 200 or 400, always with a JSON envelope.
func TestGetWorkloadSavings_GarbageParameters(t *testing.T) {
	items := filterDataset()
	objs := make([]client.Object, 0, len(items))
	for i := range items {
		objs = append(objs, &items[i])
	}
	mux := http.NewServeMux()
	NewHandler(newFakeClient(objs...)).RegisterRoutes(mux)
	garbage := []string{"", "%20", "+", ",", "%", "%zz", ";", ",,,", "%00", "%FF%FE", "-0", "+1", "0x10", "1e3", "NaN", "Inf", "null", "true", "[]", "{}",
		"%27%3B--", "%3Cscript%3E", strings.Repeat("a", 5000), "cpu.netCores%00", "..", "9223372036854775808"}
	params := []string{"cluster", "namespace", "kind", "direction", "autoscalerKind", "conflicts", "included", "search",
		"sort", "order", "limit", "offset", "cpuPricePerCoreHour", "memPricePerGiBHour",
		"pricingProvider", "pricingRegion", "pricingProvider=gcp&pricingRegion"}
	for _, p := range params {
		for _, v := range garbage {
			target := "/api/v1/analytics/savings/workloads?" + p + "=" + v
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
			if rec.Code != http.StatusOK && rec.Code != http.StatusBadRequest {
				t.Errorf("%s=%.40q: status %d", p, v, rec.Code)
				continue
			}
			var resp Response
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Errorf("%s=%.40q: %v", p, v, err)
			}
		}
	}
}

func TestGetWorkloadSavings_Response(t *testing.T) {
	t.Run("one row", func(t *testing.T) {
		tl := withAutoscalers(analyzed("example-namespace", "example-app", "example-cluster", replicas(3),
			ctr("app", "1", "1Gi", "500m", "512Mi")), 1, hpa("example-app", ""), vpa("example-app"))
		pending := notAnalyzed("example-namespace", "pending")
		rec := httptest.NewRecorder()
		NewHandler(newFakeClient(&tl, &pending)).GetWorkloadSavings(rec, httptest.NewRequest(http.MethodGet,
			"/api/v1/analytics/savings/workloads?cpuPricePerCoreHour=0.04&memPricePerGiBHour=0.005&sort=tailoring", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp struct {
			Data struct {
				Workloads  []map[string]interface{} `json:"workloads"`
				Total      int                      `json:"total"`
				NextOffset *int                     `json:"nextOffset"`
				Tailorings SavingsCounts            `json:"tailorings"`
				Totals     SavingsAmounts           `json:"totals"`
			} `json:"data"`
		}
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.Len(t, resp.Data.Workloads, 2)
		assert.Equal(t, 2, resp.Data.Total)
		assert.Nil(t, resp.Data.NextOffset)
		assert.Equal(t, SavingsCounts{Total: 2, Included: 1, SkippedNoAnalysis: 1}, resp.Data.Tailorings)
		assert.InDelta(t, 1.5, resp.Data.Totals.CPU.NetCores, delta)
		assert.Equal(t, map[string]interface{}{
			"cluster":           "example-cluster",
			"namespace":         "example-namespace",
			"tailoring":         "example-app",
			"workloadKind":      "Deployment",
			"workloadName":      "example-app",
			"workloadNamespace": "example-namespace",
			"included":          true,
			"excludedReason":    nil,
			"replicas":          3.0,
			"direction":         "over",
			"cpu": map[string]interface{}{
				"currentPerPodCores": 1.0, "recommendedPerPodCores": 0.5,
				"totalRequestedCores": 3.0, "totalRecommendedCores": 1.5,
				"reclaimableCores": 1.5, "increaseCores": 0.0, "netCores": 1.5, "netPercent": 50.0,
			},
			"memory": map[string]interface{}{
				"currentPerPodGiB": 1.0, "recommendedPerPodGiB": 0.5,
				"totalRequestedGiB": 3.0, "totalRecommendedGiB": 1.5,
				"reclaimableGiB": 1.5, "increaseGiB": 0.0, "netGiB": 1.5, "netPercent": 50.0,
			},
			"autoscalerKinds":     []interface{}{"HPA", "VPA"},
			"autoscalerConflicts": 1.0,
		}, withoutKey(resp.Data.Workloads[0], "cost"))
		costs, ok := resp.Data.Workloads[0]["cost"].(map[string]interface{})
		require.True(t, ok)
		assert.InDelta(t, 0.0675, costs["reclaimablePerHour"], delta)
		assert.InDelta(t, 0.0, costs["increasePerHour"], delta)
		assert.InDelta(t, 0.0675, costs["netPerHour"], delta)
		assert.Equal(t, map[string]interface{}{
			"cluster":             "",
			"namespace":           "example-namespace",
			"tailoring":           "pending",
			"workloadKind":        "Deployment",
			"workloadName":        "pending",
			"workloadNamespace":   "example-namespace",
			"included":            false,
			"excludedReason":      "noAnalysis",
			"replicas":            nil,
			"direction":           nil,
			"cpu":                 nil,
			"memory":              nil,
			"autoscalerKinds":     []interface{}{},
			"autoscalerConflicts": 0.0,
		}, resp.Data.Workloads[1])
	})

	t.Run("zero tailorings", func(t *testing.T) {
		rec := httptest.NewRecorder()
		NewHandler(newFakeClient()).GetWorkloadSavings(rec, httptest.NewRequest(http.MethodGet, "/api/v1/analytics/savings/workloads", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		body := rec.Body.String()
		assert.Contains(t, body, `"workloads":[],"total":0,"offset":0,"limit":50,"nextOffset":null,"sort":"cluster","order":"asc"`)
		assert.Contains(t, body, `"tailorings":{"total":0,"included":0,"skippedNoAnalysis":0,"skippedTargetNotFound":0,"skippedNoReplicas":0,"skippedNoCurrentRequest":0}`)
		assert.Contains(t, body, `"netPercent":null`)
		assert.NotContains(t, body, `"pricing"`)
	})
}

// TestWorkloadSavings_ExtremeValuesStayEncodable checks that the largest
// accepted quantities, replica count and prices give finite row figures.
func TestWorkloadSavings_ExtremeValuesStayEncodable(t *testing.T) {
	items := make([]autoscalingv1alpha1.Tailoring, 0, 50)
	for i := range 50 {
		items = append(items, analyzed("example-namespace", "example-app-"+strconv.Itoa(i), "", replicas(math.MaxInt32),
			ctr("max", "1048576", "1Pi", "0", "0"),
			ctr("min", "0", "0", "1048576", "1Pi"),
			ctr("absurd", "1e30", "999999Ei", "1m", "1Ki"),
		))
	}
	r := workloadReport(t, items, "limit=500&cpuPricePerCoreHour=1e9&memPricePerGiBHour=1e9&sort=cost.netPerHour")
	for _, w := range r.Workloads {
		for _, v := range []float64{
			w.CPU.TotalRequestedCores, w.CPU.TotalRecommendedCores, w.CPU.ReclaimableCores,
			w.Memory.TotalRequestedGiB, w.Memory.TotalRecommendedGiB, w.Memory.ReclaimableGiB,
			w.Cost.ReclaimablePerHour, w.Cost.NetPerHour,
		} {
			assert.False(t, math.IsInf(v, 0) || math.IsNaN(v), "value %v", v)
		}
		assert.Equal(t, directionUnchanged, *w.Direction, "the max and min containers cancel out")
	}
	_, err := json.Marshal(r)
	require.NoError(t, err)
}
