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
	"errors"
	"flag"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

var updateGPUGolden = flag.Bool("update", false, "rewrite testdata/gpu.golden.json")

// promQL answers the queries of the Prometheus client with the results of
// promtool, which evaluates them like a Prometheus server.
type promQL struct {
	promtool, dir string
	input         json.RawMessage
	queries       atomic.Int32
	longest       atomic.Int32
}

func newPromQL(t *testing.T, worlds ...*gpuWorld) *promQL {
	t.Helper()
	bin, err := filepath.Abs("../../../bin/promtool")
	require.NoError(t, err)
	if _, err := os.Stat(bin); err != nil {
		if bin, err = exec.LookPath("promtool"); err != nil {
			if os.Getenv("SARTOR_REQUIRE_PROMTOOL") != "" {
				t.Fatal(err)
			}
			t.Skip("promtool is not in PATH")
		}
	}
	input, err := json.Marshal(gpuPromInput(worlds...))
	require.NoError(t, err)
	return &promQL{promtool: bin, dir: t.TempDir(), input: input}
}

func (p *promQL) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	query, at := r.FormValue("query"), r.FormValue("time")
	n := p.queries.Add(1)
	for longest := p.longest.Load(); int(longest) < len(query); longest = p.longest.Load() {
		p.longest.CompareAndSwap(longest, int32(len(query)))
	}
	if seconds, err := strconv.ParseFloat(at, 64); err != nil || seconds > 1e9 {
		at = strconv.Itoa(gpuNow * 60) // the client's own clock
	}
	result, err := p.eval(fmt.Sprintf("%d.yml", n), query, at)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	type vectorSample struct {
		Metric map[string]string `json:"metric"`
		Value  [2]any            `json:"value"`
	}
	vector := []vectorSample{}
	for _, s := range result {
		vector = append(vector, vectorSample{s.Labels, [2]any{0, strconv.FormatFloat(s.Value, 'g', -1, 64)}})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "success", "data": map[string]any{"resultType": "vector", "result": vector},
	})
}

// eval returns the result that promtool prints for a query that is expected to
// have none.
func (p *promQL) eval(name, query, at string) ([]metrics.GPUSample, error) {
	file, err := json.Marshal(map[string]any{
		"evaluation_interval": "1m",
		"tests": []any{map[string]any{
			"interval": "1m", "input_series": p.input,
			"promql_expr_test": []any{map[string]any{"expr": query, "eval_time": at + "s"}},
		}},
	})
	if err != nil {
		return nil, err
	}
	path := filepath.Join(p.dir, name)
	if err := os.WriteFile(path, file, 0o600); err != nil {
		return nil, err
	}
	out, err := exec.Command(p.promtool, "test", "rules", path).CombinedOutput()
	if err == nil {
		return nil, nil
	}
	_, got, ok := strings.Cut(string(out), "\n        got: ")
	if !ok {
		return nil, fmt.Errorf("promtool: %s", out)
	}
	got, _, _ = strings.Cut(got, "\n")
	var samples []metrics.GPUSample
	for {
		s := metrics.GPUSample{Labels: map[string]string{}}
		got = strings.TrimPrefix(got, "{")
		for !strings.HasPrefix(got, "}") {
			name, rest, _ := strings.Cut(strings.TrimPrefix(got, ", "), "=")
			quoted, err := strconv.QuotedPrefix(rest)
			if err != nil {
				return nil, fmt.Errorf("%w in %s", err, rest)
			}
			if s.Labels[name], err = strconv.Unquote(quoted); err != nil {
				return nil, err
			}
			got = rest[len(quoted):]
		}
		value, rest, more := strings.Cut(strings.TrimPrefix(got, "} "), ", ")
		if s.Value, err = strconv.ParseFloat(value, 64); err != nil {
			return nil, err
		}
		samples = append(samples, s)
		if !more {
			return samples, nil
		}
		got = rest
	}
}

// gpuResult is a snapshot with times relative to gpuBase and rounded values.
func gpuResult(t *testing.T, s *metrics.GPUSnapshot, base time.Time) *metrics.GPUSnapshot {
	t.Helper()
	require.NotNil(t, s)
	at := func(v *time.Time) {
		if v != nil {
			*v = v.Add(time.Unix(0, 0).UTC().Sub(base))
		}
	}
	round := func(v *float64) {
		if v != nil {
			*v = math.Round(*v*1e6) / 1e6
		}
	}
	at(&s.CollectedAt)
	for i := range s.Nodes {
		at(s.Nodes[i].Created)
	}
	for i := range s.Workloads {
		w := &s.Workloads[i]
		at(w.PendingSince)
		at(w.Changed)
		if u := w.Usage; u != nil {
			at(&u.First)
			for _, v := range []*float64{&u.Coverage, &u.GPUHours, &u.BusyShare, &u.ActivityP99, u.LongerBusyShare} {
				round(v)
			}
		}
	}
	return s
}

// TestGPUSnapshots compares the snapshots of clusters in one database that
// both sources read, with every preset, with testdata/gpu.golden.json. After an
// intended change, run it with -update and review the diff. A snapshot needs the
// real queries of both sources, so what each query returns isn't tested apart.
func TestGPUSnapshots(t *testing.T) {
	worlds := make([]*gpuWorld, 0, len(gpuWorlds)+2)
	for _, build := range gpuWorlds {
		worlds = append(worlds, build()...)
	}
	names := []string{}
	for _, w := range worlds {
		if n := len(names); w.labels["cluster"] != "" && (n == 0 || names[n-1] != w.labels["cluster"]) {
			names = append(names, w.labels["cluster"])
		}
	}

	golden := filepath.Join("testdata", "gpu.golden.json")
	want := map[string]*metrics.GPUSnapshot{}
	if !*updateGPUGolden {
		data, err := os.ReadFile(golden)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &want))
	}

	prom := newPromQL(t, worlds...)
	server := httptest.NewServer(prom)
	t.Cleanup(server.Close)
	epoch := time.Unix(0, 0).UTC()
	c, err := prometheus.NewClient(prometheus.Config{URL: server.URL, ClusterLabel: "cluster"})
	require.NoError(t, err)
	query := metrics.GPUQuery{Window: gpuWindow, Longer: gpuLonger}
	t.Run("prometheus", func(t *testing.T) {
		clusters, err := c.GetGPUClusters(t.Context())
		require.NoError(t, err)
		assertGPUClusters(t, names, clusters)
		snapshots := make([]*metrics.GPUSnapshot, len(names))
		errs := make([]error, len(names))
		var group sync.WaitGroup
		slots := make(chan struct{}, runtime.GOMAXPROCS(0)) // promtool takes most of the time
		for i, name := range names {
			group.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				q := query
				// The snapshot is that of the last full step.
				q.Cluster, q.Now = name, epoch.Add(gpuNow*time.Minute+100*time.Second)
				snapshots[i], errs[i] = c.GetGPUSnapshot(t.Context(), q)
			})
		}
		group.Wait()
		require.NoError(t, errors.Join(errs...))
		for i, name := range names {
			got := gpuResult(t, snapshots[i], epoch)
			if *updateGPUGolden {
				want[name] = got
			}
			assertSameJSON(t, want[name], got, name)
		}
	})
	assert.Less(t, int(prom.longest.Load()), 16<<10, "the longest query")
	if *updateGPUGolden {
		data, err := json.MarshalIndent(want, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(golden, append(data, '\n'), 0o600))
	}

	for _, preset := range []string{PresetPrometheusNames, PresetOTel, PresetSigNoz} {
		t.Run(preset, func(t *testing.T) {
			t.Parallel()
			database := newDatabase(t, schemaOf(preset))
			insert(t, database, gpuSamplesOf(worlds...))
			c := newTestClient(t, Config{Preset: preset, Database: database, ClusterAttribute: "cluster"})
			c.now = func() time.Time { return gpuBase.Add(gpuNow*time.Minute + 100*time.Second) }
			clusters, err := c.GetGPUClusters(t.Context())
			require.NoError(t, err)
			assertGPUClusters(t, names, clusters)
			for _, name := range names {
				q := query
				q.Cluster, q.Now = name, c.now()
				got, err := c.GetGPUSnapshot(t.Context(), q)
				require.NoError(t, err, name)
				assertSameJSON(t, want[name], gpuResult(t, got, gpuBase), name)
			}
		})
	}
}

func assertGPUClusters(t *testing.T, names []string, got *metrics.GPUClusters) {
	t.Helper()
	var want []string
	for _, name := range names {
		if name != "cpu-only" {
			want = append(want, name)
		}
	}
	assert.ElementsMatch(t, want, got.Names)
	assert.Equal(t, []string{"DCGM_FI_DEV_GPU_UTIL", "kube_node_info"}, got.Unlabelled)
}

func assertSameJSON(t *testing.T, want, got any, name string) {
	t.Helper()
	a, err := json.MarshalIndent(want, "", "  ")
	require.NoError(t, err)
	b, err := json.MarshalIndent(got, "", "  ")
	require.NoError(t, err)
	assert.Equal(t, string(a), string(b), name)
}

// The samples of each day are collected apart. Here the second of three days has
// none, and the GPU is only busy in the second half of the last one.
func TestGPULongWindow(t *testing.T) {
	t.Parallel()
	database := newDatabase(t, schemaOf(PresetPrometheusNames))
	end := gpuBase.Add(72 * time.Hour)
	labels := attrs{"UUID": "GPU-0", "modelName": "NVIDIA A10G", "Hostname": "node-1", "namespace": "ml", "pod": "model-0", "container": "app"}
	var samples []sample
	for at := gpuBase.Add(metrics.GPUStep); !at.After(end); at = at.Add(metrics.GPUStep) {
		age := at.Sub(gpuBase)
		if age > 24*time.Hour && age <= 48*time.Hour {
			continue
		}
		busy := 0.0
		if age > 60*time.Hour {
			busy = 0.5
		}
		samples = append(samples, sample{"DCGM_FI_PROF_GR_ENGINE_ACTIVE", attrs{}, labels, at, busy, 0})
	}
	insert(t, database, samples)
	c := newTestClient(t, Config{Preset: PresetPrometheusNames, Database: database})
	got, err := c.GetGPUSnapshot(t.Context(), metrics.GPUQuery{Now: end, Window: 72 * time.Hour})
	require.NoError(t, err)
	require.Len(t, got.Workloads, 1)
	u := got.Workloads[0].Usage
	require.NotNil(t, u)
	assert.Equal(t, gpuBase.Add(metrics.GPUStep), u.First)
	assert.InDelta(t, 48, u.GPUHours, 1e-9)
	assert.InDelta(t, 0.25, u.BusyShare, 1e-9)
	assert.InDelta(t, 2.0/3, u.Coverage, 1e-9)
	assert.InDelta(t, 0.5, u.ActivityP99, 1e-9)
}
