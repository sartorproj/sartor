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

package analysis

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

const day = 24 * time.Hour

func ago(d time.Duration) *time.Time { return ptr.To(testNow.Add(-d)) }

func usageOf(p95CPU, p99CPU, p95Memory, p99Memory string) metricsapi.ContainerMetrics {
	return metricsapi.ContainerMetrics{ContainerName: "app", P95CPU: q(p95CPU), P99CPU: q(p99CPU), P95Memory: q(p95Memory), P99Memory: q(p99Memory)}
}

// steady is a container that ran unchanged for a month and gets 240m and 480Mi.
func steady() confidenceInput {
	recs := []strategy.Recommendation{{
		ContainerName: "app", Requests: strategy.ResourceValues{CPU: q("240m"), Memory: q("480Mi")}, Limits: strategy.ResourceValues{Memory: q("480Mi")},
	}}
	return confidenceInput{
		window: 7 * day, longer: 30 * day, now: testNow, recs: recs, all: recs,
		metrics: []metricsapi.ContainerMetrics{usageOf("200m", "220m", "400Mi", "420Mi")},
		safety: map[string]metricsapi.SafetySignals{"app": {
			ThrottledPercent: ptr.To(0.0), OOMKills: ptr.To[int32](0), OldestSample: ago(7 * day),
		}},
		signals: metricsapi.WindowSignals{
			Longer:      map[string]metricsapi.LongerUsage{"app": {ContainerMetrics: usageOf("210m", "230m", "390Mi", "430Mi"), OldestSample: ago(30 * day)}},
			LastRollout: ago(20 * day), OldestPod: ago(20 * day), Pods: ptr.To[int32](4), ShortLivedPods: ptr.To[int32](0),
		},
	}
}

func setUsage(ci *confidenceInput, window, longer metricsapi.ContainerMetrics) {
	ci.metrics = []metricsapi.ContainerMetrics{window}
	ci.signals.Longer["app"] = metricsapi.LongerUsage{ContainerMetrics: longer, OldestSample: ago(30 * day)}
}

func setHistory(ci *confidenceInput, d time.Duration) {
	s, l := ci.safety["app"], ci.signals.Longer["app"]
	s.OldestSample, l.OldestSample = ago(min(d, ci.window)), ago(d)
	ci.safety["app"], ci.signals.Longer["app"] = s, l
}

func TestConfidenceScore(t *testing.T) {
	const (
		high, medium, low = autoscalingv1alpha1.ConfidenceHigh, autoscalingv1alpha1.ConfidenceMedium, autoscalingv1alpha1.ConfidenceLow
		short             = autoscalingv1alpha1.ConfidenceShortHistory
		rollout           = autoscalingv1alpha1.ConfidenceRecentRollout
		pods              = autoscalingv1alpha1.ConfidenceShortLivedPods
		quiet             = autoscalingv1alpha1.ConfidenceQuietWindow
		disagree          = autoscalingv1alpha1.ConfidenceWindowsDisagree
		missing           = autoscalingv1alpha1.ConfidenceMissingSignals
	)
	tests := []struct {
		name    string
		change  func(*confidenceInput)
		level   autoscalingv1alpha1.ConfidenceLevel
		reasons map[string]int32
		message string // of the first reason
	}{
		{name: "steady", change: func(*confidenceInput) {}, level: high},
		{name: "no cpu limit", change: func(ci *confidenceInput) {
			s := ci.safety["app"]
			s.NoCPULimit = true
			ci.safety["app"] = s
		}, level: high},

		{name: "half a day of data", change: func(ci *confidenceInput) { setHistory(ci, 12*time.Hour) }, level: low, reasons: map[string]int32{short: 60},
			message: "Container app has usage data for only 12 hours of the last 7 days."},
		{name: "half the window", change: func(ci *confidenceInput) { setHistory(ci, 84*time.Hour) }, level: medium, reasons: map[string]int32{short: 30}},
		{name: "a short window that is covered", change: func(ci *confidenceInput) {
			ci.window, ci.longer = 6*time.Hour, 30*day
			setHistory(ci, 30*day)
		}, level: high},
		{name: "nothing before the window", change: func(ci *confidenceInput) { setHistory(ci, 7*day) }, level: high, reasons: map[string]int32{short: 10},
			message: "The usage of container app goes back only 7 days, so there is nothing before the analysis window to compare it with."},
		{name: "unknown throttling series, known longer usage", change: func(ci *confidenceInput) {
			s := ci.safety["app"]
			s.OldestSample = nil
			ci.safety["app"] = s
		}, level: high},

		{name: "rolled out an hour ago", change: func(ci *confidenceInput) { ci.signals.LastRollout = ago(time.Hour) }, level: medium, reasons: map[string]int32{rollout: 25},
			message: "The newest version was rolled out 1 hour ago, so part of the usage in the last 7 days can be from an earlier version."},
		{name: "rolled out before most of the window", change: func(ci *confidenceInput) { ci.signals.LastRollout = ago(156 * time.Hour) }, level: high},
		{name: "a new workload is short history only", change: func(ci *confidenceInput) {
			setHistory(ci, 84*time.Hour)
			ci.signals.LastRollout = ago(84*time.Hour + time.Minute)
		}, level: medium, reasons: map[string]int32{short: 30}},
		{name: "a StatefulSet whose pods are new", change: func(ci *confidenceInput) { ci.signals.LastRollout, ci.signals.OldestPod = nil, ago(84*time.Hour) },
			level: high, reasons: map[string]int32{rollout: 13}, message: "The oldest running pod was created 3 days ago, so part of the usage in the last 7 days can be from an earlier version."},

		{name: "most pods live for minutes", change: func(ci *confidenceInput) {
			ci.signals.Pods, ci.signals.ShortLivedPods = ptr.To[int32](10), ptr.To[int32](5)
		},
			level: high, reasons: map[string]int32{pods: 15}, message: "5 of the 10 pods in the last 7 days lived for less than an hour, so startup usage weighs heavily."},
		{name: "a few short-lived pods", change: func(ci *confidenceInput) {
			ci.signals.Pods, ci.signals.ShortLivedPods = ptr.To[int32](10), ptr.To[int32](4)
		}, level: high},

		{name: "a quiet week", change: func(ci *confidenceInput) {
			setUsage(ci, usageOf("200m", "220m", "400Mi", "420Mi"), usageOf("440m", "450m", "400Mi", "420Mi"))
		}, level: low, reasons: map[string]int32{quiet: 55},
			message: "Usage was lower than usual in the last 7 days: the P95 cpu usage of container app was 200m, but 440m over the last 30 days, which is more than the recommendation covers."},
		{name: "a slightly quiet week", change: func(ci *confidenceInput) {
			setUsage(ci, usageOf("200m", "220m", "400Mi", "420Mi"), usageOf("200m", "220m", "400Mi", "546Mi"))
		}, level: high, reasons: map[string]int32{quiet: 15}},
		{name: "the recommendation covers the busier weeks", change: func(ci *confidenceInput) {
			setUsage(ci, usageOf("80m", "90m", "100Mi", "110Mi"), usageOf("200m", "220m", "400Mi", "420Mi"))
		}, level: high},
		{name: "small differences are noise", change: func(ci *confidenceInput) {
			ci.recs[0].Requests = strategy.ResourceValues{CPU: q("10m"), Memory: q("20Mi")}
			ci.recs[0].Limits = strategy.ResourceValues{}
			setUsage(ci, usageOf("10m", "10m", "20Mi", "20Mi"), usageOf("29m", "29m", "50Mi", "50Mi"))
		}, level: high},
		{name: "idle in the window", change: func(ci *confidenceInput) {
			setUsage(ci, usageOf("0", "0", "400Mi", "420Mi"), usageOf("300m", "300m", "400Mi", "420Mi"))
		}, level: low, reasons: map[string]int32{quiet: 55}},
		{name: "a busy week", change: func(ci *confidenceInput) {
			setUsage(ci, usageOf("200m", "220m", "400Mi", "420Mi"), usageOf("100m", "110m", "400Mi", "420Mi"))
		}, level: high, reasons: map[string]int32{disagree: 20},
			message: "Usage was higher than usual in the last 7 days: the P95 cpu usage of container app was 200m, but 100m over the last 30 days."},

		{name: "nothing can be read", change: func(ci *confidenceInput) {
			ci.safety, ci.signals = nil, metricsapi.WindowSignals{}
		}, level: medium, reasons: map[string]int32{missing: 30},
			message: "The metrics backend does not tell: cpu throttling, OOM kills, how the usage compares with earlier weeks."},
		{name: "a window too long to compare", change: func(ci *confidenceInput) {
			ci.longer, ci.signals.Longer = 0, nil
		}, level: high},
		{name: "a window too long to compare, without a start", change: func(ci *confidenceInput) {
			ci.longer, ci.signals.Longer = 0, nil
			ci.safety["app"] = metricsapi.SafetySignals{ThrottledPercent: ptr.To(0.0), OOMKills: ptr.To[int32](0)}
		}, level: high, reasons: map[string]int32{missing: 10}, message: "The metrics backend does not tell: how far back the usage goes."},
		{name: "never below zero", change: func(ci *confidenceInput) {
			setUsage(ci, usageOf("200m", "220m", "400Mi", "420Mi"), usageOf("900m", "900m", "400Mi", "420Mi"))
			setHistory(ci, time.Hour)
		}, level: low, reasons: map[string]int32{short: 60, quiet: 55}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ci := steady()
			tt.change(&ci)
			got := ci.score()

			reasons, want := map[string]int32{}, int32(100)
			for i, r := range got.Reasons {
				reasons[r.Code] = r.Impact
				want -= r.Impact
				assert.True(t, i == 0 || r.Impact <= got.Reasons[i-1].Impact, "the largest impact comes first")
			}
			if tt.reasons == nil {
				tt.reasons = map[string]int32{}
			}
			assert.Equal(t, tt.reasons, reasons)
			assert.Equal(t, max(want, 0), got.Score)
			assert.Equal(t, tt.level, got.Level)
			if tt.message != "" {
				require.NotEmpty(t, got.Reasons)
				assert.Equal(t, tt.message, got.Reasons[0].Message)
			}
		})
	}
}

func TestConfidenceWindows(t *testing.T) {
	ci := steady()
	got := ci.score().Windows
	require.Len(t, got, 2)
	assert.Equal(t, 7*day, got[0].Window.Duration)
	assert.Equal(t, 30*day, got[1].Window.Duration)
	assert.True(t, ago(7*day).Equal(got[0].DataFrom.Time))
	assert.True(t, ago(30*day).Equal(got[1].DataFrom.Time))
	assert.Equal(t, "200m", got[0].Containers[0].P95CPU.String())
	assert.Equal(t, "210m", got[1].Containers[0].P95CPU.String())

	ci.signals.Longer = nil
	assert.Len(t, ci.score().Windows, 1, "no comparison without usage")
}

func TestAnalyze_Confidence(t *testing.T) {
	var gotWindow, gotLonger time.Duration
	analyze := func(err error, change func(*Input)) *autoscalingv1alpha1.AnalysisConfidence {
		src, in := testSource(), testInput()
		src.GetSafetySignalsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) (map[string]metricsapi.SafetySignals, error) {
			return map[string]metricsapi.SafetySignals{"app": {ThrottledPercent: ptr.To(0.0), OOMKills: ptr.To[int32](0), OldestSample: ago(7 * day)}}, nil
		}
		src.GetWindowSignalsFunc = func(_ context.Context, _ string, _ metricsapi.Workload, window, longer time.Duration) (*metricsapi.WindowSignals, error) {
			gotWindow, gotLonger = window, longer
			usage := metricsapi.LongerUsage{ContainerMetrics: usageOf("200m", "200m", "400Mi", "400Mi"), OldestSample: ago(30 * day)}
			return &metricsapi.WindowSignals{Longer: map[string]metricsapi.LongerUsage{"app": usage}, LastRollout: ago(0)}, err
		}
		change(&in)
		res, analyzeErr := Analyze(context.Background(), src, in)
		require.NoError(t, analyzeErr)
		require.NotNil(t, res.Analysis.Confidence)
		return res.Analysis.Confidence
	}

	c := analyze(nil, func(*Input) {})
	assert.Equal(t, []time.Duration{7 * day, 30 * day}, []time.Duration{gotWindow, gotLonger})
	assert.Equal(t, int32(75), c.Score, "sidecar is not in the workload spec, so its missing signals don't count: %v", c.Reasons)
	assert.Len(t, c.Windows[0].Containers, 2)

	c = analyze(errors.New("pod history unavailable"), func(*Input) {})
	assert.Equal(t, autoscalingv1alpha1.ConfidenceLow, c.Level, "it could have any reason for a low score: %v", c.Reasons)
	assert.Equal(t, "A query failed, so it isn't known now how the usage compares with earlier weeks, or how long the pods have run.", c.Reasons[0].Message)
	c = analyze(errors.Join(&metricsapi.TooLargeError{}, errors.New("503")), func(*Input) {})
	assert.Equal(t, autoscalingv1alpha1.ConfidenceLow, c.Level, "one of two queries failed")
	for _, known := range []error{metricsapi.ErrNotSupported, errors.Join(&metricsapi.TooLargeError{}), fmt.Errorf("usage: %w", &metricsapi.TooLargeError{})} {
		c = analyze(known, func(*Input) {})
		assert.Equal(t, int32(75), c.Score, "it would be the same next time, and what was read still counts")
	}

	analyze(nil, func(in *Input) { in.Window = 21 * day })
	assert.Zero(t, gotLonger, "30 days add too little to 21")
	analyze(nil, func(in *Input) { in.Window, in.ComparisonWindow = 21*day, 60*day })
	assert.Equal(t, 60*day, gotLonger)
}

func TestSpanText(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Hour: "0 minutes", time.Minute: "1 minute", 90 * time.Minute: "1 hour", 47 * time.Hour: "47 hours", 60 * time.Hour: "2 days",
	} {
		assert.Equal(t, want, spanText(d))
	}
}
