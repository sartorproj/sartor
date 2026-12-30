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

package main

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/gpu"
)

func TestGPUMachines(t *testing.T) {
	seen := map[string]bool{}
	for _, m := range gpuMachines {
		assert.False(t, seen[m.Provider+m.Type], "%s is listed twice", m.Type)
		seen[m.Provider+m.Type] = true
		assert.True(t, m.GPUs >= 1 && m.GPUs == math.Trunc(m.GPUs), "%s has part of a GPU", m.Type)
		assert.Positive(t, m.VCPU, m.Type)
		assert.Positive(t, m.MemoryGiB, m.Type)
		model, ok := gpu.ModelOf(m.Model)
		assert.True(t, ok, "%s has the unknown model %s", m.Type, m.Model)
		assert.Equal(t, model.Key, m.Model, m.Type)
	}
	for _, p := range providers {
		assert.NotEmpty(t, gpuTypes(p.name), p.name)
	}
	_, err := parseGPUMachines("provider,type,model,gpus,vcpu,memoryGiB\naws,a,t4,one,4,16\n")
	require.ErrorContains(t, err, "a: ")
	_, err = parseGPUMachines("provider,type\naws,a\n")
	require.Error(t, err)
	assert.Panics(t, func() { mustParseGPUMachines("a,b") })
}

func TestParseAWS_GPUs(t *testing.T) {
	line := func(price, status, option string) string {
		return `"A","OnDemand","Hrs","` + price + `","USD","p5.48xlarge","192","2048 GiB","Shared","Linux",` +
			`"RunInstances","` + status + `","NA","` + option + `","8"` + "\n"
	}
	header := strings.Replace(awsHeader, `"MarketOption"`, `"MarketOption","GPU"`, 1)
	got, err := parseAWS(strings.NewReader(header+
		line("55.04", "Used", "OnDemand")+
		line("0.0000000000", "Used", "CapacityBlock")+
		line("0.0000000000", "AllocatedCapacityReservation", "OnDemand")), []string{"p5.48xlarge"})
	require.NoError(t, err)
	want := []machine{{Type: "p5.48xlarge", VCPU: 192, MemoryGiB: 2048, PerHour: 55.04, GPUs: 8}}
	assert.Equal(t, want, got, "a capacity block has the price 0 and must not be used")
}

func TestParseAzure_GPUs(t *testing.T) {
	const sku = "Standard_NC24ads_A100_v4"
	item := azureItem{
		CurrencyCode: "USD", RetailPrice: 3.673, ArmRegionName: "eastus", ArmSkuName: sku, SkuName: "NC24ads A100 v4",
		ProductName: "Virtual Machines NCads A100 v4 Series", UnitOfMeasure: "1 Hour", Type: "Consumption",
	}
	other := item
	other.ArmSkuName, other.RetailPrice = "Standard_NC24s_v3", 12
	got, err := parseAzure([]azureItem{item, other}, azureGPUs, []string{sku}, time.Now())
	require.NoError(t, err)
	assert.Equal(t, []regionPrices{{
		region: "eastus", source: azureURL(azureGPUs, "eastus"),
		machines: []machine{{Type: sku, VCPU: 24, MemoryGiB: 220, PerHour: 3.673, GPUs: 1}},
	}}, got)
}

// gcpGPUTable is a price table of us-central1 for machines with GPUs.
func gcpGPUTable(components, price string) string {
	return `[[["Machine type"],["GPU"],["Components"],["Price (USD)"],["Current Spot pricing (USD)"]],` +
		`[[["a2-ultragpu-1g"],["Nvidia A100"],["` + components + `"],["` + price + `"],["$2 / 1 hour"]],` +
		`[["other"],["Nvidia A100"],["?"],["$9 / 1 hour"],["$1 / 1 hour"]]],"Iowa (us-central1)",[3]]`
}

func TestParseGCP_GPUs(t *testing.T) {
	const components = "GPUs: 1vCPUs: 12Memory: 1,170GBSSD: 275 GiB"
	parse := func(tables ...string) ([]regionPrices, error) {
		return parseGCP(gcpPage(tables...), gcpGPUPricePage, []string{"a2-ultragpu-1g"}, parseGCPGPUTable)
	}
	got, err := parse(
		gcpGPUTable(components, "$5.07 / 1 hour"),
		gcpGPUTable(components, "$3700 / 1 month"),
		gcpGPUTable("GPUs: 1 vCPUs: 12 Memory: 1170 GiB", "$5.07 / 1 hour"),
		strings.ReplaceAll(gcpGPUTable(components, "$2.4 / 1 hour"), "Price (USD)", "DWS Flex-start price (USD)"),
	)
	require.NoError(t, err)
	assert.Equal(t, []regionPrices{{
		region: "us-central1", source: gcpGPUPricePage,
		machines: []machine{{Type: "a2-ultragpu-1g", VCPU: 12, MemoryGiB: 1170, PerHour: 5.07, GPUs: 1}},
	}}, got)

	got, err = parse(gcpGPUTable(components, "N/A"))
	require.NoError(t, err)
	assert.Empty(t, got, "a machine without a price is left out")

	_, err = parse(gcpGPUTable("one GPU", "$5.07 / 1 hour"))
	require.ErrorContains(t, err, `components "one GPU"`)
	_, err = parse(gcpGPUTable(components, "$5..07 / 1 hour"))
	require.ErrorContains(t, err, "a2-ultragpu-1g")
}

func TestBuildGPUPrices(t *testing.T) {
	good := machine{Type: "g6.xlarge", VCPU: 4, MemoryGiB: 16, GPUs: 1, PerHour: 0.8}
	change := func(f func(*machine)) machine {
		m := good
		f(&m)
		return m
	}
	rows, err := buildGPUPrices("aws", []regionPrices{
		{region: "us-west-2", source: "b", machines: []machine{change(func(m *machine) { m.GPUs = 0 })}},
		{region: "nowhere", source: "c", machines: []machine{{Type: "m7i.xlarge", VCPU: 4, MemoryGiB: 16, PerHour: 0.2}}},
		{region: "us-east-1", source: "a", machines: []machine{good}},
	}, "2026-12-01")
	require.NoError(t, err)
	assert.Equal(t, []gpuPrices{
		{"aws", "us-east-1", "USD", "2026-12-01", "a", map[string]float64{"g6.xlarge": 0.8}},
		{"aws", "us-west-2", "USD", "2026-12-01", "b", map[string]float64{"g6.xlarge": 0.8}},
	}, rows)

	data, err := encodeGPUs(rows)
	require.NoError(t, err)
	assert.Equal(t, `{"machines": [
{"provider":"aws","type":"g6.xlarge","model":"l4","gpus":1,"vcpu":4,"memoryGiB":16}
],
"prices": [
{"provider":"aws","region":"us-east-1","currency":"USD","asOf":"2026-12-01","source":"a","perHour":{"g6.xlarge":0.8}},
{"provider":"aws","region":"us-west-2","currency":"USD","asOf":"2026-12-01","source":"b","perHour":{"g6.xlarge":0.8}}
]}
`, string(data))

	for name, m := range map[string]machine{
		"no price": change(func(m *machine) { m.PerHour = 0 }),
		"NaN":      change(func(m *machine) { m.PerHour = math.NaN() }),
		"GPUs":     change(func(m *machine) { m.GPUs = 2 }),
		"vCPUs":    change(func(m *machine) { m.VCPU = 8 }),
		"memory":   change(func(m *machine) { m.MemoryGiB = 32 }),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := buildGPUPrices("aws", []regionPrices{{region: "us-east-1", machines: []machine{m}}}, "")
			assert.ErrorContains(t, err, "g6.xlarge in us-east-1")
		})
	}
}
