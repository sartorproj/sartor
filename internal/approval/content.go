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

// Package approval keeps what somebody has to approve before Sartor applies it.
//
// An approval is for one change with exactly the content that was shown, and it is used once.
// Whether it still counts is checked in the transaction that uses it. Everything here that changes
// a request needs the lock of the job of the change first, which history.LockJob and jobs.Lease
// take, so that nobody waits for each other.
package approval

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
)

// How the values get to the workload, which is a part of what is approved.
const (
	// WithPullRequest means that Sartor writes them to Git and opens or updates a pull request.
	WithPullRequest = string(policies.ApplyWithPullRequest)
	// WithAgent means that the agent of the cluster gives them to the pods.
	WithAgent = string(policies.ApplyWithAgent)
)

// Content is what somebody approves.
type Content struct {
	Place
	Values
	// FileChanges is every value that changes in Git, also those that follow from Values.
	FileChanges []writeback.FileEdit `json:"fileChanges"`
	// Written are those of Updates that are written. The others are as high in Git already. It is
	// nil when that isn't known.
	Written []writer.ResourceUpdate `json:"written,omitzero"`
	// Rules are what was in force when the values were calculated.
	Rules policies.Rules `json:"rules"`
	// Edits are those of policies and of the override that can be the cause.
	Edits []policies.Edit `json:"edits,omitempty"`
	// RequesterUnknown is that of the request, so that nobody approves without having seen it.
	RequesterUnknown bool  `json:"requesterUnknown,omitempty"`
	Texts            Texts `json:"texts"`
	// Drain is set when it is about a node, and then only Place.Workload.Cluster and
	// RequesterUnknown count besides it.
	Drain *Drain `json:"drain,omitempty"`
}

// Place is where the values go, and how.
type Place struct {
	ApplyWith string           `json:"applyWith"`
	Workload  history.Workload `json:"workload"`

	Provider       string                                   `json:"provider"`
	Repository     string                                   `json:"repository"`
	BaseBranch     string                                   `json:"baseBranch"`
	Branch         string                                   `json:"branch"`
	Path           string                                   `json:"path"`
	Type           autoscalingv1alpha1.WriteBackType        `json:"type"`
	HelmValuePath  string                                   `json:"helmValuePath,omitempty"`
	ContainerPaths map[string]string                        `json:"containerPaths,omitempty"`
	Flux           *autoscalingv1alpha1.FluxWriteBack       `json:"flux,omitempty"`
	AutoscalerFile *autoscalingv1alpha1.AutoscalerWriteBack `json:"autoscalerFile,omitempty"`
	// PullRequest is the open one that gets the values, or nil for a new one.
	PullRequest *PullRequest `json:"pullRequest,omitempty"`
	// Live is what the containers had that get other values.
	Live map[string]autoscalingv1alpha1.ResourceRequirements `json:"live"`
	// Object is the workload in the cluster, for WithAgent.
	Object *Object `json:"object,omitempty"`
}

// Object tells a workload from a later one with the same name or another pod template.
type Object struct {
	UID string `json:"uid"`
	// Template is what the pod template says for the containers that get other values.
	Template map[string]autoscalingv1alpha1.ResourceRequirements `json:"template"`
}

// PullRequest is one that is open.
type PullRequest struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

// Values are what is written.
type Values struct {
	Updates          []writer.ResourceUpdate                `json:"updates"`
	VPABounds        map[string]map[string]writer.VPABounds `json:"vpaBounds,omitempty"`
	Autoscaler       *writeback.AutoscalerEdit              `json:"autoscaler,omitempty"`
	AlignedResources []string                               `json:"alignedResources,omitempty"`
	// OnlyRaises is true for a fix of an alert: a value that is as high in Git already stays.
	OnlyRaises bool `json:"onlyRaises,omitempty"`
}

// Texts describe the values in Git. They aren't a part of the digest.
type Texts struct {
	Title         string `json:"title"`
	Body          string `json:"body"`
	CommitMessage string `json:"commitMessage"`
	// Why and Notes are those of a writeback.Raise.
	Why   string              `json:"why,omitempty"`
	Notes map[string][]string `json:"notes,omitempty"`
}

// ContentOf returns what req writes to w. Without intoOpen, its open pull request is closed first.
func ContentOf(w history.Workload, req *writeback.Request, rules policies.Rules, intoOpen bool) (Content, error) {
	c := Content{
		Place: Place{
			ApplyWith: WithPullRequest, Workload: w, Provider: req.Provider, Repository: req.Repository, BaseBranch: req.BaseBranch,
			Branch: req.Branch, Path: req.Path, Type: req.Type, HelmValuePath: req.HelmValuePath, ContainerPaths: req.ContainerPaths,
			Flux: req.Flux, AutoscalerFile: req.AutoscalerFile, Live: map[string]autoscalingv1alpha1.ResourceRequirements{},
		},
		Values: Values{
			Updates: req.Updates, VPABounds: req.VPABounds, Autoscaler: req.Autoscaler, AlignedResources: slices.Sorted(slices.Values(req.AlignedResources)),
		},
		Rules: rules, Texts: Texts{Title: req.Title, Body: req.Body, CommitMessage: req.CommitMessage},
	}
	if a := req.Agent; a != nil {
		c.ApplyWith, c.Object = WithAgent, &Object{UID: a.UID, Template: map[string]autoscalingv1alpha1.ResourceRequirements{}}
		for _, u := range req.Updates {
			c.Object.Template[u.ContainerName] = a.Template[u.ContainerName]
		}
	}
	if req.HasFix() && intoOpen {
		c.VPABounds, c.AlignedResources = nil, nil // They aren't written there.
	}
	if r := req.Raise; r != nil {
		c.OnlyRaises, c.Texts.Why, c.Texts.Notes = true, r.Why, r.Notes
	}
	for _, u := range req.Updates {
		c.Live[u.ContainerName] = req.Live[u.ContainerName]
	}
	if o := req.Change; o != nil && o.State == provider.StateOpen && intoOpen {
		c.PullRequest = &PullRequest{Number: o.PRNumber, URL: o.PRUrl}
	}
	// As it is once it was in the database.
	encoded, err := json.Marshal(c)
	if err != nil {
		return c, err
	}
	var out Content
	return out, json.Unmarshal(encoded, &out)
}

// Writes returns the values that are written for containers.
func (c Content) Writes() []writer.ResourceUpdate {
	if c.Written != nil {
		return c.Written
	}
	return c.Updates
}

// Preview adds what is known about the write of c.
func (c *Content) Preview(p writeback.Previewed) {
	c.FileChanges, c.Written, c.Texts.Body = p.Edits, append([]writer.ResourceUpdate{}, p.Updates...), p.Body
}

// Bounds are those of a container in the policy of a VerticalPodAutoscaler.
type Bounds struct {
	Name       string                              `json:"name"`
	Container  string                              `json:"container"`
	MinAllowed *autoscalingv1alpha1.ResourceValues `json:"minAllowed,omitempty"`
	MaxAllowed *autoscalingv1alpha1.ResourceValues `json:"maxAllowed,omitempty"`
}

// Bounds returns those that are written to VerticalPodAutoscalers, by name and container.
func (c Content) Bounds() (all []Bounds) {
	values := func(v *writer.ResourceValues) *autoscalingv1alpha1.ResourceValues {
		if v == nil {
			return nil
		}
		return &autoscalingv1alpha1.ResourceValues{CPU: v.CPU, Memory: v.Memory}
	}
	for _, name := range slices.Sorted(maps.Keys(c.VPABounds)) {
		for _, container := range slices.Sorted(maps.Keys(c.VPABounds[name])) {
			b := c.VPABounds[name][container]
			all = append(all, Bounds{Name: name, Container: container, MinAllowed: values(b.MinAllowed), MaxAllowed: values(b.MaxAllowed)})
		}
	}
	return all
}

// Target is a cpu or memory target of a HorizontalPodAutoscaler or ScaledObject that is replaced.
type Target struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Resource  string `json:"resource"`
	Container string `json:"container,omitempty"`
	// From are the values that are replaced where they are found.
	From []autoscalingv1alpha1.TargetValue `json:"from"`
	To   autoscalingv1alpha1.TargetValue   `json:"to"`
}

// Targets returns the scaling targets that are written.
func (c Content) Targets() (all []Target) {
	if c.Autoscaler == nil {
		return nil
	}
	value := func(t writer.ScalingTarget) (v autoscalingv1alpha1.TargetValue) {
		if v.AverageValue = t.Value; t.Value == nil {
			v.AverageUtilization = &t.Utilization
		}
		return v
	}
	for _, e := range c.Autoscaler.Edits {
		t := Target{
			Kind: string(c.Autoscaler.Kind), Name: c.Autoscaler.Name, Resource: e.To.Resource, Container: e.To.Container,
			From: []autoscalingv1alpha1.TargetValue{}, To: value(e.To),
		}
		for _, from := range e.From {
			t.From = append(t.From, value(from))
		}
		all = append(all, t)
	}
	return all
}

// OtherNamespaces returns where something else than the workload changes too, which its namespace
// doesn't cover. An empty one stands for the whole cluster, because nobody can tell where it is.
func (c Content) OtherNamespaces() (all []string) {
	for _, e := range c.FileChanges {
		if o := e.OtherObject; o != nil && o.Namespace != c.Workload.Namespace && !slices.Contains(all, o.Namespace) {
			all = append(all, o.Namespace)
		}
	}
	return all
}

// Digest stands for everything in c but the texts.
func (c Content) Digest() (string, error) {
	c.Texts = Texts{}
	encoded, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Fill puts the values of c into req, in place of its own. Nothing else is written then.
func (c Content) Fill(req writeback.Request) writeback.Request {
	req.Approved = append([]writeback.FileEdit{}, c.FileChanges...)
	req.Updates, req.VPABounds, req.Autoscaler, req.AlignedResources = c.Updates, c.VPABounds, c.Autoscaler, c.AlignedResources
	req.Title, req.Body, req.CommitMessage = c.Texts.Title, c.Texts.Body, c.Texts.CommitMessage
	req.Raise = nil
	if c.OnlyRaises {
		req.Raise = &writeback.Raise{Why: c.Texts.Why, Notes: c.Texts.Notes}
	}
	// Values that nobody has approved aren't corrected on the way.
	req.NoShrink = nil
	req.Current, req.Live = map[string]*writer.ResourceValues{}, maps.Clone(req.Live)
	if req.Live == nil {
		req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{}
	}
	for name, live := range c.Live {
		req.Live[name] = live
		current := &writer.ResourceValues{}
		if r := live.Requests; r != nil {
			current.CPU, current.Memory = r.CPU, r.Memory
		}
		req.Current[name] = current
	}
	return req
}

// SamePlace tells whether both write to the same place in the same way, for a workload that has
// the same values now.
func (c Content) SamePlace(o Content) bool { return equal(c.Place, o.Place, 0) }

// Moved says why c and o aren't for the same place, or "" when they are.
func (c Content) Moved(o Content) string {
	switch {
	case c.SamePlace(o):
		return ""
	case !equal(c.PullRequest, o.PullRequest, 0):
		return "The pull request of the workload changed"
	case c.ApplyWith != o.ApplyWith:
		return "The values get to the workload in another way now"
	case !equal(c.Live, o.Live, 0) || c.Object != nil && o.Object != nil && !equal(c.Object.Template, o.Object.Template, 0):
		return "The workload has other values now"
	case c.Object != nil:
		return "The workload was deleted and created again"
	}
	return "The place of the values in Git changed"
}

// Close tells whether the values differ by less than this percentage, or not at all.
func (c Content) Close(o Content, percent int32) bool {
	return equal(c.Values, o.Values, float64(percent))
}

func equal(a, b any, percent float64) bool {
	var trees [2]any
	for i, v := range []any{a, b} {
		encoded, err := json.Marshal(v)
		if err != nil || json.Unmarshal(encoded, &trees[i]) != nil {
			return false
		}
	}
	return near("", trees[0], trees[1], percent)
}

// near compares numbers and quantities by how much they differ, and everything else exactly.
func near(field string, a, b any, percent float64) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for key, v := range x {
			w, ok := y[key]
			if !ok || !near(key, v, w, percent) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, func(v, w any) bool { return near(field, v, w, percent) })
	case float64:
		y, ok := b.(float64)
		return ok && within(x, y, percent)
	case string:
		y, ok := b.(string)
		switch {
		case !ok:
			return false
		case x == y:
			return true
		case field == "ContainerName" || field == "Name" || field == "Container" || field == "name" || field == "container":
			return false // A name can look like a number.
		}
		p, errP := resource.ParseQuantity(x)
		q, errQ := resource.ParseQuantity(y)
		return cmp.Or(errP, errQ) == nil && within(p.AsApproximateFloat64(), q.AsApproximateFloat64(), percent)
	}
	return a == b
}

func within(a, b, percent float64) bool {
	return a == b || a != 0 && 100*math.Abs(b-a)/math.Abs(a)+1e-9 < percent
}

// Unusable is why an approval or a request for one doesn't count any more.
type Unusable struct {
	State   State
	Message string
}

func (u *Unusable) Error() string { return u.Message }

var (
	// ErrDiffers means that the digest is of something else, or that the policies changed.
	ErrDiffers = errors.New("the change isn't what was shown any more")
	// ErrDecided means that somebody else was faster.
	ErrDecided = errors.New("somebody has already decided about this change")
	// ErrEnded means that the change doesn't wait for a decision.
	ErrEnded = errors.New("the change doesn't wait for a decision any more")
	// ErrForbidden means that the person can't decide there.
	ErrForbidden = errors.New("this needs the role approver for the workload")
	// ErrForbiddenBeside means that the change also changes something else, where the person can't
	// approve changes.
	ErrForbiddenBeside = errors.New("this needs the role approver for everything that changes")
	// ErrOwn means that somebody asked for the change who can't approve it therefore.
	ErrOwn = errors.New("whoever asked for a change can't approve it")
	// ErrRequesterUnknown means that nobody can tell whether the person asked for the change.
	ErrRequesterUnknown = errors.New("nobody knows who asked for the change")
)

// Drain is what somebody approves for a node. It is never for a workload, so the approver needs
// the role for the whole cluster.
type Drain struct {
	ID   string `json:"id"`
	Node string `json:"node"`
	// PlanDigest stands for Plan, and is what the agent compares.
	PlanDigest     string        `json:"planDigest"`
	ReadyTimeout   time.Duration `json:"readyTimeout"`
	RemovalTimeout time.Duration `json:"removalTimeout"`
}

// drainValidFor is how long an approved drain can begin. Its plan is checked again until then.
const drainValidFor = time.Hour

// AskDrain makes a request for d, whose former one has to be over.
func AskDrain(ctx context.Context, tx pgx.Tx, cluster string, d Drain, plan *consolidation.DrainPlan, by Requesters, allowSelf bool) (*Request, error) {
	d.PlanDigest = plan.Digest()
	content := Content{Place: Place{ApplyWith: WithAgent, Workload: history.Workload{Cluster: cluster}}, Drain: &d, RequesterUnknown: by.Unknown}
	digest, err := content.Digest()
	if err != nil {
		return nil, err
	}
	if by.Actors == nil {
		by.Actors = []actor.Actor{}
	}
	r := &Request{}
	err = tx.QueryRow(ctx, `INSERT INTO approvals (change_id, cluster_id, digest, content, requesters, requester_unknown, allow_self, valid_for, expires_at)
		SELECT $1, id, $2, $3, $4, $5, $6, $7, now() + $8::interval FROM clusters WHERE name = $9 RETURNING `+columns,
		d.ID, digest, content, by.Actors, by.Unknown, allowSelf, drainValidFor, pendingTime, cluster).Scan(r.fields()...)
	if err != nil {
		return nil, fmt.Errorf("asking for an approval: %w", err)
	}
	details := r.drainDetails()
	details["expiresAt"], details["evicts"] = r.ExpiresAt.UTC(), len(plan.Evict)
	return r, r.recordDrain(ctx, tx, audit.ApprovalRequested, details)
}

func (r *Request) drainDetails() map[string]any {
	return map[string]any{
		detailDigest: r.Digest, "applyWith": r.Content.ApplyWith, "requesters": r.Actors, "requesterUnknown": r.Unknown, "allowSelf": r.AllowSelf,
		"node": r.Content.Drain.Node,
	}
}

func (r *Request) recordDrain(ctx context.Context, tx pgx.Tx, action audit.Action, details map[string]any) error {
	d := r.Content.Drain
	return audit.Record(ctx, tx, audit.Event{Action: action, Object: d.Object(r.Content.Workload.Cluster), OperationID: d.ID, Details: details})
}

// Object is the node, for events.
func (d *Drain) Object(cluster string) audit.Object {
	return audit.Object{Type: audit.TypeNode, ID: d.ID, Cluster: cluster, Kind: "Node", Name: d.Node}
}

// DecideDrain keeps a decision about the drain with the id d.Change, or says why it doesn't count.
// The caller holds a lock on the drain and has found that it still waits.
func DecideDrain(ctx context.Context, tx pgx.Tx, people People, d Decision) error {
	r, err := Last(ctx, tx, d.Change)
	if err != nil {
		return err
	}
	if r == nil || r.Content.Drain == nil {
		return ErrEnded
	}
	may, err := people.May(ctx, tx, d.Person, access.Approve, r.Content.Workload.Cluster, "")
	if err != nil {
		return err
	}
	var over bool
	if err := tx.QueryRow(ctx, "SELECT $1 <= now()", r.ExpiresAt).Scan(&over); err != nil {
		return err
	}
	switch {
	case !may:
		return ErrForbidden
	case r.State == Approved || r.State == Used || r.State == Rejected:
		return ErrDecided
	case r.State != Pending || over:
		return ErrEnded
	case r.Digest != d.Digest:
		return ErrDiffers
	case d.Approve && !r.AllowSelf && r.Include(d.Person):
		return ErrOwn
	case d.Approve && r.TooUnknown():
		return ErrRequesterUnknown
	}
	by := actor.From(ctx)
	details := r.drainDetails()
	if d.Comment != "" {
		details["comment"] = d.Comment
	}
	action := audit.ApprovalReject
	if d.Approve {
		action = audit.ApprovalApprove
		var until time.Time
		err = tx.QueryRow(ctx, `UPDATE approvals SET state = 'approved', decided_by = $2, decided_by_id = $3, decided_at = now(), comment = $4,
			expires_at = now() + valid_for WHERE id = $1 RETURNING expires_at`, r.ID, by, d.Person, d.Comment).Scan(&until)
		details["expiresAt"] = until.UTC()
	} else {
		_, err = tx.Exec(ctx, `UPDATE approvals SET state = 'rejected', decided_by = $2, decided_by_id = $3, decided_at = now(), ended_at = now(), comment = $4
			WHERE id = $1`, r.ID, by, d.Person, d.Comment)
	}
	if err != nil {
		return err
	}
	return r.recordDrain(ctx, tx, action, details)
}

// CheckDrain returns why r, which is open, doesn't count any more, as an *Unusable, or nil.
func (r *Request) CheckDrain(ctx context.Context, tx pgx.Tx, people People) error {
	if r.State == Approved {
		return r.Check(ctx, tx, people)
	}
	var over bool
	if err := tx.QueryRow(ctx, "SELECT $1 <= now()", r.ExpiresAt).Scan(&over); err != nil {
		return err
	}
	if over {
		return &Unusable{Expired, "Nobody decided about the node in time"}
	}
	return nil
}

// UseDrain marks the approved r as used. The agent can be asked once tx is committed.
func (r *Request) UseDrain(ctx context.Context, tx pgx.Tx) error {
	if r.State != Approved || r.Content.Drain == nil {
		return errors.New("nobody has approved the drain")
	}
	tag, err := tx.Exec(ctx, "UPDATE approvals SET state = 'used', ended_at = now() WHERE id = $1 AND state = 'approved'", r.ID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrDecided
	}
	r.State = Used
	return nil
}

// EndDrain ends r, which is open, without its use.
func (r *Request) EndDrain(ctx context.Context, tx pgx.Tx, why Unusable) error {
	_, err := tx.Exec(ctx, "UPDATE approvals SET state = $2, message = $3, ended_at = now() WHERE id = $1", r.ID, why.State, why.Message)
	if err != nil {
		return err
	}
	details := r.drainDetails()
	details["was"], details["state"], details["message"] = r.State, why.State, why.Message
	r.State, r.Message = why.State, why.Message
	return r.recordDrain(ctx, tx, audit.ApprovalEnded, details)
}
