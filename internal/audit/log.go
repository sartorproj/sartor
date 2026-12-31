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

package audit

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/database"
)

const (
	// afterTimeout is how long After can hold up an answer.
	afterTimeout = 2 * time.Second
	flushEvery   = 5 * time.Second
	// maxWaiting is how many events are kept while the database is away.
	maxWaiting = 1000
)

// Request is what the events of one request have in common.
type Request struct {
	ID string
	// Address is where it came from.
	Address string
}

type requestKey struct{}

// WithRequest returns ctx for what is done because of r.
func WithRequest(ctx context.Context, r Request) context.Context {
	return context.WithValue(ctx, requestKey{}, r)
}

// RequestOf returns the request of ctx, or the zero value without one.
func RequestOf(ctx context.Context) Request {
	r, _ := ctx.Value(requestKey{}).(Request)
	return r
}

// Record saves e as part of tx, and hands it to the webhooks that want it.
func Record(ctx context.Context, tx pgx.Tx, e Event) error {
	return insert(ctx, tx, prepare(ctx, e), "w.enabled AND "+wanted)
}

// RecordTest saves e, and hands it only to the webhook with this id. It returns
// the id of the delivery.
func RecordTest(ctx context.Context, tx pgx.Tx, e Event, webhookID int64) (delivery int64, err error) {
	e = prepare(ctx, e)
	if err := insert(ctx, tx, e, "w.id = $14", webhookID); err != nil {
		return 0, err
	}
	err = tx.QueryRow(ctx, "SELECT id FROM webhook_deliveries WHERE event_id = $1 AND webhook_id = $2", e.ID, webhookID).Scan(&delivery)
	return delivery, err
}

// wanted is the condition for a webhook w to get the event e. What was only
// started isn't sent, because the result follows.
var wanted = `e.result <> 'started'
	AND (w.clusters IS NULL OR e.cluster = ANY(w.clusters))
	AND (w.actions IS NULL AND split_part(e.action, '.', 1) NOT IN ('` + strings.Join(onlyWhenNamed, "','") + `')
		OR e.action = ANY(w.actions) OR split_part(e.action, '.', 1) || '.*' = ANY(w.actions))`

func prepare(ctx context.Context, e Event) Event {
	e.ID = cmp.Or(e.ID, newID("evt_"))
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	e.Time = e.Time.UTC().Truncate(time.Microsecond) // as precise as the database
	if e.Actor == (actor.Actor{}) {
		e.Actor = actor.From(ctx)
	}
	from := RequestOf(ctx)
	e.RequestID, e.Address = cmp.Or(e.RequestID, from.ID), cmp.Or(e.Address, from.Address)
	e.Result = cmp.Or(e.Result, Succeeded)
	e.clean()
	return e
}

// insert does nothing when the event exists already, so it can be repeated when
// nobody knows whether it worked.
func insert(ctx context.Context, tx pgx.Tx, e Event, receivers string, args ...any) error {
	var details, changes any // NULL without any
	if e.Details != nil {
		details = e.Details
	}
	if e.Changes != nil {
		changes = e.Changes
	}
	_, err := tx.Exec(ctx, `WITH e AS (
			INSERT INTO audit_events (id, occurred_at, actor, action, object, cluster, result, reason, operation_id, details,
				address, request_id, changes)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			ON CONFLICT DO NOTHING RETURNING id, action, cluster, result
		), printed AS (
			INSERT INTO audit_output (event_id) SELECT e.id FROM e, audit_log l WHERE l.to_output
		)
		INSERT INTO webhook_deliveries (webhook_id, event_id) SELECT w.id, e.id FROM e JOIN webhooks w ON `+receivers+`
		-- One that is being deleted is waited for, and then left out.
		FOR KEY SHARE OF w`,
		append([]any{
			e.ID, e.Time, e.Actor, string(e.Action), e.Object, e.Object.Cluster, string(e.Result), e.Reason, e.OperationID, details,
			e.Address, e.RequestID, changes,
		}, args...)...)
	return err
}

// Log is the audit log. A nil Log, for a server without a database, records
// nothing.
type Log struct {
	db         *database.DB
	ownCluster string
	log        logr.Logger

	mu      sync.Mutex
	waiting []Event
	// refusals are the last ones, by who tried what.
	refusals map[refusalKey]*refusal
	exports  atomic.Int32
}

// NewLog returns the audit log in db. ownCluster is the cluster Sartor runs in.
func NewLog(db *database.DB, ownCluster string, log logr.Logger) *Log {
	return &Log{db: db, ownCluster: ownCluster, log: log.WithName("audit")}
}

// Operation is a change outside of the database that was started.
type Operation struct {
	log   *Log
	event Event
}

// Begin records that something starts. When it fails, the caller must not do it.
func (l *Log) Begin(ctx context.Context, e Event) (*Operation, error) {
	if l == nil {
		return nil, nil
	}
	e.OperationID, e.Result = newID("op_"), Started
	e = l.prepare(ctx, e)
	if err := l.save(ctx, e); err != nil {
		return nil, fmt.Errorf("it can't be recorded who does this: %w", err)
	}
	return &Operation{log: l, event: e}, nil
}

// End records how the operation ended. An empty reason means that it succeeded.
// details are added to those of Begin.
func (o *Operation) End(ctx context.Context, reason string, details map[string]any) {
	if o == nil {
		return
	}
	e := o.event
	e.ID, e.Time, e.Result, e.Reason = "", time.Time{}, Succeeded, reason
	if reason != "" {
		e.Result = Failed
	}
	e.Details = map[string]any{}
	for _, some := range []map[string]any{o.event.Details, details} {
		for name, value := range some {
			e.Details[name] = value
		}
	}
	o.log.After(ctx, e)
}

// After records what has already happened. It never fails: while the database is
// away, the event waits in memory, and is in the server's log in case the
// server stops before the database is back.
func (l *Log) After(ctx context.Context, e Event) {
	if l == nil {
		return
	}
	e = l.prepare(ctx, e)
	// It has happened, even if the client is gone or signed out by now.
	ctx, cancel := context.WithTimeout(database.WithCheck(context.WithoutCancel(ctx), nil), afterTimeout)
	defer cancel()
	err := l.save(ctx, e)
	if err == nil {
		return
	}
	encoded, _ := json.Marshal(e)
	if database.Refused(err) {
		l.log.Error(err, "Could not save an audit event", "event", string(encoded))
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.waiting) >= maxWaiting {
		l.log.Error(err, "Could not save an audit event, and too many are waiting already", "event", string(encoded))
		return
	}
	l.waiting = append(l.waiting, e)
	l.log.Info("An audit event waits for the database", "event", string(encoded), "error", err.Error())
}

func (l *Log) prepare(ctx context.Context, e Event) Event {
	// Only what has a namespace is in a cluster.
	if e.Object.Namespace != "" {
		e.Object.Cluster = cmp.Or(e.Object.Cluster, l.ownCluster)
	}
	return prepare(ctx, e)
}

func (l *Log) save(ctx context.Context, e Event) error {
	return l.db.InTx(ctx, func(tx pgx.Tx) error { return insert(ctx, tx, e, "w.enabled AND "+wanted) })
}

// Run saves the events that wait for the database, until ctx ends, and then
// tries it once more.
func (l *Log) Run(ctx context.Context) {
	for ended := false; !ended; {
		select {
		case <-ctx.Done():
			ended = true
		case <-time.After(flushEvery):
		}
		l.flush(context.WithoutCancel(ctx))
		l.flushRefusals(context.WithoutCancel(ctx), time.Now(), ended)
	}
}

func (l *Log) flush(ctx context.Context) {
	for {
		l.mu.Lock()
		if len(l.waiting) == 0 {
			l.mu.Unlock()
			return
		}
		e := l.waiting[0]
		l.mu.Unlock()
		saving, cancel := context.WithTimeout(ctx, afterTimeout)
		err := l.save(saving, e)
		cancel()
		if err != nil && !database.Refused(err) {
			return
		}
		if err != nil {
			l.log.Error(err, "Could not save an audit event", "id", e.ID)
		}
		// Only this function takes events away, and it never runs twice at once.
		l.mu.Lock()
		l.waiting = l.waiting[1:]
		l.mu.Unlock()
	}
}

// Query selects events in Scope.
type Query struct {
	Scope access.Scope
	// Action is an action, a group such as "change.*", or "" for all.
	Action string
	// From is inclusive, and To isn't. Both can be zero.
	From, To time.Time
	// Actor and Object are the exact name or id, or "" for all.
	Actor, Object string
	// ObjectTypes and Results are the only ones, or empty for all.
	ObjectTypes, Results []string
	OperationID          string
	// After is the last event of the page before.
	After *Position
	Limit int
}

// Position is a place in the list of events.
type Position struct {
	Time time.Time
	ID   string
}

// EventColumns are those of audit_events e that EventFields takes.
const EventColumns = "e.id, e.occurred_at, e.actor, e.action, e.object, e.result, e.reason, e.operation_id, e.details, e.address, e.request_id, e.changes"

// EventFields returns where to scan EventColumns to.
func EventFields(e *Event) []any {
	return []any{&e.ID, &e.Time, &e.Actor, &e.Action, &e.Object, &e.Result, &e.Reason, &e.OperationID, &e.Details, &e.Address, &e.RequestID, &e.Changes}
}

// sql returns the statement for q, except its limit.
func (q *Query) sql() (statement string, args []any) {
	where := []string{q.Scope.SQL("e.cluster", "e.object->>'namespace'", func(arg any) string {
		args = append(args, arg)
		return fmt.Sprintf("$%d", len(args))
	})}
	add := func(condition string, values ...any) {
		for i, value := range values {
			args = append(args, value)
			condition = strings.ReplaceAll(condition, "?"+strconv.Itoa(i+1), fmt.Sprintf("$%d", len(args)))
		}
		where = append(where, condition)
	}
	if group, ok := strings.CutSuffix(q.Action, anyInGroup); ok {
		add("split_part(e.action, '.', 1) = ?1", group)
	} else if q.Action != "" {
		add("e.action = ?1", q.Action)
	}
	if !q.From.IsZero() {
		add("e.occurred_at >= ?1", q.From)
	}
	if !q.To.IsZero() {
		add("e.occurred_at < ?1", q.To)
	}
	if q.Actor != "" {
		add("(e.actor->>'name' = ?1 OR e.actor->>'id' = ?1)", q.Actor)
	}
	if q.Object != "" {
		add("(e.object->>'name' = ?1 OR e.object->>'id' = ?1)", q.Object)
	}
	if len(q.ObjectTypes) > 0 {
		add("e.object->>'type' = ANY(?1)", q.ObjectTypes)
	}
	if len(q.Results) > 0 {
		add("e.result = ANY(?1)", q.Results)
	}
	if q.OperationID != "" {
		// The second part is for the index, which leaves out the empty ones.
		add("e.operation_id = ?1 AND e.operation_id <> ''", q.OperationID)
	}
	if q.After != nil {
		add("(e.occurred_at < ?1 OR e.occurred_at = ?1 AND e.id > ?2)", q.After.Time, q.After.ID)
	}
	return "SELECT " + EventColumns + " FROM audit_events e WHERE " + strings.Join(where, " AND ") + " ORDER BY e.occurred_at DESC, e.id", args
}

func scanEvent(rows pgx.Rows) (e Event, err error) {
	err = rows.Scan(EventFields(&e)...)
	e.Time = e.Time.UTC()
	return e, err
}

// Events returns events, the newest first.
func (l *Log) Events(ctx context.Context, q Query) (events []Event, err error) {
	statement, args := q.sql()
	err = l.db.Query(ctx, func(rows pgx.Rows) error {
		e, err := scanEvent(rows)
		events = append(events, e)
		return err
	}, statement+fmt.Sprintf(" LIMIT %d", q.Limit), args...)
	return events, err
}
