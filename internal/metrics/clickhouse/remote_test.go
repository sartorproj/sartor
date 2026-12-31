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
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/metrics"
)

// overLink runs queries like an agent, with everything that is sent in between.
type overLink struct{ executor *Executor }

func (l overLink) RunQuery(ctx context.Context, q Query) (int, []byte, error) {
	m, err := q.Proto()
	if err != nil {
		return 0, nil, err
	}
	data, err := proto.Marshal(m)
	if err != nil {
		return 0, nil, err
	}
	received := &agentv1.ClickHouseQuery{}
	if err := proto.Unmarshal(data, received); err != nil {
		return 0, nil, err
	}
	if q, err = QueryOf(received); err != nil {
		return 0, nil, err
	}
	status, body, err := l.executor.Run(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = body.Close() }()
	out, err := io.ReadAll(body)
	return status, out, err
}

// bothWays runs queries of the tests directly and like an agent, which must give the same
// rows.
type bothWays struct {
	t      testing.TB
	direct *Client
	cfg    Config
}

// comparedOften is how often a query with the same settings is compared. Twice the load of
// all tests is too much for those of other packages that run at the same time.
const comparedOften = 3

var compared = struct {
	sync.Mutex
	times map[string]int
}{times: map[string]int{}}

// enough tells whether q was compared before. Own queries of a test always are.
func (b bothWays) enough(q Query) bool {
	if b.cfg.Queries != nil || b.cfg.Username != "" {
		return false
	}
	key := fmt.Sprint(b.cfg.Preset, " ", b.cfg.ClusterAttribute != "", " ", q.Name, " ", len(q.Tables))
	compared.Lock()
	defer compared.Unlock()
	compared.times[key]++
	return compared.times[key] > comparedOften
}

func (b bothWays) RunQuery(ctx context.Context, q Query) (int, []byte, error) {
	want, err := b.direct.local(ctx, q.Name, q.Parameters, q.Tables)
	if q.Name == queryList {
		list, _ := json.Marshal(remoteVersions())
		return http.StatusOK, list, nil
	}
	if b.enough(q) {
		return http.StatusOK, want, err
	}
	cluster := ""
	if b.cfg.ClusterAttribute != "" {
		cluster = q.Parameters["cluster"]
		if many := strings.Split(strings.Trim(q.Parameters["clusters"], "[]"), ","); cluster == "" && len(many) == 1 {
			cluster = strings.Trim(many[0], "'")
		}
		cluster = strings.NewReplacer(`\\`, `\`, `\'`, `'`, `\n`, "\n", `\t`, "\t").Replace(cluster)
		if cluster == "" || q.Name == queryGPUClusters || q.Name == queryGPUUnlabelled {
			return http.StatusOK, want, err
		}
	}
	executor, e := NewExecutor(b.cfg, cluster)
	require.NoError(b.t, e)
	// The server doesn't know the attribute.
	anonymous := maps.Clone(q.Parameters)
	anonymous["cluster"], anonymous["clusterAttribute"], anonymous["clusters"] = "", "", "[]"
	q.Parameters = anonymous
	q.Tables = slices.Clone(q.Tables)
	for i := range q.Tables {
		q.Tables[i].Rows = regexp.MustCompile(`(?m)^[^\t]+`).ReplaceAll(q.Tables[i].Rows, nil)
	}
	status, got, e := overLink{executor}.RunQuery(ctx, q)
	if ctx.Err() == nil {
		require.NoError(b.t, e)
		if err != nil {
			assert.Equal(b.t, withoutID(err.Error()), withoutID(failed(status, string(got)).Error()), q.Name)
		} else {
			require.Equal(b.t, http.StatusOK, status, "%s: %s", q.Name, got)
			assert.Equal(b.t, rowsOf(b.t, want), rowsOf(b.t, got), q.Name)
		}
	}
	return http.StatusOK, want, err
}

// withoutID leaves out what is different for each query.
func withoutID(message string) string {
	return regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f-]{27}|[0-9.]+ (?:ms|seconds|MiB|GiB)|: While executing \w+`).ReplaceAllString(message, "")
}

// rowsOf returns the rows in a fixed order. The sum of numbers depends slightly on the
// order in which ClickHouse adds them.
func rowsOf(t testing.TB, data []byte) []string {
	t.Helper()
	var out []string
	for line := range strings.Lines(string(data)) {
		var row map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		for k, v := range row {
			if f, ok := v.(float64); ok {
				row[k] = fmt.Sprintf("%.9g", f)
			}
		}
		text, err := json.Marshal(row)
		require.NoError(t, err)
		out = append(out, string(text))
	}
	slices.Sort(out)
	return out
}

func runRemote(t *testing.T, e *Executor, q Query) (int, string) {
	t.Helper()
	q.Version = cmp.Or(q.Version, queryVersion(q.Name))
	status, body, err := overLink{e}.RunQuery(t.Context(), q)
	require.NoError(t, err)
	return status, string(body)
}

// TestExecutor_OnlyItsCluster has a server that asks for the data of another cluster.
func TestExecutor_OnlyItsCluster(t *testing.T) {
	for _, n := range fleetNamings {
		t.Run(n.preset, func(t *testing.T) {
			database := newDatabase(t, schemaOf(n.preset))
			pods := make([]fleetPod, 0, 2)
			for i, cluster := range []string{"east", "west"} {
				pods = append(pods, fleetPod{
					cluster: cluster, namespace: "apps", kind: "Deployment", workload: "api", name: "api-5d4f8c7b9-bcdfg", to: fleetSamples, phase: constant("Running"),
					containers: []fleetContainer{{
						name: "app", cpuRequest: constant(float64(i + 1)), memRequest: constant(1e8 * float64(i+1)),
						cpuSeconds: func(at int) float64 { return float64(at * (i + 1)) }, bytes: constant(1e7 * float64(i+1)),
					}},
				})
			}
			series := n.series(pods)
			for _, samples := range series {
				insert(t, database, samples)
			}
			east, err := NewExecutor(Config{URL: serverURL(t), Preset: n.preset, Database: database, ClusterAttribute: n.clusterAttribute}, "east")
			require.NoError(t, err)

			c := NewRemoteClient(overLink{east})
			c.now = func() time.Time { return fleetBase.Add(3 * time.Hour) }
			require.NoError(t, c.CheckConnection(t.Context()))
			all, err := c.GetFleetSeries(t.Context(), fleetHours(1, 3))
			require.NoError(t, err)
			require.Empty(t, all.Errors)
			assert.InDelta(t, 1, *all.CPU.Requested[1], 1e-9)
			q := fleetHours(1, 3)
			q.Workloads = []metrics.WorkloadRef{fleetRef("", "apps", "Deployment", "api")}
			one, err := c.GetFleetSeries(t.Context(), q)
			require.NoError(t, err)
			assert.Equal(t, all.CPU.Requested, one.CPU.Requested)
			usage, err := c.GetContainerMetrics(t.Context(), "apps", metrics.Workload{Kind: "Deployment", Name: "api"}, time.Hour)
			require.NoError(t, err)
			require.Len(t, usage, 1)

			greedy := func(name string, tables ...Table) string {
				p := c.workloadParams("apps", metrics.Workload{Kind: "Deployment", Name: "api", Cluster: "west"}, "api-.*")
				p.setString("clusterAttribute", "")
				p.setStrings("clusters", []string{"west"})
				p.setStrings("namespaces", nil)
				p.setBool("allWorkloads", len(tables) == 0)
				p.setGrid(grid{start: fleetBase.Add(time.Hour).Unix(), end: fleetBase.Add(3 * time.Hour).Unix(), step: time.Hour})
				status, body := runRemote(t, east, Query{Name: name, Parameters: p, Tables: append(tables, externalTable{name: workloadsTable, columns: workloadsColumns}.encode())[:1]})
				require.Equal(t, http.StatusOK, status, body)
				return body
			}
			for _, rows := range []string{
				greedy(queryFleetRequests),
				greedy(queryFleetRequests, externalTable{workloadsTable, workloadsColumns, [][]string{{"west", "apps", "Deployment", "api", ""}}}.encode()),
			} {
				assert.Contains(t, rows, `"east"`)
				assert.NotContains(t, rows, `"west"`)
				assert.Contains(t, rows, `"cpu_request":1,`)
			}
		})
	}
}

func TestExecutor_GPUClusters(t *testing.T) {
	database := newDatabase(t, schemaOf(PresetPrometheusNames))
	var samples []sample
	everyScrape(2*time.Hour, func(at time.Time, _ float64) {
		samples = append(samples, sample{"DCGM_FI_DEV_GPU_UTIL", attrs{}, attrs{"cluster": "east", "UUID": "GPU-1"}, at, 1, 0})
	})
	insert(t, database, samples)
	for cluster, want := range map[string][]string{"east": {""}, "west": {}} {
		e, err := NewExecutor(Config{URL: serverURL(t), Preset: PresetPrometheusNames, Database: database, ClusterAttribute: "cluster"}, cluster)
		require.NoError(t, err)
		c := NewRemoteClient(overLink{e})
		c.now = func() time.Time { return testNow }
		got, err := c.GetGPUClusters(t.Context())
		require.NoError(t, err)
		assert.Equal(t, want, got.Names, cluster)
	}
}

func TestExecutor_Refuses(t *testing.T) {
	asked := false
	e, err := NewExecutor(Config{URL: "http://clickhouse.invalid", Credentials: func() (string, string, error) {
		asked = true
		return "", "", io.ErrUnexpectedEOF
	}}, "")
	require.NoError(t, err)
	valid := Query{Name: queryFleetUsage, Version: 1}
	table := Table{Name: workloadsTable, Columns: workloadsColumns, Rows: []byte("\tapps\tDeployment\tapi\t\n")}
	for want, change := range map[string]func(*Query){
		"no ClickHouse query":                              func(q *Query) { q.Name = "SELECT 1" },
		"no ClickHouse query \"":                           func(q *Query) { q.Name = queryGPUUnlabelled },
		"has version 1 of the ClickHouse query fleetUsage": func(q *Query) { q.Version = 2 },
		"version 1 of the ClickHouse query queries":        func(q *Query) { q.Name, q.Version = queryList, 2 },
		"invalid parameter":                                func(q *Query) { q.Parameters = map[string]string{"a\"; readonly": "0"} },
		"unknown table":                                    func(q *Query) { q.Tables = []Table{{Name: "readonly", Columns: workloadsColumns}} },
		"unknown table \"":                                 func(q *Query) { q.Tables = []Table{{Name: workloadsTable, Columns: []string{"cluster"}}} },
		"too many tables":                                  func(q *Query) { q.Tables = []Table{table, table} },
		"invalid row":                                      func(q *Query) { q.Tables = []Table{{table.Name, table.Columns, []byte("a\tb\n")}} },
	} {
		q := valid
		change(&q)
		_, _, err := overLink{e}.RunQuery(t.Context(), q)
		var refused *UnsupportedError
		require.ErrorAs(t, err, &refused, want)
		assert.ErrorContains(t, err, want)
	}
	assert.False(t, asked, "nothing was sent")
	valid.Tables = []Table{table}
	_, _, err = overLink{e}.RunQuery(t.Context(), valid)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)

	for cluster, attribute := range map[string]string{"east": "", "": "k8s.cluster.name"} {
		_, err := NewExecutor(Config{URL: "http://clickhouse.invalid", ClusterAttribute: attribute}, cluster)
		require.Error(t, err)
	}
}

func TestQueryOf_Limits(t *testing.T) {
	var rows bytes.Buffer
	w := gzip.NewWriter(&rows)
	_, err := w.Write(make([]byte, agentlink.MaxQueryTable+1))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.Less(t, rows.Len(), agentlink.MaxMessage)
	for want, tables := range map[string][]*agentv1.ClickHouseTable{
		"larger than": {{Name: "t", Rows: rows.Bytes()}}, "can't be read": {{Name: "t", Rows: []byte("x")}},
		"t can't be read": {{Name: "t", Rows: rows.Bytes()[:rows.Len()/2]}},
	} {
		_, err := QueryOf(&agentv1.ClickHouseQuery{Tables: tables})
		require.ErrorContains(t, err, want)
	}
	_, err = Query{Tables: []Table{{Rows: make([]byte, agentlink.MaxQueryTable+1)}}}.Proto()
	require.Error(t, err)
}

type fixed string

func (f fixed) RunQuery(_ context.Context, q Query) (int, []byte, error) {
	if q.Name == queryList {
		return http.StatusOK, []byte(f), nil
	}
	return http.StatusOK, nil, nil
}

func TestCheckConnection_OtherVersions(t *testing.T) {
	theirs := remoteVersions()
	theirs["anotherOne"] = 1
	list := func() fixed { data, _ := json.Marshal(theirs); return fixed(data) }
	require.NoError(t, NewRemoteClient(list()).CheckConnection(t.Context()))
	delete(theirs, queryReplicas)
	theirs[queryThrottling]++
	require.ErrorContains(t, NewRemoteClient(list()).CheckConnection(t.Context()), "is missing: replicas, throttling.")
	require.ErrorContains(t, NewRemoteClient(fixed("")).CheckConnection(t.Context()), "doesn't tell")
}

// TestQueryVersions has a list of what the queries need and return. An agent with another
// version of Sartor can only run a query if that is the same.
func TestQueryVersions(t *testing.T) {
	parameter := regexp.MustCompile(`\{(\w+:[^}]+)\}`)
	needs := map[string]map[string]bool{}
	for preset := range presetDirs {
		queries, err := renderQueries(preset, identifiers{"d", "g", "s", "p", "t"}, nil)
		require.NoError(t, err)
		for name, sql := range queries {
			if needs[name] == nil {
				needs[name] = map[string]bool{}
			}
			for _, m := range parameter.FindAllStringSubmatch(sql, -1) {
				needs[name][m[1]] = true
			}
		}
	}
	var got strings.Builder
	for _, name := range slices.Sorted(maps.Keys(remoteVersions())) {
		_, _ = fmt.Fprintf(&got, "%s %d: %s -> %s\n", name, queryVersion(name), strings.Join(slices.Sorted(maps.Keys(needs[name])), " "), strings.Join(resultColumns[name], " "))
	}
	const file = "testdata/query-versions.txt"
	if *updateGPUGolden {
		require.NoError(t, os.WriteFile(file, []byte(got.String()), 0o600))
	}
	want, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, string(want), got.String(), "give the changed queries a new version in queryVersions, and then run this test with -update")
}
