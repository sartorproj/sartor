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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// inPhase is mergedChange with the verification in the given phase.
func inPhase(phase autoscalingv1alpha1.VerificationPhase, number int, at time.Time) autoscalingv1alpha1.ChangeRecord {
	c := mergedChange(number, at)
	c.Verification = &autoscalingv1alpha1.ChangeVerification{Phase: phase, Message: string(phase) + "."}
	return c
}

func verifiedChange(number int, at time.Time) autoscalingv1alpha1.ChangeRecord {
	return inPhase(autoscalingv1alpha1.VerificationVerified, number, at)
}

// TestVerifiedSavings: what counts is what the verified changes still save.
func TestVerifiedSavings(t *testing.T) {
	// change is a cpu request in one replica.
	type change struct {
		before, written string
		phase           autoscalingv1alpha1.VerificationPhase
	}
	const verified, regressed = autoscalingv1alpha1.VerificationVerified, autoscalingv1alpha1.VerificationRegressed
	for name, tt := range map[string]struct {
		oldestFirst []change
		live        string
		want        []float64 // oldest first; -1000 is unknown
	}{
		"in place":              {[]change{{"2", "1", verified}}, "1", []float64{1}},
		"not analyzed":          {[]change{{"2", "1", verified}}, "", []float64{1}},
		"lowered by hand later": {[]change{{"2", "1", verified}}, "500m", []float64{1}},
		"partly reverted":       {[]change{{"2", "1", verified}}, "1500m", []float64{0.5}},
		"raised above before":   {[]change{{"2", "1", verified}}, "3", []float64{0}},
		"two steps":             {[]change{{"2", "1", verified}, {"1", "500m", verified}}, "500m", []float64{1, 0.5}},
		"reverted and again":    {[]change{{"2", "1", verified}, {"2", "1", verified}}, "1", []float64{0, 1}},
		"two steps reverted":    {[]change{{"2", "1", verified}, {"1", "500m", verified}}, "2", []float64{0, 0}},
		"last step reverted":    {[]change{{"2", "1", verified}, {"1", "500m", verified}}, "1", []float64{1, 0}},
		"increase":              {[]change{{"1", "2", verified}}, "2", []float64{-1}},
		"increase and back":     {[]change{{"1", "2", verified}, {"2", "1", verified}}, "1", []float64{-1, 1}},
		"increase reverted":     {[]change{{"1", "2", verified}}, "1", []float64{0}},
		"second one regressed":  {[]change{{"2", "1", verified}, {"1", "500m", regressed}}, "500m", []float64{1, -1000}},
	} {
		t.Run(name, func(t *testing.T) {
			tl := fleetTailoring("example-api", "app")
			tl.Status.LastAnalysis.Containers[0].Current = resourceRecord("app", tt.live, "", "").ResourceRequirements
			if tt.live == "" {
				tl.Status.LastAnalysis = nil
			}
			for i, c := range tt.oldestFirst {
				r := inPhase(c.phase, i+1, time.Now())
				*r.Replicas = 1
				r.Before = []autoscalingv1alpha1.ContainerResourcesRecord{resourceRecord("app", c.before, "1Gi", "")}
				r.Written = []autoscalingv1alpha1.ContainerResourcesRecord{resourceRecord("app", c.written, "", "")}
				tl.Status.Changes = append([]autoscalingv1alpha1.ChangeRecord{r}, tl.Status.Changes...)
			}
			savings := verifiedSavings(&tl)
			for i, want := range tt.want {
				got := savings[len(savings)-1-i]
				if want == -1000 {
					assert.Nil(t, got.cores)
					continue
				}
				require.NotNil(t, got.cores)
				assert.InDelta(t, want, *got.cores, 1e-9, "change %d", i+1)
				assert.Zero(t, *got.gib, "memory was not written")
			}
		})
	}
}

func getVerifiedSavings(t *testing.T, h *Handler, target string) (int, VerifiedSavingsReport, string) {
	t.Helper()
	w := httptest.NewRecorder()
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	var body struct {
		Data  VerifiedSavingsReport `json:"data"`
		Error string                `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	return w.Code, body.Data, body.Error
}

func TestGetVerifiedSavings(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return at.AddDate(0, 0, n) }
	api, web := fleetTailoring("example-api"), fleetTailoring("example-web")
	open, unsized := mergedChange(9, day(9)), verifiedChange(3, day(0))
	open.State, open.MergedAt = "open", nil
	unsized.Replicas = nil
	api.Status.Changes = []autoscalingv1alpha1.ChangeRecord{
		open, mergedChange(8, day(8)), inPhase(autoscalingv1alpha1.VerificationObserving, 7, day(7)),
		inPhase(autoscalingv1alpha1.VerificationInconclusive, 6, day(4)),
	}
	web.Status.Changes = []autoscalingv1alpha1.ChangeRecord{
		inPhase(autoscalingv1alpha1.VerificationRegressed, 5, day(5)), verifiedChange(4, day(3)), unsized,
	}
	h := NewHandler(newFakeClient(&api, &web))

	code, got, _ := getVerifiedSavings(t, h, "/api/v1/analytics/verified-savings?cpuPricePerCoreHour=0.04&memPricePerGiBHour=0.005")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, VerificationCounts{AwaitingRollout: 1, Observing: 1, Verified: 2, Regressed: 1, Inconclusive: 1}, got.Counts)
	assert.InDelta(t, 6, got.Totals.CPUCores, 1e-9)
	assert.InDelta(t, 8, got.Totals.MemoryGiB, 1e-9)
	require.NotNil(t, got.Totals.Cost)
	assert.InDelta(t, (6*0.04+8*0.005)*730, got.Totals.Cost.NetPerMonth, 1e-9)
	require.NotNil(t, got.Pricing)

	numbers := make([]int, 0, len(got.Changes))
	for _, c := range got.Changes {
		numbers = append(numbers, c.PRNumber)
	}
	assert.Equal(t, []int{8, 7, 5, 6, 4, 3}, numbers, "newest merge first, without the open one")
	assert.Equal(t, autoscalingv1alpha1.VerificationAwaitingRollout, got.Changes[0].Phase)
	six, eight := 6.0, 8.0
	assert.Equal(t, VerifiedChange{
		Namespace: "apps", Tailoring: "example-web", Provider: "github", PRNumber: 5, PRUrl: "https://example.com/pull/5",
		Phase: autoscalingv1alpha1.VerificationRegressed, Message: "Regressed.", MergedAt: "2026-12-06T10:00:00Z", CPUCores: &six, MemoryGiB: &eight,
	}, got.Changes[2])
	assert.Nil(t, got.Changes[5].CPUCores)

	_, got, _ = getVerifiedSavings(t, h, "/api/v1/analytics/verified-savings?pricingProvider=aws&memPricePerGiBHour=0")
	require.NotNil(t, got.Totals.Cost)
	require.NotNil(t, got.Pricing)
	assert.Equal(t, "us-east-1", got.Pricing.Region)
	assert.InDelta(t, 6*730**got.Pricing.CPUPricePerCoreHour, got.Totals.Cost.NetPerMonth, 1e-9)

	_, got, _ = getVerifiedSavings(t, h, "/api/v1/analytics/verified-savings")
	assert.Nil(t, got.Totals.Cost)
	assert.Nil(t, got.Pricing)

	atelier := atelierFor("http://prometheus.example:9090")
	atelier.Spec.Pricing = &autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "eu-west-1"}
	withDefaults := NewHandler(newFakeClient(&api, &web, atelier))
	_, got, _ = getVerifiedSavings(t, withDefaults, "/api/v1/analytics/verified-savings")
	want := builtinPricing(mustLookup(t, "aws", "eu-west-1"))
	assert.Equal(t, &want, got.Pricing)
	require.NotNil(t, got.Totals.Cost)
	assert.InDelta(t, (6**want.CPUPricePerCoreHour+8**want.MemPricePerGiBHour)*730, got.Totals.Cost.NetPerMonth, 1e-9)

	atelier.Spec.Pricing.Region = "mars-1"
	withDefaults = NewHandler(newFakeClient(&api, &web, atelier))
	_, got, _ = getVerifiedSavings(t, withDefaults, "/api/v1/analytics/verified-savings")
	assert.Nil(t, got.Totals.Cost)
	require.NotNil(t, got.Pricing)
	assert.Contains(t, got.Pricing.Note, "mars-1")

	code, _, message := getVerifiedSavings(t, h, "/api/v1/analytics/verified-savings?cpuPricePerCoreHour=cheap")
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, message, "cpuPricePerCoreHour")

	w := httptest.NewRecorder()
	h.GetVerifiedSavings(w, httptest.NewRequest(http.MethodPost, "/api/v1/analytics/verified-savings", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	raw, err := json.Marshal(buildVerifiedSavingsReport(nil, SavingsPricing{}))
	require.NoError(t, err)
	assert.JSONEq(t, `{"totals":{"cpuCores":0,"memoryGiB":0},"counts":{"awaitingRollout":0,"observing":0,"verified":0,"regressed":0,"inconclusive":0},"changes":[]}`, string(raw))
}

func TestVerifiedSavings_Runs(t *testing.T) {
	tl := fleetTailoring("example-job", "app")
	tl.Status.LastAnalysis = nil
	c := verifiedChange(1, time.Now())
	c.Replicas, c.PodSecondsPerDay = nil, ptr.To[int64](21600)
	tl.Status.Changes = []autoscalingv1alpha1.ChangeRecord{c}
	got := verifiedSavings(&tl)
	require.Len(t, got, 1)
	assert.InDelta(t, 1.5/4, *got[0].cores, 1e-9, "a quarter of the day")
	assert.InDelta(t, 2.0/4, *got[0].gib, 1e-9)
}
