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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/pricing"
)

var testTypes = []string{"small", "medium", "large"}

// testMachines cost exactly 0.03 per vCPU and 0.004 per GiB.
func testMachines() []machine {
	return []machine{
		{Type: "large", VCPU: 4, MemoryGiB: 32, PerHour: 0.248},
		{Type: "small", VCPU: 4, MemoryGiB: 8, PerHour: 0.152},
		{Type: "medium", VCPU: 4, MemoryGiB: 16, PerHour: 0.184},
	}
}

func TestFit(t *testing.T) {
	cpu, memory, err := fit(testMachines())
	require.NoError(t, err)
	assert.InDelta(t, 0.03, cpu, 1e-9)
	assert.InDelta(t, 0.004, memory, 1e-9)
}

func TestFit_Errors(t *testing.T) {
	sameShape := []machine{{VCPU: 2, MemoryGiB: 8, PerHour: 0.1}, {VCPU: 4, MemoryGiB: 16, PerHour: 0.2}}
	_, _, err := fit(sameShape)
	require.ErrorContains(t, err, "do not differ in memory per vCPU")

	cheaperWithMemory := testMachines()
	cheaperWithMemory[0].PerHour = 0.1
	_, _, err = fit(cheaperWithMemory)
	require.ErrorContains(t, err, "the fit gives")

	inconsistent := testMachines()
	inconsistent[2].PerHour *= 2
	_, _, err = fit(inconsistent)
	require.ErrorContains(t, err, "off a list price")
}

func TestBuildRows(t *testing.T) {
	p := provider{name: "example", machines: testTypes}
	rows, skipped := buildRows(p, []regionPrices{
		{region: "region-c", source: "https://example.com/c", machines: testMachines()[:1]},
		{region: "region-b", source: "https://example.com/b", machines: testMachines()},
		{region: "region-a", source: "https://example.com/a", machines: testMachines()},
	}, "2026-12-01")

	assert.Equal(t, []string{"region-c: no price for small, medium"}, skipped)
	require.Len(t, rows, 2)
	assert.Equal(t, "region-a", rows[0].Region)
	assert.Equal(t, "https://example.com/a", rows[0].Source)
	assert.Equal(t, "2026-12-01", rows[0].AsOf)
	assert.Equal(t, "small", rows[0].Machines[0].Type, "machines in the order of the provider")

	data, err := encode(rows)
	require.NoError(t, err)
	var decoded struct{ Prices []price }
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, rows, decoded.Prices)
}

func TestGet(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, userAgent, r.UserAgent())
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		if calls++; calls == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"value": 1}`))
	}))
	defer server.Close()

	var got struct{ Value int }
	require.NoError(t, getJSON(context.Background(), server.URL, &got))
	assert.Equal(t, 1, got.Value)
	assert.Equal(t, 2, calls)

	_, err := get(context.Background(), server.URL+"/missing")
	assert.ErrorContains(t, err, "404")
}

// TestCommittedPrices checks that every row of prices.json follows from the
// list prices next to it, so no unit price is edited by hand.
func TestCommittedPrices(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "internal", "pricing", "prices.json"))
	require.NoError(t, err)
	var file struct{ Prices []price }
	require.NoError(t, json.Unmarshal(data, &file))

	types := map[string][]string{}
	for _, p := range providers {
		types[p.name] = p.machines
	}
	for _, row := range file.Prices {
		name := row.Provider + "/" + row.Region
		assert.Empty(t, missingTypes(types[row.Provider], row.Machines), name)
		cpu, memory, err := fit(row.Machines)
		require.NoError(t, err, name)
		got, err := pricing.Lookup(row.Provider, row.Region)
		require.NoError(t, err, name)
		assert.InDelta(t, cpu, got.CPUPerCoreHour, 1e-9, name)
		assert.InDelta(t, memory, got.MemoryPerGiBHour, 1e-9, name)
	}
	encoded, err := encode(file.Prices)
	require.NoError(t, err)
	assert.Equal(t, string(encoded), string(data), "prices.json is formatted by the generator")
}
