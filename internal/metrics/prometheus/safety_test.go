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

	"github.com/sartorproj/sartor/internal/metrics"
)

func TestSafetyQueries(t *testing.T) {
	sel, err := newPodSelector("example-namespace", Workload{Kind: KindDeployment, Name: strings.Repeat("a", 63), Cluster: "example-cluster"}, "cluster")
	require.NoError(t, err)
	usage, state, oom := safetyQueries(sel, 7*24*time.Hour)
	for _, q := range []string{usage, state, oom} {
		_, err := metricsql.Parse(q)
		require.NoError(t, err, q)
		assert.Contains(t, q, "[7d:5m]")
		// VictoriaMetrics rejects queries above 16 KiB by default.
		assert.Less(t, len(q), 16<<10)
	}
}

func safetyServer(t *testing.T, usage, state, oom []sample) (*Client, *[]string) {
	t.Helper()
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.Form.Get("query")
		queries = append(queries, q)
		switch {
		case strings.Contains(q, sigThrottled):
			writeVector(w, usage...)
		case strings.Contains(q, sigOOMLast):
			writeVector(w, oom...)
		case strings.Contains(q, sigRestarts):
			writeVector(w, state...)
		default:
			writeVector(w)
		}
	}))
	t.Cleanup(server.Close)
	c, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)
	return c, &queries
}

func signal(container, name, value string) sample {
	return sample{labels: map[string]string{"container": container, signalLabel: name}, value: value}
}

func TestClient_GetSafetySignals(t *testing.T) {
	workload := Workload{Kind: KindDeployment, Name: "example-api"}
	killed := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	c, queries := safetyServer(t,
		[]sample{signal("app", sigThrottled, "41.5"), signal("app", sigOldest, "1767000000"), signal("idle", sigThrottled, "NaN")},
		[]sample{
			signal("app", sigRestarts, "4"), signal("app", sigTerminations, "10"), signal("app", sigOOMKills, "3"),
			signal("app", sigCPULimit, "1.5"), signal("app", sigRequests, "100"),
			signal("events", sigOOMEvents, "2"), signal("events", sigRestarts, "0"),
			signal("steady", sigRestarts, "0"), signal("steady", sigCPULimit, "1"),
			signal("no-reasons", sigRestarts, "2"),
			signal("unlimited", sigRequests, "100"), signal("unlimited", sigRestarts, "0"),
		},
		[]sample{signal("app", sigOOMLast, "1767322800"), signal("app", sigOOMMemory, "536870912")},
	)
	got, err := c.GetSafetySignals(context.Background(), "apps", workload, time.Hour)
	require.NoError(t, err)

	assert.Equal(t, metrics.SafetySignals{
		ThrottledPercent: ptr.To(41.5), CPULimit: ptr.To(1.5), OOMKills: ptr.To[int32](3), LastOOMKill: &killed,
		OOMKillMemory: ptr.To(536870912.0), Restarts: ptr.To[int32](4), OldestSample: ptr.To(time.Unix(1767000000, 0).UTC()),
	}, got["app"])
	assert.Equal(t, ptr.To[int32](2), got["events"].OOMKills, "a process killed without a restart counts")
	assert.Equal(t, ptr.To[int32](0), got["steady"].OOMKills, "no restart means no OOM kill")
	assert.Nil(t, got["steady"].ThrottledPercent, "a limit without throttling series is unknown")
	assert.False(t, got["steady"].NoCPULimit)
	assert.Nil(t, got["no-reasons"].OOMKills, "restarts without any termination reason may be OOM kills")
	assert.Equal(t, ptr.To(0.0), got["unlimited"].ThrottledPercent, "a container without a cpu limit can't be throttled")
	assert.True(t, got["unlimited"].NoCPULimit)
	assert.NotContains(t, got, "idle")
	assert.Contains(t, (*queries)[len(*queries)-1], sigOOMLast)
}

func TestClient_GetSafetySignals_WithoutOOM(t *testing.T) {
	c, queries := safetyServer(t, nil, []sample{signal("app", sigRestarts, "0")}, nil)
	_, err := c.GetSafetySignals(context.Background(), "apps", Workload{Kind: KindDeployment, Name: "example-api"}, time.Hour)
	require.NoError(t, err)
	for _, q := range *queries {
		assert.NotContains(t, q, sigOOMLast, "the OOM details are only read after an OOM kill")
	}
}

func TestClient_GetSafetySignals_Errors(t *testing.T) {
	workload := Workload{Kind: KindDeployment, Name: "example-api"}
	for _, failing := range []string{sigThrottled, sigRestarts, sigOOMLast} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			switch q := r.Form.Get("query"); {
			case strings.Contains(q, failing):
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			case strings.Contains(q, sigOOMKills):
				writeVector(w, signal("app", sigOOMKills, "1"))
			default:
				writeVector(w)
			}
		}))
		c, err := NewClient(Config{URL: server.URL})
		require.NoError(t, err)
		_, err = c.GetSafetySignals(context.Background(), "apps", workload, time.Hour)
		assert.ErrorContains(t, err, "failed to query", failing)
		server.Close()
	}
	c, err := NewClient(Config{URL: "http://127.0.0.1:1"})
	require.NoError(t, err)
	_, err = c.GetSafetySignals(context.Background(), "apps", workload, 0)
	assert.ErrorContains(t, err, "window must be positive")
	_, err = c.GetSafetySignals(context.Background(), "apps", Workload{Kind: KindDeployment, Name: `x"}`}, time.Hour)
	assert.Error(t, err)
}
