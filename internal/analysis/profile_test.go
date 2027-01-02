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
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// dailyHistory repeats every day, with peaks at 3x its low.
func dailyHistory(window, step time.Duration) metricsapi.ContainerHistory {
	return usageHistory(window, step, func(at time.Duration) float64 {
		return 0.2 + 0.1*math.Sin(2*math.Pi*at.Hours()/24)
	})
}

func usageHistory(window, step time.Duration, cpu func(at time.Duration) float64) metricsapi.ContainerHistory {
	var h metricsapi.ContainerHistory
	for at := time.Duration(0); at <= window; at += step {
		ts := testNow.Add(at - window).Unix()
		h.CPU = append(h.CPU, metricsapi.TimeSeriesPoint{Timestamp: ts, Value: cpu(at)})
		h.Memory = append(h.Memory, metricsapi.TimeSeriesPoint{Timestamp: ts, Value: 400 << 20})
	}
	return h
}

// profileSource reports app without OOM kills and throttling, with a daily
// usage pattern, and an injected sidecar that was OOM-killed. It records the
// ranges of the history queries.
func profileSource(ranges *[]historyRange) *metricstest.Source {
	src := testSource()
	src.GetSafetySignalsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) (map[string]metricsapi.SafetySignals, error) {
		return map[string]metricsapi.SafetySignals{
			"app":     {ThrottledPercent: ptr.To(0.0), OOMKills: ptr.To[int32](0), CPULimit: ptr.To(1.0)},
			"sidecar": {OOMKills: ptr.To[int32](3)},
		}, nil
	}
	src.GetContainerHistoryFunc = func(_ context.Context, _ string, _ metricsapi.Workload, window, step time.Duration) (map[string]metricsapi.ContainerHistory, error) {
		*ranges = append(*ranges, historyRange{window, step})
		return map[string]metricsapi.ContainerHistory{"app": dailyHistory(window, step)}, nil
	}
	src.GetScalingSignalsFunc = noScalingHistory
	return src
}

func profileInput() Input {
	in := testInput()
	in.Profile = &ProfileOptions{MinConfidence: 80}
	in.View.Current["app"] = autoscalingv1alpha1.ResourceRequirements{
		Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("1"), Memory: q("1Gi")},
		Limits:   &autoscalingv1alpha1.ResourceValues{CPU: q("1"), Memory: q("1Gi")},
	}
	return in
}

func cpuHPA(in *Input) {
	in.View.Autoscalers = []autoscalingv1alpha1.DetectedAutoscaler{{
		Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "example-api", MinReplicas: ptr.To[int32](2), MaxReplicas: ptr.To[int32](6),
		UtilizationResources: []string{"cpu"}, UtilizationTargets: []autoscalingv1alpha1.UtilizationTarget{{Resource: "cpu", AverageUtilization: 70}},
	}}
}

// TestAnalyze_ProfilePattern checks what the pattern is judged by and which
// history queries that takes.
func TestAnalyze_ProfilePattern(t *testing.T) {
	signals := func(s metricsapi.SafetySignals) func(*metricstest.Source) {
		return func(src *metricstest.Source) {
			src.GetSafetySignalsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) (map[string]metricsapi.SafetySignals, error) {
				return map[string]metricsapi.SafetySignals{"app": s}, nil
			}
		}
	}
	failing := func(err error) func(*metricstest.Source) {
		return func(src *metricstest.Source) {
			read := src.GetContainerHistoryFunc
			src.GetContainerHistoryFunc = func(ctx context.Context, ns string, w metricsapi.Workload, window, step time.Duration) (map[string]metricsapi.ContainerHistory, error) {
				_, _ = read(ctx, ns, w, window, step)
				return nil, err
			}
		}
	}
	window := func(d time.Duration) func(*Input) { return func(in *Input) { in.Window = d } }
	dsp := func(in *Input) { in.Strategy = strategy.StrategyNameDSP }
	week := historyRange{7 * day, 5 * time.Minute}

	tests := []struct {
		name    string
		source  func(*metricstest.Source)
		input   []func(*Input)
		pattern pattern.Pattern
		matches bool
		queries []historyRange
	}{
		{name: "history for a strategy without one", pattern: pattern.Seasonal, queries: []historyRange{week}},
		{name: "history shared with the strategy", input: []func(*Input){dsp}, pattern: pattern.Seasonal, matches: true, queries: []historyRange{week}},
		{name: "capped window", input: []func(*Input){window(60 * day)}, pattern: pattern.Seasonal,
			queries: []historyRange{{28 * day, 5 * time.Minute}}},
		{name: "capped window and a longer one for the strategy", input: []func(*Input){window(40 * day), dsp}, pattern: pattern.Seasonal, matches: true,
			queries: []historyRange{{28 * day, 5 * time.Minute}, {40 * day, 346 * time.Second}}},
		{name: "failed query is not repeated", source: failing(errors.New("backend down")), input: []func(*Input){dsp},
			pattern: pattern.Unknown, matches: true, queries: []historyRange{week}},
		{name: "backend without history", source: failing(metricsapi.ErrNotSupported), pattern: pattern.Unknown, matches: true, queries: []historyRange{week}},

		{name: "OOM kill", source: signals(metricsapi.SafetySignals{OOMKills: ptr.To[int32](1)}), pattern: pattern.Constrained},
		{name: "OOM kill at the last termination", input: []func(*Input){func(in *Input) { in.View.OOMKilled = []string{"app"} }}, pattern: pattern.Constrained},
		{name: "throttled, rounded like the guard", source: signals(metricsapi.SafetySignals{ThrottledPercent: ptr.To(24.6)}), pattern: pattern.Constrained},
		{name: "throttled until the cpu limit was removed", source: signals(metricsapi.SafetySignals{ThrottledPercent: ptr.To(60.0)}),
			input: []func(*Input){withoutCPULimit}, pattern: pattern.Constrained},
		{name: "HPA", input: []func(*Input){cpuHPA}, pattern: pattern.HPADriven, matches: true},
		{name: "HPA on a DaemonSet has no effect", input: []func(*Input){cpuHPA, func(in *Input) { in.Workload.Kind = metricsapi.KindDaemonSet }},
			pattern: pattern.Seasonal, queries: []historyRange{week}},
		{name: "only injected containers", input: []func(*Input){func(in *Input) { in.ExcludeContainers = []string{"app"} }},
			pattern: pattern.Unknown, matches: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ranges []historyRange
			src, in := profileSource(&ranges), profileInput()
			if tt.source != nil {
				tt.source(src)
			}
			for _, f := range tt.input {
				f(&in)
			}
			res, err := Analyze(context.Background(), src, in)
			require.NoError(t, err)
			got := res.Profile
			require.NotNil(t, got)
			assert.Equal(t, string(tt.pattern), got.Pattern, got.Reason)
			assert.Equal(t, tt.matches, got.MatchesActive)
			assert.False(t, got.Applied)
			assert.NotEmpty(t, got.Reason)
			assert.Equal(t, testNow, got.EvaluatedAt.Time)
			assert.Equal(t, tt.queries, ranges)
			if tt.pattern == pattern.Unknown {
				assert.Equal(t, in.Strategy, got.Strategy)
				assert.Zero(t, got.Confidence)
			} else {
				assert.Equal(t, tt.pattern.Profile().Strategy, got.Strategy)
				assert.NotEmpty(t, got.Evidence)
			}
			assert.Equal(t, in.Strategy, res.Analysis.Explanation.Strategy)
		})
	}

	t.Run("not asked for", func(t *testing.T) {
		var ranges []historyRange
		in := profileInput()
		in.Profile = nil
		res, err := Analyze(context.Background(), profileSource(&ranges), in)
		require.NoError(t, err)
		assert.Nil(t, res.Profile)
		assert.Empty(t, ranges)
	})
}

func TestAnalyze_ProfileAuto(t *testing.T) {
	previous := func(p pattern.Pattern) *autoscalingv1alpha1.ProfileRecommendation {
		return &autoscalingv1alpha1.ProfileRecommendation{Pattern: string(p)}
	}
	tests := []struct {
		name     string
		opts     ProfileOptions
		strategy string
		applied  bool
	}{
		{name: "two analyses agree", opts: ProfileOptions{Auto: true, MinConfidence: 80, Previous: previous(pattern.Seasonal)}, applied: true},
		{name: "recommend only", opts: ProfileOptions{MinConfidence: 80, Previous: previous(pattern.Seasonal)}},
		{name: "first analysis", opts: ProfileOptions{Auto: true, MinConfidence: 80}},
		{name: "the previous analysis disagrees", opts: ProfileOptions{Auto: true, MinConfidence: 80, Previous: previous(pattern.Steady)}},
		{name: "the previous pattern is unknown", opts: ProfileOptions{Auto: true, MinConfidence: 80, Previous: previous(pattern.Unknown)}},
		{name: "at the threshold", opts: ProfileOptions{Auto: true, MinConfidence: 100, Previous: previous(pattern.Seasonal)}, applied: true},
		{name: "below the threshold", opts: ProfileOptions{Auto: true, MinConfidence: 101, Previous: previous(pattern.Seasonal)}},
		{name: "the FitProfile already matches", opts: ProfileOptions{Auto: true, MinConfidence: 80, Previous: previous(pattern.Seasonal)},
			strategy: strategy.StrategyNameDSP},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ranges []historyRange
			in := profileInput()
			in.Parameters = map[string]interface{}{"maxChangePercent": 30.0, "requestsBufferPercent": 80.0}
			in.Strategy = strategy.StrategyNamePercentile
			if tt.strategy != "" {
				in.Strategy = tt.strategy
			}
			in.Profile = &tt.opts
			res, err := Analyze(context.Background(), profileSource(&ranges), in)
			require.NoError(t, err)
			got := res.Profile
			require.Equal(t, string(pattern.Seasonal), got.Pattern, got.Reason)
			require.Equal(t, int32(100), got.Confidence, "the thresholds below rely on it")
			assert.Equal(t, tt.applied, got.Applied)
			assert.Len(t, ranges, 1)

			want := in.Strategy
			if tt.applied {
				want = strategy.StrategyNameDSP
				assert.True(t, got.MatchesActive)
			}
			assert.Equal(t, want, res.Analysis.Explanation.Strategy)
			var parameters map[string]interface{}
			require.NoError(t, json.Unmarshal(got.Parameters.Raw, &parameters))
			assert.Equal(t, map[string]interface{}{"maxChangePercent": 30.0}, parameters, "the limit per change stays the user's")
			assert.Equal(t, "700m", res.Recommendations[0].Requests.CPU.String(), "maxChangePercent applies to every strategy")
			assert.Equal(t, map[string]interface{}{"maxChangePercent": 30.0, "requestsBufferPercent": 80.0}, in.Parameters, "the input is not modified")
		})
	}
}

// TestAnalyze_ProfileAutoKeepsGuards: the settings of auto mode pass the same
// guards as a FitProfile, so they can't take cpu or memory from a container
// that ran short of it.
func TestAnalyze_ProfileAutoKeepsGuards(t *testing.T) {
	sig := metricsapi.SafetySignals{ThrottledPercent: ptr.To(40.0), CPULimit: ptr.To(1.0), OOMKills: ptr.To[int32](2)}
	res := analyzeSignals(t, sig, nil, func(in *Input) {
		in.View.Current["app"] = autoscalingv1alpha1.ResourceRequirements{
			Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("1"), Memory: q("2Gi")},
			Limits:   &autoscalingv1alpha1.ResourceValues{CPU: q("1"), Memory: q("2Gi")},
		}
		in.Profile = &ProfileOptions{Auto: true, MinConfidence: 80, Previous: &autoscalingv1alpha1.ProfileRecommendation{Pattern: string(pattern.Constrained)}}
	})
	require.True(t, res.Profile.Applied)
	rec := res.Recommendations[0]
	assert.GreaterOrEqual(t, rec.Requests.CPU.Cmp(*q("1")), 0)
	assert.GreaterOrEqual(t, rec.Limits.CPU.Cmp(*q("1")), 0)
	assert.GreaterOrEqual(t, rec.Requests.Memory.Cmp(*q("2Gi")), 0)
	assert.GreaterOrEqual(t, rec.Limits.Memory.Cmp(*q("2Gi")), 0)
	guards := map[autoscalingv1alpha1.GuardKind]bool{}
	for _, g := range res.Analysis.Explanation.Containers[0].Guards {
		guards[g.Guard] = true
	}
	assert.True(t, guards[autoscalingv1alpha1.GuardOOMHistory], "write-back reads these guards")
	assert.True(t, guards[autoscalingv1alpha1.GuardCPUThrottling])
}
