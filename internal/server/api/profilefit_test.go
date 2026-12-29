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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestHandler_ProfileRecommendation(t *testing.T) {
	h := NewHandler(newFakeClient(
		&autoscalingv1alpha1.Tailoring{
			ObjectMeta: metav1.ObjectMeta{Name: "example-api", Namespace: "apps"},
			Status: autoscalingv1alpha1.TailoringStatus{ProfileRecommendation: &autoscalingv1alpha1.ProfileRecommendation{
				Pattern: "unknown", Strategy: "percentile", Reason: "The usage pattern is not known yet.",
				Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent":50}`)},
			}},
		},
		&autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "apps"}},
	))
	get := func(handler http.HandlerFunc, path string, data any) {
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		body := struct{ Data any }{data}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	}

	var list []map[string]any
	get(h.ListTailorings, "/api/v1/tailorings", &list)
	require.Len(t, list, 2)
	fields := []string{"workloadPattern", "recommendedStrategy", "profileConfidence", "profileMatchesActive"}
	for _, item := range list {
		if item["name"] == "pending" {
			for _, f := range fields {
				assert.NotContains(t, item, f)
			}
			continue
		}
		got := make([]any, 0, len(fields))
		for _, f := range fields {
			got = append(got, item[f])
		}
		assert.Equal(t, []any{"unknown", "percentile", 0.0, false}, got, "zero values are values")
	}

	var detail struct {
		Status struct{ ProfileRecommendation map[string]any }
	}
	get(h.GetTailoring, "/api/v1/tailorings/apps/example-api", &detail)
	assert.Equal(t, map[string]any{"maxChangePercent": 50.0}, detail.Status.ProfileRecommendation["parameters"])
	assert.Equal(t, false, detail.Status.ProfileRecommendation["applied"])
}
