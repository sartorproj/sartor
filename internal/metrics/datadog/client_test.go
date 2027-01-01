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

package datadog

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
	"github.com/sartorproj/sartor/internal/metrics"
)

func pods(clusters ...string) []raw {
	out := make([]raw, len(clusters))
	for i, cluster := range clusters {
		out[i] = raw{metricPods, map[string]string{tagCluster: cluster}, every(time.Minute, 2*time.Hour, now, constant(3))}
	}
	return out
}

func TestNewClient(t *testing.T) {
	for _, site := range Sites {
		fake := integrationtest.NewFake(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"attributes":{}}}`))
		}))
		c, err := NewClient(fake.Deps().HTTP, Config{Site: site, Keys: testKeys})
		require.NoError(t, err)
		require.NoError(t, c.CheckConnection(t.Context()))
		sent := fake.Requests()
		require.Len(t, sent, 1)
		assert.Equal(t, "https://api."+site+"/api/v2/query/timeseries", sent[0].URL.String())
	}
	for name, c := range map[string]Config{
		"site":        {Site: "datadoghq.eu.example.com", Keys: testKeys},
		"no site":     {Keys: testKeys},
		"no keys":     {Site: testSite},
		"no app key":  {Site: testSite, Keys: Keys{API: testAPI}},
		"line break":  {Site: testSite, Keys: Keys{API: testAPI, Application: testApp + "\r\nX: y"}},
		"cluster tag": {Site: testSite, Keys: testKeys, ClusterTag: "a}*{"},
	} {
		_, err := NewClient(nil, c)
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), "invented", name)
	}
}

func TestClient_Refused(t *testing.T) {
	for name, change := range map[string]func(*fakeDatadog, *Client){
		"API key":         func(_ *fakeDatadog, c *Client) { c.api.keys.API = "another-api-key" },
		"application key": func(_ *fakeDatadog, c *Client) { c.api.keys.Application = "another-app-key" },
		"site":            func(_ *fakeDatadog, c *Client) { c.api.site = "us5.datadoghq.com" },
		"scope":           func(f *fakeDatadog, _ *Client) { f.scopes = []string{logsScope} },
	} {
		f := newFakeDatadog(t)
		c, _ := f.start(now, "")
		change(f, c)
		for _, err := range []error{c.CheckConnection(t.Context()), second(c.GetContainerMetrics(t.Context(), "apps", web, time.Hour))} {
			require.ErrorIs(t, err, integration.ErrUnauthorized, name)
			require.ErrorContains(t, err, metricsScope, name)
			require.ErrorContains(t, err, c.api.site, name)
			assert.NotContains(t, err.Error(), "-key", name)
			assert.NotContains(t, err.Error(), "text-of-the-answer", name)
		}
	}
}

func second[T any](_ T, err error) error { return err }

func TestClient_RateLimit(t *testing.T) {
	for header, want := range map[string]time.Duration{"17": 17 * time.Second, "": 0, "soon": 0, "-3": 0, "99999999999": 24 * time.Hour} {
		f := newFakeDatadog(t)
		f.before = func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("X-RateLimit-Reset", header)
			refuse(w, http.StatusTooManyRequests)
			return true
		}
		c, server := f.start(now, "")
		_, err := c.GetContainerMetrics(t.Context(), "apps", web, 7*24*time.Hour)
		var limited *integration.RateLimited
		require.ErrorAs(t, err, &limited, header)
		assert.Equal(t, want, limited.After, header)
		assert.Len(t, server.Requests(), 1)
	}
}

// What is wrong with an answer must not look like less usage.
func TestClient_PartialAnswers(t *testing.T) {
	attributes := func(a map[string]any) map[string]any {
		return a["data"].(map[string]any)["attributes"].(map[string]any)
	}
	for name, change := range map[string]func(map[string]any){
		"errors":            func(a map[string]any) { a["errors"] = "one of the queries timed out" },
		"list of errors":    func(a map[string]any) { a["errors"] = []any{"text-of-the-answer"} },
		"no data":           func(a map[string]any) { delete(a, "data") },
		"no attributes":     func(a map[string]any) { delete(a["data"].(map[string]any), "attributes") },
		"no values":         func(a map[string]any) { delete(attributes(a), "values") },
		"fewer times":       func(a map[string]any) { attributes(a)["times"] = attributes(a)["times"].([]any)[1:] },
		"fewer values":      func(a map[string]any) { attributes(a)["values"] = attributes(a)["values"].([]any)[1:] },
		"another query":     func(a map[string]any) { attributes(a)["series"].([]any)[0].(map[string]any)["query_index"] = 7 },
		"values as strings": func(a map[string]any) { attributes(a)["values"] = []any{[]any{"1"}} },
	} {
		f := newFakeDatadog(t)
		f.raw = append(pods("one"), raw{metricCPU, tagged("web-1"), every(time.Minute, time.Hour, now, constant(1e9))},
			raw{metricMemory, tagged("web-1"), every(time.Minute, time.Hour, now, constant(1e9))})
		c, _ := f.start(now, "")
		require.NoError(t, second(c.GetContainerMetrics(t.Context(), "apps", web, 30*time.Minute)))
		f.change = func(_ string, answer map[string]any) { change(answer) }
		got, err := c.GetContainerMetrics(t.Context(), "apps", web, time.Hour)
		require.ErrorIs(t, err, integration.ErrUnavailable, name)
		assert.Empty(t, got, name)
		assert.NotContains(t, err.Error(), "text-of-the-answer", name)
		assert.NotContains(t, err.Error(), "timed out", name)
	}

	f := newFakeDatadog(t)
	f.change = func(_ string, answer map[string]any) { answer["errors"] = "" }
	c, _ := f.start(now, "")
	require.NoError(t, c.CheckConnection(t.Context()), "no error is no error")
}

// Whichever request fails, nothing is returned as if it was complete.
func TestClient_FailsLater(t *testing.T) {
	calls := map[string]func(*Client, time.Duration) error{
		"metrics": func(c *Client, w time.Duration) error {
			return second(c.GetContainerMetrics(t.Context(), "apps", web, w))
		},
		"peak": func(c *Client, w time.Duration) error {
			return second(c.GetPeakPodMemory(t.Context(), "apps", web, w, 95))
		},
		"history": func(c *Client, w time.Duration) error {
			return second(c.GetContainerHistory(t.Context(), "apps", web, w, hour))
		},
		"chart": func(c *Client, w time.Duration) error {
			return second(c.GetUsageSeries(t.Context(), "apps", web, "app", metrics.ResourceTypeMemory, metrics.AggregationMax, w, false))
		},
		"scaling": func(c *Client, w time.Duration) error {
			return second(c.GetScalingSignals(t.Context(), "apps", web, w))
		},
		"safety": func(c *Client, w time.Duration) error {
			return second(c.GetSafetySignals(t.Context(), "apps", web, w))
		},
		"window": func(c *Client, w time.Duration) error {
			return second(c.GetWindowSignals(t.Context(), "apps", web, w, 2*w))
		},
	}
	for name, call := range calls {
		f := newFakeDatadog(t)
		f.raw = append(pods("one"), minutely(metricMemory, tagged("web-1"), constant(1)), minutely(metricCPU, tagged("web-1"), constant(1)),
			minutely(metricRestarts, tagged("web-1"), step(5*hour, 0, 1)), minutely(metricTerminated, tagged("web-1", tagReason, oomKilled), from(5*hour, constant(1))))
		c, server := f.start(now, "")
		require.NoError(t, call(c, 12*hour), name)
		all := len(server.Requests())
		require.Greater(t, all, 1, name)
		for failing := range all {
			sent := 0
			f.before = func(w http.ResponseWriter, _ *http.Request) bool {
				if sent++; sent != failing+1 {
					return false
				}
				refuse(w, http.StatusForbidden)
				return true
			}
			c, _ = f.start(now, "")
			require.ErrorIs(t, call(c, 12*hour), integration.ErrUnauthorized, "%s, request %d of %d", name, failing+1, all)
		}
		f.before = nil
		c, _ = f.start(now, "")
		require.Error(t, call(c, 0), "%s without a window", name)
	}
}

func TestClient_Clusters(t *testing.T) {
	usage := func(cluster string, v float64) raw {
		return raw{metricMemory, tagged("web-1", tagCluster, cluster), every(time.Minute, 2*time.Hour, now, constant(v))}
	}
	f := newFakeDatadog(t)
	f.raw = append(pods("one", "two"), usage("one", 100), usage("two", 900))
	c, _ := f.start(now, "")
	require.ErrorIs(t, c.CheckConnection(t.Context()), ErrSeveralClusters)
	for _, err := range []error{
		second(c.GetContainerMetrics(t.Context(), "apps", web, time.Hour)), second(c.GetLargestNodeMemory(t.Context(), "")),
		second(c.GetReplicas(t.Context(), "apps", web)), second(c.GetSafetySignals(t.Context(), "apps", web, time.Hour)),
	} {
		require.ErrorIs(t, err, ErrSeveralClusters)
	}
	in := web
	in.Cluster = "One"
	require.ErrorContains(t, second(c.GetContainerMetrics(t.Context(), "apps", in, time.Hour)), "clusterTag")

	c, _ = f.start(now, tagCluster)
	require.NoError(t, c.CheckConnection(t.Context()))
	got, err := c.GetContainerMetrics(t.Context(), "apps", in, time.Hour)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, int64(100), got[0].P95Memory.Value(), "only of its cluster")
	require.ErrorContains(t, second(c.GetContainerMetrics(t.Context(), "apps", web, time.Hour)), "a target cluster is required")
	f.asked()
	for _, cluster := range []string{"*", "a b", "one} by {host", "one,two", "one OR two", strings.Repeat("a", 190)} {
		in.Cluster = cluster
		require.Error(t, second(c.GetContainerMetrics(t.Context(), "apps", in, time.Hour)), cluster)
	}
	assert.Empty(t, f.asked())

	// One that has no name is another cluster.
	f = newFakeDatadog(t)
	f.raw = pods("one", "")
	c, _ = f.start(now, "")
	err = c.CheckConnection(t.Context())
	require.ErrorIs(t, err, ErrSeveralClusters)
	require.ErrorIs(t, err, ErrNoCluster)

	// A single one is only looked for once, but not before there is one.
	f = newFakeDatadog(t)
	c, _ = f.start(now, "")
	require.NoError(t, second(c.GetReplicas(t.Context(), "apps", web)))
	f.raw = pods("one")
	f.asked()
	for range 2 {
		require.NoError(t, second(c.GetReplicas(t.Context(), "apps", web)))
	}
	asked := f.asked()
	require.Len(t, asked, 5)
	assert.Contains(t, asked[4], "kube_cluster_name:one")
}

// Any number of clusters without a name look like one.
func TestClient_ClusterWithoutName(t *testing.T) {
	unnamed := func(metric string, v float64) raw {
		return minutely(metric, tagged("web-1", tagCluster, ""), constant(v))
	}
	for name, only := range map[string][]raw{
		"both metrics":   {unnamed(metricPods, 3), unnamed(metricMemory, 900)},
		"only of pods":   {unnamed(metricPods, 3)},
		"only of memory": {unnamed(metricMemory, 900)},
		"only of CPU":    {unnamed(metricCPU, 900)},
	} {
		f := newFakeDatadog(t)
		f.raw = only
		c, _ := f.start(now, "")
		for _, err := range []error{
			c.CheckConnection(t.Context()), second(c.GetContainerMetrics(t.Context(), "apps", web, hour)),
			second(c.GetSafetySignals(t.Context(), "apps", web, hour)), second(c.GetLargestNodeMemory(t.Context(), "")),
		} {
			require.ErrorIs(t, err, ErrNoCluster, name)
			require.ErrorContains(t, err, "no tag kube_cluster_name: set DD_CLUSTER_NAME", name)
		}
		c, _ = f.start(now, "cluster")
		err := c.CheckConnection(t.Context())
		require.ErrorIs(t, err, ErrNoCluster, name)
		require.ErrorContains(t, err, "no tag cluster: add it to the Agents", name)
	}
}

// Metrics can be excluded in Datadog, and those that are left still have several clusters.
func TestClient_ExcludedMetrics(t *testing.T) {
	for _, metric := range []string{metricPods, metricMemory, metricCPU} {
		f := newFakeDatadog(t)
		f.raw = []raw{minutely(metric, tagged("web-1"), constant(1)), minutely(metric, tagged("web-1", tagCluster, "two"), constant(9))}
		c, _ := f.start(now, "")
		require.ErrorIs(t, second(c.GetContainerMetrics(t.Context(), "apps", web, hour)), ErrSeveralClusters, metric)
	}

	f := newFakeDatadog(t)
	replicas := replicaMetrics[metrics.KindDeployment]
	f.raw = []raw{
		minutely(replicas, tagged("", tagCluster, "two"), constant(9)), minutely("kubernetes_state.node.memory_allocatable", map[string]string{tagCluster: "two"}, constant(64<<30)),
	}
	c, _ := f.start(now, "")
	got, err := c.GetReplicas(t.Context(), "apps", web)
	require.NoError(t, err)
	assert.Nil(t, got, "nobody knows from which cluster they are")
	memory, err := c.GetLargestNodeMemory(t.Context(), "")
	require.NoError(t, err)
	assert.Nil(t, memory)
}

// The first metrics of a new node can lack the name of the cluster.
func TestClient_NewNode(t *testing.T) {
	f := newFakeDatadog(t)
	f.raw = append(pods("one"), minutely(metricMemory, tagged("web-1"), constant(100)),
		minutely(metricMemory, tagged("web-2", tagCluster, ""), from(hour, until(hour-2*time.Minute, constant(900)))))
	c, _ := f.start(now, "")
	require.ErrorIs(t, second(c.GetContainerMetrics(t.Context(), "apps", web, 2*hour)), ErrNoCluster)

	c, _ = f.start(now, tagCluster)
	require.NoError(t, c.CheckConnection(t.Context()))
	in := web
	in.Cluster = "one"
	got, err := c.GetContainerMetrics(t.Context(), "apps", in, 2*hour)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, int64(100), got[0].P99Memory.Value())
}

// Metrics of a cluster that is gone are not those of the one that is there.
func TestClient_FormerClusters(t *testing.T) {
	usage := func(cluster string, v float64, f func(func(int64) float64) func(int64) float64) raw {
		return raw{metricMemory, tagged("web-1", tagCluster, cluster), every(5*time.Minute, 5*day, now, f(constant(v)))}
	}
	always := func(f func(int64) float64) func(int64) float64 { return f }
	gone := func(f func(int64) float64) func(int64) float64 { return until(3*day, f) }
	f := newFakeDatadog(t)
	f.raw = []raw{usage("one", 100, always), usage("two", 900, gone), usage("", 800, gone)}
	c, _ := f.start(now, "")
	got, err := c.GetContainerMetrics(t.Context(), "apps", web, 5*day)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, int64(100), got[0].P99Memory.Value())

	f.raw = []raw{usage("one", 100, gone), usage("two", 900, gone)}
	c, _ = f.start(now, "")
	require.ErrorIs(t, second(c.GetContainerMetrics(t.Context(), "apps", web, 5*day)), ErrSeveralClusters)

	f.raw = []raw{usage("one two", 100, always)}
	c, _ = f.start(now, "")
	require.ErrorContains(t, second(c.GetContainerMetrics(t.Context(), "apps", web, hour)), "can't be the value of a tag")
}

func TestClient_Workloads(t *testing.T) {
	f := newFakeDatadog(t)
	f.raw = pods("one")
	c, _ := f.start(now, "")
	for kind, tag := range map[string]string{
		metrics.KindDeployment: "kube_deployment", metrics.KindStatefulSet: "kube_stateful_set", metrics.KindDaemonSet: "kube_daemon_set",
	} {
		_, err := c.GetContainerMetrics(t.Context(), "apps", metrics.Workload{Kind: kind, Name: "web"}, time.Hour)
		require.NoError(t, err)
		asked := f.asked()
		assert.Contains(t, asked[len(asked)-1], "{kube_namespace:apps AND "+tag+":web AND kube_cluster_name:one}")
	}
	_, err := c.GetContainerMetrics(t.Context(), "apps", metrics.WorkloadOf("Rollout", metrics.PodsByReplicaSet, "", "web", "api"), time.Hour)
	require.NoError(t, err)
	asked := f.asked()
	assert.Contains(t, asked[len(asked)-1], "{kube_namespace:apps AND kube_argo_rollout IN (api,web) AND kube_cluster_name:one}")
	for name, w := range map[string]metrics.Workload{
		"cron job":     {Kind: "CronJob", Name: "web", Pods: metrics.PodsByJob},
		"another kind": {Kind: "Web", Name: "web", Pods: metrics.PodsByItself},
		"too long":     {Kind: metrics.KindDeployment, Name: strings.Repeat("a", 190)},
	} {
		_, err := c.GetContainerMetrics(t.Context(), "apps", w, time.Hour)
		require.ErrorIs(t, err, metrics.ErrNotSupported, name)
	}
	_, err = c.GetContainerMetrics(t.Context(), "apps", metrics.Workload{Kind: metrics.KindDeployment, Name: "a*"}, time.Hour)
	require.ErrorContains(t, err, "invalid workload name")
	_, err = c.GetWorkloadState(t.Context(), "apps", web)
	require.ErrorIs(t, err, metrics.ErrNotSupported)
	assert.Empty(t, f.asked())
}

func TestClient_MissingTags(t *testing.T) {
	f := newFakeDatadog(t)
	f.raw = append(pods("one"), raw{metricMemory, tagged("web-1", tagContainer, ""), every(time.Minute, 2*time.Hour, now, constant(5))})
	c, _ := f.start(now, "")
	_, err := c.GetContainerMetrics(t.Context(), "apps", web, time.Hour)
	require.ErrorContains(t, err, "no tag kube_container_name")
	require.NotErrorIs(t, err, metrics.ErrNotSupported)
	_, err = c.GetSafetySignals(t.Context(), "apps", web, time.Hour)
	require.Error(t, err)
}

func TestTimeseriesQuery(t *testing.T) {
	f := newFakeDatadog(t)
	c, server := f.start(now, "")
	_, err := c.usageOf(t.Context(), "kube_namespace:apps", time.Hour, analysisStep)
	require.NoError(t, err)
	sent := server.Requests()
	require.Len(t, sent, 1)
	want := `{"data": {"type": "timeseries_request", "attributes": {
		"from": 1772597100000, "to": 1772600700000, "interval": 300000,
		"queries": [
			{"data_source": "metrics", "name": "q0", "query": "max:kubernetes.cpu.usage.total{kube_namespace:apps} by {kube_container_name}.rollup(max, 300).fill(null)"},
			{"data_source": "metrics", "name": "q1", "query": "max:kubernetes.memory.working_set{kube_namespace:apps} by {kube_container_name}.rollup(max, 300).fill(null)"}
		],
		"formulas": [{"formula": "q0"}, {"formula": "q1"}]
	}}}`
	assert.JSONEq(t, want, string(sent[0].Body))
	assert.True(t, json.Valid(sent[0].Body))
	assert.Equal(t, testAPI, sent[0].Header.Get("DD-API-KEY"))
	assert.Equal(t, testApp, sent[0].Header.Get("DD-APPLICATION-KEY"))
	assert.Empty(t, sent[0].URL.RawQuery, "the keys are never in the address")
}
