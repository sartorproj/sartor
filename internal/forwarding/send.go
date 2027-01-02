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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/redact"
)

// run sends what is due, one after the other.
func (d *destination) run(ctx context.Context, lease *jobs.Lease) error {
	for until := time.Now().Add(d.timing.run); time.Now().Before(until); {
		// An alert can end at any time, and then it isn't sent any more.
		if err := d.settle(ctx, lease); err != nil {
			return err
		}
		sent, more, err := d.sendNext(ctx, lease)
		if err != nil || !more {
			return err
		}
		if !sent {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d.how.Every):
		}
	}
	return nil
}

// sendNext sends what is due. more is false when nothing is, and sent is true if there was a request.
func (d *destination) sendNext(ctx context.Context, lease *jobs.Lease) (sent, more bool, err error) {
	f, err := d.next(ctx)
	if err != nil {
		return false, false, err
	}
	if f == nil {
		return d.update(ctx, lease)
	}
	a, complete, err := d.content(ctx, f)
	switch {
	case err != nil:
		return false, false, err
	case !complete && f.patient && !f.resolving:
		return false, true, lease.InTx(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE alert_forwards SET next_attempt_at = least(now() + $4::interval, wait_until)
				WHERE alert_id = $1 AND integration = $2 AND generation = $3`, f.alert, d.id, f.generation, d.timing.look)
			return err
		})
	}
	// The attempt counts before anything is sent, so that a server that stops in between has used
	// it up, and so that the end is sent later if this has no answer.
	err = lease.InTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE alert_forwards f SET attempts = attempts + 1, maybe_open = true, title = $6, next_attempt_at = now() + $5::interval
			WHERE alert_id = $1 AND integration = $2 AND generation = $3 AND attempts = $4 AND state = 'waiting' AND (resolving OR `+firesSQL+")",
			f.alert, d.id, f.generation, f.attempts, backoff(d.timing.backoff, f.attempts, maxBackoff), a.Message.Title)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errOver
		}
		return d.recordLogs(ctx, tx, f, a)
	})
	if errors.Is(err, errOver) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	// What was started ends also when the server stops.
	ctx = context.WithoutCancel(ctx)
	problem := d.send(ctx, a)
	ctx, cancel := context.WithTimeout(ctx, saveTime)
	defer cancel()
	return true, true, lease.InTx(ctx, func(tx pgx.Tx) error { return d.save(ctx, tx, f, a, problem) })
}

func (d *destination) send(ctx context.Context, a integration.ForwardedAlert) error {
	ctx, cancel := context.WithTimeout(ctx, d.timing.request)
	defer cancel()
	return d.service.Forward(ctx, a)
}

func backoff(first time.Duration, attempts int, longest time.Duration) time.Duration {
	return min(first<<min(attempts, 10), longest)
}

// save notes what became of an attempt.
func (d *destination) save(ctx context.Context, tx pgx.Tx, f *forward, a integration.ForwardedAlert, problem error) error {
	// Before the locks of the rows, in the same order as everywhere.
	if err := checks.Delivered(ctx, tx, d.id, problem); err != nil {
		return err
	}
	if problem == nil {
		return d.succeeded(ctx, tx, f, a)
	}
	again, err := d.pause(ctx, tx, problem)
	if err != nil {
		return err
	}
	text := short(problem)
	// A service that refuses an alert doesn't have it now, unless it had it before.
	refused := !errors.Is(problem, integration.ErrUnavailable) && integration.CodeOf(problem) != integration.CodeUnavailable
	maybeOpen := f.maybeOpen || !refused
	code := integration.CodeOf(problem)
	var late bool
	if err := tx.QueryRow(ctx, "SELECT wanted_at < now() - $4::interval FROM alert_forwards WHERE alert_id = $1 AND integration = $2 AND generation = $3",
		f.alert, d.id, f.generation, d.timing.giveUp).Scan(&late); err != nil {
		return err
	}
	if again && !late {
		_, err := tx.Exec(ctx, `UPDATE alert_forwards f SET maybe_open = $4, error_code = $5, error = $6, attempts = attempts - CASE WHEN $5 = 'rateLimited' THEN 1 ELSE 0 END,
				next_attempt_at = greatest(next_attempt_at, (SELECT paused_until FROM forward_destinations WHERE integration = $2 AND $5 = 'rateLimited'))
			WHERE alert_id = $1 AND integration = $2 AND generation = $3`, f.alert, d.id, f.generation, maybeOpen, string(code), text)
		return err
	}
	d.Log.Info("Giving up on forwarding an alert", "alert", f.alert, "integration", d.id, "resolved", f.resolving, "attempts", f.attempts+1, "problem", text)
	_, err = tx.Exec(ctx, `UPDATE alert_forwards SET state = 'failed', finished_at = now(), maybe_open = $4, error_code = $5, error = $6
		WHERE alert_id = $1 AND integration = $2 AND generation = $3`, f.alert, d.id, f.generation, maybeOpen, string(code), text)
	return err
}

func (d *destination) succeeded(ctx context.Context, tx pgx.Tx, f *forward, a integration.ForwardedAlert) error {
	var failures int
	if err := tx.QueryRow(ctx, `UPDATE forward_destinations d SET failures = 0, paused_until = NULL, last_sent_at = now()
		FROM (SELECT failures FROM forward_destinations WHERE integration = $1 FOR UPDATE) old WHERE integration = $1 RETURNING old.failures`, d.id).Scan(&failures); err != nil {
		return err
	}
	// After an outage nobody has to wait for the next attempt. A single failure can be that of one
	// alert, which would then come before all others again and again.
	if failures > 2 {
		if _, err := tx.Exec(ctx, "UPDATE alert_forwards SET next_attempt_at = now() WHERE integration = $1 AND state = 'waiting' AND error_code IN ('unavailable', 'unauthorized', 'rejected')", d.id); err != nil {
			return err
		}
	}
	if f.resolving {
		_, err := tx.Exec(ctx, `UPDATE alert_forwards SET state = 'done', maybe_open = false, sent_at = now(), finished_at = now(), error_code = '', error = ''
			WHERE alert_id = $1 AND integration = $2 AND generation = $3`, f.alert, d.id, f.generation)
		return err
	}
	var next *time.Duration
	if d.canUpdate() {
		next = &d.timing.updates[0]
	}
	_, err := tx.Exec(ctx, `UPDATE alert_forwards SET state = 'sent', sent_at = now(), error_code = '', error = '', content_hash = $4, updates = 0, update_at = now() + $5::interval
		WHERE alert_id = $1 AND integration = $2 AND generation = $3`, f.alert, d.id, f.generation, hashOf(a), next)
	return err
}

// pause lets all alerts wait if a problem isn't about one of them, and tells whether trying again
// can help.
func (d *destination) pause(ctx context.Context, tx pgx.Tx, problem error) (again bool, err error) {
	var limited *integration.RateLimited
	var failures int
	if err := tx.QueryRow(ctx, "SELECT failures FROM forward_destinations WHERE integration = $1 FOR UPDATE", d.id).Scan(&failures); err != nil {
		return false, err
	}
	wait := time.Duration(0)
	switch code := integration.CodeOf(problem); {
	case errors.As(problem, &limited):
		again, wait = true, cmp.Or(max(limited.After, 0), limitedFor)
	// What the settings are to blame for is as wrong for all others.
	case code == integration.CodeUnavailable, code == integration.CodeUnauthorized, errors.Is(problem, integration.ErrGone):
		again, wait = true, backoff(d.timing.pause, failures, maxPause)
		failures++
	}
	_, err = tx.Exec(ctx, `UPDATE forward_destinations SET failures = $2, last_error = $3, last_error_at = now(),
		paused_until = CASE WHEN $4::interval > '0' THEN now() + $4::interval ELSE paused_until END WHERE integration = $1`, d.id, failures, short(problem), wait)
	return again, err
}

func short(problem error) string {
	text := []rune(redact.Text(problem.Error()))
	if len(text) > maxError {
		return string(text[:maxError]) + "…"
	}
	return string(text)
}

// content returns what is known about an alert now, and whether all of it is there.
func (d *destination) content(ctx context.Context, f *forward) (a integration.ForwardedAlert, complete bool, err error) {
	a = integration.ForwardedAlert{Key: f.key, ID: f.alert, Message: integration.Message{Title: f.title, Severity: integration.Severity(f.severity), State: integration.Firing}}
	if f.resolving {
		a.Message.State = integration.Resolved
	}
	s, err := d.Summary(ctx, f.alert)
	if err != nil || s == nil || s.Generation != f.generation {
		return a, true, err // What is known is about another time that it fired.
	}
	state := a.Message.State
	a.Message = s.Message
	a.Message.State, a.Message.Key = state, f.key
	a.URL, a.StartsAt, a.Cluster, a.Namespace, a.Kind, a.Name = s.URL, s.StartsAt, s.Cluster, s.Namespace, s.Kind, s.Name
	complete = s.Complete
	if a.Labels, err = d.labels(ctx, f); err != nil {
		return a, false, err
	}
	if d.Logs == nil || d.how.LogLines == 0 || f.resolving {
		return a, complete, nil
	}
	logs, ready, err := d.Logs(ctx, f.alert, d.how.LogLines)
	if err != nil {
		d.Log.Error(err, "Unable to read the logs of an alert that is forwarded", "alert", f.alert)
		return a, complete, nil // People have to hear of it also without them.
	}
	for _, l := range logs {
		a.Logs = append(a.Logs, integration.LogExcerpt{From: l.From, Lines: l.Lines})
	}
	return a, complete && ready, nil
}

// maxValues is how many values of a label are named.
const maxValues = 10

// labels are those of all alerts in the group that fire, or that fired if none does any more.
func (d *destination) labels(ctx context.Context, f *forward) (map[string]string, error) {
	values, left := map[string][]string{}, map[string]bool{}
	err := d.DB.Query(ctx, func(rows pgx.Rows) error {
		var labels map[string]string
		if err := rows.Scan(&labels); err != nil {
			return err
		}
		for name, value := range labels {
			switch {
			case slices.Contains(values[name], value):
			case len(values[name]) < maxValues:
				values[name] = append(values[name], value)
			default:
				left[name] = true
			}
		}
		return nil
	}, `SELECT labels FROM alert_signals s WHERE alert_id = $1
		AND (state = 'firing' OR NOT EXISTS (SELECT FROM alert_signals WHERE alert_id = $1 AND state = 'firing')) ORDER BY starts_at, fingerprint`, f.alert)
	out := map[string]string{}
	for name, list := range values {
		out[name] = strings.Join(list, ", ")
		if left[name] {
			out[name] += ", …"
		}
	}
	return out, err
}

func hashOf(a integration.ForwardedAlert) string {
	body, _ := json.Marshal(a)
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// recordLogs notes who got lines of logs, as when somebody reads them. Without that, they aren't
// sent.
func (d *destination) recordLogs(ctx context.Context, tx pgx.Tx, f *forward, a integration.ForwardedAlert) error {
	lines := 0
	containers := make([]string, 0, len(a.Logs))
	for _, l := range a.Logs {
		lines += len(l.Lines)
		containers = append(containers, l.From)
	}
	if lines <= f.logLines {
		return nil
	}
	if _, err := tx.Exec(ctx, "UPDATE alert_forwards SET log_lines = $4 WHERE alert_id = $1 AND integration = $2 AND generation = $3", f.alert, d.id, f.generation, lines); err != nil {
		return err
	}
	return audit.Record(ctx, tx, audit.Event{
		Actor: actor.Actor{Kind: actor.System, Name: "sartor", Origin: actor.OriginAPI}, Action: audit.AlertLogsRead, Result: audit.Succeeded,
		Object:  audit.Object{Type: audit.TypeAlert, ID: f.alert, Cluster: a.Cluster, Namespace: a.Namespace, Kind: a.Kind, Name: a.Name},
		Details: map[string]any{"containers": containers, "lines": lines, "integration": d.id},
	})
}

func (d *destination) canUpdate() bool {
	r, ok := d.service.(integration.StateReader)
	return ok && r.CanRead()
}

// update tells more about an alert that was sent. Only a service that can say whether the alert still
// fires there gets any, because somebody can have resolved it, and this would open it again. What
// fails is only tried again when the next update is due.
func (d *destination) update(ctx context.Context, lease *jobs.Lease) (sent, more bool, err error) {
	if !d.canUpdate() {
		return false, false, nil
	}
	f, err := d.outdated(ctx)
	if err != nil || f == nil {
		return false, false, err
	}
	a, _, err := d.content(ctx, f)
	if err != nil {
		return false, false, err
	}
	var next *time.Duration
	if f.updates+1 < len(d.timing.updates) {
		next = new(d.timing.updates[f.updates+1] - d.timing.updates[f.updates])
	}
	if err := lease.InTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE alert_forwards SET updates = updates + 1, update_at = now() + $4::interval
			WHERE alert_id = $1 AND integration = $2 AND generation = $3`, f.alert, d.id, f.generation, next)
		return err
	}); err != nil || hashOf(a) == f.hash {
		return false, true, err
	}
	asking, cancel := context.WithTimeout(ctx, d.timing.request)
	defer cancel()
	fires, unreadable := d.service.(integration.StateReader).Fires(asking, f.key)
	var problem error
	if unreadable == nil && fires {
		err := lease.InTx(ctx, func(tx pgx.Tx) error {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM alert_forwards f WHERE alert_id = $1 AND integration = $2 AND generation = $3
				AND state = 'sent' AND `+firesSQL+`)`, f.alert, d.id, f.generation).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return errOver
			}
			return d.recordLogs(ctx, tx, f, a)
		})
		if errors.Is(err, errOver) {
			return true, true, nil
		}
		if err != nil {
			return false, false, err
		}
		problem = d.send(context.WithoutCancel(ctx), a)
	}
	ctx, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), saveTime)
	defer cancelSave()
	return true, true, lease.InTx(ctx, func(tx pgx.Tx) error {
		if unreadable != nil {
			// Alerts can still be sent when they can't be read.
			_, err := tx.Exec(ctx, "UPDATE forward_destinations SET last_error = $2, last_error_at = now() WHERE integration = $1", d.id,
				short(fmt.Errorf("unable to see whether an alert still fires there: %w", unreadable)))
			return err
		}
		if problem != nil {
			_, err := d.pause(ctx, tx, problem)
			return err
		}
		if !fires { // Whoever resolved it there knows enough.
			_, err := tx.Exec(ctx, "UPDATE alert_forwards SET update_at = NULL WHERE alert_id = $1 AND integration = $2 AND generation = $3", f.alert, d.id, f.generation)
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE alert_forwards SET content_hash = $4 WHERE alert_id = $1 AND integration = $2 AND generation = $3", f.alert, d.id, f.generation, hashOf(a))
		return err
	})
}
