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
	"encoding/json"
	"fmt"
	"io"
	"math"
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
)

// simulation is a Prometheus with made-up series. promtool evaluates the
// queries. Its time starts at the Unix epoch.
type simulation struct {
	t        *testing.T
	promtool string
	now      time.Duration
	series   []simulatedSeries
	queries  int
	// longest is the longest range that queries can have, when there is a limit.
	longest time.Duration
}

type simulatedSeries struct {
	Series  string `json:"series"`
	Values  string `json:"values"`
	samples int
}

const scrapeInterval = 15 * time.Second

func newSimulation(t *testing.T) *simulation {
	t.Helper()
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("SARTOR_REQUIRE_PROMTOOL") != "" {
			t.Fatal(err)
		}
		t.Skip("promtool is not in PATH")
	}
	return &simulation{t: t, promtool: promtool, now: 26 * h}
}

// add adds samples with the value of f at every scrape from start until end. A
// series can have several such parts, one after the other.
func (s *simulation) add(series string, start, end time.Duration, f func(age time.Duration) float64) {
	i := slices.IndexFunc(s.series, func(x simulatedSeries) bool { return x.Series == series })
	if i < 0 {
		i = len(s.series)
		s.series = append(s.series, simulatedSeries{Series: series})
	}
	var b strings.Builder
	n := int((start + scrapeInterval - 1) / scrapeInterval)
	if gap := n - s.series[i].samples; gap > 0 {
		fmt.Fprintf(&b, "_x%d ", gap)
	}
	at := time.Duration(n) * scrapeInterval
	for ; at < end && at <= s.now; at += scrapeInterval {
		fmt.Fprintf(&b, "%g ", f(at-start))
		n++
	}
	if at <= s.now {
		b.WriteString("stale ")
		n++
	}
	s.series[i].Values += b.String()
	s.series[i].samples = n
}

func constant(v float64) func(time.Duration) float64 { return func(time.Duration) float64 { return v } }

type simulatedPod struct {
	name       string
	start, end time.Duration
	cores, mib float64
	oomKilled  bool
	restarts   int
	// reasons are those of the restarts that were seen.
	reasons []string
	limits  bool
}

type simulatedJob struct {
	name, ownerKind, owner string
	created, deleted       time.Duration
	// condition is complete, failed or empty, from ended on.
	condition string
	ended     time.Duration
	pods      []simulatedPod
}

func (s *simulation) job(j simulatedJob) {
	id := fmt.Sprintf(`namespace="apps",job_name=%q`, j.name)
	s.add(fmt.Sprintf(`kube_job_created{%s}`, id), j.created, j.deleted, constant(j.created.Seconds()))
	s.add(fmt.Sprintf(`kube_job_owner{%s,owner_kind=%q,owner_name=%q}`, id, j.ownerKind, j.owner), j.created, j.deleted, constant(1))
	if j.condition != "" {
		s.add(fmt.Sprintf(`kube_job_%s{%s,condition="true"}`, j.condition, id), j.ended, j.deleted, constant(1))
	}
	for _, p := range j.pods {
		id := fmt.Sprintf(`namespace="apps",pod=%q`, p.name)
		s.add(fmt.Sprintf(`kube_pod_owner{%s,owner_kind="Job",owner_name=%q}`, id, j.name), p.start, j.deleted, constant(1))
		s.add(fmt.Sprintf(`kube_pod_created{%s}`, id), p.start, j.deleted, constant(p.start.Seconds()))
		s.add(fmt.Sprintf(`kube_pod_status_phase{%s,phase="Running"}`, id), p.start, p.end, constant(1))
		s.usage(p)
		id += `,container="app"`
		s.add(fmt.Sprintf(`kube_pod_container_status_restarts_total{%s}`, id), p.start, j.deleted, constant(float64(p.restarts)))
		for i, reason := range p.reasons {
			at := p.start + time.Duration(i+1)*20*time.Second
			until := at + 20*time.Second
			if i == len(p.reasons)-1 {
				until = j.deleted
			}
			s.add(fmt.Sprintf(`kube_pod_container_status_last_terminated_reason{%s,reason=%q}`, id, reason), at, until, constant(1))
		}
		reason := "Completed"
		if p.oomKilled {
			reason = "OOMKilled"
		}
		if p.end < s.now {
			s.add(fmt.Sprintf(`kube_pod_container_status_terminated_reason{%s,reason=%q}`, id, reason), p.end, j.deleted, constant(1))
			s.add(fmt.Sprintf(`kube_pod_completion_time{namespace="apps",pod=%q}`, p.name), p.end, j.deleted, constant(p.end.Seconds()))
		}
		s.add(fmt.Sprintf(`kube_pod_container_resource_requests{%s,resource="memory"}`, id), p.start, j.deleted, constant(200))
		if p.limits {
			s.add(fmt.Sprintf(`kube_pod_container_resource_limits{%s,resource="cpu"}`, id), p.start, j.deleted, constant(2))
			s.add(fmt.Sprintf(`container_cpu_cfs_periods_total{%s}`, id), p.start, p.end, func(age time.Duration) float64 { return age.Seconds() * 10 })
			s.add(fmt.Sprintf(`container_cpu_cfs_throttled_periods_total{%s}`, id), p.start, p.end, func(age time.Duration) float64 { return age.Seconds() })
		}
	}
}

func (s *simulation) usage(p simulatedPod) {
	id := fmt.Sprintf(`namespace="apps",pod=%q,container="app"`, p.name)
	s.add(fmt.Sprintf(`container_cpu_usage_seconds_total{%s}`, id), p.start, p.end, func(age time.Duration) float64 { return age.Seconds() * p.cores })
	s.add(fmt.Sprintf(`container_memory_working_set_bytes{%s}`, id), p.start, p.end, constant(p.mib))
}

var (
	gotLineRE   = regexp.MustCompile(`(?m)^\s+got: ?(.*)$`)
	gotSampleRE = regexp.MustCompile(`\{([^{}]*)\} (\S+?)(?:,|$)`)
	gotLabelRE  = regexp.MustCompile(`([a-zA-Z_]\w*)=("(?:[^"\\]|\\.)*")`)
)

// eval evaluates a query at several times. promtool prints the result as the
// difference to what is expected, which is a series that never exists.
func (s *simulation) eval(query string, times []time.Duration) [][]sample {
	s.queries++
	tests := make([]map[string]any, 0, len(times))
	for _, at := range times {
		tests = append(tests, map[string]any{"expr": query, "eval_time": at.String(), "exp_samples": []map[string]any{{"labels": `{never="x"}`, "value": 1}}})
	}
	file, err := yaml.Marshal(map[string]any{
		"evaluation_interval": "10m",
		"tests":               []any{map[string]any{"interval": scrapeInterval.String(), "input_series": s.series, "promql_expr_test": tests}},
	})
	require.NoError(s.t, err)
	path := filepath.Join(s.t.TempDir(), "runs.test.yml")
	require.NoError(s.t, os.WriteFile(path, file, 0o600))
	out, _ := exec.CommandContext(s.t.Context(), s.promtool, "test", "rules", path).CombinedOutput()
	lines := gotLineRE.FindAllStringSubmatch(string(out), -1)
	require.Len(s.t, lines, len(times), "%s\n%s", query, out)
	results := make([][]sample, len(times))
	for i, line := range lines {
		for _, m := range gotSampleRE.FindAllStringSubmatch(line[1], -1) {
			labels := map[string]string{}
			for _, l := range gotLabelRE.FindAllStringSubmatch(m[1], -1) {
				labels[l[1]], err = strconv.Unquote(l[2])
				require.NoError(s.t, err)
			}
			results[i] = append(results[i], sample{labels: labels, value: m[2]})
		}
	}
	return results
}

func (s *simulation) client(cfg Config) *Client {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !assert.NoError(s.t, r.ParseForm()) {
			return
		}
		// The replica history is a single series, so it is never too large.
		if s.longest > 0 && !strings.Contains(r.Form.Get("query"), "kube_statefulset_replicas") && longestRange(s.t, r.Form.Get("query")) > s.longest {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, memoryAnswer)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/query_range") {
			at := min(time.Duration(formFloat(s.t, r, "time"))*time.Second, s.now)
			writeVector(w, s.eval(r.Form.Get("query"), []time.Duration{at})[0]...)
			return
		}
		start, end, step := formFloat(s.t, r, "start"), formFloat(s.t, r, "end"), formFloat(s.t, r, "step")
		var times []time.Duration
		for at := start; at <= end; at += step {
			times = append(times, time.Duration(at)*time.Second)
		}
		var values [][]any
		for i, result := range s.eval(r.Form.Get("query"), times) {
			if len(result) > 0 {
				values = append(values, []any{times[i].Seconds(), result[0].value})
			}
		}
		result := []any{}
		if len(values) > 0 {
			result = append(result, map[string]any{"metric": map[string]string{}, "values": values})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": result}})
	}))
	s.t.Cleanup(server.Close)
	cfg.URL = server.URL
	c, err := NewClient(cfg)
	require.NoError(s.t, err)
	c.now = func() time.Time { return time.Unix(0, 0).Add(s.now) }
	return c
}

// describe returns a run as "name state pods cpu memory".
func describe(runs []metrics.Run) []string {
	value := func(v *float64) string {
		if v == nil {
			return "-"
		}
		return strconv.FormatFloat(math.Round(*v*100)/100, 'g', -1, 64)
	}
	out := make([]string, len(runs))
	for i, r := range runs {
		out[i] = fmt.Sprintf("%s %s %d %s %s", r.Name, r.State, r.Pods, value(r.Containers["app"].CPU), value(r.Containers["app"].Memory))
	}
	return out
}

const h, m = time.Hour, time.Minute

// cronJobRuns is a CronJob called report, whose Jobs are kept or deleted.
func cronJobRuns(s *simulation) {
	cron := func(number int, created, deleted time.Duration, condition string, ended time.Duration, pods ...simulatedPod) {
		name := fmt.Sprintf("report-%08d", number)
		for i := range pods {
			pods[i].name = name + "-" + pods[i].name
		}
		s.job(simulatedJob{name, "CronJob", "report", created, deleted, condition, ended, pods})
	}
	// Before the last runs, with more usage.
	cron(28000001, 3*h, 4*h, "complete", 3*h+2*m, simulatedPod{name: "aaaaa", start: 3 * h, end: 3*h + 2*m, cores: 3, mib: 900})
	// Deleted soon after it ended.
	cron(28000002, 10*h, 10*h+3*m, "complete", 10*h+m, simulatedPod{name: "bbbbb", start: 10*h + time.Second, end: 10*h + m, cores: 0.5, mib: 100})
	// One sample.
	cron(28000003, 11*h, 12*h, "complete", 11*h+14*time.Second, simulatedPod{name: "ccccc", start: 11*h + time.Second, end: 11*h + 16*time.Second, cores: 0.5, mib: 50})
	// Between two scrapes.
	cron(28000004, 12*h, 13*h, "complete", 12*h+10*time.Second, simulatedPod{name: "ddddd", start: 12*h + time.Second, end: 12*h + 12*time.Second, cores: 0.5, mib: 50})
	// Killed, and retried by the Job.
	cron(28000005, 13*h, 14*h, "complete", 13*h+5*m,
		simulatedPod{name: "fffff", start: 13 * h, end: 13*h + 2*m, cores: 0.2, mib: 199, oomKilled: true},
		simulatedPod{name: "ggggg", start: 13*h + 3*m, end: 13*h + 5*m, cores: 0.3, mib: 150, limits: true})
	cron(28000006, 14*h, 15*h, "failed", 14*h+2*m, simulatedPod{name: "hhhhh", start: 14 * h, end: 14*h + 2*m, cores: 0.1, mib: 20})
	// Three pods at the same time, and the next run starts before they end.
	cron(28000007, 15*h, 16*h, "complete", 15*h+10*m,
		simulatedPod{name: "jjjjj", start: 15 * h, end: 15*h + 10*m, cores: 0.1, mib: 60},
		simulatedPod{name: "kkkkk", start: 15 * h, end: 15*h + 10*m, cores: 0.6, mib: 30},
		simulatedPod{name: "lllll", start: 15 * h, end: 15*h + 10*m, cores: 0.2, mib: 40})
	cron(28000008, 15*h+5*m, 16*h, "complete", 15*h+20*m, simulatedPod{name: "mmmmm", start: 15*h + 5*m, end: 15*h + 20*m, cores: 0.4, mib: 70})
	// Still runs.
	cron(28000009, 25*h+50*m, 99*h, "", 0, simulatedPod{name: "nnnnn", start: 25*h + 50*m, end: 99 * h, cores: 0.7, mib: 80})
	// Suspended Job without pods.
	cron(28000010, 25*h+55*m, 99*h, "", 0)

	// Not of this CronJob, although the names look like it.
	s.job(simulatedJob{"report-daily-28000008", "CronJob", "report-daily", 15 * h, 99 * h, "complete", 15*h + 9*m,
		[]simulatedPod{{name: "report-daily-28000008-zzzzz", start: 15 * h, end: 15*h + 9*m, cores: 9, mib: 9999, oomKilled: true}}})
	s.job(simulatedJob{"report-28000008-0", "", "", 15 * h, 99 * h, "complete", 15*h + 9*m,
		[]simulatedPod{{name: "report-28000008-0-zzzzz", start: 15 * h, end: 15*h + 9*m, cores: 9, mib: 9999}}})
}

func TestRuns_CronJob(t *testing.T) {
	s := newSimulation(t)
	cronJobRuns(s)
	c := s.client(Config{})
	w := Workload{Kind: "CronJob", Name: "report", Pods: metrics.PodsByJob}

	got, err := c.GetRuns(t.Context(), "apps", w, 24*h, 6)
	require.NoError(t, err)
	assert.False(t, got.PodNamesOnly)
	assert.Equal(t, []string{
		"report-28000009 Unfinished 1 0.7 80",
		"report-28000008 Succeeded 1 0.4 70",
		"report-28000007 Succeeded 3 0.6 60",
		"report-28000006 Failed 1 0.1 20",
		"report-28000005 Succeeded 2 0.3 199",
		"report-28000004 Succeeded 0 - -",
		"report-28000003 Succeeded 1 - 50",
	}, describe(got.Runs))
	assert.InDelta(t, 3, *got.Highest["app"].CPU, 0.01, "of a run before the last ones")
	assert.InDelta(t, 900, *got.Highest["app"].Memory, 0)
	require.NotNil(t, got.PodSecondsPerDay)
	assert.InDelta(t, (2+1+2+2+2+3*10+15+10)*60, *got.PodSecondsPerDay, 5*60)

	got, err = c.GetRuns(t.Context(), "apps", w, 24*h, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{"report-28000003 Succeeded 1 - 50", "report-28000002 Succeeded 1 0.5 100", "report-28000001 Succeeded 1 3 900"}, describe(got.Runs)[6:],
		"also when the Job was deleted")
	assert.Equal(t, time.Unix(0, 0).UTC().Add(10*h), got.Runs[7].Start)

	signals, err := c.GetRunSignals(t.Context(), "apps", w, 24*h)
	require.NoError(t, err)
	app := signals["app"]
	require.NotNil(t, app.OOMKills)
	assert.EqualValues(t, 1, *app.OOMKills, "without a restart")
	assert.EqualValues(t, 0, *app.Restarts)
	assert.InDelta(t, 200, *app.OOMKillMemory, 0)
	assert.WithinDuration(t, time.Unix(0, 0).Add(13*h+2*m), *app.LastOOMKill, time.Second)
	assert.InDelta(t, 10, *app.ThrottledPercent, 1)
	assert.InDelta(t, 2, *app.CPULimit, 0)
}

// The chart has the runs that the analysis counts, wherever they are between two
// of its points.
func TestUsageSeries_Runs(t *testing.T) {
	s := newSimulation(t)
	cronJobRuns(s)
	s.job(simulatedJob{"report-28000011", "CronJob", "report", 18 * h, 24 * h, "complete", 23 * h,
		[]simulatedPod{{name: "report-28000011-ppppp", start: 18 * h, end: 19 * h, cores: 0.2, mib: 30}}})
	s.usage(simulatedPod{name: "report-28000011-ppppp", start: 22 * h, end: 23 * h, cores: 0.2, mib: 30})
	c := s.client(Config{})
	w := Workload{Kind: "CronJob", Name: "report", Pods: metrics.PodsByJob}
	// at returns the point that covers what happened at a time.
	at := func(series *UsageSeries, when time.Duration) (float64, float64) {
		i := slices.IndexFunc(series.Points, func(p NullablePoint) bool { return p.Timestamp >= int64(when.Seconds()) })
		if series.Points[i].Value == nil {
			return -1, series.PodCount[i].Value
		}
		return *series.Points[i].Value, series.PodCount[i].Value
	}
	gap := func(series *UsageSeries, when time.Duration) bool {
		return series.Points[slices.IndexFunc(series.Points, func(p NullablePoint) bool { return p.Timestamp >= int64(when.Seconds()) })].Gap
	}
	get := func(resource, agg string) *UsageSeries {
		series, err := c.GetUsageSeries(t.Context(), "apps", w, "app", resource, agg, 24*h, true)
		require.NoError(t, err)
		require.Equal(t, 432*time.Second, series.Step)
		require.Len(t, series.Points, 201)
		return series
	}

	runs, err := c.GetRuns(t.Context(), "apps", w, 24*h, 10)
	require.NoError(t, err)
	highest := func(series *UsageSeries) float64 {
		out := 0.0
		for _, p := range series.Points {
			if p.Value != nil {
				out = max(out, *p.Value)
			}
		}
		return out
	}
	cpu := get(ResourceTypeCPU, AggregationMax)
	assert.InDelta(t, *runs.Highest["app"].CPU, highest(cpu), 0.001)
	assert.InDelta(t, *runs.Highest["app"].Memory/(1<<20), highest(get(ResourceTypeMemory, AggregationMax)), 1e-9)

	for _, tt := range []struct {
		name             string
		when             time.Duration
		value, pods, sum float64
		gap              bool
	}{
		{name: "the Job was deleted soon", when: 10*h + 30*time.Second, value: 0.5, pods: 1, sum: 0.5},
		{name: "before the first run", when: 2*h + 30*m, value: -1, sum: -1, gap: true},
		{name: "a single sample", when: 11*h + 10*time.Second, value: -1, sum: -1, gap: true},
		{name: "between two runs", when: 17 * h, value: -1, sum: -1, gap: true},
		{name: "without samples during a run", when: 21 * h, value: -1, pods: 1, sum: -1},
		{name: "two retries, one after the other", when: 13*h + 2*m, value: 0.3, pods: 1, sum: 0.3},
		{name: "runs that overlap", when: 15*h + 8*m, value: 0.6, pods: 4, sum: 1.3},
	} {
		value, pods := at(cpu, tt.when)
		assert.InDelta(t, tt.value, value, 0.001, tt.name)
		assert.InDelta(t, tt.pods, pods, 0, tt.name)
		assert.Equal(t, tt.gap, gap(cpu, tt.when), tt.name)
		value, _ = at(get(ResourceTypeCPU, AggregationSum), tt.when)
		assert.InDelta(t, tt.sum, value, 0.001, tt.name)
	}
}

// Without kube-state-metrics, the pods are matched by name like in the analysis.
func TestUsageSeries_RunsPodNames(t *testing.T) {
	s := newSimulation(t)
	s.usage(simulatedPod{name: "worker-bcdfg-hjklm", start: 20*h + 3*m, end: 20*h + 5*m, cores: 0.5, mib: 1 << 20})
	s.usage(simulatedPod{name: "worker-large-bcdfg-hjklm", start: 20*h + 3*m, end: 20*h + 5*m, cores: 5, mib: 9 << 20})
	c := s.client(Config{})
	series, err := c.GetUsageSeries(t.Context(), "apps", Workload{Kind: "ScaledJob", Name: "worker", Pods: metrics.PodsByJob}, "app",
		ResourceTypeMemory, AggregationSum, 24*h, true)
	require.NoError(t, err)
	var points []float64
	for _, p := range series.Points {
		if p.Value != nil {
			points = append(points, *p.Value)
		}
	}
	assert.Equal(t, []float64{1}, points)
}

// Every run is over before the next whole minute.
func TestRuns_PodSecondsOfShortRuns(t *testing.T) {
	s := newSimulation(t)
	for i := range 120 {
		start := 24*h + time.Duration(i)*m + 5*time.Second
		name := fmt.Sprintf("report-%d", 28000000+i)
		s.job(simulatedJob{name, "CronJob", "report", start, start + 5*m, "complete", start + 45*time.Second,
			[]simulatedPod{{name: name + "-bbbbb", start: start, end: start + 45*time.Second, cores: 0.1, mib: 10}}})
	}
	w := Workload{Kind: "CronJob", Name: "report", Pods: metrics.PodsByJob}
	for name, sel := range map[string]bool{"owners": true, "names": false} {
		got, err := s.client(Config{}).newRunSelector("apps", w, 2*h)
		require.NoError(t, err)
		got.ownerJoin = sel
		result := s.eval(got.podSecondsQuery(), []time.Duration{s.now})
		require.Len(t, result[0], 1, name)
		seconds, err := strconv.ParseFloat(result[0][0].value, 64)
		require.NoError(t, err)
		assert.InEpsilon(t, 120*45, seconds, 0.05, name)
	}
}

// Without kube-state-metrics only the names of the pods tell the runs apart.
func TestRuns_PodNames(t *testing.T) {
	s := newSimulation(t)
	s.usage(simulatedPod{name: "report-28000001-ccccc", start: 3 * h, end: 3*h + 2*m, cores: 0.5, mib: 100})
	s.usage(simulatedPod{name: "report-28000001-0-bbbbb", start: 3 * h, end: 3*h + 2*m, cores: 0.6, mib: 90})
	s.usage(simulatedPod{name: "report-28000002-ccccc", start: 4 * h, end: 4*h + 16*time.Second, cores: 0.5, mib: 50})
	s.usage(simulatedPod{name: "report-daily-28000002-ccccc", start: 4 * h, end: 5 * h, cores: 9, mib: 999})
	s.usage(simulatedPod{name: "queue-bcdfg-ccccc", start: 4 * h, end: 4*h + 2*m, cores: 1, mib: 10})
	s.usage(simulatedPod{name: "queue-bcdfh-ccccc", start: 5 * h, end: 5*h + 2*m, cores: 2, mib: 20})
	c := s.client(Config{})

	got, err := c.GetRuns(t.Context(), "apps", Workload{Kind: "CronJob", Name: "report", Pods: metrics.PodsByJob}, 24*h, 10)
	require.NoError(t, err)
	assert.True(t, got.PodNamesOnly)
	assert.Equal(t, []string{"report-28000002 Unknown 1 0.5 50", "report-28000001 Unknown 2 0.6 100"}, describe(got.Runs))
	assert.Equal(t, time.Unix(0, 0).UTC().Add(4*h), got.Runs[0].Start)
	assert.InDelta(t, 100, *got.Highest["app"].Memory, 0)
	require.NotNil(t, got.PodSecondsPerDay)
	assert.InDelta(t, 4*60+16, *got.PodSecondsPerDay, 180)

	got, err = c.GetRuns(t.Context(), "apps", Workload{Kind: "ScaledJob", Name: "queue", Pods: metrics.PodsByJob}, 24*h, 1)
	require.NoError(t, err)
	assert.Equal(t, []string{"queue-bcdfh Unknown 1 2 20"}, describe(got.Runs))
	assert.Equal(t, time.Unix(0, 0).UTC().Add(5*h), got.Runs[0].Start)

	queries := s.queries
	got, err = s.client(Config{OwnerJoinOnly: true}).GetRuns(t.Context(), "apps", Workload{Kind: "ScaledJob", Name: "queue", Pods: metrics.PodsByJob}, 24*h, 1)
	require.NoError(t, err)
	assert.Empty(t, got.Runs, "names are not enough where only owners count")
	assert.Equal(t, queries+1, s.queries)
}

// A Job that is created again under the same name has several runs.
func TestRuns_Job(t *testing.T) {
	s := newSimulation(t)
	run := func(created, deleted time.Duration, condition, pod string, cores, mib float64) {
		s.job(simulatedJob{"migrate", "", "", created, deleted, condition, created + 3*m,
			[]simulatedPod{{name: "migrate-" + pod, start: created + time.Second, end: created + 2*m, cores: cores, mib: mib}}})
	}
	run(3*h, 5*h, "failed", "aaaaa", 1, 10)
	run(6*h, 8*h, "complete", "bbbbb", 2, 20)
	c := s.client(Config{})
	w := Workload{Kind: "Job", Name: "migrate", Pods: metrics.PodsByItself}
	got, err := c.GetRuns(t.Context(), "apps", w, 24*h, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{"migrate Unknown 1 2 20", "migrate Unknown 1 1 10"}, describe(got.Runs), "after its TTL, only the times tell the two apart")

	run(20*h, 99*h, "complete", "ccccc", 3, 30)
	got, err = c.GetRuns(t.Context(), "apps", w, 24*h, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{"migrate Succeeded 1 3 30", "migrate Unknown 1 2 20", "migrate Unknown 1 1 10"}, describe(got.Runs))
	got, err = c.GetRuns(t.Context(), "apps", w, 24*h, 1)
	require.NoError(t, err)
	assert.Equal(t, []string{"migrate Succeeded 1 3 30"}, describe(got.Runs))
	assert.InDelta(t, 30, *got.Highest["app"].Memory, 0)
}

// Kubernetes takes over only the first 58 characters of a name.
func TestRuns_LongNames(t *testing.T) {
	s := newSimulation(t)
	name := strings.Repeat("a", 60)
	generated := name[:58] + "bcdfg"
	s.job(simulatedJob{generated, "ScaledJob", name, 3 * h, 9 * h, "complete", 4 * h,
		[]simulatedPod{{name: generated[:58] + "hjklm", start: 3 * h, end: 3*h + 2*m, cores: 1, mib: 10}}})
	got, err := s.client(Config{}).GetRuns(t.Context(), "apps", Workload{Kind: "ScaledJob", Name: name, Pods: metrics.PodsByJob}, 24*h, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{generated + " Succeeded 1 1 10"}, describe(got.Runs))
}

// It isn't known how many of several restarts were because of memory when there
// was another reason too.
func TestRunSignals_Restarts(t *testing.T) {
	for name, tt := range map[string]struct {
		pod     simulatedPod
		kills   int32
		atLeast bool
	}{
		"kills":              {simulatedPod{restarts: 3, reasons: []string{"OOMKilled"}}, 3, false},
		"errors":             {simulatedPod{restarts: 3, reasons: []string{"Error"}}, 0, false},
		"kills, then errors": {simulatedPod{restarts: 5, reasons: []string{"OOMKilled", "Error"}}, 1, true},
		"kills, then errors, and killed at the end": {simulatedPod{restarts: 5, reasons: []string{"OOMKilled", "Error"}, oomKilled: true}, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSimulation(t)
			p := tt.pod
			p.name, p.start, p.end, p.cores, p.mib = "report-28000001-aaaaa", 20*h, 20*h+10*m, 1, 100
			s.job(simulatedJob{"report-28000001", "CronJob", "report", 20 * h, 99 * h, "complete", 20*h + 10*m, []simulatedPod{p}})
			got, err := s.client(Config{}).GetRunSignals(t.Context(), "apps", Workload{Kind: "CronJob", Name: "report", Pods: metrics.PodsByJob}, 24*h)
			require.NoError(t, err)
			require.NotNil(t, got["app"].OOMKills)
			assert.Equal(t, tt.kills, *got["app"].OOMKills)
			assert.Equal(t, tt.atLeast, got["app"].OOMKillsAtLeast)
			assert.EqualValues(t, p.restarts, *got["app"].Restarts)
		})
	}
}
