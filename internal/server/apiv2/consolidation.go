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
	"strings"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/history"
)

const noFleet = "This server doesn't check nodes. Start it with --enable-analysis."

// GetConsolidation returns the last report of each cluster.
func (h *handler) GetConsolidation(ctx context.Context, r GetConsolidationRequestObject) (GetConsolidationResponseObject, error) {
	scope, err := narrowed(permitted(ctx), r.Params.Cluster, nil)
	if err != nil {
		return nil, err
	}
	clusters, agentsAway, err := h.clusters(ctx)
	if err != nil {
		return nil, err
	}
	if agentsAway {
		return nil, databaseAway
	}
	known := map[string]fleet.Consolidation{}
	if h.Fleet != nil {
		list, err := h.Fleet.Consolidations(ctx, scope)
		if err != nil {
			return nil, err
		}
		for _, c := range list {
			known[c.Cluster] = c
		}
	}
	out := GetConsolidation200JSONResponse{Items: []ClusterConsolidation{}}
	for _, c := range clusters {
		if !scope.Includes(c.Name, "") {
			continue
		}
		item := ClusterConsolidation{Cluster: c.Name}
		found, ok := known[c.Name]
		switch {
		case ok:
			item.State, item.Message = ConsolidationState(found.State), optional(found.Message)
			if found.Result != nil {
				item.Report = reportOf(found.Report)
			}
		case c.Agent == nil:
			item.State, item.Message = ConsolidationNoAgent, optional("Nodes are only checked in clusters with an agent.")
		default:
			item.State, item.Message = ConsolidationOff, optional(noFleet)
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func reportOf(r *consolidation.Report) *ConsolidationReport {
	return &ConsolidationReport{
		CollectedAt: r.CollectedAt, Partial: r.Partial, Missing: filled(r.Missing), Autoscalers: r.Autoscalers, Pricing: r.Pricing,
		Totals: r.Totals, Notes: filled(r.Notes),
	}
}

// consolidations returns the last report on each of the asked clusters that has one, and the scope of
// these clusters.
func (h *handler) consolidations(ctx context.Context, asked *[]string) (out []fleet.Consolidation, scope access.Scope, err error) {
	if scope, err = narrowed(permitted(ctx), asked, nil); err != nil || h.Fleet == nil {
		return nil, scope, err
	}
	list, err := h.Fleet.Consolidations(ctx, scope)
	if err != nil {
		return nil, scope, err
	}
	for _, c := range list {
		if c.Result != nil {
			out = append(out, c)
		}
	}
	return out, scope, nil
}

// numbersPlace is a place in a list that is sorted by numbers, the first one that
// differs counts.
type numbersPlace struct {
	Values  []float64 `json:"v"`
	Cluster string    `json:"c"`
	Name    string    `json:"n"`
}

func (a numbersPlace) compare(b numbersPlace, order SortOrder) int {
	c := cmp.Or(slices.Compare(a.Values, b.Values), strings.Compare(a.Cluster, b.Cluster), strings.Compare(a.Name, b.Name))
	if order == Desc {
		return -c
	}
	return c
}

// ListConsolidationBlockers returns what keeps nodes from being removed.
func (h *handler) ListConsolidationBlockers(
	ctx context.Context, r ListConsolidationBlockersRequestObject,
) (ListConsolidationBlockersResponseObject, error) {
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("consolidation/blockers", p)
	last, err := decodePageToken[numbersPlace](token, query)
	if err != nil {
		return nil, err
	}
	reports, scope, err := h.consolidations(ctx, p.Cluster)
	if err != nil {
		return nil, err
	}
	var found []fleet.Found
	if value(p.Resolved, false) {
		if h.Fleet != nil {
			if found, err = h.Fleet.Resolved(ctx, scope); err != nil {
				return nil, err
			}
		}
	} else {
		for _, c := range reports {
			for _, b := range c.Report.Blockers {
				found = append(found, fleet.Found{Blocker: b, Workloads: c.Workloads[b.ID]})
			}
		}
	}
	found = slices.DeleteFunc(found, func(f fleet.Found) bool { return !matchesBlocker(f, p) })
	sort, order := value(p.Sort, BlockerSortSaving), value(p.Order, Desc)
	page, next, err := pageOf(found, size, query, last,
		func(f fleet.Found) numbersPlace { return placeOfBlocker(f.Blocker, sort) },
		func(a, b numbersPlace) int { return a.compare(b, order) })
	if err != nil {
		return nil, err
	}
	list := ListConsolidationBlockers200JSONResponse{Items: []ConsolidationBlocker{}, Total: len(found), NextPageToken: next}
	for _, f := range page {
		list.Items = append(list.Items, f.Blocker)
	}
	return list, nil
}

func placeOfBlocker(b consolidation.Blocker, by BlockerSort) numbersPlace {
	place := numbersPlace{Cluster: b.Cluster, Name: b.ID}
	alone, together, nodes := b.Alone.PerMonth, b.Together.PerMonth, float64(b.Nodes)
	switch by {
	case BlockerSortNodes:
		place.Values = []float64{nodes, alone, together}
	case BlockerSortSince:
		place.Values = []float64{float64(b.Since.UnixMilli())}
	default:
		place.Values = []float64{alone, together, nodes}
	}
	return place
}

func contains[T comparable](wanted *[]T, v T) bool {
	return wanted == nil || len(*wanted) == 0 || slices.Contains(*wanted, v)
}

func matchesBlocker(f fleet.Found, p ListConsolidationBlockersParams) bool {
	b := f.Blocker
	if !contains(p.Code, b.Code) || !contains(p.Autoscaler, b.Autoscaler) || !contains(p.Effect, b.Effect) {
		return false
	}
	objects := append(append([]consolidation.Object{b.Object}, b.Related...), f.Workloads...)
	name, search := value(p.Name, ""), strings.ToLower(strings.TrimSpace(value(p.Search, "")))
	if !slices.ContainsFunc(objects, func(o consolidation.Object) bool { return strings.Contains(strings.ToLower(o.Name), search) }) {
		return false
	}
	kinds := value(p.Kind, nil)
	return slices.ContainsFunc(objects, func(o consolidation.Object) bool {
		w := history.Workload{Namespace: o.Namespace, Group: o.Group, Kind: o.Kind, Name: o.Name}
		return contains(p.Namespace, o.Namespace) && (name == "" || name == o.Name) &&
			(len(kinds) == 0 || slices.ContainsFunc(kinds, func(kind string) bool { return parseKind(kind).matches(w) }))
	})
}

// ListConsolidationNodes returns the nodes and what holds them.
func (h *handler) ListConsolidationNodes(ctx context.Context, r ListConsolidationNodesRequestObject) (ListConsolidationNodesResponseObject, error) {
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("consolidation/nodes", p)
	last, err := decodePageToken[numbersPlace](token, query)
	if err != nil {
		return nil, err
	}
	reports, _, err := h.consolidations(ctx, p.Cluster)
	if err != nil {
		return nil, err
	}
	var rows []consolidation.Node
	for _, c := range reports {
		for _, n := range c.Report.Nodes {
			if matchesNode(n, p) {
				rows = append(rows, n)
			}
		}
	}
	sort, order := value(p.Sort, NodeSortSaving), value(p.Order, Desc)
	page, next, err := pageOf(rows, size, query, last,
		func(n consolidation.Node) numbersPlace { return placeOfNode(n, sort) },
		func(a, b numbersPlace) int { return a.compare(b, order) })
	if err != nil {
		return nil, err
	}
	list := ListConsolidationNodes200JSONResponse{Items: []ConsolidationNode{}, Total: len(rows), NextPageToken: next}
	list.Items = append(list.Items, page...)
	return list, nil
}

func placeOfNode(n consolidation.Node, by NodeSort) numbersPlace {
	price := -1.0
	if n.Price != nil {
		price = n.Price.PerMonth
	}
	switch by {
	case NodeSortName: // Names in different clusters are sorted together.
		return numbersPlace{Cluster: n.Name, Name: n.Cluster}
	case NodeSortPrice:
		return numbersPlace{Values: []float64{price}, Cluster: n.Cluster, Name: n.Name}
	default:
		return numbersPlace{Values: []float64{n.SavingPerMonth, price}, Cluster: n.Cluster, Name: n.Name}
	}
}

func matchesNode(n consolidation.Node, p ListConsolidationNodesParams) bool {
	search := strings.ToLower(strings.TrimSpace(value(p.Search, "")))
	switch {
	case !contains(p.Autoscaler, n.Autoscaler), !contains(p.Outcome, n.Outcome):
	case p.Blocked != nil && *p.Blocked != slices.ContainsFunc(n.Blockers, func(b consolidation.BlockerRef) bool { return b.Effect != consolidation.NoEffect }):
	case p.Blocker != nil && !slices.ContainsFunc(n.Blockers, func(b consolidation.BlockerRef) bool { return b.ID == *p.Blocker }):
	default:
		return strings.Contains(strings.ToLower(n.Name), search) || strings.Contains(strings.ToLower(n.Pool), search)
	}
	return false
}
