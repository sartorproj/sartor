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
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Model is a GPU model.
type Model struct {
	// Key is for example a100-80gb.
	Key, Name string
	// MemoryGiB is the nominal memory. A little less can be used.
	MemoryGiB float64
	// FP32TFLOPS and MemoryGBps compare the speed of two models. They are those
	// of the fastest variant of the model, and zero when unknown.
	FP32TFLOPS, MemoryGBps float64
	// MIG are the ways to split the GPU, the smallest first; empty when it
	// can't be split.
	MIG []MIGProfile

	// The speed of the slowest variant, for example PCIe instead of SXM.
	slowestTFLOPS, slowestGBps float64
	names                      *regexp.Regexp
}

// MIGProfile is a way to split a GPU.
type MIGProfile struct {
	Name         string
	MemoryGiB    float64
	ComputeShare float64
	// PerGPU is how many instances of the profile fit on one GPU.
	PerGPU int32
}

// models.json has the figures of NVIDIA's data sheets (source) and the MIG
// profiles of its MIG user guide,
// https://docs.nvidia.com/datacenter/tesla/mig-user-guide/, read on 2026-12-30.
// The profiles with media extensions and those that take a whole GPU are left
// out. names matches what modelName returns.
//
//go:embed models.json
var modelsJSON []byte

var models = mustLoadModels(modelsJSON)

func mustLoadModels(data []byte) []Model {
	list, err := loadModels(data)
	if err != nil {
		panic("gpu: invalid embedded models.json: " + err.Error())
	}
	return list
}

func loadModels(data []byte) ([]Model, error) {
	var rows []struct {
		Key               string  `json:"key"`
		Name              string  `json:"name"`
		Names             string  `json:"names"`
		MemoryGiB         float64 `json:"memoryGiB"`
		FP32TFLOPS        float64 `json:"fp32TFLOPS"`
		SlowestFP32TFLOPS float64 `json:"slowestFP32TFLOPS"`
		MemoryGBps        float64 `json:"memoryGBps"`
		SlowestMemoryGBps float64 `json:"slowestMemoryGBps"`
		MIG               []struct {
			Name      string  `json:"name"`
			MemoryGiB float64 `json:"memoryGiB"`
			Slices    float64 `json:"slices"`
			Of        float64 `json:"of"`
			PerGPU    int32   `json:"perGPU"`
		} `json:"mig"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, err
	}
	list := make([]Model, 0, len(rows))
	for _, r := range rows {
		names, err := regexp.Compile("^(" + r.Names + ")$")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Key, err)
		}
		m := Model{
			Key: r.Key, Name: r.Name, MemoryGiB: r.MemoryGiB, names: names,
			FP32TFLOPS: r.FP32TFLOPS, MemoryGBps: r.MemoryGBps,
			slowestTFLOPS: r.SlowestFP32TFLOPS, slowestGBps: r.SlowestMemoryGBps,
		}
		for _, p := range r.MIG {
			m.MIG = append(m.MIG, MIGProfile{
				Name: p.Name, MemoryGiB: p.MemoryGiB, ComputeShare: p.Slices / p.Of, PerGPU: p.PerGPU,
			})
		}
		slices.SortFunc(m.MIG, func(a, b MIGProfile) int {
			return cmp.Or(cmp.Compare(a.MemoryGiB, b.MemoryGiB), cmp.Compare(a.ComputeShare, b.ComputeShare))
		})
		list = append(list, m)
	}
	return list, nil
}

var (
	nameSeparators = regexp.MustCompile(`[\s_-]+`)
	// nameSuffix is what the GPU operator adds to the node label of shared and
	// split GPUs.
	nameSuffix = regexp.MustCompile(`-(shared|mig-[0-9]+g\.[0-9]+gb.*)$`)
)

// modelName returns the name in lower case, with hyphens, and without the brand
// and the suffixes of shared and split GPUs: NVIDIA A100-SXM4-80GB becomes
// a100-sxm4-80gb.
func modelName(name string) string {
	name = strings.Trim(nameSeparators.ReplaceAllString(strings.ToLower(name), "-"), "-")
	for _, brand := range []string{"nvidia-", "tesla-"} {
		name = strings.TrimPrefix(name, brand)
	}
	for nameSuffix.MatchString(name) {
		name = nameSuffix.ReplaceAllString(name, "")
	}
	return name
}

// ModelOf finds the model by the name the DCGM exporter, the node label or a
// price list gives it. A name that fits several models, such as A100 without
// its memory, and that of a virtual GPU, are unknown.
func ModelOf(name string) (Model, bool) {
	name = modelName(name)
	for _, m := range models {
		if m.Key == name || m.names.MatchString(name) {
			m.MIG = slices.Clone(m.MIG)
			return m, true
		}
	}
	return Model{}, false
}

// ModelKey returns the key of a known model, and otherwise the name in the form
// spec.pricing.gpus has it, so that an unknown model can have a price too.
func ModelKey(name string) string {
	if m, ok := ModelOf(name); ok {
		return m.Key
	}
	return modelName(name)
}

// profile finds a MIG profile by its name.
func (m Model) profile(name string) (MIGProfile, bool) {
	i := slices.IndexFunc(m.MIG, func(p MIGProfile) bool { return p.Name == name })
	if i < 0 {
		return MIGProfile{}, false
	}
	return m.MIG[i], true
}

// speedRatio is how many times as long the work of m can take on to: the larger
// ratio of the FP32 throughput and of the memory bandwidth, from the fastest
// variant of m to the slowest one of to. It returns false when one is unknown.
func (m Model) speedRatio(to Model) (float64, bool) {
	if m.FP32TFLOPS <= 0 || m.MemoryGBps <= 0 || to.slowestTFLOPS <= 0 || to.slowestGBps <= 0 {
		return 0, false
	}
	return max(m.FP32TFLOPS/to.slowestTFLOPS, m.MemoryGBps/to.slowestGBps), true
}
