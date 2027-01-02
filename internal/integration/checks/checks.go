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

// Package checks knows whether the integrations of this server work.
package checks

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/redact"
)

const (
	every = time.Hour
	// againAfter is for those that failed.
	againAfter = 5 * time.Minute
	// timeout leaves time to answer a request that asks for a check.
	timeout = 10 * time.Second

	maxMessage = 500
)

// Result is what is known about an integration.
type Result struct {
	// CheckedAt is nil when it was never checked, and nothing was sent.
	CheckedAt *time.Time
	// Code is empty when the check worked.
	Code    integration.Code
	Message string
	// LastSignalAt is when a receiver last got something, or nil.
	LastSignalAt *time.Time
	// LastPollAt is when its incidents were last read to the end, or nil. PollCode is empty
	// unless that fails, and PollMessage then says what is missing. All of them are only there
	// while the integration is asked for its incidents.
	LastPollAt  *time.Time
	PollCode    integration.Code
	PollMessage string
}

// Checks has the integrations and their results.
type Checks struct {
	*integration.Set
	db  *database.DB
	log logr.Logger

	// Without a database the results are only here.
	mu      sync.Mutex
	results map[string]Result
}

// New returns the checks of a set. Without a database, db is nil.
func New(set *integration.Set, db *database.DB, log logr.Logger) *Checks {
	return &Checks{Set: set, db: db, log: log, results: map[string]Result{}}
}

// Results returns what is known, by id.
func (c *Checks) Results(ctx context.Context) (map[string]Result, error) {
	results := map[string]Result{}
	if c.db == nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		for id, r := range c.results {
			results[id] = r
		}
		return results, nil
	}
	err := c.db.Query(ctx, func(rows pgx.Rows) error {
		var id string
		var r Result
		if err := rows.Scan(&id, &r.CheckedAt, &r.Code, &r.Message, &r.LastSignalAt, &r.LastPollAt, &r.PollCode, &r.PollMessage); err != nil {
			return err
		}
		results[id] = c.polled(id, r)
		return nil
	}, "SELECT integration, checked_at, coalesce(error_code, ''), message, last_signal_at, last_poll_at, poll_error_code, poll_message FROM integration_checks")
	return results, err
}

// polled leaves out what was known before the polling was turned off.
func (c *Checks) polled(id string, r Result) Result {
	if configured, _ := c.Get(id); integration.PollingOf(configured.Instance).Every == 0 {
		r.LastPollAt, r.PollCode, r.PollMessage = nil, "", ""
	}
	return r
}

// ErrNotTestable is that of an integration that isn't configured or has nothing to ask.
var ErrNotTestable = errors.New("it is not set up, or can't be checked from here")

// Check asks the service now. An error means that there is no result, and not that the
// service doesn't work.
func (c *Checks) Check(ctx context.Context, id string) (Result, error) {
	configured, _ := c.Get(id)
	if configured.Instance == nil || !integration.CanCheck(configured.Instance) {
		return Result{}, ErrNotTestable
	}
	asking, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	problem := configured.Instance.Check(asking)
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	r := Result{CheckedAt: &now, Code: integration.CodeOf(problem)}
	if problem != nil {
		r.Message = shorten(redact.Text(problem.Error()))
	}
	if c.db == nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		r.LastSignalAt = c.results[id].LastSignalAt
		c.results[id] = r
		return r, nil
	}
	err := c.db.InTx(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO integration_checks (integration, checked_at, error_code, message) VALUES ($1, $2, $3, $4)
			ON CONFLICT (integration) DO UPDATE SET checked_at = $2, error_code = $3, message = $4
			RETURNING last_signal_at, last_poll_at, poll_error_code, poll_message`, id, now, string(r.Code), r.Message).
			Scan(&r.LastSignalAt, &r.LastPollAt, &r.PollCode, &r.PollMessage)
	})
	return c.polled(id, r), err
}

// Signal records in tx that a receiver got something that it accepted.
func Signal(ctx context.Context, tx pgx.Tx, id string) error {
	// Once a minute is enough, and many deliveries don't wait for each other then.
	_, err := tx.Exec(ctx, `INSERT INTO integration_checks AS c (integration, last_signal_at) VALUES ($1, now())
		ON CONFLICT (integration) DO UPDATE SET last_signal_at = now()
		WHERE c.last_signal_at IS NULL OR c.last_signal_at < now() - interval '1 minute'`, id)
	return err
}

// Polled records in tx that all incidents were read, or why they can't be. missing says what
// was left out, or is empty.
func Polled(ctx context.Context, tx pgx.Tx, id, missing string, problem error) error {
	if problem == nil {
		_, err := tx.Exec(ctx, `INSERT INTO integration_checks (integration, last_poll_at, poll_message) VALUES ($1, now(), $2)
			ON CONFLICT (integration) DO UPDATE SET last_poll_at = now(), poll_error_code = '', poll_message = $2`, id, shorten(missing))
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO integration_checks (integration, poll_error_code, poll_message) VALUES ($1, $2, $3)
		ON CONFLICT (integration) DO UPDATE SET poll_error_code = $2, poll_message = $3`,
		id, string(integration.CodeOf(problem)), shorten("The incidents can't be read: "+redact.Text(problem.Error())))
	return err
}

// Delivered records in tx what became of a real message: problem is what the provider
// returned, or nil. For integrations that can't be checked without posting, nothing else
// tells whether they work.
func Delivered(ctx context.Context, tx pgx.Tx, id string, problem error) error {
	var limited *integration.RateLimited
	if errors.As(problem, &limited) || errors.Is(problem, context.Canceled) {
		return nil // it says nothing about whether the integration works
	}
	message := ""
	if problem != nil {
		message = shorten(redact.Text(problem.Error()))
	}
	// Once a minute is enough while nothing changes, so that messages don't wait for
	// each other.
	_, err := tx.Exec(ctx, `INSERT INTO integration_checks AS c (integration, checked_at, error_code, message) VALUES ($1, now(), $2, $3)
		ON CONFLICT (integration) DO UPDATE SET checked_at = now(), error_code = $2, message = $3
		WHERE c.checked_at IS NULL OR c.error_code <> $2 OR c.message <> $3 OR c.checked_at < now() - interval '1 minute'`,
		id, string(integration.CodeOf(problem)), message)
	return err
}

// Run checks all of them now and then again and again, until ctx ends. Every server does
// that, because each has its own settings.
func (c *Checks) Run(ctx context.Context) {
	due := map[string]time.Time{}
	for id, i := range integration.Each[integration.Instance](c.Set) {
		if integration.CanCheck(i) {
			due[id] = time.Now()
		}
	}
	if len(due) == 0 {
		return
	}
	for c.db != nil && !c.db.Ready() {
		if !wait(ctx, time.Second) {
			return
		}
	}
	for {
		for id, at := range due {
			if time.Now().Before(at) {
				continue
			}
			r, err := c.Check(ctx, id)
			if ctx.Err() != nil {
				return
			}
			due[id] = time.Now().Add(every)
			switch {
			case err != nil:
				c.log.Error(err, "Could not save the check of an integration", "integration", id)
				due[id] = time.Now().Add(againAfter)
			case r.Code != "":
				c.log.Info("An integration doesn't work", "integration", id, "error", r.Message)
				due[id] = time.Now().Add(againAfter)
			}
		}
		if !wait(ctx, time.Minute) {
			return
		}
	}
}

func wait(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func shorten(message string) string {
	if r := []rune(message); len(r) > maxMessage {
		return string(r[:maxMessage]) + "…"
	}
	return message
}
