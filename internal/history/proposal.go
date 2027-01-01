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

package history

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
)

// Wait says what a proposed change waits for.
type Wait struct {
	Code    string     `json:"code"`
	Message string     `json:"message"`
	Until   *time.Time `json:"until,omitempty"`
}

// What a change can wait for.
const (
	WaitRateLimit   = "gitRateLimit"
	WaitUnavailable = "gitUnavailable"
	WaitRefused     = "gitRefused"
	WaitCluster     = "clusterUnavailable"
	WaitController  = "controllerPullRequest"
	WaitApproval    = "approval"
	WaitSignIn      = "signInRequired"
	// WaitPaused and WaitStopped are for a pause or stop of all changes in the cluster or
	// namespace, and WaitEarlier is for the change before.
	WaitPaused  = "changesPaused"
	WaitStopped = "changesStopped"
	WaitEarlier = "earlierChange"
)

// idPrefix begins the id that a change gets when it is proposed.
const idPrefix = "chg_"

// JobRef names the job a proposal belongs to.
type JobRef struct{ Kind, Key string }

// Propose saves c, a change without a pull request, before Git is asked for
// anything. There is one for each job, which keeps its id. It returns that, and when
// the write began that left one for the same branch behind, or the zero time. Unless c is held,
// a new one is also recorded in the audit log, so nothing is written to Git when that isn't
// possible.
func Propose(ctx context.Context, tx pgx.Tx, job JobRef, c Change, repository, branch string) (id string, unfinished time.Time, err error) {
	workload, err := workloadID(ctx, tx, c.Workload)
	if err != nil {
		return "", time.Time{}, err
	}
	record, err := json.Marshal(c.Record)
	if err != nil {
		return "", time.Time{}, err
	}
	by, err := json.Marshal(cmp.Or(c.RequestedBy, new(actor.From(ctx))))
	if err != nil {
		return "", time.Time{}, err
	}
	old, err := ProposalIn(ctx, tx, job)
	if err != nil {
		return "", time.Time{}, err
	}
	begins := !c.Held && (old == nil || old.Held)
	if old != nil && !old.Held {
		// Nobody knows how that write ended.
		c.Held = false
		if old.Repository == repository && old.Branch == branch {
			unfinished = old.CreatedAt
		}
	}
	fresh := idPrefix + strings.ToLower(rand.Text())
	err = tx.QueryRow(ctx, `INSERT INTO change_proposals AS old (job_id, id, workload_id, tailoring_cluster, tailoring_namespace, tailoring_name,
			repository, branch, record, requested_by, held)
		SELECT id, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, $11::jsonb, $12 FROM jobs WHERE kind = $1 AND key = $2
		ON CONFLICT (job_id) DO UPDATE SET record = excluded.record, requested_by = excluded.requested_by, waiting_for = NULL,
			workload_id = excluded.workload_id, repository = excluded.repository, branch = excluded.branch, held = excluded.held,
			created_at = CASE WHEN (old.repository, old.branch) = (excluded.repository, excluded.branch) THEN old.created_at ELSE now() END
		RETURNING id`,
		job.Kind, job.Key, fresh, workload, c.TailoringCluster, c.Tailoring.Namespace, c.Tailoring.Name,
		repository, branch, string(record), string(by), c.Held).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = fmt.Errorf("the Tailoring %s isn't analyzed here any more", c.Tailoring)
	}
	if err != nil || !begins {
		return id, unfinished, err
	}
	c.ID = id
	return id, unfinished, recordOpening(ctx, tx, &c, repository, branch, nil)
}

func recordOpening(ctx context.Context, tx pgx.Tx, c *Change, repository, branch string, more map[string]any) error {
	action, details := audit.ChangeOpening, map[string]any{"repository": repository, "branch": branch}
	if c.Record.Applied != nil {
		action, details = audit.ChangeApplying, map[string]any{}
	}
	if tailoring := c.tailoringDetail(); tailoring != nil {
		details["tailoring"] = tailoring
	}
	maps.Copy(details, more)
	e := audit.Event{Action: action, Object: c.Object(), Result: audit.Started, OperationID: c.ID, Details: details}
	if c.RequestedBy != nil {
		e.Actor = *c.RequestedBy
	}
	return audit.Record(ctx, tx, e)
}

// Release lets the write of the proposal of the job begin, which waited for an approval.
// details are for the event, which comes before Git is asked for anything.
func Release(ctx context.Context, tx pgx.Tx, job JobRef, details map[string]any) error {
	var c Change
	var repository, branch string
	var by, record []byte
	fields := append(workloadFields(&c.Workload), &c.ID, &c.TailoringCluster, &c.Tailoring.Namespace, &c.Tailoring.Name, &repository, &branch, &by, &record)
	err := tx.QueryRow(ctx, `WITH h AS (UPDATE change_proposals SET held = false, waiting_for = NULL`+ofJob+` RETURNING *)
		SELECT `+workloadColumns+`, h.id, h.tailoring_cluster, h.tailoring_namespace, h.tailoring_name, h.repository, h.branch, h.requested_by, h.record
		FROM h JOIN workloads w ON w.id = h.workload_id JOIN clusters c ON c.id = w.cluster_id`, job.Kind, job.Key).Scan(fields...)
	if err != nil {
		return err
	}
	if err := errors.Join(json.Unmarshal(by, &c.RequestedBy), json.Unmarshal(record, &c.Record)); err != nil {
		return err
	}
	return recordOpening(ctx, tx, &c, repository, branch, details)
}

// Proposal is a change without a pull request, as far as anybody knows.
type Proposal struct {
	ID, Repository, Branch string
	CreatedAt              time.Time
	Record                 autoscalingv1alpha1.ChangeRecord
	RequestedBy            *actor.Actor
	// Held is true as long as somebody has to approve it, so nothing was written yet.
	Held bool
}

// ProposalOf returns the proposal of the job, or nil.
func ProposalOf(ctx context.Context, db *database.DB, job JobRef) (p *Proposal, err error) {
	err = db.InTx(ctx, func(tx pgx.Tx) error {
		p, err = ProposalIn(ctx, tx, job)
		return err
	})
	return p, err
}

// ProposalIn is ProposalOf in a transaction.
func ProposalIn(ctx context.Context, tx pgx.Tx, job JobRef) (*Proposal, error) {
	var record, by []byte
	p := &Proposal{}
	err := tx.QueryRow(ctx, "SELECT id, repository, branch, created_at, record, requested_by, held FROM change_proposals"+ofJob, job.Kind, job.Key).
		Scan(&p.ID, &p.Repository, &p.Branch, &p.CreatedAt, &record, &by, &p.Held)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return p, errors.Join(json.Unmarshal(record, &p.Record), json.Unmarshal(by, &p.RequestedBy))
}

// LockJob keeps the job of a proposal until the end of tx, so that nobody writes it meanwhile. It
// returns false when there is no such proposal.
func LockJob(ctx context.Context, tx pgx.Tx, change string) (job JobRef, ok bool, err error) {
	err = tx.QueryRow(ctx, "SELECT j.kind, j.key FROM jobs j JOIN change_proposals p ON p.job_id = j.id WHERE p.id = $1 FOR UPDATE OF j", change).Scan(&job.Kind, &job.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		return job, false, nil
	}
	return job, err == nil, err
}

const ofJob = " WHERE job_id = (SELECT id FROM jobs WHERE kind = $1 AND key = $2)"

// Postpone says what the proposal of the job waits for.
func Postpone(ctx context.Context, tx pgx.Tx, job JobRef, wait Wait) error {
	encoded, err := json.Marshal(wait)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE change_proposals SET waiting_for = $3::jsonb"+ofJob, job.Kind, job.Key, string(encoded))
	return err
}

// Proceed says that the proposal of the job waits for nothing.
func Proceed(ctx context.Context, tx pgx.Tx, job JobRef) error {
	_, err := tx.Exec(ctx, "UPDATE change_proposals SET waiting_for = NULL"+ofJob, job.Kind, job.Key)
	return err
}

// Finish ends the proposal of the job after it was written to Git and the change was
// saved. into is the id of the change whose pull request has the values. When that was open
// already, the proposal is gone, and its id leads to into. See Reader.Current.
func Finish(ctx context.Context, tx pgx.Tx, job JobRef, into string) error {
	_, err := tx.Exec(ctx, `WITH written AS (DELETE FROM change_proposals`+ofJob+` RETURNING id, created_at)
		UPDATE changes c SET proposed_at = CASE WHEN c.id = w.id THEN w.created_at ELSE c.proposed_at END,
			record = CASE WHEN c.id = w.id THEN c.record
				ELSE jsonb_set(c.record, '{`+formerIDs+`}', COALESCE(c.record->'`+formerIDs+`', '[]') || to_jsonb(w.id)) END
		FROM written w WHERE c.id IN (w.id, $3)`, job.Kind, job.Key, into)
	return err
}

// withdraw is an INSERT of the rows of change_proposals that follow, as p, with the reason $3.
const withdraw = `INSERT INTO withdrawn_changes (id, workload_id, tailoring_cluster, tailoring_namespace, tailoring_name,
		repository, branch, created_at, record, requested_by, held, reason, rejected)
	SELECT p.id, p.workload_id, p.tailoring_cluster, p.tailoring_namespace, p.tailoring_name, p.repository, p.branch, p.created_at, p.record, p.requested_by, p.held, $3, `

// Withdraw gives up the proposal of the job, if there is one.
func Withdraw(ctx context.Context, tx pgx.Tx, job JobRef, reason string) error {
	_, err := tx.Exec(ctx, "WITH p AS (DELETE FROM change_proposals"+ofJob+" RETURNING *) "+withdraw+"false FROM p", job.Kind, job.Key, reason)
	return err
}

// Reject is Withdraw after somebody decided against the proposal.
func Reject(ctx context.Context, tx pgx.Tx, job JobRef, reason string) error {
	_, err := tx.Exec(ctx, "WITH p AS (DELETE FROM change_proposals"+ofJob+" RETURNING *) "+withdraw+"true FROM p", job.Kind, job.Key, reason)
	return err
}

// WithdrawGone is a part of a WITH clause that gives up the proposals of the jobs whose
// ids are in gone, which is deleted in the same query. $3 has to be ReasonGone.
const WithdrawGone = "withdrawn AS (" + withdraw + "false FROM change_proposals p JOIN gone ON gone.id = p.job_id)"

// ReasonGone is why a change was given up whose workload isn't analyzed any more.
const ReasonGone = "Sartor doesn't analyze the workload any more"

// revivable is how long it can take until the job for another Tailoring, or none, goes on
// with the proposal for the same workload.
const revivable = time.Hour

// MoveProposal gives the proposal of one job to another, which is for the same workload w
// and for this Tailoring or none, unless that has one already. The former job can be gone.
func MoveProposal(ctx context.Context, tx pgx.Tx, from, to JobRef, w Workload, cluster string, tailoring types.NamespacedName) error {
	const free = " AND NOT EXISTS (SELECT FROM change_proposals o WHERE o.job_id = n.id)"
	moved, err := tx.Exec(ctx, `UPDATE change_proposals SET job_id = n.id, tailoring_cluster = $5, tailoring_namespace = $6, tailoring_name = $7
		FROM jobs n WHERE n.kind = $3 AND n.key = $4 AND job_id = (SELECT id FROM jobs WHERE kind = $1 AND key = $2)`+free,
		from.Kind, from.Key, to.Kind, to.Key, cluster, tailoring.Namespace, tailoring.Name)
	if err != nil || moved.RowsAffected() > 0 {
		return err
	}
	workload, err := workloadID(ctx, tx, w)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `WITH revived AS (
			DELETE FROM withdrawn_changes WHERE id = (
				SELECT id FROM withdrawn_changes WHERE workload_id = $3 AND reason = $4 AND withdrawn_at > now() - $5::interval
				ORDER BY withdrawn_at DESC LIMIT 1
			) AND EXISTS (SELECT FROM jobs n WHERE n.kind = $1 AND n.key = $2`+free+`) RETURNING *
		)
		INSERT INTO change_proposals (job_id, id, workload_id, tailoring_cluster, tailoring_namespace, tailoring_name,
			repository, branch, created_at, record, requested_by, held)
		SELECT n.id, r.id, r.workload_id, $6, $7, $8, r.repository, r.branch, r.created_at, r.record, r.requested_by, r.held
		FROM revived r, jobs n WHERE n.kind = $1 AND n.key = $2`,
		to.Kind, to.Key, workload, ReasonGone, revivable, cluster, tailoring.Namespace, tailoring.Name)
	return err
}

// asks tells whether q can select changes in phase, which is one without a pull request.
func (q *ChangeQuery) asks(phase Phase) bool {
	if q.State != "" || (q.Approval != nil || q.IDs != nil) && phase != Proposed {
		return false
	}
	return q.Phases == nil && !q.PullRequests || slices.Contains(q.Phases, phase)
}

// proposals returns the changes without a pull request that q selects, the newest first.
func (r *Reader) proposals(ctx context.Context, q ChangeQuery) (changes []Change, err error) {
	if !q.asks(Proposed) {
		return nil, nil
	}
	where := q.where()
	err = r.db.Query(ctx, func(rows pgx.Rows) error {
		c := Change{Proposed: true}
		var record, by, wait []byte
		var created time.Time
		fields := append(workloadFields(&c.Workload), &c.ID, &c.TailoringCluster, &c.Tailoring.Namespace, &c.Tailoring.Name, &created, &record, &by, &wait)
		if err := rows.Scan(fields...); err != nil {
			return err
		}
		if err := errors.Join(json.Unmarshal(record, &c.Record), json.Unmarshal(by, &c.RequestedBy)); err != nil {
			return err
		}
		if wait != nil {
			if err := json.Unmarshal(wait, &c.WaitingFor); err != nil {
				return err
			}
		}
		c.Record.CreatedAt.Time = created
		changes = append(changes, c)
		return nil
	}, "SELECT "+workloadColumns+`, h.id, h.tailoring_cluster, h.tailoring_namespace, h.tailoring_name, h.created_at, h.record, h.requested_by, h.waiting_for
		FROM change_proposals`+joinWorkloads+where.String()+fmt.Sprintf(` ORDER BY h.created_at DESC, h.id LIMIT %d`, q.Limit), where.args...)
	return changes, err
}

// withdrawn returns the changes that q selects of those that were given up, the newest first.
func (r *Reader) withdrawn(ctx context.Context, q ChangeQuery) (changes []Change, err error) {
	if !q.asks(Withdrawn) && !q.asks(Rejected) {
		return nil, nil
	}
	where := q.givenUp()
	err = r.db.Query(ctx, func(rows pgx.Rows) error {
		c := Change{Withdrawn: &Withdrawal{}}
		var record, by []byte
		var created time.Time
		fields := append(workloadFields(&c.Workload), &c.ID, &c.TailoringCluster, &c.Tailoring.Namespace, &c.Tailoring.Name, &created, &record, &by,
			&c.Withdrawn.Time, &c.Withdrawn.Reason, &c.Withdrawn.Rejected)
		if err := rows.Scan(fields...); err != nil {
			return err
		}
		if err := errors.Join(json.Unmarshal(record, &c.Record), json.Unmarshal(by, &c.RequestedBy)); err != nil {
			return err
		}
		c.Record.CreatedAt.Time = created
		changes = append(changes, c)
		return nil
	}, "SELECT "+workloadColumns+`, h.id, h.tailoring_cluster, h.tailoring_namespace, h.tailoring_name, h.created_at, h.record, h.requested_by,
			h.withdrawn_at, h.reason, h.rejected
		FROM withdrawn_changes`+joinWorkloads+where.String()+fmt.Sprintf(` ORDER BY h.created_at DESC, h.id LIMIT %d`, q.Limit), where.args...)
	return changes, err
}

// ProposedAt returns when a change with a pull request was proposed, or the zero time
// if that isn't known.
func (r *Reader) ProposedAt(ctx context.Context, id string) (at time.Time, err error) {
	err = r.db.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&at) },
		"SELECT proposed_at FROM changes WHERE id = $1 AND proposed_at IS NOT NULL", id)
	return at, err
}

// RequestedBy returns who asked for these changes, by their ids, as far as that is known.
func (r *Reader) RequestedBy(ctx context.Context, ids []string) (map[string]actor.Actor, error) {
	by := map[string]actor.Actor{}
	err := r.db.Query(ctx, func(rows pgx.Rows) error {
		var id string
		var encoded []byte
		if err := rows.Scan(&id, &encoded); err != nil {
			return err
		}
		var a actor.Actor
		err := json.Unmarshal(encoded, &a)
		by[id] = a
		return err
	}, "SELECT id, requested_by FROM changes WHERE id = ANY($1) AND requested_by IS NOT NULL", ids)
	return by, err
}

// givenUp returns the conditions for the table withdrawn_changes.
func (q *ChangeQuery) givenUp() *conditions {
	where := q.where()
	if !q.asks(Withdrawn) {
		where.text = append(where.text, "h.rejected")
	} else if !q.asks(Rejected) {
		where.text = append(where.text, "NOT h.rejected")
	}
	return where
}
