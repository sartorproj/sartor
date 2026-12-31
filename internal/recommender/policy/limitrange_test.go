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

package policy

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func rl(kv ...string) corev1.ResourceList {
	out := corev1.ResourceList{}
	for i := 0; i+1 < len(kv); i += 2 {
		out[corev1.ResourceName(kv[i])] = *q(kv[i+1])
	}
	return out
}

func TestFromLimitRanges(t *testing.T) {
	got := FromLimitRanges([]corev1.LimitRange{
		{ObjectMeta: metav1.ObjectMeta{Name: "container-limits"}, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{
			{Type: corev1.LimitTypeContainer, Min: rl("cpu", "10m"), Max: rl("memory", "4Gi"), Default: rl("cpu", "500m"),
				MaxLimitRequestRatio: rl("cpu", "4")},
			{Type: corev1.LimitTypePod, Max: rl("memory", "1Gi")},
		}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pod-only"}, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{
			{Type: corev1.LimitTypePod, Max: rl("cpu", "1")},
			{Type: corev1.LimitTypePersistentVolumeClaim, Max: rl("storage", "10Gi")},
		}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "storage-only"}, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{
			{Type: corev1.LimitTypeContainer, Max: rl("ephemeral-storage", "1Gi")},
		}}},
	})
	require.Len(t, got, 1, "Pod and PVC constraints, and other resources, do not apply to containers' cpu and memory")
	assert.Equal(t, "container-limits", got[0].Name)
	assert.Equal(t, "10m", got[0].Min.CPU.String())
	assert.Equal(t, "4Gi", got[0].Max.Memory.String())
	assert.Nil(t, got[0].Max.CPU, "the Pod maximum is not a container maximum")
	assert.Equal(t, "500m", got[0].Default.CPU.String())
	assert.Equal(t, "4", got[0].MaxLimitRequestRatio.CPU.String())
}

func TestCombine(t *testing.T) {
	c, warnings := Combine(nil)
	assert.Nil(t, c)
	assert.Empty(t, warnings)

	c, warnings = Combine([]LimitRangeItem{
		{Name: "b", Min: autoscalingv1alpha1.ResourceValues{Memory: q("128Mi")}, Max: autoscalingv1alpha1.ResourceValues{CPU: q("4"), Memory: q("8Gi")},
			Default: autoscalingv1alpha1.ResourceValues{CPU: q("1")}, MaxLimitRequestRatio: autoscalingv1alpha1.ResourceValues{CPU: q("10")}},
		{Name: "a", Min: autoscalingv1alpha1.ResourceValues{Memory: q("64Mi"), CPU: q("50m")}, Max: autoscalingv1alpha1.ResourceValues{CPU: q("2")},
			MaxLimitRequestRatio: autoscalingv1alpha1.ResourceValues{CPU: q("4"), Memory: q("1500m")}},
	})
	assert.Empty(t, warnings)
	assert.Equal(t, []string{"a", "b"}, c.Names)
	assert.Equal(t, "50m", c.Min.CPU.String())
	assert.Equal(t, "128Mi", c.Min.Memory.String(), "the highest minimum")
	assert.Equal(t, "2", c.Max.CPU.String(), "the lowest maximum")
	assert.Equal(t, "8Gi", c.Max.Memory.String())
	assert.Equal(t, "2", c.Default.CPU.String(), "a's default limit defaults to its maximum and a comes first")
	assert.Equal(t, "8Gi", c.Default.Memory.String())
	assert.Equal(t, "4", c.MaxLimitRequestRatio.CPU.String())
	assert.Equal(t, "1500m", c.MaxLimitRequestRatio.Memory.String())

	c, _ = Combine([]LimitRangeItem{{Name: "min-only", Min: autoscalingv1alpha1.ResourceValues{CPU: q("10m")}}})
	assert.Nil(t, c.Max)
	assert.Nil(t, c.Default)
	assert.Nil(t, c.MaxLimitRequestRatio)
}

func TestCombine_Contradiction(t *testing.T) {
	c, warnings := Combine([]LimitRangeItem{
		{Name: "big", Min: autoscalingv1alpha1.ResourceValues{Memory: q("2Gi")}},
		{Name: "small", Max: autoscalingv1alpha1.ResourceValues{Memory: q("1Gi")}},
	})
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "contradict each other: the memory minimum 2Gi is above the maximum 1Gi")

	b := BoundsFor(c, ResourceMemory)
	assert.Nil(t, b.Min, "only the maximum is enforced")
	e := EnforceLimitRange(q("512Mi"), q("512Mi"), b, nil)
	assert.Equal(t, "512Mi", e.Request.String())
	assert.Empty(t, e.Adjustments)
}

func bounds(res string, min, max, def, ratio string) Bounds {
	b := Bounds{Names: []string{"example-limits"}, resourceName: res}
	if min != "" {
		b.Min = q(min)
	}
	if max != "" {
		b.Max = q(max)
	}
	if def != "" {
		b.Default = q(def)
	}
	if ratio != "" {
		b.MaxLimitRequestRatio = q(ratio)
	}
	return b
}

func str(e Enforced) (string, string) {
	return quantityText(e.Request), quantityText(e.Limit)
}

func TestEnforceLimitRange(t *testing.T) {
	tests := []struct {
		name               string
		req, lim, floor    string
		b                  Bounds
		wantReq, wantLim   string
		wantKeys, wantWarn []string
	}{
		{name: "no constraint", req: "100m", b: Bounds{resourceName: ResourceCPU}, wantReq: "100m", wantLim: "none"},
		{name: "within bounds", req: "100m", lim: "200m", b: bounds(ResourceCPU, "10m", "1", "", "4"), wantReq: "100m", wantLim: "200m"},
		{name: "below the minimum", req: "5m", lim: "8m", b: bounds(ResourceCPU, "10m", "", "", ""),
			wantReq: "10m", wantLim: "10m", wantKeys: []string{"limitRangeMin", "limitRangeMin"}},
		{name: "above the maximum", req: "3", lim: "4", b: bounds(ResourceCPU, "", "2", "", ""),
			wantReq: "2", wantLim: "2", wantKeys: []string{"limitRangeMax", "limitRangeMax"}, wantWarn: []string{"lowered to the LimitRange maximum 2"}},
		{name: "weird units: decimal maximum, binary request", req: "1000Mi", lim: "1000Mi", b: bounds(ResourceMemory, "", "1G", "", ""),
			wantReq: "1G", wantLim: "1G", wantKeys: []string{"limitRangeMax", "limitRangeMax"}, wantWarn: []string{"maximum 1G"}},
		{name: "weird units: fractional cores", req: "0.4", lim: "", b: bounds(ResourceCPU, "500m", "", "", ""),
			wantReq: "500m", wantLim: "none", wantKeys: []string{"limitRangeMin"}},
		{name: "no limit, valid default", req: "100m", b: bounds(ResourceCPU, "", "", "500m", ""), wantReq: "100m", wantLim: "none"},
		{name: "no limit, default below the request", req: "800m", b: bounds(ResourceCPU, "", "", "500m", ""),
			wantReq: "800m", wantLim: "800m", wantKeys: []string{"limitRangeRequiresLimit"}, wantWarn: []string{"admission applies the default limit 500m, which is below the request"}},
		{name: "no limit, default below the request, maximum known", req: "800m", b: bounds(ResourceCPU, "", "2", "500m", ""),
			wantReq: "800m", wantLim: "2", wantKeys: []string{"limitRangeRequiresLimit"}, wantWarn: []string{"A cpu limit of 2 is set"}},
		{name: "no limit, ratio only", req: "250m", b: bounds(ResourceCPU, "", "", "", "4"),
			wantReq: "250m", wantLim: "1", wantKeys: []string{"limitRangeRequiresLimit"}, wantWarn: []string{"maxLimitRequestRatio requires a limit"}},
		{name: "no limit, maximum as default breaks the ratio", req: "100m", b: bounds(ResourceCPU, "", "2", "", "4"),
			wantReq: "100m", wantLim: "400m", wantKeys: []string{"limitRangeRequiresLimit"}, wantWarn: []string{"default limit 2, which breaks the maxLimitRequestRatio 4"}},
		{name: "no limit, maximum as default keeps the ratio", req: "1500m", b: bounds(ResourceCPU, "", "2", "", "4"),
			wantReq: "1500m", wantLim: "none"},
		{name: "no limit, ratio capped by the maximum", req: "1500m", b: bounds(ResourceCPU, "", "2", "100m", "4"),
			wantReq: "1500m", wantLim: "2", wantKeys: []string{"limitRangeRequiresLimit"}, wantWarn: []string{"default limit 100m"}},
		{name: "cpu ratio: limit lowered", req: "100m", lim: "1", b: bounds(ResourceCPU, "", "", "", "3"),
			wantReq: "100m", wantLim: "300m", wantKeys: []string{"limitRangeRatio"}},
		{name: "memory ratio: limit lowered", req: "1Gi", lim: "2Gi", b: bounds(ResourceMemory, "", "", "", "1500m"),
			wantReq: "1Gi", wantLim: "1536Mi", wantKeys: []string{"limitRangeRatio"}},
		{name: "memory ratio: floor keeps the limit, request raised", req: "1Gi", lim: "2Gi", floor: "2Gi", b: bounds(ResourceMemory, "", "", "", "1500m"),
			wantReq: "1366Mi", wantLim: "2Gi", wantKeys: []string{"limitRangeRatio"}},
		{name: "memory: maximum below the floor", req: "1Gi", lim: "2Gi", floor: "2Gi", b: bounds(ResourceMemory, "", "1100Mi", "", "1500m"),
			wantReq: "1Gi", wantLim: "1100Mi", wantKeys: []string{"limitRangeMax"}, wantWarn: []string{"below the memory limit the container needs (2Gi)"}},
		{name: "memory ratio: a rounded request doesn't fit below the maximum", req: "500M", lim: "1G", floor: "1G", b: bounds(ResourceMemory, "", "1G", "", "1"),
			wantReq: "500M", wantLim: "476.8Mi", wantKeys: []string{"limitRangeRatio"}, wantWarn: []string{"leave no room; it can be OOM-killed"}},
		{name: "cpu ratio: a rounded request doesn't fit below the maximum", req: "50m", lim: "100500u", floor: "100500u", b: bounds(ResourceCPU, "", "100500u", "", "1"),
			wantReq: "50m", wantLim: "50m", wantKeys: []string{"limitRangeRatio"}, wantWarn: []string{"leave no room; it can be throttled"}},
		{name: "ratio below 1 cannot be met", req: "1Gi", lim: "2Gi", floor: "2Gi", b: bounds(ResourceMemory, "", "", "", "500m"),
			wantReq: "1Gi", wantLim: "1Gi", wantKeys: []string{"limitRangeRatio"}, wantWarn: []string{"is below 1"}},
		{name: "memory ratio: tiny request is not rounded below itself", req: "1000k", lim: "4M", b: bounds(ResourceMemory, "", "", "", "1"),
			wantReq: "1M", wantLim: "1000000", wantKeys: []string{"limitRangeRatio"}},
		{name: "ratio of exactly the maximum is accepted", req: "100m", lim: "400m", b: bounds(ResourceCPU, "", "", "", "4"), wantReq: "100m", wantLim: "400m"},
		{name: "limit raised to a raised request", req: "5m", lim: "", b: bounds(ResourceCPU, "50m", "", "", "1"),
			wantReq: "50m", wantLim: "50m", wantKeys: []string{"limitRangeMin", "limitRangeRequiresLimit"},
			wantWarn: []string{"A cpu limit of 50m is set regardless of the limit policy (LimitRange example-limits): its maxLimitRequestRatio requires a limit"}},
		{name: "existing limit below a raised request", req: "5m", lim: "20m", b: bounds(ResourceCPU, "50m", "", "", ""),
			wantReq: "50m", wantLim: "50m", wantKeys: []string{"limitRangeMin", "limitRangeMin"}},
		{name: "limit above the maximum with a runtime floor", req: "1Gi", lim: "3Gi", floor: "3Gi", b: bounds(ResourceMemory, "", "2Gi", "", ""),
			wantReq: "1Gi", wantLim: "2Gi", wantKeys: []string{"limitRangeMax"}, wantWarn: []string{"The LimitRange maximum memory 2Gi"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lim, floor = q0(tt.lim), q0(tt.floor)
			e := EnforceLimitRange(q(tt.req), lim, tt.b, floor)
			gotReq, gotLim := str(e)
			assert.Equal(t, tt.wantReq, gotReq, "request")
			assert.Equal(t, tt.wantLim, gotLim, "limit")
			keys := make([]string, 0, len(e.Adjustments))
			for _, a := range e.Adjustments {
				keys = append(keys, a.Key)
			}
			assert.Equal(t, tt.wantKeys, nilIfEmpty(keys))
			require.Len(t, e.Warnings, len(tt.wantWarn), "%v", e.Warnings)
			for i, w := range tt.wantWarn {
				assert.Contains(t, e.Warnings[i], w)
			}
			if e.Limit != nil && tt.b.MaxLimitRequestRatio != nil && tt.b.MaxLimitRequestRatio.Cmp(*q("1")) >= 0 {
				assert.LessOrEqual(t, ratio(e.Limit, e.Request), tt.b.MaxLimitRequestRatio.AsApproximateFloat64(), "admission accepts the ratio")
			}
		})
	}

	e := EnforceLimitRange(nil, q("1"), bounds(ResourceCPU, "2", "", "", ""), nil)
	assert.Nil(t, e.Request, "nothing recommended: nothing enforced")
	assert.Empty(t, e.Adjustments)
}

func q0(s string) *resource.Quantity {
	if s == "" {
		return nil
	}
	return q(s)
}

func nilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}
