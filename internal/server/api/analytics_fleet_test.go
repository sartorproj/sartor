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

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
)

// fleetTailoring targets the Deployment name in namespace apps; without
// containers it has not been analyzed.
func fleetTailoring(name string, containers ...string) autoscalingv1alpha1.Tailoring {
	t := autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps"},
		Spec:       autoscalingv1alpha1.TailoringSpec{Target: autoscalingv1alpha1.TargetRef{Kind: metrics.KindDeployment, Name: name}},
	}
	if len(containers) > 0 {
		t.Status.LastAnalysis = &autoscalingv1alpha1.AnalysisResult{}
	}
	for _, c := range containers {
		t.Status.LastAnalysis.Containers = append(t.Status.LastAnalysis.Containers, autoscalingv1alpha1.ContainerRecommendation{Name: c})
	}
	return t
}

// constantFleet answers q with the same values at every step from dataFrom.
func constantFleet(q metrics.FleetQuery, dataFrom time.Time) *metrics.FleetSeries {
	s := &metrics.FleetSeries{Timestamps: q.Steps()}
	for _, r := range []*metrics.FleetResource{&s.CPU, &s.Memory} {
		for i, values := range fleetValueSlices(r) {
			for _, ts := range s.Timestamps {
				v := float64(i+1) * (1 << 30)
				if ts < dataFrom.Unix() {
					*values = append(*values, nil)
				} else {
					*values = append(*values, &v)
				}
			}
		}
	}
	if q.CountWithoutLimit {
		n := int32(3)
		s.CPU.ContainersWithoutLimit = &n
	}
	return s
}

func mustFleetQuery(t *testing.T, raw string) fleetQuery {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/?"+raw, nil)
	q, err := parseFleetQuery(r.URL.Query())
	require.NoError(t, err)
	return q
}

// newFleetQuery reads the parameters of GetFleet without checking them.
func newFleetQuery(t *testing.T, raw string) fleetQuery {
	t.Helper()
	values, err := url.ParseQuery(raw)
	require.NoError(t, err)
	set := func(name string) map[string]bool {
		var out map[string]bool
		for _, v := range values[name] {
			if out == nil {
				out = map[string]bool{}
			}
			out[v] = true
		}
		return out
	}
	q := fleetQuery{
		scope: cmp.Or(values.Get("scope"), fleetScopeManaged), window: fleetWindows[0],
		clusters: set("cluster"), namespaces: set("namespace"),
	}
	for _, w := range fleetWindows {
		if hours(w.length) == values.Get("window") {
			q.window = w
		}
	}
	return q
}

func TestParseFleetQuery(t *testing.T) {
	q := mustFleetQuery(t, "")
	assert.Equal(t, fleetScopeManaged, q.scope)
	assert.Equal(t, fleetWindow{168 * time.Hour, time.Hour}, q.window)
	assert.Nil(t, q.clusters)
	q = mustFleetQuery(t, "scope=all&window=720h&cluster=east,west&namespace=apps&namespace=tools&unknown=1")
	assert.Equal(t, fleetScopeAll, q.scope)
	assert.Equal(t, fleetWindow{720 * time.Hour, 4 * time.Hour}, q.window)
	assert.Equal(t, map[string]bool{"east": true, "west": true}, q.clusters)
	assert.Equal(t, map[string]bool{"apps": true, "tools": true}, q.namespaces)

	for raw, want := range map[string]string{
		"window=24h":              "must be 168h, 336h or 720h",
		"window=7d":               "must be 168h, 336h or 720h",
		"window=168h&window=336h": "window must be given at most once",
		"scope=some":              "must be managed or all",
		"namespace=Apps":          "invalid namespace",
	} {
		_, err := parseFleetQuery(httptest.NewRequest(http.MethodGet, "/?"+raw, nil).URL.Query())
		assert.ErrorContains(t, err, want, raw)
	}
}

func TestFleetWindows(t *testing.T) {
	now := time.Date(2026, 12, 28, 13, 38, 7, 5, time.UTC)
	for _, w := range fleetWindows {
		start, end := w.timeRange(now)
		q := metrics.FleetQuery{Start: start, End: end, Step: w.step}
		require.NoError(t, q.Validate())
		assert.Len(t, q.Steps(), int(w.length/w.step))
		assert.LessOrEqual(t, len(q.Steps()), 180)
		assert.Less(t, now.Sub(end), w.step)

		// The days cover every step once, and only the newest one changes
		// with the time of day.
		later := q
		later.Start, later.End = w.timeRange(now.Add(4 * time.Hour))
		days, laterDays := fleetDays(q), fleetDays(later)
		assert.Equal(t, days[1:], laterDays[1:len(days)])
		seen := map[int64]int{}
		for i, day := range days {
			require.NoError(t, day.Validate())
			assert.Equal(t, i == 0, day.CountWithoutLimit)
			for _, ts := range day.Steps() {
				seen[ts]++
			}
		}
		for _, ts := range q.Steps() {
			assert.Equal(t, 1, seen[ts])
		}
	}
}

func TestManagedWorkloads(t *testing.T) {
	inCluster := func(tl autoscalingv1alpha1.Tailoring, cluster, namespace string) autoscalingv1alpha1.Tailoring {
		tl.Spec.Target.Cluster, tl.Spec.Target.Namespace = cluster, namespace
		return tl
	}
	second := fleetTailoring("example-api", "sidecar", "app")
	second.Name = "example-api-again"
	job := fleetTailoring("example-job", "job")
	job.Spec.Target.Kind = "Job"
	items := []autoscalingv1alpha1.Tailoring{
		fleetTailoring("example-web", "web"), fleetTailoring("example-api", "app"), second,
		fleetTailoring("example-new"), job, fleetTailoring("example-odd", ""),
		inCluster(fleetTailoring("example-remote", "app"), "east", "tools"),
	}

	pointers := func(items ...autoscalingv1alpha1.Tailoring) []*autoscalingv1alpha1.Tailoring {
		out := make([]*autoscalingv1alpha1.Tailoring, 0, len(items))
		for i := range items {
			out = append(out, &items[i])
		}
		return out
	}
	got, excluded := managedWorkloads(pointers(items...), "")
	assert.Equal(t, []metrics.WorkloadRef{
		{Namespace: "apps", Workload: metrics.Workload{Kind: metrics.KindDeployment, Name: "example-api"}, Containers: []string{"app", "sidecar"}},
		{Namespace: "apps", Workload: metrics.Workload{Kind: metrics.KindDeployment, Name: "example-web"}, Containers: []string{"web"}},
	}, workloadRefs(got))
	assert.Equal(t, FleetExcluded{NotAnalyzed: 1, InvalidTarget: 3}, excluded)

	got, excluded = managedWorkloads(pointers(items[6]), "cluster")
	require.Len(t, got, 1)
	assert.Equal(t, "example-remote", got[0].Name)
	assert.Zero(t, excluded)

	got, _ = managedWorkloads(pointers(items[6]), "k8s.cluster.name")
	assert.NotEmpty(t, got, "the cluster attribute of a ClickHouse source")

	got, _ = managedWorkloads(nil, "")
	assert.NotNil(t, workloadRefs(got), "nil would mean every workload")

	q := newFleetQuery(t, "cluster=east&namespace=tools")
	assert.True(t, q.matches(items[6].TargetIdentity()))
	assert.False(t, q.matches(items[0].TargetIdentity()))
}

func TestFleetReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(13*time.Hour + 38*time.Minute) // from midnight, the start of a bubble
		now := time.Now().UTC()
		dataFrom := now.Truncate(time.Hour).Add(-30 * time.Hour)
		var queries []metrics.FleetQuery
		var mu sync.Mutex
		source := &metricstest.FleetSource{GetFleetSeriesFunc: func(_ context.Context, q metrics.FleetQuery) (*metrics.FleetSeries, error) {
			mu.Lock()
			defer mu.Unlock()
			queries = append(queries, q)
			return constantFleet(q, dataFrom), nil
		}}
		items := []autoscalingv1alpha1.Tailoring{fleetTailoring("example-api", "app"), fleetTailoring("example-new")}
		cache := newFleetCache()
		get := func(raw string) *FleetReport {
			report, err := cache.report(t.Context(), source, "a", "", items, newFleetQuery(t, raw))
			require.NoError(t, err)
			return report
		}

		r := get("")
		assert.Equal(t, "managed", r.Scope)
		assert.Equal(t, 1, r.Workloads)
		assert.Equal(t, &FleetExcluded{NotAnalyzed: 1}, r.Excluded)
		assert.Equal(t, "168h", r.Window)
		assert.Equal(t, "1h", r.Step)
		assert.True(t, r.Supported)
		assert.False(t, r.Partial)
		assert.Equal(t, dataFrom.Format(time.RFC3339), r.DataFrom)
		require.Len(t, r.Timestamps, 168)
		assert.Equal(t, now.Truncate(time.Hour).Unix(), r.Timestamps[167])
		for _, values := range [][]*float64{r.CPU.Requested, r.CPU.Limits, r.CPU.Usage, r.Memory.Requested, r.Memory.Limits, r.Memory.Usage} {
			assert.Len(t, values, 168)
			assert.Nil(t, values[136])
			assert.NotNil(t, values[137])
		}
		assert.InDelta(t, 1<<30, *r.CPU.Requested[167], 0, "CPU in cores")
		assert.InDelta(t, 3, *r.Memory.Usage[167], 0, "memory in GiB")
		assert.Equal(t, int32(3), *r.CPU.ContainersWithoutLimit)
		assert.Nil(t, r.Memory.ContainersWithoutLimit)
		assert.Len(t, queries, 8, "seven days start in the middle of the eighth")
		for _, q := range queries {
			assert.Len(t, q.Workloads, 1)
		}

		// Nothing is read again until the current day and the empty days
		// expire; the finished day with data is kept.
		get("")
		assert.Len(t, queries, 8)
		time.Sleep(fleetCurrentTTL)
		get("")
		assert.Len(t, queries, 8+7)

		// Another scope, filter, window, source or set of workloads is
		// another result.
		queries = nil
		assert.Equal(t, 1, get("scope=all").Workloads)
		assert.Len(t, queries, 8)
		assert.Nil(t, queries[0].Workloads)
		queries = nil
		get("scope=all&namespace=apps")
		assert.Equal(t, []string{"apps"}, queries[0].Namespaces)
		queries = nil
		assert.Len(t, get("window=720h").Timestamps, 180)
		assert.Len(t, queries, 31)
		queries = nil
		_, err := cache.report(t.Context(), source, "b", "", items, newFleetQuery(t, ""))
		require.NoError(t, err)
		assert.Len(t, queries, 8)
		queries = nil
		items = slices.Concat(items, []autoscalingv1alpha1.Tailoring{fleetTailoring("example-web", "app")})
		get("")
		assert.Len(t, queries, 8)

		// Without workloads nothing is asked, and nothing is zero.
		queries = nil
		r = get("namespace=other")
		assert.Empty(t, queries)
		assert.True(t, r.Supported)
		assert.Empty(t, r.DataFrom)
		assert.Len(t, r.CPU.Requested, 168)
		assert.Nil(t, r.CPU.Requested[0])
	})
}

func TestFleetReport_NotSupported(t *testing.T) {
	report, err := newFleetCache().report(t.Context(), &metricstest.Source{}, "a", "",
		[]autoscalingv1alpha1.Tailoring{fleetTailoring("example-api", "app")}, newFleetQuery(t, ""))
	require.NoError(t, err)
	data, err := json.Marshal(report)
	require.NoError(t, err)
	assert.JSONEq(t, `{"scope":"managed","workloads":1,"window":"168h","step":"1h","supported":false,"partial":false,"timestamps":[],"events":[]}`, string(data))
}

// Slow days are left out of the first answer and finish without it.
func TestFleetReport_Partial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(12 * time.Hour)
		var running, most, calls atomic.Int32
		source := &metricstest.FleetSource{GetFleetSeriesFunc: func(ctx context.Context, q metrics.FleetQuery) (*metrics.FleetSeries, error) {
			calls.Add(1)
			most.Store(max(most.Load(), running.Add(1)))
			defer running.Add(-1)
			time.Sleep(10 * time.Second)
			assert.NoError(t, ctx.Err(), "the request does not cancel the reading")
			return constantFleet(q, time.Time{}), nil
		}}
		const answerTimeout = 12 * time.Second
		cache := newFleetCache()
		get := func() *FleetReport {
			ctx, cancel := context.WithTimeout(t.Context(), answerTimeout)
			defer cancel()
			r, err := cache.report(ctx, source, "a", "", nil, newFleetQuery(t, "scope=all"))
			require.NoError(t, err)
			return r
		}

		start := time.Now()
		r := get()
		assert.Equal(t, answerTimeout, time.Since(start))
		assert.True(t, r.Partial)
		assert.Empty(t, r.DataFrom, "older data may still come")
		assert.Nil(t, r.CPU.Requested[0])
		assert.NotNil(t, r.CPU.Requested[167], "the newest days come first")
		assert.NotNil(t, r.CPU.ContainersWithoutLimit)

		// Two more requests share what is being read.
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				r := get()
				assert.False(t, r.Partial)
				assert.NotNil(t, r.CPU.Requested[0])
			})
		}
		wg.Wait()
		assert.Equal(t, 20*time.Second, time.Since(start))
		assert.Equal(t, int32(8), calls.Load())
		assert.Equal(t, int32(maxFleetQueries), most.Load())
	})
}

func TestFleetReport_Errors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(12 * time.Hour)
		failing := true
		calls := atomic.Int32{}
		source := &metricstest.FleetSource{GetFleetSeriesFunc: func(_ context.Context, q metrics.FleetQuery) (*metrics.FleetSeries, error) {
			calls.Add(1)
			s := constantFleet(q, time.Time{})
			if failing {
				s.Memory.Usage = make([]*float64, len(s.Timestamps))
				s.Errors = []metrics.FleetSeriesError{{Resource: "memory", Series: metrics.FleetUsage, Err: errors.New("too many samples")}}
			}
			return s, nil
		}}
		const answerTimeout = 12 * time.Second
		cache := newFleetCache()
		get := func() *FleetReport {
			r, err := cache.report(t.Context(), source, "a", "", nil, newFleetQuery(t, "scope=all"))
			require.NoError(t, err)
			return r
		}
		r := get()
		assert.Equal(t, []FleetError{{Resource: "memory", Series: "usage", Message: "too many samples"}}, r.Errors)
		assert.Nil(t, r.Memory.Usage[167])
		assert.NotNil(t, r.CPU.Usage[167])
		get()
		assert.Equal(t, int32(8), calls.Load(), "a failure is not asked for again right away")

		failing = false
		time.Sleep(fleetFailedTTL)
		assert.Empty(t, get().Errors)
		assert.Equal(t, int32(16), calls.Load())
	})
}

func TestFleetCache_Bounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newFleetCache()
		release := make(chan struct{})
		slow := func(context.Context) (*metrics.FleetSeries, error) { <-release; return &metrics.FleetSeries{}, nil }
		for i := range maxFleetQueries + maxFleetQueue {
			require.NotNil(t, cache.get(fmt.Sprint(i), true, slow))
		}
		assert.Nil(t, cache.get("one more", true, slow), "the queue is bounded")
		close(release)
		synctest.Wait()

		fast := func(context.Context) (*metrics.FleetSeries, error) { return &metrics.FleetSeries{}, nil }
		for i := range 3 * maxFleetParts {
			time.Sleep(time.Millisecond)
			cache.get(fmt.Sprint(i), false, fast)
			synctest.Wait()
			assert.LessOrEqual(t, len(cache.parts), maxFleetParts)
		}
		assert.Contains(t, cache.parts, fmt.Sprint(3*maxFleetParts-1))
		assert.NotContains(t, cache.parts, "0", "the least recently used part goes first")
	})
}

func TestHandler_GetFleet(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[%s,"2147483648"]]}]}}`, r.FormValue("end"))
	}))
	defer prom.Close()
	atelier := &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: prom.URL}},
	}
	clickHouse := &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: autoscalingv1alpha1.AtelierSpec{MetricsSource: &autoscalingv1alpha1.MetricsSourceConfig{
			Type:       autoscalingv1alpha1.MetricsSourceClickHouse,
			ClickHouse: &autoscalingv1alpha1.ClickHouseConfig{URL: "http://127.0.0.1:1", ClusterAttribute: "k8s.cluster.name"},
		}},
	}
	tailoring := fleetTailoring("example-api", "app")
	get := func(method, query string, objs ...client.Object) *httptest.ResponseRecorder {
		mux := http.NewServeMux()
		NewHandler(newFakeClient(objs...)).RegisterRoutes(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, "/api/v1/analytics/fleet"+query, nil))
		return rec
	}

	rec := get(http.MethodGet, "", atelier, &tailoring)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		Success bool
		Data    FleetReport
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Success)
	assert.True(t, resp.Data.Supported)
	require.Len(t, resp.Data.Memory.Requested, 168)
	assert.InDelta(t, 2, *resp.Data.Memory.Requested[167], 0)
	for _, field := range []string{"recommended", "savings", "errors", "excluded"} {
		assert.NotContains(t, rec.Body.String(), `"`+field, "a field that is not available is absent")
	}

	for _, tt := range []struct {
		method, query string
		objs          []client.Object
		status        int
		want          string
	}{
		{http.MethodPost, "", []client.Object{atelier}, http.StatusMethodNotAllowed, "method not allowed"},
		{http.MethodGet, "?window=1h", []client.Object{atelier}, http.StatusBadRequest, "invalid window"},
		{http.MethodGet, "?window=%zz", []client.Object{atelier}, http.StatusBadRequest, "malformed query string"},
		{http.MethodGet, "?cluster=east", []client.Object{atelier}, http.StatusBadRequest, "clusterLabel"},
		{http.MethodGet, "?cluster=east&scope=all", []client.Object{clickHouse}, http.StatusOK, `"errors":[{"resource":"cpu","series":"requested"`},
		{http.MethodGet, "", nil, http.StatusNotFound, "No Atelier found"},
	} {
		rec := get(tt.method, tt.query, tt.objs...)
		assert.Equal(t, tt.status, rec.Code, tt.query)
		assert.True(t, strings.Contains(rec.Body.String(), tt.want), rec.Body.String())
	}
}
