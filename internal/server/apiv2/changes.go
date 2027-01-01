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
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

func (h *handler) GetHistory(ctx context.Context, r GetHistoryRequestObject) (GetHistoryResponseObject, error) {
	p := path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component}
	scope, err := p.scope(ctx)
	if err != nil {
		return nil, err
	}
	// A Tailoring that is now for a workload somewhere else can have points of this one.
	items, err := h.tailorings(ctx, access.Everything())
	if err != nil {
		return nil, err
	}
	workload, ok, err := p.one(identities(slices.DeleteFunc(h.workloadsOf(items), func(m managed) bool { return !inScope(scope, m.Workload) })))
	if err != nil {
		return nil, err
	}
	// When the database is away this fails, because an answer without it would
	// lack history that exists.
	var saved []history.Point
	if h.history != nil {
		if !ok {
			if workload, ok, err = h.savedWorkload(ctx, scope, p); err != nil {
				return nil, err
			}
		}
		if ok {
			if saved, err = h.history.Points(ctx, scope, workload); err != nil {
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
func (h *handler) savedWorkload(ctx context.Context, scope access.Scope, p path) (history.Workload, bool, error) {
	kind := parseKind(p.kind)
	workloads, err := h.history.Workloads(ctx, history.Filter{
		Scope: scope, Kind: kind.kind, Group: kind.group, Name: p.name, Component: p.component,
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
	if filter.Scope, err = scopeOf(ctx, p.Cluster, nil); err != nil {
		return nil, err
	}
	if p.Kind != nil {
		kind := parseKind(*p.Kind)
		filter.Kind, filter.Group = kind.kind, kind.group
	}
	var phases []history.Phase
	pullRequests := true
	for _, phase := range value(p.Phase, nil) {
		if phase == AnyPhase {
			phases, pullRequests = nil, false
			break
		}
		phases = append(phases, history.Phase(phase))
	}
	var approvals []string
	for _, state := range value(p.Approval, nil) {
		approvals, pullRequests = append(approvals, string(state)), false
	}
	var ids []string
	if value(p.MayApprove, false) {
		if pullRequests = false; approvals == nil {
			approvals = []string{string(approval.Pending)}
		}
		if ids, err = h.approvable(ctx, filter.Scope); err != nil {
			return nil, err
		}
	}
	// One more tells whether there is another page.
	changes, counts, err := h.changes(ctx, history.ChangeQuery{
		Filter: filter, State: string(value(p.State, "")), Phases: phases, PullRequests: pullRequests, Approval: approvals, IDs: ids,
		Since: p.Since, Before: p.Before, After: last, Limit: size + 1,
	})
	if err != nil {
		return nil, err
	}
	list := ListChanges200JSONResponse{Items: []Change{}, Phases: map[string]int{}}
	for phase, n := range counts {
		list.Phases[string(phase)] = n
		list.Total += n
	}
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
	shown := make([]*Change, len(list.Items))
	for i := range list.Items {
		shown[i] = &list.Items[i]
	}
	return list, h.addApprovals(ctx, shown)
}

// changes returns the changes that q selects in the status of the Tailorings and, if there is a
// database, those that are only there. counts has how many there are on all pages.
func (h *handler) changes(ctx context.Context, q history.ChangeQuery) (changes []history.Change, counts map[history.Phase]int, err error) {
	// A Tailoring that is now for a workload somewhere else can have changes of those in scope.
	items, err := h.tailorings(ctx, access.Everything())
	if err != nil {
		return nil, nil, err
	}
	counts = map[history.Phase]int{}
	all := q
	all.After = nil
	var current []history.Change
	for i := range items {
		current = append(current, history.ChangesOf(&items[i], store.ClusterOf(&items[i]))...)
	}
	if h.history != nil {
		if err := h.history.Recognize(ctx, current); err != nil {
			return nil, nil, err
		}
	}
	for _, c := range current {
		// The database can be behind the status, so it is not asked about any
		// of these, also not about those that don't match.
		q.Except = append(q.Except, c.ID)
		if all.Selects(&c) {
			counts[c.Phase()]++
		}
		if q.Selects(&c) {
			changes = append(changes, c)
		}
	}
	if h.history != nil {
		saved, err := h.history.Changes(ctx, q)
		if err != nil {
			return nil, nil, err
		}
		changes = append(changes, saved...)
		more, err := h.history.CountChanges(ctx, q)
		if err != nil {
			return nil, nil, err
		}
		for phase, n := range more {
			counts[phase] += n
		}
	}
	slices.SortFunc(changes, history.CompareChanges)
	changes = changes[:min(len(changes), q.Limit)]
	return changes, counts, h.setRequestedBy(ctx, changes)
}

// setRequestedBy adds what only the database has.
func (h *handler) setRequestedBy(ctx context.Context, changes []history.Change) error {
	if h.history == nil || len(changes) == 0 {
		return nil
	}
	ids := make([]string, len(changes))
	for i := range changes {
		ids[i] = changes[i].ID
	}
	by, err := h.history.RequestedBy(ctx, ids)
	if err != nil {
		return err
	}
	for i := range changes {
		if a, ok := by[changes[i].ID]; ok {
			changes[i].RequestedBy = &a
		}
	}
	return nil
}

func (h *handler) GetChange(ctx context.Context, r GetChangeRequestObject) (GetChangeResponseObject, error) {
	one, err := h.oneChange(ctx, r.Change)
	if err != nil {
		return nil, err
	}
	c := h.changeOf(*one)
	if err := h.addApprovals(ctx, []*Change{&c}); err != nil {
		return nil, err
	}
	var turns []history.Turn
	var proposed time.Time
	if h.history != nil && !one.Proposed && one.Withdrawn == nil {
		if proposed, err = h.history.ProposedAt(ctx, one.ID); err != nil {
			return nil, err
		}
		if turns, err = h.history.Turns(ctx, one); err != nil {
			return nil, err
		}
	}
	events := eventsOf(*one, proposed, turns)
	if a := c.Approval; a != nil && a.State == ApprovalRejected && a.Decision != nil {
		events[len(events)-1].Actor = a.Decision.By
	}
	if a := c.Applied; a != nil && a.Undo != nil && events[len(events)-1].Phase == PhaseUndone {
		events[len(events)-1].Actor = a.Undo.RequestedBy
	}
	return GetChange200JSONResponse{
		ID: c.ID, Workload: c.Workload, Tailoring: c.Tailoring, Phase: c.Phase, Message: c.Message, ApplyWith: c.ApplyWith, Applied: c.Applied, WaitingFor: c.WaitingFor, Approval: c.Approval, RequestedBy: c.RequestedBy,
		Provider: c.Provider, Number: c.Number, URL: c.URL, State: c.State, CreatedAt: c.CreatedAt, MergedAt: c.MergedAt,
		MergeCommit: c.MergeCommit, RolledOutAt: c.RolledOutAt, Replicas: c.Replicas, PodSecondsPerDay: c.PodSecondsPerDay,
		Before: c.Before, Written: c.Written, Autoscaling: c.Autoscaling, Trigger: c.Trigger, Baseline: c.Baseline, BaselineWindow: c.BaselineWindow, Verification: c.Verification, Events: events,
	}, nil
}

// eventsOf returns what the times in a change tell, together with turns.
// proposed is when one with a pull request was proposed, or the zero time.
func eventsOf(c history.Change, proposed time.Time, turns []history.Turn) []ChangeEvent {
	r := c.Record
	var events []ChangeEvent
	opened := PhaseOpened
	if r.Applied != nil {
		opened = PhaseApplying
	}
	if w := c.Withdrawn; c.Proposed || w != nil {
		events = append(events, ChangeEvent{Time: r.CreatedAt.UTC(), Phase: PhaseProposed})
		if w != nil {
			events = append(events, ChangeEvent{Time: w.Time.UTC(), Phase: ChangePhase(c.Phase()), Message: optional(w.Reason)})
		}
	} else {
		if !proposed.IsZero() {
			events = append(events, ChangeEvent{Time: proposed.UTC(), Phase: PhaseProposed})
		}
		events = append(events, ChangeEvent{Time: r.CreatedAt.UTC(), Phase: opened})
	}
	if r.MergedAt != nil && r.Applied == nil {
		events = append(events, ChangeEvent{Time: r.MergedAt.UTC(), Phase: ChangePhase(history.Merged)})
	}
	if r.RolledOutAt != nil {
		events = append(events, ChangeEvent{Time: r.RolledOutAt.UTC(), Phase: ChangePhase(history.RolledOut)})
	}
	switch phase := c.Phase(); phase {
	case history.Verified, history.Regressed, history.Inconclusive:
		if at := r.Verification.CheckedAt; at != nil {
			events = append(events, ChangeEvent{Time: at.UTC(), Phase: ChangePhase(phase), Message: optional(r.Verification.Message)})
		}
	case history.Undone, history.Superseded, history.Failed:
		if at := r.Applied.Since; at != nil {
			events = append(events, ChangeEvent{Time: at.UTC(), Phase: ChangePhase(phase), Message: optional(r.Applied.Message)})
		}
	}
	for _, t := range turns {
		events = append(events, ChangeEvent{Time: t.Time.UTC(), Phase: ChangePhase(t.Phase)})
	}
	slices.SortStableFunc(events[1:], func(a, b ChangeEvent) int { return a.Time.Compare(b.Time) })
	for i := range events {
		events[i].Actor = actor.From(context.Background())
	}
	if c.RequestedBy != nil {
		events[0].Actor = *c.RequestedBy
	}
	return events
}

func changedTargets(a *autoscalingv1alpha1.ChangeAutoscaling) *ChangeAutoscaling {
	if a == nil {
		return nil
	}
	out := &ChangeAutoscaling{Path: a.Path, Targets: make([]AutoscalingTarget, 0, len(a.Targets)), LiveAt: timeOf(a.LiveAt)}
	for i := range a.Targets {
		out.Targets = append(out.Targets, targetOf(&a.Targets[i]))
	}
	return out
}

func (h *handler) changeOf(c history.Change) Change {
	r := c.Record
	change := Change{
		ID: c.ID, Workload: identityOf(c.Workload),
		Phase: ChangePhase(c.Phase()), ApplyWith: ApplyWithPullRequest,
		Provider: optional(r.Provider), RequestedBy: c.RequestedBy,
		CreatedAt: r.CreatedAt.UTC(), MergedAt: timeOf(r.MergedAt), MergeCommit: optional(r.MergeCommitSHA), RolledOutAt: timeOf(r.RolledOutAt),
		Replicas: r.Replicas, PodSecondsPerDay: r.PodSecondsPerDay,
		Before: append([]NamedResources{}, r.Before...), Written: append([]NamedResources{}, r.Written...),
		Baseline: filled(r.Baseline), Verification: r.Verification,
	}
	if c.Tailoring.Name != "" {
		change.Tailoring = &service.TailoringRef{
			Cluster: cmp.Or(c.TailoringCluster, h.Cluster), Namespace: c.Tailoring.Namespace, Name: c.Tailoring.Name,
		}
	}
	switch {
	case r.Applied != nil:
		change.ApplyWith = ApplyWithAgent
		if !c.Proposed && c.Withdrawn == nil {
			change.Applied = appliedOf(r.Applied)
		}
	case !c.Proposed && c.Withdrawn == nil:
		change.Number, change.URL, change.State = &r.PRNumber, optional(r.PRUrl), new(ChangeState(r.State))
	}
	change.Autoscaling = changedTargets(r.Autoscaling)
	if r.Trigger != nil {
		change.Trigger = &ChangeTrigger{
			ScaledObject: r.Trigger.ScaledObject, Action: ChangeTriggerAction(r.Trigger.Action),
			URL: optional(r.Trigger.URL), FallbackReplicas: r.Trigger.FallbackReplicas, AppliedAt: timeOf(r.Trigger.AppliedAt),
		}
		if r.Trigger.Result != "" {
			change.Trigger.Result = new(ChangeTriggerResult(r.Trigger.Result))
		}
	}
	if w := c.Withdrawn; w != nil {
		change.Message = optional(w.Reason)
	}
	if w := c.WaitingFor; w != nil {
		change.WaitingFor = &ChangeWait{Code: w.Code, Message: w.Message, Until: w.Until}
	}
	if w := r.BaselineWindow; w != nil {
		change.BaselineWindow = optional(w.Duration.String())
	}
	return change
}
