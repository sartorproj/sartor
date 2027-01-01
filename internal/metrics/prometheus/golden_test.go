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
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files in testdata")

// TestClient_GoldenQueries compares every request the client sends with
// testdata/queries.golden, so a refactoring cannot change a query unnoticed.
// After an intended change, run the test with -update and review the diff.
func TestClient_GoldenQueries(t *testing.T) {
	const window = 7 * 24 * time.Hour
	deployment := Workload{Kind: KindDeployment, Name: "example-api"}
	inCluster := func(w Workload) Workload { w.Cluster = "example"; return w }

	scenarios := []struct {
		name       string
		workload   Workload
		cfg        Config
		ownerFound bool // whether the ownership probe finds series
	}{
		{"Deployment, owner join", deployment, Config{}, true},
		{"Deployment, pod names, cluster label", inCluster(deployment), Config{ClusterLabel: "cluster"}, false},
		{"Deployment, owner join only, cluster label", inCluster(deployment), Config{ClusterLabel: "cluster", OwnerJoinOnly: true}, false},
		{"StatefulSet, owner join, cluster label", inCluster(Workload{Kind: KindStatefulSet, Name: "example-db"}), Config{ClusterLabel: "cluster"}, true},
		{"DaemonSet, pod names", Workload{Kind: KindDaemonSet, Name: "example-agent"}, Config{}, false},
		{"Rollout, owner join", Workload{Kind: "Rollout", Name: "example-api", Pods: metrics.PodsByReplicaSet}, Config{}, true},
		{"CronJob, owner join", Workload{Kind: "CronJob", Name: "example-job", Pods: metrics.PodsByJob}, Config{}, true},
		{"several StatefulSets, pod names", metrics.WorkloadOf(KindStatefulSet, "", "", "example-0", "example-1"), Config{}, false},
		{"CronJob, pod names, cluster label", inCluster(Workload{Kind: "CronJob", Name: "example-job", Pods: metrics.PodsByJob}), Config{ClusterLabel: "cluster"}, false},
	}

	var got strings.Builder
	for _, s := range scenarios {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, r.ParseForm())
			query := r.Form.Get("query")
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/query_range") {
				start, end := formFloat(t, r, "start"), formFloat(t, r, "end")
				fmt.Fprintf(&got, "range %.0fs step %ss: %s\n", end-start, r.Form.Get("step"), query)
				_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
				return
			}
			fmt.Fprintf(&got, "instant: %s\n", query)
			if query == "vector(1)" || (s.ownerFound && strings.HasPrefix(query, "count(kube_")) {
				writeVector(w, sample{value: "1"})
				return
			}
			if s.ownerFound && strings.Contains(query, "(kube_job_created{") {
				writeVector(w, sample{labels: map[string]string{"job_name": "example-job-20576130"}, value: "1234567890"})
				return
			}
			if strings.Contains(query, sigOOMPossible) && strings.Contains(query, "[1h:5m]") {
				writeVector(w, sample{labels: map[string]string{"container": "app", signalLabel: sigOOMPossible}, value: "1"})
				return
			}
			if strings.Contains(query, sigOOMKills) && strings.Contains(query, "[1h:5m]") {
				writeVector(w, sample{labels: map[string]string{"container": "app", signalLabel: sigOOMKills}, value: "1"})
				return
			}
			writeVector(w)
		}))
		s.cfg.URL = server.URL
		c, err := NewClient(s.cfg)
		require.NoError(t, err)

		ctx, w := context.Background(), s.workload
		type call struct {
			name string
			call func() error
		}
		calls := []call{
			{"CheckConnection", func() error { return c.CheckConnection(ctx) }},
			{"GetContainerMetrics", func() error { _, err := c.GetContainerMetrics(ctx, "apps", w, window); return err }},
			{"GetPeakPodMemory", func() error { _, err := c.GetPeakPodMemory(ctx, "apps", w, window, 98); return err }},
			{"GetContainerHistory", func() error { _, err := c.GetContainerHistory(ctx, "apps", w, window, 5*time.Minute); return err }},
			{"GetTimeSeriesMetrics cpu", func() error {
				_, err := c.GetTimeSeriesMetrics(ctx, "apps", w, "app", ResourceTypeCPU, window)
				return err
			}},
			{"GetTimeSeriesMetrics memory", func() error {
				_, err := c.GetTimeSeriesMetrics(ctx, "apps", w, "app", ResourceTypeMemory, window)
				return err
			}},
			{"GetUsageSeries cpu max", func() error {
				_, err := c.GetUsageSeries(ctx, "apps", w, "app", ResourceTypeCPU, AggregationMax, window, true)
				return err
			}},
			{"GetUsageSeries memory avg", func() error {
				_, err := c.GetUsageSeries(ctx, "apps", w, "app", ResourceTypeMemory, AggregationAvg, window, false)
				return err
			}},
			{"GetScalingSignals", func() error { _, err := c.GetScalingSignals(ctx, "apps", w, window); return err }},
			{"GetSafetySignals", func() error { _, err := c.GetSafetySignals(ctx, "apps", w, window); return err }},
			{"GetSafetySignals with an OOM kill", func() error { _, err := c.GetSafetySignals(ctx, "apps", w, time.Hour); return err }},
			{"GetWindowSignals", func() error { _, err := c.GetWindowSignals(ctx, "apps", w, window, 30*24*time.Hour); return err }},
			{"GetPodRequests", func() error { _, err := c.GetPodRequests(ctx, "apps", w); return err }},
			{"GetWorkloadState", func() error {
				_, err := c.GetWorkloadState(ctx, "apps", w)
				if !w.ReportsReplicas() {
					require.Error(t, err)
					return nil
				}
				return err
			}},
			{"GetReplicas", func() error { _, err := c.GetReplicas(ctx, "apps", w); return err }},
			{"GetLargestNodeMemory", func() error { _, err := c.GetLargestNodeMemory(ctx, w.Cluster); return err }},
		}
		if w.Pods == metrics.PodsByJob {
			c.now = func() time.Time { return time.Unix(1234567890, 0).Add(24 * time.Hour) }
			calls = append(calls,
				call{"GetRuns", func() error { _, err := c.GetRuns(ctx, "apps", w, window, 10); return err }},
				call{"GetRunSignals", func() error { _, err := c.GetRunSignals(ctx, "apps", w, window); return err }})
		}
		for _, call := range calls {
			fmt.Fprintf(&got, "# %s: %s\n", s.name, call.name)
			require.NoError(t, call.call(), "%s: %s", s.name, call.name)
		}
		server.Close()
	}

	path := filepath.Join("testdata", "queries.golden")
	if *updateGolden {
		require.NoError(t, os.MkdirAll("testdata", 0o755))
		require.NoError(t, os.WriteFile(path, []byte(got.String()), 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(want), got.String())
}

func formFloat(t *testing.T, r *http.Request, key string) float64 {
	t.Helper()
	v, err := strconv.ParseFloat(r.Form.Get(key), 64)
	require.NoError(t, err)
	return v
}
