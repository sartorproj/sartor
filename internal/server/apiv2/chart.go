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
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// fleetChart answers q for clusters with an agent too. One request asks one
// backend: that of the agent when q is about its cluster only, or else the central
// one, which leaves out the clusters whose metrics only their agents have.
func (h *handler) fleetChart(ctx context.Context, q service.FleetQuery) (*service.FleetReport, error) {
	view, err := h.Fleet.View(ctx)
	if err != nil {
		return nil, err
	}
	atelier, err := h.Service.Atelier(ctx)
	if err != nil {
		return nil, err
	}
	items, err := h.tailorings(ctx)
	if err != nil {
		return nil, err
	}
	withAgent := map[string]bool{}
	for _, p := range view.Places {
		if p.Source == clusters.MetricsAgent && (q.Clusters == nil || q.Clusters[p.Name]) && (p.Name != h.Cluster || view.OwnHere) {
			withAgent[p.Name] = true
		}
	}
	if len(q.Clusters) == 1 && len(withAgent) == 1 {
		return h.chartOfAgent(ctx, q, view, atelier, items)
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
		if q.Tailorings, err = h.Service.Tailorings(ctx, ""); err != nil {
			return nil, err
		}
	}
	for _, t := range items {
		if (store.ClusterOf(&t) != h.Cluster || view.OwnHere) && !withAgent[t.Spec.Target.Cluster] {
			q.Tailorings = append(q.Tailorings, store.RenameCluster(t, central.label))
		}
	}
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
	ctx context.Context, q service.FleetQuery, view fleet.View, atelier *autoscalingv1alpha1.Atelier, items []autoscalingv1alpha1.Tailoring,
) (*service.FleetReport, error) {
	for name := range q.Clusters {
		q.OwnCluster = name
	}
	source, _, err := h.Fleet.Metrics(ctx, atelier, view, q.OwnCluster)
	if err != nil {
		return nil, err
	}
	q.Source, q.SourceKey = source, "agent/"+q.OwnCluster
	q.Tailorings = make([]autoscalingv1alpha1.Tailoring, 0, len(items))
	for _, t := range items {
		// Its own metrics have no name for the cluster.
		q.Tailorings = append(q.Tailorings, store.RenameCluster(t, func(name string) string {
			if name == q.OwnCluster {
				return ""
			}
			return name
		}))
	}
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
