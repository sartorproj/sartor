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
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	awsTestList  = awsPriceList + "/1/us-east-1/index.csv"
	azureNextURL = azurePrices + "?page=2"
)

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// serve answers all requests from pages. Those that aren't in it are not found.
func serve(t *testing.T, pages map[string]string) {
	t.Helper()
	old := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	http.DefaultClient.Transport = roundTripper(func(r *http.Request) (*http.Response, error) {
		body, ok := pages[r.URL.String()]
		status := http.StatusOK
		if !ok {
			status = http.StatusNotFound
		}
		return &http.Response{
			StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(body)), Request: r,
		}, nil
	})
}

func azurePage(next string, items ...azureItem) string {
	data, _ := json.Marshal(map[string]any{"Items": items, "NextPageLink": next})
	return string(data)
}

func azurePrice(size string, perHour float64) azureItem {
	return azureItem{
		CurrencyCode: currencyUSD, RetailPrice: perHour, ArmRegionName: "eastus", ArmSkuName: size, SkuName: size,
		ProductName: "Virtual Machines Dsv5 Series", UnitOfMeasure: "1 Hour", Type: "Consumption",
	}
}

func gcpNodePage(machine, price string) string {
	return string(gcpPage(`[[["Machine type"],["Virtual CPUs"],["Memory"],["Default (USD)"]],` +
		`[[["` + machine + `"],["4"],["16 GiB"],["` + price + `"]]],"Iowa (us-central1)",[3]]`))
}

// nodePages are price lists of all providers with a few machines.
func nodePages() map[string]string {
	pages := map[string]string{
		awsRegionIndex: `{"regions":{"us-east-1":{"currentVersionUrl":"/1/us-east-1/index.json"},` +
			`"us-west-2-lax-1":{"currentVersionUrl":"/1/lax/index.json"}}}`,
		awsTestList: awsHeader +
			awsLine("OnDemand", "0.2016", "m7i.xlarge", "Shared", "Linux") +
			awsLine("OnDemand", "0.4032", "m7i.2xlarge", "Shared", "Linux") +
			awsLine("OnDemand", "0", "p5.48xlarge", "Shared", "Linux"),
		azureURL(azureNodeSizes, ""): azurePage(azureNextURL, azurePrice("Standard_D2s_v5", 0.096)),
		azureNextURL:                 azurePage("", azurePrice("Standard_D4s_v5", 0.192), azurePrice("Standard_D8s_v5", 0.5)),
	}
	for i, name := range []string{"n4-standard-4", "c2-standard-4", "m3-ultramem-32", "z3-highmem-8"} {
		pages[gcpNodePricePages[i]] = gcpNodePage(name, "$0.4 / 1 hour")
	}
	return pages
}

func TestRunFamilies(t *testing.T) {
	serve(t, nodePages())
	out := filepath.Join(t.TempDir(), "node_families.json")
	require.NoError(t, runFamilies(t.Context(), out))

	data, err := os.ReadFile(out)
	require.NoError(t, err)
	var got struct {
		Prices []familyRow `json:"prices"`
	}
	require.NoError(t, json.Unmarshal(data, &got))
	require.Len(t, got.Prices, 3)
	for i, want := range []familyRow{
		{Provider: "aws", Region: "us-east-1", Source: awsTestList, PerHour: map[string]float64{"m7i.*": 0.2016}},
		{Provider: "azure", Region: "eastus", Source: azureURL(azureNodeSizes, "eastus"),
			PerHour: map[string]float64{"standard_d*s_v5": 0.048, "standard_d8s_v5": 0.5}},
		{Provider: "gcp", Region: "us-central1", Source: "https://cloud.google.com/products/compute/pricing",
			PerHour: map[string]float64{
				"n4-standard-*": 0.1, "c2-standard-*": 0.1, "m3-ultramem-*": 0.0125, "z3-highmem-*": 0.05,
			}},
	} {
		row := got.Prices[i]
		assert.NotEmpty(t, row.AsOf)
		want.AsOf, want.Currency = row.AsOf, currencyUSD
		assert.Equal(t, want, row)
	}
}

// Without the prices of one provider, the old file stays as it is.
func TestRunFamilies_Errors(t *testing.T) {
	for _, tc := range []struct {
		name, url, page, want string
	}{
		{"aws can't be read", awsTestList, "", "aws: GET " + awsTestList},
		{"aws has no price", awsTestList, awsHeader, "aws: no region has a price"},
		{"azure can't be read", azureNextURL, "", "azure: GET " + azureNextURL},
		{"azure has two prices", azureNextURL, azurePage("", azurePrice("Standard_D2s_v5", 1)),
			"azure: several pay-as-you-go prices for Standard_D2s_v5 in eastus"},
		{"gcp can't be read", gcpNodePricePages[2], "", "gcp: GET " + gcpNodePricePages[2]},
		{"gcp has another page", gcpNodePricePages[1], "<html>", "gcp: " + gcpNodePricePages[1]},
		{"gcp has no price", gcpNodePricePages[3], gcpNodePage("z3-highmem-8", "-"), "no prices"},
		{"gcp has a wrong price", gcpNodePricePages[0], gcpNodePage("n4-standard-4", "$0.1.2 / 1 hour"), "n4-standard-4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := nodePages()
			require.Contains(t, pages, tc.url)
			if pages[tc.url] = tc.page; tc.page == "" {
				delete(pages, tc.url)
			}
			serve(t, pages)
			out := filepath.Join(t.TempDir(), "node_families.json")
			require.NoError(t, os.WriteFile(out, []byte("old"), 0o600))
			require.ErrorContains(t, runFamilies(t.Context(), out), tc.want)
			data, err := os.ReadFile(out)
			require.NoError(t, err)
			assert.Equal(t, "old", string(data))
		})
	}
}
