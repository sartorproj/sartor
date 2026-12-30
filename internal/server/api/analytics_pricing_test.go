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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/service"
)

func mustLookup(t *testing.T, provider, region string) pricing.UnitPrice {
	t.Helper()
	p, err := pricing.Lookup(provider, region)
	require.NoError(t, err)
	return p
}

func builtinPricing(p pricing.UnitPrice) service.SavingsPricing {
	return service.SavingsPricing{
		CPUPricePerCoreHour: &p.CPUPerCoreHour, MemPricePerGiBHour: &p.MemoryPerGiBHour,
		Source: "static", Provider: p.Provider, Region: p.Region, Currency: p.Currency, AsOf: p.AsOf,
	}
}

// getSavings returns the response of target for the Tailorings of sumDataset.
func getSavings(target string) *httptest.ResponseRecorder {
	items := sumDataset()
	objs := make([]client.Object, 0, len(items))
	for i := range items {
		objs = append(objs, &items[i])
	}
	mux := http.NewServeMux()
	NewHandler(newFakeClient(objs...)).RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func TestParsePricing(t *testing.T) {
	awsDefault := mustLookup(t, "aws", "us-east-1")
	azure := mustLookup(t, "azure", "westeurope")

	cpuOverride := builtinPricing(awsDefault)
	cpuOverride.CPUPricePerCoreHour = ptrFloat(0.5)
	memOverride := builtinPricing(awsDefault)
	memOverride.MemPricePerGiBHour = ptrFloat(0)
	override := service.SavingsPricing{CPUPricePerCoreHour: ptrFloat(0.5), MemPricePerGiBHour: ptrFloat(0.25), Source: "override"}

	tests := []struct {
		name, query string
		want        service.SavingsPricing
	}{
		{name: "no parameter", query: ""},
		{name: "default region", query: "pricingProvider=aws", want: builtinPricing(awsDefault)},
		{name: "region", query: "pricingProvider=azure&pricingRegion=westeurope", want: builtinPricing(azure)},
		{name: "normalized names", query: "pricingProvider=Azure&pricingRegion=West+Europe", want: builtinPricing(azure)},
		{name: "cpu price wins", query: "pricingProvider=aws&cpuPricePerCoreHour=0.5", want: cpuOverride},
		{name: "memory price wins, even when zero", query: "pricingProvider=aws&memPricePerGiBHour=0", want: memOverride},
		{name: "both prices win", query: "pricingProvider=aws&pricingRegion=us-west-2&cpuPricePerCoreHour=0.5&memPricePerGiBHour=0.25", want: override},
		{name: "prices only", query: "cpuPricePerCoreHour=0.5&memPricePerGiBHour=0.25", want: override},
		{name: "one price only", query: "cpuPricePerCoreHour=0.5", want: service.SavingsPricing{CPUPricePerCoreHour: ptrFloat(0.5), Source: "override"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := url.ParseQuery(tt.query)
			require.NoError(t, err)
			got, err := parsePricing(q)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
	assert.Equal(t, awsDefault, mustLookup(t, "aws", "us-east-1"), "an override does not change the table")
}

func TestPricingParameters_BadRequest(t *testing.T) {
	tests := []struct {
		query    string
		contains []string
	}{
		{query: "pricingProvider=example", contains: []string{`unknown pricing provider "example"`, "aws, azure, gcp"}},
		{query: "pricingProvider=", contains: []string{`unknown pricing provider ""`, "aws, azure, gcp"}},
		{query: "pricingProvider=gcp&pricingRegion=us-east-1", contains: []string{`no built-in gcp price for region "us-east-1"`, "us-central1", "europe-west1"}},
		{query: "pricingProvider=aws&pricingRegion=", contains: []string{"invalid pricingRegion"}},
		{query: "pricingProvider=aws&pricingRegion=+", contains: []string{"invalid pricingRegion"}},
		{query: "pricingRegion=us-east-1", contains: []string{"pricingRegion needs pricingProvider"}},
		{query: "pricingProvider=aws&pricingProvider=gcp", contains: []string{"pricingProvider must be given at most once"}},
		{query: "pricingProvider=aws&pricingRegion=us-east-1&pricingRegion=us-east-2", contains: []string{"pricingRegion must be given at most once"}},
		{query: "pricingProvider=aws&cpuPricePerCoreHour=-1", contains: []string{"invalid cpuPricePerCoreHour"}},
		{query: "pricingProvider=example&cpuPricePerCoreHour=1&memPricePerGiBHour=1", contains: []string{"aws, azure, gcp"}},
	}
	for _, path := range []string{"/api/v1/analytics/savings", "/api/v1/analytics/savings/workloads"} {
		for _, tt := range tests {
			t.Run(path+"?"+tt.query, func(t *testing.T) {
				rec := getSavings(path + "?" + tt.query)
				require.Equal(t, http.StatusBadRequest, rec.Code)
				var resp Response
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.False(t, resp.Success)
				for _, want := range tt.contains {
					assert.Contains(t, resp.Error, want)
				}
			})
		}
	}
}

// TestSavings_UnpricedResponseIsStable pins the exact bytes clients get
// without price parameters: no price is ever assumed.
func TestSavings_UnpricedResponseIsStable(t *testing.T) {
	for path, golden := range map[string]string{
		"/api/v1/analytics/savings":           "savings_unpriced.json",
		"/api/v1/analytics/savings/workloads": "savings_workloads_unpriced.json",
	} {
		t.Run(golden, func(t *testing.T) {
			want, err := os.ReadFile(filepath.Join("testdata", golden))
			require.NoError(t, err)
			rec := getSavings(path)
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, string(want), rec.Body.String())
		})
	}
}

func TestSavings_BuiltinPrices(t *testing.T) {
	price := mustLookup(t, "gcp", "europe-west1")
	const query = "?pricingProvider=gcp&pricingRegion=europe-west1"
	assertCost := func(t *testing.T, a service.SavingsAmounts) {
		t.Helper()
		require.NotNil(t, a.Cost)
		reclaim := a.CPU.ReclaimableCores*price.CPUPerCoreHour + a.Memory.ReclaimableGiB*price.MemoryPerGiBHour
		increase := a.CPU.IncreaseCores*price.CPUPerCoreHour + a.Memory.IncreaseGiB*price.MemoryPerGiBHour
		assert.InDelta(t, reclaim, a.Cost.ReclaimablePerHour, delta)
		assert.InDelta(t, increase, a.Cost.IncreasePerHour, delta)
		assert.InDelta(t, reclaim-increase, a.Cost.NetPerHour, delta)
		assert.InDelta(t, reclaim*730, a.Cost.ReclaimablePerMonth, 1e-6)
		assert.InDelta(t, increase*730, a.Cost.IncreasePerMonth, 1e-6)
		assert.InDelta(t, (reclaim-increase)*730, a.Cost.NetPerMonth, 1e-6)
	}
	wantPricing := map[string]any{
		"cpuPricePerCoreHour": price.CPUPerCoreHour, "memPricePerGiBHour": price.MemoryPerGiBHour,
		"source": "static", "provider": "gcp", "region": "europe-west1", "currency": "USD", "asOf": price.AsOf,
	}
	pricingJSON := func(t *testing.T, body []byte) map[string]any {
		t.Helper()
		var resp struct {
			Data struct {
				Pricing map[string]any `json:"pricing"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(body, &resp))
		return resp.Data.Pricing
	}

	rec := getSavings("/api/v1/analytics/savings" + query)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, wantPricing, pricingJSON(t, rec.Body.Bytes()))
	var savings struct{ Data service.SavingsReport }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &savings))
	assertCost(t, savings.Data.Totals)
	require.NotZero(t, savings.Data.Totals.Cost.NetPerMonth)
	for _, g := range append(savings.Data.ByCluster, savings.Data.ByNamespace...) {
		assertCost(t, g.SavingsAmounts)
	}

	rec = getSavings("/api/v1/analytics/savings/workloads" + query + "&sort=cost.netPerMonth&order=desc")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, wantPricing, pricingJSON(t, rec.Body.Bytes()))
	var workloads struct{ Data service.WorkloadSavingsReport }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &workloads))
	assert.Equal(t, savings.Data.Totals, workloads.Data.Totals)
	previous := workloads.Data.Workloads[0].Cost.NetPerMonth
	for _, w := range workloads.Data.Workloads {
		if !w.Included {
			assert.Nil(t, w.Cost)
			continue
		}
		require.NotNil(t, w.Cost)
		assert.InDelta(t, w.Cost.NetPerHour*730, w.Cost.NetPerMonth, 1e-6)
		assert.LessOrEqual(t, w.Cost.NetPerMonth, previous)
		previous = w.Cost.NetPerMonth
	}
}
