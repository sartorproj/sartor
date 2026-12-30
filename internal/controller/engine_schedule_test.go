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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestAnalysisDueIn(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	analysis := func(age time.Duration) *autoscalingv1alpha1.AnalysisResult {
		return &autoscalingv1alpha1.AnalysisResult{Timestamp: metav1.NewTime(now.Add(-age))}
	}

	tests := []struct {
		name       string
		interval   time.Duration
		offset     float64
		generation int64
		observed   int64
		created    time.Duration
		failures   int32
		next       *time.Duration
		last       *autoscalingv1alpha1.AnalysisResult
		want       time.Duration
	}{
		{name: "never analyzed", generation: 1, want: 0},
		{name: "never analyzed, spread after creation", generation: 1, offset: 0.5, want: 5 * time.Minute},
		{name: "never analyzed, created long ago", generation: 1, offset: 0.5, created: 48 * time.Hour, want: 0},
		{name: "zero timestamp", generation: 1, observed: 1, last: &autoscalingv1alpha1.AnalysisResult{}, want: 0},
		{name: "fresh, spec unchanged", generation: 1, observed: 1, last: analysis(time.Hour), want: 5 * time.Hour},
		{name: "fresh, spec changed: no fresh queries", generation: 2, observed: 1, last: analysis(time.Hour), want: 5 * time.Hour},
		{name: "fresh, status written by older controller (observed 0)", generation: 3, observed: 0, last: analysis(time.Minute), want: 6*time.Hour - time.Minute},
		{name: "fresh, with spread offset", generation: 1, observed: 1, offset: 0.5, last: analysis(time.Hour), want: 5*time.Hour + 18*time.Minute},
		{name: "stale", generation: 1, observed: 1, last: analysis(7 * time.Hour), want: 0},
		{name: "exactly at interval", generation: 1, observed: 1, last: analysis(6 * time.Hour), want: 0},
		{name: "custom interval", interval: 30 * time.Minute, generation: 1, observed: 1, last: analysis(10 * time.Minute), want: 20 * time.Minute},
		{name: "future timestamp capped at one interval", generation: 1, observed: 1, last: analysis(-48 * time.Hour), want: 6 * time.Hour},
		{name: "failure backoff wins over a fresh analysis", generation: 1, observed: 1, last: analysis(7 * time.Hour), failures: 2, next: ptrDuration(10 * time.Minute), want: 10 * time.Minute},
		{name: "failure backoff elapsed", generation: 1, observed: 1, failures: 3, next: ptrDuration(-time.Second), want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Engine{
				AnalysisInterval: tt.interval,
				Now:              func() time.Time { return now },
				Jitter:           func(*autoscalingv1alpha1.Tailoring) float64 { return tt.offset },
			}
			tl := &autoscalingv1alpha1.Tailoring{
				ObjectMeta: metav1.ObjectMeta{Generation: tt.generation, CreationTimestamp: metav1.NewTime(now.Add(-tt.created))},
				Status: autoscalingv1alpha1.TailoringStatus{
					LastAnalysis: tt.last, ObservedGeneration: tt.observed, ConsecutiveFailures: tt.failures,
				},
			}
			if tt.next != nil {
				tl.Status.NextAnalysisTime = &metav1.Time{Time: now.Add(*tt.next)}
			}
			if got := r.analysisDueIn(tl); got != tt.want {
				t.Fatalf("analysisDueIn = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestSchedule_ManyTailoringsCreatedAtOnceAreSpread: Tailorings created in the
// same second get their first analyses spread over the startup window, and
// later analyses stay spread even if they all ran at the same moment.
func TestSchedule_ManyTailoringsCreatedAtOnceAreSpread(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	r := &Engine{AnalysisInterval: 6 * time.Hour, Now: func() time.Time { return now }}

	const n = 500
	window := r.startupSpread()
	require.Equal(t, maxStartupSpread, window)
	buckets := make([]int, 20)
	periodic := make([]int, 20)
	for i := 0; i < n; i++ {
		tl := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("app-%d", i), Namespace: "apps",
			UID:               types.UID(fmt.Sprintf("0b6c%04d-1f2e-4c3d-9a8b-%012d", i, i*7919)),
			CreationTimestamp: metav1.NewTime(now),
		}}
		due := r.analysisDueIn(tl)
		require.GreaterOrEqual(t, due, time.Duration(0))
		require.Less(t, due, window)
		buckets[int(due*time.Duration(len(buckets))/window)]++

		// All analyzed at the same moment: next analyses spread over interval/10.
		tl.Status.LastAnalysis = &autoscalingv1alpha1.AnalysisResult{Timestamp: metav1.NewTime(now)}
		next := r.analysisDueIn(tl) - r.analysisInterval()
		require.GreaterOrEqual(t, next, time.Duration(0))
		require.Less(t, next, r.analysisInterval()/10)
		periodic[int(next*time.Duration(len(periodic))/(r.analysisInterval()/10))]++
	}
	for i := range buckets {
		// Uniform would be 25 per bucket.
		assert.LessOrEqual(t, buckets[i], 50, "first analyses bunch up in bucket %d: %v", i, buckets)
		assert.Positive(t, buckets[i], "first analyses: empty bucket %d: %v", i, buckets)
		assert.LessOrEqual(t, periodic[i], 50, "periodic analyses bunch up in bucket %d: %v", i, periodic)
	}
}

func ptrDuration(d time.Duration) *time.Duration { return &d }
