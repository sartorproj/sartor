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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// ksm returns a kube-state-metrics series of the namespace apps.
func ksm(name string, value float64, kv ...string) *model.Sample {
	m := model.Metric{model.MetricNameLabel: model.LabelValue(name), "namespace": "apps"}
	for i := 0; i+1 < len(kv); i += 2 {
		m[model.LabelName(kv[i])] = model.LabelValue(kv[i+1])
	}
	return &model.Sample{Metric: m, Value: model.SampleValue(value)}
}

func workloadSeries() model.Vector {
	const (
		first    = "example-api-5d4f8c7b9-bcdfg"
		second   = "example-api-5d4f8c7b9-hjklm"
		finished = "example-api-5d4f8c7b9-klmnp"
	)
	v := make(model.Vector, 0, 80)
	v = append(v,
		ksm("kube_replicaset_owner", 1, "replicaset", "example-api-5d4f8c7b9", "owner_kind", "Deployment", "owner_name", "example-api"),
		ksm("kube_deployment_created", 1e9, "deployment", "example-api"),
		ksm("kube_deployment_spec_replicas", 2, "deployment", "example-api"),
		ksm("kube_pod_container_info", 1, "pod", first, "container", "sidecar"),
		ksm("kube_pod_container_status_last_terminated_reason", 1, "pod", first, "container", "app", "reason", "OOMKilled"),
		ksm("kube_pod_container_status_last_terminated_reason", 1, "pod", second, "container", "sidecar", "reason", "Error"),
		ksm("kube_resourcequota", 8, "resourcequota", "quota", "resource", "limits.cpu", "type", "hard"),
		ksm("kube_resourcequota", 3, "resourcequota", "quota", "resource", "limits.cpu", "type", "used"),
		ksm("kube_limitrange", 2, "limitrange", "limits", "resource", "cpu", "type", "Container", "constraint", "max"),
		ksm("kube_limitrange", 4, "limitrange", "limits", "resource", "cpu", "type", "Pod", "constraint", "max"),
		ksm("kube_limitrange", 9, "limitrange", "limits", "resource", "ephemeral_storage", "type", "Container", "constraint", "max"),
	)
	for pod, phase := range map[string]string{first: "Running", second: "Pending", finished: "Succeeded"} {
		for _, p := range []string{"Pending", "Running", "Succeeded", "Failed", "Unknown"} {
			value := 0.0
			if p == phase {
				value = 1
			}
			v = append(v, ksm("kube_pod_status_phase", value, "pod", pod, "phase", p))
		}
		cpu := map[string]float64{first: 0.25, second: 0.5, finished: 4}[pod]
		v = append(v,
			ksm("kube_pod_owner", 1, "pod", pod, "owner_kind", "ReplicaSet", "owner_name", "example-api-5d4f8c7b9"),
			ksm("kube_pod_container_info", 1, "pod", pod, "container", "app"),
			ksm("kube_pod_container_resource_requests", cpu, "pod", pod, "container", "app", "resource", "cpu"),
			ksm("kube_pod_container_resource_requests", 1<<30, "pod", pod, "container", "app", "resource", "ephemeral_storage"),
			ksm("kube_pod_container_resource_limits", 1<<29, "pod", pod, "container", "app", "resource", "memory"))
	}
	for _, name := range []string{"example-api", "other"} {
		hpa, vpa := []string{"horizontalpodautoscaler", name}, []string{"verticalpodautoscaler", name, "target_kind", "Deployment", "target_name", name}
		v = append(v,
			ksm("kube_horizontalpodautoscaler_info", 1, append(hpa, "scaletargetref_kind", "Deployment", "scaletargetref_name", name)...),
			ksm("kube_horizontalpodautoscaler_labels", 1, append(hpa, "label_scaledobject_keda_sh_name", name)...),
			ksm("kube_horizontalpodautoscaler_spec_target_metric", 70, append(hpa, "metric_name", "cpu", "metric_target_type", "utilization")...),
			ksm("kube_horizontalpodautoscaler_spec_target_metric", 100, append(hpa, "metric_name", "s0-prometheus", "metric_target_type", "average")...),
			ksm("kube_horizontalpodautoscaler_spec_min_replicas", 2, hpa...),
			ksm("kube_horizontalpodautoscaler_spec_max_replicas", 9, hpa...),
			ksm("kube_verticalpodautoscaler_labels", 1, vpa...),
			ksm("kube_verticalpodautoscaler_spec_updatepolicy_updatemode", 1, append(vpa, "update_mode", "Initial")...),
			ksm("kube_verticalpodautoscaler_spec_updatepolicy_updatemode", 0, append(vpa, "update_mode", "Auto")...),
			ksm("kube_verticalpodautoscaler_spec_resourcepolicy_container_policies_minallowed_cpu", 0.1, append(vpa, "container", "app")...),
			ksm("kube_verticalpodautoscaler_spec_resourcepolicy_container_policies_maxallowed_memory", 1<<33, append(vpa, "container", "app")...))
	}
	return v
}

func TestWorkloadStateOf(t *testing.T) {
	w := Workload{Kind: KindDeployment, Name: "example-api"}
	series := workloadSeries()
	st, err := WorkloadStateOf(w, series)
	require.NoError(t, err)
	assert.True(t, st.Exists)
	assert.Equal(t, 2, st.Pods)
	assert.ElementsMatch(t, []string{"app", "sidecar"}, st.Disagreeing)
	assert.Equal(t, "500m", st.Containers["app"].Requests.CPU.String())
	assert.Equal(t, []string{"app"}, st.OOMKilled)
	require.Len(t, st.HPAs, 1)
	assert.Equal(t, "example-api", st.HPAs[0].ScaledObject)
	assert.Equal(t, []string{"s0-prometheus average"}, st.HPAs[0].OtherMetrics)
	require.Len(t, st.VPAs, 1)
	assert.Equal(t, "Initial", st.VPAs[0].UpdateMode)

	_, err = WorkloadStateOf(Workload{Kind: "CronJob", Name: "example-api"}, series)
	assert.ErrorContains(t, err, "unsupported workload kind")
	without := func(name string) model.Vector {
		var out model.Vector
		for _, s := range series {
			if string(s.Metric[model.MetricNameLabel]) != name {
				out = append(out, s)
			}
		}
		return out
	}
	_, err = WorkloadStateOf(w, without("kube_horizontalpodautoscaler_info"))
	assert.ErrorContains(t, err, "which workload the HorizontalPodAutoscaler example-api scales")
	_, err = WorkloadStateOf(w, without("kube_horizontalpodautoscaler_spec_target_metric"))
	assert.ErrorContains(t, err, "the target utilization of the HorizontalPodAutoscaler example-api")
}

// TestSnapshotMatchesPromQL evaluates the snapshot query with Prometheus'
// promtool and compares it with the snapshot of the same series.
func TestSnapshotMatchesPromQL(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("SARTOR_REQUIRE_PROMTOOL") != "" {
			t.Fatal(err)
		}
		t.Skip("promtool is not in PATH")
	}
	w := Workload{Kind: KindDeployment, Name: "example-api"}
	series := workloadSeries()
	sel, err := newPodSelector("apps", w, "")
	require.NoError(t, err)
	query, err := snapshotQuery(sel)
	require.NoError(t, err)

	// The labels that parseSnapshot reads.
	labels := []string{
		sourceLabel, aggLabel, boundLabel, "container", "resource", "resourcequota", "limitrange", "constraint", hpaLabel,
		"metric_name", "metric_target_type", "label_scaledobject_keda_sh_name", vpaLabel, "update_mode",
	}
	type expectation struct {
		Labels string  `json:"labels"`
		Value  float64 `json:"value"`
	}
	snapshot, err := snapshotOf(w, series)
	require.NoError(t, err)
	expected := make([]expectation, 0, len(snapshot))
	sources := map[model.LabelValue]bool{}
	for _, s := range snapshot {
		m := model.Metric{}
		for _, l := range labels {
			if v := s.Metric[model.LabelName(l)]; v != "" {
				m[model.LabelName(l)] = v
			}
		}
		if m[sourceLabel] == srcHPATarget {
			delete(m, "metric_target_type") // always utilization
		}
		sources[m[sourceLabel]] = true
		expected = append(expected, expectation{m.String(), float64(s.Value)})
	}
	assert.Len(t, sources, 18, "every part of the query")

	type inputSeries struct {
		Series string `json:"series"`
		Values string `json:"values"`
	}
	input := make([]inputSeries, 0, len(series))
	for _, s := range series {
		input = append(input, inputSeries{s.Metric.String(), s.Value.String()})
	}
	file, err := yaml.Marshal(map[string]any{"tests": []any{map[string]any{
		"interval": "1m", "input_series": input,
		"promql_expr_test": []any{map[string]any{
			"expr": "max by (" + strings.Join(labels, ", ") + ") (" + query + ")", "eval_time": "0s", "exp_samples": expected,
		}},
	}}})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "snapshot.test.yml")
	require.NoError(t, os.WriteFile(path, file, 0o600))
	out, err := exec.CommandContext(t.Context(), promtool, "test", "rules", path).CombinedOutput()
	require.NoError(t, err, "%s", out)
}
