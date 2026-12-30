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
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/service"
)

// TestFleet_CostPerMonth checks the cost of the savings trend with the default
// prices of the Atelier. The verified change saves 6 cores and 8 GiB.
func TestFleet_CostPerMonth(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[%s,"1"]]}]}}`, r.FormValue("end"))
	}))
	defer prom.Close()
	now := time.Now()

	fleet := func(pricing *autoscalingv1alpha1.PricingConfig, changes ...autoscalingv1alpha1.ChangeRecord) (*service.FleetSavings, string) {
		t.Helper()
		atelier := &autoscalingv1alpha1.Atelier{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: prom.URL}, Pricing: pricing},
		}
		tailoring := fleetTailoring("example-api", "app")
		tailoring.Status.Changes = changes
		rec := httptest.NewRecorder()
		NewHandler(newFakeClient(atelier, &tailoring)).GetFleet(rec, httptest.NewRequest(http.MethodGet, "/api/v1/analytics/fleet", nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp struct{ Data service.FleetReport }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp.Data.Savings, rec.Body.String()
	}
	change := verifiedChange(12, now.Add(-24*time.Hour))
	last := 167

	s, _ := fleet(&autoscalingv1alpha1.PricingConfig{CPUPerCoreHour: "0.03", MemoryPerGiBHour: "0.004"}, change)
	require.Len(t, s.CostPerMonth, len(s.CPUCores))
	assert.Nil(t, s.CostPerMonth[0], "unknown before the first record, like the resources")
	require.NotNil(t, s.CostPerMonth[last])
	assert.InDelta(t, (6*0.03+8*0.004)*730, *s.CostPerMonth[last], 1e-6)
	assert.Equal(t, "override", s.Pricing.Source)
	assert.Empty(t, s.Pricing.Note)

	s, _ = fleet(&autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "eu-west-1"}, change)
	assert.Positive(t, *s.CostPerMonth[last])
	assert.Equal(t, "static", s.Pricing.Source)
	assert.Equal(t, "eu-west-1", s.Pricing.Region)
	assert.Equal(t, "USD", s.Pricing.Currency)
	assert.NotEmpty(t, s.Pricing.AsOf)

	// OpenCost is not configured, so the price table replaces it.
	s, _ = fleet(&autoscalingv1alpha1.PricingConfig{Source: "opencost", Provider: "aws"}, change)
	assert.Positive(t, *s.CostPerMonth[last])
	assert.Equal(t, "static", s.Pricing.Source)
	assert.Contains(t, s.Pricing.Note, "OpenCost prices are not available")

	s, _ = fleet(&autoscalingv1alpha1.PricingConfig{CPUPerCoreHour: "0.03"}, change)
	assert.InDelta(t, 6*0.03*730, *s.CostPerMonth[last], 1e-6)
	assert.Contains(t, s.Pricing.Note, "memory has no price")

	s, body := fleet(&autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "example-1"}, change)
	assert.NotContains(t, body, "costPerMonth")
	assert.Contains(t, s.Pricing.Note, "example-1")

	_, body = fleet(nil, change)
	assert.Contains(t, body, `"savings"`)
	assert.NotContains(t, body, "costPerMonth")
	assert.NotContains(t, body, `"pricing"`)

	s, _ = fleet(&autoscalingv1alpha1.PricingConfig{Provider: "aws"})
	assert.Nil(t, s, "no recorded change, no savings")
}
