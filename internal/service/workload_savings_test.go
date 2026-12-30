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
