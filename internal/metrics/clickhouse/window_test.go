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

package clickhouse

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

// windowPod is a pod that is reported from one time to another. It is still
// there when to is zero.
type windowPod struct {
	workload, name    string
	created, from, to time.Time
	stale             bool // whether a stale marker follows the last sample
}

// pod returns what is reported about p until testNow. A pod without a creation
// time can only be told by the names of OpenTelemetry.
func (n naming) pod(p windowPod) []sample {
	s := sample{metric: "k8s.pod.phase", value: 2}
	if n.preset == PresetPrometheusNames {
		s.metric, s.value = "kube_pod_created", float64(p.created.Unix())
		s.resource, s.attributes = attrs{"service.name": "scrape"}, attrs{"namespace": "apps", "pod": p.name, "uid": p.name}
	} else {
		s.resource, _ = n.container("apps", p.workload, p.name, "")
		s.resource = s.resource.with(attrs{"k8s.pod.uid": p.name})
		delete(s.resource, "k8s.container.name")
		if !p.created.IsZero() {
			s.resource["k8s.pod.start_time"] = p.created.UTC().Format(time.RFC3339)
		}
	}
	var out []sample
	for s.at = p.from; !s.at.After(testNow); s.at = s.at.Add(time.Minute) {
		if !p.to.IsZero() && s.at.After(p.to) {
			if p.stale {
				s.value = math.NaN()
				out = append(out, s)
			}
			break
		}
		out = append(out, s)
	}
	return out
}

// replicaSet returns the samples of kube-state-metrics about a ReplicaSet.
func replicaSet(owner, name string, created, from, to time.Time) []sample {
	var out []sample
	resource, labels := attrs{"service.name": "scrape"}, attrs{"namespace": "apps", "replicaset": name}
	add := func(at time.Time, createdValue, ownerValue float64) {
		out = append(out,
			sample{"kube_replicaset_created", resource, labels, at, createdValue, 0},
			sample{"kube_replicaset_owner", resource, labels.with(attrs{"owner_kind": "Deployment", "owner_name": owner}), at, ownerValue, 0})
	}
	for at := from; !at.After(testNow); at = at.Add(time.Minute) {
		if at.After(to) {
			add(at, math.NaN(), math.NaN())
			break
		}
		add(at, float64(created.Unix()), 1)
	}
	return out
}

// TestLongerGrid has the cases of TestLongerRange of the Prometheus client, and
// a step that the longer period is no multiple of.
func TestLongerGrid(t *testing.T) {
	const month = 30 * 24 * time.Hour
	for name, tt := range map[string]struct {
		now        time.Time
		window     time.Duration
		step       time.Duration
		start, end int64
	}{
		"between two points": {time.Unix(1767322800, 5e8), 7 * 24 * time.Hour, 25 * time.Minute, 1764732000, 1767322500},
		"on a point":         {time.Unix(1767321000, 0), 7 * 24 * time.Hour, 25 * time.Minute, 1764730500, 1767321000},
		"both ends on one":   {time.Unix(1767322800, 0), time.Hour, time.Hour, 1764734400, 1767322800},
		"no multiple":        {time.Unix(1767322200, 0), 66 * time.Hour, 55 * time.Minute, 1764731100, 1767321600},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, grid{start: tt.start, end: tt.end, step: tt.step}, longerGrid(tt.now, tt.window, month))
		})
	}
}

func TestWindowSignals_LongerUsage(t *testing.T) {
	forEachNaming(t, func(t *testing.T, n naming, database string) {
		const window, longer = 2 * time.Hour, 12 * time.Hour
		const pod = "example-api-5d4f8c7b9-bcdfg"
		old := n.usage("apps", "example-api", pod, "app", 0.5, 200*mib, 8*time.Hour)
		insert(t, database, slices.Concat(
			slices.DeleteFunc(old, func(s sample) bool { return s.at.After(testNow.Add(-4 * time.Hour)) }),
			n.usage("apps", "example-api", "example-api-5d4f8c7b9-hjklm", "app", 0.25, 100*mib, 4*time.Hour),
			n.usage("apps", "example-api", pod, "new", 0.1, 10*mib, time.Hour+10*time.Minute),
			n.usage("apps", "example-api-canary", "example-api-canary-5d4f8c7b9-bcdfg", "app", 4, 900*mib, longer),
		))
		c := newTestClient(t, Config{Database: database, Preset: n.preset})

		got, err := c.GetWindowSignals(t.Context(), "apps", exampleAPI, window, longer)
		require.NoError(t, err)
		require.Len(t, got.Longer, 2)
		app := got.Longer["app"]
		assert.Equal(t, "app", app.ContainerName)
		assert.InDelta(t, 0.5, app.P95CPU.AsApproximateFloat64(), 1e-3)
		assert.InDelta(t, 0.5, app.P99CPU.AsApproximateFloat64(), 1e-3)
		assert.InDelta(t, 200*mib, app.P95Memory.Value(), 1)
		assert.InDelta(t, 200*mib, app.P99Memory.Value(), 1)
		// The step is 30 minutes.
		assert.Equal(t, time.Date(2026, 3, 10, 4, 30, 0, 0, time.UTC), *app.OldestSample)
		assert.Equal(t, time.Date(2026, 3, 10, 11, 0, 0, 0, time.UTC), *got.Longer["new"].OldestSample)
		assert.Nil(t, got.Pods, "nothing is reported about the pods")

		got, err = c.GetWindowSignals(t.Context(), "apps", exampleAPI, window, 0)
		require.NoError(t, err)
		assert.Equal(t, &metrics.WindowSignals{}, got)
	})
}

func TestWindowSignals_PodHistory(t *testing.T) {
	const window = 24 * time.Hour
	ago := func(d time.Duration) time.Time { return testNow.Add(-d) }
	// The pods of a version that ran for days, until a rollout three hours ago.
	replaced := []windowPod{
		{"example-api", "example-api-5d4f8c7b9-bcdfg", ago(90 * time.Hour), ago(30 * time.Hour), ago(3 * time.Hour), true},
		{"example-api", "example-api-5d4f8c7b9-hjklm", ago(80 * time.Hour), ago(30 * time.Hour), ago(3 * time.Hour), false},
	}
	const kind = metrics.KindDeployment
	for name, tc := range map[string]struct {
		workload    metrics.Workload
		pods        []windowPod
		replicaSets []sample
		otelOnly    bool

		rollout, oldest time.Time
		count, short    *int32
	}{
		"rollout": {
			pods: slices.Concat(replaced, []windowPod{
				{"example-api", "example-api-7c6b5d4f8-bcdfg", ago(3 * time.Hour), ago(3 * time.Hour), time.Time{}, false},
				{"example-api", "example-api-7c6b5d4f8-hjklm", ago(2 * time.Hour), ago(2 * time.Hour), time.Time{}, false},
				// Gone after 10 minutes, before the window, and just before it.
				{"example-api", "example-api-5d4f8c7b9-vwxzb", ago(30 * time.Hour), ago(30 * time.Hour), ago(window + 2*time.Minute), false},
				{"example-api", "example-api-7c6b5d4f8-klmnp", ago(3 * time.Hour), ago(3 * time.Hour), ago(170 * time.Minute), true},
				{"example-api", "example-api-7c6b5d4f8-pqrst", ago(30 * time.Hour), ago(30 * time.Hour), ago(29 * time.Hour), true},
				{"example-api-canary", "example-api-canary-7c6b5d4f8-bcdfg", ago(time.Hour), ago(time.Hour), ago(30 * time.Minute), true},
			}),
			rollout: ago(3 * time.Hour), oldest: ago(3 * time.Hour), count: new(int32(5)), short: new(int32(1)),
		},
		// All pods were replaced, but they run the version of before.
		"no rollout": {
			pods: slices.Concat(replaced, []windowPod{
				{"example-api", "example-api-5d4f8c7b9-klmnp", ago(3 * time.Hour), ago(3 * time.Hour), time.Time{}, false},
			}),
			rollout: ago(90 * time.Hour), oldest: ago(3 * time.Hour), count: new(int32(3)), short: new(int32(0)),
		},
		"young pods that still run": {
			pods: []windowPod{
				{"example-api", "example-api-5d4f8c7b9-bcdfg", ago(10 * time.Minute), ago(10 * time.Minute), time.Time{}, false},
			},
			rollout: ago(10 * time.Minute), oldest: ago(10 * time.Minute), count: new(int32(1)), short: new(int32(0)),
		},
		"scaled to zero": {
			pods:    replaced,
			rollout: ago(90 * time.Hour), count: new(int32(2)), short: new(int32(0)),
		},
		"StatefulSet": {
			workload: metrics.Workload{Kind: metrics.KindStatefulSet, Name: "example-db"},
			pods: []windowPod{
				{"", "example-db-0", ago(90 * time.Hour), ago(30 * time.Hour), ago(5 * time.Hour), true},
				{"", "example-db-0", ago(4 * time.Hour), ago(4 * time.Hour), time.Time{}, false},
				{"", "example-db-1", ago(6 * time.Hour), ago(6 * time.Hour), time.Time{}, false},
			},
			oldest: ago(6 * time.Hour), count: new(int32(2)), short: new(int32(0)),
		},
		"unknown start times": {
			otelOnly: true,
			pods: []windowPod{
				{"example-api", "example-api-5d4f8c7b9-bcdfg", time.Time{}, ago(30 * time.Hour), time.Time{}, false},
				{"example-api", "example-api-5d4f8c7b9-hjklm", time.Time{}, ago(2 * time.Hour), ago(110 * time.Minute), false},
			},
			count: new(int32(2)),
		},
		"no data": {},
	} {
		t.Run(name, func(t *testing.T) {
			forEachNaming(t, func(t *testing.T, n naming, database string) {
				if tc.otelOnly && n.preset == PresetPrometheusNames {
					t.Skip("kube-state-metrics always reports the creation time")
				}
				w := tc.workload
				if w.Name == "" {
					w = metrics.Workload{Kind: kind, Name: "example-api"}
				}
				var samples []sample
				for _, p := range tc.pods {
					samples = append(samples, n.pod(p)...)
				}
				insert(t, database, samples)
				got, err := newTestClient(t, Config{Database: database, Preset: n.preset}).GetWindowSignals(t.Context(), "apps", w, window, 0)
				require.NoError(t, err)
				want := &metrics.WindowSignals{Pods: tc.count, ShortLivedPods: tc.short}
				if !tc.rollout.IsZero() {
					want.LastRollout = &tc.rollout
				}
				if !tc.oldest.IsZero() {
					want.OldestPod = &tc.oldest
				}
				assert.Equal(t, want, got)
			})
		})
	}
}

// The creation time of a ReplicaSet is preferred over that of its pods.
func TestWindowSignals_ReplicaSets(t *testing.T) {
	ago := func(d time.Duration) time.Time { return testNow.Add(-d) }
	n := namings[2]
	database := newDatabase(t, schemaOf(n.preset))
	insert(t, database, slices.Concat(
		n.pod(windowPod{"", "example-api-5d4f8c7b9-bcdfg", ago(time.Hour), ago(time.Hour), time.Time{}, false}),
		replicaSet("example-api", "example-api-7c6b5d4f8", ago(90*time.Hour), ago(10*time.Hour), testNow),
		replicaSet("example-api", "example-api-5d4f8c7b9", ago(50*time.Hour), ago(10*time.Hour), testNow),
		replicaSet("example-api", "example-api-gone", ago(9*time.Hour), ago(9*time.Hour), ago(3*time.Minute)),
		replicaSet("example-other", "example-other-5d4f8c7b9", ago(2*time.Hour), ago(2*time.Hour), testNow),
	))
	got, err := newTestClient(t, Config{Database: database, Preset: n.preset}).GetWindowSignals(t.Context(), "apps", exampleAPI, 24*time.Hour, 0)
	require.NoError(t, err)
	assert.Equal(t, ago(50*time.Hour), *got.LastRollout)
	assert.Equal(t, ago(time.Hour), *got.OldestPod)
}

func TestWindowSignals_Errors(t *testing.T) {
	n := namings[0]
	database := newDatabase(t, schemaOf(n.preset))
	insert(t, database, slices.Concat(
		n.usage("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app", 0.5, 200*mib, 4*time.Hour),
		n.pod(windowPod{"example-api", "example-api-5d4f8c7b9-bcdfg", testNow.Add(-4 * time.Hour), testNow.Add(-4 * time.Hour), time.Time{}, false}),
	))
	get := func(query string, w metrics.Workload, window, longer time.Duration) (*metrics.WindowSignals, error) {
		cfg := Config{Database: database}
		if query != "" {
			cfg.Queries = map[string]string{query: "SELECT throwIf(1)"}
		}
		return newTestClient(t, cfg).GetWindowSignals(t.Context(), "apps", w, window, longer)
	}

	got, err := get(queryPodHistory, exampleAPI, time.Hour, 3*time.Hour)
	require.ErrorContains(t, err, "podHistory")
	assert.Contains(t, got.Longer, "app")
	assert.Nil(t, got.Pods)

	got, err = get(queryContainerUsage, exampleAPI, time.Hour, 3*time.Hour)
	require.ErrorContains(t, err, "failed to query the usage over the longer period")
	assert.Empty(t, got.Longer)
	assert.Equal(t, new(int32(1)), got.Pods)

	for _, d := range [][2]time.Duration{{0, time.Hour}, {-time.Hour, 0}, {time.Hour, time.Hour}, {time.Hour, -time.Hour}} {
		_, err = get("", exampleAPI, d[0], d[1])
		assert.ErrorContains(t, err, "window must be positive")
	}
	_, err = get("", metrics.Workload{Kind: "Job", Name: "example-api"}, time.Hour, 0)
	assert.Error(t, err)
}

// TestWindowSignalsMatchPromQL runs the queries of the Prometheus client with
// promtool on the same samples and compares the results.
func TestWindowSignalsMatchPromQL(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("SARTOR_REQUIRE_PROMTOOL") != "" {
			t.Fatal(err)
		}
		t.Skip("promtool is not in PATH")
	}
	const window, longer = 6 * time.Hour, 20 * time.Hour
	n := namings[2]
	r := rand.New(rand.NewPCG(3, 4))
	// promtool starts at the Unix epoch, so all times are relative to base.
	base := testNow.Add(-24 * time.Hour)
	require.Zero(t, base.Unix()%20, "samples must be at whole intervals")
	base = base.Add(-200 * time.Second) // on a step of the longer period
	require.Zero(t, base.Unix()%int64(longerStep(window, longer)/time.Second))
	minute := func(i int) time.Time { return testNow.Add(time.Duration(i-24*60) * time.Minute) }

	tests := make([]map[string]any, 12)
	for i := range tests {
		database := newDatabase(t, schemaOf(n.preset))
		var samples []sample
		for v := range 1 + r.IntN(3) {
			rs := fmt.Sprintf("example-api-%dd4f8c7b9", v+4)
			first := r.IntN(23 * 60)
			samples = append(samples, replicaSet("example-api", rs, minute(first), minute(first), testNow)...)
			for p := range 1 + r.IntN(4) {
				pod := windowPod{name: fmt.Sprintf("%s-bcdf%c", rs, "ghjk"[p]), stale: r.IntN(2) == 0}
				// PromQL looks at pods every 5 minutes, so none is created just
				// now, or ends close to an hour old or to the start of the window.
				from := first + r.IntN(24*60-10-first)
				pod.created, pod.from = minute(from), minute(from)
				life := []int{0, 10 + r.IntN(30), 80 + r.IntN(600)}[r.IntN(3)]
				if to := from + life; life > 0 && to < 24*60-10 && (to < 18*60-10 || to > 18*60+10) {
					pod.to = minute(to)
				}
				samples = append(samples, n.pod(pod)...)
				resource, attributes := n.container("apps", "", pod.name, "app")
				cores := r.Float64()
				for at := pod.from; !at.After(testNow) && (pod.to.IsZero() || !at.After(pod.to)); at = at.Add(time.Minute) {
					samples = append(samples,
						sample{n.cpu, resource, attributes, at, math.Round(1000 * cores * at.Sub(pod.from).Seconds()), cumulative},
						sample{n.mem, resource, attributes, at, math.Round(mib * 100 * r.Float64()), 0})
				}
			}
		}
		insert(t, database, samples)
		got, err := newTestClient(t, Config{Database: database, Preset: n.preset}).GetWindowSignals(t.Context(), "apps", exampleAPI, window, longer)
		require.NoError(t, err)
		require.NotNil(t, got.LastRollout)

		want := map[string]float64{"last_rollout": got.LastRollout.Sub(base).Seconds()}
		if got.OldestPod != nil {
			want["oldest_pod"] = got.OldestPod.Sub(base).Seconds()
		}
		if got.Pods != nil {
			want["pods"] = float64(*got.Pods)
			// PromQL has no result instead of zero.
			if *got.ShortLivedPods > 0 {
				want["short_lived_pods"] = float64(*got.ShortLivedPods)
			}
		}
		if app, ok := got.Longer["app"]; ok {
			want["longer_p95_cpu"], want["longer_p99_cpu"] = app.P95CPU.AsApproximateFloat64(), app.P99CPU.AsApproximateFloat64()
			want["longer_p95_memory"], want["longer_p99_memory"] = app.P95Memory.AsApproximateFloat64(), app.P99Memory.AsApproximateFloat64()
			want["longer_oldest_sample"] = app.OldestSample.Sub(base).Seconds()
		}

		queries := windowPromQueries(t, window, longer)
		require.Len(t, queries, 6)
		all := strings.Join(queries, " or ")
		at := fmt.Sprintf("%ds", testNow.Unix()-base.Unix())
		exprs := make([]map[string]any, 0, 1+len(want))
		exprs = append(exprs, map[string]any{"expr": "count(" + all + ")", "eval_time": at, "exp_samples": []map[string]any{{"labels": "{}", "value": len(want)}}})
		for signal, v := range want {
			// CPU is in millicores and memory in bytes.
			tolerance := 1.0
			if strings.HasSuffix(signal, "_cpu") {
				tolerance = 0.0011
			}
			exprs = append(exprs, map[string]any{
				"expr":      fmt.Sprintf(`count(abs((%s) - %f) < %g and on (sartor_signal) label_replace(vector(1), "sartor_signal", %q, "", ""))`, all, v, tolerance, signal),
				"eval_time": at, "exp_samples": []map[string]any{{"labels": "{}", "value": 1}},
			})
		}
		tests[i] = map[string]any{"name": strconv.Itoa(i), "interval": "20s", "input_series": promSeries(samples, base, 20*time.Second), "promql_expr_test": exprs}
	}
	file, err := yaml.Marshal(map[string]any{"evaluation_interval": "1m", "tests": tests})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "window.test.yml")
	require.NoError(t, os.WriteFile(path, file, 0o600))
	out, err := exec.CommandContext(t.Context(), promtool, "test", "rules", path).CombinedOutput()
	require.NoError(t, err, "%s", out)
}

// promSeries returns samples as input of promtool, interval apart from base.
func promSeries(samples []sample, base time.Time, interval time.Duration) []map[string]string {
	values := map[string][]string{}
	for _, s := range samples {
		var labels []string
		for k, v := range s.attributes {
			labels = append(labels, k+"="+strconv.Quote(v))
		}
		slices.Sort(labels)
		key := s.metric + "{" + strings.Join(labels, ",") + "}"
		i := int(s.at.Sub(base) / interval)
		for len(values[key]) < i {
			values[key] = append(values[key], "_")
		}
		v := s.value
		if strings.HasSuffix(s.metric, "_created") {
			v -= float64(base.Unix())
		}
		value := strconv.FormatFloat(v, 'f', -1, 64)
		if math.IsNaN(v) {
			value = "stale"
		}
		values[key] = append(values[key], value)
	}
	out := make([]map[string]string, 0, len(values))
	for k, v := range values {
		out = append(out, map[string]string{"series": k, "values": strings.Join(v, " ")})
	}
	return out
}

// windowPromQueries returns the queries the Prometheus client runs, with the
// percentiles it calculates from the usage as functions of a subquery, which
// is evaluated at the same points as its range queries.
func windowPromQueries(t *testing.T, window, longer time.Duration) []string {
	t.Helper()
	var queries []string
	tag := func(query, signal string) {
		queries = append(queries, fmt.Sprintf(`label_replace(%s, "sartor_signal", %q, "", "")`, query, signal))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, resultType := r.FormValue("query"), "vector"
		if strings.HasSuffix(r.URL.Path, "/query_range") {
			resultType = "matrix"
			subquery := fmt.Sprintf("[%ds:%ss]", int(longer.Seconds()), r.FormValue("step"))
			signal := "cpu"
			if strings.Contains(query, "container_memory_working_set_bytes") {
				signal = "memory"
				tag(fmt.Sprintf("min_over_time(((%s) * 0 + time())%s)", query, subquery), "longer_oldest_sample")
			}
			for _, q := range []string{"95", "99"} {
				tag(fmt.Sprintf("quantile_over_time(0.%s, (%s)%s)", q, query, subquery), "longer_p"+q+"_"+signal)
			}
		} else if strings.Contains(query, "sartor_signal") {
			queries = append(queries, query)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": resultType, "result": []any{}}})
	}))
	defer server.Close()
	c, err := prometheus.NewClient(prometheus.Config{URL: server.URL})
	require.NoError(t, err)
	_, err = c.GetWindowSignals(t.Context(), "apps", exampleAPI, window, longer)
	require.NoError(t, err)
	return queries
}
