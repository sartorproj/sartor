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
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/jobs"
)

const (
	// A run begins no page after pollFor, and goes on with the next run.
	pollFor     = 90 * time.Second
	pollTimeout = 2 * time.Minute
	// pollOverlap is read again each time, because a service can take a while until it lists
	// what changed.
	pollOverlap = 5 * time.Minute

	pollBackoff    = 30 * time.Second
	maxPollBackoff = 10 * time.Minute
	// maxPollWait is how long a service can keep Sartor waiting.
	maxPollWait = time.Hour
	// pollFailures in a row are worth telling somebody, when trying again can help.
	pollFailures = 3
)

// pollJobs returns a job for each service whose incidents are listed. Its lease makes sure
// that only one server does that, and the time of its next run is also how long all of them
// wait after a failure.
func (a *Alerts) pollJobs() (kinds []jobs.Kind) {
	for receiver, service := range integration.Each[integration.Poller](a.Integrations) {
		if service.Polling().Every == 0 {
			continue
		}
		kinds = append(kinds, jobs.Kind{
			Name: "poll-" + receiver, Every: service.Polling().Every, Timeout: pollTimeout,
			Run: func(ctx context.Context, lease *jobs.Lease) error {
				next, err := a.poll(ctx, receiver, service, lease.InTx)
				lease.RunAgainIn(next)
				return err
			},
		})
	}
	return kinds
}

// pollState is how far the incidents of a service were read.
type pollState struct {
	since time.Time
	// next is what since becomes after the last page.
	next     *time.Time
	cursor   string
	failures int
	// now is by the clock of the database, before the service was asked.
	now time.Time
}

// poll lists what changed since the last time, page by page, and returns when to do that
// again. What it saves is always a whole page together with where the next one begins, so
// that it can stop anywhere. An error is one of the database.
func (a *Alerts) poll(ctx context.Context, receiver string, service integration.Poller, do inTx) (time.Duration, error) {
	started := time.Now()
	state, err := a.pollState(ctx, receiver, service.Polling().Lookback)
	if err != nil {
		return 0, err
	}
	for time.Since(started) < pollFor {
		if d := a.asking[receiver].held(); d > 0 {
			return d, nil
		}
		// Whatever the answer says was so before this. It can take a while until it is saved,
		// and by then something newer can have been received.
		asked := time.Now()
		page, problem := askPage(ctx, service, state)
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if problem != nil {
			return a.pollFailed(ctx, receiver, state, problem, do)
		}
		a.unreadable(receiver, page.Unreadable)
		if state.cursor == "" {
			state.next = &state.since
			// Of two clocks, the one that is behind leaves no gap.
			if at := earlier(page.At, state.now); !page.At.IsZero() && at.After(state.since) {
				state.next = &at
			}
		}
		state.cursor = page.Next
		if page.Next == "" {
			state.failures = 0
		}
		if err := a.savePage(ctx, receiver, page, asked, state, do); err != nil {
			return 0, err
		}
		if page.Next == "" {
			return service.Polling().Every, nil
		}
	}
	return 0, nil
}

// unreadable says from time to time that incidents are left out, because the same ones come
// again and again.
func (a *Alerts) unreadable(receiver string, n int) {
	d := a.doors[receiver]
	d.mu.Lock()
	defer d.mu.Unlock()
	if n == 0 || time.Since(d.unreadable) < logQuestions {
		return
	}
	d.unreadable = time.Now()
	a.Log.Info("Some incidents can't be read, so they are left out", "receiver", receiver, "count", n)
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func askPage(ctx context.Context, service integration.Poller, state pollState) (integration.PollPage, error) {
	asking, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	page, err := service.Poll(asking, integration.PollFrom{Since: state.since.Add(-pollOverlap), Cursor: state.cursor})
	if err == nil && page.Next != "" && page.Next == state.cursor {
		err = fmt.Errorf("%w: its pages don't end", integration.ErrUnavailable)
	}
	return page, err
}

func (a *Alerts) pollState(ctx context.Context, receiver string, lookback time.Duration) (s pollState, err error) {
	err = a.DB.Query(ctx, func(rows pgx.Rows) error {
		return rows.Scan(&s.now, &s.since, &s.next, &s.cursor, &s.failures)
	}, `SELECT n.now, CASE WHEN p.complete OR p.cursor <> '' THEN p.since ELSE n.now - $2::interval END, p.next_since, coalesce(p.cursor, ''), coalesce(p.failures, 0)
		FROM (SELECT clock_timestamp() AS now) n LEFT JOIN incident_polls p ON p.receiver = $1`, receiver, lookback)
	// After a very long time, what ended first isn't kept any more. Keep a day of slack for
	// a pass that is already in progress, so that a 90-day lookback can finish across runs.
	if oldest := s.now.Add(-KeepEnded); s.since.Before(oldest) && (s.cursor == "" || s.since.Before(oldest.Add(-24*time.Hour))) {
		s.since, s.cursor = oldest, ""
	}
	return s, err
}

func (a *Alerts) savePage(ctx context.Context, receiver string, page integration.PollPage, asked time.Time, state pollState, do inTx) error {
	list, err := a.incoming(ctx, receiver, page.Signals, asked)
	if err != nil {
		return err
	}
	err = do(ctx, func(tx pgx.Tx) error {
		u, err := a.begin(ctx, tx, receiver)
		if err != nil {
			return err
		}
		u.listed = true
		if err := u.take(ctx, list); err != nil {
			return err
		}
		if page.Next != "" {
			return state.save(ctx, tx, receiver, false)
		}
		state.since, state.next = *state.next, nil
		if err := state.save(ctx, tx, receiver, true); err != nil {
			return err
		}
		return checks.Polled(ctx, tx, receiver, nil)
	})
	// Without deliveries, all incidents are from lists like this one, so those that the
	// service doesn't have are gone. Otherwise they can be from another account.
	if d := a.doors[receiver]; err == nil && len(list) > 0 && a.asking[receiver] != nil && !integration.Receives(d.receiver) {
		a.asking[receiver].proven.Store(true)
	}
	if err == nil {
		a.asking[receiver].addUnlinked(ctx)
	}
	return err
}

func (s pollState) save(ctx context.Context, tx pgx.Tx, receiver string, complete bool) error {
	_, err := tx.Exec(ctx, `INSERT INTO incident_polls AS p (receiver, since, next_since, cursor, failures, complete) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (receiver) DO UPDATE SET since = $2, next_since = $3, cursor = $4, failures = $5, complete = p.complete OR $6`,
		receiver, s.since, s.next, s.cursor, s.failures, complete)
	return err
}

// pollFailed notes a failure and returns how long to wait.
func (a *Alerts) pollFailed(ctx context.Context, receiver string, state pollState, problem error, do inTx) (time.Duration, error) {
	state.failures++
	pause := min(pollBackoff<<min(state.failures-1, 10), maxPollBackoff)
	code := integration.CodeOf(problem)
	lasting := code != integration.CodeUnavailable && code != integration.CodeRateLimited
	var limited *integration.RateLimited
	switch {
	case errors.As(problem, &limited):
		pause = min(max(limited.After, pause), maxPollWait)
		if limited.After > 0 {
			a.asking[receiver].hold(min(limited.After, maxAskWait))
		}
	case code == integration.CodeRejected && state.cursor != "":
		// What the page begins after can be gone. Everything is listed again then.
		state.cursor, state.next, lasting = "", nil, false
	}
	return pause, do(ctx, func(tx pgx.Tx) error {
		if err := state.save(ctx, tx, receiver, false); err != nil {
			return err
		}
		if !lasting && state.failures < pollFailures {
			return nil
		}
		a.Log.Info("The incidents of a service can't be read", "receiver", receiver, "problem", problem.Error(), "failuresInARow", state.failures)
		return checks.Polled(ctx, tx, receiver, problem)
	})
}
