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
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"slices"
)

// Machine is a machine type with GPUs and its on-demand list price.
type Machine struct {
	Provider, Region, Type string
	// Model is the key of the GPU model in internal/gpu, for example a100-80gb.
	Model           string
	GPUs            int32
	VCPU, MemoryGiB float64
	PerHour         float64
	Currency        string
	Reference, AsOf string
}

//go:embed gpu_machines.json
var machinesJSON []byte

// machines holds the GPU machines by provider and region, the cheapest first.
var machines = mustLoadMachines(machinesJSON)

func mustLoadMachines(data []byte) map[string]map[string][]Machine {
	t, err := loadMachines(data)
	if err != nil {
		panic("pricing: invalid embedded gpu_machines.json: " + err.Error())
	}
	return t
}

func loadMachines(data []byte) (map[string]map[string][]Machine, error) {
	type spec struct {
		Provider  string  `json:"provider"`
		Type      string  `json:"type"`
		Model     string  `json:"model"`
		GPUs      int32   `json:"gpus"`
		VCPU      float64 `json:"vcpu"`
		MemoryGiB float64 `json:"memoryGiB"`
	}
	var file struct {
		Machines []spec `json:"machines"`
		Prices   []struct {
			Provider string             `json:"provider"`
			Region   string             `json:"region"`
			Currency string             `json:"currency"`
			AsOf     string             `json:"asOf"`
			Source   string             `json:"source"`
			PerHour  map[string]float64 `json:"perHour"`
		} `json:"prices"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	specs := map[[2]string]spec{}
	for _, m := range file.Machines {
		key := [2]string{m.Provider, m.Type}
		if _, ok := specs[key]; ok {
			return nil, fmt.Errorf("duplicate %s machine %s", m.Provider, m.Type)
		}
		specs[key] = m
	}
	t := map[string]map[string][]Machine{}
	for _, p := range file.Prices {
		if t[p.Provider] == nil {
			t[p.Provider] = map[string][]Machine{}
		}
		if _, ok := t[p.Provider][p.Region]; ok {
			return nil, fmt.Errorf("duplicate %s region %s", p.Provider, p.Region)
		}
		list := make([]Machine, 0, len(p.PerHour))
		for name, perHour := range p.PerHour {
			m, ok := specs[[2]string{p.Provider, name}]
			if !ok {
				return nil, fmt.Errorf("%s machine %s has a price but no size", p.Provider, name)
			}
			if !positive(perHour) {
				return nil, fmt.Errorf("%s machine %s has the price %v in %s", p.Provider, name, perHour, p.Region)
			}
			list = append(list, Machine{
				Provider: p.Provider, Region: p.Region, Type: name,
				Model: m.Model, GPUs: m.GPUs, VCPU: m.VCPU, MemoryGiB: m.MemoryGiB,
				PerHour: perHour, Currency: p.Currency, Reference: p.Source, AsOf: p.AsOf,
			})
		}
		slices.SortFunc(list, func(a, b Machine) int {
			return cmp.Or(cmp.Compare(a.PerHour, b.PerHour), cmp.Compare(a.Type, b.Type))
		})
		t[p.Provider][p.Region] = list
	}
	return t, nil
}

// Machines returns the GPU machines with a price in the region, the cheapest
// first. It has none for an unknown provider or region, and never those of
// another region.
func Machines(provider, region string) []Machine {
	return slices.Clone(machines[normalize(provider)][normalize(region)])
}

// Node is what is known about a node to price; zero values are unknown.
type Node struct {
	Provider, Region, InstanceType string
	// Model is the key of the GPU model.
	Model           string
	GPUs            int32
	VCPU, MemoryGiB float64
}

// GPUPrices are the prices per GPU and hour of spec.pricing.gpus, by model key.
type GPUPrices map[string]float64

// Of returns the price of a model; false without a price above zero.
func (g GPUPrices) Of(model string) (float64, bool) {
	price, ok := g[model]
	return price, ok && positive(price)
}

// Values of NodePrice.Basis.
const (
	// BasisOwn is spec.pricing.gpus times the GPUs, plus CPU and memory.
	BasisOwn = "own"
	// BasisMachineType is the list price of the node's machine type.
	BasisMachineType = "machineType"
	// BasisEstimated is the list price of the machine with the same GPU model
	// and number of GPUs whose CPUs, and then memory, are closest.
	BasisEstimated = "estimated"
)

// maxCPURatio is how far the CPUs of a node may be from those of an estimated
// machine. Beyond it the node is another kind of machine, for example one that
// has only a part of a GPU, whose price would be far lower.
const maxCPURatio = 1.5

// NodePrice is the price of a whole node.
type NodePrice struct {
	PerHour float64
	Basis   string
	// Currency is empty when all prices were given by the user.
	Currency string
	// Machine is empty with BasisOwn.
	Machine Machine
}

// PriceNode prices a node with the first basis that applies, in the order
// above. unit prices CPU and memory for BasisOwn. It returns false when
// something it needs is unknown, and for a machine type without a built-in
// price: that is never replaced by an estimate.
func PriceNode(n Node, own GPUPrices, unit Prices) (NodePrice, bool) {
	if perGPU, ok := own.Of(n.Model); ok {
		if n.GPUs <= 0 || !positive(n.VCPU) || !positive(n.MemoryGiB) || !unit.complete() {
			return NodePrice{}, false
		}
		perHour := float64(n.GPUs)*perGPU + n.VCPU**unit.CPUPricePerCoreHour + n.MemoryGiB**unit.MemPricePerGiBHour
		return NodePrice{PerHour: perHour, Basis: BasisOwn, Currency: unit.Currency}, positive(perHour)
	}
	list := machines[normalize(n.Provider)][normalize(n.Region)]
	if n.InstanceType != "" {
		i := slices.IndexFunc(list, func(m Machine) bool { return normalize(m.Type) == normalize(n.InstanceType) })
		if i < 0 {
			return NodePrice{}, false
		}
		return NodePrice{PerHour: list[i].PerHour, Basis: BasisMachineType, Currency: list[i].Currency, Machine: list[i]}, true
	}
	m, ok := closestMachine(list, n)
	return NodePrice{PerHour: m.PerHour, Basis: BasisEstimated, Currency: m.Currency, Machine: m}, ok
}

// closestMachine expects list sorted by price: of two equally close machines it
// returns the cheaper one.
func closestMachine(list []Machine, n Node) (Machine, bool) {
	var best Machine
	var distance [2]float64
	for _, m := range list {
		if m.Model != n.Model || m.GPUs != n.GPUs {
			continue
		}
		d := [2]float64{ratio(m.VCPU, n.VCPU), ratio(m.MemoryGiB, n.MemoryGiB)}
		if d[0] > maxCPURatio {
			continue
		}
		if best.Type == "" || slices.Compare(d[:], distance[:]) < 0 {
			best, distance = m, d
		}
	}
	return best, best.Type != ""
}

// ratio is how many times the larger value is the smaller one; 1 when one is
// unknown.
func ratio(a, b float64) float64 {
	if !positive(a) || !positive(b) {
		return 1
	}
	return max(a/b, b/a)
}

// positive also rejects NaN and infinite values.
func positive(v float64) bool {
	return v > 0 && !math.IsInf(v, 0)
}
