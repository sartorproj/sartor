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

package controller

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// historyContainer builds a container with per-pod requests; "" leaves one unset.
func historyContainer(curCPU, curMem, recCPU, recMem string) autoscalingv1alpha1.ContainerRecommendation {
	values := func(cpu, mem string) autoscalingv1alpha1.ResourceRequirements {
		v := &autoscalingv1alpha1.ResourceValues{}
		if cpu != "" {
			v.CPU = q(cpu)
		}
		if mem != "" {
			v.Memory = q(mem)
		}
		return autoscalingv1alpha1.ResourceRequirements{Requests: v}
	}
	return autoscalingv1alpha1.ContainerRecommendation{
		Name: "app", Current: values(curCPU, curMem), Recommended: values(recCPU, recMem),
	}
}

func historyAnalysis(replicas *int32, containers ...autoscalingv1alpha1.ContainerRecommendation) *autoscalingv1alpha1.AnalysisResult {
	return &autoscalingv1alpha1.AnalysisResult{Replicas: replicas, Containers: containers}
}

func TestRecommendationPoint(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name         string
		analysis     *autoscalingv1alpha1.AnalysisResult
		wantCPU      *int64
		wantMemory   *int64
		wantReplicas *int32
	}{
		{
			name:         "sums the recommended requests of all containers",
			analysis:     historyAnalysis(ptr.To[int32](3), historyContainer("1", "1Gi", "250m", "256Mi"), historyContainer("500m", "512Mi", "50m", "64Mi")),
			wantCPU:      ptr.To[int64](300),
			wantMemory:   ptr.To[int64](320),
			wantReplicas: ptr.To[int32](3),
		},
		{
			name:       "container without a recommendation counts at its current request",
			analysis:   historyAnalysis(nil, historyContainer("1", "1Gi", "250m", "256Mi"), historyContainer("500m", "512Mi", "", "")),
			wantCPU:    ptr.To[int64](750),
			wantMemory: ptr.To[int64](768),
		},
		{
			name:       "missing request unsets only that resource",
			analysis:   historyAnalysis(nil, historyContainer("1", "1Gi", "250m", "256Mi"), historyContainer("", "512Mi", "", "64Mi")),
			wantMemory: ptr.To[int64](320),
		},
		{
			name:     "no requests at all",
			analysis: historyAnalysis(nil, autoscalingv1alpha1.ContainerRecommendation{Name: "app"}),
		},
		{
			name:         "no containers is unknown, not zero",
			analysis:     historyAnalysis(ptr.To[int32](2)),
			wantReplicas: ptr.To[int32](2),
		},
		{
			name:         "scaled to zero is kept apart from unknown replicas",
			analysis:     historyAnalysis(ptr.To[int32](0), historyContainer("", "", "100m", "128Mi")),
			wantCPU:      ptr.To[int64](100),
			wantMemory:   ptr.To[int64](128),
			wantReplicas: ptr.To[int32](0),
		},
		{
			name:       "memory is rounded up once, after summing",
			analysis:   historyAnalysis(nil, historyContainer("", "", "100m", "1572864"), historyContainer("", "", "1", "1572865")),
			wantCPU:    ptr.To[int64](1100),
			wantMemory: ptr.To[int64](4),
		},
		{
			name:       "negative and implausible recommendations are treated as missing",
			analysis:   historyAnalysis(nil, historyContainer("1", "1Gi", "-1", "8Ei")),
			wantCPU:    ptr.To[int64](1000),
			wantMemory: ptr.To[int64](1024),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := appendRecommendation(nil, tt.analysis, now)
			require.Len(t, got, 1)
			assert.True(t, got[0].Time.Time.Equal(now))
			assert.Equal(t, tt.wantCPU, got[0].CPURequestMilli)
			assert.Equal(t, tt.wantMemory, got[0].MemoryRequestMiB)
			assert.Equal(t, tt.wantReplicas, got[0].Replicas)
		})
	}
}

func TestAppendRecommendation_Days(t *testing.T) {
	at := func(value string) time.Time {
		parsed, err := time.Parse(time.RFC3339, value)
		require.NoError(t, err)
		return parsed
	}
	// Each analysis recommends (index + 1) millicores, so the values tell
	// which analysis a kept point came from.
	tests := []struct {
		name      string
		analyses  []string
		wantTimes []string
		wantCPU   []int64
	}{
		{
			name:      "later analysis on the same day replaces the point",
			analyses:  []string{"2026-01-01T00:00:00Z", "2026-01-01T06:00:00Z", "2026-01-01T23:59:59Z"},
			wantTimes: []string{"2026-01-01T23:59:59Z"},
			wantCPU:   []int64{3},
		},
		{
			name:      "midnight UTC starts a new day",
			analyses:  []string{"2026-01-01T23:59:59Z", "2026-01-02T00:00:00Z"},
			wantTimes: []string{"2026-01-01T23:59:59Z", "2026-01-02T00:00:00Z"},
			wantCPU:   []int64{1, 2},
		},
		{
			name:      "days are UTC whatever the controller's time zone",
			analyses:  []string{"2026-01-01T23:30:00-05:00", "2026-01-02T01:00:00-05:00", "2026-01-02T20:00:00-05:00"},
			wantTimes: []string{"2026-01-02T06:00:00Z", "2026-01-03T01:00:00Z"},
			wantCPU:   []int64{2, 3},
		},
		{
			name:      "days without an analysis leave a gap",
			analyses:  []string{"2026-01-01T12:00:00Z", "2026-01-05T12:00:00Z"},
			wantTimes: []string{"2026-01-01T12:00:00Z", "2026-01-05T12:00:00Z"},
			wantCPU:   []int64{1, 2},
		},
		{
			name:      "clock moving backwards within a day",
			analyses:  []string{"2026-01-01T12:00:00Z", "2026-01-01T09:00:00Z"},
			wantTimes: []string{"2026-01-01T09:00:00Z"},
			wantCPU:   []int64{2},
		},
		{
			name:      "clock moving backwards across days keeps the order and the later points",
			analyses:  []string{"2026-01-01T12:00:00Z", "2026-01-03T12:00:00Z", "2026-01-02T12:00:00Z", "2026-01-01T18:00:00Z"},
			wantTimes: []string{"2026-01-01T18:00:00Z", "2026-01-02T12:00:00Z", "2026-01-03T12:00:00Z"},
			wantCPU:   []int64{4, 3, 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var history []autoscalingv1alpha1.RecommendationPoint
			for i, value := range tt.analyses {
				c := historyContainer("", "", "", "1Mi")
				c.Recommended.Requests.CPU = resource.NewMilliQuantity(int64(i+1), resource.DecimalSI)
				history = appendRecommendation(history, historyAnalysis(nil, c), at(value))
			}
			require.Len(t, history, len(tt.wantTimes))
			for i, p := range history {
				assert.Equal(t, tt.wantTimes[i], p.Time.UTC().Format(time.RFC3339))
				assert.Equal(t, tt.wantCPU[i], *p.CPURequestMilli)
			}
		})
	}
}

func TestAppendRecommendation_KeepsNewest35(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	analysis := historyAnalysis(ptr.To[int32](100), historyContainer("", "", "128", "1Ti"))
	var history []autoscalingv1alpha1.RecommendationPoint
	for day := range 100 {
		history = appendRecommendation(history, analysis, start.AddDate(0, 0, day))
		require.LessOrEqual(t, len(history), 35)
	}
	require.Len(t, history, 35)
	assert.Equal(t, start.AddDate(0, 0, 65), history[0].Time.Time)
	assert.Equal(t, start.AddDate(0, 0, 99), history[34].Time.Time)

	raw, err := json.Marshal(history)
	require.NoError(t, err)
	assert.Less(t, len(raw), 5*1024, "a full history of a large workload stays small")
}

func TestAppendRecommendation_DoesNotModifyInput(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	analysis := historyAnalysis(ptr.To[int32](1), historyContainer("", "", "100m", "128Mi"))
	history := appendRecommendation(nil, analysis, now)
	before := history[0].DeepCopy()

	updated := appendRecommendation(history, historyAnalysis(nil, historyContainer("", "", "200m", "256Mi")), now.Add(time.Hour))
	assert.Equal(t, *before, history[0])
	assert.Equal(t, int64(200), *updated[0].CPURequestMilli)

	*analysis.Replicas = 9
	assert.Equal(t, int32(1), *history[0].Replicas, "the point does not share memory with the analysis")

	assert.Equal(t, history, appendRecommendation(history, nil, now), "no analysis adds nothing")
}

// TestEnvtest_RecommendationHistory runs analyses over three days against an
// API server with the generated CRD, which drops fields it does not know, and
// checks what is persisted.
func TestEnvtest_RecommendationHistory(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; envtest binaries unavailable")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: unitScheme(t)})
	require.NoError(t, err)

	ctx := context.Background()
	server := replicaPrometheus(t, "3")
	require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "example"}}))
	objs := reconcileFixtures(server.URL)
	atelier := objs[0].(*autoscalingv1alpha1.Atelier)
	atelier.Spec.GitProvider = autoscalingv1alpha1.GitProviderConfig{
		Type:      autoscalingv1alpha1.GitProviderGitHub,
		SecretRef: corev1.SecretReference{Name: "git", Namespace: "sartor"},
	}
	for _, obj := range objs {
		require.NoError(t, c.Create(ctx, obj))
	}

	var now time.Time
	r := &TailoringReconciler{
		Client: c, Scheme: c.Scheme(), AnalysisInterval: 6 * time.Hour,
		now:    func() time.Time { return now },
		jitter: func(*autoscalingv1alpha1.Tailoring) float64 { return 0 },
	}
	key := types.NamespacedName{Namespace: "example", Name: "web"}
	analyzeAt := func(at time.Time) *autoscalingv1alpha1.Tailoring {
		t.Helper()
		now = at
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
		tl := &autoscalingv1alpha1.Tailoring{}
		require.NoError(t, c.Get(ctx, key, tl))
		return tl
	}

	// Start after the real creation time: first analyses are scheduled from it.
	day1 := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1).Add(6 * time.Hour)
	first := analyzeAt(day1).Status
	require.Len(t, first.RecommendationHistory, 1)
	p := first.RecommendationHistory[0]
	assert.True(t, p.Time.Time.Equal(day1))
	assert.Equal(t, ptr.To[int32](3), p.Replicas)
	requests := first.LastAnalysis.Containers[0].Recommended.Requests
	assert.Equal(t, ptr.To(requests.CPU.MilliValue()), p.CPURequestMilli)
	require.NotNil(t, p.MemoryRequestMiB)

	sameDay := analyzeAt(day1.Add(7 * time.Hour)).Status.RecommendationHistory
	require.Len(t, sameDay, 1)
	assert.True(t, sameDay[0].Time.Time.Equal(day1.Add(7*time.Hour)))

	nextDay := analyzeAt(day1.AddDate(0, 0, 1)).Status.RecommendationHistory
	require.Len(t, nextDay, 2)
	assert.Equal(t, sameDay[0], nextDay[0])

	server.Close()
	failed := analyzeAt(day1.AddDate(0, 0, 2)).Status
	assert.Equal(t, int32(1), failed.ConsecutiveFailures)
	assert.Equal(t, nextDay, failed.RecommendationHistory, "a failed analysis neither adds nor drops a point")
}
