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

package datadog

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/safehttp"
)

var (
	now = time.Date(2026, 3, 4, 5, 7, 31, 0, time.UTC)
	web = metrics.Workload{Kind: metrics.KindDeployment, Name: "web"}
)

// likePrometheus calculates a percentile of the averages over 5 minutes from the same
// samples, as Sartor asks Prometheus for it.
func likePrometheus(samples []sample, from, to int64, quantile float64) float64 {
	sums, counts := map[int64]float64{}, map[int64]float64{}
	for _, s := range samples {
		if start := s.at - s.at%300; start >= from && start < to {
			sums[start] += s.value
			counts[start]++
		}
	}
	values := make([]float64, 0, len(sums))
	for start, sum := range sums {
		values = append(values, sum/counts[start])
	}
	slices.Sort(values)
	rank := quantile * float64(len(values)-1)
	low := int(rank)
	high := min(low+1, len(values)-1)
	return values[low] + (rank-float64(low))*(values[high]-values[low])
}

// plain is what a query without an aggregation says, which is what Datadog's own charts
// start with.
func plain(f *fakeDatadog, metric string, window time.Duration, quantile float64) float64 {
	to := now.Truncate(analysisStep)
	var values []float64
	for _, points := range f.evaluate("max:"+metric+"{*}", to.Add(-window).Unix(), to.Unix()) {
		for _, v := range points {
			values = append(values, v)
		}
	}
	return upper(values, quantile)
}

func bursts(low, high float64, length, each time.Duration) func(int64) float64 {
	return func(at int64) float64 {
		if at%int64(each/time.Second) < int64(length/time.Second) {
			return high
		}
		return low
	}
}

// This is how much averaging hides, and that the usage that sizes a workload is not lower
// for it.
func TestAveraging(t *testing.T) {
	const day = 24 * time.Hour
	for _, tt := range []struct {
		name                       string
		usage                      func(int64) float64
		window                     time.Duration
		naive, prometheus, sartors float64
	}{
		{"steady", constant(0.4), 7 * day, 0.4, 0.4, 0.4},
		{"1 minute in 10, a day", bursts(0.1, 1, time.Minute, 10*time.Minute), day, 0.28, 0.28, 1},
		{"1 minute in 10, a week", bursts(0.1, 1, time.Minute, 10*time.Minute), 7 * day, 0.19, 0.28, 1},
		{"10 minutes an hour, a week", bursts(0.1, 1, 10*time.Minute, time.Hour), 7 * day, 0.25, 1, 1},
		{"2 hours a day, a week", bursts(0.1, 1, 2*time.Hour, day), 7 * day, 1, 1, 1},
		{"2 hours a day, a month", bursts(0.1, 1, 2*time.Hour, day), 30 * day, 0.55, 1, 1},
		{"2 hours a day, 3 months", bursts(0.1, 1, 2*time.Hour, day), 90 * day, 0.25, 1, 1},
		{"15 seconds an hour, a week", bursts(0.1, 1, 15*time.Second, time.Hour), 7 * day, 0.10375, 0.145, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeDatadog(t)
			samples := every(15*time.Second, tt.window+time.Hour, now, tt.usage)
			nanocores := slices.Clone(samples)
			for i := range nanocores {
				nanocores[i].value *= 1e9
			}
			f.raw = []raw{{metricCPU, tagged("web-1"), nanocores}, {metricMemory, tagged("web-1"), nanocores}}
			c, _ := f.start(now, "")
			got, err := c.GetContainerMetrics(t.Context(), "apps", web, tt.window)
			require.NoError(t, err)
			require.Len(t, got, 1)
			to := now.Truncate(analysisStep)
			prometheus := likePrometheus(samples, to.Add(-tt.window).Unix(), to.Unix(), 0.95)
			naive := plain(f, metricCPU, tt.window, 0.95) / 1e9
			t.Logf("P95 of CPU: plain query %.3f, Prometheus %.3f, Sartor %.3f", naive, prometheus, got[0].P95CPU.AsApproximateFloat64())
			assert.InDelta(t, tt.naive, naive, 0.001, "plain query")
			assert.InDelta(t, tt.prometheus, prometheus, 0.001, "Prometheus")
			assert.InDelta(t, tt.sartors, got[0].P95CPU.AsApproximateFloat64(), 0.001, "Sartor")
			assert.InDelta(t, tt.sartors*1e9, got[0].P95Memory.AsApproximateFloat64(), 1)
		})
	}
}

// Whatever the usage and the interval of Datadog are, no percentile is lower than the one
// of Prometheus for the same samples.
func TestAveraging_NeverTooLow(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for range 60 {
		window := time.Duration(1+random.IntN(9)) * 24 * time.Hour
		level, chance, gap := random.Float64(), random.Float64()*0.2, random.Float64()*0.3
		busy, quiet := int64(random.IntN(24)), int64(0)
		samples := every(15*time.Second, window+time.Hour, now, func(at int64) float64 {
			if at%600 == 0 && random.Float64() < gap {
				quiet = at + int64(random.IntN(7200))
			}
			if at < quiet {
				return math.NaN()
			}
			v := 1e8 * (0.1 + level*random.Float64())
			if random.Float64() < chance || at/3600%24 == busy {
				v += 1e9 * random.ExpFloat64()
			}
			return v
		})
		f := newFakeDatadog(t)
		f.points = int64([]int{1500, 1000, 300, 288, 150, 100, 60, 24, 5}[random.IntN(9)])
		f.seconds = random.IntN(2) == 0
		f.raw = []raw{{metricMemory, tagged("web-1"), samples}, {metricCPU, tagged("web-1"), samples}}
		c, _ := f.start(now, "")
		to := now.Truncate(analysisStep)
		for _, percentile := range []int32{50, 90, 95, 99, 100} {
			got, err := c.GetPeakPodMemory(t.Context(), "apps", web, window, percentile)
			require.NoError(t, err)
			want := likePrometheus(samples, to.Add(-window).Unix(), to.Unix(), float64(percentile)/100)
			assert.GreaterOrEqual(t, got["app"].AsApproximateFloat64(), want-1, "P%d over %s with up to %d points", percentile, window, f.points)
		}
	}
}

func TestAsk_Parts(t *testing.T) {
	const week = 7 * 24 * time.Hour
	usage := every(time.Minute, week+time.Hour, now, bursts(1, 5, time.Minute, 10*time.Minute))
	for _, tt := range []struct {
		name     string
		points   int64
		requests int
		step     time.Duration
	}{
		{"5 days fit into an answer", 1500, 2, analysisStep},
		{"a day fits", 288, 8, analysisStep},
		{"a day doesn't fit", 200, 8, 10 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeDatadog(t)
			f.points = tt.points
			f.raw = []raw{{metricMemory, tagged("web-1"), usage}}
			c, server := f.start(now, "")
			got, err := c.usageOf(t.Context(), "*", week, analysisStep)
			require.NoError(t, err)
			assert.Equal(t, tt.requests, len(server.Requests()))
			assert.Equal(t, tt.step, got.step)
			points := got.memory["app"].points
			assert.InDelta(t, int(week/tt.step), len(points), 1)
			for i, p := range points {
				assert.Zero(t, p.end%int64(tt.step/time.Second))
				assert.False(t, i > 0 && p.end <= points[i-1].end)
			}
			if tt.step == analysisStep {
				assert.Equal(t, now.Truncate(analysisStep).Unix(), points[len(points)-1].end, "the step that isn't over is left out")
			}

			_, err = c.usageOf(t.Context(), "*", week, analysisStep)
			require.NoError(t, err)
			assert.Empty(t, server.Requests(), "the same is not asked twice")
		})
	}
}

// A step that is larger in one part only must not make a busy time count less.
func TestAsk_MixedSteps(t *testing.T) {
	assert.Equal(t, []point{{3600, 9}, {7200, 2}}, inSteps([]point{{0, 1}, {1200, 9}, {1800, 3}, {3600, 2}}, aggMax, 3600))
	assert.Equal(t, []point{{3600, 1}}, inSteps([]point{{1800, 3}, {0, 1}}, aggMin, 3600))
	assert.Equal(t, []point{{3600, 2}}, inSteps([]point{{0, 1}, {1200, 2}, {2400, 3}}, aggAvg, 3600))

	f := newFakeDatadog(t)
	const week = 7 * 24 * time.Hour
	f.raw = []raw{{metricMemory, tagged("web-1"), every(time.Minute, week+time.Hour, now, constant(1))}}
	requests := 0
	c, _ := f.start(now, "")
	f.change = func(_ string, answer map[string]any) {
		requests++
		f.points = map[bool]int64{true: 100, false: 1500}[requests%3 == 0]
	}
	got, err := c.usageOf(t.Context(), "*", week, analysisStep)
	require.NoError(t, err)
	points := got.memory["app"].points
	for i := 1; i < len(points); i++ {
		assert.Equal(t, int64(got.step/time.Second), points[i].end-points[i-1].end)
	}
}

func TestAsk_TooLarge(t *testing.T) {
	const day = 24 * time.Hour
	f := newFakeDatadog(t)
	f.raw = []raw{{metricMemory, tagged("web-1"), every(time.Minute, 2*day, now, constant(7))}}
	most := int64(100)
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		var q timeseriesQuery
		content := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(content)
		assert.NoError(t, json.Unmarshal(content, &q))
		r.Body = nopCloser{strings.NewReader(string(content))}
		a := q.Data.Attributes
		if (a.To-a.From)/a.Interval <= most {
			return false
		}
		_, _ = w.Write(make([]byte, safehttp.MaxResponse+1))
		return true
	}
	c, server := f.start(now, "")
	got, err := c.usageOf(t.Context(), "*", day, analysisStep)
	require.NoError(t, err)
	assert.Len(t, got.memory["app"].points, 288)
	assert.Len(t, server.Requests(), 7)

	most = 0
	c, server = f.start(now, "")
	_, err = c.usageOf(t.Context(), "*", day, analysisStep)
	require.ErrorIs(t, err, safehttp.ErrTooLarge)
	assert.Less(t, len(server.Requests()), 8, "it stops")
}

type nopCloser struct{ *strings.Reader }

func (nopCloser) Close() error { return nil }

func TestUpper(t *testing.T) {
	values := []float64{4, 1, 3, 2, 5}
	assert.InDelta(t, 1, upper(values, 0), 0)
	assert.InDelta(t, 3, upper(values, 0.5), 0)
	assert.InDelta(t, 4, upper(values, 0.51), 0)
	assert.InDelta(t, 5, upper(values, 0.95), 0)
	assert.InDelta(t, 5, upper(values, 1), 0)
	assert.InDelta(t, 7, upper([]float64{7}, 0.95), 0)
	assert.InDelta(t, 2.5, median([]float64{4, 1, 3, 2}), 0)
}
