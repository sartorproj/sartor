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
package promotions

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/gitops/owner"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/kargo"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/visible"
)

// Deployed is a workload and what Sartor knows about how it is deployed.
type Deployed struct {
	history.Workload
	// Applications are the Applications of Argo CD that it is in.
	Applications []kargo.Application
	// WriteBack is where Sartor changes it, or nil if it doesn't.
	WriteBack *autoscalingv1alpha1.WriteBackConfig
	// ArgoCD is true if it is a part of Argo CD itself.
	ArgoCD bool
}

// partOf is a label. The manifests and the Helm chart of Argo CD set it to argoCD.
const (
	partOf = "app.kubernetes.io/part-of"
	argoCD = "argocd"
)

// Workloads returns the workloads in the clusters with an agent that Argo CD deploys or
// consists of, and those of the Tailorings. kinds can be nil.
func Workloads(
	ctx context.Context, db *database.DB, kinds *targetkind.Registry, tailorings []autoscalingv1alpha1.Tailoring,
) ([]Deployed, error) {
	groups, names := slices.Repeat([]string{"apps"}, 3), []string{"Deployment", "StatefulSet", "DaemonSet"}
	if kinds != nil {
		for _, d := range kinds.Definitions() {
			groups, names = append(groups, d.Group), append(names, d.Kind.Kind)
		}
	}
	var out []Deployed
	seen := map[history.Workload]bool{}
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var w history.Workload
		var raw []byte
		if err := rows.Scan(&w.Cluster, &w.Group, &w.Kind, &w.Namespace, &w.Name, &raw); err != nil {
			return err
		}
		var m metav1.ObjectMeta
		if err := json.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("%s %s/%s in %s: %w", w.Kind, w.Namespace, w.Name, w.Cluster, err)
		}
		apps := applications(owner.Detect(schema.GroupKind{Group: w.Group, Kind: w.Kind}, &m))
		if own := m.Labels[partOf] == argoCD; own || apps != nil {
			seen[w] = apps != nil
			out = append(out, Deployed{Workload: w, Applications: apps, ArgoCD: own})
		}
		return nil
	}, `SELECT c.name, o.api_group, o.kind, o.namespace, o.name, o.content->'metadata' FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id
		WHERE (o.api_group, o.kind) IN (SELECT * FROM unnest($1::text[], $2::text[]))
			AND (o.content->'metadata'->'annotations' ? $3 OR o.content->'metadata'->'labels' ? $4
				OR o.content->'metadata'->'labels'->>$5 = $6)`,
		groups, names, owner.ArgoCDTrackingID, owner.ArgoCDInstance, partOf, argoCD)
	if err != nil {
		return nil, fmt.Errorf("reading the workloads of Argo CD: %w", err)
	}
	for i := range tailorings {
		t := &tailorings[i]
		id := t.TargetIdentity()
		d := Deployed{Workload: history.Workload{
			Cluster: id.Cluster, Namespace: id.Namespace, Group: id.Group, Kind: id.Kind, Name: id.Name, Component: id.Component,
		}}
		if d.Cluster == "" {
			d.Cluster = store.ClusterOf(t)
		}
		object := d.Workload
		object.Component = ""
		if t.Status.GitOps != nil && !seen[object] {
			d.Applications = applications(t.Status.GitOps.Owners)
		}
		if t.Spec.WriteBack.Path != "" {
			d.WriteBack = &t.Spec.WriteBack
		}
		if d.Applications != nil || d.WriteBack != nil {
			out = append(out, d)
		}
	}
	return out, nil
}

func applications(owners []autoscalingv1alpha1.GitOpsOwner) []kargo.Application {
	var out []kargo.Application
	for _, o := range owners {
		if o.Tool == autoscalingv1alpha1.GitOpsToolArgoCD {
			out = append(out, kargo.Application{Namespace: o.Namespace, Name: o.Name})
		}
	}
	return out
}

func compare(a, b history.Workload) int {
	return cmp.Or(
		strings.Compare(a.Cluster, b.Cluster), strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Kind, b.Kind),
		strings.Compare(a.Name, b.Name), strings.Compare(a.Component, b.Component), strings.Compare(a.Group, b.Group),
	)
}

// Matcher finds the workloads that Kargo changes.
type Matcher struct {
	applications map[kargo.Application][]history.Workload
	// argoCD is where Argo CD itself runs.
	argoCD map[place]bool
	// written are the workloads whose files Sartor changes, by repository and path.
	written map[fileKey][]Deployed
	atelier *autoscalingv1alpha1.Atelier
	// repositories are the names of those that Kargo writes to, by address.
	repositories map[string]string
}

// place is a namespace in a cluster.
type place struct{ cluster, namespace string }

type fileKey struct{ repository, path string }

// NewMatcher returns one for these workloads. atelier can be nil.
func NewMatcher(workloads []Deployed, atelier *autoscalingv1alpha1.Atelier) *Matcher {
	m := &Matcher{
		applications: map[kargo.Application][]history.Workload{}, argoCD: map[place]bool{}, written: map[fileKey][]Deployed{},
		atelier: atelier, repositories: map[string]string{},
	}
	for _, w := range workloads {
		if w.ArgoCD {
			m.argoCD[place{w.Cluster, w.Namespace}] = true
		}
		for _, a := range w.Applications {
			m.applications[a] = append(m.applications[a], w.Workload)
		}
		if w.WriteBack != nil && atelier != nil {
			if name := repositoryOf(atelier, w.WriteBack.Repository); name != "" {
				seen := map[string]bool{}
				for _, p := range filesOf(w.WriteBack) {
					for {
						if !seen[p] {
							seen[p] = true
							m.written[fileKey{name, p}] = append(m.written[fileKey{name, p}], w)
						}
						if p == kargo.RootPath {
							break
						}
						p = path.Dir(p)
					}
				}
			}
		}
	}
	return m
}

// application returns the workloads of an Application, or none if Sartor can't tell.
func (m *Matcher) application(a kargo.Application, shard bool) []history.Workload {
	clusters := map[string]bool{}
	home := argoCD // The default, for one in a cluster without an agent.
	for p := range m.argoCD {
		clusters[p.cluster] = true
		home = p.namespace
	}
	// Workloads don't say which Argo CD they are from, and nothing tells which one the
	// controller of Kargo uses.
	if shard || len(clusters) > 1 {
		return nil
	}
	var list []history.Workload
	if len(m.argoCD) > 1 {
		// In one cluster, a namespace is enough, but not all workloads have it.
		if a.Namespace != "" {
			list = m.applications[a]
		}
	} else {
		a.Namespace = cmp.Or(a.Namespace, home)
		list = m.applications[a]
		if a.Namespace == home {
			// Workloads leave out the namespace of an Application that is in that of Argo CD.
			list = slices.Concat(list, m.applications[kargo.Application{Name: a.Name}])
		}
	}
	// It deploys to one cluster, so others with its name belong to an Argo CD that Sartor
	// doesn't know.
	if slices.ContainsFunc(list, func(w history.Workload) bool { return w.Cluster != list[0].Cluster }) {
		return nil
	}
	return list
}

// certainty is how sure it is that Kargo changes the file of a workload.
type certainty int

const (
	// possible is for a branch or path that can be the same.
	possible certainty = iota
	// located is for the same path on the same branch.
	located
	// certain is for a step that surely changes the file.
	certain
)

// files returns the workloads for which Sartor changes a file that is in what Kargo
// writes to.
func (m *Matcher) files(k kargo.Write, needed certainty) []history.Workload {
	if k.Path == "" {
		return nil
	}
	name, ok := m.repositories[k.Repository]
	if !ok && m.atelier != nil {
		name = repositoryOf(m.atelier, k.Repository)
		m.repositories[k.Repository] = name
	}
	var out []history.Workload
	for _, w := range m.written[fileKey{name, k.Path}] {
		branch, sure := sameBranch(k, w.WriteBack, m.atelier)
		if !branch || needed >= located && !sure ||
			needed == certain && (k.Maybe || k.Merged && !isFile(k.Path, w.WriteBack)) {
			continue
		}
		out = append(out, w.Workload)
	}
	return out
}

// workloads finds those in the Applications of Argo CD that the steps update, or else
// those whose files in Git they change. It returns whether some can be missing.
func (m *Matcher) workloads(f *kargo.Findings) ([]history.Workload, bool) {
	found := map[history.Workload]bool{}
	missing := f.Incomplete()
	for _, a := range f.Applications {
		list := m.application(a, f.Shard)
		missing = missing || len(list) == 0
		for _, w := range list {
			found[w] = true
		}
	}
	if len(found) == 0 {
		for _, k := range f.Writes {
			for _, w := range m.files(k, certain) {
				found[w] = true
			}
		}
	}
	for _, k := range f.Writes {
		missing = missing || slices.ContainsFunc(m.files(k, possible), func(w history.Workload) bool {
			object := w
			object.Component = "" // Those of Applications are whole objects.
			return !found[w] && !found[object]
		})
	}
	return slices.SortedFunc(maps.Keys(found), compare), missing
}

// whole tells whether everything that the steps are about is in the scope. That needs
// whole clusters, because an Application or a folder can have more in it than workloads.
func (m *Matcher) whole(in string, f *kargo.Findings, scope visible.Scope) bool {
	if scope.All() {
		return true
	}
	if !scope.Includes(in, "") || f.Incomplete() || len(f.Applications)+len(f.Writes) == 0 {
		return false
	}
	seen := func(list []history.Workload) bool {
		return !slices.ContainsFunc(list, func(w history.Workload) bool { return !scope.Includes(w.Cluster, "") })
	}
	return !slices.ContainsFunc(f.Applications, func(a kargo.Application) bool {
		list := m.application(a, f.Shard)
		return len(list) == 0 || !seen(list)
	}) && !slices.ContainsFunc(f.Writes, func(k kargo.Write) bool {
		return len(m.files(k, located)) == 0 || !seen(m.files(k, possible))
	})
}

// Show finds what c changes, and leaves out workloads that aren't in the scope. It
// returns whether somebody may see c and asks for it. matches is about the workloads, and
// nil for all. The project, which is a namespace, has to be in the scope too. If no
// workloads are known, c is only for who sees everything, and asks for nothing else.
func (m *Matcher) Show(k Key, c *Changes, scope visible.Scope, matches func(history.Workload) bool) bool {
	c.Workloads, c.Missing = m.workloads(&c.Findings)
	c.Whole, c.Readable = m.whole(k.Cluster, &c.Findings, scope), scope.All()
	c.Missing = c.Missing || !c.Whole
	c.Workloads = slices.DeleteFunc(c.Workloads, func(w history.Workload) bool { return !scope.Includes(w.Cluster, w.Namespace) })
	if matches == nil {
		return scope.All() || scope.Includes(k.Cluster, k.Project) && len(c.Workloads) > 0
	}
	return scope.Includes(k.Cluster, k.Project) && slices.ContainsFunc(c.Workloads, matches)
}

// Select returns the stages that somebody may see and asks for, as in Show.
func (m *Matcher) Select(stages []Stage, scope visible.Scope, matches func(history.Workload) bool) []Stage {
	var out []Stage
	for _, s := range stages {
		if !m.Show(s.Key, &s.Changes, scope, matches) {
			continue
		}
		// They can be about other workloads than the stage is today.
		for _, p := range []**Promotion{&s.Last, &s.Current} {
			if *p != nil && !m.Show(s.Key, &(*p).Changes, scope, nil) {
				*p = nil
			}
		}
		out = append(out, s)
	}
	return out
}

// repositoryOf returns the name of a repository at the Git provider, or "" for one that
// is somewhere else.
func repositoryOf(atelier *autoscalingv1alpha1.Atelier, address string) string {
	gp := atelier.Spec.GitProvider
	name, err := provider.NormalizeRepository(string(gp.Type), gp.BaseURL, address)
	if err != nil {
		return ""
	}
	return strings.ToLower(name)
}

// sameBranch tells whether Kargo can write to the branch that Sartor writes to, and
// whether that is sure. It isn't if only one of them has a name for it.
func sameBranch(k kargo.Write, w *autoscalingv1alpha1.WriteBackConfig, atelier *autoscalingv1alpha1.Atelier) (can, sure bool) {
	if k.BranchUnknown {
		return true, false
	}
	base := ""
	if ps := atelier.Spec.PRSettings; ps != nil {
		base = ps.BaseBranch
	}
	branch := cmp.Or(w.Branch, base)
	if k.Branch == branch {
		return true, true
	}
	return k.Branch == "" || branch == "", false
}

// covers tells whether p, a file or folder, has a file that Sartor writes to.
func covers(p string, w *autoscalingv1alpha1.WriteBackConfig) bool {
	return p == kargo.RootPath || slices.ContainsFunc(filesOf(w), func(f string) bool { return f == p || strings.HasPrefix(f, p+"/") })
}

// isFile tells whether p is a file that Sartor writes to, and not a folder.
func isFile(p string, w *autoscalingv1alpha1.WriteBackConfig) bool {
	return slices.Contains(filesOf(w), p)
}

func filesOf(w *autoscalingv1alpha1.WriteBackConfig) []string {
	files := []string{clean(w.Path)}
	if w.Autoscaler != nil && w.Autoscaler.Path != "" {
		files = append(files, clean(w.Autoscaler.Path))
	}
	return files
}

func clean(file string) string { return strings.TrimPrefix(path.Clean("/"+file), "/") }

// effect is what Kargo does to what Sartor changes.
type effect int

const (
	harmless effect = iota
	unknown
	undone
)

// effectOf tells what a write of Kargo does to the resources that Sartor writes to. It
// says undone only if nothing else is possible.
func effectOf(k kargo.Write, w *autoscalingv1alpha1.WriteBackConfig, atelier *autoscalingv1alpha1.Atelier) effect {
	name := repositoryOf(atelier, k.Repository)
	branch, sure := sameBranch(k, w, atelier)
	if name == "" || name != repositoryOf(atelier, w.Repository) || !branch || k.Path != "" && !covers(k.Path, w) {
		return harmless
	}
	if k.Path == "" || k.Unknown {
		return unknown
	}
	if !k.Overwrites {
		return harmless
	}
	out := undone
	if k.Key != "" {
		out = effectOfKey(k, w)
	}
	if out == undone && (k.Maybe || !sure || k.Merged && !isFile(k.Path, w)) {
		return unknown
	}
	return out
}

// effectOfKey is effectOf for a single setting. In a manifest, only the file tells which
// container it belongs to.
func effectOfKey(k kargo.Write, w *autoscalingv1alpha1.WriteBackConfig) effect {
	if k.Path != clean(w.Path) {
		return harmless // It is in the file of the autoscaler.
	}
	key := k.Key
	// Another setting can only be compared with the path of the values.
	other := harmless
	if slices.Contains(strings.Split(key, "."), "resources") {
		other = unknown
	}
	switch w.Type {
	case autoscalingv1alpha1.WriteBackTypeHelm:
	case autoscalingv1alpha1.WriteBackTypeFluxHelmRelease:
		values, ok := strings.CutPrefix(key, "spec.values.")
		if !ok {
			return other
		}
		key = values
	default:
		return other
	}
	paths := []string{w.HelmValuePath}
	if len(w.Containers) > 0 {
		paths = nil
		for _, c := range w.Containers {
			paths = append(paths, c.ValuePath)
		}
	}
	out := harmless
	for _, p := range paths {
		if p != "" && (key == p || strings.HasPrefix(key, p+".") || strings.HasPrefix(p, key+".")) {
			return undone
		}
		// Kargo uses numbers for the items of a list, and Sartor their names.
		if p == "" {
			out = max(out, other)
		} else if strings.Contains(p, "[") {
			out = unknown
		}
	}
	return out
}

// Warn adds to the status of t that Kargo undoes what Sartor changes for it, or that it
// can do so as far as Sartor can tell. It names no stages, because not everybody who reads
// the status or the pull request may see them. Without any, it changes nothing.
func Warn(ctx context.Context, db *database.DB, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier) error {
	w, status := &t.Spec.WriteBack, t.Status.GitOps
	if w.Path == "" || atelier == nil || status == nil {
		return nil
	}
	stages, err := Stages(ctx, db)
	if err != nil {
		return err
	}
	worst := harmless
	for _, s := range stages {
		for _, k := range s.Findings.Writes {
			worst = max(worst, effectOf(k, w, atelier))
		}
	}
	switch worst {
	case undone:
		status.Warnings = append(status.Warnings, autoscalingv1alpha1.GitOpsWarning{
			Reason: autoscalingv1alpha1.GitOpsOtherWriter,
			Message: "A stage of Kargo also replaces this file or its resources. The next promotion can undo the change. " +
				"Make it where Kargo takes them from instead.",
		})
	case unknown:
		status.Note = strings.TrimSpace(status.Note + " It is unknown whether a stage of Kargo changes the resources in the file of spec.writeBack too, " +
			"because Sartor can't tell what all of its steps do.")
	}
	return nil
}
