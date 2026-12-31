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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const awsHeader = `"FormatVersion","v1.0"
"Publication Date","2026-12-01T00:00:00Z"
"SKU","TermType","Unit","PricePerUnit","Currency","Instance Type","vCPU","Memory","Tenancy","Operating System",` +
	`"operation","CapacityStatus","Pre Installed S/W","MarketOption"
`

func awsLine(termType, price, instance, tenancy, system string) string {
	return `"A","` + termType + `","Hrs","` + price + `","USD","` + instance + `","4","16 GiB",` +
		`"` + tenancy + `","` + system + `","RunInstances","Used","NA","OnDemand"` + "\n"
}

func TestParseAWS(t *testing.T) {
	list := awsHeader +
		awsLine("OnDemand", "0.2000000000", "medium", "Shared", "Linux") +
		awsLine("Reserved", "0.1000000000", "medium", "Shared", "Linux") +
		awsLine("OnDemand", "0.3000000000", "medium", "Shared", "Windows") +
		awsLine("OnDemand", "0.2200000000", "medium", "Dedicated", "Linux") +
		awsLine("OnDemand", "0.9000000000", "other", "Shared", "Linux")
	got, err := parseAWS(strings.NewReader(list), testTypes)
	require.NoError(t, err)
	assert.Equal(t, []machine{{Type: "medium", VCPU: 4, MemoryGiB: 16, PerHour: 0.2}}, got)
}

func TestParseAWS_Errors(t *testing.T) {
	line := awsLine("OnDemand", "0.2", "medium", "Shared", "Linux")
	for name, tt := range map[string]struct{ list, want string }{
		"no header":      {"\"FormatVersion\",\"v1.0\"\n", "no header line"},
		"missing column": {"\"SKU\",\"vCPU\"\n", "no column"},
		"two prices":     {awsHeader + line + line, "several on-demand prices for medium"},
		"memory unit":    {awsHeader + strings.Replace(line, "16 GiB", "16 GB", 1), "is not in GiB"},
		"price":          {awsHeader + strings.Replace(line, "0.2", "free", 1), "invalid syntax"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseAWS(strings.NewReader(tt.list), testTypes)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

func TestAWSRegion(t *testing.T) {
	for region, want := range map[string]bool{
		"us-east-1": true, "us-gov-west-1": true, "us-west-2-lax-1": false, "us-east-1-wl1-bos1": false,
	} {
		assert.Equal(t, want, awsRegion.MatchString(region), region)
	}
}

func TestParseAzure(t *testing.T) {
	const sku = "Standard_D4s_v6"
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	item := func(change func(*azureItem)) azureItem {
		i := azureItem{
			CurrencyCode: "USD", RetailPrice: 0.2, ArmRegionName: "eastus", ArmSkuName: sku, SkuName: "D4s v6",
			ProductName: "Virtual Machines Dsv6 Series", UnitOfMeasure: "1 Hour", Type: "Consumption",
			EffectiveStartDate: now.AddDate(0, -2, 0),
		}
		if change != nil {
			change(&i)
		}
		return i
	}
	got, err := parseAzure([]azureItem{
		item(func(i *azureItem) { i.RetailPrice, i.EffectiveStartDate = 0.19, now.AddDate(-1, 0, 0) }),
		item(nil),
		item(func(i *azureItem) { i.RetailPrice, i.EffectiveStartDate = 0.21, now.AddDate(0, 1, 0) }),
		item(func(i *azureItem) { i.RetailPrice, i.SkuName = 0.05, "D4s v6 Spot" }),
		item(func(i *azureItem) { i.RetailPrice, i.SkuName = 0.04, "D4s v6 Low Priority" }),
		item(func(i *azureItem) { i.RetailPrice, i.ProductName = 0.4, "Virtual Machines Dsv6 Series Windows" }),
		item(func(i *azureItem) { i.RetailPrice, i.ProductName = 0.4, "Virtual Machines Dsv6 Srs Win" }),
		item(func(i *azureItem) { i.RetailPrice, i.Type = 900, "Reservation" }),
	}, azureNames([]string{sku}), []string{sku}, now)
	require.NoError(t, err)
	assert.Equal(t, []regionPrices{{
		region: "eastus", source: azureURL(azureNames([]string{sku}), "eastus"),
		machines: []machine{{Type: sku, VCPU: 4, MemoryGiB: 16, PerHour: 0.2}},
	}}, got)

	_, err = parseAzure([]azureItem{item(nil), item(func(i *azureItem) { i.RetailPrice = 0.3 })}, "", []string{sku}, now)
	require.ErrorContains(t, err, "several pay-as-you-go prices for "+sku+" in eastus")

	_, err = parseAzure([]azureItem{item(func(i *azureItem) { i.ArmSkuName = "medium" })}, "", testTypes, now)
	require.ErrorContains(t, err, "the size of medium is not known")
}

// gcpPage is a pricing page with one table per argument.
func gcpPage(tables ...string) []byte {
	return []byte(`<html><script>AF_initDataCallback({key: 'ds:0', hash: '1', data:[null,[` +
		strings.Join(tables, ",") + `]], sideChannel: {}});</script></html>`)
}

// gcpTable is a price table of us-central1 with the medium and other types.
func gcpTable(price string) string {
	return `[[["<p>Machine type</p>"],["<p>Virtual CPUs</p>"],["Memory"],` +
		`["Default<sup>*</sup> (USD)"],["CUD - 1 Year (USD)"]],` +
		`[[["<p>medium</p>"],["4"],["16 GiB"],["` + price + `"],["$0.1 / 1 hour"]],` +
		`[["other"],["4"],["16 GiB"],["$9 / 1 hour"],["$0.1 / 1 hour"]]],"Iowa (us-central1)",[3]]`
}

func TestParseGCP(t *testing.T) {
	got, err := parseGCP(gcpPage(
		gcpTable("$0.2 / 1 hour"),
		gcpTable("$146 / 1 month"),
		gcpTable("$0.2 / 1 hour"),
		strings.ReplaceAll(gcpTable("$0.3 / 1 hour"), "Default", "Spot"),
	), gcpPricePage, testTypes, parseGCPUnitTable)
	require.NoError(t, err)
	assert.Equal(t, []regionPrices{{
		region: "us-central1", source: gcpPricePage,
		machines: []machine{{Type: "medium", VCPU: 4, MemoryGiB: 16, PerHour: 0.2}},
	}}, got)
}

func TestParseGCP_Errors(t *testing.T) {
	table := gcpTable("$0.2 / 1 hour")
	for name, tt := range map[string]struct {
		page []byte
		want string
	}{
		"no data":     {[]byte("OK"), "no embedded data"},
		"broken data": {[]byte("AF_initDataCallback({key: 'ds:0', data:[}"), "embedded data of the pricing page"},
		"two prices":  {gcpPage(table, gcpTable("$0.3 / 1 hour")), "several on-demand prices for medium"},
		"memory unit": {gcpPage(strings.Replace(table, "16 GiB", "16 GB", 1)), "is not in GiB"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseGCP(tt.page, gcpPricePage, testTypes, parseGCPUnitTable)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}
