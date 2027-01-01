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
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
)

// MaxPolicies is how many there can be.
const MaxPolicies = 500

// What can go wrong besides an InvalidError.
var (
	ErrNotFound         = errors.New("there is no such policy")
	ErrOverrideNotFound = errors.New("the workload has no override")
	ErrTooMany          = fmt.Errorf("there can't be more than %d policies", MaxPolicies)
	ErrRevision         = errors.New("it isn't what it was when it was read")
	ErrNoRevision       = errors.New("it exists already. Send its ETag as If-Match to replace it")
	// ErrOtherClusters means that the policy is also about clusters that the
	// caller has nothing to do with.
	ErrOtherClusters = errors.New("this policy is also about clusters that you have no rights for")
)

// PriorityTakenError means that another policy has the priority.
type PriorityTakenError struct {
	// Policy is its name, or empty if the caller can't see it.
	Policy string
}

func (e *PriorityTakenError) Error() string {
	if e.Policy == "" {
		return "another policy has this priority"
	}
	return fmt.Sprintf("the policy %q has this priority", e.Policy)
}

// Condition says what must be true for something to be saved, so that nobody
// overwrites what they haven't seen.
type Condition struct {
	// Revision is that of what is replaced.
	Revision *int64
	// New means that there is nothing yet.
	New bool
}

// Check returns why it isn't true. current is nil if there is nothing.
func (c Condition) Check(current *Revision) error {
	if c.New && current != nil || c.Revision != nil && (current == nil || current.Number != *c.Revision) {
		return ErrRevision
	}
	return nil
}

// Store has the policies and overrides in the database.
type Store struct{ db *database.DB }

// NewStore returns those in db.
func NewStore(db *database.DB) *Store { return &Store{db: db} }

const (
	revisionColumns = ", revision, created_at, created_by, updated_at, updated_by"
	policyColumns   = "name, priority, description, enabled, scope, mode, preset, settings, guardrails" + revisionColumns
)

func (r *Revision) fields() []any {
	return []any{&r.Number, &r.CreatedAt, &r.CreatedBy, &r.UpdatedAt, &r.UpdatedBy}
}

func (p *Policy) fields() []any {
	return append([]any{&p.Name, &p.Priority, &p.Description, &p.Enabled, &p.Scope, &p.Mode, &p.Preset, &p.Settings, &p.Guardrails},
		p.Revision.fields()...)
}

// All returns every policy, the highest priority first. It is for what Sartor does
// itself, and for the settings of a workload that the caller can see.
func (s *Store) All(ctx context.Context) (list []Policy, err error) {
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var p Policy
		if err := rows.Scan(p.fields()...); err != nil {
			return err
		}
		list = append(list, p)
		return nil
	}, "SELECT "+policyColumns+" FROM policies ORDER BY priority DESC")
	return list, err
}

// List returns the policies, the highest priority first. scope is what the
// caller may see or change, here and in the other methods. The caller sees the policies
// that can apply there, without the names of other clusters and namespaces.
func (s *Store) List(ctx context.Context, scope access.Scope) ([]Policy, error) {
	all, err := s.All(ctx)
	if err != nil {
		return nil, err
	}
	var list []Policy
	for _, p := range all {
		if seen, ok := p.Scope.visible(scope); ok {
			p.Scope = seen
			list = append(list, p)
		}
	}
	return list, nil
}

// Get returns one policy, or ErrNotFound.
func (s *Store) Get(ctx context.Context, scope access.Scope, name string) (p Policy, err error) {
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		p, err = getPolicy(ctx, tx, scope, name)
		return err
	})
	return p, err
}

func getPolicy(ctx context.Context, tx pgx.Tx, scope access.Scope, name string) (p Policy, err error) {
	err = tx.QueryRow(ctx, "SELECT "+policyColumns+" FROM policies WHERE name = $1", name).Scan(p.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	seen, ok := p.Scope.visible(scope)
	if !ok {
		return Policy{}, ErrNotFound
	}
	p.Scope = seen
	return p, nil
}

// changePolicies runs fn in a transaction. Those that change policies wait for each
// other, so that no two get the same name or priority. Reading goes on. now is when it
// was fn's turn, so a later change always has a later time.
func (s *Store) changePolicies(ctx context.Context, fn func(tx pgx.Tx, now time.Time) error) error {
	return s.inTurn(ctx, "policies", fn)
}

func (s *Store) inTurn(ctx context.Context, table string, fn func(tx pgx.Tx, now time.Time) error) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "LOCK TABLE "+table+" IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
			return err
		}
		return fn(tx, now)
	})
}

// Check tells whether the caller could save this policy.
func Check(scope access.Scope, name string, c Content) error {
	if err := c.check(name); err != nil {
		return err
	}
	if !c.Scope.only(scope) {
		return invalidf("your rights are limited to some clusters, so each item of scope.include must name clusters, and no others")
	}
	return nil
}

// Put creates or replaces the policy with this name. To replace it, the condition
// needs its revision. Putting the same again needs none. It changes nothing, except that a
// person who is known then counts as the last editor in place of somebody unknown.
func (s *Store) Put(ctx context.Context, scope access.Scope, name string, condition Condition, c Content) (p Policy, created bool, err error) {
	if err := Check(scope, name, c); err != nil {
		return Policy{}, false, err
	}
	err = s.changePolicies(ctx, func(tx pgx.Tx, now time.Time) error {
		old, err := getPolicy(ctx, tx, access.Everything(), name)
		if created = errors.Is(err, ErrNotFound); err != nil && !created {
			return err
		}
		var current *Revision
		if !created {
			current = &old.Revision
			if !old.Scope.only(scope) {
				return ErrOtherClusters
			}
		}
		if err := condition.Check(current); err != nil {
			return err
		}
		differs := changed(old.Content, c)
		if !created && len(differs) == 0 {
			if answers, err := answersFor(ctx, tx, &old.Revision); err != nil || !answers {
				p = old
				return err
			}
		} else if !created && condition.Revision == nil {
			return ErrNoRevision
		}
		if err := checkPriority(ctx, tx, scope, name, c.Priority); err != nil {
			return err
		}
		if created {
			var count int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM policies").Scan(&count); err != nil {
				return err
			}
			if count >= MaxPolicies {
				return ErrTooMany
			}
		}
		action := audit.PolicyUpdate
		query := `UPDATE policies SET priority = $2, description = $3, enabled = $4, scope = $5, mode = $6, preset = $7, settings = $8,
			guardrails = $9, revision = nextval(pg_get_serial_sequence('policies', 'revision')), updated_at = $11, updated_by = $10
			WHERE name = $1 RETURNING ` + policyColumns
		if created {
			action = audit.PolicyCreate
			query = `INSERT INTO policies (name, priority, description, enabled, scope, mode, preset, settings, guardrails, created_by, updated_by, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10, $11, $11) RETURNING ` + policyColumns
		}
		err = tx.QueryRow(ctx, query, name, c.Priority, c.Description, c.Enabled, c.Scope, c.Mode, c.Preset, c.Settings, c.Guardrails,
			actor.From(ctx), now).Scan(p.fields()...)
		if err != nil {
			return err
		}
		edit := Edit{Policy: name, At: now, By: actor.From(ctx)}
		if err := takeOver(ctx, tx, edit); err != nil {
			return err
		}
		if created {
			return audit.Record(ctx, tx, p.event(action, nil))
		}
		if err := old.keepFormer(ctx, tx, edit); err != nil {
			return err
		}
		e := p.event(action, differs)
		e.Changes = audit.Compare(audit.Fields(old.Content), audit.Fields(c))
		return audit.Record(ctx, tx, e)
	})
	if err != nil {
		return Policy{}, false, err
	}
	return p, created, nil
}

func checkPriority(ctx context.Context, tx pgx.Tx, scope access.Scope, name string, priority int32) error {
	var other string
	err := tx.QueryRow(ctx, "SELECT name FROM policies WHERE priority = $1 AND name <> $2", priority, name).Scan(&other)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := getPolicy(ctx, tx, scope, other); errors.Is(err, ErrNotFound) {
		other = ""
	} else if err != nil {
		return err
	}
	return &PriorityTakenError{Policy: other}
}

// Replaced returns all policies as they would be if the caller put c under this name,
// or deleted that policy if c is nil.
func (s *Store) Replaced(ctx context.Context, scope access.Scope, name string, c *Content) (before, after []Policy, err error) {
	if c != nil {
		if err := Check(scope, name, *c); err != nil {
			return nil, nil, err
		}
	}
	if before, err = s.All(ctx); err != nil {
		return nil, nil, err
	}
	found := false
	for _, p := range before {
		_, seen := p.Scope.visible(scope)
		switch {
		case p.Name != name:
			after = append(after, p)
			if c != nil && p.Priority == c.Priority {
				if !seen {
					return nil, nil, &PriorityTakenError{}
				}
				return nil, nil, &PriorityTakenError{Policy: p.Name}
			}
		case !p.Scope.only(scope) && (seen || c != nil):
			return nil, nil, ErrOtherClusters
		default:
			found = seen
		}
	}
	if c == nil {
		if !found {
			return nil, nil, ErrNotFound
		}
		return before, after, nil
	}
	return before, append(after, Policy{Name: name, Content: *c}), nil
}

func (p Policy) event(action audit.Action, changed []string) audit.Event {
	details := map[string]any{
		"priority": p.Priority, "enabled": p.Enabled, "scope": p.Scope, "settings": p.Settings, "guardrails": p.Guardrails,
	}
	for name, value := range map[string]string{"mode": string(p.Mode), "preset": p.Preset} {
		if value != "" {
			details[name] = value
		}
	}
	return audit.Event{Action: action, Object: audit.Object{Type: audit.TypePolicy, Name: p.Name}, Details: withChanged(details, changed)}
}

func withChanged(details map[string]any, changed []string) map[string]any {
	if len(changed) > 0 {
		details["changed"] = changed
	}
	return details
}

// Delete removes a policy. If revision isn't nil, it only removes that one.
func (s *Store) Delete(ctx context.Context, scope access.Scope, name string, revision *int64) error {
	return s.changePolicies(ctx, func(tx pgx.Tx, now time.Time) error {
		if _, err := getPolicy(ctx, tx, scope, name); err != nil {
			return err
		}
		p, err := getPolicy(ctx, tx, access.Everything(), name)
		switch {
		case err != nil:
			return err
		case !p.Scope.only(scope):
			return ErrOtherClusters
		case revision != nil && *revision != p.Revision.Number:
			return ErrRevision
		}
		if _, err := tx.Exec(ctx, "DELETE FROM policies WHERE name = $1", name); err != nil {
			return err
		}
		edit := Edit{Policy: name, Deleted: true, At: now, By: actor.From(ctx)}
		if err := takeOver(ctx, tx, edit); err != nil {
			return err
		}
		if err := p.keepFormer(ctx, tx, edit); err != nil {
			return err
		}
		return audit.Record(ctx, tx, p.event(audit.PolicyDelete, nil))
	})
}

const (
	workloadColumns = "cluster, namespace, kind, name, component, api_group"
	overrideColumns = workloadColumns + ", reason, paused, settings, write_back" + revisionColumns
	thisWorkload    = "(" + workloadColumns + ") = ($1, $2, $3, $4, $5, $6)"
)

func (o *Override) fields() []any {
	w := &o.Workload
	return append([]any{&w.Cluster, &w.Namespace, &w.Kind, &w.Name, &w.Component, &w.Group, &o.Reason, &o.Paused, &o.Settings, &o.WriteBack},
		o.Revision.fields()...)
}

func key(w Workload) []any {
	return []any{w.Cluster, w.Namespace, w.Kind, w.Name, w.Component, w.Group}
}

// OverrideQuery selects overrides in Scope. Nil selects all.
type OverrideQuery struct {
	Scope      access.Scope
	Kind, Name *string
	// After is the last workload of the page before.
	After *Workload
	// Limit is 0 for all.
	Limit int
}

// Overrides returns the overrides by workload.
func (s *Store) Overrides(ctx context.Context, q OverrideQuery) (list []Override, err error) {
	var after Workload
	if q.After != nil {
		after = *q.After
	}
	var limit *int
	if q.Limit > 0 {
		limit = &q.Limit
	}
	args := append(key(after), q.After == nil, q.Kind, q.Name, limit)
	where := q.Scope.SQL("cluster", "namespace", func(arg any) string {
		args = append(args, arg)
		return fmt.Sprintf("$%d", len(args))
	})
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var o Override
		if err := rows.Scan(o.fields()...); err != nil {
			return err
		}
		list = append(list, o)
		return nil
	}, "SELECT "+overrideColumns+" FROM workload_overrides WHERE ($7 OR ("+workloadColumns+`) > ($1, $2, $3, $4, $5, $6))
		AND ($8::text IS NULL OR kind = $8) AND ($9::text IS NULL OR name = $9) AND `+where+" ORDER BY "+workloadColumns+" LIMIT $10", args...)
	return list, err
}

// Override returns that of a workload, or ErrOverrideNotFound.
func (s *Store) Override(ctx context.Context, w Workload) (o Override, err error) {
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		o, err = getOverride(ctx, tx, w)
		return err
	})
	return o, err
}

func getOverride(ctx context.Context, tx pgx.Tx, w Workload) (o Override, err error) {
	err = tx.QueryRow(ctx, "SELECT "+overrideColumns+" FROM workload_overrides WHERE "+thisWorkload, key(w)...).Scan(o.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrOverrideNotFound
	}
	return o, err
}

func (s *Store) changeOverrides(ctx context.Context, fn func(tx pgx.Tx, now time.Time) error) error {
	return s.inTurn(ctx, "workload_overrides", fn)
}

// PutOverride creates or replaces the override of a workload, as Put does with a
// policy.
func (s *Store) PutOverride(ctx context.Context, w Workload, condition Condition, c OverrideContent) (o Override, created bool, err error) {
	if err := c.Check(); err != nil {
		return Override{}, false, err
	}
	err = s.changeOverrides(ctx, func(tx pgx.Tx, now time.Time) error {
		old, err := getOverride(ctx, tx, w)
		if created = errors.Is(err, ErrOverrideNotFound); err != nil && !created {
			return err
		}
		var current *Revision
		if !created {
			current = &old.Revision
		}
		if err := condition.Check(current); err != nil {
			return err
		}
		differs := changed(old.OverrideContent, c)
		if !created && len(differs) == 0 {
			if answers, err := answersFor(ctx, tx, &old.Revision); err != nil || !answers {
				o = old
				return err
			}
		} else if !created && condition.Revision == nil {
			return ErrNoRevision
		}
		action := audit.OverrideUpdate
		query := `UPDATE workload_overrides SET reason = $7, paused = $8, settings = $9, write_back = $10,
			revision = nextval(pg_get_serial_sequence('workload_overrides', 'revision')), updated_at = $12, updated_by = $11
			WHERE ` + thisWorkload + " RETURNING " + overrideColumns
		if created {
			action, differs = audit.OverrideCreate, nil
			query = "INSERT INTO workload_overrides (" + workloadColumns + `, reason, paused, settings, write_back, created_by, updated_by, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11, $12, $12) RETURNING ` + overrideColumns
		}
		args := slices.Concat(key(w), []any{c.Reason, c.Paused, c.Settings, c.WriteBack, actor.From(ctx), now})
		if err := tx.QueryRow(ctx, query, args...).Scan(o.fields()...); err != nil {
			return err
		}
		e := o.event(action, differs)
		if !created {
			if err := keepFormer(ctx, tx, nil, &w, old.Revision, Edit{At: now, By: actor.From(ctx)}); err != nil {
				return err
			}
			e.Changes = audit.Compare(audit.Fields(old.OverrideContent), audit.Fields(c))
		}
		return audit.Record(ctx, tx, e)
	})
	if err != nil {
		return Override{}, false, err
	}
	return o, created, nil
}

func (o Override) event(action audit.Action, changed []string) audit.Event {
	w := o.Workload
	details := map[string]any{"paused": o.Paused, "settings": o.Settings}
	if o.Reason != "" {
		details["reason"] = o.Reason
	}
	if o.WriteBack != nil {
		details["writeBack"] = o.WriteBack
	}
	return audit.Event{Action: action, Object: audit.Object{
		Type: audit.TypeWorkload, Cluster: w.Cluster, Namespace: w.Namespace, Group: w.Group, Kind: w.Kind, Name: w.Name, Component: w.Component,
	}, Details: withChanged(details, changed)}
}

// DeleteOverride removes the override of a workload. If revision isn't nil, it only
// removes that one.
func (s *Store) DeleteOverride(ctx context.Context, w Workload, revision *int64) error {
	return s.changeOverrides(ctx, func(tx pgx.Tx, now time.Time) error {
		o, err := getOverride(ctx, tx, w)
		if err != nil {
			return err
		}
		if revision != nil && *revision != o.Revision.Number {
			return ErrRevision
		}
		if _, err := tx.Exec(ctx, "DELETE FROM workload_overrides WHERE "+thisWorkload, key(w)...); err != nil {
			return err
		}
		if err := keepFormer(ctx, tx, nil, &w, o.Revision, Edit{Deleted: true, At: now, By: actor.From(ctx)}); err != nil {
			return err
		}
		return audit.Record(ctx, tx, o.event(audit.OverrideDelete, nil))
	})
}
