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
	"slices"

	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

func (h *handler) GetHistory(ctx context.Context, r GetHistoryRequestObject) (GetHistoryResponseObject, error) {
	p := path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component}
	if err := p.allowed(ctx); err != nil {
		return nil, err
	}
	items, err := h.tailorings(ctx)
	if err != nil {
		return nil, err
	}
	workload, ok, err := p.one(identities(h.workloadsOf(items)))
	if err != nil {
		return nil, err
	}
	// When the database is away this fails, because an answer without it would
	// lack history that exists.
	var saved []history.Point
	if h.history != nil {
		if !ok {
			if workload, ok, err = h.savedWorkload(ctx, p); err != nil {
				return nil, err
			}
		}
		if ok {
			if saved, err = h.history.Points(ctx, workload); err != nil {
				return nil, err
			}
		}
	}
	if !ok {
		return nil, notFound("There is no Tailoring and no history of " + p.String())
	}
	for i := range items {
		if of, points := history.PointsOf(&items[i], store.ClusterOf(&items[i])); of == workload {
			saved = history.MergePoints(saved, points)
		}
	}
	return GetHistory200JSONResponse{Workload: identityOf(workload), Items: append([]HistoryPoint{}, saved...)}, nil
}

// savedWorkload returns a workload that has only a history, and no Tailoring any
// more.
func (h *handler) savedWorkload(ctx context.Context, p path) (history.Workload, bool, error) {
	kind := parseKind(p.kind)
	workloads, err := h.history.Workloads(ctx, history.Filter{
		Clusters: []string{p.cluster}, Namespace: p.namespace, Kind: kind.kind, Group: kind.group, Name: p.name, Component: p.component,
	})
	if err != nil {
		return history.Workload{}, false, err
	}
	return p.one(workloads)
}

func (h *handler) ListChanges(ctx context.Context, r ListChangesRequestObject) (ListChangesResponseObject, error) {
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("changes", p)
	last, err := decodePageToken[history.Position](token, query)
	if err != nil {
		return nil, err
	}
	filter := history.Filter{Namespace: value(p.Namespace, ""), Name: value(p.Name, ""), Component: p.Component}
	if filter.Clusters, err = clustersOf(ctx, p.Cluster); err != nil {
		return nil, err
	}
	if p.Kind != nil {
		kind := parseKind(*p.Kind)
		filter.Kind, filter.Group = kind.kind, kind.group
	}
	// One more tells whether there is another page.
	changes, err := h.changes(ctx, history.ChangeQuery{Filter: filter, State: string(value(p.State, "")), After: last, Limit: size + 1})
	if err != nil {
		return nil, err
	}
	list := ListChanges200JSONResponse{Items: []Change{}}
	if len(changes) > size {
		changes = changes[:size]
		end := changes[size-1]
		position := history.Position{CreatedAt: end.Record.CreatedAt.UTC(), ID: end.ID}
		if list.NextPageToken, err = encodePageToken(query, position); err != nil {
			return nil, err
		}
	}
	for _, c := range changes {
		list.Items = append(list.Items, h.changeOf(c))
	}
	return list, nil
}

// changes returns the changes in the status of the Tailorings and, if there is a
// database, those that are only there.
func (h *handler) changes(ctx context.Context, q history.ChangeQuery) ([]history.Change, error) {
	items, err := h.tailorings(ctx)
	if err != nil {
		return nil, err
	}
	var changes []history.Change
	for i := range items {
		for _, c := range history.ChangesOf(&items[i], store.ClusterOf(&items[i])) {
			// The database can be behind the status, so it is not asked about any
			// of these, also not about those that don't match.
			q.Except = append(q.Except, c.ID)
			if q.Matches(c.Workload) && (q.State == "" || q.State == c.Record.State) && (q.After == nil || q.After.Before(c)) {
				changes = append(changes, c)
			}
		}
	}
	if h.history != nil {
		saved, err := h.history.Changes(ctx, q)
		if err != nil {
			return nil, err
		}
		changes = append(changes, saved...)
	}
	slices.SortFunc(changes, history.CompareChanges)
	return changes[:min(len(changes), q.Limit)], nil
}

func (h *handler) changeOf(c history.Change) Change {
	r := c.Record
	change := Change{
		ID: c.ID, Workload: identityOf(c.Workload),
		Tailoring: service.TailoringRef{
			Cluster: cmp.Or(c.TailoringCluster, h.Cluster), Namespace: c.Tailoring.Namespace, Name: c.Tailoring.Name,
		},
		Provider: optional(r.Provider), Number: r.PRNumber, URL: optional(r.PRUrl), State: ChangeState(r.State),
		CreatedAt: r.CreatedAt.UTC(), MergedAt: timeOf(r.MergedAt), MergeCommit: optional(r.MergeCommitSHA), RolledOutAt: timeOf(r.RolledOutAt),
		Replicas: r.Replicas, PodSecondsPerDay: r.PodSecondsPerDay,
		Before: append([]NamedResources{}, r.Before...), Written: append([]NamedResources{}, r.Written...),
		Baseline: filled(r.Baseline), Verification: r.Verification,
	}
	if w := r.BaselineWindow; w != nil {
		change.BaselineWindow = optional(w.Duration.String())
	}
	return change
}
