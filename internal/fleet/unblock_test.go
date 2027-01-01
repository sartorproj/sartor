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

package fleet

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/consolidation"
)

const unblockManifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    metadata:
      annotations:
        karpenter.sh/do-not-disrupt: "true"
        team: example
    spec:
      containers:
        - name: app
`

const unblockBudget = `apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: api
spec:
  minAvailable: 2
`

func TestUnblockInGit(t *testing.T) {
	a := newAsking(t)
	a.git.SetFile("main", "east.yaml", unblockManifest)
	a.git.SetFile("main", "budgets/api.yaml", strings.Replace(unblockBudget, "  name: api\n", "  name: api\n  namespace: "+appNamespace+"\n", 1))
	a.git.SetFile("main", "elsewhere/api.yaml", unblockBudget)
	api := consolidation.Object{Group: "apps", Kind: "Deployment", Namespace: appNamespace, Name: "api"}
	budget := consolidation.Object{Group: "policy", Kind: "PodDisruptionBudget", Namespace: appNamespace, Name: "api"}
	other := consolidation.Object{Group: "apps", Kind: "Deployment", Namespace: appNamespace, Name: "other"}
	plan := &consolidation.DrainPlan{Node: "node-a", Blockers: []consolidation.DrainBlocker{
		{Code: consolidation.CodeDoNotDisrupt, Object: api, Workload: &api, Message: "It has the annotation.",
			Fix: &consolidation.Fix{Text: "Remove it.", Warning: "Pods can move.", Git: &consolidation.GitFix{Annotation: "karpenter.sh/do-not-disrupt"}}},
		{Code: consolidation.CodePDBNeverAllows, Object: budget, Workload: &api, Message: "It needs 2 healthy pods.",
			Fix: &consolidation.Fix{Text: "Set it.", Git: &consolidation.GitFix{OneAtATime: true}}},
		{Code: consolidation.CodeDoNotDisrupt, Object: other, Workload: &other, Message: "It has the annotation.",
			Fix: &consolidation.Fix{Text: "Remove it.", Git: &consolidation.GitFix{Annotation: "karpenter.sh/do-not-disrupt"}}},
		{Code: consolidation.CodeJob, Object: other, Workload: &other, Message: "A job."},
	}}
	answer, err := json.Marshal(consolidation.DrainAnswer{Blocked: []*consolidation.DrainPlan{plan}, Nodes: 1})
	require.NoError(t, err)
	_, err = a.db.Exec(t.Context(), `INSERT INTO drain_settings (cluster_id, mode, max_per_day, ready_timeout, removal_timeout, allow_self, set_by, settled_at, plan_at, planned_at, answer)
		SELECT id, 'dryRun', 1, '5m', '30m', false, '{}', now(), now(), now(), $1::jsonb FROM clusters WHERE name = 'east'`, string(answer))
	require.NoError(t, err)
	find := func(code consolidation.Code, o consolidation.Object) *Unblocking {
		t.Helper()
		b, err := a.server.Unblockable(t.Context(), "east", code, o)
		require.NoError(t, err)
		return b
	}
	assert.Nil(t, find(consolidation.CodeJob, other), "nothing in Git ends it")
	assert.Nil(t, find(consolidation.CodeDoNotDisrupt, budget))
	annotated := find(consolidation.CodeDoNotDisrupt, api)
	require.NotNil(t, annotated)

	pr, created, err := a.server.UnblockInGit(t.Context(), "east", annotated, "")
	require.NoError(t, err)
	assert.True(t, created)
	require.Len(t, a.git.PullRequests(), 1)
	assert.Contains(t, pr.Body, "Removes the annotation `karpenter.sh/do-not-disrupt`")
	assert.Contains(t, pr.Body, "It has the annotation.")
	assert.Contains(t, pr.Body, "Pods can move.")
	main, _ := a.git.File("main", "east.yaml")
	assert.Equal(t, unblockManifest, main, "the base branch stays as it is")
	again, created, err := a.server.UnblockInGit(t.Context(), "east", annotated, "")
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, pr.Number, again.Number)
	assert.Len(t, a.git.PullRequests(), 1)

	_, _, err = a.server.UnblockInGit(t.Context(), "east", find(consolidation.CodePDBNeverAllows, budget), "")
	assert.ErrorContains(t, err, "east.yaml: the file has no PodDisruptionBudget api")
	_, _, err = a.server.UnblockInGit(t.Context(), "east", find(consolidation.CodePDBNeverAllows, budget), "elsewhere/api.yaml")
	assert.ErrorContains(t, err, "doesn't say its namespace")
	_, created, err = a.server.UnblockInGit(t.Context(), "east", find(consolidation.CodePDBNeverAllows, budget), "budgets/api.yaml")
	require.NoError(t, err)
	assert.True(t, created)
	_, _, err = a.server.UnblockInGit(t.Context(), "east", find(consolidation.CodePDBNeverAllows, budget), "missing.yaml")
	require.NoError(t, err, "the open one is returned")

	var not *NotInGitError
	_, _, err = a.server.UnblockInGit(t.Context(), "east", find(consolidation.CodeDoNotDisrupt, other), "")
	assert.ErrorAs(t, err, &not)
	a.server.WriteToGit = false
	_, _, err = a.server.UnblockInGit(t.Context(), "east", annotated, "")
	assert.Error(t, err)
	assert.Zero(t, a.count("changes"), "it isn't a change of the resources")
}

func TestNextTo(t *testing.T) {
	assert.True(t, nextTo("east.yaml", "budget.yaml"))
	assert.False(t, nextTo("east.yaml", "other/budget.yaml"))
	assert.True(t, nextTo("shop/web.yaml", "shop/budget.yaml"))
	assert.True(t, nextTo("shop/values.yaml", "shop/templates/budget.yaml"))
	assert.False(t, nextTo("shop/web.yaml", "shop-two/budget.yaml"))
	assert.False(t, nextTo("shop/web.yaml", "budget.yaml"))
}
