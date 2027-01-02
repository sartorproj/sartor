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

package approval

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
)

// State is what became of a request.
type State string

// States of a request. Only the first two are open.
const (
	Pending  State = "pending"
	Approved State = "approved"
	Used     State = "used"
	Rejected State = "rejected"
	Expired  State = "expired"
	Ended    State = "ended"
)

// pendingTime is how long somebody can decide about a request.
const pendingTime = 7 * 24 * time.Hour

// MaxComment is how many characters a comment can have.
const MaxComment = 1000

// Requesters are those who can't approve a change on their own.
type Requesters struct {
	Actors []actor.Actor
	// Unknown is true when one of them used a key and nobody knows who that was.
	Unknown bool
}

// Request asks for an approval of a change, or is one.
type Request struct {
	ID       int64
	ChangeID string
	Digest   string
	Content  Content
	Requesters
	AllowSelf   bool
	ValidFor    time.Duration
	State       State
	RequestedAt time.Time
	// ExpiresAt is for the open states, and for one that is used until when the write can be tried again.
	ExpiresAt time.Time
	// DecidedBy, DecidedByID and DecidedAt are nil or empty before somebody decided.
	DecidedBy   *actor.Actor
	DecidedByID string
	DecidedAt   *time.Time
	Comment     string
	EndedAt     *time.Time
	Message     string
}

// Automatic tells whether Sartor itself has approved r, because a policy lets the agent apply changes
// automatically.
func (r *Request) Automatic() bool { return r.DecidedBy != nil && ByItself(*r.DecidedBy) }

// Open tells whether r is waiting for a decision or for its use.
func (r *Request) Open() bool { return r.State == Pending || r.State == Approved }

const columns = `id, change_id, digest, content, requesters, requester_unknown, allow_self, valid_for, state, requested_at, expires_at,
	decided_by, COALESCE(decided_by_id, ''), decided_at, comment, ended_at, message`

func (r *Request) fields() []any {
	return []any{
		&r.ID, &r.ChangeID, &r.Digest, &r.Content, &r.Actors, &r.Unknown, &r.AllowSelf, &r.ValidFor, &r.State, &r.RequestedAt, &r.ExpiresAt,
		&r.DecidedBy, &r.DecidedByID, &r.DecidedAt, &r.Comment, &r.EndedAt, &r.Message,
	}
}

// Last returns the last request for a change, or nil. Nobody can change it until tx ends.
func Last(ctx context.Context, tx pgx.Tx, change string) (*Request, error) {
	var r Request
	err := tx.QueryRow(ctx, "SELECT "+columns+" FROM approvals WHERE change_id = $1 ORDER BY id DESC LIMIT 1 FOR UPDATE", change).Scan(r.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

// Of returns the last request of each of these changes that ever had one.
func Of(ctx context.Context, db *database.DB, changes []string) (map[string]*Request, error) {
	found := map[string]*Request{}
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var r Request
		if err := rows.Scan(r.fields()...); err != nil {
			return err
		}
		found[r.ChangeID] = &r
		return nil
	}, "SELECT DISTINCT ON (change_id) "+columns+" FROM approvals WHERE change_id = ANY($1) ORDER BY change_id, id DESC", changes)
	return found, err
}

// Waiting returns the requests in scope that wait for a decision. They only have what tells who can
// approve them: of their content the workload and where else something changes.
func Waiting(ctx context.Context, db *database.DB, scope access.Scope) (waiting []*Request, err error) {
	var args []any
	where := scope.SQL("c.name", "w.namespace", func(arg any) string {
		args = append(args, arg)
		return fmt.Sprintf("$%d", len(args))
	})
	err = db.Query(ctx, func(rows pgx.Rows) error {
		r := Request{State: Pending}
		err := rows.Scan(&r.ChangeID, &r.Actors, &r.AllowSelf, &r.Content)
		waiting = append(waiting, &r)
		return err
	}, `SELECT a.change_id, a.requesters, a.allow_self, jsonb_build_object('workload', a.content->'workload', 'fileChanges', (
			SELECT jsonb_agg(DISTINCT jsonb_build_object('otherObject', jsonb_build_object('namespace', o->'namespace')))
			FROM jsonb_path_query(a.content, '$.fileChanges[*].otherObject') o))
		FROM approvals a JOIN workloads w ON w.id = a.workload_id JOIN clusters c ON c.id = w.cluster_id
		WHERE a.state = 'pending' AND a.expires_at > now() AND `+where, args...)
	return waiting, err
}

// ByItself tells whether a is Sartor itself, and not somebody who used it.
func ByItself(a actor.Actor) bool { return a.Kind == actor.System && a.Origin == "" }

// RequestersOf returns who asks for a change now: by, unless that is Sartor itself, and whoever
// made these edits. An API key counts for the person who created it.
func RequestersOf(ctx context.Context, tx pgx.Tx, by actor.Actor, edits []policies.Edit) (r Requesters, err error) {
	all := append(make([]actor.Actor, 0, 1+len(edits)), by)
	for _, e := range edits {
		all = append(all, e.By)
	}
	for _, a := range all {
		switch {
		case ByItself(a):
			continue // Sartor proposes it on its own.
		case a.Kind == actor.Person && a.ID != "":
			r.add(a)
			continue
		}
		r.add(a)
		creator, err := policies.PersonBehind(ctx, tx, a)
		if err != nil {
			return r, err
		}
		if creator != nil {
			r.add(*creator)
		} else {
			r.Unknown = true
		}
	}
	return r, nil
}

// AgentRequestersOf is RequestersOf for a change that an agent applies, which nobody can approve while
// Unknown is true. So an edit of somebody unknown counts for it only until somebody known edits the
// same policy or override again.
func AgentRequestersOf(ctx context.Context, tx pgx.Tx, by actor.Actor, edits []policies.Edit) (Requesters, error) {
	all, err := RequestersOf(ctx, tx, by, edits)
	if err != nil || !all.Unknown {
		return all, err
	}
	asking, err := RequestersOf(ctx, tx, by, nil)
	if err != nil {
		return all, err
	}
	unknown, err := unknownEdits(ctx, tx, edits)
	all.Unknown = asking.Unknown || len(unknown) > 0
	return all, err
}

// unknownEdits returns the last edit of each policy, and of the override, that somebody unknown edited
// and nobody known has edited since.
func unknownEdits(ctx context.Context, tx pgx.Tx, edits []policies.Edit) ([]policies.Edit, error) {
	known := map[string]time.Time{} // by policy
	var unknown []policies.Edit
	for _, e := range edits {
		r, err := RequestersOf(ctx, tx, e.By, nil)
		if err != nil {
			return nil, err
		}
		if r.Unknown {
			unknown = append(unknown, e)
		} else if !r.None() && e.At.After(known[e.Policy]) {
			known[e.Policy] = e.At
		}
	}
	slices.SortStableFunc(unknown, func(a, b policies.Edit) int {
		return cmp.Or(strings.Compare(a.Policy, b.Policy), b.At.Compare(a.At))
	})
	unknown = slices.CompactFunc(unknown, func(a, b policies.Edit) bool { return a.Policy == b.Policy })
	return slices.DeleteFunc(unknown, func(e policies.Edit) bool { return known[e.Policy].After(e.At) }), nil
}

// UnknownEdits returns the edits because of which an agent can't change w, as nobody knows who made
// them, at most one of each policy and of the override. matching and o are those of w; o can be nil.
func UnknownEdits(
	ctx context.Context, db *database.DB, w policies.Workload, matching []policies.Policy, o *policies.Override,
) (unknown []policies.Edit, err error) {
	err = db.InTx(ctx, func(tx pgx.Tx) error {
		edits, err := policies.EditsOf(ctx, tx, w, matching, o)
		if err != nil {
			return err
		}
		unknown, err = unknownEdits(ctx, tx, edits)
		return err
	})
	return unknown, err
}

func (r *Requesters) add(a actor.Actor) {
	if !slices.ContainsFunc(r.Actors, func(o actor.Actor) bool { return o.Kind == a.Kind && o.ID == a.ID && (a.ID != "" || o.Name == a.Name) }) {
		r.Actors = append(r.Actors, a)
	}
}

// And returns the requesters of both.
func (r Requesters) And(o Requesters) Requesters {
	out := Requesters{Actors: slices.Clone(r.Actors), Unknown: r.Unknown || o.Unknown}
	for _, a := range o.Actors {
		out.add(a)
	}
	return out
}

// None tells whether Sartor proposed the change on its own.
func (r Requesters) None() bool { return len(r.Actors) == 0 && !r.Unknown }

// Include tells whether the person with this id is one of them.
func (r Requesters) Include(person string) bool {
	return slices.ContainsFunc(r.Actors, func(a actor.Actor) bool { return a.Kind == actor.Person && a.ID == person })
}

// TooUnknown tells whether r can't be approved, because the agent would apply it without another
// look, and whoever approves it can be the one who asked for it.
func (r *Request) TooUnknown() bool {
	return !r.Automatic() && r.Content.ApplyWith == WithAgent && r.Unknown && !r.AllowSelf
}

// Join adds others to those who asked for r, which is pending. When nobody knows who one of them
// is, whoever has looked at r before has to look at it again: it gets another digest.
func (r *Request) Join(ctx context.Context, tx pgx.Tx, others Requesters) error {
	all := r.And(others)
	if len(all.Actors) == len(r.Actors) && all.Unknown == r.Unknown {
		return nil
	}
	r.Requesters, r.Content.RequesterUnknown = all, all.Unknown
	digest, err := r.Content.Digest()
	if err != nil {
		return err
	}
	r.Digest = digest
	_, err = tx.Exec(ctx, "UPDATE approvals SET requesters = $2, requester_unknown = $3, content = $4, digest = $5 WHERE id = $1",
		r.ID, all.Actors, all.Unknown, r.Content, r.Digest)
	return err
}

// Ask makes a new request for the change c, whose former one has to be over, and records it.
func Ask(ctx context.Context, tx pgx.Tx, c *history.Change, content Content, by Requesters, terms policies.Approval) (*Request, error) {
	content.RequesterUnknown = by.Unknown
	digest, err := content.Digest()
	if err != nil {
		return nil, err
	}
	if by.Actors == nil {
		by.Actors = []actor.Actor{}
	}
	r := &Request{}
	err = tx.QueryRow(ctx, `INSERT INTO approvals (change_id, workload_id, digest, content, requesters, requester_unknown, allow_self, valid_for, expires_at)
		SELECT $1, w.id, $2, $3, $4, $5, $6, $7, now() + $8::interval FROM workloads w JOIN clusters c ON c.id = w.cluster_id
		WHERE (c.name, w.namespace, w.api_group, w.kind, w.name, w.component) = ($9, $10, $11, $12, $13, $14) RETURNING `+columns,
		c.ID, digest, content, by.Actors, by.Unknown, terms.AllowSelf, terms.ValidFor, pendingTime,
		c.Workload.Cluster, c.Workload.Namespace, c.Workload.Group, c.Workload.Kind, c.Workload.Name, c.Workload.Component).Scan(r.fields()...)
	if err != nil {
		return nil, fmt.Errorf("asking for an approval: %w", err)
	}
	details := r.details()
	details["expiresAt"], details["before"], details["written"] = r.ExpiresAt.UTC(), c.Record.Before, c.Record.Written
	return r, r.record(ctx, tx, c, audit.ApprovalRequested, details)
}

// detailDigest is in the details of events.
const detailDigest = "digest"

// ApproveItself approves r, which is pending, for a policy that lets the agent apply what Sartor
// recommends automatically. again is when it is tried again, if this try doesn't use it.
func (r *Request) ApproveItself(ctx context.Context, tx pgx.Tx, again time.Duration) error {
	by := actor.Actor{Kind: actor.System, Name: "sartor"}
	err := tx.QueryRow(ctx, `UPDATE approvals SET state = 'approved', decided_by = $2, decided_by_id = '', decided_at = now(),
		expires_at = now() + valid_for, try_at = now() + $3::interval WHERE id = $1 AND state = 'pending' RETURNING `+columns, r.ID, by, again).Scan(r.fields()...)
	if err != nil {
		return fmt.Errorf("approving the change automatically: %w", err)
	}
	details := r.details()
	details["automatic"], details["expiresAt"] = true, r.ExpiresAt.UTC()
	for _, p := range r.Content.Rules.Policies {
		if p.Automatic {
			details["automaticBy"] = p.Name
		}
	}
	return r.record(actor.Into(ctx, by), tx, r.change(), audit.ApprovalApprove, details)
}

func (r *Request) details() map[string]any {
	names := []string{}
	for _, p := range r.Content.Rules.Policies {
		if p.Approval {
			names = append(names, p.Name)
		}
	}
	c := r.Content
	details := map[string]any{
		detailDigest: r.Digest, "applyWith": c.ApplyWith,
		"requesters": r.Actors, "requesterUnknown": r.Unknown, "allowSelf": r.AllowSelf, "policies": names, "ruleChanges": c.Edits,
	}
	if c.Edits == nil {
		details["ruleChanges"] = []policies.Edit{}
	}
	if c.ApplyWith != WithPullRequest {
		return details
	}
	details["repository"], details["branch"], details["path"], details["headBranch"] = c.Repository, c.BaseBranch, c.Path, c.Branch
	details["fileChanges"] = append([]writeback.FileEdit{}, c.FileChanges...)
	if c.HelmValuePath != "" {
		details["helmValuePath"] = c.HelmValuePath
	}
	if len(c.ContainerPaths) > 0 {
		details["containerPaths"] = c.ContainerPaths
	}
	if c.OnlyRaises {
		details["onlyRaises"], details["why"] = true, c.Texts.Why
	}
	if bounds := c.Bounds(); len(bounds) > 0 {
		details["verticalPodAutoscalers"] = bounds
	}
	if edits := c.Targets(); len(edits) > 0 {
		details["scalingTargets"] = edits
	}
	return details
}

func (r *Request) record(ctx context.Context, tx pgx.Tx, c *history.Change, action audit.Action, details map[string]any) error {
	return audit.Record(ctx, tx, audit.Event{Action: action, Object: c.Object(), OperationID: r.ChangeID, Details: details})
}

// change returns enough of the change of r for an event.
func (r *Request) change() *history.Change {
	return &history.Change{ID: r.ChangeID, Workload: r.Content.Workload}
}

// End ends r, which is open, without a decision or the use of one.
func (r *Request) End(ctx context.Context, tx pgx.Tx, why Unusable) error {
	_, err := tx.Exec(ctx, "UPDATE approvals SET state = $2, message = $3, ended_at = now() WHERE id = $1", r.ID, why.State, why.Message)
	if err != nil {
		return err
	}
	details := r.details()
	details["was"], details["state"], details["message"] = r.State, why.State, why.Message
	r.State, r.Message = why.State, why.Message
	return r.record(actor.Into(ctx, actor.From(context.Background())), tx, r.change(), audit.ApprovalEnded, details)
}

// People say who can sign in, and what they can do. It is a *signin.Service.
type People interface {
	Configured() bool
	May(ctx context.Context, tx pgx.Tx, user string, a access.Action, cluster, namespace string) (bool, error)
}

// mayBeside tells whether a person can approve what c changes outside of the namespace of its workload.
func mayBeside(ctx context.Context, tx pgx.Tx, people People, person string, c Content) (bool, error) {
	for _, namespace := range c.OtherNamespaces() {
		if may, err := people.May(ctx, tx, person, access.Approve, c.Workload.Cluster, namespace); err != nil || !may {
			return false, err
		}
	}
	return true, nil
}

const revokedMessage = "All sessions were ended after the approval was given, for example because the database was restored from a backup"

// Check returns why the approval r can't be used now, as an *Unusable. Its content and the rules
// have to be compared too. Whoever takes the right to approve away from now on waits for tx.
func (r *Request) Check(ctx context.Context, tx pgx.Tx, people People) error {
	if r.DecidedAt == nil || r.State != Approved && r.State != Used {
		return errors.New("nobody has approved the change")
	}
	var expired, revoked bool
	err := tx.QueryRow(ctx, "SELECT $1 <= now(), COALESCE((SELECT approvals_ended_at >= $2 FROM sign_in), false)", r.ExpiresAt, *r.DecidedAt).Scan(&expired, &revoked)
	if err != nil {
		return err
	}
	if revoked {
		return &Unusable{Ended, revokedMessage}
	}
	if expired {
		return &Unusable{Expired, "The approval wasn't used in time"}
	}
	if !r.Automatic() {
		if err := r.checkPerson(ctx, tx, people); err != nil {
			return err
		}
	}
	digest, err := r.Content.Digest()
	if err != nil {
		return err
	}
	if digest != r.Digest {
		return &Unusable{Ended, "The change isn't what was approved"}
	}
	return nil
}

// checkPerson returns an *Unusable when who approved r couldn't do that any more.
func (r *Request) checkPerson(ctx context.Context, tx pgx.Tx, people People) error {
	w := r.Content.Workload
	may, err := people.May(ctx, tx, r.DecidedByID, access.Approve, w.Cluster, w.Namespace)
	if err != nil {
		return err
	}
	if !may {
		return &Unusable{Ended, fmt.Sprintf("%s, who approved the change, can't approve changes there any more", r.DecidedBy.Name)}
	}
	if may, err = mayBeside(ctx, tx, people, r.DecidedByID, r.Content); err != nil {
		return err
	}
	if !may {
		return &Unusable{Ended, fmt.Sprintf("%s, who approved the change, can't approve everything that it changes any more", r.DecidedBy.Name)}
	}
	return nil
}

// Use marks r as used. The write of its change can begin once tx is committed.
func (r *Request) Use(ctx context.Context, tx pgx.Tx, job history.JobRef) error {
	if r.State == Used {
		return nil // The write is tried again.
	}
	tag, err := tx.Exec(ctx, "UPDATE approvals SET state = 'used', ended_at = now() WHERE id = $1 AND state = 'approved'", r.ID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrDecided
	}
	r.State = Used
	return history.Release(ctx, tx, job, map[string]any{"approvedBy": r.DecidedBy, detailDigest: r.Digest})
}

// Moved gives the used approvals of a change to the one whose open pull request got the values.
func Moved(ctx context.Context, tx pgx.Tx, from, to string) error {
	_, err := tx.Exec(ctx, "UPDATE approvals SET change_id = $2 WHERE change_id = $1 AND state NOT IN ('pending', 'approved')", from, to)
	return err
}

// RecentlyRejected returns the rejection of about the same values for the workload of c, if there
// was one within this time.
func RecentlyRejected(ctx context.Context, tx pgx.Tx, c Content, percent int32, within time.Duration) (*Request, error) {
	w := c.Workload
	rows, err := tx.Query(ctx, "SELECT "+columns+` FROM approvals WHERE state = 'rejected' AND decided_at > now() - $1::interval AND workload_id = (
			SELECT w.id FROM workloads w JOIN clusters c ON c.id = w.cluster_id
			WHERE (c.name, w.namespace, w.api_group, w.kind, w.name, w.component) = ($2, $3, $4, $5, $6, $7))
		ORDER BY id DESC`, within, w.Cluster, w.Namespace, w.Group, w.Kind, w.Name, w.Component)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Request, error) {
		var r Request
		err := row.Scan(r.fields()...)
		return &r, err
	})
	if err != nil {
		return nil, err
	}
	for _, r := range all {
		if r.Content.Close(c, percent) {
			return r, nil
		}
	}
	return nil, nil
}

// Decision is what somebody decides about a request.
type Decision struct {
	Change, Digest, Comment string
	Approve                 bool
	// Person is the id of who decides, and the context has the same person as its actor.
	Person string
}

// Decide keeps a decision, with an event, or says why it doesn't count.
func Decide(ctx context.Context, db *database.DB, people People, d Decision) error {
	return db.InTx(ctx, func(tx pgx.Tx) error {
		job, proposed, err := history.LockJob(ctx, tx, d.Change)
		if err != nil {
			return err
		}
		r, err := Last(ctx, tx, d.Change)
		switch {
		case err != nil:
			return err
		case r == nil:
			return ErrEnded
		}
		w := r.Content.Workload
		matching, override, err := policies.Locked(ctx, tx, policies.Workload(w))
		if err != nil {
			return err
		}
		may, err := people.May(ctx, tx, d.Person, access.Approve, w.Cluster, w.Namespace)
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
		case r.State != Pending || over || !proposed:
			return ErrEnded
		case r.Digest != d.Digest:
			return ErrDiffers
		}
		if !policies.RulesOf(matching, override).Equal(r.Content.Rules) {
			return ErrDiffers
		}
		if d.Approve && !r.AllowSelf && r.Include(d.Person) {
			return ErrOwn
		}
		if d.Approve && r.TooUnknown() {
			return ErrRequesterUnknown
		}
		if d.Approve {
			if may, err = mayBeside(ctx, tx, people, d.Person, r.Content); err != nil {
				return err
			}
			if !may {
				return ErrForbiddenBeside
			}
		}
		by := actor.From(ctx)
		details := r.details()
		if d.Comment != "" {
			details["comment"] = d.Comment
		}
		action := audit.ApprovalReject
		if d.Approve {
			action = audit.ApprovalApprove
			var until time.Time
			err = tx.QueryRow(ctx, `UPDATE approvals SET state = 'approved', decided_by = $2, decided_by_id = $3, decided_at = now(), comment = $4,
				expires_at = now() + valid_for, try_at = now() WHERE id = $1 RETURNING expires_at`, r.ID, by, d.Person, d.Comment).Scan(&until)
			details["expiresAt"] = until.UTC()
			if err == nil {
				err = history.Proceed(ctx, tx, job)
			}
		} else {
			_, err = tx.Exec(ctx, `UPDATE approvals SET state = 'rejected', decided_by = $2, decided_by_id = $3, decided_at = now(), ended_at = now(), comment = $4
				WHERE id = $1`, r.ID, by, d.Person, d.Comment)
			if err == nil {
				err = history.Reject(ctx, tx, job, d.Comment)
			}
		}
		if err != nil {
			return err
		}
		return r.record(ctx, tx, r.change(), action, details)
	})
}

// Sweep ends the open requests whose time is over, whose change is gone, or that were approved
// before all sessions were ended. Their changes are given up.
func Sweep(ctx context.Context, db *database.DB) error {
	var changes []string
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var id string
		err := rows.Scan(&id)
		changes = append(changes, id)
		return err
	}, `SELECT change_id FROM approvals a WHERE workload_id IS NOT NULL AND state IN ('pending', 'approved') AND (expires_at <= now()
			OR NOT EXISTS (SELECT FROM change_proposals WHERE id = a.change_id)
			OR state = 'approved' AND decided_at <= (SELECT approvals_ended_at FROM sign_in))
		ORDER BY id LIMIT 500`)
	for _, id := range changes {
		err = errors.Join(err, GiveUp(ctx, db, id, func(tx pgx.Tx, r *Request, proposed bool) (*Unusable, error) {
			var over, revoked bool
			err := tx.QueryRow(ctx, "SELECT $1 <= now(), $2::timestamptz <= (SELECT approvals_ended_at FROM sign_in) IS TRUE", r.ExpiresAt, r.DecidedAt).Scan(&over, &revoked)
			switch {
			case err != nil:
				return nil, err
			case !proposed:
				return &Unusable{Ended, "The change was given up"}, nil
			case over && r.State == Pending:
				return &Unusable{Expired, "Nobody decided about the change in time"}, nil
			case over:
				return &Unusable{Expired, "The approval wasn't used in time"}, nil
			case revoked && r.State == Approved:
				return &Unusable{Ended, revokedMessage}, nil
			}
			return nil, nil
		}))
	}
	return err
}

// GiveUp ends the open request of a change and gives the change up, if why returns a reason.
func GiveUp(ctx context.Context, db *database.DB, change string, why func(tx pgx.Tx, r *Request, proposed bool) (*Unusable, error)) error {
	return db.InTx(ctx, func(tx pgx.Tx) error {
		job, proposed, err := history.LockJob(ctx, tx, change)
		if err != nil {
			return err
		}
		r, err := Last(ctx, tx, change)
		if err != nil || r == nil || !r.Open() {
			return err
		}
		reason, err := why(tx, r, proposed)
		if err != nil || reason == nil {
			return err
		}
		if err := r.End(ctx, tx, *reason); err != nil || !proposed {
			return err
		}
		return history.Withdraw(ctx, tx, job, reason.Message)
	})
}

// Due is an approved change that a server should apply.
type Due struct {
	Change  string
	Cluster string
	history.JobRef
	RequestedBy actor.Actor
}

// Claim returns approved changes that nobody has tried to apply for a while, for the clusters
// with these ids. Those whose write has failed are among them, less and less often, as long as
// the approval would count. An agent is asked again when nobody saw its answer.
func Claim(ctx context.Context, db *database.DB, clusters []int64, again time.Duration, limit int) (due []Due, err error) {
	err = db.Query(ctx, func(rows pgx.Rows) error {
		var d Due
		if err := rows.Scan(&d.Change, &d.Cluster, &d.Kind, &d.Key, &d.RequestedBy); err != nil {
			return err
		}
		due = append(due, d)
		return nil
	}, `WITH due AS (
			SELECT a.id, p.id AS change, p.tailoring_cluster, j.kind, j.key, p.requested_by
			FROM approvals a JOIN change_proposals p ON p.id = a.change_id JOIN jobs j ON j.id = p.job_id
			WHERE (a.state = 'approved' OR a.state = 'used' AND NOT p.held AND NOT EXISTS (
					SELECT FROM approvals n WHERE n.change_id = a.change_id AND n.id > a.id)
					AND NOT EXISTS (SELECT FROM change_undos u WHERE u.change_id = p.id)) AND a.try_at <= now() AND a.expires_at > now() AND j.cluster_id = ANY($1)
				AND (j.leased_until IS NULL OR j.leased_until <= now())
			ORDER BY a.decided_at LIMIT $3 FOR UPDATE OF a SKIP LOCKED
		)
		UPDATE approvals a SET try_at = now() + GREATEST($2::interval, (now() - a.ended_at) / 2) FROM due WHERE a.id = due.id
		RETURNING due.change, due.tailoring_cluster, due.kind, due.key, due.requested_by`, clusters, again, limit)
	return due, err
}

// Stale returns the open requests whose rules aren't the ones in force any more.
func Stale(ctx context.Context, db *database.DB) (stale []Due, err error) {
	type open struct {
		Due
		rules    policies.Rules
		workload policies.Workload
	}
	var all []open
	err = db.Query(ctx, func(rows pgx.Rows) error {
		var o open
		if err := rows.Scan(&o.Change, &o.Cluster, &o.Kind, &o.Key, &o.RequestedBy, &o.rules, &o.workload); err != nil {
			return err
		}
		all = append(all, o)
		return nil
	}, `SELECT p.id, p.tailoring_cluster, j.kind, j.key, p.requested_by, a.content->'rules', a.content->'workload'
		FROM approvals a JOIN change_proposals p ON p.id = a.change_id JOIN jobs j ON j.id = p.job_id WHERE a.state IN ('pending', 'approved') ORDER BY a.id`)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	store := policies.NewStore(db)
	rules, err := store.All(ctx)
	if err != nil {
		return nil, err
	}
	for _, o := range all {
		var override *policies.Override
		found, err := store.Override(ctx, o.workload)
		if err == nil {
			override = &found
		} else if !errors.Is(err, policies.ErrOverrideNotFound) {
			return nil, err
		}
		if !policies.RulesOf(policies.Matching(rules, o.workload), override).Equal(o.rules) {
			stale = append(stale, o.Due)
		}
	}
	return stale, nil
}
