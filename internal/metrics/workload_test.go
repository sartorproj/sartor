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

package metrics

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The names are those of pods that Kubernetes and the operators created.
func TestPodNameRegex_OtherKinds(t *testing.T) {
	pods := []string{
		"shop-bccd7f458-9rjk4", "shop-0", "shop-xk2p4", "shop-canary-bccd7f458-9rjk4",
		"report-29976339-skscq", "report-29976339-2-skscq", "report-daily-29976340-z7xp8", "report-dg2dr-wc824",
		"import-sb4nd", "import-3-sb4nd", "import-29976339-skscq",
		"pg-1", "pg-12", "pg-1-initdb-abcde", "pg-pooler-85c48bf76f-54lg6", "pg-1-0",
		"chi-ch-main-0-0-0", "chi-ch-main-1-0-0", "chi-ch-main-1-1-0",
	}
	tests := []struct {
		workload Workload
		want     []string
	}{
		{Workload{Kind: "Rollout", Name: "shop", Pods: PodsByReplicaSet}, []string{"shop-bccd7f458-9rjk4"}},
		{Workload{Kind: "CronJob", Name: "report", Pods: PodsByJob}, []string{"report-29976339-skscq", "report-29976339-2-skscq"}},
		{Workload{Kind: "ScaledJob", Name: "report", Pods: PodsByJob}, []string{"report-dg2dr-wc824"}},
		{Workload{Kind: "Job", Name: "import", Pods: PodsByItself}, []string{"import-sb4nd", "import-3-sb4nd"}},
		{Workload{Kind: "Cluster", Name: "pg", Pods: PodsByItself}, []string{"pg-1", "pg-12"}},
		{WorkloadOf(KindStatefulSet, "", "", "chi-ch-main-1-0", "chi-ch-main-0-0"), []string{"chi-ch-main-0-0-0", "chi-ch-main-1-0-0"}},
	}
	for _, tt := range tests {
		re, err := PodNameRegex(tt.workload)
		require.NoError(t, err)
		var got []string
		for _, pod := range pods {
			if regexp.MustCompile(re).MatchString(pod) {
				got = append(got, pod)
			}
		}
		assert.Equal(t, tt.want, got, "%s %v", tt.workload.Kind, tt.workload.Names())
	}

	// Without Pods, other kinds are refused, as they always were.
	for _, kind := range []string{"Rollout", "Job", "Cluster", ""} {
		_, err := PodNameRegex(Workload{Kind: kind, Name: "shop"})
		assert.ErrorContains(t, err, "unsupported workload kind")
	}
}

func TestWorkloadOf(t *testing.T) {
	w := WorkloadOf(KindStatefulSet, "", "east", "b", "a", "b")
	assert.Equal(t, []string{"a", "b"}, w.Names())
	assert.Equal(t, w, WorkloadOf(KindStatefulSet, "", "east", "a", "b"), "the order does not matter")
	assert.Equal(t, Workload{Kind: KindDeployment, Name: "a"}, WorkloadOf(KindDeployment, "", "", "a"),
		"what an operator generated is queried like any other")
}

func TestValidateQueryTarget_OtherKinds(t *testing.T) {
	assert.NoError(t, ValidateQueryTarget("apps", Workload{Kind: "Cluster", Name: "pg", Pods: PodsByItself}, "postgres"))
	assert.Error(t, ValidateQueryTarget("apps", Workload{Kind: `Cluster"}`, Name: "pg", Pods: PodsByItself}, ""))
	assert.Error(t, ValidateQueryTarget("apps", Workload{Kind: KindStatefulSet, Name: "a", Others: `b"} or up`}, ""))
}
