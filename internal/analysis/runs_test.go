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
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
)

const mib = 1 << 20

func runUsage(cores, memoryMiB float64) map[string]metricsapi.RunUsage {
	return map[string]metricsapi.RunUsage{"app": {CPU: &cores, Memory: ptr.To(memoryMiB * mib)}}
}

// runsOf returns a run per state and usage, an hour apart, the newest first.
func runsOf(state metricsapi.RunState, usage ...map[string]metricsapi.RunUsage) []metricsapi.Run {
	out := make([]metricsapi.Run, len(usage))
	for i, u := range usage {
		out[i] = metricsapi.Run{Name: fmt.Sprintf("example-%d", i), Start: testNow.Add(-time.Duration(i+1) * time.Hour), State: state, Containers: u}
	}
	return out
}

func sameRuns(n int, state metricsapi.RunState, usage map[string]metricsapi.RunUsage) []metricsapi.Run {
	all := make([]map[string]metricsapi.RunUsage, n)
	for i := range all {
		all[i] = usage
	}
	return runsOf(state, all...)
}

func runSource(history metricsapi.RunHistory, signals map[string]metricsapi.SafetySignals) *metricstest.Source {
	return &metricstest.Source{
		GetRunsFunc: func(context.Context, string, metricsapi.Workload, time.Duration, int) (*metricsapi.RunHistory, error) {
			return &history, nil
		},
		GetRunSignalsFunc: func(context.Context, string, metricsapi.Workload, time.Duration) (map[string]metricsapi.SafetySignals, error) {
			return signals, nil
		},
	}
}

func runInput() Input {
	in := testInput()
	in.Workload, in.LastRuns = metricsapi.Workload{Kind: "CronJob", Name: "example", Pods: metricsapi.PodsByJob}, 10
	return in
}

// healthy are the signals of a container without problems.
func healthy() map[string]metricsapi.SafetySignals {
	return map[string]metricsapi.SafetySignals{"app": {ThrottledPercent: ptr.To[float64](0), OOMKills: ptr.To[int32](0)}}
}

func codes(c *autoscalingv1alpha1.AnalysisConfidence) []string {
	out := make([]string, 0, len(c.Reasons))
	for _, r := range c.Reasons {
		out = append(out, r.Code)
	}
	return out
}

func TestAnalyze_Runs(t *testing.T) {
	src := runSource(metricsapi.RunHistory{
		Runs:             runsOf(metricsapi.RunSucceeded, runUsage(0.2, 100), runUsage(0.1, 400), runUsage(0.6, 100), runUsage(0.1, 100), runUsage(0.1, 100)),
		PodSecondsPerDay: ptr.To[int64](3600),
	}, healthy())
	in := runInput()
	in.Policy.MemoryRequestPercentile = 98 // Any percentile of a peak is the peak.
	res, err := Analyze(t.Context(), src, in)
	require.NoError(t, err)

	c := res.Analysis.Containers[0]
	assert.Equal(t, "600m", c.P95CPU.String())
	assert.Equal(t, "400Mi", c.P99Memory.String())
	assert.Equal(t, "720m", c.Recommended.Requests.CPU.String(), "the highest usage plus the buffer of 20%")
	assert.EqualValues(t, 520*mib, c.Recommended.Requests.Memory.Value())
	assert.Equal(t, autoscalingv1alpha1.ConfidenceHigh, res.Analysis.Confidence.Level)
	assert.Empty(t, res.Analysis.Confidence.Reasons)
	assert.Nil(t, res.Analysis.Replicas)
	assert.Equal(t, ptr.To[int64](3600), res.Analysis.PodSecondsPerDay)
	assert.Equal(t, testNow.Add(-5*time.Hour), res.Analysis.Runs.From.Time)
	assert.Nil(t, res.Profile)

	steps := res.Analysis.Explanation.Containers[0].CPU.Request.Steps
	assert.Equal(t, "Highest CPU usage of a pod in the last 5 measured runs", steps[0].Label)
	for _, call := range src.Calls() {
		assert.Contains(t, []string{"GetRuns", "GetRunSignals", "GetLargestNodeMemory"}, call.Method, "usage over time is not read")
	}
}

func TestAnalyze_RunConfidence(t *testing.T) {
	usage := runUsage(0.1, 100)
	succeeded := func(n int) []metricsapi.Run { return sameRuns(n, metricsapi.RunSucceeded, usage) }
	halfMeasured := map[string]metricsapi.RunUsage{"app": {Memory: ptr.To[float64](mib)}}
	old := succeeded(5)
	for i := range old {
		old[i].Start = testNow.Add(-DefaultWindow - time.Minute)
	}
	for _, tt := range []struct {
		name    string
		history metricsapi.RunHistory
		signals map[string]metricsapi.SafetySignals
		want    autoscalingv1alpha1.ConfidenceLevel
		codes   []string
		message string
	}{
		{"two", metricsapi.RunHistory{Runs: succeeded(2)}, healthy(), autoscalingv1alpha1.ConfidenceLow,
			[]string{autoscalingv1alpha1.ConfidenceFewRuns}, "Only 2 runs in the last 7 days could be measured until they succeeded. A longer analysis window has more runs."},
		{"three", metricsapi.RunHistory{Runs: succeeded(3)}, healthy(), autoscalingv1alpha1.ConfidenceMedium, []string{autoscalingv1alpha1.ConfidenceFewRuns}, ""},
		{"started before the window", metricsapi.RunHistory{Runs: old}, healthy(), autoscalingv1alpha1.ConfidenceLow,
			[]string{autoscalingv1alpha1.ConfidenceFewRuns}, "No run in the last 7 days"},
		{"a single sample has no cpu usage", metricsapi.RunHistory{Runs: append(succeeded(2), sameRuns(3, metricsapi.RunSucceeded, halfMeasured)...)}, healthy(),
			autoscalingv1alpha1.ConfidenceLow, []string{autoscalingv1alpha1.ConfidenceFewRuns}, ""},
		{"most too short", metricsapi.RunHistory{Runs: append(succeeded(5), sameRuns(5, metricsapi.RunSucceeded, nil)...)}, healthy(),
			autoscalingv1alpha1.ConfidenceMedium, []string{autoscalingv1alpha1.ConfidenceRunsWithoutSamples}, "5 of the last 10 runs have no usage samples"},
		{"most failed", metricsapi.RunHistory{Runs: append(succeeded(1), sameRuns(9, metricsapi.RunFailed, usage)...)}, healthy(),
			autoscalingv1alpha1.ConfidenceLow, []string{autoscalingv1alpha1.ConfidenceFewRuns, autoscalingv1alpha1.ConfidenceFailedRuns}, "9 of the last 10 runs failed"},
		{"one still running", metricsapi.RunHistory{Runs: append(succeeded(5), sameRuns(1, metricsapi.RunUnfinished, usage)...)}, healthy(),
			autoscalingv1alpha1.ConfidenceHigh, []string{}, ""},
		{"a higher run before the last ones", metricsapi.RunHistory{Runs: succeeded(10), Highest: runUsage(0.9, 100)}, healthy(),
			autoscalingv1alpha1.ConfidenceLow, []string{autoscalingv1alpha1.ConfidenceEarlierRuns}, "the cpu usage of container app was up to 900m, but 100m in the last 10 runs"},
		{"only names", metricsapi.RunHistory{Runs: succeeded(10), PodNamesOnly: true}, nil,
			autoscalingv1alpha1.ConfidenceHigh, []string{autoscalingv1alpha1.ConfidenceMissingSignals}, "which runs failed or were not measured"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Analyze(t.Context(), runSource(tt.history, tt.signals), runInput())
			require.NoError(t, err)
			got := res.Analysis.Confidence
			assert.Equal(t, tt.want, got.Level, "%d: %+v", got.Score, got.Reasons)
			assert.Equal(t, tt.codes, codes(got))
			if tt.message != "" {
				require.NotEmpty(t, got.Reasons)
				assert.Contains(t, got.Reasons[len(got.Reasons)-1].Message+got.Reasons[0].Message, tt.message)
			}
		})
	}
}

func TestAnalyze_RunsWithoutUsage(t *testing.T) {
	for want, history := range map[string]metricsapi.RunHistory{
		"no run was seen in the last 7 days":             {},
		"none of the last 4 runs has usage samples":      {Runs: sameRuns(4, metricsapi.RunSucceeded, nil)},
		"They probably ended before the metrics backend": {Runs: sameRuns(4, metricsapi.RunSucceeded, nil)},
	} {
		_, err := Analyze(t.Context(), runSource(history, nil), runInput())
		assert.ErrorIs(t, err, ErrNoMetrics)
		assert.ErrorContains(t, err, want)
	}
	_, err := Analyze(t.Context(), struct{ metricsapi.Source }{&metricstest.Source{}}, runInput())
	assert.ErrorIs(t, err, metricsapi.ErrNotSupported)
}

// A run that failed because it was killed counts with what it used, and raises
// the memory whatever the other runs used.
func TestAnalyze_OOMKilledRun(t *testing.T) {
	runs := append(sameRuns(9, metricsapi.RunSucceeded, runUsage(0.1, 100)), runsOf(metricsapi.RunFailed, runUsage(0.1, 1000))...)
	signals := healthy()
	signals["app"] = metricsapi.SafetySignals{ThrottledPercent: ptr.To[float64](40), OOMKills: ptr.To[int32](1), OOMKillMemory: ptr.To[float64](1 << 30)}
	in := runInput()
	app := in.View.Current["app"]
	app.Limits = &autoscalingv1alpha1.ResourceValues{CPU: q("1")}
	in.View.Current["app"] = app
	res, err := Analyze(t.Context(), runSource(metricsapi.RunHistory{Runs: runs}, signals), in)
	require.NoError(t, err)
	c := res.Analysis.Containers[0]
	assert.Greater(t, c.Recommended.Requests.Memory.Value(), int64(1024*mib))
	assert.GreaterOrEqual(t, c.Recommended.Requests.CPU.MilliValue(), int64(1000), "a throttled container keeps its cpu request")
	assert.Equal(t, autoscalingv1alpha1.ProvisioningUnder, res.Provisioning.State)
	assert.Equal(t, ReasonOOMKilled, res.Provisioning.Reason)
}

func TestAnalyze_RunsUseThePercentileStrategy(t *testing.T) {
	src := runSource(metricsapi.RunHistory{Runs: sameRuns(5, metricsapi.RunSucceeded, runUsage(0.6, 100)), PodSecondsPerDay: ptr.To[int64](3600)}, healthy())
	in := runInput()
	in.Strategy, in.Parameters = "dsp", map[string]any{"marginFraction": 0.5}
	in.View.NoNewRuns = true
	res, err := Analyze(t.Context(), src, in)
	require.NoError(t, err)
	assert.Equal(t, "720m", res.Analysis.Containers[0].Recommended.Requests.CPU.String())
	assert.Equal(t, ptr.To[int64](0), res.Analysis.PodSecondsPerDay, "no other run, nothing to save")
}

func TestMeasuredRuns(t *testing.T) {
	usage := runUsage(0.1, 100)
	runs := append(sameRuns(2, metricsapi.RunSucceeded, usage), sameRuns(1, metricsapi.RunFailed, usage)...)
	runs = append(runs, sameRuns(1, metricsapi.RunUnfinished, usage)...)
	runs = append(runs, sameRuns(1, metricsapi.RunSucceeded, nil)...)
	before := sameRuns(1, metricsapi.RunSucceeded, usage)
	before[0].Start = testNow.Add(-DefaultWindow - time.Hour)
	runs = append(runs, before...)
	n, err := MeasuredRuns(t.Context(), runSource(metricsapi.RunHistory{Runs: runs}, nil), runInput())
	require.NoError(t, err)
	assert.Equal(t, 3, n)

	down := errors.New("backend down")
	src := &metricstest.Source{GetRunsFunc: func(context.Context, string, metricsapi.Workload, time.Duration, int) (*metricsapi.RunHistory, error) {
		return nil, down
	}}
	_, err = MeasuredRuns(t.Context(), src, runInput())
	assert.ErrorIs(t, err, down)
}
