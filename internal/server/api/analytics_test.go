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
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/pricing"
)

const delta = 1e-9

func quantity(s string) *resource.Quantity {
	if s == "" {
		return nil
	}
	q := resource.MustParse(s)
	return &q
}

// requests builds requests from CPU and memory strings; "" leaves a value
// unset, and two empty strings leave the requests unset.
func requests(cpu, memory string) autoscalingv1alpha1.ResourceRequirements {
	if cpu == "" && memory == "" {
		return autoscalingv1alpha1.ResourceRequirements{}
	}
	return autoscalingv1alpha1.ResourceRequirements{
		Requests: &autoscalingv1alpha1.ResourceValues{CPU: quantity(cpu), Memory: quantity(memory)},
	}
}

func ctr(name, curCPU, curMem, recCPU, recMem string) autoscalingv1alpha1.ContainerRecommendation {
	return autoscalingv1alpha1.ContainerRecommendation{
		Name:        name,
		Current:     requests(curCPU, curMem),
		Recommended: requests(recCPU, recMem),
	}
}

func replicas(n int32) *int32 { return &n }

// analyzed returns a Tailoring of Deployment name in namespace with a last
// analysis.
func analyzed(namespace, name, cluster string, reps *int32, containers ...autoscalingv1alpha1.ContainerRecommendation) autoscalingv1alpha1.Tailoring {
	return autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: autoscalingv1alpha1.TailoringSpec{
			Target: autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: name, Cluster: cluster},
		},
		Status: autoscalingv1alpha1.TailoringStatus{
			LastAnalysis: &autoscalingv1alpha1.AnalysisResult{Replicas: reps, Containers: containers},
		},
	}
}

func notAnalyzed(namespace, name string) autoscalingv1alpha1.Tailoring {
	t := analyzed(namespace, name, "", nil)
	t.Status.LastAnalysis = nil
	return t
}

func TestBuildSavingsReport_Totals(t *testing.T) {
	type want struct {
		cpuReclaim, cpuIncrease, memReclaim, memIncrease float64
		counts                                           SavingsCounts
	}
	tests := []struct {
		name  string
		items []autoscalingv1alpha1.Tailoring
		want  want
	}{
		{
			name: "zero tailorings",
			want: want{},
		},
		{
			name:  "no last analysis",
			items: []autoscalingv1alpha1.Tailoring{notAnalyzed("example-namespace", "my-app")},
			want:  want{counts: SavingsCounts{Total: 1, SkippedNoAnalysis: 1}},
		},
		{
			name: "replicas unset is skipped",
			items: []autoscalingv1alpha1.Tailoring{
				analyzed("example-namespace", "my-app", "", nil, ctr("app", "1", "1Gi", "500m", "512Mi")),
			},
			want: want{counts: SavingsCounts{Total: 1, SkippedNoReplicas: 1}},
		},
		{
			name: "replicas 0 is included with no savings",
			items: []autoscalingv1alpha1.Tailoring{
				analyzed("example-namespace", "my-app", "", replicas(0), ctr("app", "1", "1Gi", "500m", "512Mi")),
			},
			want: want{counts: SavingsCounts{Total: 1, Included: 1}},
		},
		{
			name: "negative replicas are treated as unset",
			items: []autoscalingv1alpha1.Tailoring{
				analyzed("example-namespace", "my-app", "", replicas(-1), ctr("app", "1", "1Gi", "500m", "512Mi")),
			},
			want: want{counts: SavingsCounts{Total: 1, SkippedNoReplicas: 1}},
		},
		{
			name: "missing current CPU request only drops CPU",
			items: []autoscalingv1alpha1.Tailoring{
				analyzed("example-namespace", "my-app", "", replicas(2), ctr("app", "", "1Gi", "500m", "512Mi")),
			},
			want: want{memReclaim: 1, counts: SavingsCounts{Total: 1, Included: 1}},
		},
		{
			name: "no current requests at all",
			items: []autoscalingv1alpha1.Tailoring{
				analyzed("example-namespace", "my-app", "", replicas(2), ctr("app", "", "", "500m", "512Mi")),
			},
			want: want{counts: SavingsCounts{Total: 1, SkippedNoCurrentRequest: 1}},
		},
		{
			name: "missing recommended request is not a saving",
			items: []autoscalingv1alpha1.Tailoring{
				analyzed("example-namespace", "my-app", "", replicas(2), ctr("app", "1", "1Gi", "", "")),
			},
			want: want{counts: SavingsCounts{Total: 1, SkippedNoCurrentRequest: 1}},
		},
		{
			name: "no containers",
			items: []autoscalingv1alpha1.Tailoring{
				analyzed("example-namespace", "my-app", "", replicas(2)),
			},
			want: want{counts: SavingsCounts{Total: 1, SkippedNoCurrentRequest: 1}},
		},
		{
			name: "recommended above current is an increase, not reclaimable",
			items: []autoscalingv1alpha1.Tailoring{
				analyzed("example-namespace", "my-app", "", replicas(3), ctr("app", "100m", "256Mi", "300m", "1Gi")),
			},
			want: want{cpuIncrease: 0.6, memIncrease: 2.25, counts: SavingsCounts{Total: 1, Included: 1}},
		},
		{
			name: "mixed units",
			items: []autoscalingv1alpha1.Tailoring{
				analyzed("example-namespace", "my-app", "", replicas(1),
					ctr("cores-vs-milli", "1.5", "2Gi", "500m", "1048576Ki"),
					ctr("milli-vs-cores", "2000m", "1536Mi", "1.5", "0.5Gi"),
					ctr("plain-bytes", "250m", "1073741824", "250m", "512Mi"),
				),
			},
			want: want{cpuReclaim: 1.5, memReclaim: 2.5, counts: SavingsCounts{Total: 1, Included: 1}},
		},
		{
			name: "multiple containers with opposite changes are not netted",
			items: []autoscalingv1alpha1.Tailoring{
				analyzed("example-namespace", "my-app", "", replicas(2),
					ctr("app", "1", "1Gi", "250m", "768Mi"),
					ctr("sidecar", "100m", "64Mi", "200m", "128Mi"),
				),
			},
			want: want{cpuReclaim: 1.5, cpuIncrease: 0.2, memReclaim: 0.5, memIncrease: 0.125, counts: SavingsCounts{Total: 1, Included: 1}},
		},
		{
			name: "invalid quantities are ignored",
			items: []autoscalingv1alpha1.Tailoring{
				analyzed("example-namespace", "my-app", "", replicas(1),
					ctr("negative", "-1", "-1Gi", "100m", "128Mi"),
					ctr("huge", "1e30", "1e30", "100m", "128Mi"),
					ctr("valid", "200m", "256Mi", "100m", "128Mi"),
				),
			},
			want: want{cpuReclaim: 0.1, memReclaim: 0.125, counts: SavingsCounts{Total: 1, Included: 1}},
		},
		{
			name: "mixed tailorings",
			items: []autoscalingv1alpha1.Tailoring{
				notAnalyzed("example-namespace", "pending"),
				analyzed("example-namespace", "no-replicas", "", nil, ctr("app", "1", "1Gi", "500m", "512Mi")),
				analyzed("example-namespace", "no-requests", "", replicas(1), ctr("app", "", "", "500m", "512Mi")),
				analyzed("example-namespace", "my-app", "", replicas(4), ctr("app", "1", "1Gi", "500m", "512Mi")),
			},
			want: want{cpuReclaim: 2, memReclaim: 2, counts: SavingsCounts{
				Total: 4, Included: 1, SkippedNoAnalysis: 1, SkippedNoReplicas: 1, SkippedNoCurrentRequest: 1,
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := buildSavingsReport(tt.items, SavingsPricing{})
			assert.Equal(t, tt.want.counts, r.Tailorings)
			assert.InDelta(t, tt.want.cpuReclaim, r.Totals.CPU.ReclaimableCores, delta)
			assert.InDelta(t, tt.want.cpuIncrease, r.Totals.CPU.IncreaseCores, delta)
			assert.InDelta(t, tt.want.cpuReclaim-tt.want.cpuIncrease, r.Totals.CPU.NetCores, delta)
			assert.InDelta(t, tt.want.memReclaim, r.Totals.Memory.ReclaimableGiB, delta)
			assert.InDelta(t, tt.want.memIncrease, r.Totals.Memory.IncreaseGiB, delta)
			assert.InDelta(t, tt.want.memReclaim-tt.want.memIncrease, r.Totals.Memory.NetGiB, delta)
			assert.Nil(t, r.Totals.Cost, "no cost without a price")
			assert.Nil(t, r.Pricing)
			assert.NotNil(t, r.ByCluster)
			assert.NotNil(t, r.ByNamespace)
			assert.Len(t, r.ByCluster, min(r.Tailorings.Included, 1))
		})
	}
}

// Savings count what write-back changes: sidecars only on request, and init
// containers that end never.
func TestEvaluateSavings_InitContainers(t *testing.T) {
	sidecar, setup := ctr("proxy", "1", "1Gi", "500m", "1Gi"), ctr("setup", "2", "1Gi", "1", "1Gi")
	sidecar.Role, setup.Role = autoscalingv1alpha1.ContainerRoleSidecar, autoscalingv1alpha1.ContainerRoleInit
	tl := analyzed("apps", "web", "", replicas(2), ctr("app", "1", "1Gi", "800m", "1Gi"), sidecar, setup)

	ts, reason := evaluateSavings(&tl)
	require.Empty(t, reason)
	assert.Len(t, ts.containers, 1)
	assert.InDelta(t, 2000, ts.requestedMilli, 0.1)

	tl.Spec.WriteBack.IncludeInitContainers = true
	ts, _ = evaluateSavings(&tl)
	assert.Len(t, ts.containers, 2)
	assert.InDelta(t, 4000, ts.requestedMilli, 0.1)
}

func TestBuildSavingsReport_RequestedTotals(t *testing.T) {
	type want struct {
		cpuTotal, memTotal     float64
		cpuPercent, memPercent *float64
	}
	tests := []struct {
		name  string
		items []autoscalingv1alpha1.Tailoring
		want  want
	}{
		{name: "zero tailorings: no percentage"},
		{
			name:  "replicas 0: zero total, no percentage",
			items: []autoscalingv1alpha1.Tailoring{analyzed("example-namespace", "my-app", "", replicas(0), ctr("app", "1", "1Gi", "500m", "512Mi"))},
		},
		{
			name: "containers without a recommendation count in the total",
			items: []autoscalingv1alpha1.Tailoring{analyzed("example-namespace", "my-app", "", replicas(2),
				ctr("app", "1", "1Gi", "500m", "512Mi"),
				ctr("sidecar", "500m", "1Gi", "", ""),
			)},
			want: want{cpuTotal: 3, memTotal: 4, cpuPercent: ptrFloat(100.0 / 3), memPercent: ptrFloat(25)},
		},
		{
			name:  "missing current CPU requests: no CPU percentage",
			items: []autoscalingv1alpha1.Tailoring{analyzed("example-namespace", "my-app", "", replicas(2), ctr("app", "", "1Gi", "500m", "512Mi"))},
			want:  want{memTotal: 2, memPercent: ptrFloat(50)},
		},
		{
			name:  "zero current requests: no percentage",
			items: []autoscalingv1alpha1.Tailoring{analyzed("example-namespace", "my-app", "", replicas(2), ctr("app", "0", "0", "500m", "512Mi"))},
		},
		{
			name:  "an increase is a negative percentage",
			items: []autoscalingv1alpha1.Tailoring{analyzed("example-namespace", "my-app", "", replicas(3), ctr("app", "100m", "256Mi", "300m", "1Gi"))},
			want:  want{cpuTotal: 0.3, memTotal: 0.75, cpuPercent: ptrFloat(-200), memPercent: ptrFloat(-300)},
		},
		{
			name: "invalid quantities are left out of the total",
			items: []autoscalingv1alpha1.Tailoring{analyzed("example-namespace", "my-app", "", replicas(1),
				ctr("negative", "-1", "-1Gi", "100m", "128Mi"),
				ctr("huge", "1e30", "1e30", "100m", "128Mi"),
				ctr("valid", "200m", "256Mi", "100m", "128Mi"),
			)},
			want: want{cpuTotal: 0.2, memTotal: 0.25, cpuPercent: ptrFloat(50), memPercent: ptrFloat(50)},
		},
		{
			name: "skipped tailorings are left out of the total",
			items: []autoscalingv1alpha1.Tailoring{
				notAnalyzed("example-namespace", "pending"),
				analyzed("example-namespace", "no-replicas", "", nil, ctr("app", "1", "1Gi", "500m", "512Mi")),
				analyzed("example-namespace", "no-recommendation", "", replicas(5), ctr("app", "1", "1Gi", "", "")),
				analyzed("example-namespace", "my-app", "", replicas(4), ctr("app", "1", "1Gi", "500m", "512Mi")),
			},
			want: want{cpuTotal: 4, memTotal: 4, cpuPercent: ptrFloat(50), memPercent: ptrFloat(50)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := buildSavingsReport(tt.items, SavingsPricing{})
			assert.InDelta(t, tt.want.cpuTotal, r.Totals.CPU.TotalRequestedCores, delta)
			assert.InDelta(t, tt.want.memTotal, r.Totals.Memory.TotalRequestedGiB, delta)
			for _, p := range []struct {
				name      string
				want, got *float64
			}{{"cpu", tt.want.cpuPercent, r.Totals.CPU.NetPercent}, {"memory", tt.want.memPercent, r.Totals.Memory.NetPercent}} {
				if p.want == nil {
					assert.Nil(t, p.got, p.name)
					continue
				}
				require.NotNil(t, p.got, p.name)
				assert.InDelta(t, *p.want, *p.got, delta, p.name)
			}
			_, err := json.Marshal(r)
			require.NoError(t, err)
		})
	}
}

func TestBuildSavingsReport_Groups(t *testing.T) {
	overridden := analyzed("example-namespace", "other-app", "example-cluster", replicas(1), ctr("app", "1", "1Gi", "500m", "512Mi"))
	overridden.Spec.Target.Namespace = "workload-namespace"
	items := []autoscalingv1alpha1.Tailoring{
		analyzed("example-namespace", "no-cluster", "", replicas(1), ctr("app", "1", "1Gi", "500m", "512Mi")),
		analyzed("example-namespace", "my-app", "example-cluster", replicas(2), ctr("app", "1", "1Gi", "500m", "512Mi")),
		analyzed("another-namespace", "my-app", "example-cluster", replicas(1), ctr("app", "100m", "128Mi", "200m", "256Mi")),
		overridden,
		notAnalyzed("example-namespace", "pending"),
	}

	r := buildSavingsReport(items, SavingsPricing{})

	type group struct {
		cluster, namespace string
		tailorings         int
		cpuReclaim, cpuInc float64
	}
	got := func(gs []SavingsGroup) []group {
		out := make([]group, 0, len(gs))
		for _, g := range gs {
			out = append(out, group{g.Cluster, g.Namespace, g.Tailorings, g.CPU.ReclaimableCores, g.CPU.IncreaseCores})
		}
		return out
	}
	assert.Equal(t, []group{
		{cluster: "", tailorings: 1, cpuReclaim: 0.5},
		{cluster: "example-cluster", tailorings: 3, cpuReclaim: 1.5, cpuInc: 0.1},
	}, got(r.ByCluster))
	assert.Equal(t, []group{
		{cluster: "", namespace: "example-namespace", tailorings: 1, cpuReclaim: 0.5},
		{cluster: "example-cluster", namespace: "another-namespace", tailorings: 1, cpuInc: 0.1},
		{cluster: "example-cluster", namespace: "example-namespace", tailorings: 1, cpuReclaim: 1},
		{cluster: "example-cluster", namespace: "workload-namespace", tailorings: 1, cpuReclaim: 0.5},
	}, got(r.ByNamespace), "grouped by the workload namespace")
	assert.Equal(t, SavingsCounts{Total: 5, Included: 4, SkippedNoAnalysis: 1}, r.Tailorings)

	// example-cluster requests 2 + 0.1 + 1 cores and nets 1.5 - 0.1.
	assert.InDelta(t, 3.1, r.ByCluster[1].CPU.TotalRequestedCores, delta)
	require.NotNil(t, r.ByCluster[1].CPU.NetPercent)
	assert.InDelta(t, 1.4/3.1*100, *r.ByCluster[1].CPU.NetPercent, delta)
	assert.InDelta(t, 0.1, r.ByNamespace[1].CPU.TotalRequestedCores, delta)
	assert.InDelta(t, -100, *r.ByNamespace[1].CPU.NetPercent, delta)
	assert.InDelta(t, 4.1, r.Totals.CPU.TotalRequestedCores, delta)
}

func TestBuildSavingsReport_Pricing(t *testing.T) {
	cpuPrice, memPrice := 0.04, 0.005
	items := []autoscalingv1alpha1.Tailoring{
		analyzed("example-namespace", "my-app", "example-cluster", replicas(2),
			ctr("app", "1500m", "3Gi", "500m", "1Gi"),
			ctr("sidecar", "100m", "128Mi", "600m", "128Mi"),
		),
	}
	tests := []struct {
		name                         string
		pricing                      SavingsPricing
		reclaim, increase, netPerHrs float64
	}{
		// 2 cores and 4 GiB reclaimable, 1 core increase.
		{name: "both prices", pricing: SavingsPricing{CPUPricePerCoreHour: &cpuPrice, MemPricePerGiBHour: &memPrice},
			reclaim: 0.1, increase: 0.04, netPerHrs: 0.06},
		{name: "cpu price only", pricing: SavingsPricing{CPUPricePerCoreHour: &cpuPrice}, reclaim: 0.08, increase: 0.04, netPerHrs: 0.04},
		{name: "memory price only", pricing: SavingsPricing{MemPricePerGiBHour: &memPrice}, reclaim: 0.02, netPerHrs: 0.02},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := buildSavingsReport(items, tt.pricing)
			require.NotNil(t, r.Pricing)
			assert.Equal(t, tt.pricing, *r.Pricing)
			for _, a := range []SavingsAmounts{r.Totals, r.ByCluster[0].SavingsAmounts, r.ByNamespace[0].SavingsAmounts} {
				require.NotNil(t, a.Cost)
				assert.InDelta(t, tt.reclaim, a.Cost.ReclaimablePerHour, delta)
				assert.InDelta(t, tt.increase, a.Cost.IncreasePerHour, delta)
				assert.InDelta(t, tt.netPerHrs, a.Cost.NetPerHour, delta)
			}
		})
	}
}

// TestBuildSavingsReport_ExtremeValuesStayEncodable checks that the largest
// accepted quantities, replica count and prices still give finite figures:
// an infinite value would make the JSON response fail after the 200 status.
func TestBuildSavingsReport_ExtremeValuesStayEncodable(t *testing.T) {
	price := float64(pricing.MaxPrice)
	items := make([]autoscalingv1alpha1.Tailoring, 0, 100)
	for i := range 100 {
		items = append(items, analyzed("example-namespace", "my-app-"+strconv.Itoa(i), "", replicas(math.MaxInt32),
			ctr("max", "1048576", "1Pi", "0", "0"),
			ctr("min", "0", "0", "1048576", "1Pi"),
			ctr("absurd", "1e30", "999999Ei", "1m", "1Ki"),
		))
	}

	r := buildSavingsReport(items, SavingsPricing{CPUPricePerCoreHour: &price, MemPricePerGiBHour: &price})

	require.NotNil(t, r.Totals.Cost)
	for _, v := range []float64{
		r.Totals.CPU.ReclaimableCores, r.Totals.CPU.IncreaseCores, r.Totals.Memory.ReclaimableGiB, r.Totals.Memory.IncreaseGiB,
		r.Totals.Cost.ReclaimablePerHour, r.Totals.Cost.IncreasePerHour, r.Totals.Cost.NetPerHour,
	} {
		assert.False(t, math.IsInf(v, 0) || math.IsNaN(v), "value %v", v)
	}
	assert.InDelta(t, 0, r.Totals.CPU.NetCores, delta, "the max and min containers cancel out in the net figure")
	_, err := json.Marshal(r)
	require.NoError(t, err)
}

func TestBuildTopGainsReport(t *testing.T) {
	items := []autoscalingv1alpha1.Tailoring{
		analyzed("example-namespace", "b-app", "example-cluster", replicas(2),
			ctr("app", "1", "1Gi", "500m", "512Mi"),          // +1 core, +1 GiB
			ctr("sidecar", "100m", "", "200m", "64Mi"),       // CPU increase, no memory current
			ctr("unchanged", "100m", "64Mi", "100m", "64Mi"), // nothing to reclaim
		),
		analyzed("example-namespace", "a-app", "example-cluster", replicas(1),
			ctr("app", "1500m", "4Gi", "500m", "1Gi"), // +1 core (tie with b-app/app), +3 GiB
		),
		analyzed("other-namespace", "c-app", "", replicas(5),
			ctr("app", "400m", "256Mi", "100m", "512Mi"), // +1.5 cores, memory increase
		),
		analyzed("other-namespace", "no-replicas", "", nil, ctr("app", "8", "8Gi", "1", "1Gi")),
		notAnalyzed("other-namespace", "pending"),
	}

	t.Run("ranking", func(t *testing.T) {
		r := buildTopGainsReport(items, 20)
		assert.Equal(t, 20, r.Limit)
		assert.Equal(t, SavingsCounts{Total: 5, Included: 3, SkippedNoAnalysis: 1, SkippedNoReplicas: 1}, r.Tailorings)

		names := func(gs []ContainerGain) []string {
			out := make([]string, 0, len(gs))
			for _, g := range gs {
				out = append(out, g.Namespace+"/"+g.Tailoring+"/"+g.Container)
			}
			return out
		}
		assert.Equal(t, []string{
			"other-namespace/c-app/app",
			"example-namespace/a-app/app",
			"example-namespace/b-app/app",
		}, names(r.ByCPU), "largest first, ties by namespace, Tailoring and container; increases left out")
		assert.Equal(t, []string{
			"example-namespace/a-app/app",
			"example-namespace/b-app/app",
		}, names(r.ByMemory))

		top := r.ByCPU[0]
		assert.Equal(t, "", top.Cluster)
		assert.Equal(t, "Deployment", top.WorkloadKind)
		assert.Equal(t, "c-app", top.WorkloadName)
		assert.Equal(t, "other-namespace", top.WorkloadNamespace)
		assert.Equal(t, int32(5), top.Replicas)
		assert.Equal(t, "400m", top.CurrentRequests.CPU.String())
		assert.Equal(t, "100m", top.RecommendedRequests.CPU.String())
		require.NotNil(t, top.CPUSavingCores)
		assert.InDelta(t, 1.5, *top.CPUSavingCores, delta)
		require.NotNil(t, top.MemorySavingGiB)
		assert.InDelta(t, -1.25, *top.MemorySavingGiB, delta, "the other resource keeps its sign")

		mem := r.ByMemory[0]
		assert.Equal(t, "example-cluster", mem.Cluster)
		require.NotNil(t, mem.MemorySavingGiB)
		assert.InDelta(t, 3, *mem.MemorySavingGiB, delta)
	})

	t.Run("limit", func(t *testing.T) {
		r := buildTopGainsReport(items, 1)
		assert.Len(t, r.ByCPU, 1)
		assert.Len(t, r.ByMemory, 1)
		assert.Equal(t, "c-app", r.ByCPU[0].Tailoring)
	})

	t.Run("missing memory request leaves the memory saving unset", func(t *testing.T) {
		only := []autoscalingv1alpha1.Tailoring{analyzed("example-namespace", "my-app", "", replicas(1), ctr("app", "1", "", "500m", "64Mi"))}
		r := buildTopGainsReport(only, 20)
		require.Len(t, r.ByCPU, 1)
		assert.Nil(t, r.ByCPU[0].MemorySavingGiB)
		assert.Empty(t, r.ByMemory)
	})

	t.Run("zero tailorings", func(t *testing.T) {
		r := buildTopGainsReport(nil, 20)
		assert.NotNil(t, r.ByCPU)
		assert.NotNil(t, r.ByMemory)
		assert.Empty(t, r.ByCPU)
		assert.Empty(t, r.ByMemory)
	})
}

func ptrFloat(v float64) *float64 { return &v }

// The savings of pods that run to completion count the time they run.
func TestSavings_Runs(t *testing.T) {
	const quarterDay = 6 * 60 * 60
	job := analyzed("apps", "report", "", nil, ctr("app", "2", "2Gi", "1", "1Gi"))
	job.Status.LastAnalysis.PodSecondsPerDay = ptr.To[int64](quarterDay)
	suspended := analyzed("apps", "old", "", nil, ctr("app", "2", "2Gi", "1", "1Gi"))
	suspended.Status.LastAnalysis.PodSecondsPerDay = new(int64)
	unknown := analyzed("apps", "unknown", "", nil, ctr("app", "2", "2Gi", "1", "1Gi"))

	ts, reason := evaluateSavings(&job)
	require.Empty(t, reason)
	assert.InDelta(t, 250, *ts.containers[0].cpuMilli, 1e-9)
	assert.InDelta(t, 1<<28, *ts.containers[0].memBytes, 1e-3)
	assert.InDelta(t, 500, ts.requestedMilli, 1e-9)
	row := buildWorkloadRow(&job, ts, reason, SavingsPricing{})
	assert.Nil(t, row.Replicas)
	assert.EqualValues(t, quarterDay, *row.PodSecondsPerDay)
	assert.InDelta(t, 0.25, row.CPU.NetCores, 1e-9)
	saving := estimateSaving(&job)
	assert.EqualValues(t, quarterDay, *saving.PodSecondsPerDay)
	assert.InDelta(t, 0.25, *saving.CPUCores, 1e-9)

	ts, reason = evaluateSavings(&suspended)
	assert.Empty(t, reason)
	assert.Zero(t, *ts.containers[0].cpuMilli)
	_, reason = evaluateSavings(&unknown)
	assert.Equal(t, excludedNoReplicas, reason)

	gains := buildTopGainsReport([]autoscalingv1alpha1.Tailoring{job, suspended}, 10).ByCPU
	require.Len(t, gains, 1)
	assert.EqualValues(t, quarterDay, *gains[0].PodSecondsPerDay)
	assert.Zero(t, gains[0].Replicas)
}
