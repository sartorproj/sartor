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
	"maps"
	"slices"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// chart answers q for what is in scope.
func (h *handler) chart(ctx context.Context, q service.FleetQuery, scope access.Scope) (*service.FleetReport, error) {
	asked := q.Scope
	var failed error
	clusters, namespaces, ok := scope.Product(func() (names []string) {
		var known []Cluster
		known, _, failed = h.clusters(ctx)
		for _, c := range known {
			names = append(names, c.Name)
		}
		return names
	})
	switch {
	case failed != nil:
		return nil, failed
	case scope.Nowhere(), len(clusters) == 0 && clusters != nil:
		q.Scope = service.FleetScopeManaged // It has no workloads, so nothing is asked about any pod.
	case ok:
		q.Clusters, q.Namespaces = setOf(clusters), setOf(namespaces)
	case q.Scope == service.FleetScopeAll:
		return nil, invalid("scope: all needs a list of clusters and namespaces here. Choose one namespace of this API key with cluster and namespace, or use managed")
	}
	ask := h.fleetChart
	if h.Fleet == nil {
		ask = h.ownChart
	}
	report, err := ask(ctx, q, scope)
	if err != nil {
		return nil, err
	}
	report.Scope = asked
	return report, nil
}

// ownChart answers q without agents.
func (h *handler) ownChart(ctx context.Context, q service.FleetQuery, scope access.Scope) (*service.FleetReport, error) {
	items, err := h.Service.Tailorings(ctx, "")
	if err != nil {
		return nil, err
	}
	q.Tailorings, q.Moved = h.divided(items, scope)
	return h.Service.Fleet(ctx, q)
}

// divided returns the Tailorings for the workloads in scope, and those that had such a
// workload before, only with the changes of workloads in scope.
func (h *handler) divided(items []autoscalingv1alpha1.Tailoring, scope access.Scope) (current, moved []autoscalingv1alpha1.Tailoring) {
	current = make([]autoscalingv1alpha1.Tailoring, 0, len(items))
	for _, t := range items {
		in := inScope(scope, h.identity(&t))
		if !scope.All() {
			h.forgetOtherChanges(&t, scope)
		}
		if in {
			current = append(current, t)
		} else if len(t.Status.Changes) > 0 {
			moved = append(moved, t)
		}
	}
	return current, moved
}

// fleetChart answers q for clusters with an agent too. One request asks one
// backend: that of the agent when q is about its cluster only, or else the central
// one, which leaves out the clusters whose metrics only their agents have.
func (h *handler) fleetChart(ctx context.Context, q service.FleetQuery, scope access.Scope) (*service.FleetReport, error) {
	view, err := h.Fleet.View(ctx)
	if err != nil {
		return nil, err
	}
	atelier, err := h.Service.Atelier(ctx)
	if err != nil {
		return nil, err
	}
	all, err := h.tailorings(ctx, access.Everything())
	if err != nil {
		return nil, err
	}
	items, moved := h.divided(all, scope)
	withAgent := map[string]bool{}
	for _, p := range view.Places {
		if p.Source == clusters.MetricsAgent && scope.Some(p.Name) && (p.Name != h.Cluster || view.OwnHere) {
			withAgent[p.Name] = true
		}
	}
	if len(q.Clusters) == 1 && len(withAgent) == 1 {
		return h.chartOfAgent(ctx, q, view, atelier, items, moved)
	}

	central := centralNames{own: h.Cluster, ownHere: view.OwnHere, labelled: factory.ClusterLabel(atelier) != "", names: map[string]string{}}
	for _, p := range view.Places {
		central.add(p.Name, p.Label)
	}
	notCovered := slices.Sorted(maps.Keys(withAgent))
	if q.Clusters != nil {
		asked := map[string]bool{}
		for name := range q.Clusters {
			if !withAgent[name] {
				asked[cmp.Or(central.label(name), name)] = true
			}
		}
		if len(asked) == 0 {
			return &service.FleetReport{
				Scope: q.Scope, Window: service.Hours(q.Window.Length), Step: service.Hours(q.Window.Step), Supported: true,
				Timestamps: []int64{}, FleetChanges: service.FleetChanges{Events: []service.FleetEvent{}}, NotCovered: notCovered,
			}, nil
		}
		q.Clusters = asked
	}
	q.Tailorings = make([]autoscalingv1alpha1.Tailoring, 0, len(items))
	if !view.OwnHere {
		// These say themselves what the metrics call the cluster.
		own, err := h.Service.Tailorings(ctx, "")
		if err != nil {
			return nil, err
		}
		q.Tailorings, q.Moved = h.divided(own, scope)
	}
	labelled := func(to, items []autoscalingv1alpha1.Tailoring) []autoscalingv1alpha1.Tailoring {
		for _, t := range items {
			if (store.ClusterOf(&t) != h.Cluster || view.OwnHere) && !withAgent[t.Spec.Target.Cluster] {
				to = append(to, store.RenameCluster(t, central.label))
			}
		}
		return to
	}
	q.Tailorings, q.Moved = labelled(q.Tailorings, items), labelled(q.Moved, moved)
	report, err := h.Service.Fleet(ctx, q)
	if err != nil {
		return nil, err
	}
	for i := range report.Events {
		e := &report.Events[i]
		if e.Cluster = central.name(e.Cluster); e.Workload != nil {
			e.Workload.Cluster = e.Cluster
		}
	}
	report.NotCovered = notCovered
	return report, nil
}

// chartOfAgent answers q, which is about one cluster, with the metrics of its agent.
func (h *handler) chartOfAgent(
	ctx context.Context, q service.FleetQuery, view fleet.View, atelier *autoscalingv1alpha1.Atelier, items, moved []autoscalingv1alpha1.Tailoring,
) (*service.FleetReport, error) {
	for name := range q.Clusters {
		q.OwnCluster = name
	}
	source, _, err := h.Fleet.Metrics(ctx, atelier, view, q.OwnCluster)
	if err != nil {
		return nil, err
	}
	q.Source, q.SourceKey = source, "agent/"+q.OwnCluster
	unnamed := func(items []autoscalingv1alpha1.Tailoring) []autoscalingv1alpha1.Tailoring {
		out := make([]autoscalingv1alpha1.Tailoring, 0, len(items))
		for _, t := range items {
			// Its own metrics have no name for the cluster.
			out = append(out, store.RenameCluster(t, func(name string) string {
				if name == q.OwnCluster {
					return ""
				}
				return name
			}))
		}
		return out
	}
	q.Tailorings, q.Moved = unnamed(items), unnamed(moved)
	return h.Service.Fleet(ctx, q)
}

// centralNames has what the central metrics call the clusters.
type centralNames struct {
	own               string
	ownHere, labelled bool
	// names has the names by label.
	names map[string]string
}

func (c centralNames) add(name, label string) {
	if name != c.own || c.ownHere {
		c.names[label] = name
	}
}

func (c centralNames) label(name string) string {
	if name == c.own && c.ownHere && !c.labelled {
		return ""
	}
	for label, n := range c.names {
		if n == name {
			return label
		}
	}
	return name
}

func (c centralNames) name(label string) string { return cmp.Or(c.names[label], label) }
