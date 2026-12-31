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

package podvalues

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestLimits_Check(t *testing.T) {
	values := func(cpuRequest, cpuLimit, memoryRequest, memoryLimit string) autoscalingv1alpha1.AppliedValues {
		q := func(s string) *resource.Quantity {
			if s == "" {
				return nil
			}
			return new(resource.MustParse(s))
		}
		return autoscalingv1alpha1.AppliedValues{
			CPURequest: q(cpuRequest), CPULimit: q(cpuLimit), MemoryRequest: q(memoryRequest), MemoryLimit: q(memoryLimit),
		}
	}
	floor, err := ParseResources("cpu=10m, memory=32Mi")
	require.NoError(t, err)
	ceiling, err := ParseResources("cpu=4")
	require.NoError(t, err)
	limits := Limits{MaxDecreasePercent: 50, Floor: floor, Ceiling: ceiling}
	from := values("200m", "1", "1Gi", "")
	for name, tt := range map[string]struct {
		to autoscalingv1alpha1.AppliedValues
		// want is what the limits say, and always is there without them too.
		want, always string
	}{
		"nothing changes":     {from, "", ""},
		"half":                {values("100m", "500m", "512Mi", ""), "", ""},
		"more than half":      {values("99m", "1", "1Gi", ""), "the cpu request 99m is more than 50% below 200m", ""},
		"far more":            {values("4", "4", "100Gi", ""), "", ""},
		"above the ceiling":   {values("200m", "5", "1Gi", ""), "the cpu limit 5 is above 4, the most", ""},
		"a new limit":         {values("200m", "1", "1Gi", "2Gi"), "", "the container has no memory limit now"},
		"no limit any more":   {values("200m", "", "1Gi", ""), "", "the cpu limit has to stay"},
		"more than its limit": {values("2", "1", "1Gi", ""), "", "the cpu request is above the limit"},
		"below the floor":     {values("9m", "1", "1Gi", ""), "the cpu request 9m is below 10m, the least", ""},
		"nearly no memory":    {values("200m", "1", "1Mi", ""), "the memory request 1Mi is below 32Mi, the least", ""},
	} {
		t.Run(name, func(t *testing.T) {
			for want, err := range map[string]error{tt.want + tt.always: limits.Check(from, tt.to), tt.always: Unlimited.Check(from, tt.to)} {
				if want == "" {
					assert.NoError(t, err)
					continue
				}
				assert.ErrorContains(t, err, want)
			}
		})
	}
	assert.NoError(t, Limits{MaxDecreasePercent: 30}.Check(values("100m", "", "", ""), values("70m", "", "", "")), "exactly as much as allowed")
	small := values("5m", "", "16Mi", "")
	assert.NoError(t, limits.Check(small, values("5m", "", "64Mi", "")), "what stays can be below the floor")
}

func TestLimitsOf(t *testing.T) {
	none, err := LimitsOf(nil)
	require.NoError(t, err)
	assert.Nil(t, none, "an older agent says nothing")

	for _, text := range []string{"", "cpu=10m", "memory=32Mi,cpu=1500m"} {
		amounts, err := ParseResources(text)
		require.NoError(t, err)
		for _, l := range []Limits{{MaxDecreasePercent: 0, Floor: amounts}, {MaxDecreasePercent: 90, Ceiling: amounts}} {
			got, err := LimitsOf(l.Message())
			require.NoError(t, err)
			assert.Equal(t, l.Message(), got.Message(), text)
			assert.Equal(t, l.MaxDecreasePercent, got.MaxDecreasePercent)
		}
	}

	for name, m := range map[string]*agentv1.ApplyLimits{
		"negative":        {MaxDecreasePercent: -1},
		"too much":        {MaxDecreasePercent: 101},
		"no amount":       {CpuFloor: "a lot"},
		"negative amount": {MemoryCeiling: "-1Gi"},
		"two amounts":     {CpuFloor: "1,memory=1"},
	} {
		_, err := LimitsOf(m)
		assert.Error(t, err, name)
	}
}
