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
  {uses: kustomize-set-image, config: {path: src/env}}, {uses: copy, config: {outPath: src/env}}, {uses: git-push, config: {path: src}},
  {uses: argocd-update, config: {apps: [{name: %[1]s}]}}]}}}
status: {%[2]s}`, name, more)
	}
	promotion := func(name, stage, day, status string) client.Object {
		return kargoObject(t, `kind: Promotion
metadata: {name: %s, namespace: shop, creationTimestamp: "2026-01-%sT00:00:00Z"}
spec: {stage: %s, freight: f1, steps: [{uses: git-wait-for-pr}, {uses: argocd-update, config: {apps: [{name: %[3]s}]}}]}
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

// updating returns a stage in the project shop and its promotions, all of which update
// Applications of Argo CD.
func updating(t *testing.T, stage string, promotions map[string]string) []client.Object {
	t.Helper()
	steps := func(apps string) string { return "steps: [{uses: argocd-update, config: {apps: [" + apps + "]}}]" }
	out := make([]client.Object, 0, 1+len(promotions))
	out = append(out, kargoObject(t, "kind: Stage\nmetadata: {name: prod, namespace: shop}\nspec: {promotionTemplate: {spec: {%s}}}\nstatus: {lastPromotion: {name: prod.1}}", steps(stage)))
	for name, apps := range promotions {
		out = append(out, kargoObject(t, "kind: Promotion\nmetadata: {name: %s, namespace: shop, creationTimestamp: \"2026-01-01T00:00:00Z\"}\nspec: {stage: prod, %s}\nstatus: {phase: Failed, message: about zzhidden/payroll}", name, steps(apps)))
	}
	return out
}

// The paths and the message can name what a key can't see, so it needs all of that.
func TestPromotions_HiddenText(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db, Agents: clusters.NewStore(db)})
	git := func(name string) string {
		return `{uses: git-clone, config: {repoURL: "https://example.com/a/b", checkout: [{path: src}]}}, {uses: kustomize-set-image, config: {path: src/zzhidden}},
			{uses: git-push, config: {path: src}}, {uses: argocd-update, config: {apps: [{name: ` + name + `}]}}`
	}
	fleettest.NewCluster(t, db, "hub", append(updating(t, "{name: web}, {name: zzhidden-payroll}", map[string]string{
		"prod.1": "{name: web}, {name: zzhidden-payroll}", "prod.2": "{name: web}, {name: zzhidden-unknown}", "prod.3": "{name: web}", "prod.4": "{name: web}, {name: far}",
	}), argoCD("shop", "web"), argoCD("zzhidden", "zzhidden-payroll"),
		kargoObject(t, "kind: Stage\nmetadata: {name: git, namespace: shop}\nspec: {promotionTemplate: {spec: {steps: [%s]}}}", git("web")))...)
	fleettest.NewCluster(t, db, "far", argoCD("shop", "far"))

	for name, test := range map[string]struct {
		key      apikey.Key
		messages []string
		paths    bool
	}{
		"everything":    {apikey.Key{Role: access.Viewer}, []string{"prod.1", "prod.2", "prod.3", "prod.4"}, true},
		"two clusters":  {apikey.Key{Role: access.Viewer, Clusters: []string{"hub", "far"}}, nil, false},
		"whole cluster": {apikey.Key{Role: access.Viewer, Clusters: []string{"hub"}}, nil, false},
		"namespace":     {apikey.Key{Role: access.Viewer, Namespaces: []string{"shop"}}, nil, false},
	} {
		key := keyFor(t, db, test.key)
		var list PromotionList
		c.get("/promotions", &list, key...)
		assert.Len(t, list.Items, 4, name)
		var messages []string
		for _, p := range list.Items {
			if strings.Contains(*p.Message, "payroll") {
				messages = append(messages, *p.Name)
			} else {
				assert.Contains(t, *p.Message, "Only those who see everything", name)
			}
		}
		assert.ElementsMatch(t, test.messages, messages, name)
		var stages PromotionStageList
		c.get("/promotion-stages", &stages, key...)
		require.Len(t, stages.Items, 2, name)
		assert.Equal(t, test.paths, stages.Items[0].WritesTo != nil, name)
		if test.key.Namespaces != nil {
			assert.NotContains(t, c.send(http.MethodGet, "/promotion-stages", key...).Body.String(), hidden)
			assert.NotContains(t, c.send(http.MethodGet, "/promotions", key...).Body.String(), hidden)
		}
	}
}

// A promotion says that its list can lack something, also to who sees everything.
func TestPromotions_Incomplete(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db, Agents: clusters.NewStore(db)})
	many := "{name: web}"
	for i := range 120 {
		many += fmt.Sprintf(", {name: a%d}", i)
	}
	fleettest.NewCluster(t, db, "hub", append(updating(t, "{name: web}", map[string]string{
		"cut": many + ", {name: last}", "labels": "{name: web}, {selector: {}}", "known": "{name: web}", "hides": "{name: web}, {name: last}",
	}), argoCD("shop", "web"), argoCD("other", "last"))...)
	for name, test := range map[string]struct {
		key  apikey.Key
		want map[string]bool
	}{
		"everything": {apikey.Key{Role: access.Viewer}, map[string]bool{"cut": true, "labels": true, "known": false, "hides": false}},
		"cluster":    {apikey.Key{Role: access.Viewer, Clusters: []string{"hub"}}, map[string]bool{"cut": true, "labels": true, "known": false, "hides": false}},
		"namespace":  {apikey.Key{Role: access.Viewer, Namespaces: []string{"shop"}}, map[string]bool{"cut": true, "labels": true, "known": true, "hides": true}},
	} {
		var list PromotionList
		c.get("/promotions", &list, keyFor(t, db, test.key)...)
		got := map[string]bool{}
		for _, p := range list.Items {
			got[*p.Name] = p.Incomplete != nil && *p.Incomplete
		}
		assert.Equal(t, test.want, got, name)
	}
}

// Another workload is worse than none.
func TestPromotions_OnlyCertainWorkloads(t *testing.T) {
	workloads := func(stage string, promotions map[string]string, hub, east []client.Object) (map[string][]string, *tester, func(...string) []string) {
		t.Helper()
		db := databasetest.New(t)
		c := newTester(t, Options{Database: db, Agents: clusters.NewStore(db)})
		fleettest.NewCluster(t, db, "hub", append(updating(t, stage, promotions), hub...)...)
		fleettest.NewCluster(t, db, "east", east...)
		names := func(list []WorkloadIdentity) []string {
			out := make([]string, 0, len(list))
			for _, w := range list {
				out = append(out, w.Cluster+"/"+w.Name)
			}
			return out
		}
		out := map[string][]string{}
		var stages PromotionStageList
		c.get("/promotion-stages", &stages, newKey(t, db, access.Admin)...)
		out["stage"] = names(stages.Items[0].Workloads)
		var list PromotionList
		c.get("/promotions", &list, newKey(t, db, access.Admin)...)
		for _, p := range list.Items {
			out[*p.Name] = names(p.Workloads)
		}
		return out, c, func(clusters ...string) []string { return newKey(t, db, access.Viewer, clusters...) }
	}
	tracked := func(name, application string) client.Object {
		d := argoCD("shop", name)
		d.SetAnnotations(map[string]string{"argocd.argoproj.io/tracking-id": application + ":apps/Deployment:shop/" + name})
		return d
	}

	got, _, _ := workloads("{name: web, namespace: team-a}", nil, []client.Object{tracked("others-web", "web")}, nil)
	assert.Empty(t, got["stage"], "an Application of another namespace")
	got, _, _ = workloads("{name: web, namespace: argocd}", nil, []client.Object{tracked("web", "web")}, nil)
	assert.Equal(t, []string{"hub/web"}, got["stage"], "the namespace of Argo CD")
	got, _, _ = workloads("{name: web}", nil, []client.Object{tracked("hub-web", "web")}, []client.Object{tracked("east-web", "web")})
	assert.Empty(t, got["stage"], "one of two Argo CDs")

	got, c, key := workloads("{name: web}", map[string]string{"prod.1": "{name: gone}", "prod.2": "{name: far}", "prod.3": "{name: web}"},
		[]client.Object{tracked("web", "web")}, []client.Object{tracked("far", "far")})
	assert.Equal(t, map[string][]string{"stage": {"hub/web"}, "prod.1": {}, "prod.2": {"east/far"}, "prod.3": {"hub/web"}}, got, "each promotion has its own")
	hub := key("hub")
	var list PromotionList
	c.get("/promotions?cluster=hub", &list, hub...)
	require.Len(t, list.Items, 1)
	assert.Equal(t, "prod.3", *list.Items[0].Name)
	var stages PromotionStageList
	c.get("/promotion-stages", &stages, hub...)
	assert.Nil(t, stages.Items[0].LastPromotion, "it changed something else")
}

func TestPromotions_NeedADatabase(t *testing.T) {
	c := newTester(t, Options{})
	c.problem("/promotions", http.StatusNotImplemented, auth.CodeDatabaseRequired)
	c.problem("/promotion-stages", http.StatusNotImplemented, auth.CodeDatabaseRequired)
}
