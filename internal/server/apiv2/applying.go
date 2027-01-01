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
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/util/validation"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/incluster"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

// maxReason is how long the reason for an undo, a pause or a stop can be.
const maxReason = 1000

func reasonOf(name string, text *string) (string, error) {
	out := strings.TrimSpace(value(text, ""))
	if utf8.RuneCountInString(out) > maxReason || !storable(out) {
		return "", invalid(name + ": at most 1000 characters of text")
	}
	return out, nil
}

// agentMayApply refuses a policy that lets agents apply changes when nobody can approve them.
func (h *handler) agentMayApply(ctx context.Context, p *policies.Content) error {
	if !p.Enabled || !p.WithAgent() || p.Automatic() {
		return nil
	}
	refuse := func(why string) error {
		return &auth.Problem{Status: http.StatusConflict, Code: auth.CodeNoApprovals, Detail: "applyWith: somebody has to approve what an agent applies, and " + why}
	}
	if !h.canApprove() {
		return refuse("nobody can sign in to this server")
	}
	approvers, err := h.SignIn.Approvers(ctx)
	if err != nil {
		return err
	}
	include := p.Scope.Include
	if include == nil {
		include = []policies.Selector{{}}
	}
	for _, s := range include {
		if approvers.Reaches(s.Clusters, s.Namespaces).Nowhere() {
			return refuse("nobody who has signed in before has the role approver where the policy applies")
		}
	}
	return nil
}

// agentBlocks returns what keeps the agent of the cluster at place from applying a change to w.
func (h *handler) agentBlocks(ctx context.Context, place *clusters.Place, w policies.Workload, matching []policies.Policy, override *policies.Override, terms *policies.Approval) ([]policies.Block, error) {
	blocks := fleet.AgentBlocks(place, w)
	block := func(code, message string) { blocks = append(blocks, policies.Block{Code: code, Message: message}) }
	if h.canApprove() && !terms.Automatic {
		approvers, err := h.SignIn.Approvers(ctx)
		if err != nil {
			return nil, err
		}
		if !approvers.Includes(w.Cluster, w.Namespace) {
			block(policies.BlockNoApprover, "Somebody has to approve what the agent applies, and nobody who has signed in before has the role approver for the workload")
		}
	}
	if h.Fleet != nil && !terms.AllowSelf && !terms.Automatic {
		unknown, err := h.Fleet.RequesterUnknown(ctx, w, matching, override)
		if err != nil {
			return nil, err
		}
		if unknown != nil {
			blocks = append(blocks, *unknown)
		}
	}
	if place == nil {
		return blocks, nil
	}
	brakes, err := incluster.Brakes(ctx, h.Database, w.Cluster)
	if err != nil {
		return nil, err
	}
	applied, err := fleet.AppliedIn(ctx, h.Database, []clusters.Place{*place})
	if err != nil {
		return nil, err
	}
	reported := applied[w.Cluster][w.Namespace]
	if reported == nil {
		reported = &autoscalingv1alpha1.AppliedResources{}
	}
	brake := incluster.For(brakes, w.Namespace)
	because := ""
	if brake != nil && brake.Reason != "" {
		because = ": " + brake.Reason
	}
	switch {
	case reported.Stopped || brake != nil && brake.Level == incluster.Stop:
		block(policies.BlockChangesStopped, "All changes of the agent in the namespace are stopped"+because)
	case reported.Paused || brake != nil:
		block(policies.BlockChangesPaused, "All changes of the agent in the namespace are paused"+because)
	}
	return blocks, nil
}

func inUTC(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	return new(t.UTC())
}

func appliedOf(a *autoscalingv1alpha1.ChangeApplied) *ChangeApplied {
	out := &ChangeApplied{
		Phase: optional(string(a.Phase)), Reason: optional(a.Reason), Message: optional(a.Message), Since: timeOf(a.Since), Over: a.Over, Automatic: optional(a.Automatic),
	}
	if g := a.InGit; g != nil {
		out.InGit = &AppliedInGit{State: string(g.State), Message: optional(g.Message), Change: optional(g.Change), TryAt: timeOf(g.TryAt)}
	}
	return out
}

func noticesOf(list []autoscalingv1alpha1.AppliedNotice) []AppliedNotice {
	out := make([]AppliedNotice, 0, len(list))
	for _, n := range list {
		notice := AppliedNotice{Reason: n.Reason, Message: n.Message, Pods: filled(n.Pods)}
		if n.Count > 0 {
			notice.Count = &n.Count
		}
		out = append(out, notice)
	}
	return out
}

// addApplied adds to changes that agents apply how many pods have the values, and who wants to
// have them undone.
func (h *handler) addApplied(ctx context.Context, changes []*Change) error {
	var ids, names []string
	for _, c := range changes {
		if c.ApplyWith == ApplyWithAgent {
			ids = append(ids, c.ID)
			if c.Applied != nil {
				names = append(names, c.Workload.Cluster)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	undos, err := incluster.Undos(ctx, h.Database, ids)
	if err != nil {
		return err
	}
	applied, err := h.applied(ctx, func(cluster string) bool { return slices.Contains(names, cluster) })
	if err != nil {
		return err
	}
	for _, c := range changes {
		if c.Applied != nil {
			if entry := applied.Change(c.Workload.Cluster, c.Workload.Namespace, c.Workload.Kind, c.Workload.Name, c.ID); entry != nil {
				addCounts(c.Applied, entry)
			}
		}
		if u := undos[c.ID]; u != nil {
			if c.Applied == nil {
				c.Applied = &ChangeApplied{}
			}
			c.Applied.Undo = &ChangeUndo{
				RequestedAt: u.At.UTC(), RequestedBy: u.By, OnlyMore: u.OnlyMore, Message: u.Message, SentAt: inUTC(u.SentAt), Error: optional(u.Error),
			}
		}
	}
	return nil
}

func addCounts(a *ChangeApplied, entry *autoscalingv1alpha1.AppliedWorkload) {
	switch entry.Phase {
	case autoscalingv1alpha1.AppliedChecking, autoscalingv1alpha1.AppliedFailed:
		// The agent hasn't counted in these phases, and nobody knows how old the numbers are.
	default:
		a.Wanted, a.Live = &entry.Wanted, &entry.Live
	}
	if len(entry.Notices) > 0 {
		a.Notices = new(noticesOf(entry.Notices))
	}
	if a.Phase != nil && *a.Phase == string(entry.Phase) {
		a.Message = optional(entry.Message) // The status only gets another one with another phase or reason.
	}
}

// applied returns what the agents of some clusters say.
func (h *handler) applied(ctx context.Context, of func(cluster string) bool) (fleet.Applied, error) {
	if h.Agents == nil {
		return nil, nil
	}
	places, err := h.Agents.Places(ctx)
	if err != nil {
		return nil, err
	}
	return fleet.AppliedIn(ctx, h.Database, slices.DeleteFunc(places, func(p clusters.Place) bool { return !of(p.Name) }))
}

func (h *handler) UndoChange(ctx context.Context, r UndoChangeRequestObject) (UndoChangeResponseObject, error) {
	if h.Database == nil {
		return nil, needsDatabase("Changes that an agent applies")
	}
	message, err := reasonOf("message", r.Body.Message)
	if err != nil {
		return nil, err
	}
	c, err := h.oneChange(ctx, r.Change)
	problem := (*auth.Problem)(nil)
	var uid string
	if errors.As(err, &problem) && problem.Status == http.StatusNotFound {
		c, uid, err = h.unknownChange(ctx, r.Change)
	}
	if err != nil {
		return nil, err
	}
	w := c.Workload
	if !permitted(ctx).Includes(w.Cluster, w.Namespace) {
		return nil, forbidden("This needs the role operator or approver for the workload")
	}
	if why := notUndoable(c); why != "" {
		return nil, &auth.Problem{Status: http.StatusConflict, Code: auth.CodeNotApplied, Detail: why}
	}
	former, err := incluster.Undos(ctx, h.Database, []string{c.ID})
	if err != nil {
		return nil, err
	}
	if u := former[c.ID]; u == nil || u.OnlyMore || u.SentAt != nil && u.Error != "" {
		by := actor.From(ctx)
		err = h.Database.InTx(ctx, func(tx pgx.Tx) error {
			return incluster.OrderUndo(ctx, tx, incluster.Undo{
				Change: c.ID, Workload: w, UID: uid, By: by, Message: cmp.Or(message, by.Name+" undid the change."),
			})
		})
		if errors.Is(err, incluster.ErrNoApproval) {
			return nil, &auth.Problem{Status: http.StatusConflict, Code: auth.CodeNotApplied, Detail: "This server doesn't know which workload the change was for"}
		}
		if err != nil {
			return nil, err
		}
	}
	out := h.changeOf(*c)
	if err := h.addApprovals(ctx, []*Change{&out}); err != nil {
		return nil, err
	}
	return UndoChange200JSONResponse(out), nil
}

func (h *handler) OpenPullRequest(ctx context.Context, r OpenPullRequestRequestObject) (OpenPullRequestResponseObject, error) {
	if h.Database == nil {
		return nil, needsDatabase("Changes that an agent applies")
	}
	c, err := h.oneChange(ctx, r.Change)
	if err != nil {
		return nil, err
	}
	if w := c.Workload; !permitted(ctx).Includes(w.Cluster, w.Namespace) {
		return nil, forbidden("This needs the role operator for the workload")
	}
	refuse := func(why string) error {
		return &auth.Problem{Status: http.StatusConflict, Code: auth.CodePullRequestRefused, Detail: why}
	}
	switch {
	case c.Record.Applied == nil:
		return nil, refuse("The agent hasn't applied this change")
	case h.Fleet == nil:
		return nil, refuse("This server doesn't analyze workloads, so it can't write to Git")
	}
	id, err := h.Fleet.WriteLive(ctx, c.ID)
	var not *fleet.NotLiveError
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
	if c, err = h.oneChange(ctx, id); err != nil {
		return nil, err
	}
	out := h.changeOf(*c)
	if err := h.addApprovals(ctx, []*Change{&out}); err != nil {
		return nil, err
	}
	return OpenPullRequest200JSONResponse(out), nil
}

// notUndoable returns why there is nothing to undo, or "".
func notUndoable(c *history.Change) string {
	a := c.Record.Applied
	switch {
	case a == nil:
		return "This is a pull request. Revert it in Git"
	case c.Withdrawn != nil || c.Held:
		return "Nothing was applied"
	case a.Reason == engine.AppliedRefused:
		return "The agent refused the change, so nothing was applied"
	case a.Phase == autoscalingv1alpha1.AppliedSuperseded || a.Over:
		return "The change is over, because the workload has other values by now"
	}
	return ""
}

// unknownChange returns a change that only the agent of a cluster has, with the UID of its
// workload. The database can have been restored from a backup.
func (h *handler) unknownChange(ctx context.Context, id string) (*history.Change, string, error) {
	scope := readable(ctx)
	applied, err := h.applied(ctx, scope.Some)
	if err != nil {
		return nil, "", err
	}
	for cluster, namespaces := range applied {
		for namespace, a := range namespaces {
			if !scope.Includes(cluster, namespace) {
				continue
			}
			for key, entry := range a.Workloads {
				if entry.Change == id && id != "" {
					return new(changeFrom(workloadAt(cluster, namespace, key), &entry)), entry.UID, nil
				}
			}
		}
	}
	return nil, "", notFound("There is no such change")
}

func workloadAt(cluster, namespace, key string) history.Workload {
	kind, name, _ := strings.Cut(key, "/")
	return history.Workload{Cluster: cluster, Namespace: namespace, Group: "apps", Kind: kind, Name: name}
}

// changeFrom makes a change of what an agent says about it.
func changeFrom(w history.Workload, entry *autoscalingv1alpha1.AppliedWorkload) history.Change {
	record := autoscalingv1alpha1.ChangeRecord{ID: entry.Change, CreatedAt: entry.Since, Applied: &autoscalingv1alpha1.ChangeApplied{}}
	if entry.StartedAt != nil {
		record.CreatedAt = *entry.StartedAt
	}
	for _, name := range slices.Sorted(maps.Keys(entry.Containers)) {
		c := entry.Containers[name]
		record.Before = append(record.Before, NamedResources{Name: name, ResourceRequirements: requirements(c.From)})
		record.Written = append(record.Written, NamedResources{Name: name, ResourceRequirements: requirements(c.To)})
	}
	s := autoscalingv1alpha1.TailoringStatus{Changes: []autoscalingv1alpha1.ChangeRecord{record}}
	engine.RecordApplied(&s, entry, false)
	return history.Change{ID: entry.Change, Workload: w, Record: s.Changes[0]}
}

func requirements(v autoscalingv1alpha1.AppliedValues) (r autoscalingv1alpha1.ResourceRequirements) {
	if v.CPURequest != nil || v.MemoryRequest != nil {
		r.Requests = &autoscalingv1alpha1.ResourceValues{CPU: v.CPURequest, Memory: v.MemoryRequest}
	}
	if v.CPULimit != nil || v.MemoryLimit != nil {
		r.Limits = &autoscalingv1alpha1.ResourceValues{CPU: v.CPULimit, Memory: v.MemoryLimit}
	}
	return r
}

func (h *handler) GetApplying(ctx context.Context, r GetApplyingRequestObject) (GetApplyingResponseObject, error) {
	a, err := h.applying(ctx, r.Cluster)
	if err != nil {
		return nil, err
	}
	return GetApplying200JSONResponse(*a), nil
}

func (h *handler) SetBrake(ctx context.Context, r SetBrakeRequestObject) (SetBrakeResponseObject, error) {
	if !r.Body.Level.Valid() {
		return nil, invalid("level: use pause or stop")
	}
	reason, err := reasonOf("reason", r.Body.Reason)
	if err != nil {
		return nil, err
	}
	a, err := h.brake(ctx, r.Cluster, r.Params.Namespace, "operator or approver", func(namespace string) error {
		return incluster.Set(ctx, h.Database, incluster.Brake{
			Cluster: r.Cluster, Namespace: namespace, Level: incluster.Level(r.Body.Level), Reason: reason, By: actor.From(ctx),
		})
	})
	if err != nil {
		return nil, err
	}
	return SetBrake200JSONResponse(*a), nil
}

func (h *handler) EndBrake(ctx context.Context, r EndBrakeRequestObject) (EndBrakeResponseObject, error) {
	var byAgent []string
	a, err := h.brake(ctx, r.Cluster, r.Params.Namespace, "admin", func(namespace string) error {
		list, err := incluster.PausedByAgent(ctx, h.Database, r.Cluster)
		if err != nil {
			return err
		}
		ended, err := incluster.End(ctx, h.Database, r.Cluster, namespace, r.Params.ID, actor.From(ctx))
		if ended && r.Params.ID != incluster.ByAgent {
			byAgent = slices.DeleteFunc(list, func(n string) bool { return namespace != "" && n != namespace })
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	byAgent = slices.DeleteFunc(byAgent, func(n string) bool { // The agent goes on with its pause there.
		return slices.ContainsFunc(a.Brakes, func(b Brake) bool { return b.Namespace == nil || *b.Namespace == n })
	})
	if len(byAgent) > 0 {
		a.AgentPausesEnded = &byAgent
	}
	return EndBrake200JSONResponse(*a), nil
}

// brake does what somebody with the role wants for the namespace, or for all of them.
func (h *handler) brake(ctx context.Context, cluster string, namespace *string, role string, do func(namespace string) error) (*Applying, error) {
	if h.Agents == nil || h.Database == nil {
		return nil, needsAgents
	}
	if namespace != nil && len(validation.IsDNS1123Label(*namespace)) > 0 {
		return nil, invalid("namespace: this isn't the name of a namespace")
	}
	if _, err := scopeOf(ctx, &[]string{cluster}, nil); err != nil {
		return nil, err
	}
	in := value(namespace, "")
	if !permitted(ctx).Includes(cluster, in) {
		where := "the namespace"
		if in == "" {
			where = "the whole cluster"
		}
		return nil, forbidden("This needs the role " + role + " for " + where)
	}
	err := do(in)
	var differs *incluster.DiffersError
	var elsewhere *incluster.ElsewhereError
	switch {
	case errors.As(err, &differs):
		return nil, &auth.Problem{Status: http.StatusConflict, Code: auth.CodeBrakeDiffers, Brake: brakeOf(&differs.Now),
			Detail: "This isn't the pause or stop that was meant, so it goes on: " + differs.Error()}
	case errors.As(err, &elsewhere) && elsewhere.Namespace == "":
		return nil, invalid("id: this pause or stop is for the whole cluster, so leave out namespace")
	case errors.As(err, &elsewhere) && in == "":
		return nil, invalid("id: " + elsewhere.Error() + ", so set namespace")
	case errors.As(err, &elsewhere):
		return nil, invalid("id: this pause or stop is for another namespace")
	case errors.Is(err, incluster.ErrStopped):
		return nil, &auth.Problem{Status: http.StatusConflict, Code: auth.CodeChangesStopped, Detail: "The changes are stopped, which is more than a pause. Only an admin can end that"}
	case errors.Is(err, incluster.ErrNoCluster):
		return nil, notFound("There is no agent for a cluster with this name")
	case err != nil:
		return nil, err
	}
	return h.applying(ctx, cluster)
}

func brakeOf(b *incluster.Brake) Brake {
	return Brake{
		ID: b.ID, Namespace: optional(b.Namespace), Level: BrakeLevel(b.Level), Reason: optional(b.Reason), By: b.By, At: b.At.UTC(), SentAt: inUTC(b.SentAt), Error: optional(b.Error),
	}
}

var needsAgents = &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeAgentsRequired,
	Detail: "Only agents apply changes, and they can't connect to this server"}

// applying returns what the caller can see of the changes in a cluster.
func (h *handler) applying(ctx context.Context, cluster string) (*Applying, error) {
	if h.Agents == nil || h.Database == nil {
		return nil, needsAgents
	}
	scope, err := scopeOf(ctx, &[]string{cluster}, nil)
	if err != nil {
		return nil, err
	}
	places, err := h.Agents.Places(ctx)
	if err != nil {
		return nil, err
	}
	place := fleet.PlaceNamed(places, cluster)
	if place == nil {
		return nil, notFound("There is no agent for a cluster with this name")
	}
	out := &Applying{Cluster: cluster, CanApply: place.CanApply, Brakes: []Brake{}, Namespaces: []ApplyingNamespace{}}
	brakes, err := incluster.Brakes(ctx, h.Database, cluster)
	if err != nil {
		return nil, err
	}
	for i := range brakes {
		if b := &brakes[i]; b.Level != incluster.None && (b.Namespace == "" || scope.Includes(cluster, b.Namespace)) {
			out.Brakes = append(out.Brakes, brakeOf(b))
		}
	}
	applied, err := fleet.AppliedIn(ctx, h.Database, []clusters.Place{*place})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, name := range slices.Sorted(maps.Keys(applied[cluster])) {
		if !scope.Includes(cluster, name) {
			continue
		}
		a := applied[cluster][name]
		n := ApplyingNamespace{
			Name: name, Stopped: a.Stopped, StoppedInCluster: a.Stopped && a.StoppedBy == "", Paused: a.Paused, PausedByAgent: a.Paused && a.AgentPaused,
			Notices: noticesOf(a.Notices), Changes: []AppliedChange{},
		}
		for _, key := range slices.Sorted(maps.Keys(a.Workloads)) {
			entry := a.Workloads[key]
			ids = append(ids, entry.Change)
			c := AppliedChange{ID: entry.Change, Workload: identityOf(workloadAt(cluster, name, key)), Phase: string(entry.Phase), Active: entry.Active}
			if entry.Active {
				values := map[string]autoscalingv1alpha1.ResourceRequirements{}
				for container, v := range entry.Containers {
					if v.NewPods != nil {
						values[container] = requirements(*v.NewPods)
					}
				}
				c.NewPods = &values
			}
			n.Changes = append(n.Changes, c)
		}
		out.Namespaces = append(out.Namespaces, n)
	}
	known, err := h.history.Known(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out.Namespaces {
		for j := range out.Namespaces[i].Changes {
			c := &out.Namespaces[i].Changes[j]
			c.Known = known[c.ID]
		}
	}
	return out, nil
}
