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
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestSummarizeSignals(t *testing.T) {
	signals := func(name string, throttled, ooms int32) autoscalingv1alpha1.ContainerSignals {
		return autoscalingv1alpha1.ContainerSignals{Name: name, CPUThrottledPercent: &throttled, OOMKills: &ooms}
	}
	unlimited := func(name string) autoscalingv1alpha1.ContainerSignals {
		s := signals(name, 0, 0)
		s.NoCPULimit = true
		return s
	}
	oomUnknown := signals("b", 0, 0)
	oomUnknown.OOMKills = nil
	tests := []struct {
		name       string
		containers []string
		signals    []autoscalingv1alpha1.ContainerSignals
		want       signalSummary
	}{
		{name: "no containers"},
		{name: "nothing known", containers: []string{"a"}, want: signalSummary{unknown: true}},
		{name: "not throttled", containers: []string{"a"}, signals: []autoscalingv1alpha1.ContainerSignals{signals("a", 0, 0)},
			want: signalSummary{oomKills: ptr.To[int32](0), maxThrottled: ptr.To[int32](0)}},
		{name: "no cpu limits", containers: []string{"a", "b"}, signals: []autoscalingv1alpha1.ContainerSignals{unlimited("a"), unlimited("b")},
			want: signalSummary{oomKills: ptr.To[int32](0), maxThrottled: ptr.To[int32](0), noCPULimit: true}},
		{name: "one cpu limit", containers: []string{"a", "b"}, signals: []autoscalingv1alpha1.ContainerSignals{unlimited("a"), signals("b", 7, 1)},
			want: signalSummary{oomKills: ptr.To[int32](1), maxThrottled: ptr.To[int32](7)}},
		{name: "one container without signals", containers: []string{"a", "b"}, signals: []autoscalingv1alpha1.ContainerSignals{unlimited("a")},
			want: signalSummary{oomKills: ptr.To[int32](0), maxThrottled: ptr.To[int32](0), unknown: true}},
		{name: "one signal unknown", containers: []string{"a", "b"}, signals: []autoscalingv1alpha1.ContainerSignals{signals("a", 41, 2), oomUnknown},
			want: signalSummary{oomKills: ptr.To[int32](2), maxThrottled: ptr.To[int32](41), unknown: true}},
		{name: "several containers", containers: []string{"a", "b"}, signals: []autoscalingv1alpha1.ContainerSignals{signals("a", 7, 1), signals("b", 41, 2)},
			want: signalSummary{oomKills: ptr.To[int32](3), maxThrottled: ptr.To[int32](41)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &autoscalingv1alpha1.AnalysisResult{Signals: tt.signals}
			for _, name := range tt.containers {
				a.Containers = append(a.Containers, autoscalingv1alpha1.ContainerRecommendation{Name: name})
			}
			assert.Equal(t, tt.want, summarizeSignals(a))
		})
	}
}

// TestHandler_SafetySignals checks the fields the list, the statistics and the
// detail endpoint add for a workload with too little cpu or memory.
func TestHandler_SafetySignals(t *testing.T) {
	short := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: "example-api", Namespace: "apps"},
		Status: autoscalingv1alpha1.TailoringStatus{
			Provisioning: autoscalingv1alpha1.ProvisioningUnder,
			LastAnalysis: &autoscalingv1alpha1.AnalysisResult{Signals: []autoscalingv1alpha1.ContainerSignals{
				{Name: "app", CPUThrottledPercent: ptr.To[int32](41), OOMKills: ptr.To[int32](2)},
			}},
		},
	}
	pending := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "apps"}}
	unlimited := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: "unlimited", Namespace: "apps"},
		Status: autoscalingv1alpha1.TailoringStatus{LastAnalysis: &autoscalingv1alpha1.AnalysisResult{
			Containers: []autoscalingv1alpha1.ContainerRecommendation{{Name: "app"}},
			Signals:    []autoscalingv1alpha1.ContainerSignals{{Name: "app", CPUThrottledPercent: ptr.To[int32](0), NoCPULimit: true}},
		}},
	}
	h := NewHandler(newFakeClient(short, pending, unlimited))
	get := func(handler http.HandlerFunc, path string) map[string]any {
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body struct{ Data any }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		if list, ok := body.Data.([]any); ok {
			out := map[string]any{}
			for _, item := range list {
				out[item.(map[string]any)["name"].(string)] = item
			}
			return out
		}
		return body.Data.(map[string]any)
	}

	list := get(h.ListTailorings, "/api/v1/tailorings")
	app := list["example-api"].(map[string]any)
	assert.Equal(t, "underProvisioned", app["provisioning"])
	assert.InDelta(t, 2, app["oomKills"], 0)
	assert.InDelta(t, 41, app["maxCpuThrottledPercent"], 0)
	for _, field := range []string{"provisioning", "oomKills", "maxCpuThrottledPercent", "noCPULimit", "signalsUnknown"} {
		assert.NotContains(t, list["pending"], field, "unknown is absent")
	}
	assert.NotContains(t, app, "noCPULimit")
	assert.NotContains(t, app, "signalsUnknown")
	assert.Equal(t, true, list["unlimited"].(map[string]any)["noCPULimit"])
	assert.Equal(t, true, list["unlimited"].(map[string]any)["signalsUnknown"], "the OOM kills are unknown")

	assert.InDelta(t, 1, get(h.GetDashboardStats, "/api/v1/dashboard/stats")["underProvisioned"], 0)

	status := get(h.GetTailoring, "/api/v1/tailorings/apps/example-api")["status"].(map[string]any)
	assert.Equal(t, "underProvisioned", status["provisioning"])
	assert.Equal(t, []any{map[string]any{"name": "app", "cpuThrottledPercent": 41.0, "oomKills": 2.0}},
		status["lastAnalysis"].(map[string]any)["signals"])
}

func TestHandler_Confidence(t *testing.T) {
	analyzed := func(name string, c *autoscalingv1alpha1.AnalysisConfidence) *autoscalingv1alpha1.Tailoring {
		return &autoscalingv1alpha1.Tailoring{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps"},
			Status:     autoscalingv1alpha1.TailoringStatus{LastAnalysis: &autoscalingv1alpha1.AnalysisResult{Confidence: c}},
		}
	}
	h := NewHandler(newFakeClient(
		analyzed("quiet", &autoscalingv1alpha1.AnalysisConfidence{Score: 0, Level: autoscalingv1alpha1.ConfidenceLow}),
		analyzed("before-upgrade", nil),
	))
	rec := httptest.NewRecorder()
	h.ListTailorings(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tailorings", nil))
	var body struct{ Data []map[string]any }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Data, 2)
	for _, item := range body.Data {
		if item["name"] == "before-upgrade" {
			assert.NotContains(t, item, "confidenceScore")
			assert.NotContains(t, item, "confidenceLevel")
			continue
		}
		assert.InDelta(t, 0, item["confidenceScore"], 0, "a score of 0 is not absent")
		assert.Equal(t, "low", item["confidenceLevel"])
	}
}
