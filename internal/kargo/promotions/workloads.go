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
}

// Workloads returns the workloads in the clusters with an agent that Argo CD deploys,
// and those of the Tailorings. kinds can be nil.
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
		if apps := applications(owner.Detect(schema.GroupKind{Group: w.Group, Kind: w.Kind}, &m)); apps != nil {
			seen[w] = true
			out = append(out, Deployed{Workload: w, Applications: apps})
		}
		return nil
	}, `SELECT c.name, o.api_group, o.kind, o.namespace, o.name, o.content->'metadata' FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id
		WHERE (o.api_group, o.kind) IN (SELECT * FROM unnest($1::text[], $2::text[]))
			AND (o.content->'metadata'->'annotations' ? $3 OR o.content->'metadata'->'labels' ? $4)`,
		groups, names, owner.ArgoCDTrackingID, owner.ArgoCDInstance)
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

// Match finds the workloads of the stages: those in the Applications of Argo CD that a
// stage updates, or else those whose files in Git it changes. atelier can be nil.
func Match(stages []Stage, workloads []Deployed, atelier *autoscalingv1alpha1.Atelier) {
	byApplication := map[kargo.Application][]history.Workload{}
	var written []Deployed
	for _, w := range workloads {
		for _, a := range w.Applications {
			byApplication[a] = append(byApplication[a], w.Workload)
		}
		if w.WriteBack != nil && atelier != nil {
			written = append(written, w)
		}
	}
	for i := range stages {
		s := &stages[i]
		found := map[history.Workload]bool{}
		for _, a := range s.Findings.Applications {
			// Workloads only tell the namespace of an Application that isn't in that of
			// Argo CD, and nothing tells which one that is.
			list := byApplication[a]
			if len(list) == 0 {
				list = byApplication[kargo.Application{Name: a.Name}]
			}
			for _, w := range inOneCluster(list, s.Cluster) {
				found[w] = true
			}
		}
		if len(found) == 0 {
			for _, w := range written {
				if slices.ContainsFunc(s.Findings.Writes, func(k kargo.Write) bool { return overlaps(k, w.WriteBack, atelier) }) {
					found[w.Workload] = true
				}
			}
		}
		s.Workloads = slices.SortedFunc(maps.Keys(found), compare)
	}
}

// inOneCluster returns the workloads of a single Application. It deploys to one
// cluster, so others with its name belong to another Argo CD. The one of Kargo is most
// likely the one that also deploys to the cluster of Kargo. Without that, there is no
// telling which it is.
func inOneCluster(list []history.Workload, kargoIn string) []history.Workload {
	var here []history.Workload
	several := false
	for _, w := range list {
		if w.Cluster == kargoIn {
			here = append(here, w)
		}
		several = several || w.Cluster != list[0].Cluster
	}
	if several {
		return here
	}
	return list
}

// overlaps tells whether Kargo writes to a file that Sartor writes to.
func overlaps(k kargo.Write, w *autoscalingv1alpha1.WriteBackConfig, atelier *autoscalingv1alpha1.Atelier) bool {
	return k.Path != "" && covers(k.Path, w) && sameBranch(k, w, atelier)
}

// sameBranch tells whether Kargo writes to the branch that Sartor writes to.
func sameBranch(k kargo.Write, w *autoscalingv1alpha1.WriteBackConfig, atelier *autoscalingv1alpha1.Atelier) bool {
	gp := atelier.Spec.GitProvider
	normal := func(repository string) (string, bool) {
		n, err := provider.NormalizeRepository(string(gp.Type), gp.BaseURL, repository)
		return n, err == nil
	}
	theirs, ok := normal(k.Repository)
	ours, valid := normal(w.Repository)
	if !ok || !valid || !strings.EqualFold(theirs, ours) {
		return false
	}
	base := ""
	if ps := atelier.Spec.PRSettings; ps != nil {
		base = ps.BaseBranch
	}
	branch := w.Branch
	if branch == "" {
		branch = base
	}
	return k.Branch == branch || (k.Branch == "" || branch == "") && isDefault(k.Branch, base) && isDefault(branch, base)
}

// covers tells whether p, a file or folder, has a file that Sartor writes to.
func covers(p string, w *autoscalingv1alpha1.WriteBackConfig) bool {
	files := []string{w.Path}
	if w.Autoscaler != nil && w.Autoscaler.Path != "" {
		files = append(files, w.Autoscaler.Path)
	}
	return slices.ContainsFunc(files, func(f string) bool {
		f = strings.TrimPrefix(path.Clean("/"+f), "/")
		return p == kargo.RootPath || f == p || strings.HasPrefix(f, p+"/")
	})
}

// isDefault tells whether a branch can be the default one, which has no name in the
// settings of Kargo.
func isDefault(branch, base string) bool {
	return branch == "" || branch == base || branch == "main" || branch == "master"
}

// Select returns the stages that somebody may see and asks for. matches is about the
// workloads, and nil for all. Workloads out of the scope are left out. The project of a
// stage, which is a namespace, has to be in the scope too. A stage whose
// workloads aren't known is only for who sees everything, and asks for nothing else.
func Select(stages []Stage, scope visible.Scope, matches func(history.Workload) bool) []Stage {
	if scope.All() && matches == nil {
		return stages
	}
	var out []Stage
	for _, s := range stages {
		if !scope.Includes(s.Cluster, s.Project) {
			continue
		}
		var seen []history.Workload
		found := false
		for _, w := range s.Workloads {
			if scope.Includes(w.Cluster, w.Namespace) {
				seen = append(seen, w)
				found = found || matches == nil || matches(w)
			}
		}
		if found {
			s.Workloads = seen
			out = append(out, s)
		}
	}
	return out
}

// maxNamed limits the stages in a warning.
const maxNamed = 3

// Warn adds to the status of t which stages undo what Sartor changes for it, and which
// can do so as far as Sartor can tell. Without any, it changes nothing.
func Warn(ctx context.Context, db *database.DB, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier) error {
	w, status := &t.Spec.WriteBack, t.Status.GitOps
	if w.Path == "" || atelier == nil || status == nil {
		return nil
	}
	stages, err := Stages(ctx, db)
	if err != nil {
		return err
	}
	var certain, unknown []string
	for _, s := range stages {
		name := s.Project + "/" + s.Stage
		if slices.ContainsFunc(s.Findings.Writes, func(k kargo.Write) bool { return k.Overwrites && overlaps(k, w, atelier) }) {
			certain = append(certain, name)
		} else if slices.ContainsFunc(s.Findings.Writes, func(k kargo.Write) bool {
			return (k.Path == "" || k.Unknown && covers(k.Path, w)) && sameBranch(k, w, atelier)
		}) {
			unknown = append(unknown, name)
		}
	}
	if len(certain) > 0 {
		stage, verb := "stage", "replaces"
		if len(certain) > 1 {
			stage, verb = "stages", "replace"
		}
		status.Warnings = append(status.Warnings, autoscalingv1alpha1.GitOpsWarning{
			Reason: autoscalingv1alpha1.GitOpsOtherWriter,
			Message: fmt.Sprintf("The Kargo %s %s also %s this file or its resources. The next promotion can undo the change. "+
				"Make it where Kargo takes them from instead.", stage, list(certain), verb),
		})
	}
	if len(unknown) > 0 {
		stage := "stage"
		if len(unknown) > 1 {
			stage = "stages"
		}
		status.Note = strings.TrimSpace(fmt.Sprintf("%s It is unknown whether the Kargo %s %s can change the file of spec.writeBack too, "+
			"because Sartor can't tell what all of the steps do.", status.Note, stage, list(unknown)))
	}
	return nil
}

// list returns the first names, and how many more there are.
func list(names []string) string {
	slices.Sort(names)
	names = slices.Compact(names)
	if more := len(names) - maxNamed; more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:maxNamed], ", "), more)
	}
	return strings.Join(names, ", ")
}
