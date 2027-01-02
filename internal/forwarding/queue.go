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

package forwarding

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/jobs"
)

// atOnce is how many new alerts are looked at in one transaction.
const atOnce = 200

// severities begin with the worst.
var severities = []string{"critical", "warning", "unknown", "info"}

// destination is one service.
type destination struct {
	*Queue
	id      string
	service integration.Forwarder
	how     integration.ForwardingRules
}

// settle brings the queue up to date with the alerts.
func (d *destination) settle(ctx context.Context, lease *jobs.Lease) error {
	return lease.InTx(ctx, func(tx pgx.Tx) error {
		// First, because an alert that is back takes the row that the others would add for it.
		if err := d.lose(ctx, tx); err != nil {
			return err
		}
		if err := d.appear(ctx, tx); err != nil {
			return err
		}
		if err := d.end(ctx, tx); err != nil {
			return err
		}
		if err := d.worsen(ctx, tx); err != nil {
			return err
		}
		return d.add(ctx, tx)
	})
}

// worsen lets the service know at once of an alert that is worse than it was told. The updates begin
// again, so that this is tried more than once.
func (d *destination) worsen(ctx context.Context, tx pgx.Tx) error {
	if !d.canUpdate() {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE alert_forwards f SET severity = a.severity, update_at = now(), updates = 0 FROM alerts a
		WHERE f.integration = $1 AND f.state = 'sent' AND a.id = f.alert_id AND a.generation = f.generation AND a.state = 'firing'
			AND array_position($2::text[], a.severity) < array_position($2::text[], f.severity)`, d.id, severities)
	return err
}

// appear notes that the service is set up. If that is new, or if other alerts are wanted now, those
// that fire already stay out, because people would get all of them at once.
func (d *destination) appear(ctx context.Context, tx pgx.Tx) error {
	tag, err := tx.Exec(ctx, "INSERT INTO forward_destinations (integration, filter) VALUES ($1, $2) ON CONFLICT DO NOTHING", d.id, d.how.Filter)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		_, err := tx.Exec(ctx, `INSERT INTO alert_forwards AS f (alert_id, integration, generation, key, title, severity, state)
			SELECT id, $1, generation, '', title, severity, 'skipped' FROM alerts WHERE receiver = $2 AND ended_at IS NULL AND generation > 0
			ON CONFLICT (alert_id, integration, generation) DO UPDATE SET state = 'skipped' WHERE f.state = 'filtered' OR f.state = 'waiting' AND NOT f.maybe_open`,
			d.id, source)
		return err
	}
	var filter string
	if err := tx.QueryRow(ctx, "SELECT filter FROM forward_destinations WHERE integration = $1", d.id).Scan(&filter); err != nil {
		return err
	}
	if filter != d.how.Filter {
		if _, err := tx.Exec(ctx, "UPDATE alert_forwards SET state = 'skipped' WHERE integration = $1 AND state = 'filtered'", d.id); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE forward_destinations SET filter = $2, seen_at = now()
		WHERE integration = $1 AND (filter <> $2 OR seen_at < now() - interval '1 minute')`, d.id, d.how.Filter)
	return err
}

// lose notes which alerts aren't reported any more. Nobody knows whether they are over, so the
// service isn't told that. One that comes back is still the same there.
func (d *destination) lose(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `UPDATE alert_forwards f SET state = 'lost' FROM alerts a
		WHERE f.integration = $1 AND f.state = 'sent' AND a.id = f.alert_id AND a.generation = f.generation AND a.state = 'lost'`, d.id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE alert_forwards f SET state = 'sent', generation = a.generation FROM alerts a
		WHERE f.integration = $1 AND f.state = 'lost' AND a.id = f.alert_id AND a.generation > f.generation AND a.state = 'firing'`, d.id)
	return err
}

// end lets the service know of what is over, if it can have heard of it.
func (d *destination) end(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `UPDATE alert_forwards f SET state = 'waiting', resolving = true, attempts = 0, wanted_at = now(), next_attempt_at = now(),
			finished_at = NULL, update_at = NULL, error_code = '', error = ''
		WHERE f.integration = $1 AND f.state IN ('waiting', 'sent', 'lost', 'failed') AND f.maybe_open AND NOT f.resolving
			AND NOT EXISTS (SELECT FROM alerts a WHERE a.id = f.alert_id AND a.generation = f.generation AND a.state IN ('firing', 'lost'))`, d.id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE alert_forwards f SET state = 'done', finished_at = now()
		WHERE f.integration = $1 AND f.state = 'waiting' AND NOT f.maybe_open AND NOT f.resolving
			AND NOT EXISTS (SELECT FROM alerts a WHERE a.id = f.alert_id AND a.generation = f.generation AND a.state = 'firing')`, d.id)
	return err
}

// candidate is an alert that fires, and for which it isn't decided whether it is sent.
type candidate struct {
	id, title, severity string
	generation          int32
	// old is true for one that fired already long before the service was set up.
	old bool
}

// add decides which of the alerts that fire are sent. One that was left out is looked at again when
// something was heard of it, or when it got worse than it was.
func (d *destination) add(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `SELECT a.id, a.title, a.severity, a.generation, f.alert_id IS NULL AND a.generation = 1 AND a.opened_at < s.since - $3::interval
		FROM alerts a JOIN forward_destinations s ON s.integration = $1
			LEFT JOIN alert_forwards f ON f.alert_id = a.id AND f.integration = $1 AND f.generation = a.generation
		WHERE a.receiver = $2 AND a.ended_at IS NULL AND a.generation > 0 AND (f.alert_id IS NULL OR f.state = 'filtered' AND a.last_seen_at > f.looked_at
			OR f.state = 'skipped' AND array_position($4::text[], a.severity) < array_position($4::text[], f.severity))
		ORDER BY array_position($4::text[], a.severity), a.opened_at, a.id LIMIT $5`, d.id, source, d.timing.old, severities, atOnce)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (c candidate, err error) {
		return c, row.Scan(&c.id, &c.title, &c.severity, &c.generation, &c.old)
	})
	if err != nil || len(list) == 0 {
		return err
	}
	ids := make([]string, 0, len(list))
	for _, c := range list {
		ids = append(ids, c.id)
	}
	labels, err := labelsOf(ctx, tx, ids)
	if err != nil {
		return err
	}
	for _, c := range list {
		state := "waiting"
		switch {
		case !d.how.Matches(integration.Severity(c.severity), labels[c.id]):
			state = "filtered"
		case c.old:
			state = "skipped"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO alert_forwards (alert_id, integration, generation, key, title, severity, state, looked_at, wait_until, receiver)
			SELECT $1, $2, $3, $4, $5, $6, $7, last_seen_at, now() + $8::interval, $9 FROM alerts WHERE id = $1
			ON CONFLICT (alert_id, integration, generation) DO UPDATE SET key = $4, title = $5, severity = $6, state = $7,
				looked_at = excluded.looked_at, wait_until = excluded.wait_until, receiver = excluded.receiver, wanted_at = now(), next_attempt_at = now()`,
			c.id, d.id, c.generation, integration.ForwardKey(c.id, c.generation), c.title, c.severity, state, d.timing.patience, d.how.Receiver); err != nil {
			return err
		}
	}
	return nil
}

// labelsOf returns the labels of the signals that fire, by alert.
func labelsOf(ctx context.Context, tx pgx.Tx, ids []string) (map[string][]map[string]string, error) {
	rows, err := tx.Query(ctx, "SELECT alert_id, labels FROM alert_signals WHERE alert_id = ANY($1) AND state = 'firing'", ids)
	if err != nil {
		return nil, err
	}
	all := map[string][]map[string]string{}
	var id string
	var labels map[string]string
	_, err = pgx.ForEachRow(rows, []any{&id, &labels}, func() error {
		all[id] = append(all[id], labels)
		labels = nil
		return nil
	})
	return all, err
}

// forward is a row that something is to be sent for.
type forward struct {
	alert, key, title, severity string
	generation                  int32
	resolving, maybeOpen        bool
	attempts, updates, logLines int
	// patient is true while it can wait for what is being found out.
	patient bool
	hash    string
	sent    bool
}

const forwardSQL = `SELECT f.alert_id, f.key, f.title, f.severity, f.generation, f.resolving, f.maybe_open, f.attempts, f.updates, f.log_lines,
	f.wait_until > now(), f.content_hash, f.sent_at IS NOT NULL
	FROM alert_forwards f JOIN forward_destinations d ON d.integration = f.integration
	WHERE f.integration = $1 AND (d.paused_until IS NULL OR d.paused_until <= now()) AND `

// firesSQL is whether the alert of f still fires, and not again. What is over isn't sent as firing.
const firesSQL = `EXISTS (SELECT FROM alerts a WHERE a.id = f.alert_id AND a.generation = f.generation AND a.state = 'firing')`

// next returns the row whose turn it is, or nil. Ends and critical alerts come first.
func (d *destination) next(ctx context.Context) (*forward, error) {
	return d.one(ctx, forwardSQL+"f.state = 'waiting' AND f.next_attempt_at <= now() AND (f.resolving OR "+firesSQL+`)
		ORDER BY (f.resolving OR f.severity = 'critical') DESC, f.next_attempt_at, f.alert_id, f.generation LIMIT 1`, d.id)
}

// outdated returns an alert that was sent and that there can be more to say about, or nil.
func (d *destination) outdated(ctx context.Context) (*forward, error) {
	return d.one(ctx, forwardSQL+"f.state = 'sent' AND f.update_at <= now() AND "+firesSQL+" ORDER BY f.update_at, f.alert_id LIMIT 1", d.id)
}

func (d *destination) one(ctx context.Context, sql string, args ...any) (*forward, error) {
	var f *forward
	err := d.DB.Query(ctx, func(rows pgx.Rows) error {
		f = &forward{}
		return rows.Scan(&f.alert, &f.key, &f.title, &f.severity, &f.generation, &f.resolving, &f.maybeOpen, &f.attempts, &f.updates, &f.logLines,
			&f.patient, &f.hash, &f.sent)
	}, sql, args...)
	return f, err
}

// errOver means that the alert changed since it was read, so that nothing is sent.
var errOver = errors.New("the alert is another one by now")
