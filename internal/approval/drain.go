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
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/history"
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
