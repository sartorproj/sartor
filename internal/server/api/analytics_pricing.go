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

package api

import (
	"errors"
	"net/url"
	"strings"

	"github.com/sartorproj/sartor/internal/pricing"
)

// SavingsPricing echoes the prices used for the cost figures.
type SavingsPricing struct {
	CPUPricePerCoreHour *float64 `json:"cpuPricePerCoreHour,omitempty"`
	MemPricePerGiBHour  *float64 `json:"memPricePerGiBHour,omitempty"`
	// Source is static when a price comes from the built-in tables, and
	// override when all prices were given in the request.
	Source string `json:"source,omitempty"`
	// Provider, Region, Currency and AsOf describe the built-in price; they
	// are absent when none is used.
	Provider string `json:"provider,omitempty"`
	Region   string `json:"region,omitempty"`
	Currency string `json:"currency,omitempty"`
	AsOf     string `json:"asOf,omitempty"`
}

func (p SavingsPricing) priced() bool {
	return p.CPUPricePerCoreHour != nil || p.MemPricePerGiBHour != nil
}

func newCostSavings(reclaimablePerHour, increasePerHour float64) *CostSavings {
	netPerHour := reclaimablePerHour - increasePerHour
	return &CostSavings{
		ReclaimablePerHour:  reclaimablePerHour,
		IncreasePerHour:     increasePerHour,
		NetPerHour:          netPerHour,
		ReclaimablePerMonth: reclaimablePerHour * pricing.HoursPerMonth,
		IncreasePerMonth:    increasePerHour * pricing.HoursPerMonth,
		NetPerMonth:         netPerHour * pricing.HoursPerMonth,
	}
}

// parsePricing reads the optional price parameters. cpuPricePerCoreHour and
// memPricePerGiBHour each win over the built-in price of pricingProvider and
// pricingRegion.
func parsePricing(query url.Values) (SavingsPricing, error) {
	var out SavingsPricing
	var err error
	if out.CPUPricePerCoreHour, err = parsePrice(query, "cpuPricePerCoreHour"); err != nil {
		return SavingsPricing{}, err
	}
	if out.MemPricePerGiBHour, err = parsePrice(query, "memPricePerGiBHour"); err != nil {
		return SavingsPricing{}, err
	}
	builtin, err := parseBuiltinPrice(query)
	if err != nil {
		return SavingsPricing{}, err
	}
	if out.priced() {
		out.Source = pricing.SourceOverride
	}
	if builtin == nil || (out.CPUPricePerCoreHour != nil && out.MemPricePerGiBHour != nil) {
		return out, nil
	}
	if out.CPUPricePerCoreHour == nil {
		out.CPUPricePerCoreHour = &builtin.CPUPerCoreHour
	}
	if out.MemPricePerGiBHour == nil {
		out.MemPricePerGiBHour = &builtin.MemoryPerGiBHour
	}
	out.Source = builtin.Source
	out.Provider, out.Region = builtin.Provider, builtin.Region
	out.Currency, out.AsOf = builtin.Currency, builtin.AsOf
	return out, nil
}

// parseBuiltinPrice looks up the built-in price of pricingProvider in
// pricingRegion, or in the provider's default region without one. It returns
// nil without a pricingProvider.
func parseBuiltinPrice(query url.Values) (*pricing.UnitPrice, error) {
	provider, hasProvider, err := singleParam(query, "pricingProvider")
	if err != nil {
		return nil, err
	}
	region, hasRegion, err := singleParam(query, "pricingRegion")
	if err != nil {
		return nil, err
	}
	switch {
	case !hasProvider && !hasRegion:
		return nil, nil
	case !hasProvider:
		return nil, errors.New("pricingRegion needs pricingProvider")
	case hasRegion && strings.TrimSpace(region) == "":
		return nil, errors.New("invalid pricingRegion: must not be empty; leave it out to use the default region")
	}
	price, err := pricing.Lookup(provider, region)
	if err != nil {
		return nil, err
	}
	return &price, nil
}
