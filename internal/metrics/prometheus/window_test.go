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
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

func TestWindowQueries(t *testing.T) {
	const week, month = 7 * 24 * time.Hour, 30 * 24 * time.Hour
	for _, kind := range []string{KindDeployment, KindStatefulSet, KindDaemonSet} {
		sel, err := newPodSelector("example-namespace", Workload{Kind: kind, Name: strings.Repeat("a", 63), Cluster: "example-cluster"}, "cluster")
		require.NoError(t, err)
		pods := podHistoryQuery(sel, week)
		_, err = metricsql.Parse(pods)
		require.NoError(t, err, pods)
		// VictoriaMetrics rejects queries above 16 KiB by default.
		assert.Less(t, len(pods), 16<<10)
		assert.Contains(t, pods, "[7d:5m]")
		assert.Equal(t, kind == KindDeployment, strings.Contains(pods, sigLastRollout), "only Deployments have ReplicaSets")
	}
	assert.Equal(t, 25*time.Minute, longerStep(week, month))
	assert.Equal(t, time.Hour, longerStep(time.Hour, month))
	assert.Equal(t, 15*time.Minute, longerStep(14*24*time.Hour, month))
}

// TestLongerRange: the points are those of the subquery [longer:step], which
// leaves out a point exactly longer ago.
func TestLongerRange(t *testing.T) {
	const month = 30 * 24 * time.Hour
	unix := func(sec int64) time.Time { return time.Unix(sec, 0) }
	for name, tt := range map[string]struct {
		at         time.Time
		step       time.Duration
		start, end int64
	}{
		"between two points": {unix(1767322800).Add(500 * time.Millisecond), 25 * time.Minute, 1764732000, 1767322500},
		"on a point":         {unix(1767321000), 25 * time.Minute, 1764730500, 1767321000},
		"both ends on one":   {unix(1767322800), time.Hour, 1764734400, 1767322800},
	} {
		t.Run(name, func(t *testing.T) {
			r := longerRange(tt.at, month, tt.step)
			assert.Equal(t, []int64{tt.start, tt.end}, []int64{r.Start.Unix(), r.End.Unix()})
			assert.Zero(t, r.End.Unix()%int64(tt.step.Seconds()))
			assert.True(t, r.Start.After(tt.at.Add(-month)))
			assert.False(t, r.Start.Add(-tt.step).After(tt.at.Add(-month)))
		})
	}
	// Prometheus returns at most 11000 points for each series. The longest
	// window that is compared is 1.5 times shorter than the longer period.
	for window := time.Minute; window <= month*2/3; window += time.Minute {
		r := longerRange(unix(1767322800), month, longerStep(window, month))
		require.LessOrEqual(t, int(r.End.Sub(r.Start)/r.Step)+1, 4320, window)
	}
}

func TestSortedQuantile(t *testing.T) {
	assert.Equal(t, ptr.To(7.0), sortedQuantile(0.95, []float64{7}))
	assert.InDelta(t, 2.9, *sortedQuantile(0.95, []float64{1, 2, 3}), 1e-12)
	assert.Nil(t, sortedQuantile(0.95, []float64{math.NaN()}))
}

// usagePoints is the answer to a range query: a value for each timestamp.
type usagePoints map[string][][2]any

func windowServer(t *testing.T, failing string, cpu, memory usagePoints, pods []sample) (*Client, *[]string) {
	t.Helper()
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.Form.Get("query")
		queries = append(queries, q)
		switch {
		case failing != "" && strings.Contains(q, failing):
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case strings.HasSuffix(r.URL.Path, "/query_range"):
			points := cpu
			if strings.Contains(q, "container_memory_working_set_bytes") {
				points = memory
			}
			result := make([]map[string]any, 0, len(points))
			for name, values := range points {
				result = append(result, map[string]any{"metric": map[string]string{"container": name}, "values": values})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": result}})
		case strings.Contains(q, sigPods):
			writeVector(w, pods...)
		default:
			writeVector(w)
		}
	}))
	t.Cleanup(server.Close)
	c, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)
	return c, &queries
}

func TestClient_GetWindowSignals(t *testing.T) {
	ctx, w := context.Background(), Workload{Kind: KindDeployment, Name: "example-api"}
	const day = 24 * time.Hour
	// The points don't come in order of value, and there is a gap.
	cpu := usagePoints{"app": {{1767322800, "0.5"}, {1767324300, "0.1"}, {1767330300, "0.3"}}, "sidecar": {{1767330300, "0.01"}}, "idle": {{1767330300, "NaN"}}}
	memory := usagePoints{"app": {{1767322800, "1048576"}, {1767324300, "3145728"}, {1767330300, "2097152"}}, "": {{1767330300, "1"}}}
	pods := []sample{signal("", sigPods, "4"), signal("", sigLastRollout, "1767322800"), signal("", sigOldestPod, "1767322900")}

	c, _ := windowServer(t, "", cpu, memory, pods)
	got, err := c.GetWindowSignals(ctx, "apps", w, 7*day, 30*day)
	require.NoError(t, err)
	at := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	require.Len(t, got.Longer, 2, "neither the container without usage nor the pod")
	app := got.Longer["app"]
	assert.Equal(t, []int64{480, 496, 3040870, 3124756},
		[]int64{app.P95CPU.MilliValue(), app.P99CPU.MilliValue(), app.P95Memory.Value(), app.P99Memory.Value()})
	assert.Equal(t, "10m", got.Longer["sidecar"].P95CPU.String())
	assert.Nil(t, got.Longer["sidecar"].P95Memory)
	assert.Equal(t, &at, app.OldestSample)
	assert.Equal(t, &at, got.LastRollout)
	assert.Equal(t, ptr.To(at.Add(100*time.Second)), got.OldestPod)
	assert.Equal(t, ptr.To[int32](4), got.Pods)
	assert.Equal(t, ptr.To[int32](0), got.ShortLivedPods, "pods without any short-lived one")

	c, queries := windowServer(t, "", cpu, memory, nil)
	got, err = c.GetWindowSignals(ctx, "apps", w, 30*day, 0)
	require.NoError(t, err)
	assert.Empty(t, got.Longer)
	assert.Nil(t, got.ShortLivedPods, "nothing is known without pods")
	for _, q := range *queries {
		assert.NotContains(t, q, "container_", "no longer period to read")
	}
}

func TestClient_GetWindowSignals_Errors(t *testing.T) {
	ctx, w := context.Background(), Workload{Kind: KindDeployment, Name: "example-api"}
	usage, pods := usagePoints{"app": {{1767322800, "0.4"}}}, []sample{signal("", sigPods, "4")}

	for _, failing := range []string{"container_cpu", "container_memory"} {
		c, _ := windowServer(t, failing, usage, usage, pods)
		got, err := c.GetWindowSignals(ctx, "apps", w, time.Hour, 24*time.Hour)
		assert.ErrorContains(t, err, "usage over the longer period")
		require.NotNil(t, got)
		assert.Empty(t, got.Longer, "half of the usage is not compared")
		assert.Equal(t, ptr.To[int32](4), got.Pods, "the other query still counts")
	}

	c, _ := windowServer(t, sigPods, usage, usage, pods)
	got, err := c.GetWindowSignals(ctx, "apps", w, time.Hour, 24*time.Hour)
	assert.ErrorContains(t, err, "pod history")
	require.NotNil(t, got)
	assert.Contains(t, got.Longer, "app")

	_, err = c.GetWindowSignals(ctx, "apps", w, time.Hour, time.Hour)
	assert.Error(t, err)
	_, err = c.GetWindowSignals(ctx, "apps", w, 0, 0)
	assert.Error(t, err)
	_, err = c.GetWindowSignals(ctx, "apps", Workload{Kind: KindDeployment, Name: `x"}`}, time.Hour, 0)
	assert.Error(t, err)
}
