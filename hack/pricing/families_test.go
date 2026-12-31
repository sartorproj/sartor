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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildFamilies(t *testing.T) {
	for _, tc := range []struct {
		name     string
		machines []machine
		want     map[string]float64
	}{
		{name: "nothing", want: map[string]float64{}},
		{
			name: "one price per size",
			machines: []machine{
				{Type: "m7i.large", PerHour: 0.1008}, {Type: "m7i.xlarge", PerHour: 0.2016},
				{Type: "m7i.metal-24xl", PerHour: 4.8384},
			},
			want: map[string]float64{"m7i.*": 0.2016},
		},
		{
			name: "a size with a price of its own, and no size",
			machines: []machine{
				{Type: "m7i.large", PerHour: 0.1}, {Type: "m7i.xlarge", PerHour: 0.2},
				{Type: "m7i.2xlarge", PerHour: 0.5}, {Type: "m7i.metal", PerHour: 7},
			},
			want: map[string]float64{"m7i.*": 0.2, "m7i.2xlarge": 0.5, "m7i.metal": 7},
		},
		{
			name:     "within one percent",
			machines: []machine{{Type: "m7i.large", PerHour: 0.1}, {Type: "m7i.xlarge", PerHour: 0.2019}},
			want:     map[string]float64{"m7i.*": 0.2},
		},
		{
			name:     "no price is right for most sizes",
			machines: []machine{{Type: "x9.large", PerHour: 0.1}, {Type: "x9.xlarge", PerHour: 0.3}},
			want:     map[string]float64{"x9.large": 0.1, "x9.xlarge": 0.3},
		},
		{name: "free", machines: []machine{{Type: "m7i.large"}}, want: map[string]float64{}},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, buildFamilies("aws", tc.machines)) })
	}
}

func TestParseGCPNodeTable(t *testing.T) {
	table := `[[["Machine type"],["Virtual CPUs"],["Memory"],["Default (USD)"],["CUD - 1 Year (USD)"]],` +
		`[[["n4-standard-4"],["4"],["16 GiB"],["$0.2 / 1 hour"],["$0.1 / 1 hour"]],` +
		`[["n1-standard-96 Skylake Platform only"],["96"],["360 GiB"],["$4.5 / 1 hour"],["$1 / 1 hour"]],` +
		`[["c3-node-176-352"],["176"],["352 GiB"],["$9 / 1 hour"],["$1 / 1 hour"]],` +
		`[["n4-highmem-4"],["4"],["32 GiB"],["-"],["$0.1 / 1 hour"]],` +
		`[["Custom vCPUs"],["1"],["-"],["$0.03 / 1 hour"],["$0.02 / 1 hour"]]],"Iowa (us-central1)",[3]]`
	got, err := parseGCP(gcpPage(table), gcpPricePage, nil, parseGCPNodeTable)
	require.NoError(t, err)
	assert.Equal(t, []regionPrices{{
		region: "us-central1", source: gcpPricePage,
		machines: []machine{{Type: "n4-standard-4", PerHour: 0.2}, {Type: "n1-standard-96", PerHour: 4.5}},
	}}, got)
}

func TestAzureNode(t *testing.T) {
	const usual, size = "Virtual Machines Easv5 Series", "Standard_E4as_v5"
	for _, tt := range []struct {
		product, size string
		price         float64
		want          bool
	}{
		{usual, size, 1, true},
		{usual, size, 0, false},
		{usual, "Easv5_Type1", 1, false},
		{"Easv5 Series CloudServices", size, 1, false},
		{"Dv3 Series Cloud Services", size, 1, false},
		{"Dasv5 Series Dedicated Host", size, 1, false},
	} {
		item := azureItem{ProductName: tt.product, ArmSkuName: tt.size, RetailPrice: tt.price}
		assert.Equal(t, tt.want, azureNode(item), tt)
	}
}
