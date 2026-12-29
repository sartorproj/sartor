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

// Package pricing provides built-in unit prices of CPU and memory per cloud
// provider and region.
//
// The prices are public on-demand Linux list prices in prices.json, which
// hack/pricing generates from the providers' price lists. Nothing is fetched
// at runtime.
package pricing

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// HoursPerMonth converts an hourly price to a monthly one (365 x 24 / 12).
const HoursPerMonth = 730

// MaxPrice bounds a price given by the user, so that cost figures stay finite;
// JSON cannot encode infinite values.
const MaxPrice = 1e9

// Values of UnitPrice.Source.
const (
	// SourceStatic is a price of the built-in tables.
	SourceStatic = "static"
	// SourceOpenCost is an effective price derived from OpenCost allocations.
	SourceOpenCost = "opencost"
	// SourceOverride is a price given by the user.
	SourceOverride = "override"
)

// UnitPrice is the price of one CPU core and one GiB (2^30 bytes) of memory
// for one hour.
type UnitPrice struct {
	CPUPerCoreHour   float64
	MemoryPerGiBHour float64
	// Currency is an ISO 4217 code; the built-in prices are in USD.
	Currency string
	// Provider and Region are the normalized names, for example aws and
	// us-east-1.
	Provider, Region string
	// Source is the kind of source, for example SourceStatic.
	Source string
	// Reference is where the numbers come from: the URL of the published
	// price list for a built-in price.
	Reference string
	// AsOf is the day the price was read from Reference, as YYYY-MM-DD.
	AsOf string
}

// defaultRegions is the region Lookup uses when none is given. Its keys are
// the supported providers.
var defaultRegions = map[string]string{
	"aws":   "us-east-1",
	"azure": "eastus",
	"gcp":   "us-central1",
}

//go:embed prices.json
var pricesJSON []byte

// table holds the built-in prices by provider and region.
var table = mustLoad(pricesJSON)

func mustLoad(data []byte) map[string]map[string]UnitPrice {
	t, err := load(data)
	if err != nil {
		panic("pricing: invalid embedded prices.json: " + err.Error())
	}
	return t
}

func load(data []byte) (map[string]map[string]UnitPrice, error) {
	var file struct {
		Prices []struct {
			Provider         string  `json:"provider"`
			Region           string  `json:"region"`
			CPUPerCoreHour   float64 `json:"cpuPerCoreHour"`
			MemoryPerGiBHour float64 `json:"memoryPerGiBHour"`
			Currency         string  `json:"currency"`
			AsOf             string  `json:"asOf"`
			Source           string  `json:"source"`
		} `json:"prices"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	t := make(map[string]map[string]UnitPrice, len(defaultRegions))
	for _, p := range file.Prices {
		if t[p.Provider] == nil {
			t[p.Provider] = map[string]UnitPrice{}
		}
		if _, ok := t[p.Provider][p.Region]; ok {
			return nil, fmt.Errorf("duplicate %s region %s", p.Provider, p.Region)
		}
		t[p.Provider][p.Region] = UnitPrice{
			CPUPerCoreHour:   p.CPUPerCoreHour,
			MemoryPerGiBHour: p.MemoryPerGiBHour,
			Currency:         p.Currency,
			Provider:         p.Provider,
			Region:           p.Region,
			Source:           SourceStatic,
			Reference:        p.Source,
			AsOf:             p.AsOf,
		}
	}
	return t, nil
}

// Lookup returns the built-in price of a provider (aws, azure or gcp) in a
// region. An empty region selects the provider's default region: us-east-1,
// eastus or us-central1. Case and spaces are ignored, so the Azure display
// name "East US" works like eastus. The error for an unknown provider or
// region lists the valid values.
func Lookup(provider, region string) (UnitPrice, error) {
	name := normalize(provider)
	regions, ok := table[name]
	if !ok {
		return UnitPrice{}, fmt.Errorf("unknown pricing provider %q: must be one of %s",
			provider, strings.Join(slices.Sorted(maps.Keys(table)), ", "))
	}
	key := normalize(region)
	if key == "" {
		key = defaultRegions[name]
	}
	price, ok := regions[key]
	if !ok {
		return UnitPrice{}, fmt.Errorf("no built-in %s price for region %q: must be one of %s",
			name, region, strings.Join(slices.Sorted(maps.Keys(regions)), ", "))
	}
	return price, nil
}

// Providers returns the regions with a built-in price per provider, sorted.
func Providers() map[string][]string {
	out := make(map[string][]string, len(table))
	for provider, regions := range table {
		out[provider] = slices.Sorted(maps.Keys(regions))
	}
	return out
}

func normalize(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}
