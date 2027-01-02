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
	repopath "path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/drains"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/incluster"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

// noDraining says why this server doesn't empty nodes, or "".
func noDraining(h *handler) string {
	switch {
	case h.Database == nil || h.Agents == nil:
		return "Agents empty nodes, and they can't connect to this server"
	case h.Fleet == nil:
		return "Nodes are only emptied by a server with --enable-analysis"
	}
	return ""
}

// drainable returns the cluster when the caller can use the operation for all of it.
func (h *handler) drainable(ctx context.Context, cluster string) (*clusters.Place, error) {
	if why := noDraining(h); why != "" {
		return nil, &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeAgentsRequired, Detail: why}
	}
	if _, err := scopeOf(ctx, &[]string{cluster}, nil); err != nil {
		return nil, err
	}
	if !permitted(ctx).Includes(cluster, "") {
		return nil, forbidden("This needs the right for the whole cluster")
	}
	places, err := h.Agents.Places(ctx)
	if err != nil {
		return nil, err
	}
	place := fleet.PlaceNamed(places, cluster)
	if place == nil {
		return nil, notFound("There is no agent for a cluster with this name")
	}
	return place, nil
}

func (h *handler) GetDraining(ctx context.Context, r GetDrainingRequestObject) (GetDrainingResponseObject, error) {
	place, err := h.drainable(ctx, r.Cluster)
	if err != nil {
		return nil, err
	}
	out, err := h.draining(ctx, place)
	if err != nil {
		return nil, err
	}
	return GetDraining200JSONResponse(*out), nil
}

// draining returns everything about the nodes that are emptied in the cluster.
func (h *handler) draining(ctx context.Context, place *clusters.Place) (*ClusterDraining, error) {
	store := h.Fleet.Drains
	settings, search, err := store.Settings(ctx, place.Name)
	if err != nil {
		return nil, err
	}
	out := &ClusterDraining{
		Cluster: place.Name, CanDrain: place.CanDrain, Connected: place.Connected, CanStart: h.Fleet.WriteToGit,
		Settings: DrainingSettings{
			Mode: DrainMode(settings.Mode), MaxNodesPerDay: settings.MaxPerDay, AllowSelfApproval: settings.AllowSelf,
			ReadyTimeoutSeconds: int(settings.ReadyTimeout.Seconds()), RemovalTimeoutSeconds: int(settings.RemovalTimeout.Seconds()),
		},
		SettingsBy: settings.By, Search: DrainSearch{Nodes: search.Nodes, Blocked: []DrainPlan{}, Error: optional(search.Error), Wanted: optional(search.Wanted)},
		Last: []NodeDrain{},
	}
	if settings.By != nil {
		out.SettingsAt = new(settings.SettledAt.UTC())
	}
	if !search.At.IsZero() {
		out.Search.At = new(search.At.UTC())
	}
	for _, p := range search.Blocked {
		out.Search.Blocked = append(out.Search.Blocked, *p)
	}
	current, err := store.Current(ctx, place.Name)
	if err != nil {
		return nil, err
	}
	var plan *consolidation.DrainPlan
	if current != nil {
		out.Current, plan = new(h.nodeDrainOf(ctx, current)), current.Plan
	}
	if settings.Mode == drains.On && (current == nil || current.State == drains.Planned) {
		hold, err := store.Held(ctx, place.Name, settings, plan)
		if err != nil {
			return nil, err
		}
		if hold != nil {
			out.Hold = &DrainHold{Code: string(hold.Code), Message: hold.Message}
		}
	}
	last, err := store.Last(ctx, place.Name, fleet.DrainsShown)
	if err != nil {
		return nil, err
	}
	for _, d := range last {
		out.Last = append(out.Last, h.nodeDrainOf(ctx, d))
	}
	return out, nil
}

func (h *handler) nodeDrainOf(ctx context.Context, d *drains.Drain) NodeDrain {
	out := NodeDrain{
		ID: d.ID, Node: d.Node, State: NodeDrainState(d.State), DryRun: d.DryRun, Plan: *d.Plan, Price: d.Price, RequestedBy: d.By,
		PlannedAt: d.PlannedAt.UTC(), CheckedAt: d.CheckedAt.UTC(), Error: optional(d.Error), Result: optional(string(d.Result)),
		Reason: optional(string(d.Reason)), Message: optional(d.Message), EndedAt: inUTC(d.EndedAt),
	}
	if d.StopAt != nil && d.StopBy != nil {
		out.Stop = &DrainStop{By: *d.StopBy, At: d.StopAt.UTC(), Message: optional(d.StopMessage)}
	}
	if p := d.Progress; p != nil {
		out.Progress = &DrainProgress{
			Phase: string(p.Phase), Message: optional(p.Message), StartedAt: p.StartedAt.UTC(), CordonedAt: inUTC(p.CordonedAt), UpdatedAt: p.UpdatedAt.UTC(),
			Pods: []DrainProgressPod{},
		}
		for _, pod := range p.Pods {
			out.Progress.Pods = append(out.Progress.Pods, DrainProgressPod{Namespace: pod.Namespace, Name: pod.Name, State: string(pod.State)})
		}
	}
	if r := d.Approval; r != nil {
		out.Approval = h.drainApprovalOf(ctx, r)
	}
	return out
}

func (h *handler) drainApprovalOf(ctx context.Context, r *approval.Request) *DrainApproval {
	a := &DrainApproval{
		State: ApprovalState(r.State), Digest: r.Digest, RequestedAt: r.RequestedAt.UTC(), RequesterUnknown: r.Unknown, AllowSelf: r.AllowSelf, Message: optional(r.Message),
	}
	if r.Open() {
		if a.ExpiresAt = new(r.ExpiresAt.UTC()); !r.ExpiresAt.After(time.Now()) {
			a.State, a.ExpiresAt = ApprovalExpired, nil // It is kept in a moment.
		}
	}
	if r.DecidedBy != nil && r.DecidedAt != nil {
		a.Decision = &ApprovalDecision{By: *r.DecidedBy, At: r.DecidedAt.UTC(), Comment: optional(r.Comment)}
	}
	if a.State == ApprovalPending {
		a.MayDecide = mayDecideDrain(ctx, r)
	}
	return a
}

// mayDecideDrain tells what approval.DecideDrain would say to the caller.
func mayDecideDrain(ctx context.Context, r *approval.Request) *MayDecide {
	person := personWithSession(ctx)
	problem := func(p *auth.Problem, reject bool) *MayDecide {
		return &MayDecide{Reject: reject, Code: &p.Code, Message: new(drainDetail(p.Code, p.Detail))}
	}
	switch {
	case person == nil:
		return problem(sessionRequired, false)
	case !auth.CallerOf(ctx).Scope(access.Approve).Includes(r.Content.Workload.Cluster, ""):
		return problem(asProblem(decisionProblem(approval.ErrForbidden)), false)
	case !r.AllowSelf && r.Include(person.ID):
		return problem(asProblem(decisionProblem(approval.ErrOwn)), true)
	case r.TooUnknown():
		return problem(asProblem(decisionProblem(approval.ErrRequesterUnknown)), true)
	}
	return &MayDecide{Approve: true, Reject: true}
}

// drainDetail words what is in the way of a decision about a node.
func drainDetail(code, detail string) string {
	switch code {
	case auth.CodeForbidden:
		return "This needs the role approver for the whole cluster"
	case auth.CodeOwnRequest:
		return "You asked for this plan, so somebody else has to approve it"
	case auth.CodeChangeDiffers:
		return "The plan isn't what you saw any more. Look at it again"
	case auth.CodeAlreadyDecided:
		return "Somebody has already decided about this plan"
	case auth.CodeRequesterUnknown:
		return "Nobody knows who asked for this plan, so it could be you. Somebody has to ask again, signed in or with a personal token"
	case auth.CodeApprovalEnded:
		return "The plan doesn't wait for a decision any more"
	}
	return detail
}

func (h *handler) PutDraining(ctx context.Context, r PutDrainingRequestObject) (PutDrainingResponseObject, error) {
	place, err := h.drainable(ctx, r.Cluster)
	if err != nil {
		return nil, err
	}
	b := r.Body
	next := drains.Settings{
		Mode: drains.Mode(b.Mode), MaxPerDay: b.MaxNodesPerDay, AllowSelf: b.AllowSelfApproval,
		ReadyTimeout: seconds(b.ReadyTimeoutSeconds), RemovalTimeout: seconds(b.RemovalTimeoutSeconds),
	}
	if field, problem := next.Check(); field != "" {
		return nil, invalid(field + ": " + problem)
	}
	if next.Mode == drains.On && !h.Fleet.WriteToGit {
		return nil, conflict(auth.CodeChangesDisabled, "mode: this server only recommends, because "+service.WritesOff+". Use dryRun to see the plans")
	}
	err = h.Fleet.Drains.Save(ctx, place.Name, next, actor.From(ctx))
	if errors.Is(err, drains.ErrNobodyApproves) {
		return nil, conflict(auth.CodeNoApprovals, "mode: "+err.Error())
	}
	if err != nil {
		return nil, drainProblem(err)
	}
	out, err := h.draining(ctx, place)
	if err != nil {
		return nil, err
	}
	return PutDraining200JSONResponse(*out), nil
}

// seconds can't overflow for what Settings.Check refuses anyway.
func seconds(n int) time.Duration { return time.Duration(min(max(n, 0), 1<<20)) * time.Second }

func conflict(code, detail string) error {
	return &auth.Problem{Status: http.StatusConflict, Code: code, Detail: detail}
}

func drainProblem(err error) error {
	var busy *drains.BusyError
	switch {
	case errors.As(err, &busy):
		return conflict(auth.CodeDrainBusy, err.Error())
	case errors.Is(err, drains.ErrOff):
		return conflict(auth.CodeDrainingOff, "Nobody has turned this on for the cluster")
	case errors.Is(err, drains.ErrEnded):
		return conflict(auth.CodeDrainEnded, "This is over already")
	case errors.Is(err, incluster.ErrNoCluster):
		return notFound("There is no cluster with this name")
	}
	return err
}

func (h *handler) RequestDrain(ctx context.Context, r RequestDrainRequestObject) (RequestDrainResponseObject, error) {
	place, err := h.drainable(ctx, r.Cluster)
	if err != nil {
		return nil, err
	}
	node := r.Body.Node
	if node == "" || len(node) > 253 || !storable(node) || strings.ContainsAny(node, " /\n") {
		return nil, invalid("node: this isn't the name of a node")
	}
	if !place.CanDrain {
		return nil, conflict(auth.CodeDrainingOff, "The agent of the cluster was installed without the right to empty nodes")
	}
	if err := h.Fleet.Drains.Request(ctx, place.Name, drains.Wanted{Node: node, By: actor.From(ctx)}); err != nil {
		return nil, drainProblem(err)
	}
	out, err := h.draining(ctx, place)
	if err != nil {
		return nil, err
	}
	return RequestDrain202JSONResponse(*out), nil
}

// oneDrain returns a drain of the cluster.
func (h *handler) oneDrain(ctx context.Context, cluster, id string) (*clusters.Place, *drains.Drain, error) {
	place, err := h.drainable(ctx, cluster)
	if err != nil {
		return nil, nil, err
	}
	d, err := h.Fleet.Drains.Get(ctx, place.Name, id)
	if err != nil {
		return nil, nil, err
	}
	if d == nil {
		return nil, nil, notFound("There is no such plan")
	}
	return place, d, nil
}

func (h *handler) GetDrain(ctx context.Context, r GetDrainRequestObject) (GetDrainResponseObject, error) {
	_, d, err := h.oneDrain(ctx, r.Cluster, r.Drain)
	if err != nil {
		return nil, err
	}
	return GetDrain200JSONResponse(h.nodeDrainOf(ctx, d)), nil
}

func (h *handler) ApproveDrain(ctx context.Context, r ApproveDrainRequestObject) (ApproveDrainResponseObject, error) {
	out, err := h.decideDrain(ctx, r.Cluster, approval.Decision{Change: r.Drain, Digest: r.Body.Digest, Comment: value(r.Body.Comment, ""), Approve: true})
	if err != nil {
		return nil, err
	}
	return ApproveDrain200JSONResponse(*out), nil
}

func (h *handler) RejectDrain(ctx context.Context, r RejectDrainRequestObject) (RejectDrainResponseObject, error) {
	if strings.TrimSpace(r.Body.Comment) == "" {
		return nil, invalid("comment: say why")
	}
	out, err := h.decideDrain(ctx, r.Cluster, approval.Decision{Change: r.Drain, Digest: r.Body.Digest, Comment: r.Body.Comment})
	if err != nil {
		return nil, err
	}
	return RejectDrain200JSONResponse(*out), nil
}

func (h *handler) decideDrain(ctx context.Context, cluster string, d approval.Decision) (*ClusterDraining, error) {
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
	place, _, err := h.oneDrain(ctx, cluster, d.Change)
	if err != nil {
		return nil, err
	}
	if d.Approve && !h.Fleet.WriteToGit {
		return nil, conflict(auth.CodeChangesDisabled, "This server only recommends, because "+service.WritesOff)
	}
	if err := h.Fleet.Drains.Decide(ctx, place.Name, d); err != nil {
		err = decisionProblem(err)
		if p := (*auth.Problem)(nil); errors.As(err, &p) {
			p.Detail = drainDetail(p.Code, p.Detail)
		}
		return nil, err
	}
	return h.draining(ctx, place)
}

func (h *handler) StopDrain(ctx context.Context, r StopDrainRequestObject) (StopDrainResponseObject, error) {
	message, err := reasonOf("message", r.Body.Message)
	if err != nil {
		return nil, err
	}
	place, d, err := h.oneDrain(ctx, r.Cluster, r.Drain)
	if err != nil {
		return nil, err
	}
	if err := h.Fleet.Drains.Stop(ctx, place.Name, d.ID, actor.From(ctx), message); err != nil {
		return nil, drainProblem(err)
	}
	out, err := h.draining(ctx, place)
	if err != nil {
		return nil, err
	}
	return StopDrain200JSONResponse(*out), nil
}

// ProposeBlockerFix opens a pull request in the repository of a workload.
func (h *handler) ProposeBlockerFix(ctx context.Context, r ProposeBlockerFixRequestObject) (ProposeBlockerFixResponseObject, error) {
	if h.Database == nil || h.Fleet == nil {
		return nil, &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeAgentsRequired, Detail: noFleet}
	}
	if _, err := scopeOf(ctx, &[]string{r.Cluster}, nil); err != nil {
		return nil, err
	}
	object := r.Body.Object
	if !permitted(ctx).Includes(r.Cluster, object.Namespace) {
		return nil, forbidden("This needs the role operator for the namespace")
	}
	file := value(r.Body.Path, "")
	if file != "" && !manifestPath(file) {
		return nil, invalid("path: this has to be a YAML file in the repository, such as apps/web.yaml")
	}
	refuse := func(why string) error { return conflict(auth.CodeFixNotPossible, why) }
	b, err := h.Fleet.Unblockable(ctx, r.Cluster, consolidation.Code(r.Body.Code), object)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, refuse("There is no such blocker any more, or a pull request can't end it")
	}
	b.Workloads = within(permitted(ctx), r.Cluster, b.Workloads)
	operation, err := h.Audit.Begin(ctx, audit.Event{
		Action:  audit.FixPropose,
		Object:  audit.Object{Type: audit.TypeWorkload, Cluster: r.Cluster, Namespace: object.Namespace, Group: object.Group, Kind: object.Kind, Name: object.Name},
		Details: map[string]any{"blockerCode": b.Code, "fix": b.Fix.Git},
	})
	if err != nil {
		return nil, err
	}
	pr, created, err := h.Fleet.UnblockInGit(ctx, r.Cluster, b, file)
	if err != nil {
		operation.End(ctx, err.Error(), nil)
	} else {
		operation.End(ctx, "", map[string]any{"pullRequest": pr.URL, "created": created})
	}
	var not *fleet.NotInGitError
	var recommendOnly *service.RecommendOnlyError
	var git *fleet.GitError
	switch {
	case errors.As(err, &not), errors.As(err, &recommendOnly), errors.Is(err, fleet.ErrController):
		return nil, refuse(err.Error())
	case errors.As(err, &git):
		return nil, &auth.Problem{Status: http.StatusBadGateway, Code: auth.CodePullRequestRefused, Detail: "Writing to Git failed: " + err.Error()}
	case err != nil:
		return nil, err
	}
	return ProposeBlockerFix200JSONResponse{Number: pr.Number, URL: pr.URL, Title: pr.Title, Created: created}, nil
}

func within(scope access.Scope, cluster string, list []consolidation.Object) (out []consolidation.Object) {
	for _, o := range list {
		if scope.Includes(cluster, o.Namespace) {
			out = append(out, o)
		}
	}
	return out
}

// manifestPath tells whether p stays inside of a repository and can be a manifest.
func manifestPath(p string) bool {
	ext := repopath.Ext(p)
	return len(p) <= 1024 && storable(p) && repopath.Clean(p) == p && !repopath.IsAbs(p) && p != ".." && !strings.HasPrefix(p, "../") &&
		!strings.ContainsAny(p, "\\\n\r?#%") && (ext == ".yaml" || ext == ".yml")
}
