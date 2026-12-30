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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/service"
)

func exampleExplanation() *autoscalingv1alpha1.RecommendationExplanation {
	q := resource.MustParse("100m")
	return &autoscalingv1alpha1.RecommendationExplanation{
		Strategy: "percentile",
		Containers: []autoscalingv1alpha1.ContainerExplanation{{
			Name: "app",
			CPU: autoscalingv1alpha1.ResourceExplanation{
				Request: autoscalingv1alpha1.ValueDerivation{Value: &q, Steps: []autoscalingv1alpha1.CalculationStep{{
					Key: "totalMedian", Label: "Median CPU usage of all pods together", Basis: autoscalingv1alpha1.StepBasisTotal,
					Output: autoscalingv1alpha1.StepValue{Value: "780", Unit: autoscalingv1alpha1.StepUnitMillicores},
				}}},
				Limit: autoscalingv1alpha1.ValueDerivation{Reason: "No cpu usage was measured."},
			},
			Guards: []autoscalingv1alpha1.AppliedGuard{{
				Guard: autoscalingv1alpha1.GuardRuntimeMemoryCap, Resource: "memory", Clamped: true,
				Message: "The memory limit was raised from 256Mi to 512Mi to fit --max-old-space-size=384 (env NODE_OPTIONS).",
			}},
			Warnings: []string{"To lower the memory limit, lower --max-old-space-size=384 together with it."},
		}},
		AutoscalingFit: &autoscalingv1alpha1.AutoscalingFit{Rule: "noChange"},
		Policy: &autoscalingv1alpha1.AppliedPolicy{
			MemoryLimit: autoscalingv1alpha1.MemoryLimitEqualsRequest, CPULimit: autoscalingv1alpha1.CPUNoLimit,
			MemoryRequestPercentile: 95, RuntimeMemoryCap: "enabled", Source: "default",
		},
		LimitRange: &autoscalingv1alpha1.LimitRangeConstraints{Names: []string{"example-limits"}},
	}
}

func getExplanation(t *testing.T, mux *http.ServeMux, method, path string) (int, Response, service.ExplanationResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	var resp Response
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), rec.Body.String())
	var data service.ExplanationResponse
	if resp.Data != nil {
		raw, err := json.Marshal(resp.Data)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &data))
	}
	return rec.Code, resp, data
}

func TestGetTailoringExplanation(t *testing.T) {
	analyzedAt := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	tailoring := func(name string, analysis *autoscalingv1alpha1.AnalysisResult) *autoscalingv1alpha1.Tailoring {
		return &autoscalingv1alpha1.Tailoring{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps"},
			Status:     autoscalingv1alpha1.TailoringStatus{LastAnalysis: analysis},
		}
	}
	mux := http.NewServeMux()
	NewHandler(newFakeClient(
		tailoring("example-api", &autoscalingv1alpha1.AnalysisResult{
			Timestamp: analyzedAt, AnalysisWindow: metav1.Duration{Duration: 168 * time.Hour}, Explanation: exampleExplanation(),
		}),
		tailoring("never-analyzed", nil),
		tailoring("old-status", &autoscalingv1alpha1.AnalysisResult{Timestamp: analyzedAt}),
		tailoring("no-samples", &autoscalingv1alpha1.AnalysisResult{
			Timestamp: analyzedAt, Explanation: &autoscalingv1alpha1.RecommendationExplanation{Strategy: "percentile"},
		}),
	)).RegisterRoutes(mux)

	t.Run("explanation", func(t *testing.T) {
		code, resp, data := getExplanation(t, mux, http.MethodGet, "/api/v1/tailorings/apps/example-api/explanation")
		require.Equal(t, http.StatusOK, code)
		assert.True(t, resp.Success)
		assert.Equal(t, "apps", data.Namespace)
		assert.Equal(t, "example-api", data.Name)
		assert.Equal(t, "percentile", data.Strategy)
		assert.Equal(t, "168h0m0s", data.Window)
		require.NotNil(t, data.AnalyzedAt)
		assert.True(t, data.AnalyzedAt.Equal(&analyzedAt))
		require.Len(t, data.Containers, 1)
		steps := data.Containers[0].CPU.Request.Steps
		require.Len(t, steps, 1)
		assert.Equal(t, autoscalingv1alpha1.StepBasisTotal, steps[0].Basis)
		assert.Equal(t, "100m", data.Containers[0].CPU.Request.Value.String())
		assert.Nil(t, data.Containers[0].CPU.Limit.Value)
		assert.NotEmpty(t, data.Containers[0].CPU.Limit.Reason)
		require.NotNil(t, data.AutoscalingFit)
		require.NotNil(t, data.Policy)
		assert.Equal(t, autoscalingv1alpha1.CPUNoLimit, data.Policy.CPULimit)
		require.NotNil(t, data.LimitRange)
		require.Len(t, data.Containers[0].Guards, 1)
		assert.Len(t, data.Containers[0].Warnings, 1)
		assert.Empty(t, data.Reason)
	})

	for _, tt := range []struct{ name, reason string }{
		{"never-analyzed", "not been analyzed"},
		{"old-status", "did not record an explanation"},
		{"no-samples", "no usage samples"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tailorings/apps/"+tt.name+"/explanation", nil))
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Contains(t, rec.Body.String(), `"containers":[]`, "an explicit empty result")
			_, _, data := getExplanation(t, mux, http.MethodGet, "/api/v1/tailorings/apps/"+tt.name+"/explanation")
			assert.Contains(t, data.Reason, tt.reason)
		})
	}

	t.Run("detail response carries the status field", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tailorings/apps/example-api", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), `"explanation":{`)
	})

	t.Run("empty name", func(t *testing.T) {
		rec := httptest.NewRecorder()
		NewHandler(newFakeClient()).GetTailoring(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tailorings/apps//explanation", nil))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	for _, tt := range []struct {
		name, method, path string
		want               int
	}{
		{"unknown tailoring", http.MethodGet, "/api/v1/tailorings/apps/missing/explanation", http.StatusNotFound},
		{"write method", http.MethodPost, "/api/v1/tailorings/apps/example-api/explanation", http.StatusMethodNotAllowed},
		{"unknown sub-resource", http.MethodGet, "/api/v1/tailorings/apps/example-api/other", http.StatusBadRequest},
		{"too deep", http.MethodGet, "/api/v1/tailorings/apps/example-api/explanation/x", http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, nil))
			assert.Equal(t, tt.want, rec.Code, rec.Body.String())
		})
	}
}

// usageProm is a fake Prometheus answering range queries with a sample at
// every step for queries starting with one of values' prefixes.
type usageProm struct {
	mu      sync.Mutex
	queries []string
	values  map[string]string
}

func (p *usageProm) serve(w http.ResponseWriter, r *http.Request) {
	q := r.FormValue("query")
	p.mu.Lock()
	p.queries = append(p.queries, q)
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !strings.HasSuffix(r.URL.Path, "query_range") {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
		return
	}
	start, _ := strconv.ParseFloat(r.FormValue("start"), 64)
	end, _ := strconv.ParseFloat(r.FormValue("end"), 64)
	step, _ := strconv.ParseFloat(r.FormValue("step"), 64)
	var result []any
	for prefix, v := range p.values {
		if !strings.HasPrefix(q, prefix) {
			continue
		}
		var vals [][]any
		for ts := start; ts <= end; ts += step {
			vals = append(vals, []any{ts, v})
		}
		result = append(result, map[string]any{"metric": map[string]string{}, "values": vals})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "success",
		"data": map[string]any{"resultType": "matrix", "result": result}})
}

func (p *usageProm) last(prefix string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := len(p.queries) - 1; i >= 0; i-- {
		if strings.HasPrefix(p.queries[i], prefix) {
			return p.queries[i]
		}
	}
	return ""
}

func TestGetPrometheusMetrics_Aggregation(t *testing.T) {
	setup := func(t *testing.T, clusterLabel string, values map[string]string) (*http.ServeMux, *usageProm) {
		p := &usageProm{values: values}
		srv := httptest.NewServer(http.HandlerFunc(p.serve))
		t.Cleanup(srv.Close)
		atelier := &autoscalingv1alpha1.Atelier{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec: autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{
				URL: srv.URL, ClusterLabel: clusterLabel,
			}},
		}
		mux := http.NewServeMux()
		NewHandler(newFakeClient(atelier)).RegisterRoutes(mux)
		return mux, p
	}
	params := func(extra ...string) string {
		v := url.Values{"namespace": {"apps"}, "name": {"example-api"}, "containerName": {"app"}, "resourceType": {"cpu"}}
		for i := 0; i+1 < len(extra); i += 2 {
			v.Set(extra[i], extra[i+1])
		}
		return "/api/v1/prometheus/metrics?" + v.Encode()
	}
	get := func(mux *http.ServeMux, path string) (int, string) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code, rec.Body.String()
	}
	decode := func(t *testing.T, body string) service.UsageSeriesResponse {
		var resp struct {
			Data service.UsageSeriesResponse `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &resp), body)
		return resp.Data
	}

	t.Run("legacy response without the new parameters", func(t *testing.T) {
		mux, p := setup(t, "", map[string]string{"max(": "0.5"})
		code, body := get(mux, params("perPod", "true"))
		require.Equal(t, http.StatusOK, code, body)
		var resp struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &resp), "the legacy array: %s", body)
		assert.NotEmpty(t, resp.Data)
		q := p.last("max(")
		assert.Contains(t, q, "[1m]", "the legacy query keeps its 1m rate window")
		assert.NotContains(t, q, "max by (namespace, pod)")
	})

	for _, agg := range []string{"max", "avg", "sum"} {
		t.Run(agg, func(t *testing.T) {
			mux, p := setup(t, "", map[string]string{agg + "(": "0.25", "count(max by": "3"})
			code, body := get(mux, params("aggregation", agg, "include", "podCount"))
			require.Equal(t, http.StatusOK, code, body)
			data := decode(t, body)
			assert.Equal(t, agg, data.Aggregation)
			assert.Equal(t, "cores", data.Unit)
			assert.Equal(t, "5m0s", data.RateWindow)
			assert.Equal(t, int64(18), data.StepSeconds)
			require.NotEmpty(t, data.Points)
			require.Len(t, data.PodCount, len(data.Points))
			assert.InDelta(t, 0.25, *data.Points[0].Value, 1e-9)
			assert.InDelta(t, 3.0, data.PodCount[0].Value, 1e-9)
			assert.Contains(t, p.last(agg+"("), "[5m]")
		})
	}

	t.Run("include alone defaults to max", func(t *testing.T) {
		mux, p := setup(t, "", map[string]string{"max(max by": "1", "count(max by": "2"})
		code, body := get(mux, params("include", "podCount"))
		require.Equal(t, http.StatusOK, code, body)
		assert.Equal(t, "max", decode(t, body).Aggregation)
		assert.NotEmpty(t, p.last("max(max by"))
	})

	t.Run("pod count is null unless requested", func(t *testing.T) {
		mux, _ := setup(t, "", map[string]string{"avg(": "1"})
		code, body := get(mux, params("aggregation", "avg", "resourceType", "memory"))
		require.Equal(t, http.StatusOK, code, body)
		assert.Contains(t, body, `"podCount":null`)
		data := decode(t, body)
		assert.Equal(t, "MiB", data.Unit)
		assert.Empty(t, data.RateWindow)
	})

	t.Run("cluster label", func(t *testing.T) {
		mux, p := setup(t, "cluster", map[string]string{"avg(": "1"})
		code, body := get(mux, params("aggregation", "avg", "cluster", "example-cluster"))
		require.Equal(t, http.StatusOK, code, body)
		assert.Contains(t, p.last("avg("), `cluster="example-cluster", namespace="apps"`)
	})

	t.Run("no samples", func(t *testing.T) {
		mux, _ := setup(t, "", nil)
		code, body := get(mux, params("aggregation", "avg", "include", "podCount"))
		require.Equal(t, http.StatusOK, code, body)
		assert.Contains(t, body, `"points":[]`)
		assert.Contains(t, body, `"podCount":[]`)
		assert.Contains(t, decode(t, body).Reason, "No cpu samples")
	})

	for _, tt := range []struct{ name, key, value string }{
		{"unknown aggregation", "aggregation", "p99"},
		{"injected aggregation", "aggregation", "max) or vector(1"},
		{"unknown include", "include", "replicas"},
		{"mixed include", "include", "podCount,replicas"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mux, p := setup(t, "", nil)
			code, body := get(mux, params(tt.key, tt.value))
			assert.Equal(t, http.StatusBadRequest, code, body)
			assert.Empty(t, p.queries, "rejected input must not reach Prometheus")
		})
	}
}
