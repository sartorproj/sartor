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

package prometheus

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

var exampleWorkload = Workload{Kind: KindDeployment, Name: "example-api"}

// selectorOpen matches the opening brace of a label selector, not of a
// regex repetition.
var selectorOpen = regexp.MustCompile(`\{[^0-9]`)

func TestUsageSeriesQueries(t *testing.T) {
	for _, agg := range []string{AggregationMax, AggregationAvg, AggregationSum} {
		for _, tt := range []struct {
			name, clusterLabel, cluster string
			ownerJoin                   bool
			wantScope                   string
		}{
			{name: "namespace only", wantScope: `namespace="apps"`},
			{name: "cluster label", clusterLabel: "cluster", cluster: "example-cluster", wantScope: `cluster="example-cluster", namespace="apps"`},
			{name: "owner join", ownerJoin: true, wantScope: `namespace="apps"`},
			{name: "cluster label and owner join", clusterLabel: "cluster", cluster: "example-cluster", ownerJoin: true,
				wantScope: `cluster="example-cluster", namespace="apps"`},
		} {
			t.Run(agg+"/"+tt.name, func(t *testing.T) {
				w := exampleWorkload
				w.Cluster = tt.cluster
				sel, err := newPodSelector("apps", w, tt.clusterLabel)
				require.NoError(t, err)
				sel.ownerJoin = tt.ownerJoin

				for _, res := range []string{ResourceTypeCPU, ResourceTypeMemory} {
					usage, count, err := usageSeriesQueries(sel, "app", res, agg)
					require.NoError(t, err)
					for _, q := range []string{usage, count} {
						_, err := metricsql.Parse(q)
						require.NoError(t, err, "query must be valid MetricsQL: %s", q)
						assert.Equal(t, len(selectorOpen.FindAllString(q, -1)), strings.Count(q, "{"+tt.wantScope), "every selector is scoped: %s", q)
						assert.Contains(t, q, sel.matchers(`container="app"`), "the pod selector matches the chart query")
						assert.Contains(t, q, "max by (namespace, pod) (", "duplicate series of a pod count once")
						if tt.clusterLabel == "" {
							assert.NotContains(t, q, "cluster=")
						}
						if tt.ownerJoin {
							assert.Contains(t, q, "kube_pod_owner")
						} else {
							assert.NotContains(t, q, "kube_pod_owner")
						}
					}
					assert.True(t, strings.HasPrefix(usage, agg+"(max by (namespace, pod) ("), usage)
					assert.True(t, strings.HasPrefix(count, "count(max by (namespace, pod) ("), count)
					assert.Equal(t, strings.TrimPrefix(usage, agg), strings.TrimPrefix(count, "count"), "pod count uses the same per-pod series")
					if res == ResourceTypeCPU {
						assert.Contains(t, usage, "container_cpu_usage_seconds_total{")
						assert.Contains(t, usage, "[5m])")
					} else {
						assert.Contains(t, usage, "container_memory_working_set_bytes{")
						assert.NotContains(t, usage, "rate(")
					}
				}
			})
		}
	}
}

func TestUsageSeriesQueries_Exact(t *testing.T) {
	sel, err := newPodSelector("apps", Workload{Kind: KindDeployment, Name: "example-api", Cluster: "example-cluster"}, "cluster")
	require.NoError(t, err)
	usage, count, err := usageSeriesQueries(sel, "app", ResourceTypeCPU, AggregationAvg)
	require.NoError(t, err)
	perPod := `max by (namespace, pod) (rate(container_cpu_usage_seconds_total{` +
		sel.matchers(`container="app"`) + `}[5m]))`
	assert.Equal(t, "avg("+perPod+")", usage)
	assert.Equal(t, "count("+perPod+")", count)
	assert.Contains(t, perPod, `cluster="example-cluster", namespace="apps", pod=~"^example-api-`)
}

func TestUsageSeriesQueries_Invalid(t *testing.T) {
	sel, err := newPodSelector("apps", exampleWorkload, "")
	require.NoError(t, err)
	_, _, err = usageSeriesQueries(sel, "app", ResourceTypeCPU, "p95")
	assert.ErrorContains(t, err, "unsupported aggregation")
	_, _, err = usageSeriesQueries(sel, "app", "disk", AggregationMax)
	assert.ErrorContains(t, err, "unsupported resource type")
}

func TestUsageSeriesQueries_OddContainerName(t *testing.T) {
	sel, err := newPodSelector("apps", exampleWorkload, "")
	require.NoError(t, err)
	usage, _, err := usageSeriesQueries(sel, `app"} or vector(1) #`, ResourceTypeCPU, AggregationSum)
	require.NoError(t, err)
	_, err = metricsql.Parse(usage)
	require.NoError(t, err, usage)
	assert.Contains(t, usage, `container="app\"} or vector(1) #"`, "the container name is escaped")
}

func TestUsageSeriesRange(t *testing.T) {
	now := time.Unix(1_700_000_123, 456)
	for _, window := range []time.Duration{
		time.Second, 10 * time.Minute, time.Hour, 7 * time.Hour, 24 * time.Hour, 31 * 24 * time.Hour, 3650 * 24 * time.Hour,
	} {
		t.Run(window.String(), func(t *testing.T) {
			r := usageSeriesRange(now, window)
			assert.GreaterOrEqual(t, r.Step, 15*time.Second)
			assert.Zero(t, r.Step%time.Second, "whole-second steps")
			stepSec := int64(r.Step / time.Second)
			assert.Zero(t, r.End.Unix()%stepSec, "aligned to the step")
			assert.False(t, r.End.After(now))
			assert.Less(t, now.Sub(r.End), r.Step)
			assert.False(t, r.Start.After(r.End.Add(-window)), "covers the window")
			points := int(r.End.Sub(r.Start)/r.Step) + 1
			assert.LessOrEqual(t, points, usageSeriesPoints+2)
			assert.Zero(t, r.End.Sub(r.Start)%r.Step)
		})
	}
}

// rangeServer is a fake Prometheus that answers range queries with values
// at the given step indexes of the requested grid, chosen by query prefix.
type rangeServer struct {
	mu      sync.Mutex
	queries []string
	values  map[string]func(i int) (string, bool)
}

func (s *rangeServer) start(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.FormValue("query")
		s.mu.Lock()
		s.queries = append(s.queries, q)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/query" {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success",
				"data": map[string]any{"resultType": "vector", "result": []any{}}})
			return
		}
		start, _ := strconv.ParseFloat(r.FormValue("start"), 64)
		end, _ := strconv.ParseFloat(r.FormValue("end"), 64)
		step, _ := strconv.ParseFloat(r.FormValue("step"), 64)
		var result []any
		for prefix, fn := range s.values {
			if !strings.HasPrefix(q, prefix) {
				continue
			}
			var vals [][]any
			for i := 0; start+float64(i)*step <= end; i++ {
				if v, ok := fn(i); ok {
					vals = append(vals, []any{start + float64(i)*step, v})
				}
			}
			if len(vals) > 0 {
				result = append(result, map[string]any{"metric": map[string]string{}, "values": vals})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success",
			"data": map[string]any{"resultType": "matrix", "result": result}})
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(Config{URL: srv.URL})
	require.NoError(t, err)
	return c
}

func TestGetUsageSeries_ScaleToZero(t *testing.T) {
	// Pods run for the first 50 steps, the workload is scaled to zero for
	// 20 steps, then scales up with replica counts changing every step.
	running := func(i int) bool { return i < 50 || i >= 70 }
	pods := func(i int) int { return 1 + i%4 }
	longAgo := 20
	s := &rangeServer{values: map[string]func(int) (string, bool){
		"avg(": func(i int) (string, bool) {
			return "0.25", running(i)
		},
		"count(max": func(i int) (string, bool) {
			return strconv.Itoa(pods(i)), running(i)
		},
		// From the first step without a value on. The threshold is 50 steps.
		"count(last_over_time(": func(i int) (string, bool) { return "1", i < longAgo },
	}}
	c := s.start(t)

	series, err := c.GetUsageSeries(context.Background(), "apps", exampleWorkload, "app", ResourceTypeCPU, AggregationAvg, time.Hour, true)
	require.NoError(t, err)
	assert.Empty(t, series.Reason)
	assert.Equal(t, AggregationAvg, series.Aggregation)
	assert.Equal(t, 18*time.Second, series.Step)
	require.Len(t, series.PodCount, len(series.Points))
	require.Greater(t, len(series.Points), 70)
	for i, p := range series.Points {
		assert.Equal(t, series.PodCount[i].Timestamp, p.Timestamp)
		if i > 0 {
			assert.Equal(t, int64(18), p.Timestamp-series.Points[i-1].Timestamp)
		}
		if running(i) {
			require.NotNil(t, p.Value, "step %d", i)
			assert.InDelta(t, 0.25, *p.Value, 1e-9)
			assert.InDelta(t, float64(pods(i)), series.PodCount[i].Value, 1e-9)
		} else {
			assert.Nil(t, p.Value, "no pods means no average, not zero (step %d)", i)
			assert.Zero(t, series.PodCount[i].Value, "step %d", i)
			assert.False(t, p.Gap, "not long enough")
		}
	}
	assert.Len(t, s.queries, 4, "owner probe, usage, pod count and samples")

	longAgo = 19
	series, err = c.GetUsageSeries(context.Background(), "apps", exampleWorkload, "app", ResourceTypeCPU, AggregationAvg, time.Hour, true)
	require.NoError(t, err)
	for i, p := range series.Points {
		assert.Equal(t, !running(i), p.Gap, "step %d", i)
	}
}

func TestSampledQuery(t *testing.T) {
	sel, err := newPodSelector("apps", exampleWorkload, "")
	require.NoError(t, err)
	assert.Contains(t, sel.sampledQuery("app", ResourceTypeCPU, 18*time.Second), `container="app"}[15m])`)
	sel.ownerJoin = true
	for _, w := range []Workload{exampleWorkload, {Kind: "Runner", Name: "example", Pods: metrics.PodsByJob}, {Kind: "Database", Name: "example"}} {
		sel.workload = w
		q := sel.sampledQuery("app", ResourceTypeMemory, 3024*time.Second)
		_, err = metricsql.Parse(q)
		require.NoError(t, err, q)
		assert.Contains(t, q, `last_over_time(container_memory_working_set_bytes{`)
		assert.Equal(t, strings.Count(q, "{"), strings.Count(q, "}[3024s])"), "the owners are as old as the samples: %s", q)
	}
}

func TestGetUsageSeries_NoPodCountUnlessRequested(t *testing.T) {
	s := &rangeServer{values: map[string]func(int) (string, bool){
		"max(": func(int) (string, bool) { return "1", true },
	}}
	c := s.start(t)
	series, err := c.GetUsageSeries(context.Background(), "apps", exampleWorkload, "app", ResourceTypeCPU, AggregationMax, time.Hour, false)
	require.NoError(t, err)
	assert.Nil(t, series.PodCount)
	assert.NotEmpty(t, series.Points)
	for _, q := range s.queries {
		assert.False(t, strings.HasPrefix(q, "count(max by"), q)
	}
}

func TestGetUsageSeries_MemoryInMiB(t *testing.T) {
	s := &rangeServer{values: map[string]func(int) (string, bool){
		"sum(": func(int) (string, bool) { return fmt.Sprint(512 * 1024 * 1024), true },
	}}
	c := s.start(t)
	series, err := c.GetUsageSeries(context.Background(), "apps", exampleWorkload, "app", ResourceTypeMemory, AggregationSum, time.Hour, false)
	require.NoError(t, err)
	require.NotEmpty(t, series.Points)
	require.NotNil(t, series.Points[0].Value)
	assert.InDelta(t, 512.0, *series.Points[0].Value, 1e-9)
}

func TestGetUsageSeries_NoSamples(t *testing.T) {
	s := &rangeServer{values: map[string]func(int) (string, bool){
		"count(": func(int) (string, bool) { return "0", false },
	}}
	c := s.start(t)
	series, err := c.GetUsageSeries(context.Background(), "apps", exampleWorkload, "app", ResourceTypeCPU, AggregationAvg, time.Hour, true)
	require.NoError(t, err)
	assert.NotNil(t, series.Points, "an explicit empty result")
	assert.Empty(t, series.Points)
	assert.NotNil(t, series.PodCount)
	assert.Empty(t, series.PodCount)
	assert.Contains(t, series.Reason, "No cpu samples of container app of Deployment apps/example-api")
}

func TestGetUsageSeries_NonFiniteValuesAreNull(t *testing.T) {
	s := &rangeServer{values: map[string]func(int) (string, bool){
		"avg(": func(i int) (string, bool) {
			switch i % 3 {
			case 0:
				return "NaN", true
			case 1:
				return "+Inf", true
			default:
				return "0.5", true
			}
		},
	}}
	c := s.start(t)
	series, err := c.GetUsageSeries(context.Background(), "apps", exampleWorkload, "app", ResourceTypeCPU, AggregationAvg, time.Hour, false)
	require.NoError(t, err)
	require.NotEmpty(t, series.Points)
	for i, p := range series.Points {
		if i%3 == 2 {
			assert.NotNil(t, p.Value)
		} else {
			assert.Nil(t, p.Value, "step %d", i)
		}
	}
	out, err := json.Marshal(series.Points[0])
	require.NoError(t, err)
	assert.Contains(t, string(out), `"value":null`)
}

func TestGetUsageSeries_HugeWindow(t *testing.T) {
	s := &rangeServer{values: map[string]func(int) (string, bool){
		"max(": func(int) (string, bool) { return "1", true },
	}}
	c := s.start(t)
	series, err := c.GetUsageSeries(context.Background(), "apps", exampleWorkload, "app", ResourceTypeCPU, AggregationMax, 3650*24*time.Hour, false)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(series.Points), usageSeriesPoints+2)
	assert.Zero(t, series.Step%time.Second)
}

func TestGetUsageSeries_Validation(t *testing.T) {
	s := &rangeServer{}
	c := s.start(t)
	ctx := context.Background()
	for _, tt := range []struct {
		name, container, resource, agg string
		window                         time.Duration
		want                           string
	}{
		{name: "aggregation", container: "app", resource: ResourceTypeCPU, agg: "median", window: time.Hour, want: "unsupported aggregation"},
		{name: "resource", container: "app", resource: "disk", agg: AggregationMax, window: time.Hour, want: "unsupported resource type"},
		{name: "container", container: "", resource: ResourceTypeCPU, agg: AggregationMax, window: time.Hour, want: "container"},
		{name: "window", container: "app", resource: ResourceTypeCPU, agg: AggregationMax, window: 0, want: "window"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := c.GetUsageSeries(ctx, "apps", exampleWorkload, tt.container, tt.resource, tt.agg, tt.window, true)
			assert.ErrorContains(t, err, tt.want)
		})
	}
	assert.Empty(t, s.queries, "invalid input never reaches Prometheus")
}
