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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/pricing"
)

// savingsWithAtelier returns the data of target for the Tailorings of
// sumDataset and an Atelier with the given pricing.
func savingsWithAtelier(t *testing.T, target string, spec autoscalingv1alpha1.AtelierSpec) (int, SavingsReport) {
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
	var resp struct{ Data SavingsReport }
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
	onlyGivenPrices := SavingsPricing{
		CPUPricePerCoreHour: ptrFloat(1), MemPricePerGiBHour: ptrFloat(0.002), Source: "override",
	}

	tests := []struct {
		name, query string
		want        SavingsPricing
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

func TestAddDefaultPrices_UnreadableAtelier(t *testing.T) {
	var p SavingsPricing
	NewHandler(failingListClient()).service.addDefaultPrices(context.Background(), &p)
	assert.False(t, p.Priced())
	assert.Contains(t, p.Note, "the Atelier cannot be read: list failed")
}

func TestOpenCostPriceCache(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	c := newOpenCostPriceCache()
	c.now = func() time.Time { return now }
	fetches := 0
	fetch := func(price float64, err error) func(context.Context) (pricing.UnitPrice, error) {
		return func(context.Context) (pricing.UnitPrice, error) {
			fetches++
			return pricing.UnitPrice{CPUPerCoreHour: price}, err
		}
	}
	get := func(key string, f func(context.Context) (pricing.UnitPrice, error)) (float64, error) {
		p, err := c.get(context.Background(), key, f)
		return p.CPUPerCoreHour, err
	}

	_, err := get("a", fetch(0, errors.New("down")))
	require.EqualError(t, err, "down")
	_, err = get("a", fetch(1, nil))
	require.EqualError(t, err, "down", "a failure is kept for a minute")

	now = now.Add(openCostPriceErrorTTL)
	for range 3 {
		v, err := get("a", fetch(1, nil))
		require.NoError(t, err)
		assert.Equal(t, 1.0, v)
	}
	assert.Equal(t, 2, fetches)

	v, err := get("b", fetch(2, nil))
	require.NoError(t, err)
	assert.Equal(t, 2.0, v, "another OpenCost URL has its own price")

	// While an expired price is refreshed, requests use it instead of waiting.
	now = now.Add(openCostPriceTTL)
	release := make(chan struct{})
	slow := func(context.Context) (pricing.UnitPrice, error) {
		<-release
		return pricing.UnitPrice{CPUPerCoreHour: 3}, nil
	}
	for range 2 {
		v, err = get("b", slow)
		require.NoError(t, err)
		assert.Equal(t, 2.0, v)
	}
	close(release)
	<-c.entry.done
	v, err = get("b", slow)
	require.NoError(t, err)
	assert.Equal(t, 3.0, v)
}

func TestOpenCostPriceCache_SlowFetchOutlivesTheRequest(t *testing.T) {
	c := newOpenCostPriceCache()
	c.wait = time.Millisecond
	release := make(chan struct{})
	fetch := func(ctx context.Context) (pricing.UnitPrice, error) {
		<-release
		return pricing.UnitPrice{CPUPerCoreHour: 1}, ctx.Err()
	}
	_, err := c.get(context.Background(), "a", fetch)
	require.ErrorContains(t, err, "still computing")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.get(ctx, "a", fetch)
	require.Error(t, err)

	close(release)
	<-c.entry.done
	p, err := c.get(context.Background(), "a", fetch)
	require.NoError(t, err)
	assert.Equal(t, 1.0, p.CPUPerCoreHour)
}
