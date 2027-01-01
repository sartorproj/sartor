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
		PRSettings:  &autoscalingv1alpha1.PRSettingsConfig{BaseBranch: "main"},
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
	matcher := promotions.NewMatcher(workloads, nil)
	of := func(cluster, name string) history.Workload {
		return history.Workload{Cluster: cluster, Namespace: "apps", Group: "apps", Kind: "Deployment", Name: name}
	}
	all := matcher.Select(stages, visible.Everything(), nil)
	require.Len(t, all, 2)
	// Nothing tells which one is meant of those in two clusters.
	assert.Equal(t, []history.Workload{of("east", "b"), of("east", "c"), of("hub", "a")}, all[0].Workloads)
	assert.True(t, all[0].Missing)
	assert.Empty(t, all[1].Workloads)
	assert.False(t, all[1].Missing)
	named := func(name string) func(history.Workload) bool {
		return func(w history.Workload) bool { return w.Name == name }
	}
	assert.Len(t, matcher.Select(stages, visible.Everything(), named("b"))[0].Workloads, 3)
	assert.Empty(t, matcher.Select(stages, visible.Everything(), named("other")))
	hub := matcher.Select(stages, visible.Exactly([]string{"hub"}), nil)
	require.Len(t, hub, 1)
	assert.Equal(t, []history.Workload{of("hub", "a")}, hub[0].Workloads)
	assert.Empty(t, matcher.Select(stages, visible.Exactly([]string{"hub"}), named("b")), "it exists, but not for them")
	assert.Empty(t, matcher.Select(stages, visible.Exactly([]string{"east"}), nil), "the stage is in another cluster")
	assert.Empty(t, matcher.Select(stages, access.In(access.Place{Namespaces: []string{"other"}}), nil), "the stage is in another namespace")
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
	_, err = promotions.List(ctx, db, promotions.Query{Limit: 1, Projects: func(string, string) bool { return true }})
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

// workloadsOf returns the workloads that the findings are about.
func workloadsOf(f kargo.Findings, workloads []promotions.Deployed) []history.Workload {
	c := promotions.Changes{Findings: f}
	promotions.NewMatcher(workloads, atelier()).Show(promotions.Key{}, &c, visible.Everything(), nil)
	return c.Workloads
}

// Argo CD is where its own workloads are, and only its Applications have no namespace.
func TestMatcher_NamespaceOfArgoCD(t *testing.T) {
	web := promotions.Deployed{Workload: history.Workload{Cluster: "a", Name: "web"}, Applications: []kargo.Application{{Name: "web"}}}
	server := promotions.Deployed{Workload: history.Workload{Cluster: "a", Namespace: "gitops", Name: "argocd-server"}, ArgoCD: true}
	in := func(namespace string) kargo.Findings {
		return kargo.Findings{Applications: []kargo.Application{{Namespace: namespace, Name: "web"}}}
	}
	for namespace, want := range map[string][2]int{"": {1, 1}, "argocd": {1, 0}, "gitops": {0, 1}, "team": {0, 0}} {
		assert.Len(t, workloadsOf(in(namespace), []promotions.Deployed{web}), want[0], namespace)
		assert.Len(t, workloadsOf(in(namespace), []promotions.Deployed{web, server}), want[1], namespace)
	}
}

// Without whole clusters, or if there can be something else, nobody gets to see it.
func TestShow_Whole(t *testing.T) {
	write := kargo.Write{Repository: repository, Branch: "main", Path: "apps"}
	workloads := []promotions.Deployed{
		{Workload: history.Workload{Cluster: "a", Namespace: "x", Name: "web"}, Applications: []kargo.Application{{Name: "web"}},
			WriteBack: &autoscalingv1alpha1.WriteBackConfig{Repository: "example/config", Path: "apps/web.yaml"}},
		{Workload: history.Workload{Cluster: "b", Namespace: "x", Name: "far"}, Applications: []kargo.Application{{Name: "far"}}},
	}
	apps := func(names ...string) (out []kargo.Application) {
		for _, n := range names {
			out = append(out, kargo.Application{Name: n})
		}
		return out
	}
	for name, c := range map[string]struct {
		findings kargo.Findings
		scope    visible.Scope
		want     bool
	}{
		"everything":           {kargo.Findings{MoreWrites: true}, visible.Everything(), true},
		"all of the cluster":   {kargo.Findings{Applications: apps("web"), Writes: []kargo.Write{write}}, visible.Exactly([]string{"a"}), true},
		"another cluster":      {kargo.Findings{Applications: apps("web", "far")}, visible.Exactly([]string{"a"}), false},
		"both clusters":        {kargo.Findings{Applications: apps("web", "far")}, visible.Exactly([]string{"a", "b"}), true},
		"not that of Kargo":    {kargo.Findings{Applications: apps("far")}, visible.Exactly([]string{"b"}), false},
		"unknown application":  {kargo.Findings{Applications: apps("web", "gone")}, visible.Exactly([]string{"a"}), false},
		"unknown file":         {kargo.Findings{Applications: apps("web"), Writes: []kargo.Write{{Repository: repository, Path: "x"}}}, visible.Exactly([]string{"a"}), false},
		"unknown branch":       {kargo.Findings{Applications: apps("web"), Writes: []kargo.Write{{Repository: repository, Path: "apps"}}}, visible.Exactly([]string{"a"}), false},
		"unknown Argo CD":      {kargo.Findings{Applications: apps("web"), Shard: true}, visible.Exactly([]string{"a"}), false},
		"unknown applications": {kargo.Findings{Applications: apps("web"), MoreApplications: true}, visible.Exactly([]string{"a"}), false},
		"nothing known":        {kargo.Findings{}, visible.Exactly([]string{"a"}), false},
		"a namespace":          {kargo.Findings{Applications: apps("web")}, access.In(access.Place{Namespaces: []string{"x"}}), false},
	} {
		changes := promotions.Changes{Findings: c.findings}
		promotions.NewMatcher(workloads, atelier()).Show(promotions.Key{Cluster: "a", Project: "x"}, &changes, c.scope, nil)
		assert.Equal(t, c.want, changes.Whole, name)
		assert.Equal(t, c.scope.All(), changes.Readable, "%s: a message can name anything", name)
		assert.True(t, changes.Whole || changes.Missing, name)
	}
}

func TestMatch_Paths(t *testing.T) {
	for name, c := range map[string]struct {
		kargo kargo.Write
		ours  autoscalingv1alpha1.WriteBackConfig
		want  bool
	}{
		"same file":               {kargo.Write{Repository: repository, Path: "a/b.yaml"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, true},
		"folder":                  {kargo.Write{Repository: repository + ".git", Branch: "main", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "./a/b.yaml"}, true},
		"whole repository":        {kargo.Write{Repository: "https://github.com/Example/Config", Path: "."}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml", Branch: "main"}, true},
		"autoscaler":              {kargo.Write{Repository: repository, Path: "hpa.yaml"}, autoscalingv1alpha1.WriteBackConfig{Path: "a.yaml", Autoscaler: &autoscalingv1alpha1.AutoscalerWriteBack{Path: "hpa.yaml"}}, true},
		"similar name":            {kargo.Write{Repository: repository, Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "ab/c.yaml"}, false},
		"next to it":              {kargo.Write{Repository: repository, Path: "a/c.yaml"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
		"other branch":            {kargo.Write{Repository: repository, Branch: "env/prod", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
		"main and master":         {kargo.Write{Repository: repository, Branch: "main", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml", Branch: "master"}, false},
		"same other branch":       {kargo.Write{Repository: repository, Branch: "env", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml", Branch: "env"}, true},
		"other repository":        {kargo.Write{Repository: repository + "2", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
		"other host":              {kargo.Write{Repository: "https://git.example.com/example/config", Path: "a"}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
		"folder with other files": {kargo.Write{Repository: repository, Path: "a", Overwrites: true, Merged: true}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
		"replaced file":           {kargo.Write{Repository: repository, Path: "a/b.yaml", Overwrites: true, Merged: true}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, true},
		"step with a condition":   {kargo.Write{Repository: repository, Path: "a/b.yaml", Maybe: true}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
		"branch that is unknown":  {kargo.Write{Repository: repository, Path: "a/b.yaml", BranchUnknown: true}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
		"path that is unknown":    {kargo.Write{Repository: repository}, autoscalingv1alpha1.WriteBackConfig{Path: "a/b.yaml"}, false},
	} {
		c.ours.Repository = "example/config"
		if c.kargo.Branch == "" && !c.kargo.BranchUnknown {
			c.kargo.Branch = "main"
		}
		got := workloadsOf(kargo.Findings{Writes: []kargo.Write{c.kargo}}, []promotions.Deployed{{WriteBack: &c.ours}})
		assert.Equal(t, c.want, len(got) == 1, name)
	}
}

// Whatever is in doubt gives no workload, and says so.
func TestShow_Missing(t *testing.T) {
	file := func(cluster, name, component, path string) promotions.Deployed {
		return promotions.Deployed{Workload: history.Workload{Cluster: cluster, Name: name, Component: component},
			WriteBack: &autoscalingv1alpha1.WriteBackConfig{Repository: "example/config", Path: path}}
	}
	web := promotions.Deployed{Workload: history.Workload{Cluster: "a", Name: "web"}, Applications: []kargo.Application{{Name: "web"}}}
	server := func(cluster, namespace string) promotions.Deployed {
		return promotions.Deployed{Workload: history.Workload{Cluster: cluster, Namespace: namespace, Name: "server"}, ArgoCD: true}
	}
	apart := promotions.Deployed{Workload: history.Workload{Cluster: "a", Name: "apart"}, Applications: []kargo.Application{{Namespace: "gitops-2", Name: "web"}}}
	app := func(namespace string) []kargo.Application {
		return []kargo.Application{{Namespace: namespace, Name: "web"}}
	}
	write := func(w kargo.Write) []kargo.Write {
		w.Repository = repository
		return []kargo.Write{w}
	}
	for name, c := range map[string]struct {
		findings  kargo.Findings
		workloads []promotions.Deployed
		want      []string
		missing   bool
	}{
		"one Argo CD":                {kargo.Findings{Applications: app("")}, []promotions.Deployed{web, server("a", "gitops")}, []string{"web"}, false},
		"a shard":                    {kargo.Findings{Applications: app(""), Shard: true}, []promotions.Deployed{web, server("a", "gitops")}, nil, true},
		"files of a shard":           {kargo.Findings{Shard: true, Writes: write(kargo.Write{Branch: "main", Path: "v.yaml"})}, []promotions.Deployed{file("a", "web", "", "v.yaml")}, []string{"web"}, false},
		"two in a cluster":           {kargo.Findings{Applications: app("")}, []promotions.Deployed{web, server("a", "gitops"), server("a", "gitops-2")}, nil, true},
		"two and a namespace":        {kargo.Findings{Applications: app("gitops-2")}, []promotions.Deployed{web, server("a", "gitops"), server("a", "gitops-2")}, nil, true},
		"two and a known one":        {kargo.Findings{Applications: app("gitops-2")}, []promotions.Deployed{web, apart, server("a", "gitops"), server("a", "gitops-2")}, []string{"apart"}, false},
		"one in each cluster":        {kargo.Findings{Applications: app("")}, []promotions.Deployed{web, server("a", "gitops"), server("b", "gitops")}, nil, true},
		"copy into a folder":         {kargo.Findings{Writes: write(kargo.Write{Branch: "main", Path: "envs", Overwrites: true, Merged: true})}, []promotions.Deployed{file("a", "web", "", "envs/v.yaml")}, nil, true},
		"copy with a condition":      {kargo.Findings{Writes: write(kargo.Write{Branch: "main", Path: "v.yaml", Maybe: true})}, []promotions.Deployed{file("a", "web", "", "v.yaml")}, nil, true},
		"the default branch":         {kargo.Findings{Writes: write(kargo.Write{Path: "v.yaml"})}, []promotions.Deployed{file("a", "web", "", "v.yaml")}, nil, true},
		"another default branch":     {kargo.Findings{Writes: write(kargo.Write{Path: "v.yaml"})}, []promotions.Deployed{file("a", "web", "trunk", "v.yaml")}, nil, true},
		"a file nobody knows":        {kargo.Findings{Writes: write(kargo.Write{Branch: "main", Path: "x.yaml"})}, []promotions.Deployed{file("a", "web", "", "v.yaml")}, nil, false},
		"a file of the Application":  {kargo.Findings{Applications: app(""), Writes: write(kargo.Write{Branch: "main", Path: "v.yaml"})}, []promotions.Deployed{web, file("a", "web", "main", "v.yaml")}, []string{"web"}, false},
		"a file of another workload": {kargo.Findings{Applications: app(""), Writes: write(kargo.Write{Branch: "main", Path: "v.yaml"})}, []promotions.Deployed{web, file("a", "other", "", "v.yaml")}, []string{"web"}, true},
	} {
		changes := promotions.Changes{Findings: c.findings}
		promotions.NewMatcher(c.workloads, atelier()).Show(promotions.Key{}, &changes, visible.Everything(), nil)
		got := make([]string, 0, len(changes.Workloads))
		for _, w := range changes.Workloads {
			got = append(got, w.Name)
		}
		assert.ElementsMatch(t, c.want, got, name)
		assert.Equal(t, c.missing, changes.Missing, name)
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
	const render = "{uses: delete, config: {path: src/apps}}, {uses: helm-template, config: {outPath: src/apps}}"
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
	assert.Contains(t, one[0].Message, "A stage of Kargo also replaces this file or its resources.")
	assert.NotContains(t, one[0].Message, "prod", "not everybody who reads it may see the stage")
	assert.Len(t, warnings(stage("a", render), stage("b", render)), 1)

	// Nobody claims that a step overwrites something when that isn't known.
	const unknown = "Before. It is unknown whether a stage of Kargo changes the resources in the file of spec.writeBack too, because Sartor can't tell what all of its steps do."
	for _, step := range []string{
		"{uses: our-own-step}", `{uses: copy, config: {outPath: "src/${{ outputs.a.b }}"}}`,
		"{uses: yaml-merge, config: {inFiles: [src/apps/web.yaml, b.yaml], outFile: src/apps/web.yaml}}",
		"{uses: copy, config: {outPath: src/apps}}", `{uses: copy, if: "${{ vars.x }}", config: {outPath: src/apps/web.yaml}}`,
		"{uses: yaml-update, config: {path: src/apps/web.yaml, updates: [{key: spec.template.spec.containers.0.resources.limits.cpu}]}}",
	} {
		assert.Empty(t, warnings(stage("a", step)), step)
		assert.Equal(t, unknown, note, step)
	}
	assert.Empty(t, warnings(stage("elsewhere", "{uses: yaml-merge, config: {inFiles: [src/a.yaml, b.yaml], outFile: src/a.yaml}}")))
	assert.Equal(t, "Before.", note)
	assert.Len(t, warnings(stage("a", "{uses: copy, config: {outPath: src/apps/web.yaml}}")), 1)
	assert.Len(t, warnings(stage("both", render+", {uses: our-own-step}")), 1)
	assert.Equal(t, "Before.", note, "the warning says it already")
	// It is only sure that both use the same branch if both name it.
	settings := atelier()
	settings.Spec.PRSettings = nil
	tailoring.Status.GitOps = &autoscalingv1alpha1.GitOpsStatus{Note: "Before."}
	require.NoError(t, promotions.Warn(t.Context(), db, tailoring, settings))
	assert.Empty(t, tailoring.Status.GitOps.Warnings)
	assert.Equal(t, unknown, tailoring.Status.GitOps.Note)
	tailoring.Spec.WriteBack = autoscalingv1alpha1.WriteBackConfig{}
	assert.Empty(t, warnings(), "it only recommends")
	assert.Equal(t, "Before.", note)
}

// Only a setting that Sartor writes too makes a difference.
func TestWarnings_Settings(t *testing.T) {
	db := databasetest.New(t)
	fleettest.NewCluster(t, db, "hub", object(t, `kind: Stage
metadata: {name: prod, namespace: shop}
spec: {promotionTemplate: {spec: {steps: [
  {uses: git-clone, config: {repoURL: "%s", checkout: [{branch: "${{ outputs.b }}", path: other}, {branch: main, path: src}]}},
  {uses: yaml-update, config: {path: src/v.yaml, updates: [{key: spec.values.worker.resources.limits.cpu}, {key: api.resources.limits}, {key: web.compute.limits.cpu}]}},
  {uses: copy, config: {outPath: other/other.yaml}}, {uses: git-push, config: {path: other}}, {uses: git-push, config: {path: src}}]}}}`, repository))
	const helm, flux = autoscalingv1alpha1.WriteBackTypeHelm, autoscalingv1alpha1.WriteBackTypeFluxHelmRelease
	container := func(path string) []autoscalingv1alpha1.ContainerValuePath {
		return []autoscalingv1alpha1.ContainerValuePath{{Name: "a", ValuePath: "x.resources"}, {Name: "b", ValuePath: path}}
	}
	for name, c := range map[string]struct {
		ours          autoscalingv1alpha1.WriteBackConfig
		warned, noted bool
	}{
		"same setting":           {autoscalingv1alpha1.WriteBackConfig{Type: helm, HelmValuePath: "api.resources"}, true, false},
		"another component":      {autoscalingv1alpha1.WriteBackConfig{Type: helm, HelmValuePath: "web.resources"}, false, false},
		"without resources":      {autoscalingv1alpha1.WriteBackConfig{Type: helm, HelmValuePath: "web.compute"}, true, false},
		"similar name":           {autoscalingv1alpha1.WriteBackConfig{Type: helm, HelmValuePath: "api.res"}, false, false},
		"one of the containers":  {autoscalingv1alpha1.WriteBackConfig{Type: helm, Containers: container("api.resources")}, true, false},
		"none of the containers": {autoscalingv1alpha1.WriteBackConfig{Type: helm, Containers: container("y.resources")}, false, false},
		"item of a list":         {autoscalingv1alpha1.WriteBackConfig{Type: helm, HelmValuePath: "sets[name=a].resources"}, false, true},
		"path not set":           {autoscalingv1alpha1.WriteBackConfig{Type: helm}, false, true},
		"HelmRelease":            {autoscalingv1alpha1.WriteBackConfig{Type: flux, HelmValuePath: "worker.resources"}, true, false},
		"other in a HelmRelease": {autoscalingv1alpha1.WriteBackConfig{Type: flux, HelmValuePath: "web.resources"}, false, true},
		"manifest":               {autoscalingv1alpha1.WriteBackConfig{Type: autoscalingv1alpha1.WriteBackTypeRaw}, false, true},
		"file of the autoscaler": {autoscalingv1alpha1.WriteBackConfig{Path: "a.yaml", Autoscaler: &autoscalingv1alpha1.AutoscalerWriteBack{Path: "v.yaml"}}, false, false},
		"unknown branch":         {autoscalingv1alpha1.WriteBackConfig{Path: "other.yaml"}, false, true},
	} {
		if c.ours.Path == "" {
			c.ours.Path = "./v.yaml"
		}
		c.ours.Repository = "example/config"
		tailoring := &autoscalingv1alpha1.Tailoring{
			Spec:   autoscalingv1alpha1.TailoringSpec{WriteBack: c.ours},
			Status: autoscalingv1alpha1.TailoringStatus{GitOps: &autoscalingv1alpha1.GitOpsStatus{}},
		}
		require.NoError(t, promotions.Warn(t.Context(), db, tailoring, atelier()))
		assert.Equal(t, c.warned, len(tailoring.Status.GitOps.Warnings) == 1, name)
		assert.Equal(t, c.noted, tailoring.Status.GitOps.Note != "", name)
	}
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
	ofA := func(p *promotions.Promotion) bool { return p.Stage == "a" }
	assert.Equal(t, []string{"a.2", "a.1", "new"}, names(promotions.Query{Limit: 10, Keep: ofA}))
	assert.Equal(t, []string{"a.2", "a.1"}, names(promotions.Query{Limit: 2, Keep: ofA}))
	in := func(name string) func(string, string) bool {
		return func(cluster, project string) bool { return cluster+"/"+project == name }
	}
	assert.Equal(t, []string{"b.2", "a.2"}, names(promotions.Query{Limit: 2, Projects: in("hub/shop")}))
	assert.Empty(t, names(promotions.Query{Limit: 2, Projects: in("hub/other")}))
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

	many := make([]client.Object, 0, 2100)
	for i := range cap(many) {
		many = append(many, promotion(t, fmt.Sprintf("m.%04d", i), "m", "2026-01-05T00:00:00Z", ""))
	}
	many = append(many, promotion(t, "last", "a", "2026-01-01T00:00:00Z", ""))
	fleettest.NewCluster(t, db, "many", many...)
	assert.Equal(t, []string{"a.2", "a.1", "last", "new"}, names(promotions.Query{Limit: 10, Keep: ofA}), "also after many others")
	_, err = db.Exec(t.Context(), "DELETE FROM clusters WHERE name = 'many'")
	require.NoError(t, err)

	// An agent that doesn't read Kargo any more removes everything.
	c.Send(t)
	assert.Empty(t, names(promotions.Query{Limit: 10}))
}
