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
	"bytes"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

const hour = time.Hour

// from returns f from some time before now on, and nothing before.
func from(ago time.Duration, f func(int64) float64) func(int64) float64 {
	return func(at int64) float64 {
		if at < now.Add(-ago).Unix() {
			return math.NaN()
		}
		return f(at)
	}
}

func until(ago time.Duration, f func(int64) float64) func(int64) float64 {
	return func(at int64) float64 {
		if at >= now.Add(-ago).Unix() {
			return math.NaN()
		}
		return f(at)
	}
}

func step(ago time.Duration, before, after float64) func(int64) float64 {
	return func(at int64) float64 {
		if at < now.Add(-ago).Unix() {
			return before
		}
		return after
	}
}

func minutely(metric string, tags map[string]string, f func(int64) float64) raw {
	return raw{metric, tags, every(time.Minute, 26*hour, now, f)}
}

func TestUsage(t *testing.T) {
	f := newFakeDatadog(t)
	f.raw = append(pods("one"),
		minutely(metricCPU, tagged("web-1"), constant(2e8)), minutely(metricCPU, tagged("web-2"), constant(5e8)),
		minutely(metricMemory, tagged("web-1"), constant(300<<20)), minutely(metricMemory, tagged("web-2"), step(6*hour, 100<<20, 400<<20)),
		minutely(metricMemory, tagged("web-1", tagContainer, "proxy"), from(2*hour, constant(50<<20))),
		minutely(metricMemory, tagged("db-1", "kube_deployment", "db"), constant(1<<40)),
	)
	c, _ := f.start(now, "")
	got, err := c.GetContainerMetrics(t.Context(), "apps", web, 24*hour)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "app", got[0].ContainerName)
	assert.Equal(t, "500m", got[0].P95CPU.String())
	assert.Equal(t, "500m", got[0].P99CPU.String())
	assert.Equal(t, "400Mi", got[0].P95Memory.String())
	assert.Equal(t, "proxy", got[1].ContainerName)
	assert.Nil(t, got[1].P95CPU, "what is not known is not zero")
	assert.Equal(t, "50Mi", got[1].P99Memory.String())

	peak, err := c.GetPeakPodMemory(t.Context(), "apps", web, 24*hour, 50)
	require.NoError(t, err)
	assert.Equal(t, "300Mi", peak["app"].String())
	for _, percentile := range []int32{49, 101} {
		require.Error(t, second(c.GetPeakPodMemory(t.Context(), "apps", web, hour, percentile)))
	}

	history, err := c.GetContainerHistory(t.Context(), "apps", web, 24*hour, hour)
	require.NoError(t, err)
	require.Len(t, history["app"].CPU, 24)
	assert.Equal(t, now.Truncate(hour).Unix(), history["app"].CPU[23].Timestamp)
	assert.InDelta(t, 0.5, history["app"].CPU[0].Value, 1e-9)
	assert.InDelta(t, 300<<20, history["app"].Memory[0].Value, 0)
	assert.Less(t, len(history["proxy"].Memory), 4)
	require.Error(t, second(c.GetContainerHistory(t.Context(), "apps", web, 24*hour, time.Second)), "too many points")
	require.Error(t, second(c.GetContainerHistory(t.Context(), "apps", web, 24*hour, 0)))
}

func TestGetUsageSeries(t *testing.T) {
	f := newFakeDatadog(t)
	busy := func(at int64) float64 {
		if ago := now.Unix() - at; ago > 3*3600 && ago < 6*3600 {
			return math.NaN()
		}
		return 256 << 20
	}
	f.raw = append(pods("one"), minutely(metricMemory, tagged("web-1"), busy), minutely(metricMemory, tagged("web-2"), func(at int64) float64 { return busy(at) / 2 }))
	c, _ := f.start(now, "")
	for agg, want := range map[string]float64{metrics.AggregationMax: 256, metrics.AggregationAvg: 192, metrics.AggregationSum: 384} {
		got, err := c.GetUsageSeries(t.Context(), "apps", web, "app", metrics.ResourceTypeMemory, agg, 24*hour, true)
		require.NoError(t, err)
		assert.Equal(t, 10*time.Minute, got.Step)
		assert.Equal(t, agg, got.Aggregation)
		require.Len(t, got.Points, 144)
		require.Len(t, got.PodCount, 144)
		last := got.Points[143]
		require.NotNil(t, last.Value)
		assert.InDelta(t, want, *last.Value, 1e-6)
		assert.InDelta(t, 2, got.PodCount[143].Value, 0)
		assert.LessOrEqual(t, last.Timestamp, now.Unix())
		missing, gaps := 0, 0
		for i, p := range got.Points {
			if p.Value == nil {
				missing++
				assert.Zero(t, got.PodCount[i].Value)
			}
			if p.Gap {
				gaps++
			}
		}
		assert.InDelta(t, 17, missing, 1)
		assert.InDelta(t, 16, gaps, 1)
	}

	got, err := c.GetUsageSeries(t.Context(), "apps", web, "app", metrics.ResourceTypeCPU, metrics.AggregationMax, hour, true)
	require.NoError(t, err)
	assert.Empty(t, got.Points)
	assert.Empty(t, got.PodCount)
	assert.Contains(t, got.Reason, "No cpu samples of container app of Deployment apps/web")

	memory, err := c.GetUsageSeries(t.Context(), "apps", web, "app", metrics.ResourceTypeMemory, metrics.AggregationMax, 24*hour, false)
	require.NoError(t, err)
	assert.Len(t, memory.Points, 144)
	assert.Nil(t, memory.PodCount)

	f.asked()
	for _, err := range []error{
		second(c.GetUsageSeries(t.Context(), "apps", web, "app", "disk", metrics.AggregationMax, hour, false)),
		second(c.GetUsageSeries(t.Context(), "apps", web, "", metrics.ResourceTypeCPU, metrics.AggregationMax, hour, false)),
		second(c.GetUsageSeries(t.Context(), "apps", web, "app", metrics.ResourceTypeCPU, "p95", hour, false)),
		second(c.GetUsageSeries(t.Context(), "apps", web, "app", metrics.ResourceTypeCPU, metrics.AggregationMax, 0, false)),
	} {
		require.Error(t, err)
	}
	assert.Empty(t, f.asked())
}

func TestGetScalingSignals(t *testing.T) {
	f := newFakeDatadog(t)
	desired := map[string]string{tagNamespace: "apps", "kube_deployment": "web", tagCluster: "one"}
	f.raw = append(pods("one"),
		minutely(metricCPU, tagged("web-1"), bursts(1e8, 9e8, time.Minute, hour)), minutely(metricCPU, tagged("web-2"), constant(3e8)),
		minutely(metricMemory, tagged("web-1"), constant(100)), minutely(metricMemory, tagged("web-2"), constant(300)),
		minutely(replicaMetrics[metrics.KindDeployment], desired, step(3*hour, 2, 5)),
		minutely("kubernetes_state.node.memory_allocatable", map[string]string{"node": "a", tagCluster: "one"}, constant(64<<30)),
		minutely("kubernetes_state.node.memory_allocatable", map[string]string{"node": "b", tagCluster: "one"}, constant(16<<30)),
	)
	c, _ := f.start(now, "")
	got, err := c.GetScalingSignals(t.Context(), "apps", web, 24*hour)
	require.NoError(t, err)
	app := got.Containers["app"]
	assert.InDelta(t, 0.3, *app.CPU.P50, 1e-9)
	assert.InDelta(t, 0.9, *app.CPU.Max, 1e-9)
	assert.InDelta(t, 0.4, *app.CPU.TotalMedian, 1e-9)
	assert.InDelta(t, 300, *app.Memory.P50, 1e-9)
	assert.InDelta(t, 400, *app.Memory.TotalMedian, 1e-9)
	assert.InDelta(t, 2, *got.Replicas.Min, 0)
	assert.InDelta(t, 2, *got.Replicas.Median, 0)
	assert.InDelta(t, 5, *got.Replicas.Max, 0)

	replicas, err := c.GetReplicas(t.Context(), "apps", web)
	require.NoError(t, err)
	assert.Equal(t, int32(5), *replicas)
	memory, err := c.GetLargestNodeMemory(t.Context(), "")
	require.NoError(t, err)
	assert.Equal(t, "64Gi", memory.String())

	// Without the metrics of the cluster's state, nothing is known about it.
	f.raw = f.raw[:5]
	c, _ = f.start(now, "")
	got, err = c.GetScalingSignals(t.Context(), "apps", web, 24*hour)
	require.NoError(t, err)
	assert.Equal(t, metrics.ReplicaHistory{}, got.Replicas)
	replicas, err = c.GetReplicas(t.Context(), "apps", web)
	require.NoError(t, err)
	assert.Nil(t, replicas)
	memory, err = c.GetLargestNodeMemory(t.Context(), "")
	require.NoError(t, err)
	assert.Nil(t, memory)
}

func TestGetSafetySignals_Throttling(t *testing.T) {
	limited := func(periods, throttled func(int64) float64) []raw {
		return []raw{
			minutely(metricPeriods, tagged("web-1"), periods), minutely(metricThrottled, tagged("web-1"), throttled),
			minutely(metricCPULimit, tagged("web-1"), constant(0.5)), minutely(metricCPURequest, tagged("web-1"), constant(0.1)),
		}
	}
	percent := func(v float64) *float64 { return &v }
	for name, tt := range map[string]struct {
		raw     []raw
		want    *float64
		noLimit bool
	}{
		"throttled":                  {limited(constant(10), constant(3)), percent(30), false},
		"not throttled":              {limited(constant(10), constant(0)), percent(0), false},
		"nothing":                    {nil, nil, false},
		"half of the counters":       {limited(from(12*hour, constant(10)), constant(0)), nil, false},
		"half of them but throttled": {limited(from(12*hour, constant(10)), from(12*hour, constant(5))), percent(50), false},
		"no limit":                   {[]raw{minutely(metricCPURequest, tagged("web-1"), constant(0.1))}, percent(0), true},
		"no throttled counter":       {limited(constant(10), constant(math.NaN())), nil, false},
		"half of throttled counter":  {limited(constant(10), from(12*hour, constant(0))), nil, false},
		"no limit but periods": {[]raw{
			minutely(metricPeriods, tagged("web-1"), constant(10)), minutely(metricCPURequest, tagged("web-1"), constant(0.1)),
		}, nil, false},
		"limit without counters": {limited(constant(math.NaN()), constant(math.NaN())), nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeDatadog(t)
			f.raw = append(append(pods("one"), minutely(metricMemory, tagged("web-1"), constant(1)), minutely(metricCPU, tagged("web-1"), constant(1))), tt.raw...)
			c, _ := f.start(now, "")
			got, err := c.GetSafetySignals(t.Context(), "apps", web, 24*hour)
			require.NoError(t, err)
			app := got["app"]
			if tt.want == nil {
				assert.Nil(t, app.ThrottledPercent)
			} else if assert.NotNil(t, app.ThrottledPercent) {
				assert.InDelta(t, *tt.want, *app.ThrottledPercent, 0.01)
			}
			assert.Equal(t, tt.noLimit, app.NoCPULimit)
			assert.Nil(t, app.Restarts, "nothing says that there were none")
			assert.Nil(t, app.OOMKills)
			if len(tt.raw) > 2 {
				assert.InDelta(t, 0.5, *app.CPULimit, 1e-9)
			}
			assert.WithinDuration(t, now.Add(-24*hour), *app.OldestSample, 10*time.Minute)
		})
	}
}

func TestGetSafetySignals_Restarts(t *testing.T) {
	restarts := func(pod string, f func(int64) float64) raw { return minutely(metricRestarts, tagged(pod), f) }
	reason := func(pod, reason string, f func(int64) float64) raw {
		return minutely(metricTerminated, tagged(pod, tagReason, reason), f)
	}
	// age is that of a pod that was created so long before now.
	age := func(pod string, ago time.Duration) raw {
		return minutely(metricPodAge, map[string]string{tagNamespace: "apps", "kube_deployment": "web", tagPod: pod, tagCluster: "one"},
			from(ago, func(at int64) float64 { return float64(at - now.Add(-ago).Unix()) }))
	}
	n := func(v int32) *int32 { return &v }
	limit := minutely("kubernetes.memory.limits", tagged("web-1"), step(3*hour, 256, 512))
	for name, tt := range map[string]struct {
		raw             []raw
		restarts, kills *int32
		last            time.Duration
		memory          float64
	}{
		"none":        {[]raw{restarts("web-1", constant(4))}, n(0), n(0), 0, 0},
		"OOM kill":    {[]raw{restarts("web-1", step(5*hour, 0, 1)), reason("web-1", oomKilled, from(5*hour, constant(1))), limit}, n(1), n(1), 5 * hour, 256},
		"other error": {[]raw{restarts("web-1", step(5*hour, 0, 2)), reason("web-1", "error", from(5*hour, constant(1)))}, n(2), n(0), 0, 0},
		"no reason":   {[]raw{restarts("web-1", step(5*hour, 0, 2))}, n(2), nil, 0, 0},
		"new pod": {[]raw{
			restarts("web-0", constant(0)), restarts("web-1", from(2*hour, constant(3))), reason("web-1", oomKilled, from(2*hour, constant(1))), limit, age("web-1", 2*hour),
		}, n(3), n(3), 2 * hour, 512},
		"new pod without its age": {[]raw{
			restarts("web-0", constant(0)), restarts("web-1", from(2*hour, step(hour, 3, 4))), reason("web-1", oomKilled, from(2*hour, constant(1))), limit,
		}, n(1), n(1), hour, 512},
		"old pod with a new Agent": {[]raw{
			restarts("web-0", constant(0)), restarts("web-1", from(3*hour, constant(40))), reason("web-1", oomKilled, from(3*hour, constant(1))), age("web-1", 25*hour),
		}, n(0), n(0), 0, 0},
		"old pod with a new Agent, no age": {[]raw{
			restarts("web-0", constant(0)), restarts("web-1", from(3*hour, constant(40))), reason("web-1", oomKilled, from(3*hour, constant(1))),
		}, n(0), n(0), 0, 0},
		// The age is that of the next pod with this name.
		"name of a former pod": {[]raw{
			restarts("web-1", from(5*hour, until(4*hour, constant(40)))), reason("web-1", oomKilled, from(5*hour, until(4*hour, constant(1)))), age("web-1", 2*hour),
		}, n(0), n(0), 0, 0},
		"error after an OOM kill, at the end": {[]raw{
			restarts("web-1", step(9*time.Minute, 1, 2)), reason("web-1", oomKilled, until(9*time.Minute, constant(1))), reason("web-1", "error", from(9*time.Minute, until(8*time.Minute, constant(1)))),
		}, n(1), n(0), 0, 0},
		"OOM kill again, at the end": {[]raw{
			restarts("web-1", step(4*time.Minute, 1, 2)), reason("web-1", oomKilled, constant(1)), limit,
		}, n(1), n(1), 4 * time.Minute, 512},
		"OOM kills": {[]raw{restarts("web-1", step(5*hour, 0, 3)), reason("web-1", oomKilled, from(5*hour, constant(1))), limit}, n(3), n(3), 5 * hour, 256},
		"OOM kill, then nothing": {[]raw{
			restarts("web-1", until(5*hour, step(5*hour+3*time.Minute, 0, 1))), reason("web-1", oomKilled, from(5*hour+3*time.Minute, until(5*hour, constant(1)))), limit,
		}, n(1), n(1), 5 * hour, 256},
		"error after a gap": {[]raw{
			restarts("web-1", func(at int64) float64 {
				if ago := now.Unix() - at; ago < 5*3600 && ago > 4*3600 {
					return math.NaN()
				}
				return step(5*hour+2*time.Minute, 1, 2)(at)
			}), reason("web-1", oomKilled, until(5*hour+2*time.Minute, constant(1))),
		}, n(1), n(0), 0, 0},
		"new metrics":        {[]raw{restarts("web-1", from(2*hour, constant(3)))}, n(0), n(0), 0, 0},
		"killed long before": {[]raw{restarts("web-1", constant(1)), reason("web-1", oomKilled, constant(1))}, n(0), n(0), 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeDatadog(t)
			f.raw = append(append(pods("one"), minutely(metricMemory, tagged("web-1"), constant(1))), tt.raw...)
			c, _ := f.start(now, "")
			got, err := c.GetSafetySignals(t.Context(), "apps", web, 24*hour)
			require.NoError(t, err)
			app := got["app"]
			assert.Equal(t, tt.restarts, app.Restarts)
			assert.Equal(t, tt.kills, app.OOMKills)
			if tt.last == 0 {
				assert.Nil(t, app.LastOOMKill)
				assert.Nil(t, app.OOMKillMemory)
				return
			}
			require.NotNil(t, app.LastOOMKill)
			assert.WithinDuration(t, now.Add(-tt.last), *app.LastOOMKill, 10*time.Minute)
			require.NotNil(t, app.OOMKillMemory)
			assert.InDelta(t, tt.memory, *app.OOMKillMemory, 0)
		})
	}
}

// The reason of a restart stays until the next one, which can be at any time in a step. No
// OOM kill may be lost, and none may be found that is only the reason of an old one.
func TestGetSafetySignals_Sequences(t *testing.T) {
	type restart struct {
		after  time.Duration
		reason string
	}
	const minute = time.Minute
	for name, tt := range map[string]struct {
		before   string // the reason of a restart before the window
		restarts []restart
		kills    int32
	}{
		"error after an old kill":       {oomKilled, []restart{{0, "error"}}, 0},
		"errors after an old kill":      {oomKilled, []restart{{0, "error"}, {2 * minute, "error"}, {7 * minute, "error"}}, 0},
		"no reason after an old kill":   {oomKilled, []restart{{0, ""}}, 0},
		"kill after an old kill":        {oomKilled, []restart{{0, oomKilled}}, 1},
		"kill":                          {"", []restart{{0, oomKilled}}, 1},
		"kill after an error":           {"error", []restart{{0, oomKilled}}, 1},
		"kill, then an error at once":   {"", []restart{{0, oomKilled}, {minute, "error"}}, 1},
		"kill, then an error":           {"", []restart{{0, oomKilled}, {2 * minute, "error"}}, 1},
		"kill, then an error later":     {"error", []restart{{0, oomKilled}, {4 * minute, "error"}}, 1},
		"kill, then an error in 6":      {"", []restart{{0, oomKilled}, {6 * minute, "error"}}, 1},
		"kill, then errors for an hour": {"", []restart{{0, oomKilled}, {2 * minute, "error"}, {20 * minute, "error"}, {60 * minute, "error"}}, 1},
		"old kill, error, kill, error":  {oomKilled, []restart{{0, "error"}, {30 * minute, oomKilled}, {32 * minute, "error"}}, 1},
	} {
		for offset := range 5 {
			first := now.Add(-5*hour + time.Duration(offset)*minute)
			state := func(at int64) (count float64, reason string) {
				count, reason = 1, tt.before
				for _, r := range tt.restarts {
					if at >= first.Add(r.after).Unix() {
						count, reason = count+1, r.reason
					}
				}
				return count, reason
			}
			f := newFakeDatadog(t)
			f.raw = append(pods("one"), minutely(metricMemory, tagged("web-1"), constant(1)), minutely("kubernetes.memory.limits", tagged("web-1"), constant(256)),
				minutely(metricRestarts, tagged("web-1"), func(at int64) float64 { count, _ := state(at); return count }))
			for _, reason := range []string{oomKilled, "error"} {
				f.raw = append(f.raw, minutely(metricTerminated, tagged("web-1", tagReason, reason), func(at int64) float64 {
					if _, current := state(at); current != reason {
						return math.NaN()
					}
					return 1
				}))
			}
			c, _ := f.start(now, "")
			got, err := c.GetSafetySignals(t.Context(), "apps", web, 24*hour)
			require.NoError(t, err)
			app := got["app"]
			require.NotNil(t, app.OOMKills, "%s, minute %d", name, offset)
			assert.Equal(t, int32(len(tt.restarts)), *app.Restarts, "%s, minute %d", name, offset)
			assert.Equal(t, tt.kills, *app.OOMKills, "%s, minute %d", name, offset)
			assert.Equal(t, tt.kills > 0, app.LastOOMKill != nil, "%s, minute %d", name, offset)
			assert.Equal(t, tt.kills > 0, app.OOMKillMemory != nil, "%s, minute %d", name, offset)
		}
	}
}

func TestGetWindowSignals_OldPodWithNewAgent(t *testing.T) {
	f := newFakeDatadog(t)
	age := map[string]string{tagNamespace: "apps", "kube_deployment": "web", tagPod: "web-1", tagCluster: "one"}
	f.raw = append(pods("one"), minutely(metricRestarts, tagged("web-1"), from(3*hour, constant(0))),
		minutely(metricPodAge, age, from(3*hour, func(at int64) float64 { return float64(at - now.Add(-10*hour).Unix()) })))
	c, _ := f.start(now, "")
	got, err := c.GetWindowSignals(t.Context(), "apps", web, 24*hour, 0)
	require.NoError(t, err)
	assert.WithinDuration(t, now.Add(-10*hour), *got.OldestPod, 10*time.Minute)
	got, err = c.GetWindowSignals(t.Context(), "apps", web, 8*hour, 0)
	require.NoError(t, err)
	assert.Nil(t, got.OldestPod, "it was there before the window")
}

func TestGetWindowSignals(t *testing.T) {
	f := newFakeDatadog(t)
	restarts := func(pod string, f func(int64) float64) raw { return minutely(metricRestarts, tagged(pod), f) }
	f.raw = append(pods("one"),
		raw{metricMemory, tagged("web-1"), every(5*time.Minute, 5*24*hour, now, step(36*hour, 900, 100))},
		restarts("web-1", from(20*hour, constant(0))), restarts("web-2", from(3*hour, constant(0))),
		restarts("web-3", until(10*hour, constant(0))), restarts("web-4", from(8*hour, until(7*hour+40*time.Minute, constant(0)))),
	)
	c, _ := f.start(now, "")
	got, err := c.GetWindowSignals(t.Context(), "apps", web, 24*hour, 7*24*hour)
	require.NoError(t, err)
	assert.Equal(t, int32(4), *got.Pods)
	assert.Equal(t, int32(1), *got.ShortLivedPods)
	assert.WithinDuration(t, now.Add(-20*hour), *got.OldestPod, 10*time.Minute)
	assert.Nil(t, got.LastRollout)
	assert.Equal(t, int64(900), got.Longer["app"].P95Memory.Value())
	assert.WithinDuration(t, now.Add(-5*24*hour), *got.Longer["app"].OldestSample, 10*time.Minute)

	got, err = c.GetWindowSignals(t.Context(), "apps", web, 12*hour, 0)
	require.NoError(t, err)
	assert.Nil(t, got.Longer)
	assert.Nil(t, got.OldestPod, "it was there before the window")

	require.Error(t, second(c.GetWindowSignals(t.Context(), "apps", web, 24*hour, hour)))

	f.raw = f.raw[:2]
	c, _ = f.start(now, "")
	got, err = c.GetWindowSignals(t.Context(), "apps", web, 24*hour, 7*24*hour)
	require.NoError(t, err)
	assert.Nil(t, got.Pods, "it is not known")
	assert.Nil(t, got.ShortLivedPods)
}

// It isn't known how many of the restarts in one step were because of memory when
// the step has another reason too.
func TestGetSafetySignals_MixedReasons(t *testing.T) {
	kill := now.Add(-5*hour).Truncate(analysisStep).Unix() + 60
	f := newFakeDatadog(t)
	during := func(from, to int64) func(int64) float64 {
		return func(at int64) float64 {
			if at < from || at >= to {
				return math.NaN()
			}
			return 1
		}
	}
	f.raw = append(pods("one"), minutely(metricMemory, tagged("web-1"), constant(1)),
		minutely(metricRestarts, tagged("web-1"), func(at int64) float64 {
			switch {
			case at < kill:
				return 0
			case at < kill+60:
				return 3
			}
			return 5
		}),
		minutely(metricTerminated, tagged("web-1", tagReason, oomKilled), during(kill, kill+60)),
		minutely(metricTerminated, tagged("web-1", tagReason, "error"), during(kill+60, math.MaxInt64)))
	c, _ := f.start(now, "")
	got, err := c.GetSafetySignals(t.Context(), "apps", web, 24*hour)
	require.NoError(t, err)
	assert.EqualValues(t, 5, *got["app"].Restarts)
	assert.EqualValues(t, 1, *got["app"].OOMKills)
	assert.True(t, got["app"].OOMKillsAtLeast)
}

func TestGetSafetySignals_KeepsKillsOnError(t *testing.T) {
	kill := now.Add(-5*hour).Truncate(analysisStep).Unix() + 60
	f := newFakeDatadog(t)
	after := func(v float64) func(int64) float64 {
		return func(at int64) float64 {
			if at < kill {
				return 0
			}
			return v
		}
	}
	f.raw = append(pods("one"), minutely(metricMemory, tagged("web-1"), constant(1)),
		minutely(metricRestarts, tagged("web-1"), after(1)),
		minutely(metricTerminated, tagged("web-1", tagReason, oomKilled), after(1)))
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if !strings.Contains(string(body), "kubernetes.memory.limits") {
			return false
		}
		http.Error(w, `{"errors": ["broken"]}`, http.StatusBadRequest)
		return true
	}
	c, _ := f.start(now, "")
	got, err := c.GetSafetySignals(t.Context(), "apps", web, 24*hour)
	require.Error(t, err)
	require.NotNil(t, got["app"].OOMKills)
	assert.EqualValues(t, 1, *got["app"].OOMKills)
}
