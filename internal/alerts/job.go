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
package alerts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/jobs"
)

const (
	// Silence means nothing before twice the longest time that there was between two
	// deliveries of the same alert, and at least this.
	lostAfter = 24 * time.Hour
	// longestInterval is what counts of a longer one, after which Sartor was away itself.
	longestInterval = 7 * 24 * time.Hour
	// settling is how long after its start a server doesn't miss anything, because the
	// services have to notice first that it is there again.
	settling = time.Hour

	keepDeliveries = 3 * 24 * time.Hour
	batch          = 1000
)

// The alert that always fires, so that somebody notices when it doesn't. The rules that
// come with the Prometheus operator have it.
const (
	labelAlertName  = "alertname"
	watchdog        = "Watchdog"
	heartbeatPrefix = "watchdog/"
)

// Job marks alerts that the service doesn't report any more, and deletes old ones.
func (a *Alerts) Job() jobs.Kind {
	return jobs.Kind{Name: "alerts", Every: 10 * time.Minute, Timeout: 5 * time.Minute, Run: func(ctx context.Context, lease *jobs.Lease) error {
		return a.maintain(ctx, lease.InTx)
	}}
}

func (a *Alerts) maintain(ctx context.Context, inTx func(context.Context, func(pgx.Tx) error) error) error {
	var receivers []string
	err := a.DB.Query(ctx, func(rows pgx.Rows) error {
		var r string
		err := rows.Scan(&r)
		receivers = append(receivers, r)
		return err
	}, `SELECT receiver FROM alerts WHERE ended_at IS NULL UNION SELECT receiver FROM alert_deliveries WHERE delivery_id LIKE $1`, heartbeatPrefix+"%")
	if err != nil {
		return err
	}
	for _, receiver := range receivers {
		if !a.repeats(receiver) || time.Since(a.started) < settling {
			continue
		}
		err := inTx(ctx, func(tx pgx.Tx) error {
			u, err := a.begin(ctx, tx, receiver)
			if err != nil {
				return err
			}
			if err := u.lose(ctx); err != nil {
				return err
			}
			return u.missing(ctx)
		})
		if err != nil {
			return err
		}
	}
	for _, d := range []struct {
		from string
		args []any
	}{
		{"alerts WHERE ctid IN (SELECT ctid FROM alerts WHERE ended_at < now() - $1::interval LIMIT $2)", []any{KeepEnded, batch}},
		{"incidents WHERE ctid IN (SELECT ctid FROM incidents WHERE ended_at < now() - $1::interval LIMIT $2)", []any{KeepEnded, batch}},
		{"alert_deliveries WHERE ctid IN (SELECT ctid FROM alert_deliveries WHERE received_at < now() - $1::interval AND delivery_id NOT LIKE $3 LIMIT $2)",
			[]any{keepDeliveries, batch, heartbeatPrefix + "%"}},
	} {
		for deleted := int64(batch); deleted == batch; {
			err := inTx(ctx, func(tx pgx.Tx) error {
				tag, err := tx.Exec(ctx, "DELETE FROM "+d.from, d.args...)
				deleted = tag.RowsAffected()
				return err
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// lose ends the alerts that should have been repeated, but weren't. Those that are about
// a heartbeat aren't repeated, but end too when the receiver isn't set up any more.
func (u *update) lose(ctx context.Context) error {
	rows, err := u.tx.Query(ctx, `UPDATE alert_signals s SET state = 'lost', state_at = NULL
		FROM alerts a, (SELECT coalesce(max(s.longest_gap), '0') AS gap FROM alert_signals s JOIN alerts a ON a.id = s.alert_id WHERE a.receiver = $1) l
		WHERE a.id = s.alert_id AND a.receiver = $1 AND a.ended_at IS NULL AND s.state = 'firing'
			AND ($6 OR NOT starts_with(s.fingerprint, $5))
			AND s.last_seen_at < $2::timestamptz - greatest($3::interval, 2 * least(l.gap, $4::interval))
		RETURNING s.alert_id`, u.receiver, u.now, lostAfter, longestInterval, heartbeatPrefix, u.doors[u.receiver] == nil)
	if err != nil {
		return err
	}
	var id string
	if _, err := pgx.ForEachRow(rows, []any{&id}, func() error { u.touched[id] = true; return nil }); err != nil {
		return err
	}
	return u.finish(ctx)
}

// heartbeat is a row of alert_deliveries for an alert that always fires. Its id has what
// has to be known about it, because there is no alert.
type heartbeat struct {
	hash    string
	cluster int64
	gap     time.Duration
	at      time.Time
}

func (h heartbeat) id() string {
	return fmt.Sprintf("%s%s/%d/%d", heartbeatPrefix, h.hash, h.cluster, int64(h.gap/time.Second))
}

func (u *update) readHeartbeats(ctx context.Context, prefix string) (list []heartbeat, err error) {
	rows, err := u.tx.Query(ctx, "SELECT delivery_id, received_at FROM alert_deliveries WHERE receiver = $1 AND starts_with(delivery_id, $2)", u.receiver, prefix)
	if err != nil {
		return nil, err
	}
	var id string
	var at time.Time
	_, err = pgx.ForEachRow(rows, []any{&id, &at}, func() error {
		parts := strings.Split(strings.TrimPrefix(id, heartbeatPrefix), "/")
		if len(parts) != 3 {
			return nil
		}
		cluster, _ := strconv.ParseInt(parts[1], 10, 64)
		gap, _ := strconv.ParseInt(parts[2], 10, 64)
		list = append(list, heartbeat{hash: parts[0], cluster: cluster, gap: time.Duration(gap) * time.Second, at: at})
		return nil
	})
	return list, err
}

// heartbeats takes the alerts that always fire out of the signals. When one stops, that
// is the news, and when it is back, that ends.
func (u *update) heartbeats(ctx context.Context, signals []placed) ([]placed, error) {
	if !u.repeats(u.receiver) {
		return signals, nil
	}
	out := make([]placed, 0, len(signals))
	for _, s := range signals {
		if s.Labels[labelAlertName] != watchdog {
			out = append(out, s)
			continue
		}
		hash := sha256.Sum256([]byte(s.Fingerprint))
		h := heartbeat{hash: hex.EncodeToString(hash[:16]), at: u.now}
		if s.cluster != nil {
			h.cluster = *s.cluster
		}
		before, err := u.readHeartbeats(ctx, heartbeatPrefix+h.hash+"/")
		if err != nil {
			return nil, err
		}
		if len(before) > 0 {
			h.gap = max(before[0].gap, min(u.now.Sub(before[0].at), longestInterval))
			if before[0].missing(u.now) {
				h.gap = before[0].gap
			}
		}
		if _, err := u.tx.Exec(ctx, "DELETE FROM alert_deliveries WHERE receiver = $1 AND starts_with(delivery_id, $2)", u.receiver, heartbeatPrefix+h.hash+"/"); err != nil {
			return nil, err
		}
		if s.State == integration.Firing {
			if _, err := u.tx.Exec(ctx, "INSERT INTO alert_deliveries (receiver, delivery_id, received_at) VALUES ($1, $2, $3)", u.receiver, h.id(), u.now); err != nil {
				return nil, err
			}
			var gone bool
			err := u.tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM alert_signals s JOIN alerts a ON a.id = s.alert_id
				WHERE a.receiver = $1 AND s.fingerprint = $2 AND s.state = 'firing')`, u.receiver, heartbeatPrefix+h.hash).Scan(&gone)
			if err != nil {
				return nil, err
			}
			if !gone {
				continue
			}
		}
		out = append(out, h.signal(s.State != integration.Firing, u.now))
	}
	return out, nil
}

// missing tells whether it should have come again. The first interval isn't known yet.
func (h heartbeat) missing(now time.Time) bool {
	limit := lostAfter
	if h.gap > 0 {
		limit = max(2*h.gap, settling/2)
	}
	return now.Sub(h.at) > limit
}

func (h heartbeat) signal(gone bool, now time.Time) placed {
	s := placed{Signal: integration.Signal{
		Type: integration.AlertSignal, Fingerprint: heartbeatPrefix + h.hash, GroupKey: heartbeatPrefix + h.hash, State: integration.Resolved, At: now,
		Severity: integration.Warning, Title: "The alert Watchdog has stopped",
		Description: "It always fires while alerts are evaluated and sent. Without it, others may not arrive either.",
		Labels:      map[string]string{labelAlertName: "WatchdogMissing"},
	}, place: place{unmatched: "It is about the alerts themselves"}}
	if gone {
		s.State, s.StartsAt = integration.Firing, &now
	}
	if h.cluster != 0 {
		s.cluster = &h.cluster
	}
	return s
}

// missing opens alerts for heartbeats that stopped.
func (u *update) missing(ctx context.Context) error {
	if u.doors[u.receiver] == nil {
		return nil // Nobody can send anything.
	}
	all, err := u.readHeartbeats(ctx, heartbeatPrefix)
	if err != nil {
		return err
	}
	var signals []placed
	for _, h := range all {
		if h.missing(u.now) {
			signals = append(signals, h.signal(true, u.now))
		}
	}
	return u.apply(ctx, signals)
}
