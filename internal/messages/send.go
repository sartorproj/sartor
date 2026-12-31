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
	leaseTime   = 2 * time.Minute
	// atOnce is how many channels are sent to at the same time. The messages to one follow
	// each other.
	atOnce = 20

	pruneEvery   = time.Hour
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
	log       logr.Logger
	lastPrune time.Time

	mu sync.Mutex
	// notBefore is when something can be sent to a destination again, or to an integration
	// as a whole, which is one without a channel and with whole set.
	notBefore map[target]time.Time
}

type target struct {
	Destination
	whole bool
}

// NewSender returns a sender for the messages in store.
func NewSender(store *Store, log logr.Logger) *Sender {
	return &Sender{Store: store, log: log.WithName("messages"), notBefore: map[target]time.Time{}}
}

// Jobs returns the job that sends, or nothing if no chat is set up. It needs a Runner of
// its own, because other jobs would have to wait for slow services.
func (s *Sender) Jobs() []jobs.Kind {
	for range integration.Each[integration.Messenger](s.integrations) {
		return []jobs.Kind{{Name: "send-messages", Every: sendEvery, Timeout: leaseTime, Run: s.run}}
	}
	return nil
}

func (s *Sender) run(ctx context.Context, lease *jobs.Lease) error {
	if time.Since(s.lastPrune) > pruneEvery {
		if err := lease.InTx(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "DELETE FROM messages WHERE state <> 'pending' AND finished_at < now() - $1::interval", keepFinished)
			return err
		}); err != nil {
			return err
		}
		s.lastPrune = time.Now()
	}
	if err := s.redirect(ctx, lease); err != nil {
		return err
	}
	if err := giveUp(ctx, lease); err != nil {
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

// redirect gives messages that wait for too long to their second destination too.
func (s *Sender) redirect(ctx context.Context, lease *jobs.Lease) error {
	withoutThreads := []string{}
	for id, m := range integration.Each[integration.Messenger](s.integrations) {
		if !m.Limits().CanThread {
			withoutThreads = append(withoutThreads, id)
		}
	}
	return lease.InTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT key, coalesce(alert_id, ''), integration, destination, content::text FROM messages m
			WHERE state = 'pending' AND sent_at IS NULL AND created_at < now() - $1::interval AND content->'Fallback' IS NOT NULL
				AND NOT (content ? 'ReplyTo' AND content->'Fallback'->>'Integration' = ANY($3))
				AND NOT EXISTS (SELECT FROM messages WHERE key = m.key || $2) ORDER BY id LIMIT 1000`, fallbackAfter, instead, withoutThreads)
		if err != nil {
			return err
		}
		waiting, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (m Message, err error) {
			var content string
			if err := row.Scan(&m.Key, &m.Alert, &m.To.Integration, &m.To.Channel, &content); err != nil {
				return m, err
			}
			return m, m.read(content)
		})
		if err != nil {
			return err
		}
		for _, m := range waiting {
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
	m.Content, m.ReplyTo, m.Fallback = c.Message, c.ReplyTo, c.Fallback
	return err
}

func giveUp(ctx context.Context, lease *jobs.Lease) error {
	return lease.InTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE messages SET state = 'failed', finished_at = now(), error_code = $3,
				error = CASE WHEN attempts >= $1 THEN 'The server stopped during the last attempt' ELSE 'It could not be sent in time' END
			WHERE state = 'pending' AND (attempts >= $1 AND next_attempt_at <= now() OR next_attempt_at < now() - $2::interval)`,
			maxAttempts, giveUpAfter, integration.CodeUnavailable)
		return err
	})
}

// ready is the condition for a message m that can be sent. An answer waits for the message
// it belongs to, unless that failed.
const ready = `m.state = 'pending' AND m.next_attempt_at <= now() AND NOT EXISTS (
	SELECT FROM messages p WHERE p.key = m.content->>'ReplyTo' AND p.state = 'pending' AND p.sent_at IS NULL)`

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

// attempt is one attempt to send a message.
type attempt struct {
	Message
	id      int64
	number  int
	raw     string
	ref     integration.Ref
	thread  integration.Ref
	sent    bool
	created time.Time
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
	err := lease.InTx(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `UPDATE messages SET attempts = attempts + 1, next_attempt_at = now() + ($3::interval[])[attempts + 1]
			WHERE id = (
				SELECT id FROM messages m WHERE m.integration = $1 AND m.destination = $2 AND m.attempts < $4 AND `+ready+`
				ORDER BY m.next_attempt_at, m.id LIMIT 1
			)
			RETURNING id, key, coalesce(alert_id, ''), attempts, content::text, ref, sent_at IS NOT NULL, created_at,
				coalesce((SELECT p.ref FROM messages p WHERE p.key = messages.content->>'ReplyTo'), '')`,
			to.Integration, to.Channel, append(delays[:len(delays):len(delays)], time.Minute), maxAttempts).
			Scan(&a.id, &a.Key, &a.Alert, &a.number, &a.raw, &a.ref, &a.sent, &a.created, &a.thread)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	problem := a.read(a.raw)
	if problem != nil {
		problem = integration.ErrRejected
	} else {
		problem = s.send(ctx, m, &a)
	}
	limits := m.Limits()
	s.pause(target{Destination: to}, limits.Every)
	var limited *integration.RateLimited
	if errors.As(problem, &limited) {
		s.pause(target{Destination{Integration: to.Integration}, true}, limited.After)
	}
	if ctx.Err() != nil {
		return false, ctx.Err() // The server stops. That isn't the fault of the service.
	}
	return problem == nil, lease.InTx(ctx, func(tx pgx.Tx) error {
		if !a.onlyThis(problem) {
			if err := checks.Delivered(ctx, tx, to.Integration, problem); err != nil {
				return err
			}
		}
		if err := lock(ctx, tx, a.Key); err != nil {
			return err
		}
		var content string
		err := tx.QueryRow(ctx, "SELECT content::text FROM messages WHERE id = $1 AND attempts = $2 AND state = 'pending' FOR UPDATE", a.id, a.number).Scan(&content)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // The alert was deleted.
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
	if time.Since(a.created) > lateAfter {
		late := "This message is late. It couldn't be sent since " + a.created.UTC().Format("2006-01-02 15:04 UTC") + "."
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
		_, err := tx.Exec(ctx, `UPDATE messages SET ref = $2, sent_at = coalesce(sent_at, now()), attempts = 0, next_attempt_at = now(),
			error_code = '', error = '' WHERE id = $1`, a.id, a.ref)
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE messages SET content = $3, ref = $2, sent_at = coalesce(sent_at, now()), state = 'sent', finished_at = now(),
		error_code = '', error = '' WHERE id = $1`, a.id, a.ref, a.raw); err != nil || !changed {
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
	again := code == integration.CodeUnavailable || code == integration.CodeRateLimited || changed
	if again && a.number < maxAttempts {
		var after time.Duration
		var limited *integration.RateLimited
		if errors.As(problem, &limited) {
			after = limited.After
		}
		_, err := tx.Exec(ctx, `UPDATE messages SET error_code = $2, error = $3, next_attempt_at = greatest(next_attempt_at, now() + $4::interval)
			WHERE id = $1`, a.id, code, string(text), after)
		return err
	}
	s.log.Info("Giving up on sending a message", "message", a.Key, "integration", a.To.Integration, "attempts", a.number, "problem", string(text))
	if _, err := tx.Exec(ctx, "UPDATE messages SET state = 'failed', finished_at = now(), error_code = $2, error = $3 WHERE id = $1",
		a.id, code, string(text)); err != nil || a.sent || a.Fallback == nil {
		return err
	}
	return s.put(ctx, tx, a.second())
}
