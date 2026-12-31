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
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// tailorings returns the Tailorings for the workloads in scope, each store.InCluster. The list can be changed, but
// not what its items refer to, because requests share it.
func (h *handler) tailorings(ctx context.Context, scope access.Scope) ([]autoscalingv1alpha1.Tailoring, error) {
	items, err := h.lists.get(ctx, h.listAge, func(ctx context.Context) ([]autoscalingv1alpha1.Tailoring, error) {
		items, err := h.allTailorings(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing Tailorings: %w", err)
		}
		service.ForgetOtherTargets(items)
		return items, nil
	})
	if err != nil || scope.All() {
		return items, err
	}
	return slices.DeleteFunc(items, func(t autoscalingv1alpha1.Tailoring) bool { return !inScope(scope, h.identity(&t)) }), nil
}

func inScope(scope access.Scope, w history.Workload) bool {
	return scope.Includes(w.Cluster, w.Namespace)
}

func (h *handler) allTailorings(ctx context.Context) ([]autoscalingv1alpha1.Tailoring, error) {
	if h.Fleet != nil {
		return h.Fleet.Tailorings(ctx, access.Everything())
	}
	items, err := h.Service.Store.Tailorings(ctx, store.Filter{})
	for i, t := range items {
		items[i] = store.InCluster(t, h.Cluster)
	}
	return items, err
}

// selected returns the Tailorings whose workloads are selected, only with the
// changes of workloads that are. They differ when a Tailoring had another
// target before.
func (h *handler) selected(ctx context.Context, clusters, namespaces *[]string) ([]autoscalingv1alpha1.Tailoring, error) {
	scope, err := scopeOf(ctx, clusters, namespaces)
	if err != nil {
		return nil, err
	}
	return h.within(ctx, scope)
}

// within returns the Tailorings for the workloads in scope, only with the changes of
// workloads that are.
func (h *handler) within(ctx context.Context, scope access.Scope) ([]autoscalingv1alpha1.Tailoring, error) {
	items, err := h.tailorings(ctx, scope)
	if err != nil {
		return nil, err
	}
	for i := range items {
		h.forgetOtherChanges(&items[i], scope)
	}
	return items, nil
}

// forgetOtherChanges drops the changes of workloads that aren't in scope.
func (h *handler) forgetOtherChanges(t *autoscalingv1alpha1.Tailoring, scope access.Scope) {
	changes := history.ChangesOf(t, cmp.Or(store.ClusterOf(t), h.Cluster))
	kept := make([]autoscalingv1alpha1.ChangeRecord, 0, len(changes))
	for _, c := range changes {
		if inScope(scope, c.Workload) {
			kept = append(kept, c.Record)
		}
	}
	if len(kept) < len(changes) {
		t.Status.Changes = kept
	}
}

func (h *handler) identity(t *autoscalingv1alpha1.Tailoring) history.Workload {
	return history.In(h.Cluster, t.TargetIdentity())
}

func identityOf(w history.Workload) WorkloadIdentity {
	return WorkloadIdentity{
		Cluster: w.Cluster, Namespace: w.Namespace, Group: w.Group, Kind: w.Kind, Name: w.Name, Component: optional(w.Component),
	}
}

func compareIdentities(a, b history.Workload) int {
	return cmp.Or(
		strings.Compare(a.Cluster, b.Cluster), strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Kind, b.Kind),
		strings.Compare(a.Name, b.Name), strings.Compare(a.Component, b.Component), strings.Compare(a.Group, b.Group),
	)
}

// managed is a workload that is analyzed. Without a Tailoring it has what the server
// uses instead.
type managed struct {
	history.Workload
	tailoring *autoscalingv1alpha1.Tailoring
	// others are further Tailorings of it.
	others []service.TailoringRef
}

// workloadsOf returns the workloads of the Tailorings. When a workload has
// several, the one in its own cluster counts, and of those the oldest.
func (h *handler) workloadsOf(items []autoscalingv1alpha1.Tailoring) []managed {
	byRank := make([]*autoscalingv1alpha1.Tailoring, 0, len(items))
	for i := range items {
		byRank = append(byRank, &items[i])
	}
	slices.SortFunc(byRank, func(a, b *autoscalingv1alpha1.Tailoring) int {
		return cmp.Or(number(store.WithoutTailoring(a))-number(store.WithoutTailoring(b)), remote(a)-remote(b), a.CreationTimestamp.Compare(b.CreationTimestamp.Time),
			strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name), strings.Compare(store.ClusterOf(a), store.ClusterOf(b)))
	})
	workloads := make([]managed, 0, len(items))
	index := map[history.Workload]int{}
	for _, t := range byRank {
		w := h.identity(t)
		if i, ok := index[w]; ok {
			if ref := refOf(t); ref != nil {
				workloads[i].others = append(workloads[i].others, *ref)
			}
			continue
		}
		index[w] = len(workloads)
		workloads = append(workloads, managed{Workload: w, tailoring: t})
	}
	return workloads
}

func number(b bool) int {
	if b {
		return 1
	}
	return 0
}

// remote returns 1 when the workload of t is in another cluster than t, and else 0.
func remote(t *autoscalingv1alpha1.Tailoring) int {
	return number(t.Spec.Target.Cluster != store.ClusterOf(t))
}

// refOf returns nil when the workload has no Tailoring.
func refOf(t *autoscalingv1alpha1.Tailoring) *service.TailoringRef {
	if store.WithoutTailoring(t) {
		return nil
	}
	return &service.TailoringRef{Cluster: store.ClusterOf(t), Namespace: t.Namespace, Name: t.Name}
}

// path is the path of a workload with its component.
type path struct {
	cluster, namespace, kind, name string
	component                      *string
}

func (p path) matches(w history.Workload) bool {
	return p.cluster == w.Cluster && p.namespace == w.Namespace && p.name == w.Name && parseKind(p.kind).matches(w) &&
		(p.component == nil || *p.component == w.Component)
}

// scope returns what the caller may read there. It is nowhere for a namespace that the
// caller can't see, as for one that doesn't exist.
func (p path) scope(ctx context.Context) (access.Scope, error) {
	return scopeOf(ctx, &[]string{p.cluster}, &[]string{p.namespace})
}

func (p path) String() string {
	return fmt.Sprintf("%s %s/%s in the cluster %q", p.kind, p.namespace, p.name, p.cluster)
}

// one returns which of the workloads is at p. It is false when none is.
func (p path) one(workloads []history.Workload) (history.Workload, bool, error) {
	matching := slices.DeleteFunc(slices.Clone(workloads), func(w history.Workload) bool { return !p.matches(w) })
	slices.SortFunc(matching, compareIdentities)
	matching = slices.Compact(matching)
	switch len(matching) {
	case 0:
		return history.Workload{}, false, nil
	case 1:
		return matching[0], true, nil
	}
	detail, choice := "Several components of it are sized. Choose one with component", func(w history.Workload) string { return w.Component }
	if slices.ContainsFunc(matching, func(w history.Workload) bool { return w.Group != matching[0].Group }) {
		detail, choice = "Several API groups have this kind. Add the group to it", func(w history.Workload) string { return w.Kind + "." + w.Group }
	}
	choices := make([]string, 0, len(matching))
	for _, w := range matching {
		choices = append(choices, choice(w))
	}
	slices.Sort(choices)
	return history.Workload{}, false, &auth.Problem{
		Status: http.StatusBadRequest, Code: auth.CodeAmbiguousWorkload, Detail: detail, Choices: slices.Compact(choices),
	}
}

// workloadAt returns the workload that is analyzed at p.
func (h *handler) workloadAt(ctx context.Context, p path) (managed, error) {
	scope, err := p.scope(ctx)
	if err != nil {
		return managed{}, err
	}
	items, err := h.tailorings(ctx, scope)
	if err != nil {
		return managed{}, err
	}
	workloads := h.workloadsOf(items)
	found, ok, err := p.one(identities(workloads))
	switch {
	case err != nil:
		return managed{}, err
	case !ok:
		return managed{}, notFound("There is no Tailoring for " + p.String() + ", and no policy has it analyzed")
	}
	return workloads[slices.IndexFunc(workloads, func(m managed) bool { return m.Workload == found })], nil
}

func identities(workloads []managed) []history.Workload {
	out := make([]history.Workload, 0, len(workloads))
	for _, w := range workloads {
		out = append(out, w.Workload)
	}
	return out
}

func utc(t time.Time) *time.Time {
	t = t.UTC()
	return &t
}
