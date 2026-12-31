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
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

const azurePrices = "https://prices.azure.com/api/retail/prices"

// azureSizes are the vCPUs and GiB of the machine types, which the price API
// does not return. Source: the size tables of the Dlsv6, Dsv6 and Esv6 series
// on https://learn.microsoft.com/azure/virtual-machines/sizes/overview.
var azureSizes = map[string]machine{
	"Standard_D4ls_v6": {VCPU: 4, MemoryGiB: 8},
	"Standard_D4s_v6":  {VCPU: 4, MemoryGiB: 16},
	"Standard_E4s_v6":  {VCPU: 4, MemoryGiB: 32},
}

// azureSize returns the size of a machine type of azureSizes or gpuMachines.
func azureSize(name string) (machine, bool) {
	if size, ok := azureSizes[name]; ok {
		return size, true
	}
	for _, m := range gpuMachines {
		if m.Provider == "azure" && m.Type == name {
			return machine{VCPU: m.VCPU, MemoryGiB: m.MemoryGiB, GPUs: m.GPUs}, true
		}
	}
	return machine{}, false
}

// azureItem is one price of the Azure Retail Prices API.
type azureItem struct {
	CurrencyCode       string    `json:"currencyCode"`
	RetailPrice        float64   `json:"retailPrice"`
	ArmRegionName      string    `json:"armRegionName"`
	ArmSkuName         string    `json:"armSkuName"`
	SkuName            string    `json:"skuName"`
	ProductName        string    `json:"productName"`
	UnitOfMeasure      string    `json:"unitOfMeasure"`
	Type               string    `json:"type"`
	EffectiveStartDate time.Time `json:"effectiveStartDate"`
}

// azureGPUs selects the sizes of the N families, which have GPUs. A filter with
// the name of each size is too long for the API.
const azureGPUs = "startswith(armSkuName, 'Standard_N')"

// azureNames selects the machine types.
func azureNames(types []string) string {
	skus := make([]string, 0, len(types))
	for _, t := range types {
		skus = append(skus, "armSkuName eq '"+t+"'")
	}
	return "(" + strings.Join(skus, " or ") + ")"
}

// azureURL returns the query for the prices of the selected machine types, in
// one region or, without one, in all regions.
func azureURL(selected, region string) string {
	filter := "serviceName eq 'Virtual Machines' and priceType eq 'Consumption' and " + selected
	if region != "" {
		filter = "armRegionName eq '" + region + "' and " + filter
	}
	return azurePrices + "?" + url.Values{"$filter": {filter}}.Encode()
}

func fetchAzure(ctx context.Context, types []string) ([]regionPrices, error) {
	return fetchAzurePrices(ctx, azureNames(types), types)
}

// fetchAzureGPUs reads the prices of the machine types with GPUs.
func fetchAzureGPUs(ctx context.Context, types []string) ([]regionPrices, error) {
	return fetchAzurePrices(ctx, azureGPUs, types)
}

func fetchAzurePrices(ctx context.Context, selected string, types []string) ([]regionPrices, error) {
	items, err := fetchAzureItems(ctx, selected)
	if err != nil {
		return nil, err
	}
	return parseAzure(items, selected, types, time.Now())
}

func fetchAzureItems(ctx context.Context, selected string) ([]azureItem, error) {
	var items []azureItem
	for next := azureURL(selected, ""); next != ""; {
		var page struct {
			Items        []azureItem `json:"Items"`
			NextPageLink string      `json:"NextPageLink"`
		}
		if err := getJSON(ctx, next, &page); err != nil {
			return nil, err
		}
		items = append(items, page.Items...)
		next = page.NextPageLink
	}
	return items, nil
}

// azureKey is a machine type in a region.
type azureKey struct{ region, sku string }

// currentAzure returns the pay-as-you-go Linux prices in effect at now, of the
// items keep selects.
func currentAzure(items []azureItem, keep func(azureItem) bool, now time.Time) (map[azureKey]azureItem, error) {
	current := map[azureKey]azureItem{}
	var several []error
	for _, item := range items {
		if !keep(item) || !azureOnDemandLinux(item) || item.EffectiveStartDate.After(now) {
			continue
		}
		k := azureKey{item.ArmRegionName, item.ArmSkuName}
		old, ok := current[k]
		switch {
		case ok && old.EffectiveStartDate.Equal(item.EffectiveStartDate) && old.RetailPrice != item.RetailPrice:
			several = append(several, fmt.Errorf("several pay-as-you-go prices for %s in %s", k.sku, k.region))
		case !ok || item.EffectiveStartDate.After(old.EffectiveStartDate):
			current[k] = item
		}
	}
	return current, errors.Join(several...)
}

// parseAzure keeps the pay-as-you-go Linux price of each machine type and
// region that is in effect at now.
func parseAzure(items []azureItem, selected string, types []string, now time.Time) ([]regionPrices, error) {
	current, err := currentAzure(items, func(i azureItem) bool { return slices.Contains(types, i.ArmSkuName) }, now)
	if err != nil {
		return nil, err
	}
	regions := map[string]bool{}
	for k := range current {
		regions[k.region] = true
	}
	out := make([]regionPrices, 0, len(regions))
	for region := range regions {
		r := regionPrices{region: region, source: azureURL(selected, region)}
		for _, t := range types {
			item, ok := current[azureKey{region, t}]
			if !ok {
				continue
			}
			size, ok := azureSize(t)
			if !ok {
				return nil, fmt.Errorf("the size of %s is not known", t)
			}
			size.Type, size.PerHour = t, item.RetailPrice
			r.machines = append(r.machines, size)
		}
		out = append(out, r)
	}
	return out, nil
}

func azureOnDemandLinux(item azureItem) bool {
	return item.Type == "Consumption" &&
		item.CurrencyCode == currencyUSD &&
		item.UnitOfMeasure == "1 Hour" &&
		item.ArmRegionName != "" &&
		!strings.Contains(item.ProductName, "Windows") &&
		!strings.HasSuffix(item.ProductName, " Win") &&
		!strings.Contains(item.SkuName, "Spot") &&
		!strings.Contains(item.SkuName, "Low Priority")
}
