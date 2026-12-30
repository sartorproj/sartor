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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/service"
)

// savingsWithAtelier returns the data of target for the Tailorings of
// sumDataset and an Atelier with the given pricing.
func savingsWithAtelier(t *testing.T, target string, spec autoscalingv1alpha1.AtelierSpec) (int, service.SavingsReport) {
	t.Helper()
	atelier := atelierFor("http://prometheus.example:9090")
	atelier.Spec.Pricing, atelier.Spec.OpenCost = spec.Pricing, spec.OpenCost
	items := sumDataset()
	objs := make([]client.Object, 0, len(items)+1)
	objs = append(objs, atelier)
	for i := range items {
		objs = append(objs, &items[i])
	}
	mux := http.NewServeMux()
	NewHandler(newFakeClient(objs...)).RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	var resp struct{ Data service.SavingsReport }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return rec.Code, resp.Data
}

func TestSavings_AtelierPricing(t *testing.T) {
	azure := mustLookup(t, "azure", "westeurope")
	aws := mustLookup(t, "aws", "us-east-1")
	spec := autoscalingv1alpha1.AtelierSpec{Pricing: &autoscalingv1alpha1.PricingConfig{
		Provider: "azure", Region: "westeurope", MemoryPerGiBHour: "0.002",
	}}
	withMemory := builtinPricing(azure)
	withMemory.MemPricePerGiBHour = ptrFloat(0.002)
	onlyGivenPrices := service.SavingsPricing{
		CPUPricePerCoreHour: ptrFloat(1), MemPricePerGiBHour: ptrFloat(0.002), Source: "override",
	}

	tests := []struct {
		name, query string
		want        service.SavingsPricing
	}{
		{"defaults", "", withMemory},
		{"request price wins", "?cpuPricePerCoreHour=1", onlyGivenPrices},
		{"request provider replaces the whole default", "?pricingProvider=aws", builtinPricing(aws)},
	}
	for _, path := range []string{"/api/v1/analytics/savings", "/api/v1/analytics/savings/workloads"} {
		for _, tt := range tests {
			t.Run(path+" "+tt.name, func(t *testing.T) {
				code, report := savingsWithAtelier(t, path+tt.query, spec)
				require.Equal(t, http.StatusOK, code)
				require.NotNil(t, report.Pricing)
				assert.Equal(t, tt.want, *report.Pricing)
				require.NotNil(t, report.Totals.Cost)
				assert.NotZero(t, report.Totals.Cost.NetPerMonth)
			})
		}
	}

	code, _ := savingsWithAtelier(t, "/api/v1/analytics/savings/workloads?sort=cost.netPerMonth", spec)
	assert.Equal(t, http.StatusOK, code, "cost sort keys work with default prices")
	code, _ = savingsWithAtelier(t, "/api/v1/analytics/savings/workloads?sort=cost.netPerMonth", autoscalingv1alpha1.AtelierSpec{})
	assert.Equal(t, http.StatusBadRequest, code)

	_, report := savingsWithAtelier(t, "/api/v1/analytics/savings", autoscalingv1alpha1.AtelierSpec{
		Pricing: &autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "mars-1"},
	})
	assert.Nil(t, report.Totals.Cost)
	require.NotNil(t, report.Pricing)
	assert.Contains(t, report.Pricing.Note, `no built-in aws price for region "mars-1"`)
}

func TestSavings_OpenCostPricing(t *testing.T) {
	var broken atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() || r.URL.Path != "/allocation" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"code":200,"data":[{"example-cluster":{"cpuCost":3,"cpuCoreHours":100,"ramCost":2,"ramByteHours":1073741824000}}]}`))
	}))
	defer server.Close()
	spec := autoscalingv1alpha1.AtelierSpec{
		Pricing:  &autoscalingv1alpha1.PricingConfig{Source: "opencost", Provider: "aws"},
		OpenCost: &autoscalingv1alpha1.OpenCostConfig{Enabled: true, URL: server.URL},
	}

	_, report := savingsWithAtelier(t, "/api/v1/analytics/savings", spec)
	require.NotNil(t, report.Pricing)
	assert.Equal(t, "opencost", report.Pricing.Source)
	assert.InDelta(t, 0.03, *report.Pricing.CPUPricePerCoreHour, delta)
	assert.InDelta(t, 0.002, *report.Pricing.MemPricePerGiBHour, delta)
	assert.Empty(t, report.Pricing.Note)

	broken.Store(true)
	want := builtinPricing(mustLookup(t, "aws", ""))
	want.Note = "OpenCost prices are not available: unexpected status code: 503"
	_, report = savingsWithAtelier(t, "/api/v1/analytics/savings", spec)
	assert.Equal(t, want, *report.Pricing)

	spec.OpenCost.Enabled = false
	want.Note = "OpenCost prices are not available: OpenCost integration is not enabled"
	_, report = savingsWithAtelier(t, "/api/v1/analytics/savings", spec)
	assert.Equal(t, want, *report.Pricing)
}
