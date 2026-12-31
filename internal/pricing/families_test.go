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

package pricing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMachineFamily(t *testing.T) {
	for _, tc := range []struct {
		provider, machine, family string
		size                      float64
	}{
		{"aws", "m7i.large", "m7i.*", 0.5},
		{"AWS", "M7i.2xlarge", "m7i.*", 2},
		{"aws", "t3.nano", "t3.*", 1. / 32},
		{"aws", "m7i.metal-24xl", "m7i.*", 24},
		{"aws", "u-6tb1.112xlarge", "u-6tb1.*", 112},
		{"aws", "c6i.metal", "", 0},
		{"aws", "m7i", "", 0},
		{"azure", "Standard_D8s_v5", "standard_d*s_v5", 8},
		{"azure", "Standard_D8_v5", "standard_d*_v5", 8},
		{"azure", "Standard_E96-24s_v5", "standard_e*s_v5", 96},
		{"azure", "Standard_F16", "standard_f*", 16},
		{"azure", "Basic_A1", "", 0},
		{"gcp", "n4-standard-16", "n4-standard-*", 16},
		{"gcp", "c3-standard-8-lssd", "c3-standard-*-lssd", 8},
		{"gcp", "e2-medium", "", 0},
		{"gcp", "e2-custom-4-8192", "", 0},
		{"gcp", "n4-standard-0", "", 0},
		{"kwok", "m7i.large", "", 0},
		{"", "", "", 0},
	} {
		family, size, ok := MachineFamily(tc.provider, tc.machine)
		assert.Equal(t, tc.family != "", ok, tc.machine)
		if tc.family != "" {
			assert.Equal(t, tc.family, family, tc.machine)
			assert.InDelta(t, tc.size, size, 1e-12, tc.machine)
		}
	}
}

func TestPriceMachine(t *testing.T) {
	saved := families
	t.Cleanup(func() { families = saved })
	families = mustLoadFamilies([]byte(`{"prices": [{"provider": "aws", "region": "eu-north-9", "currency": "USD", "asOf": "2026-12-31",
		"source": "https://example.com", "perHour": {"m7i.*": 0.2, "m7i.48xlarge": 9, "c6i.metal": 5}}]}`))
	for machine, want := range map[string]float64{
		"m7i.2xlarge": 0.4, "M7i.Large": 0.1, "m7i.48xlarge": 9, "c6i.metal": 5, "m7a.large": 0, "c6i.large": 0, "": 0,
	} {
		got, ok := PriceMachine("aws", "eu-north-9", machine)
		assert.Equal(t, want > 0, ok, machine)
		assert.InDelta(t, want, got.PerHour, 1e-12, machine)
		if ok {
			assert.Equal(t, []string{"USD", "2026-12-31", "https://example.com"}, []string{got.Currency, got.AsOf, got.Reference})
		}
	}
	_, ok := PriceMachine("aws", "eu-north-8", "m7i.large")
	assert.False(t, ok, "never the price of another region")
	_, ok = PriceMachine("gcp", "eu-north-9", "m7i.large")
	assert.False(t, ok)
	gpu, ok := PriceMachine("gcp", "us-central1", "a2-highgpu-1g")
	require.True(t, ok, "from the table of machines with GPUs")
	assert.Positive(t, gpu.PerHour)
}

func TestLoadFamilies_Errors(t *testing.T) {
	for name, tc := range map[string][2]string{
		"no JSON":   {"{", "unexpected end"},
		"no price":  {`{"prices": [{"provider": "aws", "region": "a", "perHour": {"m7i.*": 0}}]}`, "m7i.* in a has the price 0"},
		"two times": {`{"prices": [{"provider": "aws", "region": "a"}, {"provider": "aws", "region": "a"}]}`, "duplicate aws region a"},
	} {
		_, err := loadFamilies([]byte(tc[0]))
		require.ErrorContains(t, err, tc[1], name)
	}
}
