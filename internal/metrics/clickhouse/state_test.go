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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/metrics"
)

func quantity(s string) *resource.Quantity { return new(resource.MustParse(s)) }

// resources returns requests and limits for comparing; "" is not set.
func resources(cpuRequest, memRequest, cpuLimit, memLimit string) [4]string {
	return [4]string{cpuRequest, memRequest, cpuLimit, memLimit}
}

func resourceStrings(c metrics.ContainerResources) [4]string {
	s := func(q *resource.Quantity) string {
		if q == nil {
			return ""
		}
		return q.String()
	}
	return resources(s(c.Requests.CPU), s(c.Requests.Memory), s(c.Limits.CPU), s(c.Limits.Memory))
}

// podPhase returns the samples of a pod's phase.
func (n naming) podPhase(pod, phase string, at time.Time) []sample {
	if n.preset != PresetPrometheusNames {
		res, _ := n.container("apps", "example-api", pod, "")
		delete(res, "k8s.container.name")
		return []sample{{"k8s.pod.phase", res, nil, at, map[string]float64{"Pending": 1, "Running": 2, "Succeeded": 3}[phase], 0}}
	}
	var out []sample
	for _, p := range []string{"Pending", "Running", "Succeeded"} {
		v := 0.0
		if p == phase {
			v = 1
		}
		out = append(out, sample{"kube_pod_status_phase", attrs{}, attrs{"namespace": "apps", "pod": pod, "phase": p}, at, v, 0})
	}
	return out
}

func TestGetWorkloadState(t *testing.T) {
	at := testNow.Add(-time.Minute)
	forEachNaming(t, func(t *testing.T, n naming, database string) {
		var samples []sample
		pod := func(name, phase string, at time.Time, containers ...containerState) {
			samples = append(samples, n.podPhase(name, phase, at)...)
			for _, c := range containers {
				c.pod = name
				samples = append(samples, n.state(c, at)...)
				if n.preset == PresetPrometheusNames {
					samples = append(samples, sample{"kube_pod_container_info", attrs{}, attrs{"namespace": "apps", "pod": name, "container": c.name}, at, 1, 0})
				}
			}
		}
		app := containerState{name: "app", cpuRequest: 0.25, memRequest: 256 * mib, cpuLimit: 1, memLimit: 512 * mib}
		oom := app
		oom.reason, oom.restarts = "OOMKilled", 1
		bigger := app
		bigger.cpuRequest = 4
		pod("example-api-5d4f8c7b9-bcdfg", "Running", at, oom, containerState{name: "sidecar", cpuRequest: 0.1})
		pod("example-api-5d4f8c7b9-hjklm", "Pending", at, app)
		pod("example-api-5d4f8c7b9-klmnp", "Succeeded", at, bigger)
		pod("example-api-5d4f8c7b9-pqrst", "Running", at.Add(-10*time.Minute), bigger)
		resource, attributes := n.container("apps", "example-api", "", "")
		samples = append(samples, sample{n.replicas, resource, attributes.with(attrs{"deployment": "example-api"}), at, 2, 0})
		if n.preset == PresetPrometheusNames {
			ksm := func(metric string, labels attrs, v float64) {
				for _, instance := range []string{"a", "b"} {
					samples = append(samples, sample{metric, attrs{}, labels.with(attrs{"namespace": "apps", "instance": instance}), at, v, 0})
				}
			}
			ksm("kube_deployment_created", attrs{"deployment": "example-api"}, 1e9)
			ksm("kube_resourcequota", attrs{"resourcequota": "quota", "resource": "limits.cpu", "type": "hard"}, 8)
			ksm("kube_resourcequota", attrs{"resourcequota": "quota", "resource": "limits.memory", "type": "hard"}, 1<<34)
			ksm("kube_resourcequota", attrs{"resourcequota": "quota", "resource": "limits.cpu", "type": "used"}, 3)
			ksm("kube_limitrange", attrs{"limitrange": "limits", "resource": "cpu", "type": "Container", "constraint": "max"}, 2)
			hpa := attrs{"horizontalpodautoscaler": "example-api"}
			ksm("kube_horizontalpodautoscaler_info", hpa.with(attrs{"scaletargetref_kind": "Deployment", "scaletargetref_name": "example-api"}), 1)
			ksm("kube_horizontalpodautoscaler_spec_target_metric", hpa.with(attrs{"metric_name": "cpu", "metric_target_type": "utilization"}), 70)
			ksm("kube_horizontalpodautoscaler_labels", hpa.with(attrs{"label_scaledobject_keda_sh_name": "example"}), 1)
			ksm("kube_horizontalpodautoscaler_spec_max_replicas", hpa, 9)
			ksm("kube_horizontalpodautoscaler_info", attrs{"horizontalpodautoscaler": "other", "scaletargetref_kind": "Deployment", "scaletargetref_name": "other"}, 1)
			vpa := attrs{"verticalpodautoscaler": "example-api"}
			ksm("kube_verticalpodautoscaler_labels", vpa.with(attrs{"target_kind": "Deployment", "target_name": "example-api"}), 1)
			ksm("kube_verticalpodautoscaler_spec_updatepolicy_updatemode", vpa.with(attrs{"update_mode": "Auto"}), 1)
			ksm("kube_verticalpodautoscaler_spec_resourcepolicy_container_policies_minallowed_cpu", vpa.with(attrs{"container": "app"}), 0.1)
		} else {
			namespace := attrs{"k8s.namespace.name": "apps"}
			quota := namespace.with(attrs{"k8s.resourcequota.name": "quota"})
			other := namespace.with(attrs{"k8s.hpa.name": "other", "k8s.hpa.scaletargetref.kind": "Deployment", "k8s.hpa.scaletargetref.name": "other"})
			samples = append(samples,
				sample{"k8s.resource_quota.hard_limit", quota, attrs{"resource": "limits.cpu"}, at, 8000, 0},
				sample{"k8s.resource_quota.hard_limit", quota, attrs{"resource": "limits.memory"}, at, 1 << 34, 0},
				sample{"k8s.hpa.max_replicas", other, nil, at, 9, 0})
		}
		insert(t, database, samples)
		c := newTestClient(t, Config{Database: database, Preset: n.preset})

		st, err := c.GetWorkloadState(t.Context(), "apps", exampleAPI)
		require.NoError(t, err)
		assert.True(t, st.Exists)
		assert.Equal(t, 2, st.Pods, "no finished pod and none from before the lookback")
		assert.Equal(t, new(int32(2)), st.Replicas)
		require.Len(t, st.Containers, 2)
		assert.Equal(t, resources("250m", "256Mi", "1", "512Mi"), resourceStrings(st.Containers["app"]))
		assert.Equal(t, resources("100m", "", "", ""), resourceStrings(st.Containers["sidecar"]))
		assert.Equal(t, []string{"sidecar"}, st.Disagreeing, "only one of the pods has it")
		assert.Equal(t, []string{"app"}, st.OOMKilled)
		require.NotNil(t, st.Quota)
		assert.Equal(t, "quota 8 16Gi", st.Quota.Name+" "+st.Quota.CPULimit.String()+" "+st.Quota.MemoryLimit.String())
		if n.preset == PresetPrometheusNames {
			assert.Equal(t, []metrics.HPAInfo{{
				Name: "example-api", UtilizationResources: []string{"cpu"}, UtilizationTargets: map[string]int32{"cpu": 70}, MaxReplicas: new(int32(9)), ScaledObject: "example",
			}}, st.HPAs)
			require.Len(t, st.VPAs, 1)
			assert.Equal(t, "Auto", st.VPAs[0].UpdateMode)
			assert.Equal(t, "100m", st.VPAs[0].MinAllowed["app"].CPU.String())
			require.Len(t, st.LimitRanges, 1)
			assert.Equal(t, "2", st.LimitRanges[0].Max.CPU.String())
		} else {
			assert.Empty(t, st.HPAs)
		}

		st, err = c.GetWorkloadState(t.Context(), "apps", metrics.Workload{Kind: metrics.KindDeployment, Name: "absent"})
		require.NoError(t, err)
		assert.False(t, st.Exists)
		assert.Zero(t, st.Pods)
	})
}

// The k8s_cluster receiver does not report what an HPA aims at, so nothing is
// recommended for a workload that may have one.
func TestGetWorkloadState_OTelHPA(t *testing.T) {
	hpa := attrs{"k8s.namespace.name": "apps", "k8s.hpa.name": "example"}
	for want, res := range map[string]attrs{
		"which workload the HorizontalPodAutoscaler example scales":  hpa,
		"target utilization of the HorizontalPodAutoscaler example,": hpa.with(attrs{"k8s.hpa.scaletargetref.kind": "Deployment", "k8s.hpa.scaletargetref.name": "example-api"}),
	} {
		database := newDatabase(t, schemas[0])
		insert(t, database, []sample{{"k8s.hpa.max_replicas", res, nil, testNow, 9, 0}, {"k8s.hpa.min_replicas", res, nil, testNow, 1, 0}})
		_, err := newTestClient(t, Config{Database: database}).GetWorkloadState(t.Context(), "apps", exampleAPI)
		assert.ErrorContains(t, err, want)
		assert.ErrorContains(t, err, "docs/configuration.md")
	}
}

func TestGetLargestNodeMemory(t *testing.T) {
	forEachNaming(t, func(t *testing.T, n naming, database string) {
		clusterAttribute := "k8s.cluster.name"
		node := func(cluster, name string, age time.Duration, v float64) sample {
			at := testNow.Add(-age)
			if n.preset != PresetPrometheusNames {
				return sample{"k8s.node.allocatable_memory", attrs{clusterAttribute: cluster, "k8s.node.name": name}, nil, at, v, 0}
			}
			return sample{"kube_node_status_allocatable", attrs{clusterAttribute: cluster}, attrs{"node": name, "resource": "memory"}, at, v, 0}
		}
		samples := []sample{
			node("east", "a", time.Minute, 1<<34), node("east", "b", time.Minute, 1<<33),
			node("east", "removed", 10*time.Minute, 1<<36), node("west", "a", time.Minute, 1<<35),
		}
		if n.preset == PresetPrometheusNames {
			cpu := node("east", "a", time.Minute, 1<<40)
			cpu.attributes = attrs{"node": "a", "resource": "ephemeral_storage"}
			samples = append(samples, cpu)
		}
		insert(t, database, samples)
		c := newTestClient(t, Config{Database: database, Preset: n.preset, ClusterAttribute: clusterAttribute})
		for cluster, want := range map[string]*resource.Quantity{"east": quantity("16Gi"), "west": quantity("32Gi"), "north": nil} {
			got, err := c.GetLargestNodeMemory(t.Context(), cluster)
			require.NoError(t, err)
			if want == nil {
				assert.Nil(t, got, "unknown")
				continue
			}
			require.NotNil(t, got)
			assert.Equal(t, want.Value(), got.Value(), cluster)
		}
		_, err := c.GetLargestNodeMemory(t.Context(), "")
		assert.Error(t, err)
	})
}
