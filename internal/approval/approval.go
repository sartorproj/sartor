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
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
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

// RequestersOf returns who asks for a change now: by, unless that is Sartor itself, and who
// last edited the override o, which can be nil. An API key counts for the person who created it.
func RequestersOf(ctx context.Context, tx pgx.Tx, by actor.Actor, o *policies.Used) (r Requesters, err error) {
	all := []actor.Actor{by}
	if o != nil {
		all = append(all, o.UpdatedBy)
	}
	for _, a := range all {
		switch {
		case a.Kind == actor.System && a.Origin == "":
			continue // Sartor proposes it on its own.
		case a.Kind == actor.Person && a.ID != "":
			r.add(a)
			continue
		}
		r.add(a)
		creator := actor.Actor{}
		if a.Kind == actor.APIKey && a.ID != "" {
			err := tx.QueryRow(ctx, "SELECT created_by FROM api_keys WHERE id = $1", a.ID).Scan(&creator)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return r, err
			}
		}
		if creator.Kind == actor.Person && creator.ID != "" {
			r.add(creator)
		} else {
			r.Unknown = true
		}
	}
	return r, nil
}

// UnknownEditor tells whether nobody knows who last edited the override o, which can be nil.
func UnknownEditor(ctx context.Context, db *database.DB, o *policies.Used) (unknown bool, err error) {
	if o == nil {
		return false, nil
	}
	err = db.InTx(ctx, func(tx pgx.Tx) error {
		r, err := RequestersOf(ctx, tx, actor.Actor{Kind: actor.System}, o)
		unknown = r.Unknown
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
	return r.Content.ApplyWith == WithAgent && r.Unknown && !r.AllowSelf
}

// Join adds others to those who asked for r, which is pending.
func (r *Request) Join(ctx context.Context, tx pgx.Tx, others Requesters) error {
	all := r.And(others)
	if len(all.Actors) == len(r.Actors) && all.Unknown == r.Unknown {
		return nil
	}
	_, err := tx.Exec(ctx, "UPDATE approvals SET requesters = $2, requester_unknown = $3 WHERE id = $1", r.ID, all.Actors, all.Unknown)
	r.Requesters = all
	return err
}

// Ask makes a new request for the change c, whose former one has to be over, and records it.
func Ask(ctx context.Context, tx pgx.Tx, c *history.Change, content Content, by Requesters, terms policies.Approval) (*Request, error) {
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

func (r *Request) details() map[string]any {
	names := []string{}
	for _, p := range r.Content.Rules.Policies {
		if p.Approval {
			names = append(names, p.Name)
		}
	}
	details := map[string]any{
		"digest": r.Digest, "applyWith": r.Content.ApplyWith,
		"requesters": r.Actors, "requesterUnknown": r.Unknown, "allowSelf": r.AllowSelf, "policies": names,
	}
	if r.Content.ApplyWith == WithPullRequest {
		details["repository"], details["branch"], details["path"] = r.Content.Repository, r.Content.BaseBranch, r.Content.Path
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

// Check returns why the approval r can't be used now, as an *Unusable. Its content and the rules
// have to be compared too. Whoever takes the right to approve away from now on waits for tx.
func (r *Request) Check(ctx context.Context, tx pgx.Tx, people People) error {
	if r.DecidedAt == nil || r.State != Approved && r.State != Used {
		return errors.New("nobody has approved the change")
	}
	var expired, restored bool
	err := tx.QueryRow(ctx, "SELECT $1 <= now(), COALESCE((SELECT restored_at >= $2 FROM sign_in), false)", r.ExpiresAt, *r.DecidedAt).Scan(&expired, &restored)
	if err != nil {
		return err
	}
	if restored {
		return &Unusable{Ended, "The database was restored from a backup after the approval was given"}
	}
	if expired {
		return &Unusable{Expired, "The approval wasn't used in time"}
	}
	w := r.Content.Workload
	may, err := people.May(ctx, tx, r.DecidedByID, access.Approve, w.Cluster, w.Namespace)
	if err != nil {
		return err
	}
	if !may {
		return &Unusable{Ended, fmt.Sprintf("%s, who approved the change, can't approve changes there any more", r.DecidedBy.Name)}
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
	return history.Release(ctx, tx, job, map[string]any{"approvedBy": r.DecidedBy, "digest": r.Digest})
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
// before the database was restored from a backup. Their changes are given up.
func Sweep(ctx context.Context, db *database.DB) error {
	var changes []string
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var id string
		err := rows.Scan(&id)
		changes = append(changes, id)
		return err
	}, `SELECT change_id FROM approvals a WHERE state IN ('pending', 'approved') AND (expires_at <= now()
			OR NOT EXISTS (SELECT FROM change_proposals WHERE id = a.change_id)
			OR state = 'approved' AND decided_at <= (SELECT restored_at FROM sign_in))
		ORDER BY id LIMIT 500`)
	for _, id := range changes {
		err = errors.Join(err, GiveUp(ctx, db, id, func(tx pgx.Tx, r *Request, proposed bool) (*Unusable, error) {
			var over, restored bool
			err := tx.QueryRow(ctx, "SELECT $1 <= now(), $2::timestamptz <= (SELECT restored_at FROM sign_in) IS TRUE", r.ExpiresAt, r.DecidedAt).Scan(&over, &restored)
			switch {
			case err != nil:
				return nil, err
			case !proposed:
				return &Unusable{Ended, "The change was given up"}, nil
			case over && r.State == Pending:
				return &Unusable{Expired, "Nobody decided about the change in time"}, nil
			case over:
				return &Unusable{Expired, "The approval wasn't used in time"}, nil
			case restored && r.State == Approved:
				return &Unusable{Ended, "The database was restored from a backup after the approval was given"}, nil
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
// with these ids. An agent is asked again when nobody saw its answer.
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
			WHERE (a.state = 'approved' OR a.state = 'used' AND a.content->>'applyWith' = 'agent' AND NOT p.held
					AND NOT EXISTS (SELECT FROM change_undos u WHERE u.change_id = p.id)) AND a.try_at <= now() AND a.expires_at > now() AND j.cluster_id = ANY($1)
				AND (j.leased_until IS NULL OR j.leased_until <= now())
			ORDER BY a.decided_at LIMIT $3 FOR UPDATE OF a SKIP LOCKED
		)
		UPDATE approvals a SET try_at = now() + $2::interval FROM due WHERE a.id = due.id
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
