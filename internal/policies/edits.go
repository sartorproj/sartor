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

// EditsOf returns the edits that can be the cause of a change of w: the last one of each policy in
// matching that does more than to require an approval, that of the override o, which can be nil,
// and what was replaced or removed not long ago. tx is that of Locked.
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
	rows, err := tx.Query(ctx, `SELECT policy, scope, edited_at, edited_by, edited_at > now() - $2::interval, replaced_at, replaced_by, deleted FROM former_rules
		WHERE replaced_at > now() - $2::interval AND (workload IS NULL OR workload = $1) ORDER BY id DESC`, w, editsCount)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var scope *Scope
		var before, after Edit
		var lately bool
		if err := rows.Scan(&before.Policy, &scope, &before.At, &before.By, &lately, &after.At, &after.By, &after.Deleted); err != nil {
			return nil, err
		}
		if scope != nil && !scope.Matches(w) {
			continue
		}
		after.Policy = before.Policy
		add(after)
		if lately {
			add(before)
		}
	}
	return edits, rows.Err()
}

// keepFormer remembers who edited a policy or an override that is replaced or deleted in tx, and
// who does that. It is a policy when scope isn't nil.
func keepFormer(ctx context.Context, tx pgx.Tx, policy string, scope *Scope, w *Workload, was Revision, deleted bool) error {
	if _, err := tx.Exec(ctx, "DELETE FROM former_rules WHERE replaced_at <= now() - $1::interval", editsCount); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO former_rules (policy, scope, workload, edited_at, edited_by, replaced_by, deleted)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, policy, scope, w, was.UpdatedAt, was.UpdatedBy, actor.From(ctx), deleted)
	if err != nil {
		return fmt.Errorf("keeping who changed it: %w", err)
	}
	return nil
}

func (p *Policy) keepFormer(ctx context.Context, tx pgx.Tx, deleted bool) error {
	if !p.Enabled || !p.sizes() {
		return nil
	}
	return keepFormer(ctx, tx, p.Name, &p.Scope, nil, p.Revision, deleted)
}
