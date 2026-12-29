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
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

const mib = 1 << 20

var (
	exampleAPI  = metrics.Workload{Kind: metrics.KindDeployment, Name: "example-api"}
	shopRollout = metrics.Workload{Kind: "Rollout", Name: "shop", Pods: metrics.PodsByReplicaSet}
)

// naming is how a preset's metrics are stored.
type naming struct {
	preset string
	// container returns the resource and data point attributes of a container.
	container func(namespace, workload, pod, container string) (resource, attributes attrs)
	cpu, mem  string
	replicas  string
}

func otelNaming(preset string) naming {
	return naming{
		preset: preset,
		container: func(namespace, workload, pod, container string) (attrs, attrs) {
			return attrs{
				"k8s.namespace.name": namespace, "k8s.deployment.name": workload,
				"k8s.pod.name": pod, "k8s.container.name": container,
			}, nil
		},
		cpu: "container.cpu.time", mem: "container.memory.working_set", replicas: "k8s.deployment.desired",
	}
}

var namings = []naming{
	otelNaming(PresetOTel),
	otelNaming(PresetSigNoz),
	{
		preset: PresetPrometheusNames,
		container: func(namespace, _, pod, container string) (attrs, attrs) {
			return attrs{"service.name": "cadvisor"}, attrs{"namespace": namespace, "pod": pod, "container": container}
		},
		cpu: "container_cpu_usage_seconds_total", mem: "container_memory_working_set_bytes",
		replicas: "kube_deployment_spec_replicas",
	},
}

// usage returns samples of a container using a constant number of cores and
// a constant amount of memory.
func (n naming) usage(namespace, workload, pod, container string, cores, bytes float64, window time.Duration) []sample {
	resource, attributes := n.container(namespace, workload, pod, container)
	var out []sample
	everyScrape(window, func(at time.Time, seconds float64) {
		out = append(out,
			sample{n.cpu, resource, attributes, at, 1000 + cores*seconds, cumulative},
			sample{n.mem, resource, attributes, at, bytes, 0})
	})
	return out
}

func forEachPreset(t *testing.T, f func(t *testing.T, n naming, database string)) {
	for _, s := range schemas {
		for _, n := range namings {
			if (s.name == signoz.name) != (n.preset == PresetSigNoz) {
				continue
			}
			t.Run(s.name+"/"+n.preset, func(t *testing.T) { f(t, n, newDatabase(t, s)) })
		}
	}
}

func TestContainerMetrics(t *testing.T) {
	forEachPreset(t, func(t *testing.T, n naming, database string) {
		window := time.Hour
		insert(t, database, slices.Concat(
			n.usage("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app", 0.25, 100*mib, window),
			n.usage("apps", "example-api", "example-api-5d4f8c7b9-hjklm", "app", 0.5, 80*mib, window),
			n.usage("apps", "example-api", "example-api-5d4f8c7b9-hjklm", "proxy", 0.01, 20*mib, window),
			// None of these belong to the workload.
			n.usage("apps", "example-api-canary", "example-api-canary-5d4f8c7b9-bcdfg", "app", 4, 900*mib, window),
			n.usage("other", "example-api", "example-api-5d4f8c7b9-bcdfg", "app", 4, 900*mib, window),
			n.usage("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "", 4, 900*mib, window),
		))
		c := newTestClient(t, Config{Database: database, Preset: n.preset})

		got, err := c.GetContainerMetrics(t.Context(), "apps", exampleAPI, window)
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, "app", got[0].ContainerName)
		assert.InDelta(t, 500, got[0].P95CPU.MilliValue(), 1, "the busiest pod's CPU")
		assert.InDelta(t, 500, got[0].P99CPU.MilliValue(), 1)
		assert.EqualValues(t, 100*mib, got[0].P95Memory.Value(), "the busiest pod's memory")
		assert.EqualValues(t, 100*mib, got[0].P99Memory.Value())
		assert.Equal(t, "proxy", got[1].ContainerName)
		assert.InDelta(t, 10, got[1].P95CPU.MilliValue(), 1)

		got, err = c.GetContainerMetrics(t.Context(), "apps", metrics.Workload{Kind: metrics.KindDeployment, Name: "absent"}, window)
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

// quantile is PromQL's quantile_over_time.
func quantile(q float64, values []float64) float64 {
	values = slices.Sorted(slices.Values(values))
	rank := q * float64(len(values)-1)
	lower := int(math.Floor(rank))
	upper := min(lower+1, len(values)-1)
	weight := rank - math.Floor(rank)
	return values[lower]*(1-weight) + values[upper]*weight
}

func TestPercentilesMatchPromQL(t *testing.T) {
	forEachPreset(t, func(t *testing.T, n naming, database string) {
		window := 6 * time.Hour
		resource, attributes := n.container("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app")
		memoryAt := func(at time.Time) float64 {
			return math.Round((100 + 50*math.Sin(float64(at.Unix())/3000)) * mib)
		}
		var samples []sample
		// Scraped at every minute and 7 seconds.
		for at := testNow.Add(-window - 13*time.Second - 5*time.Minute); !at.After(testNow); at = at.Add(time.Minute) {
			samples = append(samples, sample{n.mem, resource, attributes, at, memoryAt(at), 0})
		}
		insert(t, database, samples)

		var want []float64
		end := testNow.Truncate(5 * time.Minute)
		for ts := end.Add(5*time.Minute - window); !ts.After(end); ts = ts.Add(5 * time.Minute) {
			for at := samples[len(samples)-1].at; ; at = at.Add(-time.Minute) {
				if !at.After(ts) {
					want = append(want, memoryAt(at))
					break
				}
			}
		}
		require.Len(t, want, 72)

		c := newTestClient(t, Config{Database: database, Preset: n.preset})
		got, err := c.GetContainerMetrics(t.Context(), "apps", exampleAPI, window)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.InDelta(t, quantile(0.95, want), got[0].P95Memory.AsApproximateFloat64(), 1)
		assert.InDelta(t, quantile(0.99, want), got[0].P99Memory.AsApproximateFloat64(), 1)
		assert.Nil(t, got[0].P95CPU, "no CPU samples is unknown, not zero")

		for _, percentile := range []int32{50, 90, 100} {
			peak, err := c.GetPeakPodMemory(t.Context(), "apps", exampleAPI, window, percentile)
			require.NoError(t, err)
			require.Contains(t, peak, "app")
			assert.InDelta(t, quantile(float64(percentile)/100, want), peak["app"].AsApproximateFloat64(), 1, percentile)
		}
		_, err = c.GetPeakPodMemory(t.Context(), "apps", exampleAPI, window, 49)
		assert.ErrorContains(t, err, "must be between 50 and 100")
	})
}

func TestCPUUsage(t *testing.T) {
	n := namings[0]
	resource, _ := n.container("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app")
	window := time.Hour
	for name, tc := range map[string]struct {
		samples func(at time.Time, seconds float64) []sample
		want    *float64 // cores, at every step
	}{
		"counter reset": {
			func(at time.Time, s float64) []sample {
				// The container restarts every 20 minutes.
				return []sample{{n.cpu, resource, nil, at, 0.4 * math.Mod(s, 1200), cumulative}}
			}, new(0.4),
		},
		"usage gauge": {
			func(at time.Time, _ float64) []sample {
				return []sample{{"container.cpu.usage", resource, nil, at, 0.3, 0}}
			}, new(0.3),
		},
		"counter preferred over the gauge": {
			func(at time.Time, s float64) []sample {
				return []sample{
					{"container.cpu.usage", resource, nil, at, 0.3, 0},
					{n.cpu, resource, nil, at, 0.4 * s, cumulative},
				}
			}, new(0.4),
		},
		"duplicate series": {
			func(at time.Time, s float64) []sample {
				return []sample{
					{n.cpu, resource, nil, at, 0.4 * s, cumulative},
					{n.cpu, resource.with(attrs{"container.id": "b"}), nil, at, 0.4*s + 500, cumulative},
				}
			}, new(0.4),
		},
		"delta temporality": {
			func(at time.Time, _ float64) []sample {
				return []sample{{n.cpu, resource, nil, at, 12, delta}}
			}, nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			database := newDatabase(t, schemas[0])
			var samples []sample
			everyScrape(window+10*time.Minute, func(at time.Time, s float64) { samples = append(samples, tc.samples(at, s)...) })
			insert(t, database, samples)
			c := newTestClient(t, Config{Database: database})

			history, err := c.GetContainerHistory(t.Context(), "apps", exampleAPI, window, 5*time.Minute)
			require.NoError(t, err)
			if tc.want == nil {
				assert.Empty(t, history["app"].CPU)
				return
			}
			require.Len(t, history["app"].CPU, 13)
			for _, p := range history["app"].CPU {
				// A reset loses the usage of one scrape interval, 30s of the
				// 270s between the first and the last sample.
				assert.InDelta(t, *tc.want, p.Value, *tc.want*30/270+1e-9)
			}
		})
	}
}

// The prometheus receiver ends a series with a data point of value 0.
func TestStaleMarkers(t *testing.T) {
	forEachPreset(t, func(t *testing.T, n naming, database string) {
		resource, attributes := n.container("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app")
		end := testNow.Truncate(5 * time.Minute)
		samples := make([]sample, 0, 183)
		for i := range 60 {
			at := end.Add(time.Duration(i-80) * time.Minute)
			samples = append(samples,
				sample{metric: n.cpu, resource: resource, attributes: attributes, at: at, value: 60 * float64(i), temporality: cumulative},
				sample{metric: n.mem, resource: resource, attributes: attributes, at: at, value: 100 * mib},
				sample{metric: n.replicas, resource: resource, attributes: attributes.with(attrs{"deployment": "example-api"}), at: at.Add(20 * time.Minute), value: 3})
		}
		stale := end.Add(-20*time.Minute - 30*time.Second)
		samples = append(samples,
			sample{metric: n.cpu, resource: resource, attributes: attributes, at: stale, value: math.NaN(), temporality: cumulative},
			sample{metric: n.mem, resource: resource, attributes: attributes, at: stale, value: math.NaN()},
			sample{metric: n.replicas, resource: resource, attributes: attributes.with(attrs{"deployment": "example-api"}), at: end, value: math.NaN()})
		insert(t, database, samples)

		c := newTestClient(t, Config{Database: database, Preset: n.preset})
		history, err := c.GetContainerHistory(t.Context(), "apps", exampleAPI, 90*time.Minute, 5*time.Minute)
		require.NoError(t, err)
		for _, p := range history["app"].CPU {
			assert.InDelta(t, 1, p.Value, 0.3, "not a counter reset")
		}
		memory := history["app"].Memory
		require.NotEmpty(t, memory)
		for _, p := range memory {
			assert.InDelta(t, 100*mib, p.Value, 1)
		}
		assert.Equal(t, end.Add(-25*time.Minute).Unix(), memory[len(memory)-1].Timestamp, "no value after the series ended")

		replicas, err := c.GetReplicas(t.Context(), "apps", exampleAPI)
		require.NoError(t, err)
		require.NotNil(t, replicas)
		assert.EqualValues(t, 3, *replicas)
	})
}

// TestCPURateMatchesPromQL pins values Prometheus returns for rate(...[5m])
// on the same samples, including how it extrapolates.
func TestCPURateMatchesPromQL(t *testing.T) {
	n := namings[0]
	resource, _ := n.container("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app")
	at := testNow.Truncate(5 * time.Minute)
	for name, tc := range map[string]struct {
		values []float64 // every 30s, the last one 30s before the step
		want   float64
	}{
		"new counter starts at zero":  {[]float64{0, 12}, 0.08},
		"half an interval before it":  {[]float64{100, 112}, 0.1},
		"reset":                       {[]float64{10, 20, 5, 15}, 0.125},
		"counter covers the lookback": {[]float64{50, 53, 56, 59, 62, 65, 68, 71, 74, 77}, 0.1},
	} {
		t.Run(name, func(t *testing.T) {
			database := newDatabase(t, schemas[0])
			var samples []sample
			for i, v := range tc.values {
				age := time.Duration(len(tc.values)-i) * 30 * time.Second
				samples = append(samples, sample{n.cpu, resource, nil, at.Add(-age), v, cumulative})
			}
			insert(t, database, samples)
			history, err := newTestClient(t, Config{Database: database}).GetContainerHistory(t.Context(), "apps", exampleAPI, time.Hour, 5*time.Minute)
			require.NoError(t, err)
			require.NotEmpty(t, history["app"].CPU)
			got := history["app"].CPU[len(history["app"].CPU)-1]
			assert.Equal(t, at.Unix(), got.Timestamp)
			assert.InDelta(t, tc.want, got.Value, 1e-9)
		})
	}
}

func TestOTelWorkloadMatch(t *testing.T) {
	n := namings[0]
	container := func(more attrs) attrs {
		return attrs{"k8s.namespace.name": "apps", "k8s.container.name": "app"}.with(more)
	}
	for name, tc := range map[string]struct {
		workload metrics.Workload
		resource attrs
		want     bool
	}{
		"owner attribute": {exampleAPI, container(attrs{"k8s.deployment.name": "example-api", "k8s.pod.name": "renamed"}), true},
		"pod name":        {exampleAPI, container(attrs{"k8s.pod.name": "example-api-5d4f8c7b9-bcdfg"}), true},
		"owned by another workload with a matching name": {
			exampleAPI, container(attrs{"k8s.daemonset.name": "example-api-5d4f8c7b9", "k8s.pod.name": "example-api-5d4f8c7b9-bcdfg"}), false,
		},
		"stateful set": {
			metrics.Workload{Kind: metrics.KindStatefulSet, Name: "db"}, container(attrs{"k8s.statefulset.name": "db", "k8s.pod.name": "db-0"}), true,
		},
		"stateful set by pod name": {
			metrics.Workload{Kind: metrics.KindStatefulSet, Name: "db"}, container(attrs{"k8s.pod.name": "db-0"}), true,
		},
		"daemon set": {
			metrics.Workload{Kind: metrics.KindDaemonSet, Name: "agent"}, container(attrs{"k8s.daemonset.name": "agent", "k8s.pod.name": "agent-bcdfg"}), true,
		},
		"another kind with the same name": {
			metrics.Workload{Kind: metrics.KindStatefulSet, Name: "example-api"}, container(attrs{"k8s.deployment.name": "example-api", "k8s.pod.name": "example-api-0"}), false,
		},
		"rollout": {shopRollout, container(attrs{"k8s.replicaset.name": "shop-bccd7f458", "k8s.pod.name": "shop-bccd7f458-9rjk4"}), true},
		"deployment with the name of the rollout": {
			shopRollout, container(attrs{"k8s.deployment.name": "shop", "k8s.pod.name": "shop-545b4ddc9c-ntwn5"}), false,
		},
		"scaled job with the name of the rollout": {
			shopRollout, container(attrs{"k8s.job.name": "shop-dg2dr", "k8s.pod.name": "shop-dg2dr-wc824"}), false,
		},
		"cron job": {
			metrics.Workload{Kind: "CronJob", Name: "report", Pods: metrics.PodsByJob},
			container(attrs{"k8s.cronjob.name": "report", "k8s.job.name": "report-29976339", "k8s.pod.name": "report-29976339-skscq"}), true,
		},
		"cron job without its attribute": {
			metrics.Workload{Kind: "CronJob", Name: "report", Pods: metrics.PodsByJob},
			container(attrs{"k8s.job.name": "report-29976339", "k8s.pod.name": "report-29976339-skscq"}), true,
		},
		"scaled job": {
			metrics.Workload{Kind: "ScaledJob", Name: "worker", Pods: metrics.PodsByJob},
			container(attrs{"k8s.job.name": "worker-dg2dr", "k8s.pod.name": "worker-dg2dr-wc824"}), true,
		},
		"job": {
			metrics.Workload{Kind: "Job", Name: "import", Pods: metrics.PodsByItself},
			container(attrs{"k8s.job.name": "import", "k8s.pod.name": "import-sb4nd"}), true,
		},
		"another job with a matching pod name": {
			metrics.Workload{Kind: "Job", Name: "import", Pods: metrics.PodsByItself},
			container(attrs{"k8s.job.name": "import-sb4nd", "k8s.pod.name": "import-sb4nd"}), false,
		},
		"pods of a resource": {
			metrics.Workload{Kind: "Cluster", Name: "pg", Pods: metrics.PodsByItself}, container(attrs{"k8s.pod.name": "pg-1"}), true,
		},
		"stateful set with the name of the resource": {
			metrics.Workload{Kind: "Cluster", Name: "pg", Pods: metrics.PodsByItself},
			container(attrs{"k8s.statefulset.name": "pg", "k8s.pod.name": "pg-1"}), false,
		},
		"one of several stateful sets": {
			metrics.WorkloadOf(metrics.KindStatefulSet, "", "", "chi-0", "chi-1"),
			container(attrs{"k8s.statefulset.name": "chi-1", "k8s.pod.name": "chi-1-0"}), true,
		},
		"stateful set that is not one of them": {
			metrics.WorkloadOf(metrics.KindStatefulSet, "", "", "chi-0", "chi-1"),
			container(attrs{"k8s.statefulset.name": "chi-2", "k8s.pod.name": "chi-2-0"}), false,
		},
		"dots are not wildcards": {
			metrics.Workload{Kind: metrics.KindStatefulSet, Name: "db.main"}, container(attrs{"k8s.pod.name": "dbxmain-0"}), false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			database := newDatabase(t, schemas[0])
			insert(t, database, []sample{{n.mem, tc.resource, nil, testNow.Add(-6 * time.Minute), 100 * mib, 0}})
			got, err := newTestClient(t, Config{Database: database}).GetContainerMetrics(t.Context(), "apps", tc.workload, time.Hour)
			require.NoError(t, err)
			assert.Equal(t, tc.want, len(got) == 1)
		})
	}

	t.Run("working set as a sum", func(t *testing.T) {
		database := newDatabase(t, schemas[0])
		resource, _ := n.container("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app")
		insert(t, database, []sample{{n.mem, resource, nil, testNow.Add(-6 * time.Minute), 100 * mib, cumulative}})
		got, err := newTestClient(t, Config{Database: database}).GetContainerMetrics(t.Context(), "apps", exampleAPI, time.Hour)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.EqualValues(t, 100*mib, got[0].P95Memory.Value())
	})
}

func TestClusterAttribute(t *testing.T) {
	forEachPreset(t, func(t *testing.T, n naming, database string) {
		// Values survive as they are, whatever they contain.
		clusters := []string{"cluster-a", `it's "b"\n` + "\t\\"}
		resource, attributes := n.container("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app")
		at := testNow.Add(-6 * time.Minute)
		insert(t, database, []sample{
			{n.mem, resource.with(attrs{"k8s.cluster.name": clusters[0]}), attributes, at, 100 * mib, 0},
			{n.mem, resource, attrs{"k8s.cluster.name": clusters[1]}.with(attributes), at, 200 * mib, 0},
			{n.mem, resource, attributes, at, 900 * mib, 0},
			{n.replicas, attrs{"k8s.namespace.name": "apps", "k8s.deployment.name": "example-api", "k8s.cluster.name": clusters[0]},
				attrs{"namespace": "apps", "deployment": "example-api"}, testNow.Add(-time.Minute), 3, 0},
		})
		c := newTestClient(t, Config{Database: database, Preset: n.preset, ClusterAttribute: "k8s.cluster.name"})
		for i, cluster := range clusters {
			w := metrics.Workload{Kind: exampleAPI.Kind, Name: exampleAPI.Name, Cluster: cluster}
			got, err := c.GetContainerMetrics(t.Context(), "apps", w, time.Hour)
			require.NoError(t, err)
			require.Len(t, got, 1, cluster)
			assert.EqualValues(t, (i+1)*100*mib, got[0].P95Memory.Value())

			replicas, err := c.GetReplicas(t.Context(), "apps", w)
			require.NoError(t, err)
			assert.Equal(t, i == 0, replicas != nil)
		}

		_, err := c.GetContainerMetrics(t.Context(), "apps", exampleAPI, time.Hour)
		assert.ErrorContains(t, err, "a target cluster is required when the Atelier sets metricsSource.clickhouse.clusterAttribute (k8s.cluster.name)")
		c.config.ClusterAttribute = ""
		_, err = c.GetReplicas(t.Context(), "apps", metrics.Workload{Kind: exampleAPI.Kind, Name: exampleAPI.Name, Cluster: "cluster-a"})
		assert.ErrorContains(t, err, "sets no metricsSource.clickhouse.clusterAttribute")
	})
}

func TestUsageSeries(t *testing.T) {
	forEachPreset(t, func(t *testing.T, n naming, database string) {
		window := time.Hour
		first := n.usage("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app", 0.2, 100*mib, window+10*time.Minute)
		second := n.usage("apps", "example-api", "example-api-5d4f8c7b9-hjklm", "app", 0.6, 300*mib, 20*time.Minute)
		// Both pods have no samples from 40 to 30 minutes ago.
		first = slices.DeleteFunc(first, func(s sample) bool {
			age := testNow.Sub(s.at)
			return age < 40*time.Minute && age > 30*time.Minute
		})
		insert(t, database, slices.Concat(first, second))
		c := newTestClient(t, Config{Database: database, Preset: n.preset})

		for agg, want := range map[string]struct{ cpu, mem float64 }{
			metrics.AggregationMax: {0.6, 300},
			metrics.AggregationAvg: {0.4, 200},
			metrics.AggregationSum: {0.8, 400},
		} {
			cpu, err := c.GetUsageSeries(t.Context(), "apps", exampleAPI, "app", metrics.ResourceTypeCPU, agg, window, true)
			require.NoError(t, err)
			mem, err := c.GetUsageSeries(t.Context(), "apps", exampleAPI, "app", metrics.ResourceTypeMemory, agg, window, false)
			require.NoError(t, err)

			assert.Equal(t, agg, cpu.Aggregation)
			assert.Equal(t, 18*time.Second, cpu.Step)
			require.Len(t, cpu.Points, 201)
			require.Len(t, cpu.PodCount, 201)
			require.Len(t, mem.Points, 201)
			assert.Nil(t, mem.PodCount)

			last := cpu.Points[200]
			assert.LessOrEqual(t, last.Timestamp, testNow.Unix())
			assert.InDelta(t, want.cpu, *last.Value, 1e-6)
			assert.InDelta(t, want.mem, *mem.Points[200].Value, 1e-6)
			assert.EqualValues(t, 2, cpu.PodCount[200].Value)

			assert.InDelta(t, 0.2, *cpu.Points[0].Value, 1e-6)
			assert.EqualValues(t, 1, cpu.PodCount[0].Value)

			var gaps int
			for i, p := range cpu.Points {
				if p.Value == nil {
					gaps++
					assert.Zero(t, cpu.PodCount[i].Value)
				}
			}
			// The gap less the lookback, plus one scrape interval on either
			// side in which the lookback has a single sample.
			assert.InDelta(t, (10-5+1)*60/18, gaps, 1)
		}

		series, err := c.GetUsageSeries(t.Context(), "apps", exampleAPI, "absent", metrics.ResourceTypeCPU, metrics.AggregationMax, window, true)
		require.NoError(t, err)
		assert.Empty(t, series.Points)
		assert.Equal(t, "No cpu samples of container absent of Deployment apps/example-api in the last 1h0m0s.", series.Reason)

		points, err := c.GetTimeSeriesMetrics(t.Context(), "apps", exampleAPI, "app", metrics.ResourceTypeMemory, window)
		require.NoError(t, err)
		require.NotEmpty(t, points)
		assert.Less(t, len(points), 201, "steps without samples are left out")
		assert.InDelta(t, 300, points[len(points)-1].Value, 1e-6)
	})
}

func TestReplicas(t *testing.T) {
	kinds := map[string]struct{ otel, ksm, label string }{
		metrics.KindDeployment:  {"k8s.deployment.desired", "kube_deployment_spec_replicas", "deployment"},
		metrics.KindStatefulSet: {"k8s.statefulset.desired_pods", "kube_statefulset_replicas", "statefulset"},
		metrics.KindDaemonSet:   {"k8s.daemonset.desired_scheduled_nodes", "kube_daemonset_status_desired_number_scheduled", "daemonset"},
	}
	forEachPreset(t, func(t *testing.T, n naming, database string) {
		var samples []sample
		for _, k := range kinds {
			add := func(name string, age time.Duration, value float64) {
				if n.preset != PresetPrometheusNames {
					samples = append(samples, sample{k.otel, attrs{"k8s.namespace.name": "apps", "k8s." + k.label + ".name": name}, nil, testNow.Add(-age), value, 0})
				} else {
					samples = append(samples, sample{k.ksm, nil, attrs{"namespace": "apps", k.label: name}, testNow.Add(-age), value, 0})
				}
			}
			add("scaled", 3*time.Minute, 2)
			add("scaled", time.Minute, 5)
			add("stopped", time.Minute, 0)
			add("deleted", 15*time.Minute, 5)
		}
		for i := range samples {
			if samples[i].resource == nil {
				samples[i].resource = attrs{}
			}
		}
		insert(t, database, samples)
		c := newTestClient(t, Config{Database: database, Preset: n.preset})
		for kind := range kinds {
			for name, want := range map[string]*int32{"scaled": new(int32(5)), "stopped": new(int32(0)), "deleted": nil, "absent": nil} {
				got, err := c.GetReplicas(t.Context(), "apps", metrics.Workload{Kind: kind, Name: name})
				require.NoError(t, err)
				assert.Equal(t, want, got, "%s %s", kind, name)
			}
		}
	})
}

func TestInvalidTargets(t *testing.T) {
	c := newTestClient(t, Config{URL: "http://127.0.0.1:1"})
	for _, w := range []metrics.Workload{
		{Kind: metrics.KindDeployment, Name: "x' OR 1=1 --"},
		{Kind: "CronJob", Name: "example-api"},
		{Kind: metrics.KindDeployment},
	} {
		_, err := c.GetContainerMetrics(t.Context(), "apps", w, time.Hour)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "refused", "nothing is sent")
	}
	_, err := c.GetUsageSeries(t.Context(), "apps", exampleAPI, "app", "disk", metrics.AggregationMax, time.Hour, false)
	assert.ErrorContains(t, err, "unsupported resource type")
	_, err = c.GetUsageSeries(t.Context(), "apps", exampleAPI, "app", metrics.ResourceTypeCPU, "min", time.Hour, false)
	assert.ErrorContains(t, err, "unsupported aggregation")
	_, err = c.GetUsageSeries(t.Context(), "apps", exampleAPI, "", metrics.ResourceTypeCPU, metrics.AggregationMax, time.Hour, false)
	assert.ErrorContains(t, err, "container name is required")
	_, err = c.GetUsageSeries(t.Context(), "apps", exampleAPI, "app", metrics.ResourceTypeCPU, metrics.AggregationMax, 0, false)
	assert.ErrorContains(t, err, "window must be positive")
	_, err = c.GetContainerHistory(t.Context(), "apps", exampleAPI, 30*24*time.Hour, time.Second)
	assert.ErrorContains(t, err, "yields more than")
	_, err = c.GetContainerHistory(t.Context(), "apps", exampleAPI, time.Hour, 0)
	assert.ErrorContains(t, err, "step at least 1s")
}

func TestQueryOverrides(t *testing.T) {
	database := newDatabase(t, schemas[0])
	execSQL(t, "CREATE TABLE "+database+".samples (ns String, app String, pod String, c String, metric String, t DateTime, v Float64) ENGINE = MergeTree ORDER BY t", nil)
	at := testNow.Add(-6 * time.Minute).Unix()
	execSQL(t, fmt.Sprintf("INSERT INTO %s.samples VALUES ('apps', 'example-api', 'a', 'app', 'memory_bytes', %d, 1000), ('apps', 'other', 'b', 'app', 'memory_bytes', %d, 9000)", database, at, at), nil)

	t.Run("samples from another table", func(t *testing.T) {
		c := newTestClient(t, Config{Database: database, Queries: map[string]string{queryUsageSamples: `
			SELECT c AS container, pod, 1 AS series, metric, toUnixTimestamp(t) AS t, v
			FROM {{.Database}}.samples AS s
			WHERE ns = {namespace:String} AND app = {workload:String} AND s.t > toDateTime({start:UInt32}) -- all`}})
		got, err := c.GetContainerMetrics(t.Context(), "apps", exampleAPI, time.Hour)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.EqualValues(t, 1000, got[0].P95Memory.Value())
		require.NoError(t, c.CheckConnection(t.Context()))
	})
	t.Run("one query", func(t *testing.T) {
		c := newTestClient(t, Config{Database: database, Queries: map[string]string{queryReplicas: "SELECT 7 AS value, 'x' AS ignored;\n"}})
		got, err := c.GetReplicas(t.Context(), "apps", exampleAPI)
		require.NoError(t, err)
		assert.Equal(t, new(int32(7)), got)
	})
	t.Run("missing column", func(t *testing.T) {
		c := newTestClient(t, Config{Database: database, Queries: map[string]string{queryReplicas: "SELECT 7 AS replicas"}})
		_, err := c.GetReplicas(t.Context(), "apps", exampleAPI)
		assert.EqualError(t, err, `ClickHouse query replicas: the result has no column "value" (required: value)`)
	})
	t.Run("wrong type", func(t *testing.T) {
		c := newTestClient(t, Config{Database: database, Queries: map[string]string{queryReplicas: "SELECT 'many' AS value"}})
		_, err := c.GetReplicas(t.Context(), "apps", exampleAPI)
		assert.ErrorContains(t, err, `ClickHouse query replicas returned an unexpected row: "many" is not a number`)
	})
	t.Run("writes are refused", func(t *testing.T) {
		for _, q := range []string{"DROP TABLE " + database + ".samples", "INSERT INTO " + database + ".samples SELECT * FROM " + database + ".samples"} {
			c := newTestClient(t, Config{Database: database, Queries: map[string]string{queryReplicas: q}})
			_, err := c.GetReplicas(t.Context(), "apps", exampleAPI)
			require.Error(t, err)
		}
		assert.Equal(t, "2\n", execSQL(t, "SELECT count() FROM "+database+".samples", nil))
	})
	t.Run("too many rows", func(t *testing.T) {
		c := newTestClient(t, Config{Database: database, Queries: map[string]string{queryReplicas: "SELECT number AS value FROM numbers(5000000)"}})
		_, err := c.GetReplicas(t.Context(), "apps", exampleAPI)
		assert.ErrorContains(t, err, "Code: 396")
	})
	t.Run("time limit", func(t *testing.T) {
		c := newTestClient(t, Config{Database: database, MaxExecutionTime: time.Second, Queries: map[string]string{queryReplicas: "SELECT max(sipHash64(number)) AS value FROM numbers(1000000000000)"}})
		_, err := c.GetReplicas(t.Context(), "apps", exampleAPI)
		assert.ErrorContains(t, err, "Code: 159")
	})
}

func TestCheckConnection(t *testing.T) {
	database := newDatabase(t, schemas[0])
	require.NoError(t, newTestClient(t, Config{Database: database}).CheckConnection(t.Context()))

	err := newTestClient(t, Config{Database: "absent"}).CheckConnection(t.Context())
	assert.ErrorContains(t, err, "failed to connect to ClickHouse: ClickHouse query containerUsage failed: HTTP 404")
	assert.ErrorContains(t, err, "UNKNOWN_DATABASE")

	user := strings.ReplaceAll(database, "test", "reader")
	execSQL(t, "CREATE USER "+user+" IDENTIFIED BY 'pass:w@rd'", nil)
	t.Cleanup(func() { execSQL(t, "DROP USER "+user, nil) })
	cfg := Config{Database: database, Username: user, Password: "pass:w@rd"}
	assert.ErrorContains(t, newTestClient(t, cfg).CheckConnection(t.Context()), "ACCESS_DENIED")
	for _, table := range []string{defaultGaugeTable, defaultSumTable} {
		execSQL(t, "GRANT SELECT ON "+database+"."+table+" TO "+user, nil)
	}
	assert.NoError(t, newTestClient(t, cfg).CheckConnection(t.Context()), "SELECT on the two tables is enough")
	execSQL(t, "ALTER USER "+user+" SETTINGS readonly = 2", nil)
	assert.NoError(t, newTestClient(t, cfg).CheckConnection(t.Context()))
	fleet, err := newTestClient(t, cfg).GetFleetSeries(t.Context(), fleetHours(1, 1))
	require.NoError(t, err)
	assert.Empty(t, fleet.Errors, "sending a table along needs no other grant")
	execSQL(t, "ALTER USER "+user+" SETTINGS readonly = 1", nil)
	assert.ErrorContains(t, newTestClient(t, cfg).CheckConnection(t.Context()), "Cannot modify", "the client needs readonly = 2 to set its limits")
	execSQL(t, "ALTER USER "+user+" SETTINGS readonly = 2", nil)

	cfg.Password = "wrong"
	assert.ErrorContains(t, newTestClient(t, cfg).CheckConnection(t.Context()), "AUTHENTICATION_FAILED")
}

// TestSigNozGrants checks that the documented grants are enough to read
// SigNoz's Distributed tables.
func TestSigNozGrants(t *testing.T) {
	database := newDatabase(t, signoz)
	user := strings.ReplaceAll(database, "test", "reader")
	execSQL(t, "CREATE USER "+user+" SETTINGS readonly = 2", nil)
	t.Cleanup(func() { execSQL(t, "DROP USER "+user, nil) })
	// Reading a Distributed table also needs SELECT on the table behind it.
	for _, table := range []string{defaultSamplesTable, defaultTimeSeriesTable, "samples_v4", "time_series_v4"} {
		execSQL(t, "GRANT SELECT ON "+database+"."+table+" TO "+user, nil)
	}
	c := newTestClient(t, Config{Database: database, Preset: PresetSigNoz, Username: user})
	require.NoError(t, c.CheckConnection(t.Context()))
	_, err := c.GetWorkloadState(t.Context(), "apps", exampleAPI)
	require.NoError(t, err)
	fleet, err := c.GetFleetSeries(t.Context(), fleetHours(1, 1))
	require.NoError(t, err)
	assert.Empty(t, fleet.Errors)
}
