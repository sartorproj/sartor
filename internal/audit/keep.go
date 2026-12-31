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
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/jobs"
)

const (
	pruneEvery = 24 * time.Hour
	// pruneBatch is how many events are deleted at once, each time with an event about it.
	pruneBatch = 20000
	// outputEvery is how often new events are printed.
	outputEvery = 5 * time.Second
	outputBatch = 500
)

// Prune returns the job that deletes the events that are older than keep.
func Prune(keep time.Duration) jobs.Kind {
	return pruneIn(keep, pruneBatch)
}

func pruneIn(keep time.Duration, batch int) jobs.Kind {
	return jobs.Kind{Name: "prune-audit-log", Every: pruneEvery, Timeout: 10 * time.Minute, Run: func(ctx context.Context, lease *jobs.Lease) error {
		before := time.Now().Add(-keep)
		for {
			var deleted int64
			err := lease.InTx(ctx, func(tx pgx.Tx) error {
				tag, err := tx.Exec(ctx, `DELETE FROM audit_events WHERE id IN (
					SELECT id FROM audit_events WHERE occurred_at < $1 ORDER BY occurred_at LIMIT $2)`, before, batch)
				if deleted = tag.RowsAffected(); err != nil || deleted == 0 {
					return err
				}
				return Record(ctx, tx, Event{
					Action: LogPrune, Object: Object{Type: TypeAuditLog},
					Details: map[string]any{"events": deleted, "before": before.UTC(), "retention": keep.String()},
				})
			})
			if err != nil || deleted < int64(batch) {
				return err
			}
		}
	}}
}

// SetOutput says whether events are also printed from now on, by all servers.
func (l *Log) SetOutput(ctx context.Context, on bool) error {
	return l.db.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "UPDATE audit_log SET to_output = $1 WHERE to_output <> $1", on); err != nil || on {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM audit_output")
		return err
	})
}

// Output returns the job that prints each event as one line of JSON to w. After a failure
// it can print some of them again.
func Output(w io.Writer) jobs.Kind {
	return jobs.Kind{Name: "print-audit-log", Every: outputEvery, Timeout: time.Minute, Run: func(ctx context.Context, lease *jobs.Lease) error {
		for {
			printed := 0
			err := lease.InTx(ctx, func(tx pgx.Tx) (err error) {
				printed, err = printEvents(ctx, tx, w)
				return err
			})
			if err != nil || printed < outputBatch {
				return err
			}
		}
	}}
}

func printEvents(ctx context.Context, tx pgx.Tx, w io.Writer) (int, error) {
	rows, err := tx.Query(ctx, "SELECT "+EventColumns+` FROM audit_output o JOIN audit_events e ON e.id = o.event_id
		ORDER BY e.occurred_at, e.id LIMIT $1`, outputBatch)
	if err != nil {
		return 0, err
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (e Event, err error) {
		err = row.Scan(EventFields(&e)...)
		e.Time = e.Time.UTC()
		return e, err
	})
	if err != nil {
		return 0, err
	}
	ids := make([]string, 0, len(events))
	encoder := json.NewEncoder(w)
	for _, e := range events {
		if err := encoder.Encode(e); err != nil {
			return 0, err
		}
		ids = append(ids, e.ID)
	}
	_, err = tx.Exec(ctx, "DELETE FROM audit_output WHERE event_id = ANY($1)", ids)
	return len(events), err
}

// RecordSettings records which of the settings are others than at the last start of a
// server. Those of the first start are only kept.
func RecordSettings(ctx context.Context, tx pgx.Tx, settings map[string]any) error {
	if _, err := tx.Exec(ctx, "LOCK TABLE server_settings IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return err
	}
	var encoded []byte
	err := tx.QueryRow(ctx, "SELECT settings FROM server_settings").Scan(&encoded)
	first := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !first {
		return err
	}
	var before map[string]any
	if !first {
		if err := json.Unmarshal(encoded, &before); err != nil {
			return err
		}
	}
	changes := Compare(before, settings)
	if !first && len(changes) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO server_settings (settings) VALUES ($1)
		ON CONFLICT (only_row) DO UPDATE SET settings = excluded.settings, updated_at = now()`, settings); err != nil || first {
		return err
	}
	return Record(ctx, tx, Event{Action: SettingsUpdate, Object: Object{Type: TypeSettings}, Changes: changes})
}
