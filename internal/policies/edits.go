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

package policies

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/actor"
)

// editsCount is how long somebody counts as the cause of changes after others replaced what they
// edited, or after they removed it. One edit can take several changes to have its whole effect.
const editsCount = 30 * 24 * time.Hour

// Edit is what somebody did to a policy or an override that a workload has or had.
type Edit struct {
	// Policy is its name, or empty for the override of the workload.
	Policy  string      `json:"policy,omitempty"`
	Deleted bool        `json:"deleted,omitempty"`
	At      time.Time   `json:"at"`
	By      actor.Actor `json:"by"`
}

// sizes tells whether c says anything but who has to approve.
func (c *Content) sizes() bool {
	rails := c.Guardrails
	rails.Approval = nil
	return c.Mode != "" || c.Preset != "" || !reflect.ValueOf(c.Settings).IsZero() || !reflect.ValueOf(rails).IsZero()
}

// PersonBehind returns the person that what a does counts for: a itself, or who created its API key.
// It returns nil if nobody knows.
func PersonBehind(ctx context.Context, tx pgx.Tx, a actor.Actor) (*actor.Actor, error) {
	if a.Kind == actor.APIKey && a.ID != "" {
		var creator actor.Actor
		err := tx.QueryRow(ctx, "SELECT created_by FROM api_keys WHERE id = $1", a.ID).Scan(&creator)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		a = creator
	}
	if a.Kind != actor.Person || a.ID == "" {
		return nil, nil
	}
	return &a, nil
}

// answersFor tells whether who saves something now, as it is, has to be recorded for it: when it is
// known who that is, and not who saved it last.
func answersFor(ctx context.Context, tx pgx.Tx, last *Revision) (bool, error) {
	if who, err := PersonBehind(ctx, tx, last.UpdatedBy); err != nil || who != nil {
		return false, err
	}
	who, err := PersonBehind(ctx, tx, actor.From(ctx))
	return who != nil, err
}

// EditsOf returns the edits that can be the cause of a change of w: the last one of each policy in
// matching that does more than to require an approval, that of the override o, which can be nil,
// and what was replaced or removed not long ago. When nobody knows who replaced or removed a policy,
// it also has the next edit of the policy by somebody known, whatever that one was for.
// tx is that of Locked.
func EditsOf(ctx context.Context, tx pgx.Tx, w Workload, matching []Policy, o *Override) ([]Edit, error) {
	edits := []Edit{}
	add := func(e Edit) {
		e.At = e.At.UTC()
		if !slices.ContainsFunc(edits, func(o Edit) bool { return o.Policy == e.Policy && o.At.Equal(e.At) && o.By == e.By }) {
			edits = append(edits, e)
		}
	}
	for i := range matching {
		if p := &matching[i]; p.sizes() {
			add(Edit{Policy: p.Name, At: p.Revision.UpdatedAt, By: p.Revision.UpdatedBy})
		}
	}
	if o != nil {
		add(Edit{At: o.Revision.UpdatedAt, By: o.Revision.UpdatedBy})
	}
	rows, err := tx.Query(ctx, `SELECT policy, scope, edited_at, edited_by, replaced_at, replaced_by, deleted, taken_over FROM former_rules
		WHERE replaced_at > now() - $2::interval AND (workload IS NULL OR workload = $1) ORDER BY id DESC`, w, editsCount)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var scope *Scope
		var before, after Edit
		var next *Edit
		if err := rows.Scan(&before.Policy, &scope, &before.At, &before.By, &after.At, &after.By, &after.Deleted, &next); err != nil {
			return nil, err
		}
		if scope != nil && !scope.Matches(w) {
			continue
		}
		after.Policy = before.Policy
		if next != nil {
			add(*next)
		}
		add(after)
		add(before)
	}
	return edits, rows.Err()
}

// keepFormer remembers who edited a policy or an override that is replaced or deleted in tx, and
// who does that. It is a policy when scope isn't nil.
func keepFormer(ctx context.Context, tx pgx.Tx, scope *Scope, w *Workload, was Revision, now Edit) error {
	if _, err := tx.Exec(ctx, "DELETE FROM former_rules WHERE replaced_at <= now() - $1::interval", editsCount); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO former_rules (policy, scope, workload, edited_at, edited_by, replaced_at, replaced_by, deleted)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, now.Policy, scope, w, was.UpdatedAt, was.UpdatedBy, now.At, now.By, now.Deleted)
	if err != nil {
		return fmt.Errorf("keeping who changed it: %w", err)
	}
	return nil
}

// keepFormer is that of a policy, which now replaces or deletes.
func (p *Policy) keepFormer(ctx context.Context, tx pgx.Tx, now Edit) error {
	if !p.Enabled || !p.sizes() {
		return nil
	}
	return keepFormer(ctx, tx, &p.Scope, nil, p.Revision, now)
}

// takeOver makes now, if it is known who that is, the one that counts for former versions of the
// policy that were replaced or removed by somebody unknown. The policy doesn't have to be for the
// same workloads any more, so keepFormer alone wouldn't tell.
func takeOver(ctx context.Context, tx pgx.Tx, now Edit) error {
	if who, err := PersonBehind(ctx, tx, now.By); err != nil || who == nil {
		return err
	}
	type former struct {
		ID int64
		By actor.Actor
	}
	rows, err := tx.Query(ctx, "SELECT id, replaced_by FROM former_rules WHERE policy = $1 AND scope IS NOT NULL AND taken_over IS NULL", now.Policy)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[former])
	if err != nil {
		return err
	}
	for _, f := range list {
		if who, err := PersonBehind(ctx, tx, f.By); err != nil {
			return err
		} else if who != nil {
			continue
		}
		if _, err := tx.Exec(ctx, "UPDATE former_rules SET taken_over = $2 WHERE id = $1", f.ID, now); err != nil {
			return err
		}
	}
	return nil
}
