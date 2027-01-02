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
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/server/auth"
)

// canApprove tells whether people can sign in to this server.
func (h *handler) canApprove() bool { return h.Database != nil && h.SignIn.Configured() }

func (h *handler) ApproveChange(ctx context.Context, r ApproveChangeRequestObject) (ApproveChangeResponseObject, error) {
	c, err := h.decide(ctx, approval.Decision{Change: r.Change, Digest: r.Body.Digest, Comment: value(r.Body.Comment, ""), Approve: true})
	if err != nil {
		return nil, err
	}
	return ApproveChange200JSONResponse(*c), nil
}

func (h *handler) RejectChange(ctx context.Context, r RejectChangeRequestObject) (RejectChangeResponseObject, error) {
	if strings.TrimSpace(r.Body.Comment) == "" {
		return nil, invalid("comment: say why, so that whoever asked for the change knows")
	}
	c, err := h.decide(ctx, approval.Decision{Change: r.Change, Digest: r.Body.Digest, Comment: r.Body.Comment})
	if err != nil {
		return nil, err
	}
	return RejectChange200JSONResponse(*c), nil
}

// decide keeps a decision of the caller, and returns the change as it is then.
func (h *handler) decide(ctx context.Context, d approval.Decision) (*Change, error) {
	person := personWithSession(ctx)
	if person == nil {
		return nil, sessionRequired
	}
	if d.Digest == "" {
		return nil, invalid("digest: send the one of what was shown")
	}
	d.Person, d.Comment = person.ID, strings.TrimSpace(d.Comment)
	if utf8.RuneCountInString(d.Comment) > approval.MaxComment || !storable(d.Comment) {
		return nil, invalid("comment: at most 1000 characters of text")
	}
	before, err := h.oneChange(ctx, d.Change)
	if err != nil {
		return nil, err
	}
	if w := before.Workload; !permitted(ctx).Includes(w.Cluster, w.Namespace) {
		return nil, decisionProblem(approval.ErrForbidden)
	}
	d.Change = before.ID
	if err := approval.Decide(ctx, h.Database, h.SignIn, d); err != nil {
		return nil, decisionProblem(err)
	}
	after, err := h.oneChange(ctx, d.Change)
	if err != nil {
		return nil, err
	}
	c := h.changeOf(*after)
	return &c, h.addApprovals(ctx, []*Change{&c})
}

func decisionProblem(err error) error {
	for _, p := range []struct {
		err    error
		status int
		code   string
		detail string
	}{
		{approval.ErrForbidden, http.StatusForbidden, auth.CodeForbidden, "This needs the role approver for the workload"},
		{approval.ErrForbiddenBeside, http.StatusForbidden, auth.CodeForbidden, "The change also changes something else than this workload, so approving it needs the role approver there too"},
		{approval.ErrOwn, http.StatusForbidden, auth.CodeOwnRequest, "You asked for this change, or changed a policy or the override that it can come from, so somebody else has to approve it"},
		{approval.ErrDiffers, http.StatusConflict, auth.CodeChangeDiffers, "The change isn't what you saw any more. Look at it again"},
		{approval.ErrDecided, http.StatusConflict, auth.CodeAlreadyDecided, "Somebody has already decided about this change"},
		{approval.ErrRequesterUnknown, http.StatusConflict, auth.CodeRequesterUnknown, "Nobody knows who asked for this change, so it could be you. " +
			"Somebody has to ask again, signed in or with a personal token"},
		{approval.ErrEnded, http.StatusConflict, auth.CodeApprovalEnded, "The change doesn't wait for a decision any more"},
	} {
		if errors.Is(err, p.err) {
			return &auth.Problem{Status: p.status, Code: p.code, Detail: p.detail}
		}
	}
	return err
}

// oneChange returns the change with this id if the caller can see it. The id of one that went into
// an open pull request leads to the change of that, for those who can see it.
func (h *handler) oneChange(ctx context.Context, id string) (*history.Change, error) {
	scope, err := scopeOf(ctx, nil, nil)
	if err != nil {
		return nil, err
	}
	query := history.ChangeQuery{Filter: history.Filter{Scope: scope}, ID: id, Limit: 1}
	changes, _, err := h.changes(ctx, query)
	if err == nil && len(changes) == 0 && h.history != nil {
		if query.ID, err = h.history.Current(ctx, id); err == nil && query.ID != "" {
			changes, _, err = h.changes(ctx, query)
		}
	}
	if err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		return nil, notFound("There is no such change")
	}
	return &changes[0], nil
}

// addApprovals adds what is known about the approvals of changes, and about those that agents apply.
func (h *handler) addApprovals(ctx context.Context, changes []*Change) error {
	if h.Database == nil || len(changes) == 0 {
		return nil
	}
	ids := make([]string, len(changes))
	for i, c := range changes {
		ids[i] = c.ID
	}
	found, err := approval.Of(ctx, h.Database, ids)
	if err != nil {
		return err
	}
	if err := h.addApplied(ctx, changes); err != nil {
		return err
	}
	for _, c := range changes {
		if r := found[c.ID]; r != nil {
			c.Approval = approvalOf(r, readable(ctx), time.Now())
			if r.Open() {
				// The change was read before, and can have other values than those of the digest.
				c.Before, c.Written = engine.RecordsOf(r.Content.Writes(), r.Content.Live)
				c.Autoscaling = nil
				if a := r.Content.Autoscaler; a != nil {
					c.Autoscaling = changedTargets(a.Converted)
				}
			}
			if r.State == approval.Pending && c.Approval.State == ApprovalPending {
				c.Approval.MayDecide = h.mayDecide(ctx, r)
			}
		}
	}
	return nil
}

// approvalOf leaves out what changes outside of scope, and says so.
func approvalOf(r *approval.Request, scope access.Scope, now time.Time) *ChangeApproval {
	a := &ChangeApproval{
		State: ApprovalState(r.State), Digest: r.Digest, ApplyWith: ApplyWith(r.Content.ApplyWith),
		Repository: optional(r.Content.Repository), Branch: optional(r.Content.BaseBranch), Path: optional(r.Content.Path),
		Requesters: append([]AuditActor{}, r.Actors...), RequesterUnknown: r.Unknown, AllowSelf: r.AllowSelf, Policies: []ApprovalPolicy{},
		RequestedAt: r.RequestedAt.UTC(), Message: optional(r.Message), Automatic: optional(r.Automatic()),
	}
	c := r.Content
	a.Provider, a.HeadBranch, a.WriteBackType, a.HelmValuePath = optional(c.Provider), optional(c.Branch), optional(string(c.Type)), optional(c.HelmValuePath)
	a.Flux, a.AutoscalerFile = c.Flux, c.AutoscalerFile
	if len(c.ContainerPaths) > 0 {
		a.ContainerPaths = &c.ContainerPaths
	}
	a.RuleChanges, a.FileChanges = append([]RuleChange{}, c.Edits...), []FileChange{}
	for _, e := range c.FileChanges {
		if o := e.OtherObject; o != nil && !scope.Includes(c.Workload.Cluster, o.Namespace) {
			a.HiddenFileChanges = true
			continue
		}
		a.FileChanges = append(a.FileChanges, e)
	}
	a.VerticalPodAutoscalers, a.ScalingTargets, a.AlignedResources = filled(c.Bounds()), filled(c.Targets()), filled(c.AlignedResources)
	if p := c.PullRequest; p != nil {
		a.PullRequest = &ApprovalPullRequest{Number: p.Number, URL: p.URL}
	}
	for _, p := range r.Content.Rules.Policies {
		if p.Approval {
			a.Policies = append(a.Policies, ApprovalPolicy{Name: p.Name, UpdatedAt: p.UpdatedAt.UTC(), UpdatedBy: p.UpdatedBy})
		}
	}
	switch {
	case !r.Open():
	case r.ExpiresAt.After(now):
		a.ExpiresAt = new(r.ExpiresAt.UTC())
	default:
		a.State, a.EndedAt = ApprovalExpired, new(r.ExpiresAt.UTC()) // It is kept in a moment.
	}
	if r.EndedAt != nil {
		a.EndedAt = new(r.EndedAt.UTC())
	}
	if r.DecidedBy != nil && r.DecidedAt != nil {
		a.Decision = &ApprovalDecision{By: *r.DecidedBy, At: r.DecidedAt.UTC(), Comment: optional(r.Comment)}
	}
	return a
}

// approvable returns the ids of the changes in scope that wait for an approval and that the caller
// may approve. It is never nil.
func (h *handler) approvable(ctx context.Context, scope access.Scope) ([]string, error) {
	ids := []string{}
	if h.Database == nil || personWithSession(ctx) == nil {
		return ids, nil
	}
	waiting, err := approval.Waiting(ctx, h.Database, scope)
	if err != nil {
		return nil, err
	}
	for _, r := range waiting {
		if h.mayDecide(ctx, r).Approve {
			ids = append(ids, r.ChangeID)
		}
	}
	return ids, nil
}

// mayDecide returns what the caller can do about the pending request r.
func (h *handler) mayDecide(ctx context.Context, r *approval.Request) *MayDecide {
	person, w := personWithSession(ctx), r.Content.Workload
	problem := func(p *auth.Problem, reject bool) *MayDecide {
		return &MayDecide{Reject: reject, Code: &p.Code, Message: &p.Detail}
	}
	switch {
	case person == nil:
		return problem(sessionRequired, false)
	case !auth.CallerOf(ctx).Scope(access.Approve).Includes(w.Cluster, w.Namespace):
		return problem(asProblem(decisionProblem(approval.ErrForbidden)), false)
	case !r.AllowSelf && r.Include(person.ID):
		return problem(asProblem(decisionProblem(approval.ErrOwn)), true)
	case r.TooUnknown():
		return problem(asProblem(decisionProblem(approval.ErrRequesterUnknown)), true)
	case slices.ContainsFunc(r.Content.OtherNamespaces(), func(namespace string) bool {
		return !auth.CallerOf(ctx).Scope(access.Approve).Includes(w.Cluster, namespace)
	}):
		return problem(asProblem(decisionProblem(approval.ErrForbiddenBeside)), true)
	}
	return &MayDecide{Approve: true, Reject: true}
}
