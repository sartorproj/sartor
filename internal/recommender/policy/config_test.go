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
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
)

func i32(v int32) *int32 { return &v }

func q(s string) *resource.Quantity {
	v := resource.MustParse(s)
	return &v
}

func TestResolve_Defaults(t *testing.T) {
	c := Resolve(nil, nil)
	assert.Equal(t, autoscalingv1alpha1.MemoryLimitEqualsRequest, c.MemoryLimit)
	assert.Equal(t, autoscalingv1alpha1.CPUNoLimit, c.CPULimit)
	assert.Equal(t, int32(95), c.MemoryRequestPercentile)
	assert.True(t, c.RuntimeCap)
	assert.Equal(t, "default", c.Source)
	assert.Empty(t, c.Warnings)
	assert.Equal(t, "default", Resolve(&autoscalingv1alpha1.RecommendationPolicy{}, &autoscalingv1alpha1.RecommendationPolicy{}).Source,
		"empty policies set nothing")

	a := c.Applied(true)
	assert.Equal(t, &autoscalingv1alpha1.AppliedPolicy{
		MemoryLimit: "limit-equals-request", CPULimit: "no-limit", MemoryRequestPercentile: 95,
		RuntimeMemoryCap: RuntimeCapEnabled, Source: "default",
	}, a)
	assert.Equal(t, RuntimeCapUnavailable, c.Applied(false).RuntimeMemoryCap)
}

func TestResolve_TailoringOverridesFieldByField(t *testing.T) {
	ratio := resource.MustParse("1500m")
	atelier := &autoscalingv1alpha1.RecommendationPolicy{
		Limits: &autoscalingv1alpha1.LimitPolicy{
			Memory: autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom, MemoryHeadroomPercent: i32(40),
		},
		MemoryRequestPercentile: i32(99),
	}
	tailoring := &autoscalingv1alpha1.RecommendationPolicy{
		Limits:           &autoscalingv1alpha1.LimitPolicy{CPU: autoscalingv1alpha1.CPULimitRatio, CPULimitRatio: &ratio},
		RuntimeMemoryCap: &autoscalingv1alpha1.RuntimeMemoryCapPolicy{Enabled: new(bool)},
	}
	c := Resolve(atelier, tailoring)
	assert.Equal(t, autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom, c.MemoryLimit, "kept from the Atelier")
	assert.Equal(t, int32(40), c.MemoryHeadroomPercent)
	assert.Equal(t, autoscalingv1alpha1.CPULimitRatio, c.CPULimit)
	assert.Equal(t, "1500m", c.CPULimitRatio.String())
	assert.Equal(t, int32(99), c.MemoryRequestPercentile)
	assert.False(t, c.RuntimeCap)
	assert.Equal(t, "Atelier+Tailoring", c.Source)

	a := c.Applied(true)
	assert.Equal(t, int32(40), *a.MemoryHeadroomPercent)
	assert.Equal(t, "1500m", a.CPULimitRatio)
	assert.Equal(t, RuntimeCapDisabled, a.RuntimeMemoryCap)

	assert.Equal(t, "Atelier", Resolve(atelier, nil).Source)
	assert.Equal(t, "Tailoring", Resolve(nil, tailoring).Source)
}

func TestResolve_InvalidValuesFallBack(t *testing.T) {
	low := resource.MustParse("500m")
	neg := resource.MustParse("-1Mi")
	c := Resolve(&autoscalingv1alpha1.RecommendationPolicy{
		Limits: &autoscalingv1alpha1.LimitPolicy{
			Memory: "unbounded", CPU: "burst", CPULimitRatio: &low, MemoryHeadroomPercent: i32(-5),
		},
		MemoryRequestPercentile: i32(30),
		RuntimeMemoryCap:        &autoscalingv1alpha1.RuntimeMemoryCapPolicy{OverheadPercent: i32(5000), MinOverhead: &neg},
	}, nil)
	assert.Equal(t, autoscalingv1alpha1.MemoryLimitEqualsRequest, c.MemoryLimit)
	assert.Equal(t, autoscalingv1alpha1.CPUNoLimit, c.CPULimit)
	assert.Equal(t, "1", c.CPULimitRatio.String(), "a ratio below 1 would put the limit below the request")
	assert.Equal(t, int32(25), c.MemoryHeadroomPercent)
	assert.Equal(t, int32(95), c.MemoryRequestPercentile)
	assert.Nil(t, c.OverheadPercent)
	assert.Nil(t, c.MinOverhead)
	require.Len(t, c.Warnings, 7)
	for _, w := range c.Warnings {
		assert.Contains(t, w, "Recommendation policy: ")
	}
}

func TestConfig_Overhead(t *testing.T) {
	c := Default()
	assert.Equal(t, runtimecap.DefaultOverhead(runtimecap.JVM), c.Overhead(runtimecap.JVM))
	c.OverheadPercent, c.MinOverhead = i32(50), q("256Mi")
	assert.Equal(t, runtimecap.Overhead{Percent: 50, Min: 256 << 20}, c.Overhead(runtimecap.Go))
}
