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
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func allMachines() []Machine {
	var all []Machine
	for _, regions := range machines {
		for _, list := range regions {
			all = append(all, list...)
		}
	}
	return all
}

func TestMachines_Embedded(t *testing.T) {
	for provider, region := range defaultRegions {
		assert.NotEmpty(t, Machines(provider, region), provider)
	}
	for _, m := range allMachines() {
		assert.True(t, positive(m.PerHour) && m.GPUs > 0 && m.VCPU > 0 && m.MemoryGiB > 0, "%+v", m)
		assert.Equal(t, "USD", m.Currency)
		assert.Regexp(t, `^20\d\d-\d\d-\d\d$`, m.AsOf)
		assert.True(t, strings.HasPrefix(m.Reference, "https://"), m.Reference)
	}
}

// TestMachines_KnownPrices compares some prices with the public price pages.
func TestMachines_KnownPrices(t *testing.T) {
	for _, tt := range []struct {
		provider, region, name, model string
		gpus                          int32
		perHour                       float64
	}{
		{"aws", "us-east-1", "p4de.24xlarge", "a100-80gb", 8, 27.44705},
		{"aws", "us-east-1", "g6.xlarge", "l4", 1, 0.8048},
		{"azure", "eastus", "Standard_NC24ads_A100_v4", "a100-80gb", 1, 3.673},
		{"gcp", "us-central1", "a2-ultragpu-1g", "a100-80gb", 1, 5.06879789},
	} {
		price, ok := PriceNode(Node{Provider: tt.provider, Region: tt.region, InstanceType: tt.name}, nil, Prices{})
		require.True(t, ok, tt.name)
		assert.Equal(t, BasisMachineType, price.Basis)
		assert.InDelta(t, tt.perHour, price.PerHour, 1e-9)
		assert.Equal(t, tt.model, price.Machine.Model)
		assert.Equal(t, tt.gpus, price.Machine.GPUs)
	}
}

func TestMachines(t *testing.T) {
	list := Machines(" AWS", "US-East-1")
	require.NotEmpty(t, list)
	assert.True(t, slices.IsSortedFunc(list, func(a, b Machine) int {
		if a.PerHour < b.PerHour {
			return -1
		}
		return 1
	}))
	for _, m := range list {
		assert.Equal(t, "us-east-1", m.Region)
	}
	list[0].PerHour = 0
	assert.NotZero(t, Machines("aws", "us-east-1")[0].PerHour, "the table must not change")

	assert.Empty(t, Machines("aws", "no-such-region"))
	assert.Empty(t, Machines("aws", ""), "a missing region is not replaced by another")
	assert.Empty(t, Machines("", "us-east-1"))
	assert.Empty(t, Machines("azure", "us-east-1"))
}

// TestPriceNode_FindsItself looks every machine up by its type, and by its size
// when the type is not known.
func TestPriceNode_FindsItself(t *testing.T) {
	for _, m := range allMachines() {
		n := Node{Provider: m.Provider, Region: m.Region, InstanceType: m.Type, Model: m.Model, GPUs: m.GPUs, VCPU: m.VCPU, MemoryGiB: m.MemoryGiB}
		price, ok := PriceNode(n, nil, Prices{})
		require.True(t, ok)
		assert.Equal(t, NodePrice{m.PerHour, BasisMachineType, "USD", m}, price)

		// The memory a node reports is below that of its type.
		n.InstanceType, n.MemoryGiB = "", 0.97*m.MemoryGiB
		price, ok = PriceNode(n, nil, Prices{})
		require.True(t, ok)
		assert.Equal(t, BasisEstimated, price.Basis)
		assert.LessOrEqual(t, price.PerHour, m.PerHour, "%s in %s", m.Type, m.Region)
		assert.Equal(t, []any{m.Region, m.Model, m.GPUs, m.VCPU}, []any{price.Machine.Region, price.Machine.Model, price.Machine.GPUs, price.Machine.VCPU})
		assert.InDelta(t, m.MemoryGiB, price.Machine.MemoryGiB, 0.02*m.MemoryGiB)
	}
}

func TestPriceNode_Unknown(t *testing.T) {
	node := Node{Provider: "aws", Region: "us-east-1", Model: "a100-80gb", GPUs: 8, VCPU: 96, MemoryGiB: 1100}
	for name, change := range map[string]func(*Node){
		"provider": func(n *Node) { n.Provider = "" },
		"region":   func(n *Node) { n.Region = "" },
		// Not replaced by an estimate: it can have a part of a GPU only.
		"machine type":              func(n *Node) { n.InstanceType = "g6f.xlarge" },
		"machine type of a region":  func(n *Node) { n.InstanceType, n.Region = "p4de.24xlarge", "sa-east-1" },
		"machine type of a cloud":   func(n *Node) { n.InstanceType = "a2-ultragpu-8g" },
		"model":                     func(n *Node) { n.Model = "" },
		"other model":               func(n *Node) { n.Model = "a40" },
		"number of GPUs":            func(n *Node) { n.GPUs = 0 },
		"number of GPUs not listed": func(n *Node) { n.GPUs = 3 },
	} {
		t.Run(name, func(t *testing.T) {
			n := node
			change(&n)
			price, ok := PriceNode(n, nil, Prices{})
			assert.False(t, ok, "%+v", price)
		})
	}
	_, ok := PriceNode(node, nil, Prices{})
	assert.True(t, ok)
}

func TestPriceNode_Estimated(t *testing.T) {
	price := func(vcpu, memory float64) (string, bool) {
		p, ok := PriceNode(Node{Provider: "aws", Region: "us-east-1", Model: "l4", GPUs: 1, VCPU: vcpu, MemoryGiB: memory}, nil, Prices{})
		return p.Machine.Type, ok
	}
	for _, tt := range []struct {
		vcpu, memory float64
		want         string
	}{
		{0, 0, "g6.xlarge"},
		{4, 0, "g6.xlarge"},
		{16, 60, "g6.4xlarge"},
		{16, 120, "gr6.4xlarge"},
		{5.9, 16, "g6.2xlarge"},
		{96, 16, "g6.16xlarge"}, // 1.5 times the CPUs
	} {
		got, ok := price(tt.vcpu, tt.memory)
		assert.True(t, ok)
		assert.Equal(t, tt.want, got, "%v CPUs, %v GiB", tt.vcpu, tt.memory)
	}
	_, ok := price(97, 16)
	assert.False(t, ok, "more than 1.5 times the CPUs")
	_, ok = price(2.6, 16)
	assert.False(t, ok, "a part of a machine")
}

func TestPriceNode_Own(t *testing.T) {
	cpu, memory, free := 0.03, 0.004, 0.0
	unit := Prices{CPUPricePerCoreHour: &cpu, MemPricePerGiBHour: &memory, Currency: "EUR"}
	node := Node{Provider: "aws", Region: "us-east-1", InstanceType: "p4de.24xlarge", Model: "a100-80gb", GPUs: 8, VCPU: 96, MemoryGiB: 1000}
	own := GPUPrices{"a100-80gb": 1.5}

	price, ok := PriceNode(node, own, unit)
	require.True(t, ok)
	assert.Equal(t, BasisOwn, price.Basis)
	assert.Equal(t, "EUR", price.Currency)
	assert.InDelta(t, 8*1.5+96*0.03+1000*0.004, price.PerHour, 1e-9)

	onPremises := node
	onPremises.Provider, onPremises.Region, onPremises.InstanceType = "", "", ""
	price, ok = PriceNode(onPremises, own, Prices{CPUPricePerCoreHour: &free, MemPricePerGiBHour: &free})
	require.True(t, ok, "own prices need no provider, and CPU and memory can be free")
	assert.InDelta(t, 12, price.PerHour, 1e-9)

	t.Run("not complete", func(t *testing.T) {
		for name, change := range map[string]func(*Node, *Prices){
			"GPUs":         func(n *Node, _ *Prices) { n.GPUs = 0 },
			"CPUs":         func(n *Node, _ *Prices) { n.VCPU = 0 },
			"memory":       func(n *Node, _ *Prices) { n.MemoryGiB = math.NaN() },
			"CPU price":    func(_ *Node, p *Prices) { p.CPUPricePerCoreHour = nil },
			"memory price": func(_ *Node, p *Prices) { p.MemPricePerGiBHour = nil },
		} {
			n, p := node, unit
			change(&n, &p)
			_, ok := PriceNode(n, own, p)
			assert.False(t, ok, "%s: the list price must not be mixed with own prices", name)
		}
	})
	t.Run("not a price", func(t *testing.T) {
		for _, v := range []float64{0, -1, math.NaN(), math.Inf(1)} {
			price, ok := PriceNode(node, GPUPrices{"a100-80gb": v}, unit)
			require.True(t, ok)
			assert.Equal(t, BasisMachineType, price.Basis, "%v", v)
		}
		price, ok := PriceNode(node, GPUPrices{"l4": 1}, unit)
		require.True(t, ok)
		assert.Equal(t, BasisMachineType, price.Basis, "the price of another model")
	})
}

func TestLoadMachines_Errors(t *testing.T) {
	const size = `{"provider":"aws","type":"a","model":"t4","gpus":1,"vcpu":4,"memoryGiB":16}`
	price := func(perHour string) string {
		return `{"provider":"aws","region":"r","currency":"USD","perHour":{` + perHour + `}}`
	}
	for name, tt := range map[string]struct{ sizes, prices, want string }{
		"duplicate machine": {size + "," + size, "", "duplicate aws machine a"},
		"duplicate region":  {size, price(`"a":1`) + "," + price(`"a":1`), "duplicate aws region r"},
		"no size":           {size, price(`"b":1`), "b has a price but no size"},
		"zero":              {size, price(`"a":0`), "a has the price 0 in r"},
		"negative":          {size, price(`"a":-1`), "a has the price -1 in r"},
		"no JSON":           {"x", "", "invalid character"},
	} {
		t.Run(name, func(t *testing.T) {
			data := []byte(`{"machines":[` + tt.sizes + `],"prices":[` + tt.prices + `]}`)
			_, err := loadMachines(data)
			require.ErrorContains(t, err, tt.want)
			assert.Panics(t, func() { mustLoadMachines(data) })
		})
	}
}

// TestFillFromConfig_GPUs: GPU prices don't change those of CPU and memory.
func TestFillFromConfig_GPUs(t *testing.T) {
	openCost := func() (UnitPrice, error) {
		return UnitPrice{CPUPerCoreHour: 0.05, MemoryPerGiBHour: 0.006, Source: SourceOpenCost}, nil
	}
	for _, cfg := range []autoscalingv1alpha1.PricingConfig{
		{},
		{Provider: "aws"},
		{Provider: "azure", Region: "westeurope", MemoryPerGiBHour: "0.004"},
		{CPUPerCoreHour: "0.03", MemoryPerGiBHour: "0.004"},
		{Source: autoscalingv1alpha1.PricingSourceOpenCost},
	} {
		var before, after Prices
		before.FillFromConfig(&cfg, openCost)
		cfg.GPUs = []autoscalingv1alpha1.GPUPrice{{Model: "l4", PerHour: "0.4"}, {Model: "t4", PerHour: "x"}}
		after.FillFromConfig(&cfg, openCost)
		assert.Equal(t, before, after)
	}
}
