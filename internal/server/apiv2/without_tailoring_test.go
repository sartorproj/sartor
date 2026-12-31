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

package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/store"
)

// TestWithoutTailoring has the workload web in two clusters, which is only analyzed
// because of a policy, and own with a Tailoring.
func TestWithoutTailoring(t *testing.T) {
	db := databasetest.New(t)
	own := analyzed("", "apps", "own", "2")
	east := fleettest.NewCluster(t, db, "east", own, bareDeployment("web", nil), bareDeployment("own", nil))
	east.Results(t, own)
	fleettest.NewCluster(t, db, "west", bareDeployment("web", nil))
	c := newPolicyTester(t, db, prometheus(t))
	admin, limited := newKey(t, db, apikey.Admin), newKey(t, db, apikey.Viewer, "west")

	var settings EffectiveSettings
	c.get(eastPath+"web/effective-settings", &settings, admin...)
	assert.Contains(t, codesOf(settings), policies.BlockNoTailoring)
	c.problem(eastPath+"web", http.StatusNotFound, "not_found", admin...)
	rec := c.sendBody(http.MethodPut, "/policies/all", `{"priority": 1, "settings": {"analysisWindow": "3d"}}`, admin...)
	require.Equal(t, http.StatusCreated, rec.Code)

	// A server finds them. What it analyzed is replaced by what the test needs.
	kube := fakeClient(prometheus(t))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		fleet.New(fleet.Options{
			DB: db, Clusters: clusters.NewStore(db), Agents: fleettest.NewAgents(), Kubernetes: kube, Own: store.Kubernetes{Client: kube},
			Cluster: home, Log: logr.Discard(),
		}).Run(ctx)
	}()
	count := func(table string) (n int) {
		require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, "SELECT count(*) FROM "+table))
		return n
	}
	assert.Eventually(t, func() bool { return count("policy_tailorings") == 2 }, 30*time.Second, 20*time.Millisecond)
	cancel()
	<-done
	result := func(cluster string) *autoscalingv1alpha1.Tailoring {
		item := analyzed(cluster, "apps", "web", "250m")
		item.Name, item.UID = "Deployment.apps:web", store.PolicyUID+"apps/Deployment.apps:web"
		item.Status.Changes = []autoscalingv1alpha1.ChangeRecord{change(7, "merged", 2)}
		item.Status.LastAnalysis.Explanation = &autoscalingv1alpha1.RecommendationExplanation{Strategy: "percentile"}
		item.Status.Ignored = cluster == "west"
		status, err := json.Marshal(item.Status)
		require.NoError(t, err)
		_, err = db.Exec(t.Context(), `INSERT INTO tailoring_status (cluster_id, namespace, name, uid, status)
			SELECT p.cluster_id, p.namespace, p.name, p.content->'metadata'->>'uid', $2
			FROM policy_tailorings p JOIN clusters c ON c.id = p.cluster_id WHERE c.name = $1
			ON CONFLICT (cluster_id, namespace, name) DO UPDATE SET uid = excluded.uid, status = excluded.status,
				revision = tailoring_status.revision + 1`, cluster, string(status))
		require.NoError(t, err)
		in := store.InCluster(*item, cluster)
		return &in
	}
	record(t, db, result("east"), result("west"))
	c = newPolicyTester(t, db, prometheus(t))

	// get also checks that nobody sees the name that the server uses.
	get := func(path string, out any, key []string) {
		t.Helper()
		c.get(path, out, key...)
		body := c.send(http.MethodGet, path, key...).Body.String()
		assert.NotContains(t, body, "Deployment.apps:web", path)
		assert.NotContains(t, body, store.PolicyUID, path)
	}
	list := func(query string, key []string) (names []string) {
		t.Helper()
		var list WorkloadList
		get("/workloads"+query, &list, key)
		for _, w := range list.Items {
			names = append(names, w.Cluster+"/"+w.Name)
			if w.Name == "web" {
				assert.Nil(t, w.Tailoring)
				assert.Nil(t, w.FitProfile)
				assert.Nil(t, w.FitProfileNamespace)
				assert.Equal(t, "percentile", *w.Strategy)
				assert.Equal(t, 1, w.Containers)
			} else {
				assert.Equal(t, "own", w.Tailoring.Name)
				assert.NotNil(t, w.FitProfile)
			}
		}
		return names
	}
	assert.ElementsMatch(t, []string{"east/own", "east/web", "west/web"}, list("", admin))
	assert.ElementsMatch(t, []string{"east/web", "west/web"}, list("?managed=false", admin))
	assert.Equal(t, []string{"east/own"}, list("?managed=true", admin))
	assert.Empty(t, list("?search=apps:web", admin))
	assert.Equal(t, []string{"west/web"}, list("", limited))
	c.problem(eastPath+"web", http.StatusForbidden, "forbidden", limited...)

	var detail WorkloadDetail
	get(eastPath+"web", &detail, admin)
	assert.Nil(t, detail.Tailoring)
	assert.Nil(t, detail.WriteBack)
	var r Recommendation
	get(eastPath+"web/recommendation", &r, admin)
	assert.Nil(t, r.Tailoring)
	assert.Equal(t, "250m", r.Containers[0].Recommended.Requests.CPU.String())
	var past History
	get(eastPath+"web/history", &past, admin)
	get(eastPath+"web/effective-settings", &settings, admin)
	assert.Equal(t, []string{policies.BlockNoFile}, codesOf(settings)[:1])
	assert.NotContains(t, codesOf(settings), policies.BlockNoTailoring)
	get("/clusters/west/namespaces/apps/workloads/Deployment/web/effective-settings", &settings, admin)
	assert.Contains(t, codesOf(settings), policies.BlockIgnored)
	var overview ClusterList
	get("/clusters", &overview, admin)
	for _, item := range overview.Items {
		assert.Equal(t, map[string]int{"east": 2, "west": 1}[item.Name], item.Workloads, item.Name)
	}
	for _, path := range []string{"/analytics/savings", "/analytics/top-gains", "/analytics/verified-savings", "/analytics/fleet", "/discovery"} {
		rec := c.send(http.MethodGet, path, admin...)
		assert.Equal(t, http.StatusOK, rec.Code, path)
		assert.NotContains(t, rec.Body.String(), "Deployment.apps:web", path)
	}

	// The preview counts each workload once.
	rec = c.sendBody(http.MethodPost, "/policies:preview", `{"name": "all", "policy": {"priority": 1, "settings": {"analysisWindow": "5d"}}}`, admin...)
	var preview PolicyPreview
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &preview))
	assert.Equal(t, 3, preview.Matching)
	assert.Equal(t, 3, preview.Changed, rec.Body.String())
}

// TestChanges_EarlierEvents has a change that waited before it was opened, and one that
// was given up.
func TestChanges_EarlierEvents(t *testing.T) {
	db := databasetest.New(t)
	own := analyzed("", "apps", "web", "250m")
	own.Status.Changes = []autoscalingv1alpha1.ChangeRecord{change(1, "open", 1)}
	record(t, db, own)
	c := newTester(t, Options{Database: db}, own)
	for _, sql := range []string{
		"UPDATE changes SET proposed_at = created_at - interval '2 hours'",
		`INSERT INTO withdrawn_changes (id, workload_id, tailoring_cluster, tailoring_namespace, tailoring_name, repository, branch,
			created_at, record, requested_by, withdrawn_at, reason)
			SELECT 'chg_withdrawn', workload_id, tailoring_cluster, tailoring_namespace, tailoring_name, 'acme/apps', 'b',
				created_at + interval '1 hour', record, '{"kind": "system"}', created_at + interval '3 hours', 'It was paused' FROM changes`,
	} {
		_, err := db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	events := func(query string) (c1 ChangeDetail, phases []string) {
		t.Helper()
		var list ChangeList
		c.get("/changes"+query, &list)
		require.Len(t, list.Items, 1)
		c.get("/changes/"+list.Items[0].ID, &c1)
		assert.Equal(t, list.Items[0].Phase, c1.Phase)
		for i, e := range c1.Events {
			phases = append(phases, string(e.Phase))
			if i > 0 {
				assert.True(t, e.Time.After(c1.Events[i-1].Time), "the oldest is the first")
			}
		}
		return c1, phases
	}
	_, phases := events("?phase=opened")
	assert.Equal(t, []string{"proposed", "opened"}, phases)
	gone, phases := events("?phase=withdrawn")
	assert.Equal(t, []string{"proposed", "withdrawn"}, phases)
	assert.Equal(t, "It was paused", *gone.Events[1].Message)
	assert.Equal(t, "It was paused", *gone.Message)
	var withdrawnList ChangeList
	c.get("/changes?phase=withdrawn", &withdrawnList)
	require.Len(t, withdrawnList.Items, 1)
	assert.Equal(t, "It was paused", *withdrawnList.Items[0].Message)
	assert.Nil(t, gone.URL)
	assert.Nil(t, gone.State)
	var openedList ChangeList
	c.get("/changes?phase=opened", &openedList)
	require.Len(t, openedList.Items, 1)
	assert.Nil(t, openedList.Items[0].Message)
	var all ChangeList
	c.get("/changes?phase=all", &all)
	assert.Len(t, all.Items, 2)
}
