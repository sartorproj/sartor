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
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func kargoObject(t *testing.T, manifest string, args ...any) client.Object {
	t.Helper()
	u := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal([]byte("apiVersion: kargo.akuity.io/v1alpha1\n"+fmt.Sprintf(manifest, args...)), &u.Object))
	return u
}

func argoCD(namespace, name string) client.Object {
	d := deployment(namespace, name)
	d.SetAnnotations(map[string]string{"argocd.argoproj.io/tracking-id": name + ":apps/Deployment:" + namespace + "/" + name})
	return d
}

func TestPromotions(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db, Agents: clusters.NewStore(db)})
	admin := newKey(t, db, access.Admin)

	var stages PromotionStageList
	c.get("/promotion-stages", &stages, admin...)
	assert.Empty(t, stages.Items)
	var list PromotionList
	c.get("/promotions", &list, admin...)
	assert.Empty(t, list.Items)

	stage := func(name string, more string) client.Object {
		return kargoObject(t, `kind: Stage
metadata: {name: %s, namespace: shop, annotations: {kargo.akuity.io/argocd-context: '[{"name": "%[1]s", "namespace": "argocd"}]'}}
spec: {promotionTemplate: {spec: {steps: [
  {uses: git-clone, config: {repoURL: "https://me:hidden@example.com/a/b.git", checkout: [{branch: main, path: src}]}},
  {uses: kustomize-set-image, config: {path: src/env}}, {uses: copy, config: {outPath: src/env}}, {uses: git-push, config: {path: src}}]}}}
status: {%s}`, name, more)
	}
	promotion := func(name, stage, day, status string) client.Object {
		return kargoObject(t, `kind: Promotion
metadata: {name: %s, namespace: shop, creationTimestamp: "2026-01-%sT00:00:00Z"}
spec: {stage: %s, freight: f1, steps: [{uses: git-wait-for-pr}]}
status: {%s}`, name, day, stage, status)
	}
	fleettest.NewCluster(t, db, "hub",
		stage("web", `health: {status: Healthy}, lastPromotion: {name: web.1}, currentPromotion: {name: web.2}, freightHistory: [{items: {a: {name: f1,
			images: [{repoURL: example.com/web, tag: v1, digest: "sha256:1"}], commits: [{repoURL: "https://example.com/a", id: abc}], charts: [{repoURL: "oci://example.com/c", version: 1.0.0}]}}}]`),
		stage("cart", ""), stage("unknown", ""),
		promotion("web.1", "web", "01", `phase: Succeeded, startedAt: "2026-01-01T00:00:01Z", finishedAt: "2026-01-01T00:00:09Z"`),
		promotion("web.2", "web", "02", "phase: Running, currentStep: 0"),
		promotion("cart.1", "cart", "03", "phase: Failed, message: the test failed"),
		promotion("unknown.1", "unknown", "04", "phase: Aborted"),
		argoCD("apps", "web"),
	)
	fleettest.NewCluster(t, db, "east", argoCD("apps", "cart"))

	c.get("/promotion-stages", &stages, admin...)
	require.Len(t, stages.Items, 3)
	assert.Equal(t, "cart", stages.Items[0].Name)
	web := stages.Items[2]
	assert.Equal(t, []WorkloadIdentity{{Cluster: "hub", Namespace: "apps", Group: "apps", Kind: "Deployment", Name: "web"}}, web.Workloads)
	assert.Equal(t, "web.1", *web.LastPromotion.Name)
	assert.Equal(t, "Waits until its pull request is merged", *web.CurrentPromotion.Message)
	assert.Equal(t, "v1", *(*web.Freight.Images)[0].Tag)
	assert.Equal(t, []PromotionTarget{{Repository: "https://example.com/a/b.git", Branch: new("main"), Path: new("env")}}, *web.WritesTo, "each only once")
	assert.Empty(t, stages.Items[1].Workloads)

	names := func(path string, key []string) (out []string) {
		t.Helper()
		var list PromotionList
		c.get(path, &list, key...)
		for _, p := range list.Items {
			out = append(out, *p.Name)
		}
		return out
	}
	assert.Equal(t, []string{"unknown.1", "cart.1", "web.2", "web.1"}, names("/promotions", admin))
	assert.Equal(t, []string{"web.2", "web.1"}, names("/promotions?cluster=hub", admin), "it is the cluster of the workload")
	assert.Equal(t, []string{"cart.1"}, names("/promotions?cluster=east&namespace=apps&kind=Deployment.apps&name=cart", admin))
	assert.Empty(t, names("/promotions?cluster=east&name=web", admin), "one workload has to match everything")
	assert.Empty(t, names("/promotions?kind=StatefulSet", admin))
	assert.Equal(t, []string{"web.2"}, names("/promotions?name=web&since=2026-01-02T00:00:00Z&before=2026-01-03T00:00:00Z", admin))

	hub, east := newKey(t, db, access.Viewer, "hub"), newKey(t, db, access.Viewer, "east")
	assert.Equal(t, []string{"web.2", "web.1"}, names("/promotions", hub), "nothing about unknown workloads and other clusters")
	assert.Empty(t, names("/promotions", east), "Kargo runs in another cluster")
	c.problem("/promotions?cluster=east", http.StatusForbidden, auth.CodeForbidden, hub...)
	c.get("/promotion-stages", &stages, hub...)
	assert.Len(t, stages.Items, 1)

	var found []string
	for path := "/promotions?pageSize=1"; ; {
		var page PromotionList
		c.get(path, &page, admin...)
		for _, p := range page.Items {
			found = append(found, *p.Name)
		}
		if page.NextPageToken == nil {
			break
		}
		path = "/promotions?pageSize=1&pageToken=" + *page.NextPageToken
	}
	assert.Equal(t, []string{"unknown.1", "cart.1", "web.2", "web.1"}, found)
	found = nil
	for path := "/promotion-stages?pageSize=2"; ; {
		var page PromotionStageList
		c.get(path, &page, admin...)
		for _, s := range page.Items {
			found = append(found, s.Name)
		}
		if page.NextPageToken == nil {
			break
		}
		path = "/promotion-stages?pageSize=2&pageToken=" + *page.NextPageToken
	}
	assert.Equal(t, []string{"cart", "unknown", "web"}, found)
	c.problem("/promotions?pageToken=x", http.StatusBadRequest, auth.CodeInvalidPageToken, admin...)
	c.problem("/promotion-stages?pageToken=x", http.StatusBadRequest, auth.CodeInvalidPageToken, admin...)
}

// A key sees a stage only if it sees its project, its cluster and one of its workloads.
func TestPromotions_Hidden(t *testing.T) {
	c, db := newHidingTester(t)
	for _, test := range []struct {
		key       apikey.Key
		stages    []string
		workloads int
	}{
		{apikey.Key{Role: access.Admin}, []string{"shop/web", "shop/zzhidden", "zzhidden/zzhidden", "shop/web"}, 2},
		{apikey.Key{Role: access.Viewer, Clusters: []string{"east"}}, []string{"shop/web", "shop/zzhidden", "zzhidden/zzhidden"}, 2},
		{apikey.Key{Role: access.Viewer, Clusters: []string{"east"}, Namespaces: []string{"shop"}}, []string{"shop/web"}, 1},
		{apikey.Key{Role: access.Viewer, Namespaces: []string{"shop"}}, []string{"shop/web", "shop/web"}, 1},
		{apikey.Key{Role: access.Admin, Clusters: []string{"north"}}, []string{}, 0},
	} {
		key := keyFor(t, db, test.key)
		var stages PromotionStageList
		c.get("/promotion-stages", &stages, key...)
		names := make([]string, 0, len(stages.Items))
		for _, s := range stages.Items {
			names = append(names, s.Project+"/"+s.Name)
		}
		assert.Equal(t, test.stages, names, "%+v", test.key)
		if len(names) > 0 {
			assert.Len(t, stages.Items[0].Workloads, test.workloads, "%+v", test.key)
		}
		var list PromotionList
		c.get("/promotions", &list, key...)
		names = make([]string, 0, len(list.Items))
		for _, p := range list.Items {
			names = append(names, p.Project+"/"+p.Stage)
			if p.Stage == "web" && p.Cluster == "east" {
				assert.Len(t, p.Workloads, test.workloads, "%+v", test.key)
			}
		}
		assert.ElementsMatch(t, test.stages, names, "%+v", test.key)
	}
}

// promoted returns a stage that updates Applications of Argo CD, and its promotion.
func promoted(t *testing.T, project, stage string, applications ...string) []client.Object {
	t.Helper()
	apps := make([]string, 0, len(applications))
	for _, name := range applications {
		apps = append(apps, "{name: "+name+"}")
	}
	steps := "steps: [{uses: argocd-update, config: {apps: [" + strings.Join(apps, ", ") + "]}}]"
	return []client.Object{
		kargoObject(t, "kind: Stage\nmetadata: {name: %s, namespace: %s}\nspec: {promotionTemplate: {spec: {%s}}}\nstatus: {lastPromotion: {name: %[1]s.1}}", stage, project, steps),
		kargoObject(t, "kind: Promotion\nmetadata: {name: %s.1, namespace: %s, creationTimestamp: \"2026-01-01T00:00:00Z\"}\nspec: {stage: %[1]s, %[3]s}\nstatus: {phase: Failed, message: about %[1]s}", stage, project, steps),
	}
}

func TestPromotions_NeedADatabase(t *testing.T) {
	c := newTester(t, Options{})
	c.problem("/promotions", http.StatusNotImplemented, auth.CodeDatabaseRequired)
	c.problem("/promotion-stages", http.StatusNotImplemented, auth.CodeDatabaseRequired)
}
