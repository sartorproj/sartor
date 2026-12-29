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
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

// otherKind stores the pods of a workload without an owner attribute, as the
// collector does for kinds it doesn't know. The Kubernetes cluster is called
// like the Cluster in the tests.
func (n naming) otherKind() naming {
	container := n.container
	n.container = func(namespace, workload, pod, name string) (attrs, attrs) {
		resource, attributes := container(namespace, workload, pod, name)
		delete(resource, "k8s.deployment.name")
		if resource != nil {
			resource["k8s.cluster.name"] = "pg"
		}
		return resource, attributes
	}
	return n
}

// Every query of an analysis works for a workload that owns ReplicaSets, its
// pods or several StatefulSets.
func TestOtherKinds(t *testing.T) {
	const window = time.Hour
	forEachPreset(t, func(t *testing.T, n naming, database string) {
		n = n.otherKind()
		insert(t, database, slices.Concat(
			n.usage("apps", "", "shop-bccd7f458-9rjk4", "app", 0.25, 100*mib, window),
			n.usage("apps", "", "shop-bccd7f458-n9fd7", "app", 0.5, 80*mib, window),
			n.usage("apps", "", "pg-1", "postgres", 0.1, 60*mib, window),
			n.usage("apps", "", "pg-2", "postgres", 0.2, 70*mib, window),
			n.usage("apps", "", "chi-ch-0-0", "clickhouse", 1, 500*mib, window),
			n.usage("apps", "", "chi-ch-1-0", "clickhouse", 2, 400*mib, window),
			n.usage("apps", "", "chi-ch-2-0", "clickhouse", 9, 900*mib, window),
		))
		c := newTestClient(t, Config{Database: database, Preset: n.preset})
		for _, tt := range []struct {
			workload  metrics.Workload
			cpu, mem  float64
			container string
		}{
			{shopRollout, 500, 100 * mib, "app"},
			{metrics.Workload{Kind: "Cluster", Name: "pg", Pods: metrics.PodsByItself}, 200, 70 * mib, "postgres"},
			{metrics.WorkloadOf(metrics.KindStatefulSet, "", "", "chi-ch-0", "chi-ch-1"), 2000, 500 * mib, "clickhouse"},
		} {
			usage, err := c.GetContainerMetrics(t.Context(), "apps", tt.workload, window)
			require.NoError(t, err)
			require.Len(t, usage, 1, tt.workload.Kind)
			assert.Equal(t, tt.container, usage[0].ContainerName)
			assert.InDelta(t, tt.cpu, usage[0].P95CPU.MilliValue(), 1)
			assert.InDelta(t, tt.mem, usage[0].P95Memory.Value(), 1)

			signals, err := c.GetScalingSignals(t.Context(), "apps", tt.workload, window)
			require.NoError(t, err)
			require.NotNil(t, signals.Replicas.Median, "the pods are counted")
			assert.InDelta(t, 2, *signals.Replicas.Median, 0)

			replicas, err := c.GetReplicas(t.Context(), "apps", tt.workload)
			require.NoError(t, err)
			assert.Nil(t, replicas)
			_, err = c.GetSafetySignals(t.Context(), "apps", tt.workload, window)
			require.NoError(t, err)
			_, err = c.GetWindowSignals(t.Context(), "apps", tt.workload, window, 0)
			require.NoError(t, err)
			_, err = c.GetWorkloadState(t.Context(), "apps", tt.workload)
			assert.ErrorContains(t, err, "can't be read from metrics")
		}
	})
}

func TestFleet_OtherKinds(t *testing.T) {
	for _, n := range fleetNamings {
		t.Run(n.preset, func(t *testing.T) {
			pod := func(kind, workload, name string, cores float64) fleetPod {
				return fleetPod{"east", "apps", kind, workload, name, 0, fleetSamples, false, constant("Running"), []fleetContainer{
					{"app", constant(cores), constant(1000.0), 0, 0, nil, nil},
				}}
			}
			c := fleetClient(t, n, []fleetPod{
				pod("", "", "shop-bccd7f458-9rjk4", 1), pod("", "", "pg-1", 2), pod("", "", "pg-2", 4),
				pod("StatefulSet", "chi-0", "chi-0-0", 8), pod("StatefulSet", "chi-1", "chi-1-0", 16), pod("StatefulSet", "chi-2", "chi-2-0", 32),
				pod("", "", "report-29976339-skscq", 64), pod("", "", "worker-dg2dr-wc824", 128),
			})
			total := func(w metrics.Workload) []any {
				w.Cluster = "east"
				q := fleetHours(1, 1)
				q.Workloads = []metrics.WorkloadRef{{Namespace: "apps", Workload: w, Containers: []string{"app"}}}
				got, err := c.GetFleetSeries(t.Context(), q)
				require.NoError(t, err)
				require.Empty(t, got.Errors)
				return values(got.CPU.Requested)
			}
			assert.Equal(t, []any{1.0}, total(shopRollout))
			assert.Equal(t, []any{6.0}, total(metrics.Workload{Kind: "Cluster", Name: "pg", Pods: metrics.PodsByItself}))
			assert.Equal(t, []any{24.0}, total(metrics.WorkloadOf(metrics.KindStatefulSet, "", "", "chi-0", "chi-1")))
			assert.Equal(t, []any{64.0}, total(metrics.Workload{Kind: "CronJob", Name: "report", Pods: metrics.PodsByJob}))
			assert.Equal(t, []any{128.0}, total(metrics.Workload{Kind: "ScaledJob", Name: "worker", Pods: metrics.PodsByJob}))
		})
	}
}
