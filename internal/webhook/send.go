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

package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	sendEvery = time.Second
	// sendTime is how long one run starts new requests. A run takes a little
	// longer, and must be over before the lease is.
	sendTime  = 20 * time.Second
	leaseTime = 2 * time.Minute
	// atOnce is how many webhooks are sent to at the same time. Those to one
	// webhook follow each other, so a slow receiver holds up only itself.
	atOnce = 20

	pruneEvery = time.Hour
	// keepFinished is how long one can see what became of a delivery.
	keepFinished = 14 * 24 * time.Hour
	// giveUpAfter is for deliveries that were never tried, for example because
	// no server was running.
	giveUpAfter = 3 * 24 * time.Hour
)

// delays are the times between the attempts, a day in all.
var delays = []time.Duration{
	10 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour,
	2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 8 * time.Hour,
}

// maxAttempts is how often a delivery is tried.
var maxAttempts = len(delays) + 1

// Sender sends events.
type Sender struct {
	store     *Store
	log       logr.Logger
	resolver  *net.Resolver // nil is that of the system
	userAgent string
	lastPrune time.Time
}

// NewSender returns a sender for the webhooks in store.
func NewSender(store *Store, version string, log logr.Logger) *Sender {
	return &Sender{store: store, log: log.WithName("webhooks"), userAgent: "sartor/" + version}
}

// Job returns the job that sends. It needs a Runner of its own, because other jobs
// would have to wait for slow receivers.
func (s *Sender) Job() jobs.Kind {
	return jobs.Kind{Name: "send-webhooks", Every: sendEvery, Timeout: leaseTime, Run: s.run}
}

func (s *Sender) run(ctx context.Context, lease *jobs.Lease) error {
	if time.Since(s.lastPrune) > pruneEvery {
		if err := prune(ctx, lease); err != nil {
			return err
		}
		s.lastPrune = time.Now()
	}
	// The last attempt of these was started, but nobody knows how it went.
	err := lease.InTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE webhook_deliveries SET state = 'failed', finished_at = now(), last_error = 'The server stopped during the last attempt'
			WHERE state = 'pending' AND attempts >= $1 AND next_attempt_at <= now()`, maxAttempts)
		return err
	})
	if err != nil {
		return err
	}
	var due []int64
	err = s.store.db.Query(ctx, func(rows pgx.Rows) error {
		var id int64
		err := rows.Scan(&id)
		due = append(due, id)
		return err
	}, `SELECT w.id FROM webhooks w JOIN webhook_deliveries d ON d.webhook_id = w.id
		WHERE w.enabled AND d.state = 'pending' AND d.next_attempt_at <= now()
		GROUP BY w.id ORDER BY min(d.next_attempt_at)`)
	if err != nil {
		return err
	}
	until := time.Now().Add(sendTime)
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(atOnce)
	for _, id := range due {
		group.Go(func() error {
			for time.Now().Before(until) {
				if again, err := s.sendNext(ctx, lease, id); err != nil || !again {
					return err
				}
			}
			return nil
		})
	}
	return group.Wait()
}

func prune(ctx context.Context, lease *jobs.Lease) error {
	return lease.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM webhook_deliveries WHERE state <> 'pending' AND finished_at < now() - $1::interval",
			keepFinished); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE webhook_deliveries SET state = 'failed', finished_at = now(), last_error = 'It could not be sent in time'
			WHERE state = 'pending' AND created_at < now() - $1::interval`, giveUpAfter)
		return err
	})
}

// attempt is one attempt to send an event.
type attempt struct {
	delivery             int64
	number               int
	webhook              string
	sealedURL, sealedKey []byte
	event                audit.Event
	// limited is true for a webhook that is only for some clusters.
	limited bool
}

// sendNext sends one event to the webhook. It returns false when there is none
// or when it couldn't be sent, so that the others wait for the next time.
//
// The attempt is counted before anything is sent. A server that stops in between
// has then used it up, instead of sending the same forever.
func (s *Sender) sendNext(ctx context.Context, lease *jobs.Lease, webhook int64) (bool, error) {
	var a attempt
	err := lease.InTx(ctx, func(tx pgx.Tx) error {
		fields := append([]any{&a.delivery, &a.number, &a.webhook, &a.sealedURL, &a.sealedKey, &a.limited}, audit.EventFields(&a.event)...)
		return tx.QueryRow(ctx, `UPDATE webhook_deliveries d
			SET attempts = attempts + 1, last_attempt_at = now(), next_attempt_at = now() + ($2::interval[])[attempts + 1]
			FROM webhooks w, audit_events e
			WHERE w.id = d.webhook_id AND e.id = d.event_id AND w.enabled AND d.id = (
				SELECT id FROM webhook_deliveries
				WHERE webhook_id = $1 AND state = 'pending' AND next_attempt_at <= now() AND attempts < $3
				ORDER BY next_attempt_at, id LIMIT 1
			)
			RETURNING d.id, d.attempts, w.name, w.encrypted_url, w.encrypted_secret, w.clusters IS NOT NULL, `+audit.EventColumns,
			webhook, append(delays[:len(delays):len(delays)], time.Minute), maxAttempts).Scan(fields...)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	a.event.Address = "" // It is only for those who can read the audit log.
	if a.limited {
		a.event.HideOthers() // A file doesn't say in which cluster something is.
	}

	status, problem := s.send(ctx, a)
	if ctx.Err() != nil {
		return false, ctx.Err() // The server stops. That isn't the receiver's fault.
	}
	state := Delivered
	switch {
	case problem != "" && a.number >= maxAttempts:
		state = Failed
		s.log.Info("Giving up on sending an event", "webhook", a.webhook, "event", a.event.ID, "attempts", a.number, "problem", problem)
	case problem != "":
		state = Pending
	}
	err = lease.InTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE webhook_deliveries SET state = $3, last_status = NULLIF($4, 0), last_error = $5,
				finished_at = CASE WHEN $3 <> 'pending' THEN now() END
			WHERE id = $1 AND attempts = $2 AND state = 'pending'`, a.delivery, a.number, state, status, problem)
		return err
	})
	return problem == "", err
}

// message is what is sent.
type message struct {
	Type      audit.Action `json:"type"`
	Timestamp time.Time    `json:"timestamp"`
	Data      audit.Event  `json:"data"`
}

// send returns the status of the answer, if there was one, and what went wrong.
func (s *Sender) send(ctx context.Context, a attempt) (status int, problem string) {
	address, err := decrypt(s.store.sealer, a.webhook, purposeURL, a.sealedURL)
	if err != nil {
		return 0, "The URL can't be decrypted: " + err.Error()
	}
	secret, err := decrypt(s.store.sealer, a.webhook, purposeSecret, a.sealedKey)
	if err != nil {
		return 0, "The secret can't be decrypted: " + err.Error()
	}
	key, err := parseSecret(secret)
	if err != nil {
		return 0, "The secret can't be used"
	}
	// The networks can have changed since the URL was saved.
	u, err := parseURL(s.store.networks, address)
	if err != nil {
		return 0, "The URL can't be used: " + err.Error()
	}
	a.event.Time = a.event.Time.UTC()
	body, err := json.Marshal(message{Type: a.event.Action, Timestamp: a.event.Time, Data: a.event})
	if err != nil {
		return 0, "The event can't be encoded"
	}

	ctx, cancel := context.WithTimeout(ctx, safehttp.Timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return 0, "The URL can't be used"
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("User-Agent", s.userAgent)
	// Written as in the standard. HTTP ignores the case.
	r.Header.Set("webhook-id", a.event.ID)
	r.Header.Set("webhook-timestamp", timestamp)
	r.Header.Set("webhook-signature", sign(key, a.event.ID, timestamp, body))
	answer, err := s.store.networks.HTTPClient(u.Scheme, s.resolver).Do(r)
	if err != nil {
		return 0, safehttp.Describe(err)
	}
	_ = answer.Body.Close() // nobody reads it
	switch {
	case answer.StatusCode >= 300 && answer.StatusCode < 400:
		return answer.StatusCode, "The receiver redirects, which is not followed"
	case answer.StatusCode < 200 || answer.StatusCode > 299:
		return answer.StatusCode, fmt.Sprintf("The receiver answered with the status %d", answer.StatusCode)
	}
	return answer.StatusCode, ""
}

func sign(key []byte, id, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "%s.%s.%s", id, timestamp, body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
