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
package promotions_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/kargo"
	"github.com/sartorproj/sartor/internal/kargo/promotions"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/visible"
)

const repository = "https://github.com/example/config"

func object(t *testing.T, manifest string, args ...any) client.Object {
	t.Helper()
	u := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal([]byte("apiVersion: kargo.akuity.io/v1alpha1\n"+fmt.Sprintf(manifest, args...)), &u.Object))
	return u
}

func promotion(t *testing.T, name, stage, at, steps string) client.Object {
	return object(t, `kind: Promotion
metadata: {name: %s, namespace: shop, creationTimestamp: "%s"}
spec: {stage: %s, freight: f1, steps: [%s]}
status: {phase: Succeeded}`, name, at, stage, steps)
}

func deployed(name, application string) client.Object {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps", Annotations: map[string]string{
		"argocd.argoproj.io/tracking-id": application + ":apps/Deployment:apps/" + name,
	}}}
}

func atelier() *autoscalingv1alpha1.Atelier {
	return &autoscalingv1alpha1.Atelier{Spec: autoscalingv1alpha1.AtelierSpec{
		GitProvider: autoscalingv1alpha1.GitProviderConfig{Type: autoscalingv1alpha1.GitProviderGitHub},
	}}
}

func TestStages(t *testing.T) {
	db := databasetest.New(t)
	fleettest.NewCluster(t, db, "hub",
		object(t, `kind: Stage
metadata: {name: test, namespace: shop}
spec: {promotionTemplate: {spec: {steps: [{task: {name: a}}]}}}
status:
  health: {status: Healthy}
  lastPromotion: {name: test.1}
  currentPromotion: {name: gone}
  freightHistory: [{items: {a: {name: f0}, b: {name: f1, images: [{repoURL: example.com/web, tag: v1}]}}}]`),
		object(t, "kind: Stage\nmetadata: {name: new, namespace: shop}\nspec: {}"),
		promotion(t, "test.1", "test", "2026-01-01T00:00:00Z", "{uses: argocd-update, config: {apps: [{name: web-a}, {name: web-b}, {name: apart, namespace: team}, {name: twice}]}}"),
		deployed("a", "web-a"), deployed("here", "twice"),
	)
	fleettest.NewCluster(t, db, "east", deployed("b", "web-b"), deployed("other", "x"), deployed("c", "team_apart"), deployed("there", "twice"))

	stages, err := promotions.Stages(t.Context(), db)
	require.NoError(t, err)
	require.Len(t, stages, 2)
	if stages[0].Stage != "test" {
		stages[0], stages[1] = stages[1], stages[0]
	}
	s := stages[0]
	assert.Equal(t, promotions.Key{Cluster: "hub", Project: "shop", Stage: "test"}, s.Key)
	assert.Equal(t, "Healthy", s.Health)
	assert.Equal(t, "f1", s.Freight.Name, "that of the last promotion")
	assert.Len(t, s.Freight.Images, 1)
	assert.Equal(t, "Succeeded", s.Last.Phase)
	assert.Nil(t, s.Current, "the agent hasn't sent it")
	assert.Nil(t, stages[1].Freight)

	workloads, err := promotions.Workloads(t.Context(), db, nil, nil)
	require.NoError(t, err)
	promotions.Match(stages, workloads, nil)
	of := func(cluster, name string) history.Workload {
		return history.Workload{Cluster: cluster, Namespace: "apps", Group: "apps", Kind: "Deployment", Name: name}
	}
	// The one in two clusters is most likely that of the Argo CD next to Kargo.
	assert.Equal(t, []history.Workload{of("east", "b"), of("east", "c"), of("hub", "a"), of("hub", "here")}, stages[0].Workloads)
	assert.Empty(t, stages[1].Workloads)

	assert.Len(t, promotions.Select(stages, visible.Everything(), nil), 2)
	named := func(name string) func(history.Workload) bool {
		return func(w history.Workload) bool { return w.Name == name }
	}
	assert.Len(t, promotions.Select(stages, visible.Everything(), named("b"))[0].Workloads, 4)
	assert.Empty(t, promotions.Select(stages, visible.Everything(), named("other")))
	hub := promotions.Select(stages, visible.Exactly([]string{"hub"}), nil)
	require.Len(t, hub, 1)
	assert.Equal(t, []history.Workload{of("hub", "a"), of("hub", "here")}, hub[0].Workloads)
	assert.Empty(t, promotions.Select(stages, visible.Exactly([]string{"hub"}), named("b")), "it exists, but not for them")
	assert.Empty(t, promotions.Select(stages, visible.Exactly([]string{"east"}), nil), "the stage is in another cluster")
	assert.Empty(t, promotions.Select(stages, access.In(access.Place{Namespaces: []string{"other"}}), nil), "the stage is in another namespace")
}

// Workloads are those of operators too, and those that only a Tailoring tells about.
func TestWorkloads(t *testing.T) {
	db := databasetest.New(t)
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	fleettest.NewCluster(t, db, "hub", deployed("web", "web"), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": map[string]any{"name": "db", "namespace": "apps", "annotations": map[string]any{
			"argocd.argoproj.io/tracking-id": "data:postgresql.cnpg.io/Cluster:apps/db",
		}},
	}})
	tailoring := func(name string, status *autoscalingv1alpha1.GitOpsStatus) autoscalingv1alpha1.Tailoring {
		return autoscalingv1alpha1.Tailoring{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps"},
			Spec:       autoscalingv1alpha1.TailoringSpec{Target: autoscalingv1alpha1.TargetRef{Cluster: "home", Kind: "Deployment", Name: name}},
			Status:     autoscalingv1alpha1.TailoringStatus{GitOps: status},
		}
	}
	read := func(kinds *targetkind.Registry) map[string][]kargo.Application {
		t.Helper()
		list, err := promotions.Workloads(t.Context(), db, kinds, []autoscalingv1alpha1.Tailoring{
			tailoring("own", &autoscalingv1alpha1.GitOpsStatus{Owners: []autoscalingv1alpha1.GitOpsOwner{
				{Tool: autoscalingv1alpha1.GitOpsToolFlux, Name: "flux"}, {Tool: autoscalingv1alpha1.GitOpsToolArgoCD, Namespace: "argocd", Name: "own"},
			}}),
			tailoring("unknown", nil),
		})
		require.NoError(t, err)
		out := map[string][]kargo.Application{}
		for _, w := range list {
			out[w.Cluster+"/"+w.Kind+"/"+w.Name] = w.Applications
		}
		return out
	}
	want := map[string][]kargo.Application{"hub/Deployment/web": {{Name: "web"}}, "home/Deployment/own": {{Namespace: "argocd", Name: "own"}}}
	assert.Equal(t, want, read(nil))
	want["hub/Cluster/db"] = []kargo.Application{{Name: "data"}}
	assert.Equal(t, want, read(kinds))
}

// Without the database, nobody is told that there are no promotions.
func TestDatabaseFails(t *testing.T) {
	db := databasetest.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := promotions.Stages(ctx, db)
	require.ErrorIs(t, err, context.Canceled)
	_, err = promotions.List(ctx, db, promotions.Query{Limit: 1})
	require.ErrorIs(t, err, context.Canceled)
	_, err = promotions.Workloads(ctx, db, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	tailoring := &autoscalingv1alpha1.Tailoring{
		Spec:   autoscalingv1alpha1.TailoringSpec{WriteBack: autoscalingv1alpha1.WriteBackConfig{Path: "web.yaml"}},
		Status: autoscalingv1alpha1.TailoringStatus{GitOps: &autoscalingv1alpha1.GitOpsStatus{Note: "Before."}},
	}
	require.ErrorIs(t, promotions.Warn(ctx, db, tailoring, atelier()), context.Canceled)
	assert.Equal(t, &autoscalingv1alpha1.GitOpsStatus{Note: "Before."}, tailoring.Status.GitOps)
}

// An Application in several clusters, none of which has Kargo, can be any of them.
func TestMatch_Ambiguous(t *testing.T) {
	app := []kargo.Application{{Name: "web"}}
	stages := []promotions.Stage{{Key: promotions.Key{Cluster: "hub"}, Findings: kargo.Findings{Applications: app}}}
	promotions.Match(stages, []promotions.Deployed{
		{Workload: history.Workload{Cluster: "a", Name: "web"}, Applications: app}, {Workload: history.Workload{Cluster: "b", Name: "web"}, Applications: app},
	}, nil)
	assert.Empty(t, stages[0].Workloads)
}

func TestMatch_Paths(t *testing.T) {
	for name, c := range map[string]struct {
		kargo kargo.Write
		ours  autoscalingv1alpha1.WriteBackConfig
		want  bool
	}{
		"same file":            {kargo.Write{Repository: repository, Path: "a/b.yaml"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, true},
		"folder":               {kargo.Write{Repository: repository + ".git", Branch: "main", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "./a/b.yaml"}, true},
		"whole repository":     {kargo.Write{Repository: "https://github.com/Example/Config", Path: "."}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml", Branch: "main"}, true},
		"autoscaler":           {kargo.Write{Repository: repository, Path: "hpa.yaml"}, autoscalingv1alpha1.WriteBackConfig{Path: "a.yaml", Autoscaler: &autoscalingv1alpha1.AutoscalerWriteBack{Path: "hpa.yaml"}}, true},
		"similar name":         {kargo.Write{Repository: repository, Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "ab/c.yaml"}, false},
		"next to it":           {kargo.Write{Repository: repository, Path: "a/c.yaml"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
		"other branch":         {kargo.Write{Repository: repository, Branch: "env/prod", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
		"main and master":      {kargo.Write{Repository: repository, Branch: "main", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml", Branch: "master"}, false},
		"same other branch":    {kargo.Write{Repository: repository, Branch: "env", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml", Branch: "env"}, true},
		"other repository":     {kargo.Write{Repository: repository + "2", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
		"other host":           {kargo.Write{Repository: "https://git.example.com/example/config", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
		"path that is unknown": {kargo.Write{Repository: repository}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
	} {
		c.ours.Repository = "example/config"
		stages := []promotions.Stage{{Findings: kargo.Findings{Writes: []kargo.Write{c.kargo}}}}
		promotions.Match(stages, []promotions.Deployed{{WriteBack: &c.ours}}, atelier())
		assert.Equal(t, c.want, len(stages[0].Workloads) == 1, name)
	}
}

func TestWarnings(t *testing.T) {
	db := databasetest.New(t)
	stage := func(name, step string) client.Object {
		return object(t, `kind: Stage
metadata: {name: %s, namespace: shop}
spec: {promotionTemplate: {spec: {steps: [
  {uses: git-clone, config: {repoURL: "%s", checkout: [{branch: main, path: src}]}}, %s, {uses: git-push, config: {path: src}}]}}}`, name, repository, step)
	}
	const render = "{uses: helm-template, config: {outPath: src/apps}}"
	tailoring := &autoscalingv1alpha1.Tailoring{Spec: autoscalingv1alpha1.TailoringSpec{
		WriteBack: autoscalingv1alpha1.WriteBackConfig{Repository: "example/config", Path: "apps/web.yaml"},
	}}
	note := ""
	warnings := func(objects ...client.Object) []autoscalingv1alpha1.GitOpsWarning {
		t.Helper()
		if objects != nil {
			_, err := db.Exec(t.Context(), "DELETE FROM clusters")
			require.NoError(t, err)
			fleettest.NewCluster(t, db, "hub", objects...)
		}
		tailoring.Status.GitOps = &autoscalingv1alpha1.GitOpsStatus{Note: "Before."}
		require.NoError(t, promotions.Warn(t.Context(), db, tailoring, atelier()))
		note = tailoring.Status.GitOps.Note
		return tailoring.Status.GitOps.Warnings
	}
	assert.Empty(t, warnings(), "no agent")
	before := tailoring.Status.GitOps.DeepCopy()
	assert.Empty(t, warnings(deployed("web", "web")), "no Kargo")
	assert.Equal(t, before, tailoring.Status.GitOps, "nothing at all is different")
	assert.Empty(t, warnings(stage("image", "{uses: kustomize-set-image, config: {path: src/apps}}")), "the image is all that Kargo changes")
	assert.Equal(t, "Before.", note)
	one := warnings(stage("prod", render), stage("image", "{uses: kustomize-set-image, config: {path: src/apps}}"))
	require.Len(t, one, 1)
	assert.Equal(t, autoscalingv1alpha1.GitOpsOtherWriter, one[0].Reason)
	assert.Contains(t, one[0].Message, "The Kargo stage shop/prod also replaces ")
	five := warnings(stage("a", render), stage("b", render), stage("c", render), stage("d", render), stage("e", render))
	assert.Contains(t, five[0].Message, "The Kargo stages shop/a, shop/b, shop/c and 2 more also replace ")

	// Nobody claims that a step overwrites something when that isn't known.
	assert.Empty(t, warnings(stage("custom", "{uses: our-own-step}"), stage("path", `{uses: copy, config: {outPath: "src/${{ outputs.a.b }}"}}`),
		stage("merge", "{uses: yaml-merge, config: {inFiles: [src/apps/web.yaml, b.yaml], outFile: src/apps/web.yaml}}"),
		stage("elsewhere", "{uses: yaml-merge, config: {inFiles: [src/a.yaml, b.yaml], outFile: src/a.yaml}}")))
	assert.Equal(t, "Before. It is unknown whether the Kargo stages shop/custom, shop/merge, shop/path can change the file of spec.writeBack too, "+
		"because Sartor can't tell what all of the steps do.", note)
	assert.Len(t, warnings(stage("both", render+", {uses: our-own-step}")), 1)
	assert.Equal(t, "Before.", note, "the warning says it already")
	tailoring.Spec.WriteBack = autoscalingv1alpha1.WriteBackConfig{}
	assert.Empty(t, warnings(), "it only recommends")
	assert.Equal(t, "Before.", note)
}

func TestList(t *testing.T) {
	db := databasetest.New(t)
	c := fleettest.NewCluster(t, db, "hub",
		promotion(t, "a.1", "a", "2026-01-01T00:00:00Z", ""), promotion(t, "a.2", "a", "2026-01-02T00:00:00Z", ""),
		promotion(t, "b.1", "b", "2026-01-02T00:00:00Z", ""), promotion(t, "b.2", "b", "2026-01-03T00:00:00Z", ""),
		object(t, "kind: Promotion\nmetadata: {name: new, namespace: shop, creationTimestamp: \"2025-01-01T00:00:00Z\"}\nspec: {stage: a, freight: f9}"))
	names := func(q promotions.Query) (out []string) {
		t.Helper()
		list, err := promotions.List(t.Context(), db, q)
		require.NoError(t, err)
		for _, p := range list {
			out = append(out, p.Name)
		}
		return out
	}
	assert.Equal(t, []string{"b.2", "a.2", "b.1", "a.1", "new"}, names(promotions.Query{Limit: 10}))
	assert.Equal(t, []string{"a.2", "a.1", "new"}, names(promotions.Query{Limit: 10, Stages: []promotions.Key{{Cluster: "hub", Project: "shop", Stage: "a"}}}))
	assert.Empty(t, names(promotions.Query{Limit: 10, Stages: []promotions.Key{}}))
	first, third := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, []string{"a.2", "b.1", "a.1"}, names(promotions.Query{Limit: 10, Since: &first, Before: &third}))
	var all []string
	var after *promotions.Position
	for {
		list, err := promotions.List(t.Context(), db, promotions.Query{Limit: 1, After: after})
		require.NoError(t, err)
		if len(list) == 0 {
			break
		}
		all = append(all, list[0].Name)
		after = &promotions.Position{CreatedAt: list[0].CreatedAt, ID: list[0].ID()}
	}
	assert.Equal(t, []string{"b.2", "a.2", "b.1", "a.1", "new"}, all)

	list, err := promotions.List(t.Context(), db, promotions.Query{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, "Pending", list[4].Phase)
	assert.Equal(t, "f9", list[4].Freight.Name)

	// An agent that doesn't read Kargo any more removes everything.
	c.Send(t)
	assert.Empty(t, names(promotions.Query{Limit: 10}))
}
