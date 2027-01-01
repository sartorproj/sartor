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

	// maxHeartbeats is how many Watchdogs one receiver can have.
	maxHeartbeats = 100

	// keepDeliveries is how long a delivery is known again. A receiver whose signatures
	// have no time refuses what is older, so it must not be shorter than that.
	keepDeliveries = 5 * 24 * time.Hour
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

// lose ends the alerts that should have been repeated, but weren't. One about a heartbeat
// isn't repeated. It ends after a week without anything new, or when the receiver isn't set
// up any more.
func (u *update) lose(ctx context.Context) error {
	// A long time without any of an alert that ended long ago says nothing about others now.
	rows, err := u.tx.Query(ctx, `UPDATE alert_signals s SET state = 'lost', state_at = NULL
		FROM alerts a, (SELECT coalesce(max(s.longest_gap), '0') AS gap FROM alert_signals s JOIN alerts a ON a.id = s.alert_id
			WHERE a.receiver = $1 AND NOT starts_with(s.fingerprint, $5) AND (s.state = 'firing' OR s.last_seen_at > $2::timestamptz - $4::interval)) l
		WHERE a.id = s.alert_id AND a.receiver = $1 AND a.ended_at IS NULL AND s.state = 'firing'
			AND s.last_seen_at < $2::timestamptz - CASE WHEN starts_with(s.fingerprint, $5) AND NOT $6 THEN $4::interval
				ELSE greatest($3::interval, 2 * least(l.gap, $4::interval)) END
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
	// gap is the longest interval that is taken for a regular one.
	gap time.Duration
	at  time.Time
	// age is for how long it had been firing at that time, or 0 if that isn't known.
	age time.Duration
	// late is the last interval that was too long, and lateAge how long it was over then.
	late, lateAge time.Duration
}

func (h heartbeat) id() string {
	return fmt.Sprintf("%s%s/%d/%d/%d/%d/%d", heartbeatPrefix, h.hash, h.cluster,
		h.gap/time.Second, h.age/time.Microsecond, h.late/time.Second, h.lateAge/time.Second)
}

// next is the heartbeat after it came again. One interval that is too long is an outage.
// A second one of about the same length, soon after the first, is how often it comes: the
// intervals before were shorter because something else in its group changed.
func (h heartbeat) next(now time.Time) heartbeat {
	interval := now.Sub(h.at)
	n := heartbeat{hash: h.hash, cluster: h.cluster, gap: h.gap, at: now, late: h.late, lateAge: h.lateAge + interval}
	if !h.missing(now) {
		n.gap = max(h.gap, min(interval, longestInterval))
		return n
	}
	if h.late > 0 && h.lateAge <= h.late && 2*max(interval, h.late) <= 3*min(interval, h.late) {
		n.gap = max(h.gap, min(interval, h.late, longestInterval))
	}
	n.late, n.lateAge = interval, 0
	return n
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
		if len(parts) != 6 {
			return nil
		}
		var n [6]int64
		for i := 1; i < len(parts); i++ {
			n[i], _ = strconv.ParseInt(parts[i], 10, 64)
		}
		list = append(list, heartbeat{
			hash: parts[0], cluster: n[1], at: at, gap: time.Duration(n[2]) * time.Second, age: time.Duration(n[3]) * time.Microsecond,
			late: time.Duration(n[4]) * time.Second, lateAge: time.Duration(n[5]) * time.Second,
		})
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
	known, leftOut := -1, 0
	for _, s := range signals {
		if s.Labels[labelAlertName] != watchdog {
			out = append(out, s)
			continue
		}
		hash := sha256.Sum256([]byte(s.Fingerprint))
		h := heartbeat{hash: hex.EncodeToString(hash[:16]), at: u.now}
		before, err := u.readHeartbeats(ctx, heartbeatPrefix+h.hash+"/")
		if err != nil {
			return nil, err
		}
		at := stateTime(s.Signal)
		if len(before) > 0 {
			if s.State != integration.Firing && !at.IsZero() && before[0].age > 0 && at.Before(before[0].at.Add(-before[0].age)) {
				continue // It is the end of the time before, and came late.
			}
			h = before[0].next(u.now)
		}
		h.cluster = 0
		if s.cluster != nil {
			h.cluster = *s.cluster
		}
		var gone, outdated bool
		err = u.tx.QueryRow(ctx, `SELECT count(*) > 0, coalesce(bool_or(s.starts_at >= $3 AND s.last_seen_at > $4), false)
			FROM alert_signals s JOIN alerts a ON a.id = s.alert_id WHERE a.receiver = $1 AND s.fingerprint = $2 AND s.state = 'firing'`,
			u.receiver, heartbeatPrefix+h.hash, s.StartsAt, u.now.Add(-lateFor)).Scan(&gone, &outdated)
		if err != nil {
			return nil, err
		}
		if s.State == integration.Firing && len(before) == 0 && outdated {
			continue // It was on its way since before the end that is known.
		}
		if len(before) == 0 && !gone {
			if known < 0 {
				if known, err = u.countHeartbeats(ctx); err != nil {
					return nil, err
				}
			}
			if known >= maxHeartbeats {
				leftOut++
				continue
			}
			known++
		}
		if s.StartsAt != nil {
			h.age = max(0, u.now.Sub(*s.StartsAt))
		}
		if _, err := u.tx.Exec(ctx, "DELETE FROM alert_deliveries WHERE receiver = $1 AND starts_with(delivery_id, $2)", u.receiver, heartbeatPrefix+h.hash+"/"); err != nil {
			return nil, err
		}
		if s.State == integration.Firing {
			if _, err := u.tx.Exec(ctx, "INSERT INTO alert_deliveries (receiver, delivery_id, received_at) VALUES ($1, $2, $3)", u.receiver, h.id(), u.now); err != nil {
				return nil, err
			}
			if !gone {
				continue
			}
		}
		news := h.signal(s.State != integration.Firing, u.now)
		if s.State != integration.Firing && !at.IsZero() {
			news.StartsAt = &at
		}
		out = append(out, news)
	}
	if leftOut > 0 {
		u.Log.Info("A receiver has too many alerts with the name Watchdog, so that new ones are left out", "receiver", u.receiver, "limit", maxHeartbeats, "leftOut", leftOut)
	}
	return out, nil
}

// missing tells whether it should have come again.
func (h heartbeat) missing(now time.Time) bool { return now.Sub(h.at) > h.limit() }

// limit is how long it can take until it comes again. The first interval isn't known yet.
func (h heartbeat) limit() time.Duration {
	if h.gap > 0 {
		return max(2*h.gap, settling/2)
	}
	return lostAfter
}

func (h heartbeat) signal(gone bool, now time.Time) placed {
	s := placed{Signal: integration.Signal{
		Type: integration.AlertSignal, Fingerprint: heartbeatPrefix + h.hash, GroupKey: heartbeatPrefix + h.hash, State: integration.Resolved, At: now,
		Severity: integration.Warning, Title: "The alert Watchdog has stopped",
		Description: "It always fires while alerts are evaluated and sent. Without it, others may not arrive either.",
		Labels:      map[string]string{labelAlertName: "WatchdogMissing"},
	}, place: place{unmatched: unmatchedWatchdog}}
	if gone {
		s.State, s.StartsAt = integration.Firing, &now
	}
	if h.cluster != 0 {
		s.cluster = &h.cluster
	}
	return s
}

// missing opens alerts for heartbeats that stopped. After a week it forgets them: with
// other labels, the same Watchdog is another one, and this one never comes back.
func (u *update) missing(ctx context.Context) error {
	all, err := u.readHeartbeats(ctx, heartbeatPrefix)
	if err != nil {
		return err
	}
	var signals []placed
	for _, h := range all {
		switch {
		case u.now.Sub(h.at) > h.limit()+longestInterval:
			if err := u.forget(ctx, h); err != nil {
				return err
			}
		case u.doors[u.receiver] != nil && h.missing(u.now): // Without the door, nobody can send anything.
			signals = append(signals, h.signal(true, u.now))
		}
	}
	if err := u.finish(ctx); err != nil {
		return err
	}
	return u.apply(ctx, signals)
}

func (u *update) forget(ctx context.Context, h heartbeat) error {
	if _, err := u.tx.Exec(ctx, "DELETE FROM alert_deliveries WHERE receiver = $1 AND starts_with(delivery_id, $2)", u.receiver, heartbeatPrefix+h.hash+"/"); err != nil {
		return err
	}
	rows, err := u.tx.Query(ctx, `UPDATE alert_signals s SET state = 'lost', state_at = NULL FROM alerts a
		WHERE a.id = s.alert_id AND a.receiver = $1 AND s.fingerprint = $2 AND s.state = 'firing' RETURNING s.alert_id`, u.receiver, heartbeatPrefix+h.hash)
	if err != nil {
		return err
	}
	var id string
	_, err = pgx.ForEachRow(rows, []any{&id}, func() error { u.touched[id] = true; return nil })
	return err
}

// countHeartbeats returns how many there are, with those that only have their alert.
func (u *update) countHeartbeats(ctx context.Context) (n int, err error) {
	return n, u.tx.QueryRow(ctx, `SELECT count(*) FROM (
			SELECT split_part(delivery_id, '/', 2) FROM alert_deliveries WHERE receiver = $1 AND starts_with(delivery_id, $2)
			UNION SELECT split_part(s.fingerprint, '/', 2) FROM alert_signals s JOIN alerts a ON a.id = s.alert_id
				WHERE a.receiver = $1 AND a.ended_at IS NULL AND s.state = 'firing' AND starts_with(s.fingerprint, $2)
		) h`, u.receiver, heartbeatPrefix).Scan(&n)
}
