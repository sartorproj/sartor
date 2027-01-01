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
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/sartorproj/sartor/internal/metrics"
)

var fleetStart = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func fleetQuery(workloads ...metrics.WorkloadRef) metrics.FleetQuery {
	return metrics.FleetQuery{
		Workloads: workloads, Start: fleetStart, End: fleetStart.Add(2 * time.Hour), Step: time.Hour, CountWithoutLimit: true,
	}
}

func fleetRef(cluster, namespace, kind, name string, containers ...string) metrics.WorkloadRef {
	return metrics.WorkloadRef{
		Namespace: namespace, Workload: Workload{Kind: kind, Name: name, Cluster: cluster}, Containers: containers,
	}
}

// fleetBackend answers range queries with answer(query) by offset in hours
// from fleetStart, one series per map, and records the queries.
func fleetBackend(t *testing.T, cfg Config, answer func(query string) ([]map[int]string, error)) (*Client, *[]string) {
	t.Helper()
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.FormValue("query")
		queries = append(queries, fmt.Sprintf("range %.0fs step %ss: %s", formFloat(t, r, "end")-formFloat(t, r, "start"), r.Form.Get("step"), query))
		w.Header().Set("Content-Type", "application/json")
		series, err := answer(query)
		if err != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "error", "errorType": "execution", "error": err.Error()})
			return
		}
		result := []any{}
		for i, points := range series {
			values := []any{}
			for hour := 0; hour <= 2; hour++ {
				if v, ok := points[hour]; ok {
					values = append(values, []any{fleetStart.Add(time.Duration(hour) * time.Hour).Unix(), v})
				}
			}
			result = append(result, map[string]any{"metric": map[string]string{"cluster": fmt.Sprint(i)}, "values": values})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success", "data": map[string]any{"resultType": "matrix", "result": result},
		})
	}))
	t.Cleanup(server.Close)
	cfg.URL = server.URL
	c, err := NewClient(cfg)
	require.NoError(t, err)
	return c, &queries
}

func noFleetData(string) ([]map[int]string, error) { return nil, nil }

func TestGetFleetSeries_GoldenQueries(t *testing.T) {
	var got strings.Builder
	for _, s := range []struct {
		name  string
		label string
		query metrics.FleetQuery
	}{
		{"all workloads", "", fleetQuery()},
		{"all workloads, cluster label, filtered", "cluster", func() metrics.FleetQuery {
			q := fleetQuery()
			q.Clusters, q.Namespaces = []string{"west", "east.1"}, []string{"apps"}
			return q
		}()},
		{"workloads", "", fleetQuery(
			fleetRef("", "apps", KindDeployment, "example-api", "app"),
			fleetRef("", "apps", KindDeployment, "example-web", "app"),
			fleetRef("", "apps", KindStatefulSet, "example-db", "exporter", "db"),
			fleetRef("", "tools", KindDaemonSet, "example-agent"),
		)},
		{"workloads, cluster label", "cluster", fleetQuery(
			fleetRef("east", "apps", KindDeployment, "example-api", "app"),
			fleetRef("west", "apps", KindDeployment, "example-api", "app"),
		)},
	} {
		c, queries := fleetBackend(t, Config{ClusterLabel: s.label}, noFleetData)
		_, err := c.GetFleetSeries(context.Background(), s.query)
		require.NoError(t, err)
		fmt.Fprintf(&got, "# %s\n%s\n", s.name, strings.Join(*queries, "\n"))
		for _, q := range *queries {
			_, expr, _ := strings.Cut(q, ": ")
			_, err := metricsql.Parse(expr)
			assert.NoError(t, err, "VictoriaMetrics parses %s", expr)
		}
	}

	path := filepath.Join("testdata", "fleet_queries.golden")
	if *updateGolden {
		require.NoError(t, os.WriteFile(path, []byte(got.String()), 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(want), got.String())
}

func TestGetFleetSeries_RequestedOnly(t *testing.T) {
	c, queries := fleetBackend(t, Config{}, func(string) ([]map[int]string, error) { return []map[int]string{{0: "1"}}, nil })
	q := fleetQuery()
	q.RequestedOnly = true
	got, err := c.GetFleetSeries(context.Background(), q)
	require.NoError(t, err)
	require.Len(t, *queries, 2)
	for _, query := range *queries {
		assert.Contains(t, query, "kube_pod_container_resource_requests")
	}
	assert.NotNil(t, got.CPU.Requested[0])
	assert.NotNil(t, got.Memory.Requested[0])
	assert.Nil(t, got.CPU.ContainersWithoutLimit)
}

func TestGetFleetSeries_Values(t *testing.T) {
	c, _ := fleetBackend(t, Config{ClusterLabel: "cluster"}, func(query string) ([]map[int]string, error) {
		switch {
		case strings.Contains(query, "kube_pod_container_info"):
			return []map[int]string{{2: "3"}, {2: "4"}}, nil
		case strings.Contains(query, "_requests") && strings.Contains(query, `"cpu"`):
			return []map[int]string{{0: "1", 2: "2.5"}, {2: "10"}}, nil
		case strings.Contains(query, "container_cpu_usage"):
			return []map[int]string{{0: "NaN", 1: "-1", 2: "0"}}, nil
		case strings.Contains(query, "container_memory"):
			return nil, fmt.Errorf("query processing would load too many samples into memory in query execution")
		}
		return nil, nil
	})
	got, err := c.GetFleetSeries(context.Background(), fleetQuery())
	require.NoError(t, err)

	value := func(v float64) *float64 { return &v }
	first := fleetStart.Unix()
	assert.Equal(t, []int64{first, first + 3600, first + 7200}, got.Timestamps)
	assert.Equal(t, []*float64{value(1), nil, value(12.5)}, got.CPU.Requested, "clusters add up, a step without data stays nil")
	assert.Equal(t, []*float64{nil, nil, value(0)}, got.CPU.Usage)
	assert.Equal(t, []*float64{nil, nil, nil}, got.CPU.Limits)
	assert.Equal(t, int32(7), *got.CPU.ContainersWithoutLimit)
	assert.Equal(t, []*float64{nil, nil, nil}, got.Memory.Usage)
	require.Len(t, got.Errors, 1, "one series over the limit does not fail the others")
	assert.Equal(t, ResourceTypeMemory, got.Errors[0].Resource)
	assert.Equal(t, metrics.FleetUsage, got.Errors[0].Series)
	assert.ErrorContains(t, got.Errors[0], "needs more memory than the metrics backend allows")
}

// A large fleet is split into queries that stay below VictoriaMetrics' query
// length limit and together select every workload once.
func TestGetFleetSeries_Chunks(t *testing.T) {
	const workloads = 1500
	refs := make([]metrics.WorkloadRef, 0, workloads)
	for i := range workloads {
		refs = append(refs, fleetRef("example", fmt.Sprintf("team-%d", i%40), KindDeployment, fmt.Sprintf("example-service-%d", i), "app"))
	}
	refs = append(refs, refs[0]) // a second Tailoring for the same workload
	failed := false
	c, queries := fleetBackend(t, Config{ClusterLabel: "cluster"}, func(query string) ([]map[int]string, error) {
		if strings.Contains(query, "container_memory") && strings.Contains(query, "example-service-7|") {
			failed = true
			return nil, fmt.Errorf("too many samples")
		}
		return []map[int]string{{0: "1"}}, nil
	})
	got, err := c.GetFleetSeries(context.Background(), fleetQuery(refs...))
	require.NoError(t, err)

	names := regexp.MustCompile(`example-service-\d+`)
	seen := map[string]int{}
	chunks := 0
	for _, q := range *queries {
		assert.Less(t, len(q), 16<<10)
		if strings.Contains(q, "container_cpu_usage") {
			chunks++
			for _, name := range names.FindAllString(q, -1) {
				seen[name]++
			}
		}
	}
	assert.Len(t, seen, workloads)
	for name, n := range seen {
		assert.Equal(t, 1, n, name)
	}
	assert.Greater(t, chunks, 1)
	assert.InDelta(t, float64(chunks), *got.CPU.Usage[0], 0)
	assert.True(t, failed)
	assert.Nil(t, got.Memory.Usage[0], "the total is unknown when one part of it fails")
	assert.Len(t, got.Errors, 1)
}

func TestGetFleetSeries_Selection(t *testing.T) {
	east, west := fleetRef("east", "apps", KindDeployment, "example-api"), fleetRef("west", "tools", KindDeployment, "example-web")
	run := func(label string, change func(*metrics.FleetQuery)) (string, error) {
		q := fleetQuery(east, west)
		change(&q)
		c, queries := fleetBackend(t, Config{ClusterLabel: label}, noFleetData)
		_, err := c.GetFleetSeries(context.Background(), q)
		return strings.Join(*queries, "\n"), err
	}

	got, err := run("cluster", func(q *metrics.FleetQuery) { q.Clusters = []string{"east"} })
	require.NoError(t, err)
	assert.Contains(t, got, "example-api")
	assert.NotContains(t, got, "example-web")
	got, err = run("cluster", func(q *metrics.FleetQuery) { q.Namespaces = []string{"tools"} })
	require.NoError(t, err)
	assert.NotContains(t, got, "example-api")
	assert.Contains(t, got, "example-web")
	got, err = run("", func(q *metrics.FleetQuery) { q.Workloads = []metrics.WorkloadRef{} })
	require.NoError(t, err)
	assert.Empty(t, got, "no workloads is not every workload")

	for name, tt := range map[string]struct {
		label  string
		change func(*metrics.FleetQuery)
	}{
		"clusters without a label":         {"", func(q *metrics.FleetQuery) { q.Workloads, q.Clusters = nil, []string{"east"} }},
		"workload cluster without a label": {"", func(*metrics.FleetQuery) {}},
		"workload without a cluster":       {"cluster", func(q *metrics.FleetQuery) { q.Workloads[0].Cluster = "" }},
		"invalid label":                    {"k8s.cluster", func(*metrics.FleetQuery) {}},
		"unsupported kind":                 {"cluster", func(q *metrics.FleetQuery) { q.Workloads[0].Kind = "Job" }},
		"invalid namespace":                {"cluster", func(q *metrics.FleetQuery) { q.Namespaces = []string{`a"b`} }},
		"invalid workload":                 {"cluster", func(q *metrics.FleetQuery) { q.Workloads[0].Name = `a"b` }},
		"invalid container":                {"cluster", func(q *metrics.FleetQuery) { q.Workloads[0].Containers = []string{`a"b`} }},
		"unaligned start":                  {"cluster", func(q *metrics.FleetQuery) { q.Start = q.Start.Add(time.Minute) }},
		"end before start":                 {"cluster", func(q *metrics.FleetQuery) { q.End = q.Start.Add(-time.Hour) }},
		"no step":                          {"cluster", func(q *metrics.FleetQuery) { q.Step = 0 }},
		"too many points":                  {"cluster", func(q *metrics.FleetQuery) { q.End = q.Start.Add(5000 * time.Hour) }},
	} {
		got, err := run(tt.label, tt.change)
		assert.Error(t, err, name)
		assert.Empty(t, got, name)
	}
}

// TestFleetQueries_Promtool evaluates the queries with Prometheus itself. It
// needs promtool in PATH; the module does not depend on Prometheus, which
// would bring in the SDKs of every cloud it can discover targets in.
func TestFleetQueries_Promtool(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		t.Skip("promtool is not in PATH")
	}

	type series struct {
		Series string `json:"series"`
		Values string `json:"values"`
	}
	type sampleValue struct {
		Labels string  `json:"labels"`
		Value  float64 `json:"value"`
	}
	type exprTest struct {
		Expr     string        `json:"expr"`
		EvalTime string        `json:"eval_time"`
		Samples  []sampleValue `json:"exp_samples"`
	}

	var input []series
	add := func(values, format string, args ...any) {
		input = append(input, series{Series: fmt.Sprintf(format, args...), Values: values})
	}
	const pod4 = "example-api-7d9f8b6c5d-xk2p"
	for _, cluster := range []string{"east", "west"} {
		// Two replicas of kube-state-metrics report every pod.
		for _, ksm := range []string{"ksm-0", "ksm-1"} {
			pod := func(name, phase, container, cpu, memLimit string) {
				labels := fmt.Sprintf(`cluster="%s",namespace="apps",pod="%s",container="%s",instance="%s"`, cluster, name, container, ksm)
				add(cpu, `kube_pod_container_resource_requests{%s,resource="cpu"}`, labels)
				add("1x240", `kube_pod_container_info{%s}`, labels)
				if memLimit != "" {
					add(memLimit, `kube_pod_container_resource_limits{%s,resource="memory"}`, labels)
				}
				for _, p := range []string{"Pending", "Running", "Succeeded"} {
					v := "0x240"
					if p == phase {
						v = "1x240"
					}
					add(v, `kube_pod_status_phase{cluster="%s",namespace="apps",pod="%s",phase="%s",instance="%s"}`, cluster, name, p, ksm)
				}
			}
			if cluster == "west" {
				// Named like one in the other cluster.
				pod(pod4+"0", "Running", "app", "100x240", "")
				continue
			}
			for i := range 4 {
				// 2 cores for the first hour, then 0.5.
				pod(fmt.Sprintf("%s%d", pod4, []int{2, 4, 5, 6}[i]), "Running", "app", "2x59 0.5x180", "1000x240")
			}
			pod("example-api-7d9f8b6c5d-xk2p2", "Running", "sidecar", "1x240", "")
			pod("example-db-0", "Pending", "db", "2x240", "3000x240")
			pod("example-job-28999-abcde", "Succeeded", "job", "29x240", "")
		}
	}
	const usage = `cluster="east",namespace="apps",container="app",pod="example-api-7d9f8b6c5d-xk2p`
	for _, prom := range []string{"a", "b"} {
		add("0+30x240", `container_cpu_usage_seconds_total{%s2",prometheus="%s"}`, usage, prom)
		add("1000x240", `container_memory_working_set_bytes{%s2",prometheus="%s"}`, usage, prom)
		// Only there for the last quarter of the second hour.
		add("_x105 0+60x14 stale", `container_cpu_usage_seconds_total{%s4",prometheus="%s"}`, usage, prom)
		add("_x105 4000x14 stale", `container_memory_working_set_bytes{%s4",prometheus="%s"}`, usage, prom)
	}
	add("0+600x240", `container_cpu_usage_seconds_total{cluster="east",namespace="apps",container="",pod="example-api-7d9f8b6c5d-xk2p2"}`)
	add("9000x240", `container_memory_working_set_bytes{cluster="east",namespace="apps",container="POD",pod="example-api-7d9f8b6c5d-xk2p2"}`)

	scope := func(q metrics.FleetQuery) fleetScope {
		scopes, err := fleetScopes(q, "cluster")
		require.NoError(t, err)
		require.Len(t, scopes, 1)
		return scopes[0]
	}
	all := scope(metrics.FleetQuery{Clusters: []string{"east"}})
	both := scope(metrics.FleetQuery{})
	managed := scope(metrics.FleetQuery{Workloads: []metrics.WorkloadRef{
		fleetRef("east", "apps", KindDeployment, "example-api", "app"),
		fleetRef("east", "apps", KindStatefulSet, "example-db"),
	}})
	const requests, limits = "kube_pod_container_resource_requests", "kube_pod_container_resource_limits"
	east := func(v float64) []sampleValue { return []sampleValue{{`{cluster="east"}`, v}} }

	tests := []exprTest{
		// 4 x 2 + sidecar 1 + db 2; the finished Job and the second
		// kube-state-metrics do not count.
		{all.requestsQuery(requests, ResourceTypeCPU), "30m", east(11)},
		{all.requestsQuery(requests, ResourceTypeCPU), "90m", east(5)},
		{managed.requestsQuery(requests, ResourceTypeCPU), "30m", east(10)},
		{managed.requestsQuery(requests, ResourceTypeCPU), "90m", east(4)},
		{both.requestsQuery(requests, ResourceTypeCPU), "30m", []sampleValue{{`{cluster="east"}`, 11}, {`{cluster="west"}`, 100}}},
		{all.requestsQuery(limits, ResourceTypeMemory), "30m", east(7000)},
		{all.requestsQuery(limits, ResourceTypeCPU), "30m", nil},
		{all.withoutLimitQuery(ResourceTypeMemory), "30m", east(1)},
		{managed.withoutLimitQuery(ResourceTypeMemory), "30m", east(0)},
		{managed.withoutLimitQuery(ResourceTypeCPU), "30m", east(5)},
		{all.usageQuery(ResourceTypeCPU, time.Hour), "60m", east(0.5)},
		{all.usageQuery(ResourceTypeMemory, time.Hour), "60m", east(1000)},
		// 4000 bytes for a quarter of the hour are 1000 on average.
		{all.usageQuery(ResourceTypeMemory, time.Hour), "120m", east(2000)},
		{managed.usageQuery(ResourceTypeMemory, time.Hour), "120m", east(2000)},
	}
	file, err := yaml.Marshal(map[string]any{
		"evaluation_interval": "1m",
		"tests":               []any{map[string]any{"interval": "1m", "input_series": input, "promql_expr_test": tests}},
	})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "fleet.test.yml")
	require.NoError(t, os.WriteFile(path, file, 0o600))
	out, err := exec.CommandContext(t.Context(), promtool, "test", "rules", path).CombinedOutput()
	require.NoError(t, err, string(out))
}

func TestPodNamesRegex(t *testing.T) {
	names := []string{"example.api", "example-web", "web"}
	pods := []string{
		"example.api-7d9f8b6c5d-xk2p4", "example-api-7d9f8b6c5d-xk2p4", "example-web-7d9f8b6c5d-xk2p4", "web-7d9f8b6c5d-xk2p4",
		"web-0", "web-10000", "example-web-12", "web-xk2p4", "other-web-xk2p4", "web", "example-webx-7d9f8b6c5d-xk2p4",
	}
	for _, kind := range []string{KindDeployment, KindStatefulSet, KindDaemonSet} {
		all, err := metrics.PodNamesRegex(kind, "", names)
		require.NoError(t, err)
		for _, pod := range pods {
			want := false
			for _, name := range names {
				one, err := PodNameRegex(Workload{Kind: kind, Name: name})
				require.NoError(t, err)
				want = want || regexp.MustCompile(one).MatchString(pod)
			}
			assert.Equal(t, want, regexp.MustCompile(all).MatchString(pod), "%s %s", kind, pod)
		}
	}
	for _, names := range [][]string{nil, {""}, {"web", ""}} {
		_, err := metrics.PodNamesRegex(KindDeployment, "", names)
		assert.Error(t, err)
	}
	_, err := metrics.PodNamesRegex("Job", "", []string{"a", "b"})
	assert.Error(t, err)
}
