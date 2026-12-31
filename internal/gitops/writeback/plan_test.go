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

package writeback

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

func q(s string) *resource.Quantity {
	v := resource.MustParse(s)
	return &v
}

func reqs(cpu, mem string) *autoscalingv1alpha1.ResourceValues {
	v := &autoscalingv1alpha1.ResourceValues{}
	if cpu != "" {
		v.CPU = q(cpu)
	}
	if mem != "" {
		v.Memory = q(mem)
	}
	return v
}

func str(v *resource.Quantity) string {
	if v == nil {
		return ""
	}
	return v.String()
}

func TestBuildPlan(t *testing.T) {
	type want struct {
		reqCPU, reqMem, limCPU, limMem string
	}
	tests := []struct {
		name  string
		live  autoscalingv1alpha1.ResourceRequirements
		rec   autoscalingv1alpha1.ResourceRequirements
		guard Guard
		want  *want // nil = no update for the container
	}{
		{
			name:  "within maxChangePercent is written as-is",
			live:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("100m", "100Mi")},
			rec:   autoscalingv1alpha1.ResourceRequirements{Requests: reqs("120m", "105Mi")},
			guard: Guard{MaxChangePercent: 50},
			want:  &want{reqCPU: "120m", reqMem: "105Mi"},
		},
		{
			name:  "increase capped at maxChangePercent",
			live:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("100m", "")},
			rec:   autoscalingv1alpha1.ResourceRequirements{Requests: reqs("1", "")},
			guard: Guard{MaxChangePercent: 50},
			want:  &want{reqCPU: "150m"},
		},
		{
			name:  "decrease capped at maxChangePercent in whole MiB",
			live:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "1Gi")},
			rec:   autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "64Mi")},
			guard: Guard{MaxChangePercent: 30},
			want:  &want{reqMem: "717Mi"},
		},
		{
			name:  "memory cap rounds to whole MiB without exceeding the limit",
			live:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "256Mi"), Limits: reqs("", "256Mi")},
			rec:   autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "64Mi"), Limits: reqs("", "512Mi")},
			guard: Guard{MaxChangePercent: 40},
			want:  &want{reqMem: "154Mi", limMem: "358Mi"},
		},
		{
			name:  "memory below 1Mi is not dropped below current by MiB rounding",
			live:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "512Ki")},
			rec:   autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "10Mi")},
			guard: Guard{MaxChangePercent: 40},
			want:  &want{reqMem: "512Ki"},
		},
		{
			name:  "maxChangePercent >= 100 disables the cap",
			live:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("100m", "")},
			rec:   autoscalingv1alpha1.ResourceRequirements{Requests: reqs("2", "")},
			guard: Guard{MaxChangePercent: 100},
			want:  &want{reqCPU: "2"},
		},
		{
			name:  "safety rail maximum wins over the recommendation",
			live:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("1", "")},
			rec:   autoscalingv1alpha1.ResourceRequirements{Requests: reqs("1400m", "")},
			guard: Guard{MaxChangePercent: 50, MaxCPU: q("1200m")},
			want:  &want{reqCPU: "1200m"},
		},
		{
			name:  "safety rail minimum wins over the cap",
			live:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "100Mi")},
			rec:   autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "10Mi")},
			guard: Guard{MaxChangePercent: 50, MinMemory: q("64Mi")},
			want:  &want{reqMem: "64Mi"},
		},
		{
			name:  "limits are never introduced",
			live:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("100m", "")},
			rec:   autoscalingv1alpha1.ResourceRequirements{Requests: reqs("110m", ""), Limits: reqs("500m", "1Gi")},
			guard: Guard{MaxChangePercent: 50},
			want:  &want{reqCPU: "110m"},
		},
		{
			name:  "request above the live limit raises the limit",
			live:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("100m", ""), Limits: reqs("120m", "")},
			rec:   autoscalingv1alpha1.ResourceRequirements{Requests: reqs("140m", "")},
			guard: Guard{MaxChangePercent: 50},
			want:  &want{reqCPU: "140m", limCPU: "140m"},
		},
		{
			name: "runtime cap floor takes precedence over the MaxMemory rail for the limit",
			live: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "1Gi"), Limits: reqs("", "2Gi")},
			rec:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "2560Mi"), Limits: reqs("", "2560Mi")},
			guard: Guard{MaxChangePercent: 50, MaxMemory: q("2Gi"),
				MemoryLimitFloors: map[string]*resource.Quantity{"app": q("2560Mi")}},
			want: &want{reqMem: "1536Mi", limMem: "2560Mi"},
		},
		{
			name: "runtime cap floor of another container does not apply",
			live: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "1Gi"), Limits: reqs("", "2Gi")},
			rec:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "2560Mi"), Limits: reqs("", "2560Mi")},
			guard: Guard{MaxChangePercent: 50, MaxMemory: q("2Gi"),
				MemoryLimitFloors: map[string]*resource.Quantity{"sidecar": q("2560Mi")}},
			want: &want{reqMem: "1536Mi", limMem: "2Gi"},
		},
		{
			name: "LimitRange ratio introduces a cpu limit",
			live: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("100m", "")},
			rec:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("100m", "")},
			guard: Guard{MaxChangePercent: 50, LimitRange: &autoscalingv1alpha1.LimitRangeConstraints{
				Names: []string{"example-limits"}, MaxLimitRequestRatio: reqs("4", ""),
			}},
			want: &want{reqCPU: "100m", limCPU: "400m"},
		},
		{
			name: "LimitRange maximum lowers the request and the limit",
			live: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "1Gi"), Limits: reqs("", "2Gi")},
			rec:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "1536Mi"), Limits: reqs("", "1536Mi")},
			guard: Guard{MaxChangePercent: 50, LimitRange: &autoscalingv1alpha1.LimitRangeConstraints{
				Names: []string{"example-limits"}, Max: reqs("", "1Gi"),
			}},
			want: &want{reqMem: "1Gi", limMem: "1Gi"},
		},
		{
			name: "LimitRange maximum lowers a live limit that is not rewritten",
			live: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("100m", ""), Limits: reqs("4", "")},
			rec:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("120m", "")},
			guard: Guard{MaxChangePercent: 50, LimitRange: &autoscalingv1alpha1.LimitRangeConstraints{
				Names: []string{"example-limits"}, Max: reqs("2", ""),
			}},
			want: &want{reqCPU: "120m", limCPU: "2"},
		},
		{
			name: "LimitRange without a requirement adds no limit",
			live: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("100m", "")},
			rec:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("120m", "")},
			guard: Guard{MaxChangePercent: 50, LimitRange: &autoscalingv1alpha1.LimitRangeConstraints{
				Names: []string{"example-limits"}, Max: reqs("2", ""),
			}},
			want: &want{reqCPU: "120m"},
		},
		{
			name: "LimitRange minimum raises the request past the change rail",
			live: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("100m", "")},
			rec:  autoscalingv1alpha1.ResourceRequirements{Requests: reqs("100m", "")},
			guard: Guard{MaxChangePercent: 50, LimitRange: &autoscalingv1alpha1.LimitRangeConstraints{
				Names: []string{"example-limits"}, Min: reqs("250m", ""),
			}},
			want: &want{reqCPU: "250m"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := BuildPlan(
				[]autoscalingv1alpha1.ContainerRecommendation{{Name: "app", Recommended: tt.rec}},
				map[string]autoscalingv1alpha1.ResourceRequirements{"app": tt.live},
				tt.guard,
			)
			if tt.want == nil {
				assert.Empty(t, plan.Updates)
				return
			}
			require.Len(t, plan.Updates, 1)
			u := plan.Updates[0]
			got := want{}
			if u.Requests != nil {
				got.reqCPU, got.reqMem = str(u.Requests.CPU), str(u.Requests.Memory)
			}
			if u.Limits != nil {
				got.limCPU, got.limMem = str(u.Limits.CPU), str(u.Limits.Memory)
			}
			assert.Equal(t, *tt.want, got)
		})
	}
}

func TestBuildPlanSkipsContainersNotInWorkloadSpec(t *testing.T) {
	plan := BuildPlan(
		[]autoscalingv1alpha1.ContainerRecommendation{
			{Name: "istio-proxy", Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("50m", "")}},
			{Name: "app", Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("120m", "")}},
		},
		map[string]autoscalingv1alpha1.ResourceRequirements{"app": {Requests: reqs("100m", "")}},
		Guard{MaxChangePercent: 50},
	)
	require.Len(t, plan.Updates, 1)
	assert.Equal(t, "app", plan.Updates[0].ContainerName)
}

func TestBuildPlanRecordsLimitRangeNotes(t *testing.T) {
	plan := BuildPlan(
		[]autoscalingv1alpha1.ContainerRecommendation{{Name: "app", Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "1536Mi")}}},
		map[string]autoscalingv1alpha1.ResourceRequirements{"app": {Requests: reqs("", "1Gi")}},
		Guard{MaxChangePercent: 50, LimitRange: &autoscalingv1alpha1.LimitRangeConstraints{
			Names: []string{"example-limits"}, Max: reqs("", "1Gi"),
		}},
	)
	require.Len(t, plan.Updates, 1)
	assert.Equal(t, "1Gi", plan.Updates[0].Requests.Memory.String())
	require.NotEmpty(t, plan.Notes["app"])
	assert.Contains(t, plan.Notes["app"][0], "memory request: Lowered to the LimitRange maximum")
}

func TestBuildPlan_NoShrink(t *testing.T) {
	const oom, throttled = "the container was OOM-killed", "the container was throttled"
	live := autoscalingv1alpha1.ResourceRequirements{Requests: reqs("500m", "512Mi"), Limits: reqs("1", "1Gi")}
	limitRange := func(maxMem, ratioMem string) *autoscalingv1alpha1.LimitRangeConstraints {
		c := &autoscalingv1alpha1.LimitRangeConstraints{Names: []string{"example"}}
		if maxMem != "" {
			c.Max = reqs("", maxMem)
		}
		if ratioMem != "" {
			c.MaxLimitRequestRatio = reqs("", ratioMem)
		}
		return c
	}
	tests := []struct {
		name  string
		rec   autoscalingv1alpha1.ResourceRequirements
		guard Guard
		want  string // the reason; empty when the container is written
	}{
		{name: "raised values are written", rec: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("600m", "600Mi"), Limits: reqs("1500m", "1229Mi")},
			guard: Guard{NoShrink: map[string]NoShrink{"app": {CPU: throttled, Memory: oom}}}},
		{name: "a rail lowers the memory limit", rec: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "512Mi"), Limits: reqs("", "1229Mi")},
			guard: Guard{MaxMemory: q("768Mi"), NoShrink: map[string]NoShrink{"app": {Memory: oom}}},
			want:  "a safety rail or LimitRange would lower the memory limit from 1Gi to 768Mi, but the container was OOM-killed"},
		{name: "a rail lowers the cpu request", rec: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("500m", "")},
			guard: Guard{MaxCPU: q("400m"), NoShrink: map[string]NoShrink{"app": {CPU: throttled}}},
			want:  "a safety rail or LimitRange would lower the cpu request from 500m to 400m, but the container was throttled"},
		{name: "a LimitRange lowers the memory request", rec: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "512Mi")},
			guard: Guard{LimitRange: limitRange("256Mi", ""), NoShrink: map[string]NoShrink{"app": {Memory: oom}}},
			want:  "a safety rail or LimitRange would lower the memory request from 512Mi to 256Mi, but the container was OOM-killed"},
		{name: "a ratio raises the request instead of lowering the limit", rec: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("", "512Mi"), Limits: reqs("", "1Gi")},
			guard: Guard{LimitRange: limitRange("", "1"), NoShrink: map[string]NoShrink{"app": {Memory: oom}}}},
		{name: "only the resource that ran short is protected", rec: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("300m", "512Mi")},
			guard: Guard{NoShrink: map[string]NoShrink{"app": {Memory: oom}}}},
		{name: "other containers are not protected", rec: autoscalingv1alpha1.ResourceRequirements{Requests: reqs("300m", "256Mi")},
			guard: Guard{NoShrink: map[string]NoShrink{"sidecar": {CPU: throttled, Memory: oom}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := BuildPlan([]autoscalingv1alpha1.ContainerRecommendation{{Name: "app", Recommended: tt.rec}},
				map[string]autoscalingv1alpha1.ResourceRequirements{"app": live}, tt.guard)
			if tt.want == "" {
				assert.Empty(t, plan.Skipped)
				require.Len(t, plan.Updates, 1)
				return
			}
			assert.Equal(t, map[string]string{"app": tt.want}, plan.Skipped)
			assert.Empty(t, plan.Updates)
			assert.Empty(t, plan.Notes)
		})
	}
}

func TestBuildPlan_Hold(t *testing.T) {
	type rr = autoscalingv1alpha1.ResourceRequirements
	type want struct{ reqCPU, reqMem, limCPU, limMem string }
	live := rr{Requests: reqs("500m", "512Mi"), Limits: reqs("1", "1Gi")}
	noLimits := rr{Requests: reqs("500m", "512Mi")}
	open := func(name string, requests, limits *autoscalingv1alpha1.ResourceValues) *autoscalingv1alpha1.ChangeRecord {
		return &autoscalingv1alpha1.ChangeRecord{Written: []autoscalingv1alpha1.ContainerResourcesRecord{{
			Name: name, ResourceRequirements: rr{Requests: requests, Limits: limits},
		}}}
	}
	tests := []struct {
		name    string
		live    rr
		rec     rr
		open    *autoscalingv1alpha1.ChangeRecord
		guard   Guard
		want    *want // nil = the container is not written
		held    []string
		skipped string
		notes   []string
	}{
		{name: "raises are written", live: live, rec: rr{Requests: reqs("600m", "768Mi"), Limits: reqs("", "2Gi")},
			want: &want{reqCPU: "600m", reqMem: "768Mi", limMem: "2Gi"}},
		{name: "decreases are not", live: live, rec: rr{Requests: reqs("250m", "256Mi"), Limits: reqs("", "256Mi")}, held: []string{"cpu", "memory"},
			skipped: "cpu request not lowered from 500m to 250m, memory request not lowered from 512Mi to 256Mi, memory limit not lowered from 1Gi to 256Mi, because example"},
		{name: "a raise next to a decrease", live: live, rec: rr{Requests: reqs("750m", "256Mi"), Limits: reqs("", "256Mi")},
			want: &want{reqCPU: "750m"}, held: []string{"memory"},
			notes: []string{"memory request not lowered from 512Mi to 256Mi, memory limit not lowered from 1Gi to 256Mi, because example"}},
		{name: "a raised request below the limit that stays", live: live, rec: rr{Requests: reqs("", "700Mi"), Limits: reqs("", "700Mi")},
			want: &want{reqMem: "700Mi"}, held: []string{"memory"}, notes: []string{"memory limit not lowered from 1Gi to 700Mi, because example"}},
		{name: "a small raise alone is not worth a pull request", live: live, rec: rr{Requests: reqs("510m", "256Mi")}, held: []string{"memory"},
			skipped: "memory request not lowered from 512Mi to 256Mi, because example"},
		{name: "a rail does not lower either", live: live, rec: rr{Requests: reqs("600m", "")}, guard: Guard{MaxCPU: q("400m")}, held: []string{"cpu"},
			skipped: "cpu request not lowered from 500m to 400m, because example"},
		{name: "a new limit below the request that stays", live: noLimits, rec: rr{Requests: reqs("100m", "768Mi")},
			guard: Guard{LimitRange: &autoscalingv1alpha1.LimitRangeConstraints{Names: []string{"example"}, MaxLimitRequestRatio: reqs("2", "")}},
			want:  &want{reqMem: "768Mi"}, held: []string{"cpu"}, notes: []string{"cpu request not lowered from 500m to 100m, because example"}},

		{name: "the open pull request keeps what it lowers", live: live, rec: rr{Requests: reqs("250m", "")}, open: open("app", reqs("300m", ""), nil),
			want: &want{reqCPU: "300m"}, held: []string{"cpu"}, notes: []string{"cpu request not lowered from 300m to 250m, because example"}},
		{name: "the open pull request can lower less", live: live, rec: rr{Requests: reqs("400m", "")}, open: open("app", reqs("300m", ""), nil),
			want: &want{reqCPU: "400m"}},
		{name: "the open pull request raised the value", live: live, rec: rr{Requests: reqs("250m", "")}, open: open("app", reqs("700m", ""), nil), held: []string{"cpu"},
			skipped: "cpu request not lowered from 500m to 250m, because example"},
		{name: "the open pull request changes another container", live: live, rec: rr{Requests: reqs("250m", "")}, open: open("sidecar", reqs("300m", ""), nil),
			held: []string{"cpu"}, skipped: "cpu request not lowered from 500m to 250m, because example"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.guard.Hold = &Hold{Why: "example", Open: tt.open, MinChangePercent: 20}
			plan := BuildPlan([]autoscalingv1alpha1.ContainerRecommendation{{Name: "app", Recommended: tt.rec}}, map[string]rr{"app": tt.live}, tt.guard)
			assert.Equal(t, tt.held, plan.Held["app"])
			assert.Equal(t, tt.skipped, plan.Skipped["app"])
			assert.Equal(t, tt.notes, plan.Notes["app"])
			if tt.want == nil {
				assert.Empty(t, plan.Updates)
				return
			}
			require.Len(t, plan.Updates, 1)
			r, l := orEmpty(plan.Updates[0].Requests), orEmpty(plan.Updates[0].Limits)
			assert.Equal(t, *tt.want, want{str(r.CPU), str(r.Memory), str(l.CPU), str(l.Memory)})
		})
	}
}

func orEmpty(v *writer.ResourceValues) *writer.ResourceValues {
	if v == nil {
		return &writer.ResourceValues{}
	}
	return v
}
