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
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/service"
)

func TestParseTopGainsLimit(t *testing.T) {
	tests := []struct {
		query   string
		want    int
		wantErr bool
	}{
		{query: "", want: 20},
		{query: "limit=1", want: 1},
		{query: "limit=200", want: 200},
		{query: "limit=0", wantErr: true},
		{query: "limit=201", wantErr: true},
		{query: "limit=-5", wantErr: true},
		{query: "limit=abc", wantErr: true},
		{query: "limit=1.5", wantErr: true},
		{query: "limit=1e2", wantErr: true},
		{query: "limit=", wantErr: true},
		{query: "limit=%205", wantErr: true},
		{query: "limit=99999999999999999999", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			q, err := url.ParseQuery(tt.query)
			require.NoError(t, err)
			got, err := parseTopGainsLimit(q)
			if tt.wantErr {
				assert.ErrorContains(t, err, "must be an integer from 1 to 200")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParsePrice(t *testing.T) {
	tests := []struct {
		query   string
		want    *float64
		wantErr bool
	}{
		{query: ""},
		{query: "p=0", want: ptrFloat(0)},
		{query: "p=0.031", want: ptrFloat(0.031)},
		{query: "p=1e-3", want: ptrFloat(0.001)},
		{query: "p=abc", wantErr: true},
		{query: "p=-0.01", wantErr: true},
		{query: "p=NaN", wantErr: true},
		{query: "p=Inf", wantErr: true},
		{query: "p=-Inf", wantErr: true},
		{query: "p=1e400", wantErr: true},
		{query: "p=1e9", want: ptrFloat(1e9)},
		{query: "p=1000000001", wantErr: true},
		{query: "p=1e300", wantErr: true},
		{query: "p=", wantErr: true},
		{query: "p=1,5", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			q, err := url.ParseQuery(tt.query)
			require.NoError(t, err)
			got, err := parsePrice(q, "p")
			if tt.wantErr {
				assert.ErrorContains(t, err, "must be a non-negative number")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func failingListClient() client.Client {
	scheme := runtime.NewScheme()
	_ = autoscalingv1alpha1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("list failed")
		},
	}).Build()
}

func TestAnalyticsEndpoints_StatusCodes(t *testing.T) {
	tl := analyzed("example-namespace", "my-app", "example-cluster", replicas(2), ctr("app", "1", "1Gi", "500m", "512Mi"))
	tests := []struct {
		name   string
		method string
		target string
		client client.Client
		want   int
	}{
		{name: "savings", target: "/api/v1/analytics/savings", want: http.StatusOK},
		{name: "savings with prices", target: "/api/v1/analytics/savings?cpuPricePerCoreHour=0.03&memPricePerGiBHour=0.004", want: http.StatusOK},
		{name: "savings with zero price", target: "/api/v1/analytics/savings?cpuPricePerCoreHour=0", want: http.StatusOK},
		{name: "savings ignores unknown parameters", target: "/api/v1/analytics/savings?foo=bar", want: http.StatusOK},
		{name: "savings non-numeric cpu price", target: "/api/v1/analytics/savings?cpuPricePerCoreHour=cheap", want: http.StatusBadRequest},
		{name: "savings negative memory price", target: "/api/v1/analytics/savings?memPricePerGiBHour=-1", want: http.StatusBadRequest},
		{name: "savings NaN price", target: "/api/v1/analytics/savings?memPricePerGiBHour=NaN", want: http.StatusBadRequest},
		{name: "savings empty price", target: "/api/v1/analytics/savings?cpuPricePerCoreHour=", want: http.StatusBadRequest},
		{name: "savings price too large", target: "/api/v1/analytics/savings?cpuPricePerCoreHour=1e-300&memPricePerGiBHour=1e300", want: http.StatusBadRequest},
		{name: "savings largest prices", target: "/api/v1/analytics/savings?cpuPricePerCoreHour=1e9&memPricePerGiBHour=1e9", want: http.StatusOK},
		{name: "savings POST", method: http.MethodPost, target: "/api/v1/analytics/savings", want: http.StatusMethodNotAllowed},
		{name: "savings list error", target: "/api/v1/analytics/savings", client: failingListClient(), want: http.StatusInternalServerError},
		{name: "top gains", target: "/api/v1/analytics/top-gains", want: http.StatusOK},
		{name: "top gains limit", target: "/api/v1/analytics/top-gains?limit=200", want: http.StatusOK},
		{name: "top gains limit too large", target: "/api/v1/analytics/top-gains?limit=201", want: http.StatusBadRequest},
		{name: "top gains limit zero", target: "/api/v1/analytics/top-gains?limit=0", want: http.StatusBadRequest},
		{name: "top gains limit non-numeric", target: "/api/v1/analytics/top-gains?limit=ten", want: http.StatusBadRequest},
		{name: "top gains DELETE", method: http.MethodDelete, target: "/api/v1/analytics/top-gains", want: http.StatusMethodNotAllowed},
		{name: "top gains list error", target: "/api/v1/analytics/top-gains", client: failingListClient(), want: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.client
			if c == nil {
				c = newFakeClient(&tl)
			}
			mux := http.NewServeMux()
			NewHandler(c).RegisterRoutes(mux)
			method := tt.method
			if method == "" {
				method = http.MethodGet
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(method, tt.target, nil))

			assert.Equal(t, tt.want, rec.Code, rec.Body.String())
			var resp Response
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp), "always a JSON envelope")
			assert.Equal(t, tt.want == http.StatusOK, resp.Success)
			if tt.want != http.StatusOK {
				assert.NotEmpty(t, resp.Error)
			}
		})
	}
}

func TestGetSavings_Response(t *testing.T) {
	t.Run("zero tailorings", func(t *testing.T) {
		rec := httptest.NewRecorder()
		NewHandler(newFakeClient()).GetSavings(rec, httptest.NewRequest(http.MethodGet, "/api/v1/analytics/savings", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		body := rec.Body.String()
		assert.Contains(t, body, `"byCluster":[]`)
		assert.Contains(t, body, `"byNamespace":[]`)
		assert.Contains(t, body, `"tailorings":{"total":0,"included":0,"skippedNoAnalysis":0,"skippedTargetNotFound":0,"skippedNoReplicas":0,"skippedNoCurrentRequest":0}`)
		assert.NotContains(t, body, `"pricing"`)
		assert.NotContains(t, body, `"cost"`)
		assert.Contains(t, body, `"cpu":{"reclaimableCores":0,"increaseCores":0,"netCores":0,"totalRequestedCores":0,"netPercent":null}`)
		assert.Contains(t, body, `"memory":{"reclaimableGiB":0,"increaseGiB":0,"netGiB":0,"totalRequestedGiB":0,"netPercent":null}`)
	})

	t.Run("with prices", func(t *testing.T) {
		tl := analyzed("example-namespace", "my-app", "example-cluster", replicas(2), ctr("app", "1", "1Gi", "500m", "512Mi"))
		pending := notAnalyzed("example-namespace")
		rec := httptest.NewRecorder()
		NewHandler(newFakeClient(&tl, &pending)).GetSavings(rec, httptest.NewRequest(http.MethodGet,
			"/api/v1/analytics/savings?cpuPricePerCoreHour=0.03&memPricePerGiBHour=0.004", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp struct {
			Success bool                  `json:"success"`
			Data    service.SavingsReport `json:"data"`
		}
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		r := resp.Data
		assert.InDelta(t, 1, r.Totals.CPU.ReclaimableCores, delta)
		assert.InDelta(t, 1, r.Totals.Memory.ReclaimableGiB, delta)
		require.NotNil(t, r.Totals.Cost)
		assert.InDelta(t, 0.034, r.Totals.Cost.ReclaimablePerHour, delta)
		assert.InDelta(t, 2, r.Totals.CPU.TotalRequestedCores, delta)
		require.NotNil(t, r.Totals.CPU.NetPercent)
		assert.InDelta(t, 50, *r.Totals.CPU.NetPercent, delta)
		assert.InDelta(t, 2, r.Totals.Memory.TotalRequestedGiB, delta)
		require.NotNil(t, r.Totals.Memory.NetPercent)
		assert.InDelta(t, 50, *r.Totals.Memory.NetPercent, delta)
		require.Len(t, r.ByCluster, 1)
		assert.Equal(t, "example-cluster", r.ByCluster[0].Cluster)
		require.Len(t, r.ByNamespace, 1)
		assert.Equal(t, "example-namespace", r.ByNamespace[0].Namespace)
		assert.Equal(t, service.SavingsCounts{Total: 2, Included: 1, SkippedNoAnalysis: 1}, r.Tailorings)
		require.NotNil(t, r.Pricing)
		assert.InDelta(t, 0.03, *r.Pricing.CPUPricePerCoreHour, delta)
	})
}

func TestGetTopGains_Response(t *testing.T) {
	tl := analyzed("example-namespace", "my-app", "example-cluster", replicas(3), ctr("app", "1", "1Gi", "500m", "512Mi"))
	rec := httptest.NewRecorder()
	NewHandler(newFakeClient(&tl)).GetTopGains(rec, httptest.NewRequest(http.MethodGet, "/api/v1/analytics/top-gains", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Data struct {
			Limit int                      `json:"limit"`
			ByCPU []map[string]interface{} `json:"byCPU"`
		} `json:"data"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Equal(t, 20, resp.Data.Limit, "default limit")
	require.Len(t, resp.Data.ByCPU, 1)
	assert.Equal(t, map[string]interface{}{
		"cluster":             "example-cluster",
		"namespace":           "example-namespace",
		"tailoring":           "my-app",
		"workloadKind":        "Deployment",
		"workloadName":        "my-app",
		"workloadNamespace":   "example-namespace",
		"container":           "app",
		"replicas":            3.0,
		"currentRequests":     map[string]interface{}{"cpu": "1", "memory": "1Gi"},
		"recommendedRequests": map[string]interface{}{"cpu": "500m", "memory": "512Mi"},
		"cpuSavingCores":      1.5,
		"memorySavingGiB":     1.5,
	}, resp.Data.ByCPU[0])
}

func getVerifiedSavings(t *testing.T, h *Handler, target string) (int, service.VerifiedSavingsReport, string) {
	t.Helper()
	w := httptest.NewRecorder()
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	var body struct {
		Data  service.VerifiedSavingsReport `json:"data"`
		Error string                        `json:"error"`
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
	assert.Equal(t, service.VerificationCounts{AwaitingRollout: 1, Observing: 1, Verified: 2, Regressed: 1, Inconclusive: 1}, got.Counts)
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
	assert.Equal(t, service.VerifiedChange{
		Namespace: "apps", Tailoring: "example-web", ApplyWith: "pullRequest", Provider: "github", PRNumber: 5, PRUrl: "https://example.com/pull/5",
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
	raw, err := json.Marshal(service.BuildVerifiedSavings(nil, service.SavingsPricing{}))
	require.NoError(t, err)
	assert.JSONEq(t, `{"totals":{"cpuCores":0,"memoryGiB":0},"counts":{"awaitingRollout":0,"observing":0,"verified":0,"regressed":0,"inconclusive":0},"changes":[]}`, string(raw))
}
