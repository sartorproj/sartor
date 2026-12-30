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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/pricing"
)

func TestModelOf(t *testing.T) {
	for name, want := range map[string]string{
		// As the DCGM exporter names them.
		"NVIDIA A100-SXM4-80GB":  "a100-80gb",
		"NVIDIA A100-PCIE-40GB":  "a100-40gb",
		"NVIDIA A100 80GB PCIe":  "a100-80gb",
		"NVIDIA A10G":            "a10g",
		"NVIDIA A10":             "a10",
		"NVIDIA A30":             "a30",
		"NVIDIA L4":              "l4",
		"NVIDIA L40S":            "l40s",
		"Tesla T4":               "t4",
		"Tesla V100-SXM2-16GB":   "v100-16gb",
		"Tesla V100S-PCIE-32GB":  "v100-32gb",
		"NVIDIA H100 80GB HBM3":  "h100-80gb",
		"NVIDIA H100 PCIe":       "h100-pcie-80gb",
		"NVIDIA H100 80GB HBM2e": "h100-pcie-80gb",
		"NVIDIA H100 NVL":        "h100-94gb",
		"NVIDIA H200":            "h200",
		"NVIDIA H200 NVL":        "h200",
		"NVIDIA B200":            "b200",
		"NVIDIA B300":            "b300",
		"NVIDIA RTX PRO 6000 Blackwell Server Edition": "rtx-pro-6000",
		"NVIDIA RTX PRO 4500 Blackwell Server Edition": "rtx-pro-4500",
		// As the node label has them.
		"NVIDIA-H100-80GB-HBM3":                    "h100-80gb",
		"NVIDIA-A100-SXM4-40GB-MIG-1g.5gb":         "a100-40gb",
		"Tesla-T4-SHARED":                          "t4",
		"NVIDIA-A100-SXM4-80GB-MIG-3g.40gb-SHARED": "a100-80gb",
		" tesla_t4 ":                               "t4",
		// As spec.pricing.gpus and the machines have them.
		"a100-80gb": "a100-80gb",
	} {
		m, ok := ModelOf(name)
		assert.True(t, ok, name)
		assert.Equal(t, want, m.Key, name)
		assert.Equal(t, want, ModelKey(name))
	}
	for _, name := range []string{
		"", "NVIDIA", "NVIDIA A100", "Tesla V100", "NVIDIA H100", "NVIDIA A40", "NVIDIA A100X", "NVIDIA GH200 480GB",
		"GRID T4-8Q", "NVIDIA L4-3Q", "NVIDIA RTX PRO 6000 Blackwell DC-48C",
		"NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition", "AMD Instinct MI300X",
	} {
		m, ok := ModelOf(name)
		assert.False(t, ok, "%q must not be %s", name, m.Key)
	}
	assert.Equal(t, "a40", ModelKey("NVIDIA A40"))
	assert.Empty(t, ModelKey(""))
}

func TestModels(t *testing.T) {
	keys := map[string]bool{}
	for _, m := range models {
		assert.False(t, keys[m.Key], m.Key)
		keys[m.Key] = true
		found, ok := ModelOf(m.Key)
		assert.True(t, ok)
		assert.Equal(t, m.Key, found.Key)
		assert.Equal(t, m.FP32TFLOPS > 0, m.slowestTFLOPS > 0, m.Key)
		assert.Equal(t, m.MemoryGBps > 0, m.slowestGBps > 0, m.Key)
		assert.True(t, m.slowestTFLOPS <= m.FP32TFLOPS && m.slowestGBps <= m.MemoryGBps, m.Key)
		for i, p := range m.MIG {
			// The names of the profiles are rounded.
			assert.LessOrEqual(t, float64(p.PerGPU)*p.MemoryGiB, 1.03*m.MemoryGiB, "%s %s", m.Key, p.Name)
			assert.LessOrEqual(t, float64(p.PerGPU)*p.ComputeShare, 1.0, "%s %s", m.Key, p.Name)
			assert.True(t, i == 0 || p.MemoryGiB >= m.MIG[i-1].MemoryGiB, "%s is not sorted", m.Key)
		}
	}
	for _, key := range []string{"t4", "v100-16gb", "a10", "a10g", "l4", "l40s"} {
		m, _ := ModelOf(key)
		assert.Empty(t, m.MIG, key)
	}
	for _, provider := range []string{"aws", "azure", "gcp"} {
		for _, region := range []string{"us-east-1", "eastus", "eastus2", "us-central1"} {
			for _, m := range pricing.Machines(provider, region) {
				assert.True(t, keys[m.Model], "%s has the unknown model %s", m.Type, m.Model)
			}
		}
	}

	m, _ := ModelOf("a100-80gb")
	m.MIG[0].PerGPU = 99
	m, _ = ModelOf("a100-80gb")
	assert.EqualValues(t, 7, m.MIG[0].PerGPU, "the table must not change")
}

func TestLoadModels_Errors(t *testing.T) {
	for _, data := range []string{"x", `[{"key":"a","names":"("}]`} {
		_, err := loadModels([]byte(data))
		require.Error(t, err)
		assert.Panics(t, func() { mustLoadModels([]byte(data)) })
	}
}

func TestSpeedRatio(t *testing.T) {
	model := func(key string) Model {
		m, ok := ModelOf(key)
		require.True(t, ok)
		return m
	}
	ratio := func(from, to string) float64 {
		r, ok := model(from).speedRatio(model(to))
		require.True(t, ok)
		return r
	}
	assert.InDelta(t, 2039.0/300, ratio("a100-80gb", "l4"), 1e-9, "by memory bandwidth")
	assert.InDelta(t, 91.6/30.3, ratio("l40s", "l4"), 1e-9, "by throughput")
	assert.InDelta(t, 15.7/14, ratio("v100-16gb", "v100-16gb"), 1e-9, "from the fastest to the slowest variant")
	for _, unknown := range []string{"h100-pcie-80gb", "b300"} {
		_, ok := model(unknown).speedRatio(model("l4"))
		assert.False(t, ok)
		_, ok = model("h200").speedRatio(model(unknown))
		assert.False(t, ok)
	}
}
