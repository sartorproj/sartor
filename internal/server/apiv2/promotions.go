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
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/kargo/promotions"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// What Kargo promotes.

func (h *handler) ListPromotionStages(ctx context.Context, r ListPromotionStagesRequestObject) (ListPromotionStagesResponseObject, error) {
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("promotion-stages", p)
	last, err := decodePageToken[promotions.Key](token, query)
	if err != nil {
		return nil, err
	}
	matcher, scope, err := h.kargoMatcher(ctx, p.Cluster)
	if err != nil {
		return nil, err
	}
	stages, err := promotions.Stages(ctx, h.Database)
	if err != nil {
		return nil, err
	}
	stages = matcher.Select(stages, scope, matching(p.Cluster, p.Namespace, p.Kind, p.Name))
	slices.SortFunc(stages, func(a, b promotions.Stage) int { return compareStages(a.Key, b.Key) })
	if last != nil {
		stages = slices.DeleteFunc(stages, func(s promotions.Stage) bool { return compareStages(s.Key, *last) <= 0 })
	}
	list := ListPromotionStages200JSONResponse{Items: []PromotionStage{}}
	if len(stages) > size {
		stages = stages[:size]
		if list.NextPageToken, err = encodePageToken(query, stages[size-1].Key); err != nil {
			return nil, err
		}
	}
	for i := range stages {
		list.Items = append(list.Items, stageOf(&stages[i]))
	}
	return list, nil
}

func (h *handler) ListPromotions(ctx context.Context, r ListPromotionsRequestObject) (ListPromotionsResponseObject, error) {
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("promotions", p)
	last, err := decodePageToken[promotions.Position](token, query)
	if err != nil {
		return nil, err
	}
	matcher, scope, err := h.kargoMatcher(ctx, p.Cluster)
	if err != nil {
		return nil, err
	}
	matches := matching(p.Cluster, p.Namespace, p.Kind, p.Name)
	// One more tells whether there is another page.
	var projects func(cluster, project string) bool
	if !scope.All() {
		projects = scope.Includes
	}
	found, err := promotions.List(ctx, h.Database, promotions.Query{
		Projects: projects,
		Keep:     func(p *promotions.Promotion) bool { return matcher.Show(p.Key, &p.Changes, scope, matches) },
		Since:    p.Since, Before: p.Before, After: last, Limit: size + 1,
	})
	if err != nil {
		return nil, err
	}
	list := ListPromotions200JSONResponse{Items: []Promotion{}}
	if len(found) > size {
		found = found[:size]
		end := &found[size-1]
		if list.NextPageToken, err = encodePageToken(query, promotions.Position{CreatedAt: end.CreatedAt, ID: end.ID()}); err != nil {
			return nil, err
		}
	}
	for i := range found {
		list.Items = append(list.Items, *promotionOf(&found[i]))
	}
	return list, nil
}

// kargoMatcher finds the workloads of stages and promotions. It knows also those that the
// caller can't see, to tell which one is meant, so it needs the scope that is returned.
func (h *handler) kargoMatcher(ctx context.Context, cluster *[]string) (*promotions.Matcher, access.Scope, error) {
	scope := permitted(ctx)
	if h.Database == nil {
		return nil, scope, needsDatabase("Promotions")
	}
	if _, err := scopeOf(ctx, cluster, nil); err != nil {
		return nil, scope, err
	}
	items, err := h.tailorings(ctx, access.Everything())
	if err != nil {
		return nil, scope, err
	}
	atelier, err := h.atelier(ctx)
	if err != nil {
		return nil, scope, err
	}
	var kinds *targetkind.Registry
	if h.Fleet != nil {
		kinds = h.Fleet.TargetKinds
	}
	workloads, err := promotions.Workloads(ctx, h.Database, kinds, items)
	if err != nil {
		return nil, scope, err
	}
	return promotions.NewMatcher(workloads, atelier), scope, nil
}

// matching returns the condition for a workload, or nil without filters.
func matching(cluster *[]string, namespace, kind, name *string) func(history.Workload) bool {
	clusters := value(cluster, nil)
	if len(clusters) == 0 && namespace == nil && kind == nil && name == nil {
		return nil
	}
	var kinds *kindSelector
	if kind != nil {
		kinds = new(parseKind(*kind))
	}
	return func(w history.Workload) bool {
		return (len(clusters) == 0 || slices.Contains(clusters, w.Cluster)) && (kinds == nil || kinds.matches(w)) &&
			w.Namespace == value(namespace, w.Namespace) && w.Name == value(name, w.Name)
	}
}

func compareStages(a, b promotions.Key) int {
	return cmp.Or(strings.Compare(a.Cluster, b.Cluster), strings.Compare(a.Project, b.Project), strings.Compare(a.Stage, b.Stage))
}

func stageOf(s *promotions.Stage) PromotionStage {
	out := PromotionStage{
		Cluster: s.Cluster, Project: s.Project, Name: s.Stage, Health: optional(s.Health), Freight: freightOf(s.Freight),
		LastPromotion: promotionOf(s.Last), CurrentPromotion: promotionOf(s.Current), Workloads: identitiesOf(s.Workloads),
	}
	if s.Missing {
		out.Incomplete = new(true)
	}
	if !s.Whole {
		return out
	}
	var targets []PromotionTarget
	for _, w := range s.Findings.Writes {
		if w.Unknown && w.Path == "" || w.BranchUnknown {
			continue // It may write nothing, or somewhere else.
		}
		t := PromotionTarget{Repository: w.Repository, Branch: optional(w.Branch), Path: optional(w.Path)}
		if !slices.ContainsFunc(targets, func(o PromotionTarget) bool {
			return o.Repository == t.Repository && value(o.Branch, "") == w.Branch && value(o.Path, "") == w.Path
		}) {
			targets = append(targets, t)
		}
	}
	out.WritesTo = filled(targets)
	return out
}

// hiddenMessage is instead of one that can name what the caller can't see.
const hiddenMessage = "Only those who see everything can read the message of Kargo"

func promotionOf(p *promotions.Promotion) *Promotion {
	if p == nil {
		return nil
	}
	message := p.Message
	if message != "" && !p.Readable && !p.Waits {
		message = hiddenMessage
	}
	var incomplete *bool
	if p.Missing {
		incomplete = new(true)
	}
	return &Promotion{
		ID: p.ID(), Cluster: p.Cluster, Project: p.Project, Stage: p.Stage, Name: optional(p.Name), Phase: p.Phase, Message: optional(message),
		Freight: freightOf(p.Freight), CreatedAt: p.CreatedAt, StartedAt: utcOf(p.StartedAt), FinishedAt: utcOf(p.FinishedAt),
		Workloads: identitiesOf(p.Workloads), Incomplete: incomplete,
	}
}

func identitiesOf(workloads []history.Workload) []WorkloadIdentity {
	out := make([]WorkloadIdentity, 0, len(workloads))
	for _, w := range workloads {
		out = append(out, identityOf(w))
	}
	return out
}

func freightOf(f *promotions.Freight) *Freight {
	if f == nil {
		return nil
	}
	var images []FreightImage
	for _, i := range f.Images {
		images = append(images, FreightImage{Repository: i.Repository, Tag: optional(i.Tag), Digest: optional(i.Digest)})
	}
	var commits []FreightCommit
	for _, c := range f.Commits {
		commits = append(commits, FreightCommit{Repository: c.Repository, ID: c.ID, Tag: optional(c.Tag), Branch: optional(c.Branch)})
	}
	var charts []FreightChart
	for _, c := range f.Charts {
		charts = append(charts, FreightChart{Repository: c.Repository, Name: optional(c.Name), Version: c.Version})
	}
	return &Freight{Name: f.Name, Images: filled(images), Commits: filled(commits), Charts: filled(charts)}
}
