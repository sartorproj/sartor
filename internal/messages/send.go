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

package messages

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/redact"
)

const (
	sendEvery = time.Second
	// sendTime is how long one run starts new requests. A run takes a little longer, and
	// must be over before the lease is.
	sendTime    = 20 * time.Second
	requestTime = 15 * time.Second
	saveTime    = 5 * time.Second
	leaseTime   = 2 * time.Minute
	// atOnce is how many channels are sent to at the same time. The messages to one follow
	// each other.
	atOnce = 20

	cleanEvery   = time.Hour
	keepFinished = 30 * 24 * time.Hour
	// giveUpAfter is for messages that nobody tried to send in all that time, for example
	// because no server was running.
	giveUpAfter = 24 * time.Hour
	// fallbackAfter is when the second destination gets a message too.
	fallbackAfter = 5 * time.Minute
	// lateAfter is when a message says that it is late.
	lateAfter = time.Hour
	maxError  = 500
)

// delays are the times between the attempts, a day in all.
var delays = []time.Duration{
	10 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour,
	2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 8 * time.Hour,
}

// maxAttempts is how often a message is tried.
var maxAttempts = len(delays) + 1

// Sender sends the messages in a Store.
type Sender struct {
	*Store
	log logr.Logger

	mu sync.Mutex
	// notBefore is when something can be sent to a destination again, or to an integration
	// as a whole, which is one without a channel and with whole set. It only saves
	// questions: what counts is in the database, for all servers.
	notBefore map[target]time.Time
}

type target struct {
	Destination
	whole bool
}

func (t target) key() string {
	if t.whole {
		return t.Integration
	}
	return t.Integration + "/" + t.Channel
}

// pauseKind is that of rows in jobs which nobody runs: Runner and Pool only take kinds that
// they know. Such a row is due when something can be sent to a target again.
const pauseKind = "pause-messages"

// NewSender returns a sender for the messages in store.
func NewSender(store *Store, log logr.Logger) *Sender {
	return &Sender{Store: store, log: log.WithName("messages"), notBefore: map[target]time.Time{}}
}

// Jobs returns the job that removes old messages, and the one that sends if a chat is set
// up. That one needs a Runner of its own, because other jobs would have to wait for slow
// services.
func (s *Sender) Jobs() []jobs.Kind {
	kinds := []jobs.Kind{{Name: "clean-messages", Every: cleanEvery, Timeout: leaseTime, Run: s.clean}}
	for range integration.Each[integration.Messenger](s.integrations) {
		return append(kinds, jobs.Kind{Name: "send-messages", Every: sendEvery, Timeout: leaseTime, Run: s.run})
	}
	return kinds
}

// clean also works when the settings of a chat were removed. What is needed to change a
// message stays as long as its alert is firing, and messages with the same key go together.
func (s *Sender) clean(ctx context.Context, lease *jobs.Lease) error {
	if len(s.Jobs()) == 1 { // Otherwise the other job does it.
		if err := s.settle(ctx, lease); err != nil {
			return err
		}
	}
	return lease.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM messages m WHERE state <> 'pending' AND finished_at < now() - $1::interval
			AND NOT EXISTS (SELECT FROM alerts WHERE id = m.alert_id AND ended_at IS NULL)
			AND NOT EXISTS (SELECT FROM messages n WHERE `+family("n.key", "split_part(m.key, '#', 1)")+`
				AND (n.state = 'pending' OR n.finished_at >= now() - $1::interval))`, keepFinished); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM jobs WHERE kind = $1 AND run_at < now() - $2::interval", pauseKind, cleanEvery)
		return err
	})
}

func (s *Sender) run(ctx context.Context, lease *jobs.Lease) error {
	if err := s.settle(ctx, lease); err != nil {
		return err
	}
	due, err := s.due(ctx)
	if err != nil {
		return err
	}
	until := time.Now().Add(sendTime)
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(atOnce)
	for _, to := range due {
		m, ok := integration.Find[integration.Messenger](s.integrations, to.Integration)
		if !ok {
			continue
		}
		group.Go(func() error {
			for s.wait(ctx, to, until) {
				if again, err := s.sendNext(ctx, lease, m, to); err != nil || !again {
					return err
				}
			}
			return ctx.Err()
		})
	}
	return group.Wait()
}

// settle decides about the messages that wait for too long. The second destination comes
// first, because it doesn't get what was given up.
func (s *Sender) settle(ctx context.Context, lease *jobs.Lease) error {
	if err := s.redirect(ctx, lease); err != nil {
		return err
	}
	return giveUp(ctx, lease)
}

// redirect gives messages that wait for too long to their second destination too. Those
// that somebody is changing have their turn in the next run. A message that another one
// follows says what isn't right any more.
func (s *Sender) redirect(ctx context.Context, lease *jobs.Lease) error {
	withoutThreads := []string{}
	for id, m := range integration.Each[integration.Messenger](s.integrations) {
		if !m.Limits().CanThread {
			withoutThreads = append(withoutThreads, id)
		}
	}
	return lease.InTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT key, coalesce(alert_id, ''), integration, destination, content::text, `+wantedAt+` FROM messages m
			WHERE state = 'pending' AND `+wantedAt+` < now() - $1::interval AND content->'Fallback' IS NOT NULL
				AND NOT (content ? 'ReplyTo' AND content->'Fallback'->>'Integration' = ANY($3))
				AND NOT EXISTS (SELECT FROM messages WHERE key = split_part(m.key, '#', 1) || $2)
				AND NOT EXISTS (SELECT FROM messages n WHERE `+family("n.key", "split_part(m.key, '#', 1)")+` AND n.id > m.id)
			ORDER BY id LIMIT 1000 FOR UPDATE OF m SKIP LOCKED`, fallbackAfter, instead, withoutThreads)
		if err != nil {
			return err
		}
		waiting, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (m Message, err error) {
			var content string
			if err := row.Scan(&m.Key, &m.Alert, &m.To.Integration, &m.To.Channel, &content, &m.since); err != nil {
				return m, err
			}
			if m.read(content) != nil {
				m.Fallback = nil // Sending it fails, and must not keep the others from it.
			}
			return m, nil
		})
		if err != nil {
			return err
		}
		for _, m := range waiting {
			if m.Fallback == nil {
				continue
			}
			if err := s.put(ctx, tx, m.second()); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *Message) read(content string) error {
	var c stored
	err := json.Unmarshal([]byte(content), &c)
	m.Content, m.ReplyTo, m.Fallback, m.shown = c.Message, c.ReplyTo, c.Fallback, c.Shown
	return err
}

func giveUp(ctx context.Context, lease *jobs.Lease) error {
	return lease.InTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE messages SET state = 'failed', finished_at = now(), error_code = $3,
				error = CASE WHEN attempts >= $1 THEN 'The server stopped during the last attempt' ELSE 'It could not be sent in time' END
			WHERE id IN (SELECT id FROM messages WHERE state = 'pending'
				AND (attempts >= $1 AND next_attempt_at <= now() OR next_attempt_at < now() - $2::interval) FOR UPDATE SKIP LOCKED)`,
			maxAttempts, giveUpAfter, integration.CodeUnavailable)
		return err
	})
}

// ready is the condition for a message m that can be sent. An answer waits for the message
// it belongs to, unless that failed.
var ready = `m.state = 'pending' AND m.next_attempt_at <= now() AND NOT EXISTS (
	SELECT FROM messages p WHERE ` + family("p.key", "(m.content->>'ReplyTo')") + ` AND p.state = 'pending' AND p.sent_at IS NULL)`

func (s *Sender) due(ctx context.Context) (due []Destination, err error) {
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var to Destination
		err := rows.Scan(&to.Integration, &to.Channel)
		due = append(due, to)
		return err
	}, "SELECT integration, destination FROM messages m WHERE "+ready+" GROUP BY 1, 2 ORDER BY min(next_attempt_at)")
	return due, err
}

// wait returns true once something can be sent to the destination, or false if that isn't
// so before until.
func (s *Sender) wait(ctx context.Context, to Destination, until time.Time) bool {
	for {
		now := time.Now()
		s.mu.Lock()
		at := s.notBefore[target{Destination: to}]
		if whole := s.notBefore[target{Destination{Integration: to.Integration}, true}]; whole.After(at) {
			at = whole
		}
		s.mu.Unlock()
		switch {
		case !now.Before(until), at.After(until):
			return false
		case !at.After(now):
			return ctx.Err() == nil
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(at.Sub(now)):
		}
	}
}

func (s *Sender) pause(to target, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at := time.Now().Add(d); at.After(s.notBefore[to]) {
		s.notBefore[to] = at
	}
}

// savePause makes other servers wait as well.
func savePause(ctx context.Context, tx pgx.Tx, to target, d time.Duration) error {
	_, err := tx.Exec(ctx, `INSERT INTO jobs (kind, key, run_at) VALUES ($1, $2, now() + $3::interval)
		ON CONFLICT (kind, key) DO UPDATE SET run_at = greatest(jobs.run_at, excluded.run_at)`, pauseKind, to.key(), d)
	return err
}

// paused means that nothing can be sent before the time is over.
type paused time.Duration

func (p paused) Error() string { return "it is too early for the next message" }

// claim takes the next moment at which something can be sent to a destination, so that
// nobody else can before every is over. Only the clock of the database counts. Without a
// message to send, the transaction has to be rolled back.
func claim(ctx context.Context, tx pgx.Tx, to Destination, every time.Duration) error {
	tag, err := tx.Exec(ctx, `INSERT INTO jobs (kind, key, run_at) VALUES ($1, $2, now() + $3::interval)
		ON CONFLICT (kind, key) DO UPDATE SET run_at = excluded.run_at WHERE jobs.run_at <= now()`, pauseKind, target{Destination: to}.key(), every)
	if err != nil {
		return err
	}
	reasons := []string{target{Destination{Integration: to.Integration}, true}.key()}
	if tag.RowsAffected() == 0 {
		reasons = append(reasons, target{Destination: to}.key())
	}
	var left time.Duration
	err = tx.QueryRow(ctx, "SELECT coalesce(max(run_at) - now(), '0') FROM jobs WHERE kind = $1 AND key = ANY($2) AND run_at > now()", pauseKind, reasons).Scan(&left)
	if err == nil && left > 0 {
		return paused(left)
	}
	return err
}

// attempt is one attempt to send a message.
type attempt struct {
	Message
	id     int64
	number int
	raw    string
	ref    integration.Ref
	thread integration.Ref
	sent   bool
	late   bool
}

// onlyThis tells whether a problem says nothing about the integration as a whole: somebody
// can delete a message that was to be changed, or name a channel that doesn't exist.
func (a attempt) onlyThis(problem error) bool {
	return errors.Is(problem, integration.ErrRejected) && (a.sent || a.To.Channel != "")
}

// sendNext sends one message. It returns false when there is none or when it couldn't be
// sent, so that the others wait for the next time.
//
// The attempt is counted before anything is sent. A server that stops in between has then
// used it up, instead of sending the same forever.
func (s *Sender) sendNext(ctx context.Context, lease *jobs.Lease, m integration.Messenger, to Destination) (bool, error) {
	a := attempt{Message: Message{To: to}}
	limits := m.Limits()
	err := lease.InTx(ctx, func(tx pgx.Tx) error {
		if err := claim(ctx, tx, to, limits.Every); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `UPDATE messages SET attempts = attempts + 1, next_attempt_at = now() + ($3::interval[])[attempts + 1]
			WHERE id = (
				SELECT id FROM messages m WHERE m.integration = $1 AND m.destination = $2 AND m.attempts < $4 AND `+ready+`
				ORDER BY m.next_attempt_at, m.id LIMIT 1
			)
			RETURNING id, key, coalesce(alert_id, ''), attempts, content::text, ref, sent_at IS NOT NULL, `+wantedAt+`, `+wantedAt+` < now() - $5::interval,
				coalesce((SELECT p.ref FROM messages p WHERE `+family("p.key", "(messages.content->>'ReplyTo')")+`
					AND p.integration = messages.integration ORDER BY p.id DESC LIMIT 1), '')`,
			to.Integration, to.Channel, append(delays[:len(delays):len(delays)], time.Minute), maxAttempts, lateAfter).
			Scan(&a.id, &a.Key, &a.Alert, &a.number, &a.raw, &a.ref, &a.sent, &a.since, &a.late, &a.thread)
	})
	var early paused
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case errors.As(err, &early):
		s.pause(target{Destination: to}, time.Duration(early))
		return true, nil // It waits, if that is over in this run.
	case err != nil:
		return false, err
	}

	// What was started ends also when the server stops, or it would be sent again.
	ctx = context.WithoutCancel(ctx)
	problem := a.read(a.raw)
	if problem != nil {
		problem = integration.ErrRejected
	} else {
		problem = s.send(ctx, m, &a)
	}
	s.pause(target{Destination: to}, limits.Every)
	whole := target{Destination{Integration: to.Integration}, true}
	var limited *integration.RateLimited
	if errors.As(problem, &limited) {
		s.pause(whole, limited.After)
	}
	ctx, cancel := context.WithTimeout(ctx, saveTime)
	defer cancel()
	return problem == nil, lease.InTx(ctx, func(tx pgx.Tx) error {
		if err := savePause(ctx, tx, target{Destination: to}, limits.Every); err != nil {
			return err
		}
		if limited != nil {
			if err := savePause(ctx, tx, whole, limited.After); err != nil {
				return err
			}
		}
		if !a.onlyThis(problem) {
			if err := checks.Delivered(ctx, tx, to.Integration, problem); err != nil {
				return err
			}
		}
		if err := lock(ctx, tx, a.Key); err != nil {
			return err
		}
		var content string
		err := tx.QueryRow(ctx, `SELECT content::text FROM messages WHERE id = $1 AND attempts = $2 AND state = 'pending'
			AND integration = $3 AND destination = $4 FOR UPDATE`, a.id, a.number, to.Integration, to.Channel).Scan(&content)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // The alert was deleted, or the message goes elsewhere by now.
		}
		if err != nil {
			return err
		}
		if problem == nil {
			return s.succeeded(ctx, tx, a, content, limits)
		}
		return s.failed(ctx, tx, a, content != a.raw, problem)
	})
}

func (s *Sender) send(ctx context.Context, m integration.Messenger, a *attempt) error {
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	content := a.Content
	content.Thread = a.thread
	if a.sent {
		return m.Update(ctx, a.ref, content)
	}
	if a.late {
		late := "This message is late. It couldn't be sent since " + a.since.UTC().Format("2006-01-02 15:04 UTC") + "."
		if content.Text != "" {
			late += "\n" + content.Text
		}
		content.Text = late
	}
	ref, err := m.Post(ctx, integration.Destination{Channel: a.To.Channel}, content)
	if err == nil {
		a.ref = ref
	}
	return err
}

// succeeded saves that a was sent. content is what the message should say by now.
func (s *Sender) succeeded(ctx context.Context, tx pgx.Tx, a attempt, content string, limits integration.MessageLimits) error {
	changed := content != a.raw
	if changed && limits.CanUpdate {
		_, err := tx.Exec(ctx, `UPDATE messages SET content = content - 'Since' || jsonb_build_object('Shown', $3::text)
				|| CASE WHEN content->>'State' = $3 THEN '{}' ELSE jsonb_build_object('Since', now()) END, ref = $2,
			sent_at = coalesce(sent_at, now()), attempts = 0, next_attempt_at = now(), error_code = '', error = '' WHERE id = $1`,
			a.id, a.ref, a.Content.State)
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE messages SET content = $3::jsonb - 'Since' || jsonb_build_object('Shown', $4::text), ref = $2,
		sent_at = coalesce(sent_at, now()), state = 'sent', finished_at = now(), error_code = '', error = '' WHERE id = $1`,
		a.id, a.ref, a.raw, a.Content.State); err != nil || !changed {
		return err
	}
	next := Message{Key: firstKey(a.Key), Alert: a.Alert, To: a.To}
	if err := next.read(content); err != nil {
		return err
	}
	return s.put(ctx, tx, next)
}

// failed saves why a wasn't sent, and when to try it again. changed says whether the
// message is another one by now.
func (s *Sender) failed(ctx context.Context, tx pgx.Tx, a attempt, changed bool, problem error) error {
	code, text := integration.CodeOf(problem), []rune(redact.Text(problem.Error()))
	if len(text) > maxError {
		text = append(text[:maxError], '…')
	}
	again := code == integration.CodeUnavailable || code == integration.CodeRateLimited
	news := a.Content.State != a.shown
	var old bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM messages WHERE "+family("key", "$1::text")+" AND id > $2)", firstKey(a.Key), a.id).Scan(&old); err != nil {
		return err
	}
	switch {
	case changed || again && a.number < maxAttempts:
		var after time.Duration
		var limited *integration.RateLimited
		if errors.As(problem, &limited) {
			after = limited.After
		}
		// Nobody has tried to send what it says by now, so that has all its attempts.
		_, err := tx.Exec(ctx, `UPDATE messages SET error_code = $2, error = $3, next_attempt_at = greatest(next_attempt_at, now() + $4::interval),
			attempts = CASE WHEN attempts >= $5 THEN 0 ELSE attempts END WHERE id = $1`, a.id, code, string(text), after, maxAttempts)
		return err
	case a.sent && news && !old && errors.Is(problem, integration.ErrRejected):
		// Somebody deleted it, or it can't be changed any more. People still have to learn
		// of the new state, so it becomes another message.
		_, err := tx.Exec(ctx, `UPDATE messages SET error_code = $2, error = $3, ref = '', sent_at = NULL, created_at = $4,
			attempts = 0, next_attempt_at = now() WHERE id = $1`, a.id, code, string(text), a.since)
		return err
	}
	s.log.Info("Giving up on sending a message", "message", a.Key, "integration", a.To.Integration, "attempts", a.number, "problem", string(text))
	if _, err := tx.Exec(ctx, "UPDATE messages SET state = 'failed', finished_at = now(), error_code = $2, error = $3 WHERE id = $1",
		a.id, code, string(text)); err != nil || a.Fallback == nil || old || a.sent && !news {
		return err
	}
	return s.put(ctx, tx, a.second())
}
