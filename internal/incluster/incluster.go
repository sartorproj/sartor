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

// Package incluster keeps what should happen with the changes that agents apply: which of them
// are undone, and where all of them are paused or stopped.
package incluster

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/history"
)

// Undo is the wish to have a change undone.
type Undo struct {
	Change   string
	Workload history.Workload
	// UID is that of the workload in the cluster.
	UID string
	// OnlyMore is true when Sartor itself wants it. Nothing gets less than it has then.
	OnlyMore bool
	Message  string
	By       actor.Actor
	At       time.Time
	// SentAt is when the agent said that it does it, or when Sartor stopped asking.
	SentAt *time.Time
	// Error is what the agent said last.
	Error string
}

// ErrNoApproval means that nobody approved the change on this server, so it isn't known which
// workload it is for.
var ErrNoApproval = errors.New("this server doesn't know the change")

// OrderUndo keeps u. A person who asks after Sartor did gets the whole change undone. Without
// u.UID, it is that of the workload the change was approved for.
func OrderUndo(ctx context.Context, tx pgx.Tx, u Undo) error {
	if u.UID == "" {
		err := tx.QueryRow(ctx, "SELECT content->'object'->>'uid' FROM approvals WHERE change_id = $1 AND content->'object'->>'uid' <> '' ORDER BY id DESC LIMIT 1", u.Change).Scan(&u.UID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoApproval
		}
		if err != nil {
			return err
		}
	}
	by, err := json.Marshal(u.By)
	if err != nil {
		return err
	}
	w := u.Workload
	tag, err := tx.Exec(ctx, `INSERT INTO change_undos AS old (change_id, cluster_id, namespace, kind, name, workload_uid, only_more, message, requested_by)
		SELECT $1, id, $3, $4, $5, $6, $7, $8, $9::jsonb FROM clusters WHERE name = $2
		ON CONFLICT (change_id) DO UPDATE SET only_more = false, message = excluded.message, requested_by = excluded.requested_by,
			requested_at = now(), sent_at = NULL, try_at = now(), error = '' WHERE NOT excluded.only_more`,
		u.Change, w.Cluster, w.Namespace, w.Kind, w.Name, u.UID, u.OnlyMore, u.Message, string(by))
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	c := history.Change{ID: u.Change, Workload: w}
	return audit.Record(ctx, tx, audit.Event{Actor: u.By, Action: audit.ChangeUndo, Object: c.Object(), OperationID: u.Change,
		Details: map[string]any{"message": u.Message, "onlyMore": u.OnlyMore}})
}

const undoColumns = `u.change_id, c.name, u.namespace, u.kind, u.name, u.workload_uid, u.only_more, u.message, u.requested_by, u.requested_at, u.sent_at, u.error
	FROM change_undos u JOIN clusters c ON c.id = u.cluster_id WHERE `

func undos(ctx context.Context, db *database.DB, query string, args ...any) (list []Undo, err error) {
	err = db.Query(ctx, func(rows pgx.Rows) error {
		u := Undo{Workload: history.Workload{Group: "apps"}}
		w := &u.Workload
		if err := rows.Scan(&u.Change, &w.Cluster, &w.Namespace, &w.Kind, &w.Name, &u.UID, &u.OnlyMore, &u.Message, &u.By, &u.At, &u.SentAt, &u.Error); err != nil {
			return err
		}
		list = append(list, u)
		return nil
	}, "SELECT "+undoColumns+query, args...)
	return list, err
}

// Undos returns those of these changes.
func Undos(ctx context.Context, db *database.DB, changes []string) (map[string]*Undo, error) {
	list, err := undos(ctx, db, "u.change_id = ANY($1)", changes)
	out := make(map[string]*Undo, len(list))
	for i := range list {
		out[list[i].Change] = &list[i]
	}
	return out, err
}

const (
	undoAgain  = 30 * time.Second
	undoAtOnce = 100
	// undoRefused is how long an agent is asked again that doesn't have the change. It can't
	// begin any more after that.
	undoRefused = 25 * time.Hour
)

// DueUndos returns those that the agents of these clusters have to be asked for. No other server
// asks for a while.
func DueUndos(ctx context.Context, db *database.DB, clusters []string) ([]Undo, error) {
	var due []string
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var id string
		err := rows.Scan(&id)
		due = append(due, id)
		return err
	}, `UPDATE change_undos SET try_at = now() + $2::interval WHERE change_id IN (
			SELECT u.change_id FROM change_undos u JOIN clusters c ON c.id = u.cluster_id
			WHERE c.name = ANY($1) AND u.sent_at IS NULL AND u.try_at <= now() ORDER BY u.requested_at LIMIT $3 FOR UPDATE OF u SKIP LOCKED
		) RETURNING change_id`, clusters, undoAgain, undoAtOnce)
	if err != nil || len(due) == 0 {
		return nil, err
	}
	return undos(ctx, db, "u.change_id = ANY($1) ORDER BY u.requested_at", due)
}

// Sent keeps the answer of the agent to u, "" for yes.
func (u *Undo) Sent(ctx context.Context, db *database.DB, refused string) error {
	_, err := db.Exec(ctx, `UPDATE change_undos SET error = $4, sent_at = CASE WHEN $4 = '' OR requested_at < now() - $5::interval THEN now() END
		WHERE change_id = $1 AND requested_at = $2 AND only_more = $3`, u.Change, u.At, u.OnlyMore, refused, undoRefused)
	return err
}

// Unclear keeps why it isn't known whether the agent does u. It is asked again until it says so.
func (u *Undo) Unclear(ctx context.Context, db *database.DB, why string) error {
	_, err := db.Exec(ctx, `UPDATE change_undos SET error = $4
		WHERE change_id = $1 AND requested_at = $2 AND only_more = $3 AND sent_at IS NULL`, u.Change, u.At, u.OnlyMore, why)
	return err
}

// Level is how much a Brake holds up.
type Level string

// The levels.
const (
	// None is after a pause or stop.
	None Level = "none"
	// Pause means that no change begins or goes on.
	Pause Level = "pause"
	// Stop means that new pods get the values of their workload too.
	Stop Level = "stop"
)

// Rank is higher for a level that holds up more.
func (l Level) Rank() int { return slices.Index([]Level{None, Pause, Stop}, l) }

// Brake holds up all changes in a cluster, or in a namespace of it.
type Brake struct {
	Cluster string
	// Namespace is empty for all of them.
	Namespace string
	ID        string
	Level     Level
	Reason    string
	By        actor.Actor
	At        time.Time
	// SentAt is when the agent had it, and Error what it said.
	SentAt *time.Time
	Error  string
}

// Brakes returns those of these clusters.
func Brakes(ctx context.Context, db *database.DB, clusters ...string) (list []Brake, err error) {
	err = db.Query(ctx, func(rows pgx.Rows) error {
		b, err := scanBrake(rows)
		list = append(list, b)
		return err
	}, selectBrakes+"c.name = ANY($1) ORDER BY c.name, b.namespace", clusters)
	return list, err
}

const selectBrakes = `SELECT c.name, b.namespace, b.id, b.brake, b.reason, b.set_by, b.set_at, b.sent_at, b.error
	FROM change_brakes b JOIN clusters c ON c.id = b.cluster_id WHERE `

func scanBrake(row pgx.Row) (b Brake, err error) {
	err = row.Scan(&b.Cluster, &b.Namespace, &b.ID, &b.Level, &b.Reason, &b.By, &b.At, &b.SentAt, &b.Error)
	return b, err
}

// For returns the one that counts for a namespace of the cluster that all are of, or nil.
func For(all []Brake, namespace string) (found *Brake) {
	for i := range all {
		b := &all[i]
		if (b.Namespace == "" || b.Namespace == namespace) && b.Level != None && (found == nil || b.Level.Rank() > found.Level.Rank()) {
			found = b
		}
	}
	return found
}

// Revision tells agents which of two messages about the brakes of a cluster is the newer one. It is
// for all brakes of the cluster together, because a message for a namespace depends on them all.
func Revision(all []Brake) (revision int64) {
	for _, b := range all {
		revision = max(revision, b.At.UnixMicro())
	}
	return revision
}

// ErrStopped means that a stop can't become a pause, because that lets new pods get other values.
var ErrStopped = errors.New("the changes are stopped, which is more than a pause")

// ErrNoCluster means that there is no such cluster.
var ErrNoCluster = errors.New("there is no such cluster")

// ByAgent stands for the pause that an agent has begun by itself. The server has no Brake for it.
const ByAgent = "agent"

// DiffersError means that there is another pause or stop than the one that somebody wanted to end.
type DiffersError struct{ Now Brake }

func (e *DiffersError) Error() string {
	did := map[Level]string{Pause: "paused", Stop: "stopped"}[e.Now.Level]
	text := fmt.Sprintf("%s %s the changes on %s", cmp.Or(e.Now.By.Name, "somebody"), did, e.Now.At.UTC().Format("2006-01-02 15:04 UTC"))
	if e.Now.Reason != "" {
		text += ": " + e.Now.Reason
	}
	return text
}

// ElsewhereError means that the pause or stop that somebody wanted to end is for another place in the
// cluster, and that there is none in the one they named.
type ElsewhereError struct{ Namespace string }

func (e *ElsewhereError) Error() string {
	if e.Namespace == "" {
		return "this pause or stop is for the whole cluster"
	}
	return "this pause or stop is for the namespace " + e.Namespace
}

// Set puts b, a pause or stop, in place of the former one for the same cluster and namespace.
func Set(ctx context.Context, db *database.DB, b Brake) error {
	_, err := replace(ctx, db, b, func(pgx.Tx, Brake) (bool, error) { return true, nil })
	return err
}

// End ends the pause or stop with this id, or with ByAgent the one of the agent itself. It returns a
// *DiffersError if there is another one by now, and an *ElsewhereError if this one is for another
// place. ended is false if there is none any more.
func End(ctx context.Context, db *database.DB, cluster, namespace, id string, by actor.Actor) (ended bool, err error) {
	return replace(ctx, db, Brake{Cluster: cluster, Namespace: namespace, Level: None, By: by}, func(tx pgx.Tx, now Brake) (bool, error) {
		switch {
		case now.Level == None || now.Level == "":
			if id == ByAgent {
				return true, nil
			}
			other, err := scanBrake(tx.QueryRow(ctx, selectBrakes+"c.name = $1 AND b.id = $2 AND b.brake <> 'none'", cluster, id))
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			return false, cmp.Or(err, error(&ElsewhereError{Namespace: other.Namespace}))
		case now.ID != id:
			return false, &DiffersError{Now: now}
		}
		return true, nil
	})
}

// replace puts b in place of now, if may agrees. now is empty when there was never one.
func replace(ctx context.Context, db *database.DB, b Brake, may func(tx pgx.Tx, now Brake) (bool, error)) (replaced bool, err error) {
	by, err := json.Marshal(b.By)
	if err != nil {
		return false, err
	}
	err = db.InTx(ctx, func(tx pgx.Tx) error {
		replaced = false
		// One after the other for each cluster, so that a later one also has a later time.
		var cluster int64
		err := tx.QueryRow(ctx, "SELECT id FROM clusters WHERE name = $1 FOR NO KEY UPDATE", b.Cluster).Scan(&cluster)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoCluster
		}
		if err != nil {
			return err
		}
		now, err := scanBrake(tx.QueryRow(ctx, selectBrakes+"c.id = $1 AND b.namespace = $2", cluster, b.Namespace))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if ok, err := may(tx, now); err != nil || !ok {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO change_brakes AS old (cluster_id, namespace, id, brake, reason, set_by, set_at)
			SELECT $1, $2, 'brk_' || replace(gen_random_uuid()::text, '-', ''), $3, $4, $5::jsonb,
				greatest(clock_timestamp(), max(set_at) + interval '1 microsecond') FROM change_brakes WHERE cluster_id = $1
			ON CONFLICT (cluster_id, namespace) DO UPDATE SET id = excluded.id, brake = excluded.brake, reason = excluded.reason,
				set_by = excluded.set_by, set_at = excluded.set_at, sent_at = NULL, error = ''
			WHERE NOT (old.brake = 'stop' AND excluded.brake = 'pause')`, cluster, b.Namespace, b.Level, b.Reason, string(by))
		switch {
		case err != nil:
			return err
		case tag.RowsAffected() == 0:
			return ErrStopped
		}
		replaced = true
		action := map[Level]audit.Action{None: audit.ChangesResume, Pause: audit.ChangesPause, Stop: audit.ChangesStop}[b.Level]
		return audit.Record(ctx, tx, audit.Event{Actor: b.By, Action: action,
			Object:  audit.Object{Type: audit.TypeCluster, Cluster: b.Cluster, Namespace: b.Namespace, Name: b.Cluster},
			Details: map[string]any{"reason": b.Reason}})
	})
	return replaced && err == nil, err
}

// Sent keeps the answer of the agent to b, "" for yes.
func (b *Brake) Sent(ctx context.Context, db *database.DB, refused string) error {
	_, err := db.Exec(ctx, "UPDATE change_brakes SET sent_at = now(), error = $2 WHERE id = $1", b.ID, refused)
	return err
}
