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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPeakPodMemoryQuery(t *testing.T) {
	sel, err := newPodSelector("example-namespace", Workload{Kind: KindDeployment, Name: "example-app"}, "")
	require.NoError(t, err)
	for pct, want := range map[int32]string{90: "0.9", 50: "0.5", 100: "1", 97: "0.97"} {
		q := peakPodMemoryQuery(sel, 24*time.Hour, 24*time.Hour, pct)
		_, err := metricsql.Parse(q)
		require.NoError(t, err, q)
		assert.True(t, strings.HasPrefix(q, "quantile_over_time("+want+", (max by (container) ("), q)
		assert.Contains(t, q, "container_memory_working_set_bytes{")
		assert.Contains(t, q, "[1d:5m]")
	}
}

func TestClient_GetPeakPodMemory(t *testing.T) {
	rec := &queryRecorder{samples: []sample{
		{labels: map[string]string{"container": "app"}, value: "104857600"},
		{labels: map[string]string{"container": "app"}, value: "209715200"},
		{labels: map[string]string{"container": "sidecar"}, value: "1048576"},
		{labels: map[string]string{}, value: "5"},
	}}
	server := httptest.NewServer(rec)
	defer server.Close()
	c, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)

	got, err := c.GetPeakPodMemory(context.Background(), "example-namespace", Workload{Kind: KindDeployment, Name: "example-app"}, time.Hour, 90)
	require.NoError(t, err)
	require.Len(t, got, 2, "samples without a container are dropped")
	assert.Equal(t, "200Mi", got["app"].String(), "the largest series of a container wins")
	assert.Equal(t, "1Mi", got["sidecar"].String())
	queries := rec.metricQueries()
	require.Len(t, queries, 1)
	assert.Contains(t, queries[0], "quantile_over_time(0.9,")

	for _, bad := range []int32{0, 49, 101} {
		_, err = c.GetPeakPodMemory(context.Background(), "example-namespace", Workload{Kind: KindDeployment, Name: "example-app"}, time.Hour, bad)
		assert.ErrorContains(t, err, "invalid memory percentile")
	}

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer failing.Close()
	c, err = NewClient(Config{URL: failing.URL})
	require.NoError(t, err)
	_, err = c.GetPeakPodMemory(context.Background(), "example-namespace", Workload{Kind: KindDeployment, Name: "example-app"}, time.Hour, 90)
	assert.ErrorContains(t, err, "failed to query P90 memory")
}

func TestClient_GetLargestNodeMemory(t *testing.T) {
	tests := []struct {
		name, clusterLabel, cluster, body string
		status                            int
		want, wantQuery, wantErr          string
	}{
		{name: "reported", body: `[{"metric":{},"value":[1,"17179869184"]}]`, want: "16Gi",
			wantQuery: `max(kube_node_status_allocatable{resource="memory"})`},
		{name: "cluster scoped", clusterLabel: "cluster", cluster: "example-cluster", body: `[{"metric":{},"value":[1,"1073741824"]}]`,
			want: "1Gi", wantQuery: `max(kube_node_status_allocatable{cluster="example-cluster", resource="memory"})`},
		{name: "no series", body: `[]`},
		{name: "NaN", body: `[{"metric":{},"value":[1,"NaN"]}]`},
		{name: "zero", body: `[{"metric":{},"value":[1,"0"]}]`},
		{name: "absurd", body: `[{"metric":{},"value":[1,"1e30"]}]`},
		{name: "missing cluster", clusterLabel: "cluster", wantErr: "a target cluster is required"},
		{name: "backend error", status: http.StatusServiceUnavailable, wantErr: "failed to query node allocatable memory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var query string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query = r.FormValue("query")
				if tt.status != 0 {
					http.Error(w, "unavailable", tt.status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":%s}}`, tt.body)
			}))
			defer server.Close()
			c, err := NewClient(Config{URL: server.URL, ClusterLabel: tt.clusterLabel})
			require.NoError(t, err)
			got, err := c.GetLargestNodeMemory(context.Background(), tt.cluster)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.want == "" {
				assert.Nil(t, got)
			} else {
				require.NotNil(t, got)
				assert.Equal(t, tt.want, got.String())
			}
			if tt.wantQuery != "" {
				assert.Equal(t, tt.wantQuery, query)
				_, err := metricsql.Parse(query)
				require.NoError(t, err)
			}
		})
	}
}

func TestSnapshotQuery_IncludesLimitRanges(t *testing.T) {
	sel, err := newPodSelector("blue", Workload{Kind: KindDeployment, Name: "web"}, "")
	require.NoError(t, err)
	q, err := snapshotQuery(sel)
	require.NoError(t, err)
	assert.Contains(t, q, `kube_limitrange{namespace="blue", type="Container", resource=~"cpu|memory"}`)
}

func TestParseSnapshot_LimitRanges(t *testing.T) {
	lr := func(name, res, constraint string, v float64) *model.Sample {
		return &model.Sample{Metric: model.Metric{
			sourceLabel: srcLimitRng, "limitrange": model.LabelValue(name),
			"resource": model.LabelValue(res), "constraint": model.LabelValue(constraint),
		}, Value: model.SampleValue(v)}
	}
	st := parseSnapshot(model.Vector{
		lr("b-limits", "memory", "max", 4<<30),
		lr("b-limits", "memory", "min", 64<<20),
		lr("b-limits", "cpu", "default", 0.5),
		lr("b-limits", "cpu", "maxLimitRequestRatio", 4),
		lr("b-limits", "memory", "maxLimitRequestRatio", 1.5),
		lr("b-limits", "memory", "defaultRequest", 1<<20),
		lr("a-limits", "cpu", "max", 2),
		lr("a-limits", "ephemeral-storage", "max", 1),
		lr("", "cpu", "max", 2),
		lr("a-limits", "cpu", "min", -1),
	})
	require.Len(t, st.LimitRanges, 2)
	a, b := st.LimitRanges[0], st.LimitRanges[1]
	assert.Equal(t, "a-limits", a.Name)
	assert.Equal(t, "2", a.Max.CPU.String())
	assert.Nil(t, a.Min.CPU, "negative values are dropped")
	assert.Equal(t, "b-limits", b.Name)
	assert.Equal(t, "4Gi", b.Max.Memory.String())
	assert.Equal(t, "64Mi", b.Min.Memory.String())
	assert.Equal(t, "500m", b.Default.CPU.String())
	assert.Equal(t, "4", b.MaxLimitRequestRatio.CPU.String())
	assert.Equal(t, "1500m", b.MaxLimitRequestRatio.Memory.String(), "a ratio is a plain number, not bytes")
}
