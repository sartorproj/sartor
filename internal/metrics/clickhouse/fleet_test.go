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
	"maps"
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

// fleetBase is the time of the first sample. It is a multiple of every step,
// so that times relative to it are aligned like times since the epoch.
var fleetBase = time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)

const (
	fleetInterval = 35 * time.Second
	fleetSamples  = int(4 * time.Hour / fleetInterval)
)

// fleetPod is a pod sampled every fleetInterval in [from, to). The values are
// functions of the sample's number.
type fleetPod struct {
	cluster, namespace, kind, workload, name string
	from, to                                 int
	stale                                    bool // whether the series end with a stale marker
	phase                                    func(i int) string
	containers                               []fleetContainer
}

type fleetContainer struct {
	name                   string
	cpuRequest, memRequest func(i int) float64
	cpuLimit, memLimit     float64 // 0 for none
	cpuSeconds, bytes      func(i int) float64
}

func constant[T any](v T) func(int) T { return func(int) T { return v } }

// fleetNaming turns a pod into the samples of a preset.
type fleetNaming struct {
	preset, clusterAttribute string
	samples                  func(p fleetPod, i int) []sample
}

var fleetNamings = []fleetNaming{
	{PresetPrometheusNames, "cluster", func(p fleetPod, i int) []sample {
		var out []sample
		labels := attrs{"cluster": p.cluster, "namespace": p.namespace, "pod": p.name}
		add := func(metric string, more attrs, v float64, temporality int) {
			// Every series exists twice, as with two replicas of its source.
			for _, instance := range []string{"a", "b"} {
				out = append(out, sample{metric, attrs{"service.name": "scrape"}, labels.with(more).with(attrs{"instance": instance}), time.Time{}, v, temporality})
			}
		}
		for _, phase := range []string{"Pending", "Running", "Succeeded"} {
			v := 0.0
			if p.phase(i) == phase {
				v = 1
			}
			add("kube_pod_status_phase", attrs{"phase": phase}, v, 0)
		}
		add("container_cpu_usage_seconds_total", attrs{"container": ""}, 100*float64(i), cumulative)
		add("container_memory_working_set_bytes", attrs{"container": "POD"}, 5e6, 0)
		for _, c := range p.containers {
			container := attrs{"container": c.name}
			add("kube_pod_container_info", container, 1, 0)
			for _, r := range []struct {
				metric, resource string
				v                float64
			}{
				{"requests", "cpu", c.cpuRequest(i)}, {"requests", "memory", c.memRequest(i)},
				{"limits", "cpu", c.cpuLimit}, {"limits", "memory", c.memLimit},
				{"requests", "ephemeral_storage", 1e9},
			} {
				if r.v > 0 {
					add("kube_pod_container_resource_"+r.metric, container.with(attrs{"resource": r.resource}), r.v, 0)
				}
			}
			if c.cpuSeconds != nil {
				add("container_cpu_usage_seconds_total", container, c.cpuSeconds(i), cumulative)
				add("container_memory_working_set_bytes", container, c.bytes(i), 0)
			}
		}
		return out
	}},
	{PresetOTel, "k8s.cluster.name", otelFleetSamples},
	{PresetSigNoz, "k8s.cluster.name", otelFleetSamples},
}

func otelFleetSamples(p fleetPod, i int) []sample {
	var out []sample
	pod := attrs{"k8s.cluster.name": p.cluster, "k8s.namespace.name": p.namespace, "k8s.pod.name": p.name}
	// Only some pods have the attributes of the k8sattributes processor.
	if len(p.name)%2 == 0 {
		pod["k8s."+strings.ToLower(p.kind)+".name"] = p.workload
	}
	add := func(metric string, resource attrs, v float64, temporality int) {
		for _, instance := range []string{"a", "b"} {
			out = append(out, sample{metric, resource.with(attrs{"collector": instance}), nil, time.Time{}, v, temporality})
		}
	}
	add("k8s.pod.phase", pod, map[string]float64{"Pending": 1, "Running": 2, "Succeeded": 3}[p.phase(i)], 0)
	for _, c := range p.containers {
		container := pod.with(attrs{"k8s.container.name": c.name})
		add("k8s.container.restarts", container, 0, 0)
		for metric, v := range map[string]float64{
			"cpu_request": c.cpuRequest(i), "memory_request": c.memRequest(i), "cpu_limit": c.cpuLimit, "memory_limit": c.memLimit,
		} {
			if v > 0 {
				add("k8s.container."+metric, container, v, 0)
			}
		}
		if c.cpuSeconds != nil {
			add("container.cpu.time", container, c.cpuSeconds(i), cumulative)
			add("container.memory.working_set", container, c.bytes(i), 0)
		}
	}
	return out
}

// series returns the samples of the pods by series, one per interval; NaN
// for a stale marker.
func (n fleetNaming) series(pods []fleetPod) map[string][]sample {
	out := map[string][]sample{}
	for _, p := range pods {
		var last []sample
		for i := p.from; i < p.to; i++ {
			last = n.samples(p, i)
			for _, s := range last {
				s.at = fleetBase.Add(time.Duration(i) * fleetInterval)
				key := fmt.Sprint(s.metric, s.resource, s.attributes)
				out[key] = append(out[key], s)
			}
		}
		if p.stale && p.to < fleetSamples {
			for _, s := range last {
				s.at, s.value = fleetBase.Add(time.Duration(p.to)*fleetInterval), math.NaN()
				key := fmt.Sprint(s.metric, s.resource, s.attributes)
				out[key] = append(out[key], s)
			}
		}
	}
	return out
}

func fleetClient(t *testing.T, n fleetNaming, pods []fleetPod) *Client {
	t.Helper()
	database := newDatabase(t, schemaOf(n.preset))
	insert(t, database, slices.Concat(slices.Collect(maps.Values(n.series(pods)))...))
	return newTestClient(t, Config{Database: database, Preset: n.preset, ClusterAttribute: n.clusterAttribute})
}

func fleetRef(cluster, namespace, kind, name string, containers ...string) metrics.WorkloadRef {
	return metrics.WorkloadRef{
		Namespace: namespace, Workload: metrics.Workload{Kind: kind, Name: name, Cluster: cluster}, Containers: containers,
	}
}

func fleetHours(from, to int) metrics.FleetQuery {
	return metrics.FleetQuery{
		Start: fleetBase.Add(time.Duration(from) * time.Hour), End: fleetBase.Add(time.Duration(to) * time.Hour),
		Step: time.Hour, CountWithoutLimit: true,
	}
}

func values(series []*float64) []any {
	out := make([]any, len(series))
	for i, v := range series {
		if v != nil {
			out[i] = math.Round(*v*1e6) / 1e6
		}
	}
	return out
}

// inHour is the number of the first sample after that many hours.
func inHour(hours float64) int {
	return int(math.Ceil(hours * float64(time.Hour) / float64(fleetInterval)))
}

func TestGetFleetSeries(t *testing.T) {
	running := constant("Running")
	perSecond := func(cores float64) func(int) float64 {
		return func(i int) float64 { return 500 + cores*float64(i)*fleetInterval.Seconds() }
	}
	pods := []fleetPod{
		{"east", "apps", "Deployment", "example-api", "example-api-7d9f8b6c5d-xk2p4", 0, fleetSamples, false, running, []fleetContainer{
			{"app", func(i int) float64 {
				if i < inHour(1.5) {
					return 2
				}
				return 0.5
			}, constant(1000.0), 0, 2000, perSecond(0.5), constant(800.0)},
			{"sidecar", constant(0.1), constant(100.0), 0.2, 0, perSecond(0.1), constant(50.0)},
		}},
		// Only there from 1:45 to 1:57.
		{"east", "apps", "Deployment", "example-api", "example-api-7d9f8b6c5d-bcdfg", inHour(1.75), inHour(1.95), true, running, []fleetContainer{
			{"app", constant(2.0), constant(1000.0), 0, 2000, perSecond(1), constant(4000.0)},
		}},
		{"east", "apps", "StatefulSet", "example-db", "example-db-0", 0, fleetSamples, false, constant("Pending"), []fleetContainer{
			{"db", constant(3.0), constant(5000.0), 4, 6000, nil, nil},
		}},
		{"east", "tools", "DaemonSet", "example-job", "example-job-bcdfg", 0, fleetSamples, false, constant("Succeeded"), []fleetContainer{
			{"job", constant(30.0), constant(9e9), 0, 0, nil, nil},
		}},
		{"west", "apps", "Deployment", "example-api", "example-api-7d9f8b6c5d-xk2p4", 0, fleetSamples, false, running, []fleetContainer{
			{"app", constant(10.0), constant(7000.0), 0, 0, perSecond(4), constant(3000.0)},
		}},
	}
	none := []any{nil, nil, nil}
	for _, n := range fleetNamings {
		t.Run(n.preset, func(t *testing.T) {
			c := fleetClient(t, n, pods)
			get := func(q metrics.FleetQuery) *metrics.FleetSeries {
				t.Helper()
				got, err := c.GetFleetSeries(t.Context(), q)
				require.NoError(t, err)
				require.Empty(t, got.Errors)
				assert.Len(t, got.Timestamps, len(got.CPU.Usage))
				return got
			}

			all := fleetHours(1, 3)
			got := get(all)
			assert.Equal(t, []any{15.1, 13.6, 13.6}, values(got.CPU.Requested), "the finished pod does not count")
			assert.Equal(t, []any{4.2, 4.2, 4.2}, values(got.CPU.Limits))
			assert.EqualValues(t, 2, *got.CPU.ContainersWithoutLimit)
			assert.EqualValues(t, 2, *got.Memory.ContainersWithoutLimit)
			assert.InDelta(t, 4.6, *got.CPU.Usage[0], 0.01)
			assert.InDelta(t, 4.8, *got.CPU.Usage[1], 0.01, "1 core for 12 minutes")

			east := all
			east.Clusters = []string{"east"}
			got = get(east)
			// 4000 bytes at 3 of the 12 points in the hour: 1:45, 1:50 and 1:55.
			assert.Equal(t, []any{850.0, 1850.0, 850.0}, values(got.Memory.Usage))
			assert.Equal(t, []any{8000.0, 8000.0, 8000.0}, values(got.Memory.Limits))

			managed := all
			managed.Workloads = []metrics.WorkloadRef{
				fleetRef("east", "apps", metrics.KindDeployment, "example-api", "app"),
				fleetRef("east", "apps", metrics.KindStatefulSet, "example-db"),
				fleetRef("east", "tools", metrics.KindDeployment, "example-job"), // a DaemonSet
			}
			got = get(managed)
			assert.Equal(t, []any{5.0, 3.5, 3.5}, values(got.CPU.Requested))
			assert.Equal(t, []any{800.0, 1800.0, 800.0}, values(got.Memory.Usage), "no sidecar and no west")
			assert.EqualValues(t, 1, *got.CPU.ContainersWithoutLimit)
			assert.EqualValues(t, 0, *got.Memory.ContainersWithoutLimit)
			managed.Namespaces, managed.CountWithoutLimit = []string{"tools"}, false
			got = get(managed)
			assert.Equal(t, none, values(got.CPU.Requested))
			assert.Nil(t, got.CPU.ContainersWithoutLimit)

			tools := all
			tools.Namespaces = []string{"tools"}
			got = get(tools)
			assert.Equal(t, none, values(got.CPU.Requested))
			assert.EqualValues(t, 0, *got.CPU.ContainersWithoutLimit, "no active container")
			nothing := all
			nothing.Workloads = []metrics.WorkloadRef{}
			got = get(nothing)
			assert.Equal(t, none, values(got.CPU.Requested), "no workloads is not every workload")
			assert.Nil(t, got.CPU.ContainersWithoutLimit)
			later := fleetHours(30, 32)
			got = get(later)
			assert.Equal(t, none, values(got.Memory.Usage))
			assert.Nil(t, got.CPU.ContainersWithoutLimit, "no containers reported")
		})
	}
}

// Without a cluster attribute, every sample has the empty cluster of the
// workloads.
func TestGetFleetSeries_NoClusterAttribute(t *testing.T) {
	n := fleetNamings[1]
	database := newDatabase(t, schemas[0])
	resource := attrs{"k8s.namespace.name": "apps", "k8s.pod.name": "example-api-7d9f8b6c5d-xk2p4", "k8s.container.name": "app"}
	var samples []sample
	for i := range fleetSamples {
		at := fleetBase.Add(time.Duration(i) * fleetInterval)
		samples = append(samples, sample{"container.cpu.usage", resource, nil, at, 0.25, 0})
		if i < inHour(1.5) {
			samples = append(samples, sample{"container.cpu.usage", resource.with(attrs{"k8s.container.name": "sidecar"}), nil, at, 1, 0})
		}
	}
	insert(t, database, samples)
	c := newTestClient(t, Config{Database: database, Preset: n.preset})
	q := fleetHours(1, 3)
	q.Workloads = []metrics.WorkloadRef{fleetRef("", "apps", metrics.KindDeployment, "example-api")}
	got, err := c.GetFleetSeries(t.Context(), q)
	require.NoError(t, err)
	assert.Equal(t, []any{1.25, 0.75, 0.25}, values(got.CPU.Usage), "the usage gauge, for as long as the container ran")
	assert.Nil(t, got.CPU.ContainersWithoutLimit)

	q.Workloads = nil
	q.Clusters = []string{"east"}
	_, err = c.GetFleetSeries(t.Context(), q)
	assert.ErrorContains(t, err, "clusterAttribute")
}

func TestGetFleetSeries_Invalid(t *testing.T) {
	c, err := NewClient(Config{URL: "http://127.0.0.1:1", ClusterAttribute: "k8s.cluster.name"})
	require.NoError(t, err)
	ref := fleetRef("east", "apps", metrics.KindDeployment, "example-api")
	for name, change := range map[string]func(*metrics.FleetQuery){
		"unaligned start":            func(q *metrics.FleetQuery) { q.Start = q.Start.Add(time.Minute) },
		"workload without a cluster": func(q *metrics.FleetQuery) { ref := ref; ref.Cluster = ""; q.Workloads = []metrics.WorkloadRef{ref} },
		"unsupported kind":           func(q *metrics.FleetQuery) { ref := ref; ref.Kind = "Job"; q.Workloads = []metrics.WorkloadRef{ref} },
	} {
		q := fleetHours(1, 2)
		change(&q)
		_, err := c.GetFleetSeries(t.Context(), q)
		assert.Error(t, err, name)
	}

	// A failed query is not an error of the call.
	got, err := c.GetFleetSeries(t.Context(), fleetHours(1, 2))
	require.NoError(t, err)
	assert.Len(t, got.Errors, 8)
	assert.Equal(t, []any{nil, nil}, values(got.CPU.Usage))
	assert.Nil(t, got.CPU.ContainersWithoutLimit)
}

func TestGetFleetSeries_RequestedOnly(t *testing.T) {
	c := fleetClient(t, fleetNamings[0], []fleetPod{{"east", "apps", "Deployment", "example-api", "example-api-5d4f8c7b9-bcdfg", 0, fleetSamples, false, constant("Running"), []fleetContainer{
		{"app", constant(2.0), constant(1000.0), 3, 2000, nil, nil},
	}}})
	q := fleetHours(1, 2)
	want, err := c.GetFleetSeries(t.Context(), q)
	require.NoError(t, err)
	require.Equal(t, []any{2.0, 2.0}, values(want.CPU.Requested))

	q.RequestedOnly = true
	got, err := c.GetFleetSeries(t.Context(), q)
	require.NoError(t, err)
	assert.Equal(t, &metrics.FleetSeries{
		Timestamps: want.Timestamps,
		CPU:        metrics.FleetResource{Requested: want.CPU.Requested},
		Memory:     metrics.FleetResource{Requested: want.Memory.Requested},
	}, got)

	c, err = NewClient(Config{URL: "http://127.0.0.1:1"})
	require.NoError(t, err)
	got, err = c.GetFleetSeries(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, got.Errors, 2)
	for _, e := range got.Errors {
		assert.Equal(t, metrics.FleetRequested, e.Series)
	}
}

// A limit that is removed from a running container no longer counts once its
// series has ended, not lookback later.
func TestGetFleetSeries_LimitRemoved(t *testing.T) {
	pods := []fleetPod{{"east", "apps", "Deployment", "example-api", "example-api-7d9f8b6c5d-xk2p4", 0, fleetSamples, false, constant("Running"), []fleetContainer{
		{"app", constant(2.0), constant(1000.0), 3, 0, nil, nil},
	}}}
	removed := fleetBase.Add(time.Duration(inHour(1)-3) * fleetInterval)
	for _, n := range fleetNamings {
		t.Run(n.preset, func(t *testing.T) {
			var samples []sample
			for _, s := range slices.Concat(slices.Collect(maps.Values(n.series(pods)))...) {
				if strings.Contains(s.metric, "limit") && !s.at.Before(removed) {
					if s.at.After(removed) {
						continue
					}
					s.value = math.NaN()
				}
				samples = append(samples, s)
			}
			database := newDatabase(t, schemaOf(n.preset))
			insert(t, database, samples)
			got, err := newTestClient(t, Config{Database: database, Preset: n.preset, ClusterAttribute: n.clusterAttribute}).GetFleetSeries(t.Context(), fleetHours(1, 1))
			require.NoError(t, err)
			require.Empty(t, got.Errors)
			assert.Equal(t, []any{2.0}, values(got.CPU.Requested))
			assert.Equal(t, []any{nil}, values(got.CPU.Limits))
			assert.Equal(t, int32(1), *got.CPU.ContainersWithoutLimit)
		})
	}
}

// The fleet queries repeat the naming schemes of metrics.PodNameRegex.
func TestFleetPodNames(t *testing.T) {
	sql, err := queryFiles.ReadFile("queries/common/fleetSelected.sql")
	require.NoError(t, err)
	for _, w := range []metrics.Workload{
		{Kind: metrics.KindDeployment}, {Kind: metrics.KindStatefulSet}, {Kind: metrics.KindDaemonSet},
		{Kind: "Rollout", Pods: metrics.PodsByReplicaSet}, {Kind: "Cluster", Pods: metrics.PodsByItself}, {Kind: "Job", Pods: metrics.PodsByItself},
		{Kind: "CronJob", Pods: metrics.PodsByJob}, {Kind: "ScaledJob", Pods: metrics.PodsByJob},
	} {
		w.Name = "example"
		re, err := metrics.PodNameRegex(w)
		require.NoError(t, err)
		// The index of an indexed Job can't be told from a part of the name.
		re = strings.ReplaceAll(strings.Replace(re, "example", "(.+)", 1), "(-[0-9]{1,5})?", "")
		assert.Contains(t, string(sql), fmt.Sprintf("('%s', extract(pod, '%s'))", fleetKind(w), re))
	}
}

// A selection far beyond the length limit of a query parameter, with names that
// need escaping.
func TestGetFleetSeries_ManyWorkloads(t *testing.T) {
	const cluster = "ea'st\\1\t"
	pods := []fleetPod{{cluster, "apps", "Deployment", "example-service-7", "example-service-7-7d9f8b6c5d-xk2p4", 0, fleetSamples, false, constant("Running"), []fleetContainer{
		{"app", constant(2.0), constant(1000.0), 0, 0, nil, nil},
	}}}
	c := fleetClient(t, fleetNamings[0], pods)
	q := fleetHours(1, 1)
	for i := range 20000 {
		q.Workloads = append(q.Workloads, fleetRef(cluster, "apps", metrics.KindDeployment, fmt.Sprintf("example-service-%d", i), "app"))
	}
	got, err := c.GetFleetSeries(t.Context(), q)
	require.NoError(t, err)
	require.Empty(t, got.Errors)
	assert.Equal(t, []any{2.0}, values(got.CPU.Requested))
}

// TestFleetMatchesPromQL evaluates the queries of the Prometheus client with
// promtool and compares them with ClickHouse's totals of the same samples.
func TestFleetMatchesPromQL(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("SARTOR_REQUIRE_PROMTOOL") != "" {
			t.Fatal(err)
		}
		t.Skip("promtool is not in PATH")
	}
	pods := randomFleet()
	all, both, managed := fleetHours(1, 3), fleetHours(1, 3), fleetHours(1, 3)
	all.Clusters = []string{"east"}
	both.Clusters, both.Step = []string{"west"}, 30*time.Minute
	managed.Clusters = []string{"east"}
	managed.Workloads = []metrics.WorkloadRef{
		fleetRef("east", "apps", metrics.KindDeployment, "example-0", "app"),
		fleetRef("east", "apps", metrics.KindStatefulSet, "example-1"),
		fleetRef("east", "tools", metrics.KindDaemonSet, "example-2", "sidecar", "app"),
		fleetRef("west", "tools", metrics.KindDaemonSet, "example-2"),
	}

	type expectation struct {
		Labels string  `json:"labels"`
		Value  float64 `json:"value"`
	}
	type exprTest struct {
		Expr     string        `json:"expr"`
		EvalTime string        `json:"eval_time"`
		Samples  []expectation `json:"exp_samples,omitempty"`
	}
	tests := map[string][]exprTest{}
	for _, n := range fleetNamings {
		c := fleetClient(t, n, pods)
		for _, q := range []metrics.FleetQuery{all, both, managed} {
			got, err := c.GetFleetSeries(t.Context(), q)
			require.NoError(t, err)
			require.Empty(t, got.Errors)
			for name, v := range map[string][]*float64{"requests": got.CPU.Requested, "limits": got.Memory.Limits, "usage": got.Memory.Usage, "cpu": got.CPU.Usage} {
				require.NotContains(t, v, (*float64)(nil), name)
			}

			queries := promQueries(t, q)
			require.Len(t, queries, 8)
			expect := func(query string, at int64, v *float64) {
				test := exprTest{Expr: query, EvalTime: fmt.Sprintf("%ds", at-fleetBase.Unix())}
				if v != nil {
					// Sums of floats depend on their order.
					test.Expr = fmt.Sprintf("abs((%s) - %g) < bool %g", query, *v, 1e-9*(1+*v))
					test.Samples = []expectation{{fmt.Sprintf(`{cluster="%s"}`, q.Clusters[0]), 1}}
				}
				tests[n.preset] = append(tests[n.preset], test)
			}
			for r, resource := range []metrics.FleetResource{got.CPU, got.Memory} {
				for s, series := range [][]*float64{resource.Requested, resource.Limits, resource.Usage} {
					for i, at := range got.Timestamps {
						expect(queries[4*r+s], at, series[i])
					}
				}
				require.NotNil(t, resource.ContainersWithoutLimit)
				count := float64(*resource.ContainersWithoutLimit)
				expect(queries[4*r+3], q.End.Unix(), &count)
			}
		}
	}

	type inputSeries struct {
		Series string `json:"series"`
		Values string `json:"values"`
	}
	series := fleetNamings[0].series(pods)
	input := make([]inputSeries, 0, len(series))
	for _, samples := range series {
		values := slices.Repeat([]string{"_"}, fleetSamples)
		var labels []string
		for k, v := range samples[0].attributes {
			labels = append(labels, k+"="+strconv.Quote(v))
		}
		for _, s := range samples {
			i := int(s.at.Sub(fleetBase) / fleetInterval)
			values[i] = strconv.FormatFloat(s.value, 'g', -1, 64)
			if math.IsNaN(s.value) {
				values[i] = "stale"
			}
		}
		input = append(input, inputSeries{samples[0].metric + "{" + strings.Join(labels, ",") + "}", strings.Join(values, " ")})
	}
	for preset, tests := range tests {
		file, err := yaml.Marshal(map[string]any{
			"evaluation_interval": "1m",
			"tests":               []any{map[string]any{"interval": fleetInterval.String(), "input_series": input, "promql_expr_test": tests}},
		})
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), "fleet.test.yml")
		require.NoError(t, os.WriteFile(path, file, 0o600))
		out, err := exec.CommandContext(t.Context(), promtool, "test", "rules", path).CombinedOutput()
		require.NoError(t, err, "%s: %s", preset, out)
	}
}

// randomFleet returns pods that come and go, restart, finish, change their
// requests and stop being sampled with and without a stale marker.
func randomFleet() []fleetPod {
	r := rand.New(rand.NewPCG(1, 2))
	const chars = "bcdfghjklmnpqrstvwxz2456789"
	suffix := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = chars[r.IntN(len(chars))]
		}
		return string(b)
	}
	quantity := func(max float64) float64 {
		if r.IntN(3) == 0 {
			return 0
		}
		return math.Round(r.Float64()*max*100) / 100
	}
	container := func(name string) fleetContainer {
		// The counter restarts from zero every restart samples.
		restart, cores := 50+r.IntN(1000), quantity(3)
		request, later, changes := 0.1+quantity(4), 0.1+quantity(4), r.IntN(fleetSamples)
		noise := make([]float64, fleetSamples)
		for i := range noise {
			noise[i] = r.Float64()
		}
		return fleetContainer{
			name: name, memRequest: constant(math.Round(1e6 * (1 + quantity(500)))), cpuLimit: quantity(8), memLimit: 1e6 * quantity(900),
			cpuRequest: func(i int) float64 {
				if i < changes {
					return request
				}
				return later
			},
			cpuSeconds: func(i int) float64 {
				return (float64(i%restart) + noise[i]/2) * cores * fleetInterval.Seconds()
			},
			bytes: func(i int) float64 { return math.Round(1e6 * (1 + 400*noise[i])) },
		}
	}
	out := make([]fleetPod, 0, 60)
	for i := range 60 {
		workload := i % 5
		p := fleetPod{
			cluster: []string{"east", "west"}[r.IntN(2)], namespace: []string{"apps", "tools"}[workload/2%2],
			kind:     []string{metrics.KindDeployment, metrics.KindStatefulSet, metrics.KindDaemonSet}[workload%3],
			workload: fmt.Sprintf("example-%d", workload), to: fleetSamples, stale: r.IntN(2) == 0,
		}
		switch p.kind {
		case metrics.KindDeployment:
			p.name = p.workload + "-" + suffix(9) + "-" + suffix(5)
		case metrics.KindStatefulSet:
			p.name = fmt.Sprintf("%s-%d", p.workload, i)
		default:
			p.name = p.workload + "-" + suffix(5)
		}
		if r.IntN(2) == 0 {
			p.from = r.IntN(fleetSamples - 1)
			p.to = p.from + 1 + r.IntN(fleetSamples-p.from)
		}
		runs, finishes := p.from+r.IntN(20), p.from+r.IntN(2*fleetSamples)
		p.phase = func(i int) string {
			switch {
			case i < runs:
				return "Pending"
			case i < finishes:
				return "Running"
			}
			return "Succeeded"
		}
		for _, name := range []string{"app", "sidecar", "proxy"}[:1+r.IntN(3)] {
			p.containers = append(p.containers, container(name))
		}
		out = append(out, p)
	}
	return out
}

// promQueries returns the queries the Prometheus client runs for q: requests,
// limits, usage and containers without limit, for CPU and then memory.
func promQueries(t *testing.T, q metrics.FleetQuery) []string {
	t.Helper()
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.FormValue("query"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": []any{}}})
	}))
	defer server.Close()
	c, err := prometheus.NewClient(prometheus.Config{URL: server.URL, ClusterLabel: "cluster"})
	require.NoError(t, err)
	_, err = c.GetFleetSeries(t.Context(), q)
	require.NoError(t, err)
	return queries
}
