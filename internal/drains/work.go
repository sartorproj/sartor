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

package drains

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agent/drain"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/incluster"
)

const (
	// PlanAgain is how often a plan that waits is compared with the cluster, and how often a new
	// one is looked for.
	PlanAgain = 10 * time.Minute
	// failedAgain is when the agent is asked again that didn't answer.
	failedAgain = time.Minute
	// AskAgain is when it is asked again to start or stop a drain.
	AskAgain = 30 * time.Second

	// notAgain is how long Sartor doesn't propose a node again that somebody has decided against,
	// and failedNotAgain one that wasn't removed.
	notAgain       = 7 * 24 * time.Hour
	failedNotAgain = 24 * time.Hour

	// settling is how long the agent can need until its reports have a drain that it has taken.
	settling = 2 * time.Minute

	// keepPlans is how long plans are kept that nobody executed, and keepDrains the others.
	keepPlans  = 30 * 24 * time.Hour
	keepDrains = 365 * 24 * time.Hour
)

// Ask is what has to be asked of the agent of a cluster next.
type Ask struct {
	Settings Settings
	// Search is true when it has to find a node, and Skip has those that it leaves out. With Wanted,
	// it has to plan for that one.
	Search bool
	Skip   []string
	Wanted *Wanted
	// Check is a plan that has to be made again, Start a drain that it should start, and Stop one
	// that it should end.
	Check, Start, Stop *Drain
}

// Next decides what comes next for a cluster whose agent is connected. No other server gets the
// same answer for a while. It is nil when nothing has to be done. Without change, no drain starts,
// because the server may not change anything in a cluster.
func (s *Store) Next(ctx context.Context, cluster string, change bool) (*Ask, error) {
	// Most of the time there is nothing to do.
	var due bool
	err := s.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&due) }, `SELECT EXISTS (
			SELECT FROM drain_settings s JOIN clusters c ON c.id = s.cluster_id WHERE c.name = $1 AND (s.mode <> 'off' AND (s.plan_at <= now() OR s.wanted_node <> '')
				OR EXISTS (SELECT FROM node_drains d WHERE d.cluster_id = c.id AND d.state <> 'ended')))`, cluster)
	if err != nil || !due {
		return nil, err
	}
	brakes, err := incluster.Brakes(ctx, s.DB, cluster)
	if err != nil {
		return nil, err
	}
	var ask *Ask
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		ask = nil
		id, settings, err := lock(ctx, tx, cluster)
		if err != nil {
			return err
		}
		d, err := open(ctx, tx, id)
		if err != nil {
			return err
		}
		next := &Ask{Settings: settings}
		if d == nil || d.State == Planned {
			if next.Wanted, err = wanted(ctx, tx, id); err != nil {
				return err
			}
		}
		switch {
		case settings.Mode == Off && (d == nil || d.State == Planned):
			return nil
		case next.Wanted != nil:
			next.Search = true
			ask, err = next, claim(ctx, tx, id)
			return err
		case d == nil:
			return s.nextSearch(ctx, tx, id, cluster, brakes, next, &ask)
		case d.State == Planned:
			return s.nextPlanned(ctx, tx, d, brakes, change, next, &ask)
		}
		if hold := heldByBrake(brakes, d.Plan); hold != nil && d.StopAt == nil {
			if err := d.stop(bySartor(ctx), tx, actor.From(context.Background()), hold.Message); err != nil {
				return err
			}
			now := time.Now()
			d.StopAt, d.StopMessage = &now, hold.Message
		}
		if d.StopAt == nil && d.State == Running {
			return nil
		}
		tag, err := tx.Exec(ctx, "UPDATE node_drains SET try_at = now() + $2::interval WHERE id = $1 AND try_at <= now()", d.ID, AskAgain)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		ask = next
		if d.StopAt != nil {
			next.Stop = d
			return nil
		}
		next.Start = d
		_, err = tx.Exec(ctx, "UPDATE node_drains SET sent_at = now() WHERE id = $1", d.ID)
		return err
	})
	return ask, err
}

func (s *Store) nextSearch(ctx context.Context, tx pgx.Tx, id int64, cluster string, brakes []incluster.Brake, next *Ask, ask **Ask) error {
	hold, err := heldByHistory(ctx, tx, cluster, next.Settings)
	if err != nil || hold != nil || heldByBrake(brakes, nil) != nil {
		return err
	}
	tag, err := tx.Exec(ctx, "UPDATE drain_settings SET plan_at = now() + $2::interval WHERE cluster_id = $1 AND plan_at <= now()", id, failedAgain)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT node FROM node_drains WHERE cluster_id = $1 AND (
			result = 'rejected' AND ended_at > now() - $2::interval
			OR result IN ('rolledBack', 'left', 'unknown') AND ended_at > now() - $3::interval) ORDER BY node`, id, notAgain, failedNotAgain)
	if err != nil {
		return err
	}
	if next.Skip, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return err
	}
	next.Search, *ask = true, next
	return nil
}

func (s *Store) nextPlanned(ctx context.Context, tx pgx.Tx, d *Drain, brakes []incluster.Brake, change bool, next *Ask, ask **Ask) error {
	r := d.Approval
	if over, err := s.over(ctx, tx, d); err != nil || over {
		return err
	}
	if r != nil && r.State == approval.Approved {
		hold, err := heldByHistory(ctx, tx, d.Cluster, next.Settings)
		if err != nil || hold != nil || !change || heldByBrake(brakes, d.Plan) != nil {
			return err // It waits for that as long as the approval counts.
		}
		if err := r.UseDrain(ctx, tx); err != nil {
			return err
		}
		d.State, d.StartBefore = Starting, &r.ExpiresAt
		_, err = tx.Exec(ctx, `UPDATE node_drains SET state = 'starting', start_before = $2, sent_at = now(), try_at = now() + $3::interval WHERE id = $1`,
			d.ID, r.ExpiresAt, AskAgain)
		if err != nil {
			return err
		}
		next.Start, *ask = d, next
		return d.record(ctx, tx, audit.Event{Actor: *r.DecidedBy, Action: audit.DrainStarting, Result: audit.Started,
			Details: map[string]any{"digest": r.Digest, "approvedBy": r.DecidedBy, "evicts": len(d.Plan.Evict)}})
	}
	tag, err := tx.Exec(ctx, "UPDATE node_drains SET try_at = now() + $2::interval WHERE id = $1 AND try_at <= now() AND checked_at <= now() - $3::interval",
		d.ID, failedAgain, PlanAgain)
	if err == nil && tag.RowsAffected() > 0 {
		next.Check, *ask = d, next
	}
	return err
}

// over ends a plan whose request is over, or that somebody can't approve any more who did.
func (s *Store) over(ctx context.Context, tx pgx.Tx, d *Drain) (bool, error) {
	if d.DryRun {
		return false, nil
	}
	if d.Approval == nil || !d.Approval.Open() {
		return true, d.withdraw(ctx, tx, ResultWithdrawn, approval.Ended, "The request for an approval has ended")
	}
	if s.People == nil {
		return true, d.withdraw(ctx, tx, ResultWithdrawn, approval.Ended, ErrNobodyApproves.Error())
	}
	err := d.Approval.CheckDrain(ctx, tx, s.People)
	var unusable *approval.Unusable
	if errors.As(err, &unusable) {
		return true, d.withdraw(ctx, tx, ResultWithdrawn, unusable.State, unusable.Message)
	}
	return false, err
}

// Sweep ends the plans whose approval is over, also of clusters whose agent is away, and removes
// what is old.
func (s *Store) Sweep(ctx context.Context) error {
	var ids, names []string
	err := s.DB.Query(ctx, func(rows pgx.Rows) error {
		var id, name string
		err := rows.Scan(&id, &name)
		ids, names = append(ids, id), append(names, name)
		return err
	}, `SELECT d.id, c.name FROM node_drains d JOIN clusters c ON c.id = d.cluster_id WHERE d.state = 'planned' AND NOT d.dry_run AND NOT EXISTS (
			SELECT FROM approvals a WHERE a.change_id = d.id AND a.state IN ('pending', 'approved') AND a.expires_at > now()
				AND (a.state = 'pending' OR (a.decided_at <= (SELECT approvals_ended_at FROM sign_in)) IS NOT TRUE))`)
	if err != nil {
		return err
	}
	for i, id := range ids {
		one := s.withOpen(ctx, names[i], id, func(tx pgx.Tx, d *Drain, _ Settings) error {
			if d.State != Planned {
				return nil
			}
			_, err := s.over(ctx, tx, d)
			return err
		})
		if !errors.Is(one, ErrEnded) && !errors.Is(one, incluster.ErrNoCluster) {
			err = errors.Join(err, one)
		}
	}
	_, old := s.DB.Exec(ctx, `WITH old AS (
			DELETE FROM node_drains WHERE ended_at < now() - CASE WHEN progress IS NULL THEN $1::interval ELSE $2::interval END RETURNING id
		) DELETE FROM approvals WHERE cluster_id IS NOT NULL AND change_id IN (SELECT id FROM old)`, keepPlans, keepDrains)
	return errors.Join(err, old)
}

// Found keeps the answer of the agent to a search, whose plan gets to be the next one. prices are
// those of the nodes.
func (s *Store) Found(ctx context.Context, cluster string, asked Settings, a *consolidation.DrainAnswer, prices map[string]*consolidation.NodePrice) error {
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		id, settings, err := lock(ctx, tx, cluster)
		if err != nil || !settings.SettledAt.Equal(asked.SettledAt) {
			return err // Somebody has changed the settings, so it is asked again.
		}
		kept := *a
		kept.Plan = nil
		answer, err := json.Marshal(kept)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE drain_settings SET planned_at = now(), plan_at = now() + $2::interval, answer = $3::jsonb, error = '' WHERE cluster_id = $1",
			id, PlanAgain, string(answer))
		if err != nil || a.Plan == nil {
			return err
		}
		d, err := open(ctx, tx, id)
		if err != nil || d != nil {
			return err
		}
		return s.add(ctx, tx, id, cluster, settings, a.Plan, prices[a.Plan.Node], nil)
	})
}

// add makes p the plan of the cluster, and asks for an approval if it can be executed.
func (s *Store) add(
	ctx context.Context, tx pgx.Tx, cluster int64, name string, settings Settings, p *consolidation.DrainPlan, price *consolidation.NodePrice, by *actor.Actor,
) error {
	d := &Drain{ID: newID(), Cluster: name, Node: p.Node, State: Planned, DryRun: settings.Mode != On, Plan: p, Price: price, By: by}
	blocked := len(p.Blockers) > 0
	if blocked {
		d.State, d.DryRun = Ended, true
		d.Result, d.Message = ResultBlocked, "Something keeps the node"
	}
	var values [3][]byte
	for i, v := range []any{p, price, by} {
		if i > 0 && reflect.ValueOf(v).IsNil() {
			continue
		}
		var err error
		if values[i], err = json.Marshal(v); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO node_drains (id, cluster_id, node, state, dry_run, plan, price, requested_by, result, message, ended_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, CASE WHEN $4 = 'ended' THEN now() END)`,
		d.ID, cluster, d.Node, d.State, d.DryRun, values[0], values[1], values[2], d.Result, d.Message)
	if err != nil || d.DryRun {
		return err
	}
	var requesters approval.Requesters
	if by != nil {
		if requesters, err = approval.RequestersOf(ctx, tx, *by, nil); err != nil {
			return err
		}
	}
	return s.ask(ctx, tx, d, settings, requesters)
}

func (s *Store) ask(ctx context.Context, tx pgx.Tx, d *Drain, settings Settings, by approval.Requesters) (err error) {
	d.Approval, err = approval.AskDrain(bySartor(ctx), tx, d.Cluster, approval.Drain{
		ID: d.ID, Node: d.Node, ReadyTimeout: settings.ReadyTimeout, RemovalTimeout: settings.RemovalTimeout,
	}, d.Plan, by, settings.AllowSelf)
	return err
}

// BusyError means that the cluster has another drain that can't make room.
type BusyError struct{ Node string }

func (e *BusyError) Error() string {
	return "the node " + e.Node + " comes first: only one node of a cluster is emptied at a time"
}

// ErrOff means that nobody has turned this on for the cluster.
var ErrOff = errors.New("somebody has to turn this on for the cluster first")

// Wanted is a node that somebody wants a plan for.
type Wanted struct {
	Node string
	By   actor.Actor
}

// wanted returns what somebody asked for, if the agent hasn't been asked lately.
func wanted(ctx context.Context, tx pgx.Tx, cluster int64) (*Wanted, error) {
	var w Wanted
	err := tx.QueryRow(ctx, `SELECT wanted_node, wanted_by FROM drain_settings
		WHERE cluster_id = $1 AND wanted_node <> '' AND (wanted_try_at IS NULL OR wanted_try_at <= now())`, cluster).Scan(&w.Node, &w.By)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &w, err
}

func claim(ctx context.Context, tx pgx.Tx, cluster int64) error {
	_, err := tx.Exec(ctx, "UPDATE drain_settings SET wanted_try_at = now() + $2::interval WHERE cluster_id = $1", cluster, failedAgain)
	return err
}

// Request wants a plan for a node. The server that the agent is connected to asks it in a moment.
func (s *Store) Request(ctx context.Context, cluster string, w Wanted) error {
	by, err := json.Marshal(w.By)
	if err != nil {
		return err
	}
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		id, settings, err := lock(ctx, tx, cluster)
		if err != nil {
			return err
		}
		if settings.Mode == Off {
			return ErrOff
		}
		d, err := open(ctx, tx, id)
		if err != nil {
			return err
		}
		if d.busy() {
			return &BusyError{d.Node}
		}
		_, err = tx.Exec(ctx, "UPDATE drain_settings SET wanted_node = $2, wanted_by = $3::jsonb, wanted_try_at = NULL, error = '' WHERE cluster_id = $1", id, w.Node, string(by))
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{Actor: w.By, Action: audit.DrainRequest,
			Object: audit.Object{Type: audit.TypeNode, Cluster: cluster, Kind: "Node", Name: w.Node}, Details: map[string]any{fieldMode: settings.Mode}})
	})
}

// busy tells whether d can't make room for another plan.
func (d *Drain) busy() bool {
	return d != nil && (d.State != Planned || d.Approval != nil && d.Approval.State == approval.Approved)
}

// Answered makes p the plan of the cluster, because of w, or keeps what is in the way. It takes the
// place of a plan that nobody has approved. p is nil when there is no such node.
func (s *Store) Answered(ctx context.Context, cluster string, w Wanted, p *consolidation.DrainPlan, price *consolidation.NodePrice) error {
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		id, settings, err := lock(ctx, tx, cluster)
		if err != nil || settings.Mode == Off {
			return err
		}
		tag, err := tx.Exec(ctx, "UPDATE drain_settings SET wanted_node = '', wanted_by = NULL, wanted_try_at = NULL, error = '' WHERE cluster_id = $1 AND wanted_node = $2", id, w.Node)
		if err != nil || tag.RowsAffected() == 0 {
			return err // Somebody wants something else by now.
		}
		fail := func(why string) error {
			_, err := tx.Exec(ctx, "UPDATE drain_settings SET error = $2 WHERE cluster_id = $1", id, why)
			return err
		}
		if p == nil {
			return fail("There is no node with the name " + w.Node)
		}
		last, err := open(ctx, tx, id)
		switch {
		case err != nil:
			return err
		case last.busy():
			return fail((&BusyError{last.Node}).Error())
		case last != nil && len(p.Blockers) == 0:
			if err := last.withdraw(ctx, tx, ResultWithdrawn, approval.Ended, w.By.Name+" asked for the node "+p.Node+" instead"); err != nil {
				return err
			}
		}
		return s.add(ctx, tx, id, cluster, settings, p, price, &w.By)
	})
}

// Checked keeps the plan p that the agent has made again for d, or nil when the node is gone.
// Whoever looks at a plan that is another one now has to approve that.
func (s *Store) Checked(ctx context.Context, d *Drain, p *consolidation.DrainPlan) error {
	err := s.withOpen(ctx, d.Cluster, d.ID, func(tx pgx.Tx, now *Drain, settings Settings) error {
		switch {
		case now.State != Planned || now.Approval != nil && now.Approval.State == approval.Approved:
			return nil // The agent compares it anyway.
		case p == nil:
			return now.withdraw(ctx, tx, ResultWithdrawn, approval.Ended, "The node is gone")
		case len(p.Blockers) > 0:
			return now.withdraw(ctx, tx, ResultWithdrawn, approval.Ended, "Something keeps the node now: "+p.Blockers[0].Message)
		}
		plan, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE node_drains SET plan = $2, checked_at = now(), error = '' WHERE id = $1", d.ID, plan); err != nil {
			return err
		}
		if now.DryRun || p.Digest() == now.Plan.Digest() {
			return nil
		}
		by := now.Approval.Requesters
		if err := now.Approval.EndDrain(bySartor(ctx), tx, approval.Unusable{State: approval.Ended, Message: "Other pods run on the node now"}); err != nil {
			return err
		}
		now.Plan = p
		return s.ask(ctx, tx, now, settings, by)
	})
	if errors.Is(err, ErrEnded) {
		return nil
	}
	return err
}

// Failed keeps why the agent couldn't be asked, d is the drain that it was about or nil for a search.
func (s *Store) Failed(ctx context.Context, cluster string, d *Drain, why string) error {
	if d == nil {
		_, err := s.DB.Exec(ctx, "UPDATE drain_settings SET error = $2 WHERE cluster_id = (SELECT id FROM clusters WHERE name = $1)", cluster, why)
		return err
	}
	_, err := s.DB.Exec(ctx, "UPDATE node_drains SET error = $2 WHERE id = $1 AND state <> 'ended'", d.ID, why)
	return err
}

// Started keeps the answer of the agent to the start of d, refused is "" for yes.
func (s *Store) Started(ctx context.Context, d *Drain, refused string) error {
	return s.answered(ctx, d, func(tx pgx.Tx, now *Drain) error {
		switch {
		case now.State != Starting:
			return nil // Its report was faster.
		case refused != "":
			return now.end(ctx, tx, ResultRefused, "", refused)
		}
		_, err := tx.Exec(ctx, "UPDATE node_drains SET state = 'running', sent_at = now(), error = '' WHERE id = $1", now.ID)
		return err
	})
}

// Stopped keeps the answer of the agent to the end of d. An agent that doesn't know it may still
// be about to take it, so that only counts a while after it was last asked to start it.
func (s *Store) Stopped(ctx context.Context, d *Drain, refused string) error {
	return s.answered(ctx, d, func(tx pgx.Tx, now *Drain) error {
		if refused == "" {
			_, err := tx.Exec(ctx, "UPDATE node_drains SET error = '' WHERE id = $1", now.ID)
			return err
		}
		var long bool
		if err := tx.QueryRow(ctx, "SELECT sent_at < now() - $2::interval FROM node_drains WHERE id = $1", now.ID, settling).Scan(&long); err != nil {
			return err
		}
		if !long {
			return nil
		}
		if now.State == Starting {
			return now.end(ctx, tx, drain.NotStarted, drain.Stopped, now.StopMessage)
		}
		return now.end(ctx, tx, ResultUnknown, "", unknownMessage)
	})
}

func (s *Store) answered(ctx context.Context, d *Drain, fn func(pgx.Tx, *Drain) error) error {
	err := s.withOpen(ctx, d.Cluster, d.ID, func(tx pgx.Tx, now *Drain, _ Settings) error { return fn(tx, now) })
	if errors.Is(err, ErrEnded) {
		return nil
	}
	return err
}

const unknownMessage = "The agent doesn't know this drain any more, so nobody knows how it ended. Look at the node: when it is still cordoned and " +
	"has the label " + drain.NodeLabel + ", the agent uncordons it."

// Report keeps what the agent of a cluster says about its drains. Those that this server doesn't
// know are of another one.
func (s *Store) Report(ctx context.Context, tx pgx.Tx, cluster int64, m *agentv1.DrainReport) error {
	d, err := openFor(ctx, tx, cluster)
	if err != nil || d == nil || d.State == Planned {
		return err
	}
	for _, one := range m.GetDrains() {
		if one.GetDrain() == d.ID {
			return d.report(ctx, tx, drain.RecordOf(one))
		}
	}
	if d.State == Starting {
		return nil // It is asked again.
	}
	var long bool
	if err := tx.QueryRow(ctx, "SELECT sent_at < now() - $2::interval FROM node_drains WHERE id = $1", d.ID, settling).Scan(&long); err != nil || !long {
		return err
	}
	return d.end(ctx, tx, ResultUnknown, "", unknownMessage)
}

// openFor is open, in the same order of locks as the rest.
func openFor(ctx context.Context, tx pgx.Tx, cluster int64) (*Drain, error) {
	if _, err := tx.Exec(ctx, "SELECT FROM clusters WHERE id = $1 FOR NO KEY UPDATE", cluster); err != nil {
		return nil, err
	}
	return open(ctx, tx, cluster)
}

func (d *Drain) report(ctx context.Context, tx pgx.Tx, now drain.Record) error {
	last := d.Progress
	// The clock of an agent that took over can be behind, so an end always counts.
	if last != nil && now.Phase != drain.Ended && now.UpdatedAt.Before(last.UpdatedAt) {
		return nil
	}
	if len(now.Pods) == 0 && last != nil {
		now.Pods = last.Pods
	}
	content, err := json.Marshal(now)
	if err != nil {
		return err
	}
	d.Progress = &now
	if _, err := tx.Exec(ctx, "UPDATE node_drains SET state = 'running', progress = $2, error = '' WHERE id = $1", d.ID, content); err != nil {
		return err
	}
	d.State = Running
	if now.CordonedAt != nil && (last == nil || last.CordonedAt == nil) {
		err := d.record(bySartor(ctx), tx, audit.Event{Action: audit.DrainStarted, Details: map[string]any{"evicts": len(d.Plan.Evict)}})
		if err != nil {
			return err
		}
	}
	if now.Phase != drain.Ended {
		return nil
	}
	return d.end(ctx, tx, now.Result, now.Reason, now.Message)
}
