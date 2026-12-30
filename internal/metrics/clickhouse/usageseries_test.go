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
	"regexp"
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

// reportRuns returns the samples of runs of the CronJob report. Every run has a
// pod for each of its pods, and is a Job that is deleted soon after it ended.
func (n naming) reportRuns(runs ...testJob) []sample {
	out := make([]sample, 0, len(runs))
	for i, r := range runs {
		r.name, r.ownerKind, r.owner, r.state = fmt.Sprintf("report-%d", 28000000+i), "CronJob", "report", metrics.RunSucceeded
		for p := range r.pods {
			r.pods[p].name = fmt.Sprintf("%s-bbbb%c", r.name, "bcdfghjkl"[p])
			r.kept = max(r.kept, r.pods[p].start+r.pods[p].runs+time.Minute)
		}
		out = append(out, n.job(r, true)...)
	}
	return out
}

// without removes the samples in part of the time before testNow.
func without(samples []sample, from, to time.Duration) []sample {
	return slices.DeleteFunc(samples, func(s sample) bool {
		return s.at.After(testNow.Add(-from)) && s.at.Before(testNow.Add(-to))
	})
}

// describePoint returns "value pods", or "gap" or "missing" instead of the value.
func describePoint(s *metrics.UsageSeries, i int) string {
	value := "missing"
	switch p := s.Points[i]; {
	case p.Value != nil:
		value = strconv.FormatFloat(math.Round(*p.Value*100+1e-6)/100, 'g', -1, 64)
	case p.Gap:
		value = "gap"
	}
	return value + " " + strconv.FormatFloat(s.PodCount[i].Value, 'g', -1, 64)
}

// pointOf returns the index of the point that covers a time before testNow.
func pointOf(s *metrics.UsageSeries, ago time.Duration) int {
	return slices.IndexFunc(s.Points, func(p metrics.NullablePoint) bool { return p.Timestamp >= testNow.Add(-ago).Unix() })
}

func TestUsageSeries_Runs(t *testing.T) {
	const h, m = time.Hour, time.Minute
	const day = 24 * h
	run := func(age, runs time.Duration, cores, mib float64) testJob {
		return testJob{age: age, pods: []runPod{{runs: runs, cores: cores, mib: mib}}}
	}
	forEachPreset(t, func(t *testing.T, n naming, database string) {
		insert(t, database, without(n.reportRuns(
			run(6*day, 2*m, 3, 900),
			run(5*day, 90*time.Second, 0.5, 100),
			run(4*day+20*time.Second, 25*time.Second, 0.5, 50), // one sample
			testJob{age: 3 * day, pods: []runPod{{runs: 10 * m, cores: 0.1, mib: 60}, {runs: 10 * m, cores: 0.6, mib: 30}, {runs: 10 * m, cores: 0.2, mib: 40}}},
			run(3*day-5*m, 15*m, 0.4, 70), // starts before the one before ended
			run(2*day, 8*h, 0.3, 200),     // without samples for five hours
			run(20*m, day, 0.7, 80),       // still runs
		), 2*day-h, 2*day-6*h))
		c := newTestClient(t, Config{Database: database, Preset: n.preset})
		get := func(resource, agg string, window time.Duration) *metrics.UsageSeries {
			s, err := c.GetUsageSeries(t.Context(), "apps", report, "app", resource, agg, window, true)
			require.NoError(t, err)
			require.Empty(t, s.Reason)
			require.Zero(t, s.RateWindow)
			return s
		}
		for _, tt := range []struct {
			name               string
			ago                time.Duration
			cpu, sum, mem, all string
		}{
			{name: "before the first run", ago: 6*day + 3*h, cpu: "gap 0", sum: "gap 0", mem: "gap 0"},
			{name: "short run", ago: 6*day - m, cpu: "3 1", sum: "3 1", mem: "900 1"},
			{name: "shorter run", ago: 5*day - m, cpu: "0.5 1", sum: "0.5 1", mem: "100 1"},
			{name: "between two runs", ago: 4*day + 12*h, cpu: "gap 0", sum: "gap 0", mem: "gap 0"},
			{name: "one sample", ago: 4 * day, cpu: "gap 0", sum: "gap 0", mem: "50 1"},
			{name: "overlapping runs", ago: 3*day - 7*m, cpu: "0.6 4", sum: "1.3 4", mem: "70 4"},
			{name: "missing scrapes", ago: 2*day - 4*h, cpu: "missing 1", sum: "missing 1", mem: "missing 1"},
			{name: "after missing scrapes", ago: 2*day - 7*h, cpu: "0.3 1", sum: "0.3 1", mem: "200 1"},
			{name: "after the long run", ago: 2*day - 10*h, cpu: "gap 0", sum: "gap 0", mem: "gap 0"},
			{name: "still runs", ago: 0, cpu: "0.7 1", sum: "0.7 1", mem: "80 1"},
		} {
			for query, want := range map[[2]string]string{
				{metrics.ResourceTypeCPU, metrics.AggregationMax}:    tt.cpu,
				{metrics.ResourceTypeCPU, metrics.AggregationSum}:    tt.sum,
				{metrics.ResourceTypeMemory, metrics.AggregationMax}: tt.mem,
			} {
				s := get(query[0], query[1], 7*day)
				require.Equal(t, 3024*time.Second, s.Step)
				i := pointOf(s, tt.ago)
				if i < 0 {
					i = len(s.Points) - 1
				}
				assert.Equal(t, want, describePoint(s, i), "%s, %s", tt.name, query)
			}
		}

		points, err := c.GetTimeSeriesMetrics(t.Context(), "apps", report, "app", metrics.ResourceTypeCPU, 7*day)
		require.NoError(t, err)
		assert.InDelta(t, 3, points[0].Value, 0.01)

		s := get(metrics.ResourceTypeCPU, metrics.AggregationAvg, h)
		assert.Equal(t, "gap 0", describePoint(s, pointOf(s, 30*m)))
		assert.Equal(t, "0.7 1", describePoint(s, pointOf(s, 10*m)))

		none, err := c.GetUsageSeries(t.Context(), "apps", metrics.Workload{Kind: "CronJob", Name: "other", Pods: metrics.PodsByJob}, "app",
			metrics.ResourceTypeCPU, metrics.AggregationMax, 7*day, true)
		require.NoError(t, err)
		assert.Empty(t, none.Points)
		assert.NotEmpty(t, none.Reason)
	})
}

// upTime is a time in which one pod of a Deployment was running, before testNow.
type upTime struct{ from, to time.Duration }

// deployment returns the samples of a pod of example-api for each of the times,
// at whole and half minutes. Every other pod ends with a stale marker.
func (n naming) deployment(up ...upTime) []sample {
	const replicaSetName, letters = "example-api-5d4f8c7b9", "bcdfghjklmnpqrstvwxz"
	const interval = 30 * time.Second
	var out []sample
	for i, u := range up {
		pod := fmt.Sprintf("%s-bbb%c%c", replicaSetName, letters[i/20], letters[i%20])
		resource, attributes := n.container("apps", "example-api", pod, "app")
		add := func(at time.Time, cpu, memory, owned float64) {
			out = append(out, sample{n.cpu, resource, attributes, at, cpu, cumulative}, sample{n.mem, resource, attributes, at, memory, 0})
			if n.preset == PresetPrometheusNames {
				out = append(out, sample{"kube_pod_owner", attrs{"service.name": "scrape"}, attrs{
					"namespace": "apps", "pod": pod, "owner_kind": "ReplicaSet", "owner_name": replicaSetName}, at, owned, 0})
			}
		}
		at := testNow.Add(-u.from).Truncate(interval).Add(interval)
		for start := at; !at.After(testNow.Add(-u.to)); at = at.Add(interval) {
			add(at, 1000+0.5*at.Sub(start).Seconds(), 200*mib, 1)
		}
		if i%2 == 1 && !at.After(testNow) {
			add(at, math.NaN(), math.NaN(), math.NaN())
		}
	}
	return out
}

// Other kinds only have gaps where no pod has samples for long.
func TestUsageSeries_LongGaps(t *testing.T) {
	const h, m = time.Hour, time.Minute
	const day = 24 * h
	forEachPreset(t, func(t *testing.T, n naming, database string) {
		insert(t, database, n.deployment(
			upTime{6 * day, 5 * day}, // created
			upTime{5*day - 4*m, 4 * day},
			upTime{4*day - 14*m, 3 * day}, // missed scrapes
			upTime{3*day - 12*h, 10 * h},  // scaled to zero
			upTime{10*h - 14*m, 8 * h},
			upTime{8*h - 25*m, 6 * h},
			upTime{3 * h, 40 * m}, // deleted
		))
		c := newTestClient(t, Config{Database: database, Preset: n.preset})
		for _, resource := range []string{metrics.ResourceTypeCPU, metrics.ResourceTypeMemory} {
			// The gaps, as the hours between the points around them.
			gaps := func(window time.Duration) []string {
				s, err := c.GetUsageSeries(t.Context(), "apps", exampleAPI, "app", resource, metrics.AggregationSum, window, true)
				require.NoError(t, err)
				var out []string
				last := -1
				for i, p := range s.Points {
					if p.Gap {
						assert.Nil(t, p.Value)
						assert.Zero(t, s.PodCount[i].Value)
					}
					if p.Value == nil {
						continue
					}
					if last < 0 && i > 0 && s.Points[i-1].Gap || last >= 0 && slices.ContainsFunc(s.Points[last:i], func(p metrics.NullablePoint) bool { return p.Gap }) {
						from := "start"
						if last >= 0 {
							from = strconv.Itoa(int(math.Round(testNow.Sub(time.Unix(s.Points[last].Timestamp, 0)).Hours())))
						}
						out = append(out, fmt.Sprintf("%s-%.0f", from, math.Round(testNow.Sub(time.Unix(p.Timestamp, 0)).Hours())))
					}
					last = i
				}
				if s.Points[len(s.Points)-1].Gap {
					out = append(out, fmt.Sprintf("%.0f-end", testNow.Sub(time.Unix(s.Points[last].Timestamp, 0)).Hours()))
				}
				return out
			}
			assert.Equal(t, []string{"start-144", "72-60", "6-3"}, gaps(7*day), "%s: 25 and 40 minutes are less than a step", resource)
			assert.Equal(t, []string{"8-7", "6-3", "1-end"}, gaps(day), resource)
			assert.Equal(t, []string{"6-3", "1-end"}, gaps(6*h), resource)
		}
	})
}

// TestUsageSeries_RunsMatchPromQL runs the queries of the Prometheus client with
// promtool on the same samples and compares the series.
func TestUsageSeries_RunsMatchPromQL(t *testing.T) {
	const h, m = time.Hour, time.Minute
	const day = 24 * h
	n := namings[slices.IndexFunc(namings, func(n naming) bool { return n.preset == PresetPrometheusNames })]
	r := rand.New(rand.NewPCG(5, 6))
	seconds := func(from, to time.Duration) time.Duration {
		return from + time.Duration(r.IntN(int((to-from)/time.Second)))*time.Second
	}
	pods := func(count int, shortest, longest time.Duration) []runPod {
		out := make([]runPod, count)
		for i := range out {
			out[i] = runPod{start: seconds(time.Second, m), runs: seconds(shortest, longest), cores: math.Round(100*r.Float64()) / 100, mib: float64(1 + r.IntN(900))}
		}
		return out
	}
	daily := make([]testJob, 0, 6)
	var frequent []testJob
	mixed := make([]testJob, 0, 14)
	for i := range 6 {
		daily = append(daily, testJob{age: 6*day - time.Duration(i)*day, pods: pods(1, 2*m, 3*h)})
	}
	for age := 3 * h; age > 0; age -= 5 * m {
		frequent = append(frequent, testJob{age: age, pods: pods(1, 5*time.Second, 7*m)})
	}
	for range 14 {
		mixed = append(mixed, testJob{age: seconds(m, 23*h), pods: pods(1+r.IntN(4), 5*time.Second, []time.Duration{m, 10 * m, 5 * h}[r.IntN(3)])})
	}
	hole := without(n.reportRuns(testJob{age: 20 * h, pods: pods(2, 9*h, 10*h)}, testJob{age: 5 * h, pods: pods(1, m, 10*m)}), 18*h, 13*h)

	for name, tt := range map[string]struct {
		window  time.Duration
		samples []sample
	}{
		"daily":           {7 * day, n.reportRuns(daily...)},
		"every 5 minutes": {6 * h, n.reportRuns(frequent...)},
		"mixed":           {day, n.reportRuns(mixed...)},
		"one hour":        {h, n.reportRuns(frequent...)},
		"missing scrapes": {day, hole},
	} {
		t.Run(name, func(t *testing.T) {
			compareWithPromQL(t, report, tt.window, tt.samples, func(at int64, prom, clickhouse string) {
				assert.Equal(t, prom, clickhouse, "at %d", at)
			})
		})
	}
}

// The pods of a Deployment have the same gaps, also with owners, stale markers and
// samples missing for a while just below or above the threshold.
func TestUsageSeries_LongGapsMatchPromQL(t *testing.T) {
	const h, m = time.Hour, time.Minute
	n := namings[slices.IndexFunc(namings, func(n naming) bool { return n.preset == PresetPrometheusNames })]
	for window, holes := range map[time.Duration][]time.Duration{
		h:          {m, 5 * m, 14 * m, 16 * m},
		6 * h:      {5 * m, 14 * m, 16 * m, 40 * m},
		24 * h:     {5 * m, 14 * m, 16 * m, 23 * m, 3 * h},
		7 * 24 * h: {5 * m, 16 * m, 45 * m, 55 * m, 2 * h, 9 * h},
	} {
		for _, owners := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s owners=%t", window, owners), func(t *testing.T) {
				r := rand.New(rand.NewPCG(uint64(window), 7))
				up := make([]upTime, 0, 100)
				for ago := window - window/20; ago > 0; {
					to := ago - m - time.Duration(r.Int64N(int64(window/8)))
					up = append(up, upTime{ago, max(to, 0)})
					ago = to - holes[r.IntN(len(holes))]
				}
				samples := n.deployment(up...)
				if owners {
					for at := testNow.Add(-window - h).Truncate(m); !at.After(testNow); at = at.Add(m / 2) {
						samples = append(samples, sample{"kube_replicaset_owner", attrs{"service.name": "scrape"}, attrs{
							"namespace": "apps", "replicaset": "example-api-5d4f8c7b9", "owner_kind": "Deployment", "owner_name": "example-api"}, at, 1, 0})
					}
				}
				lastSample := func(at int64) (last int64) {
					for _, s := range samples {
						if t := s.at.Unix(); s.metric == n.cpu && !math.IsNaN(s.value) && t <= at {
							last = max(last, t)
						}
					}
					return last
				}
				compareWithPromQL(t, exampleAPI, window, samples, func(at int64, prom, clickhouse string) {
					if since := at - lastSample(at); owners && prom != clickhouse {
						// The rate goes on for 5 minutes, but not without an owner.
						assert.Contains(t, []string{"gap 0", "missing 0"}, prom)
						assert.True(t, 0 < since && since < 300, "%s at %d", clickhouse, at)
						return
					}
					assert.Equal(t, prom, clickhouse)
				})
			})
		}
	}
}

// compareWithPromQL calls same with the points of both clients.
func compareWithPromQL(t *testing.T, w metrics.Workload, window time.Duration, samples []sample, same func(at int64, prom, clickhouse string)) {
	t.Helper()
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("SARTOR_REQUIRE_PROMTOOL") != "" {
			t.Fatal(err)
		}
		t.Skip("promtool is not in PATH")
	}
	database := newDatabase(t, schemaOf(PresetPrometheusNames))
	insert(t, database, samples)
	c := newTestClient(t, Config{Database: database, Preset: PresetPrometheusNames})
	prom := promRangeClient(t, promtool, samples, window)
	for resource, agg := range map[string]string{metrics.ResourceTypeCPU: metrics.AggregationSum, metrics.ResourceTypeMemory: metrics.AggregationMax} {
		get := func(s metrics.Source) *metrics.UsageSeries {
			series, err := s.GetUsageSeries(t.Context(), "apps", w, "app", resource, agg, window, true)
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(series.Points), 200)
			return series
		}
		fromProm, fromClickHouse := get(prom), get(c)
		// The number of points depends on the time of day.
		for i := 200; i > 0; i-- {
			at := len(fromClickHouse.Points) - i
			same(fromClickHouse.Points[at].Timestamp, describePoint(fromProm, len(fromProm.Points)-i), describePoint(fromClickHouse, at))
		}
	}
}

var (
	promtoolLineRE  = regexp.MustCompile(`(?m)^\s+got: ?(.*)$`)
	promtoolValueRE = regexp.MustCompile(`\{([^{}]*)\} (\S+?)(?:,|$)`)
)

// promRangeClient returns a Prometheus client whose queries promtool evaluates
// on samples. It asks for the time until now, and gets that until testNow.
func promRangeClient(t *testing.T, promtool string, samples []sample, window time.Duration) *prometheus.Client {
	t.Helper()
	// promtool starts at the Unix epoch. All steps are multiples of these.
	const steps = 15120
	base := time.Unix((testNow.Add(-window).Unix()/steps-6)*steps, 0)
	series := promSeries(samples, base, 30*time.Second)
	eval := func(query string, times []int64) []string {
		// promtool leaves out the samples at the last time.
		times = append(slices.Clone(times), times[len(times)-1]+60)
		tests := make([]map[string]any, len(times))
		for i, at := range times {
			// The difference to a series that never exists is the result.
			tests[i] = map[string]any{"expr": query, "eval_time": fmt.Sprintf("%ds", at-base.Unix()), "exp_samples": []map[string]any{{"labels": `{never="x"}`, "value": 1}}}
		}
		file, err := yaml.Marshal(map[string]any{"evaluation_interval": "1m", "tests": []any{map[string]any{"interval": "30s", "input_series": series, "promql_expr_test": tests}}})
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), "series.test.yml")
		require.NoError(t, os.WriteFile(path, file, 0o600))
		out, _ := exec.CommandContext(t.Context(), promtool, "test", "rules", path).CombinedOutput()
		lines := promtoolLineRE.FindAllStringSubmatch(string(out), -1)
		require.Len(t, lines, len(times), "%s\n%.2000s", query, out)
		values := make([]string, len(lines))
		for i, line := range lines {
			if m := promtoolValueRE.FindStringSubmatch(line[1]); m != nil {
				values[i] = m[2]
			}
		}
		return values[:len(values)-1]
	}
	var shift int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result, resultType := []any{}, "vector"
		add := func(field string, value any) {
			result = append(result, map[string]any{"metric": map[string]string{}, field: value})
		}
		if !strings.HasSuffix(r.URL.Path, "/query_range") {
			if v := eval(r.FormValue("query"), []int64{testNow.Unix()})[0]; v != "" {
				add("value", []any{testNow.Unix(), v})
			}
		} else {
			resultType = "matrix"
			number := func(name string) int64 {
				v, err := strconv.ParseFloat(r.FormValue(name), 64)
				assert.NoError(t, err)
				return int64(v)
			}
			start, end, step := number("start"), number("end"), number("step")
			if end-start >= int64(window/time.Second) { // or else only a part of the time
				shift = end - testNow.Unix()/step*step
			}
			var times []int64
			for at := start; at <= end; at += step {
				times = append(times, at-shift)
			}
			var values [][]any
			for i, v := range eval(r.FormValue("query"), times) {
				if v != "" {
					values = append(values, []any{times[i] + shift, v})
				}
			}
			if len(values) > 0 {
				add("values", values)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": resultType, "result": result}})
	}))
	t.Cleanup(server.Close)
	c, err := prometheus.NewClient(prometheus.Config{URL: server.URL})
	require.NoError(t, err)
	return c
}
