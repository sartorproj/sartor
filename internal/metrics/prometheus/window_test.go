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
		usage, pods := longerUsageQuery(sel, week, month), podHistoryQuery(sel, week)
		for _, q := range []string{usage, pods} {
			_, err := metricsql.Parse(q)
			require.NoError(t, err, q)
			// VictoriaMetrics rejects queries above 16 KiB by default.
			assert.Less(t, len(q), 16<<10)
		}
		assert.Contains(t, usage, "[30d:25m]")
		assert.Contains(t, pods, "[7d:5m]")
		assert.Equal(t, kind == KindDeployment, strings.Contains(pods, sigLastRollout), "only Deployments have ReplicaSets")
	}
	assert.Equal(t, time.Hour, longerStep(time.Hour, month))
	assert.Equal(t, 15*time.Minute, longerStep(14*24*time.Hour, month))
}

func windowServer(t *testing.T, failing string, usage, pods []sample) (*Client, *[]string) {
	t.Helper()
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.Form.Get("query")
		queries = append(queries, q)
		switch {
		case failing != "" && strings.Contains(q, failing):
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case strings.Contains(q, sigP95CPU):
			writeVector(w, usage...)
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
	usage := []sample{
		signal("app", sigP95CPU, "0.4"), signal("app", sigP99CPU, "0.5"), signal("app", sigP95Memory, "1048576"),
		signal("app", sigP99Memory, "2097152"), signal("app", sigLongerStart, "1767322800"), signal("idle", sigP95CPU, "NaN"),
	}
	pods := []sample{signal("", sigPods, "4"), signal("", sigLastRollout, "1767322800"), signal("", sigOldestPod, "1767322900")}

	c, _ := windowServer(t, "", usage, pods)
	got, err := c.GetWindowSignals(ctx, "apps", w, 7*day, 30*day)
	require.NoError(t, err)
	at := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	require.Len(t, got.Longer, 1)
	app := got.Longer["app"]
	assert.Equal(t, []string{"400m", "500m", "1Mi", "2Mi"},
		[]string{app.P95CPU.String(), app.P99CPU.String(), app.P95Memory.String(), app.P99Memory.String()})
	assert.Equal(t, &at, app.OldestSample)
	assert.Equal(t, &at, got.LastRollout)
	assert.Equal(t, ptr.To(at.Add(100*time.Second)), got.OldestPod)
	assert.Equal(t, ptr.To[int32](4), got.Pods)
	assert.Equal(t, ptr.To[int32](0), got.ShortLivedPods, "pods without any short-lived one")

	c, queries := windowServer(t, "", usage, nil)
	got, err = c.GetWindowSignals(ctx, "apps", w, 30*day, 0)
	require.NoError(t, err)
	assert.Empty(t, got.Longer)
	assert.Nil(t, got.ShortLivedPods, "nothing is known without pods")
	for _, q := range *queries {
		assert.NotContains(t, q, sigP95CPU, "no longer period to read")
	}
}

func TestClient_GetWindowSignals_Errors(t *testing.T) {
	ctx, w := context.Background(), Workload{Kind: KindDeployment, Name: "example-api"}
	usage, pods := []sample{signal("app", sigP95CPU, "0.4")}, []sample{signal("", sigPods, "4")}

	c, _ := windowServer(t, sigP95CPU, usage, pods)
	got, err := c.GetWindowSignals(ctx, "apps", w, time.Hour, 24*time.Hour)
	assert.ErrorContains(t, err, "usage over the longer period")
	require.NotNil(t, got)
	assert.Equal(t, ptr.To[int32](4), got.Pods, "the other query still counts")

	c, _ = windowServer(t, sigPods, usage, pods)
	got, err = c.GetWindowSignals(ctx, "apps", w, time.Hour, 24*time.Hour)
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
