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

// Package drains keeps what people allow for the nodes of a cluster, which nodes Sartor wants to
// empty, and what became of that. The agent does it, see internal/agent/drain.
package drains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agent/drain"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/incluster"
)

// Mode is what Sartor does with the nodes of a cluster.
type Mode string

// The modes.
const (
	// Off means that nothing is planned.
	Off Mode = "off"
	// DryRun means that plans are only shown.
	DryRun Mode = "dryRun"
	// On means that a plan is executed after somebody approved it.
	On Mode = "on"
)

// Settings are what people allow in a cluster.
type Settings struct {
	Mode                         Mode
	MaxPerDay                    int
	ReadyTimeout, RemovalTimeout time.Duration
	// AllowSelf lets those who asked for a plan approve it.
	AllowSelf bool
	// By and SettledAt are of the last time that somebody saved them, and empty before.
	By        *actor.Actor
	SettledAt time.Time
}

// These are in the details of events, and fieldMode also is a field in the API.
const (
	fieldMode     = "mode"
	detailMessage = "message"
)

// Defaults are the settings of a cluster without any.
func Defaults() Settings {
	return Settings{Mode: Off, MaxPerDay: 3, ReadyTimeout: 5 * time.Minute, RemovalTimeout: 30 * time.Minute}
}

// Check finds what the agent would refuse. field is the name in the API.
func (s Settings) Check() (field, problem string) {
	switch {
	case !slices.Contains([]Mode{Off, DryRun, On}, s.Mode):
		return fieldMode, "use off, dryRun or on"
	case s.MaxPerDay < 1 || s.MaxPerDay > drain.MaxPerDay:
		return "maxNodesPerDay", fmt.Sprintf("use 1 to %d", drain.MaxPerDay)
	case s.ReadyTimeout < drain.MinReadyTimeout || s.ReadyTimeout > drain.MaxReadyTimeout:
		return "readyTimeoutSeconds", fmt.Sprintf("use %d to %d", int(drain.MinReadyTimeout.Seconds()), int(drain.MaxReadyTimeout.Seconds()))
	case s.RemovalTimeout < drain.MinRemovalTimeout || s.RemovalTimeout > drain.MaxRemovalTimeout:
		return "removalTimeoutSeconds", fmt.Sprintf("use %d to %d", int(drain.MinRemovalTimeout.Seconds()), int(drain.MaxRemovalTimeout.Seconds()))
	}
	return "", ""
}

// Search is what the agent said when it was last asked for a node that can go.
type Search struct {
	// At is zero when it wasn't asked yet.
	At      time.Time
	Nodes   int
	Blocked []*consolidation.DrainPlan
	// Error is why there is no answer.
	Error string
	// Wanted is the node that somebody has asked for and that the agent is about to plan for.
	Wanted string
}

// State is how far a drain is.
type State string

// The states. Only one drain of a cluster isn't Ended.
const (
	// Planned can wait for an approval.
	Planned State = "planned"
	// Starting means that somebody has approved it, and that the agent may have it.
	Starting State = "starting"
	Running  State = "running"
	Ended    State = "ended"
)

// The results besides those of the agent.
const (
	// ResultWithdrawn means that the plan was never executed.
	ResultWithdrawn drain.Result = "withdrawn"
	// ResultRejected means that somebody decided against it.
	ResultRejected drain.Result = "rejected"
	// ResultBlocked is for a node that somebody asked for and that can't go.
	ResultBlocked drain.Result = "blocked"
	// ResultRefused means that the agent didn't take it.
	ResultRefused drain.Result = "refused"
	// ResultUnknown means that the agent doesn't know it any more.
	ResultUnknown drain.Result = "unknown"
)

// Drain is a plan for a node, and what became of it.
type Drain struct {
	ID      string
	Cluster string
	Node    string
	State   State
	// DryRun plans are never executed.
	DryRun bool
	Plan   *consolidation.DrainPlan
	// Price is that of the node, or nil.
	Price *consolidation.NodePrice
	// By is nil when Sartor proposed it.
	By                   *actor.Actor
	PlannedAt, CheckedAt time.Time
	StartBefore, SentAt  *time.Time
	// Error is why the agent couldn't be asked.
	Error string
	// StopAt is set when somebody wants it to end.
	StopAt      *time.Time
	StopBy      *actor.Actor
	StopMessage string
	// Progress is what the agent reported last, or nil.
	Progress *drain.Record
	Result   drain.Result
	Reason   drain.Reason
	Message  string
	EndedAt  *time.Time
	// Approval is the last request, or nil.
	Approval *approval.Request
}

const columns = `d.id, c.name, d.node, d.state, d.dry_run, d.plan, d.price, d.requested_by, d.planned_at, d.checked_at, d.start_before, d.sent_at, d.error,
	d.stop_at, d.stop_by, d.stop_message, d.progress, d.result, d.reason, d.message, d.ended_at FROM node_drains d JOIN clusters c ON c.id = d.cluster_id `

func (d *Drain) fields() []any {
	return []any{
		&d.ID, &d.Cluster, &d.Node, &d.State, &d.DryRun, &d.Plan, &d.Price, &d.By, &d.PlannedAt, &d.CheckedAt, &d.StartBefore, &d.SentAt, &d.Error,
		&d.StopAt, &d.StopBy, &d.StopMessage, &d.Progress, &d.Result, &d.Reason, &d.Message, &d.EndedAt,
	}
}

func (d *Drain) object() audit.Object {
	return (&approval.Drain{ID: d.ID, Node: d.Node}).Object(d.Cluster)
}

func (d *Drain) record(ctx context.Context, tx pgx.Tx, e audit.Event) error {
	e.Object, e.OperationID = d.object(), d.ID
	return audit.Record(ctx, tx, e)
}

// bySartor is ctx for events of what nobody asked for.
func bySartor(ctx context.Context) context.Context {
	return actor.Into(ctx, actor.From(context.Background()))
}

// Store keeps the drains of all clusters.
type Store struct {
	DB *database.DB
	// People can approve drains, and are nil when nobody can sign in.
	People approval.People
}

const settingsColumns = `s.mode, s.max_per_day, s.ready_timeout, s.removal_timeout, s.allow_self, s.set_by, s.settled_at`

func (s *Settings) fields() []any {
	return []any{&s.Mode, &s.MaxPerDay, &s.ReadyTimeout, &s.RemovalTimeout, &s.AllowSelf, &s.By, &s.SettledAt}
}

// Settings returns those of a cluster, and what its agent said last.
func (s *Store) Settings(ctx context.Context, cluster string) (Settings, Search, error) {
	settings, search := Defaults(), Search{}
	err := s.DB.Query(ctx, func(rows pgx.Rows) error {
		var at *time.Time
		var answer *consolidation.DrainAnswer
		if err := rows.Scan(append(settings.fields(), &at, &answer, &search.Error, &search.Wanted)...); err != nil {
			return err
		}
		if at != nil {
			search.At = *at
		}
		if answer != nil {
			search.Nodes, search.Blocked = answer.Nodes, answer.Blocked
		}
		return nil
	}, "SELECT "+settingsColumns+", s.planned_at, s.answer, s.error, s.wanted_node FROM drain_settings s JOIN clusters c ON c.id = s.cluster_id WHERE c.name = $1", cluster)
	return settings, search, err
}

// lock makes everything that changes the drains of a cluster wait for tx. The settings are the
// default ones when nobody has saved any.
func lock(ctx context.Context, tx pgx.Tx, cluster string) (id int64, settings Settings, err error) {
	settings = Defaults()
	err = tx.QueryRow(ctx, "SELECT id FROM clusters WHERE name = $1 FOR NO KEY UPDATE", cluster).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, settings, incluster.ErrNoCluster
	}
	if err != nil {
		return 0, settings, err
	}
	err = tx.QueryRow(ctx, "SELECT "+settingsColumns+" FROM drain_settings s WHERE s.cluster_id = $1 FOR UPDATE", id).Scan(settings.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return id, settings, err
}

// open returns the drain of the cluster that hasn't ended, or nil.
func open(ctx context.Context, tx pgx.Tx, cluster int64) (*Drain, error) {
	var d Drain
	err := tx.QueryRow(ctx, "SELECT "+columns+"WHERE d.cluster_id = $1 AND d.state <> 'ended' FOR UPDATE OF d", cluster).Scan(d.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d.Approval, err = approval.Last(ctx, tx, d.ID)
	return &d, err
}

// ErrNobodyApproves means that Mode can't be On, because nobody can sign in to approve anything.
var ErrNobodyApproves = errors.New("nobody can sign in to this server, so nobody could approve a plan")

// Save puts the settings in place of the former ones. What is planned with those ends, and when
// it isn't On any more, what runs does too.
func (s *Store) Save(ctx context.Context, cluster string, next Settings, by actor.Actor) error {
	if next.Mode == On && (s.People == nil || !s.People.Configured()) {
		return ErrNobodyApproves
	}
	setBy, err := json.Marshal(by)
	if err != nil {
		return err
	}
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		id, last, err := lock(ctx, tx, cluster)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO drain_settings (cluster_id, mode, max_per_day, ready_timeout, removal_timeout, allow_self, set_by, settled_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, clock_timestamp())
			ON CONFLICT (cluster_id) DO UPDATE SET mode = excluded.mode, max_per_day = excluded.max_per_day, ready_timeout = excluded.ready_timeout,
				removal_timeout = excluded.removal_timeout, allow_self = excluded.allow_self, set_by = excluded.set_by, settled_at = excluded.settled_at,
				plan_at = now(), planned_at = NULL, answer = NULL, error = '', wanted_node = '', wanted_by = NULL, wanted_try_at = NULL`,
			id, next.Mode, next.MaxPerDay, next.ReadyTimeout, next.RemovalTimeout, next.AllowSelf, string(setBy))
		if err != nil {
			return err
		}
		details := map[string]any{
			fieldMode: next.Mode, "maxNodesPerDay": next.MaxPerDay, "readyTimeoutSeconds": int(next.ReadyTimeout.Seconds()),
			"removalTimeoutSeconds": int(next.RemovalTimeout.Seconds()), "allowSelfApproval": next.AllowSelf, "was": last.Mode,
		}
		err = audit.Record(ctx, tx, audit.Event{Actor: by, Action: audit.DrainSettings, Details: details,
			Object: audit.Object{Type: audit.TypeCluster, Cluster: cluster, Name: cluster}})
		if err != nil {
			return err
		}
		d, err := open(ctx, tx, id)
		switch {
		case err != nil || d == nil:
			return err
		case d.State == Planned:
			return d.withdraw(ctx, tx, ResultWithdrawn, approval.Ended, "Somebody has saved the settings of the cluster since")
		case next.Mode != On && d.StopAt == nil:
			return d.stop(ctx, tx, by, "Somebody has turned this off for the cluster")
		}
		return nil
	})
}

// withdraw ends a plan that wasn't executed.
func (d *Drain) withdraw(ctx context.Context, tx pgx.Tx, result drain.Result, state approval.State, why string) error {
	if r := d.Approval; r != nil && r.Open() {
		if err := r.EndDrain(bySartor(ctx), tx, approval.Unusable{State: state, Message: why}); err != nil {
			return err
		}
	}
	return d.end(ctx, tx, result, "", why)
}

// end is only recorded when the agent was asked.
func (d *Drain) end(ctx context.Context, tx pgx.Tx, result drain.Result, reason drain.Reason, message string) error {
	asked := d.State == Starting || d.State == Running
	_, err := tx.Exec(ctx, "UPDATE node_drains SET state = 'ended', ended_at = now(), result = $2, reason = $3, message = $4, error = '' WHERE id = $1",
		d.ID, result, reason, message)
	d.State, d.Result, d.Reason, d.Message = Ended, result, reason, message
	if err != nil {
		return err
	}
	if !asked {
		return nil
	}
	e := audit.Event{Action: audit.DrainEnded, Result: audit.Succeeded, Details: map[string]any{"result": result, detailMessage: message}}
	if reason != "" {
		e.Details["reason"] = reason
	}
	if result != drain.Removed {
		e.Result, e.Reason = audit.Failed, message
	}
	if p := d.Progress; p != nil {
		evicted := 0
		for _, pod := range p.Pods {
			if pod.State == drain.PodGone || pod.State == drain.PodReady {
				evicted++
			}
		}
		e.Details["evicted"] = evicted
	}
	return d.record(bySartor(ctx), tx, e)
}

func (d *Drain) stop(ctx context.Context, tx pgx.Tx, by actor.Actor, why string) error {
	stopBy, err := json.Marshal(by)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE node_drains SET stop_at = now(), stop_by = $2::jsonb, stop_message = $3, try_at = now() WHERE id = $1", d.ID, string(stopBy), why)
	if err != nil {
		return err
	}
	return d.record(ctx, tx, audit.Event{Actor: by, Action: audit.DrainStop, Details: map[string]any{detailMessage: why}})
}

// ErrEnded means that the drain is over.
var ErrEnded = errors.New("the drain is over already")

// Stop ends a drain. A plan counts as rejected, so that Sartor doesn't propose it again at once.
func (s *Store) Stop(ctx context.Context, cluster, id string, by actor.Actor, why string) error {
	return s.withOpen(ctx, cluster, id, func(tx pgx.Tx, d *Drain, _ Settings) error {
		if d.State == Planned {
			if err := d.record(ctx, tx, audit.Event{Actor: by, Action: audit.DrainStop, Details: map[string]any{detailMessage: why}}); err != nil {
				return err
			}
			text := by.Name + " withdrew the plan"
			if why != "" {
				text += ": " + why
			}
			return d.withdraw(ctx, tx, ResultRejected, approval.Ended, text)
		}
		if d.StopAt != nil {
			return nil
		}
		return d.stop(ctx, tx, by, why)
	})
}

// withOpen runs fn with the drain with this id, which goes on.
func (s *Store) withOpen(ctx context.Context, cluster, id string, fn func(pgx.Tx, *Drain, Settings) error) error {
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		number, settings, err := lock(ctx, tx, cluster)
		if err != nil {
			return err
		}
		d, err := open(ctx, tx, number)
		if err != nil {
			return err
		}
		if d == nil || d.ID != id {
			return ErrEnded
		}
		return fn(tx, d, settings)
	})
}

// Decide approves the plan or rejects it.
func (s *Store) Decide(ctx context.Context, cluster string, decision approval.Decision) error {
	if s.People == nil {
		return approval.ErrForbidden
	}
	err := s.withOpen(ctx, cluster, decision.Change, func(tx pgx.Tx, d *Drain, settings Settings) error {
		if d.State != Planned || d.DryRun || settings.Mode != On {
			if r := d.Approval; r != nil && r.DecidedAt != nil {
				return approval.ErrDecided
			}
			return approval.ErrEnded
		}
		if err := approval.DecideDrain(ctx, tx, s.People, decision); err != nil {
			return err
		}
		if !decision.Approve {
			return d.end(ctx, tx, ResultRejected, "", decision.Comment)
		}
		_, err := tx.Exec(ctx, "UPDATE node_drains SET try_at = now() WHERE id = $1", d.ID)
		return err
	})
	if errors.Is(err, ErrEnded) {
		return approval.ErrEnded
	}
	return err
}

// Current returns the drain of a cluster that hasn't ended, or nil.
func (s *Store) Current(ctx context.Context, cluster string) (*Drain, error) {
	list, err := s.list(ctx, "WHERE c.name = $1 AND d.state <> 'ended'", cluster)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return list[0], nil
}

// Get returns a drain of the cluster, or nil.
func (s *Store) Get(ctx context.Context, cluster, id string) (*Drain, error) {
	list, err := s.list(ctx, "WHERE c.name = $1 AND d.id = $2", cluster, id)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return list[0], nil
}

// Last returns the last drains of the cluster that ended, the newest first. Those that were only
// a plan are left out, unless somebody decided against it or asked for it.
func (s *Store) Last(ctx context.Context, cluster string, limit int) ([]*Drain, error) {
	return s.list(ctx, `WHERE c.name = $1 AND d.state = 'ended' AND (d.result <> 'withdrawn' OR d.requested_by IS NOT NULL)
		ORDER BY d.ended_at DESC, d.id LIMIT $2`, cluster, limit)
}

func (s *Store) list(ctx context.Context, where string, args ...any) (list []*Drain, err error) {
	err = s.DB.Query(ctx, func(rows pgx.Rows) error {
		var d Drain
		if err := rows.Scan(d.fields()...); err != nil {
			return err
		}
		list = append(list, &d)
		return nil
	}, "SELECT "+columns+where, args...)
	if err != nil || len(list) == 0 {
		return list, err
	}
	ids := make([]string, len(list))
	for i, d := range list {
		ids[i] = d.ID
	}
	requests, err := approval.Of(ctx, s.DB, ids)
	for _, d := range list {
		d.Approval = requests[d.ID]
	}
	return list, err
}

// Hold is why no drain of a cluster begins at the moment.
type Hold struct {
	Code    HoldCode
	Message string
}

// HoldCode says what kind of Hold it is.
type HoldCode string

// The kinds.
const (
	// HoldBudget lasts until fewer nodes were cordoned in the last 24 hours.
	HoldBudget HoldCode = "budget"
	// HoldNotReady lasts until somebody saves the settings again.
	HoldNotReady HoldCode = "notReady"
	// HoldBrake lasts as long as the changes in the cluster, or in a namespace of the plan, are paused or stopped.
	HoldBrake HoldCode = "brake"
)

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// heldByHistory finds what the drains before hold up.
func heldByHistory(ctx context.Context, db querier, cluster string, s Settings) (*Hold, error) {
	var today int
	var paused *time.Time
	err := db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE (d.progress->>'cordonedAt')::timestamptz > now() - interval '24 hours'),
			max(d.ended_at) FILTER (WHERE d.reason = $2 AND d.ended_at > $3)
		FROM node_drains d JOIN clusters c ON c.id = d.cluster_id WHERE c.name = $1 AND d.progress IS NOT NULL`, cluster, drain.NotReady, s.SettledAt).Scan(&today, &paused)
	switch {
	case err != nil:
		return nil, err
	case paused != nil:
		return &Hold{HoldNotReady, "Pods didn't get ready after the last drain. Find out why, and then save the settings of the cluster again."}, nil
	case today >= s.MaxPerDay:
		return &Hold{HoldBudget, fmt.Sprintf("%d of %d nodes were emptied in the last 24 hours.", today, s.MaxPerDay)}, nil
	}
	return nil, nil
}

// heldByBrake finds a pause or stop for the cluster, or for a namespace that d has pods in.
func heldByBrake(brakes []incluster.Brake, plan *consolidation.DrainPlan) *Hold {
	brake := incluster.For(brakes, "")
	if plan != nil {
		for _, p := range plan.Evict {
			if b := incluster.For(brakes, p.Namespace); b != nil && brake == nil {
				brake = b
			}
		}
	}
	if brake == nil {
		return nil
	}
	return &Hold{HoldBrake, (&incluster.DiffersError{Now: *brake}).Error()}
}

// Held returns what holds up the drains of a cluster now, or nil. plan can be nil.
func (s *Store) Held(ctx context.Context, cluster string, settings Settings, plan *consolidation.DrainPlan) (hold *Hold, err error) {
	brakes, err := incluster.Brakes(ctx, s.DB, cluster)
	if err != nil {
		return nil, err
	}
	if hold = heldByBrake(brakes, plan); hold != nil {
		return hold, nil
	}
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		hold, err = heldByHistory(ctx, tx, cluster, settings)
		return err
	})
	return hold, err
}

// newID returns what can be the value of a label too.
func newID() string { return uuid.NewString() }
