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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/sartorproj/sartor/internal/metrics"
)

// TestPodOwners_Promtool evaluates which pods belong to kinds that don't create
// them directly. Several pods have names that fit more than one of them.
func TestPodOwners_Promtool(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("SARTOR_REQUIRE_PROMTOOL") != "" {
			t.Fatal(err)
		}
		t.Skip("promtool is not in PATH")
	}
	type series struct {
		Series string `json:"series"`
		Values string `json:"values"`
	}
	type value struct {
		Labels string  `json:"labels"`
		Value  float64 `json:"value"`
	}
	type exprTest struct {
		Expr     string  `json:"expr"`
		EvalTime string  `json:"eval_time"`
		Samples  []value `json:"exp_samples"`
	}
	var input []series
	add := func(format string, args ...any) { input = append(input, series{fmt.Sprintf(format, args...), "1x60"}) }
	memory := 0
	// pod adds a pod whose container uses a different amount of memory each time.
	pod := func(name, ownerKind, owner string) {
		memory++
		input = append(input, series{fmt.Sprintf(`container_memory_working_set_bytes{namespace="apps",pod=%q,container="app"}`, name), fmt.Sprintf("%dx60", memory)})
		// Two replicas of kube-state-metrics.
		for _, instance := range []string{"a", "b"} {
			add(`kube_pod_owner{namespace="apps",pod=%q,owner_kind=%q,owner_name=%q,instance=%q}`, name, ownerKind, owner, instance)
			add(`kube_pod_status_phase{namespace="apps",pod=%q,phase="Running",instance=%q}`, name, instance)
		}
	}
	replicaSet := func(name, kind, owner string) {
		add(`kube_replicaset_owner{namespace="apps",replicaset=%q,owner_kind=%q,owner_name=%q}`, name, kind, owner)
	}
	job := func(name, kind, owner string) {
		add(`kube_job_owner{namespace="apps",job_name=%q,owner_kind=%q,owner_name=%q}`, name, kind, owner)
	}
	replicaSet("shop-545b4ddc9c", "Deployment", "shop")
	replicaSet("shop-bccd7f458", "Rollout", "shop")
	pod("shop-545b4ddc9c-ntwn5", "ReplicaSet", "shop-545b4ddc9c") // 1
	pod("shop-bccd7f458-9rjk4", "ReplicaSet", "shop-bccd7f458")   // 2
	pod("shop-bccd7f458-n9fd7", "ReplicaSet", "shop-bccd7f458")   // 3
	job("work-29976339", "CronJob", "work")
	job("work-dg2dr", "ScaledJob", "work")
	pod("work-29976339-skscq", "Job", "work-29976339") // 4
	pod("work-dg2dr-wc824", "Job", "work-dg2dr")       // 5
	pod("work-sb4nd", "Job", "work")                   // 6
	pod("work-0", "StatefulSet", "work")               // 7
	pod("work-1", "Cluster", "work")                   // 8
	pod("work-2", "Cluster", "work")                   // 9
	pod("chi-work-0-0", "StatefulSet", "chi-work-0")   // 10
	pod("chi-work-1-0", "StatefulSet", "chi-work-1")   // 11
	pod("chi-work-2-0", "StatefulSet", "chi-work-2")   // 12

	var tests []exprTest
	expect := func(w Workload, total, pods float64) {
		sel, err := newPodSelector("apps", w, "")
		require.NoError(t, err)
		sel.ownerJoin = true
		_, mem := podUsageExprs(sel)
		tests = append(tests, exprTest{"sum(" + mem + ")", "30m", []value{{"{}", total}}})
		tests = append(tests, exprTest{sel.ownerProbeQuery() + " > bool 0", "30m", []value{{"{}", 1}}})
		if !w.ReportsReplicas() {
			replicas, err := replicasExpr(sel)
			require.NoError(t, err)
			tests = append(tests, exprTest{replicas, "30m", []value{{"{}", pods}}})
		}
	}
	expect(Workload{Kind: KindDeployment, Name: "shop"}, 1, 1)
	expect(Workload{Kind: "Rollout", Name: "shop", Pods: metrics.PodsByReplicaSet}, 2+3, 2)
	expect(Workload{Kind: "CronJob", Name: "work", Pods: metrics.PodsByJob}, 4, 1)
	expect(Workload{Kind: "ScaledJob", Name: "work", Pods: metrics.PodsByJob}, 5, 1)
	expect(Workload{Kind: "Job", Name: "work", Pods: metrics.PodsByItself}, 6, 1)
	expect(Workload{Kind: KindStatefulSet, Name: "work"}, 7, 1)
	expect(Workload{Kind: "Cluster", Name: "work", Pods: metrics.PodsByItself}, 8+9, 2)
	expect(metrics.WorkloadOf(KindStatefulSet, "", "", "chi-work-0", "chi-work-1"), 10+11, 2)

	// Without ownership series, only the names tell, and some fit two kinds.
	sel, err := newPodSelector("apps", Workload{Kind: "Rollout", Name: "shop", Pods: metrics.PodsByReplicaSet}, "")
	require.NoError(t, err)
	_, mem := podUsageExprs(sel)
	tests = append(tests, exprTest{"sum(" + mem + ")", "30m", []value{{"{}", 1 + 2 + 3}}})

	file, err := yaml.Marshal(map[string]any{
		"evaluation_interval": "1m",
		"tests":               []any{map[string]any{"interval": "1m", "input_series": input, "promql_expr_test": tests}},
	})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "owners.test.yml")
	require.NoError(t, os.WriteFile(path, file, 0o600))
	out, err := exec.CommandContext(t.Context(), promtool, "test", "rules", path).CombinedOutput()
	require.NoError(t, err, string(out))
}

// The replicas of a workload without a metric for them come from elsewhere, and
// its state can't be read from metrics.
func TestOtherKinds_NotReported(t *testing.T) {
	c, err := NewClient(Config{URL: "http://127.0.0.1:1"})
	require.NoError(t, err)
	w := Workload{Kind: "Rollout", Name: "shop", Pods: metrics.PodsByReplicaSet}
	replicas, err := c.GetReplicas(t.Context(), "apps", w)
	require.NoError(t, err, "without a query")
	assert.Nil(t, replicas)
	_, err = c.GetWorkloadState(t.Context(), "apps", w)
	assert.ErrorContains(t, err, "the state of a Rollout can't be read from metrics")
}

func TestFleetScopes_SeveralObjects(t *testing.T) {
	q := metrics.FleetQuery{Start: time.Unix(0, 0), End: time.Unix(3600, 0), Step: time.Hour, Workloads: []metrics.WorkloadRef{
		{Namespace: "apps", Workload: metrics.WorkloadOf(KindStatefulSet, "", "", "chi-a-0", "chi-a-1"), Containers: []string{"clickhouse"}},
		{Namespace: "apps", Workload: Workload{Kind: "Rollout", Name: "shop", Pods: metrics.PodsByReplicaSet}, Containers: []string{"app"}},
	}}
	scopes, err := fleetScopes(q, "")
	require.NoError(t, err)
	require.Len(t, scopes, 1)
	assert.Equal(t, []string{
		`namespace="apps", pod=~"^shop-[bcdfghjklmnpqrstvwxz2456789]{1,10}-[bcdfghjklmnpqrstvwxz2456789]{5}$", container=~"app"`,
		`namespace="apps", pod=~"^(chi-a-0|chi-a-1)-(0|[1-9][0-9]{0,3})$", container=~"clickhouse"`,
	}, scopes[0].pods)
}
