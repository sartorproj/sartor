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

// Package jobs runs work that must be done by one server at a time, with a
// table of the database as the queue.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/database"
)

// ErrLeaseLost means that another server has taken over the job, so that this
// one must not save anything any more.
var ErrLeaseLost = errors.New("another server has taken over the job")

const (
	defaultPoll = 10 * time.Second
	minBackoff  = 10 * time.Second
	maxBackoff  = 10 * time.Minute
)

// Kind is a job that is repeated.
type Kind struct {
	Name string
	// Every is the time from the end of one run to the start of the next.
	Every time.Duration
	// Timeout is how long a run can take. A server that doesn't finish within
	// it loses the job to another one.
	Timeout time.Duration
	Run     func(ctx context.Context, lease *Lease) error
}

// Runner runs jobs. Every server has one.
type Runner struct {
	db   *database.DB
	log  logr.Logger
	poll time.Duration
}

// NewRunner returns a runner.
func NewRunner(db *database.DB, log logr.Logger) *Runner {
	return &Runner{db: db, log: log, poll: defaultPoll}
}

// Lease is the right to do a job until its time is over.
type Lease struct {
	db      *database.DB
	id      int64
	attempt int64
	// failures is the number of failed runs before this one.
	failures int
}

// InTx runs fn in a transaction, unless another server has taken over the job.
func (l *Lease) InTx(ctx context.Context, fn func(pgx.Tx) error) error {
	return l.db.InTx(ctx, func(tx pgx.Tx) error {
		// The lock keeps others from taking over before the commit.
		tag, err := tx.Exec(ctx, "SELECT FROM jobs WHERE id = $1 AND attempt = $2 FOR UPDATE", l.id, l.attempt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrLeaseLost
		}
		return fn(tx)
	})
}

// Run does the jobs of these kinds one after the other until ctx ends.
func (r *Runner) Run(ctx context.Context, kinds ...Kind) {
	failing := false
	for {
		err := r.runDue(ctx, kinds)
		if err != nil && ctx.Err() == nil && !failing {
			r.log.Error(err, "Could not look for jobs, trying again")
		}
		failing = err != nil
		select {
		case <-ctx.Done():
			return
		// Several servers don't ask at the same moment.
		case <-time.After(r.poll/2 + rand.N(r.poll)):
		}
	}
}

func (r *Runner) runDue(ctx context.Context, kinds []Kind) error {
	for _, kind := range kinds {
		lease, err := r.take(ctx, kind)
		if err != nil {
			return err
		}
		if lease == nil {
			continue
		}
		next := kind.Every
		switch err := run(ctx, kind, lease); {
		case err == nil:
			lease.failures = 0
		case ctx.Err() != nil:
			next = 0 // This server stops. Another one can start over at once.
		default:
			r.log.Error(err, "Job failed", "kind", kind.Name, "failuresInARow", lease.failures+1)
			next = backoff(lease.failures, kind.Every)
			lease.failures++
		}
		if err := lease.release(ctx, next); err != nil && !errors.Is(err, ErrLeaseLost) {
			return err
		}
	}
	return nil
}

func run(ctx context.Context, kind Kind, lease *Lease) (err error) {
	ctx, cancel := context.WithTimeout(ctx, kind.Timeout)
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return kind.Run(ctx, lease)
}

func backoff(failures int, every time.Duration) time.Duration {
	return min(minBackoff<<min(failures, 10), maxBackoff, every)
}

// take returns nil when the job is not due or another server does it.
func (r *Runner) take(ctx context.Context, kind Kind) (*Lease, error) {
	if _, err := r.db.Exec(ctx, "INSERT INTO jobs (kind) SELECT $1 WHERE NOT EXISTS (SELECT FROM jobs WHERE kind = $1) "+
		"ON CONFLICT DO NOTHING", kind.Name); err != nil {
		return nil, err
	}
	var lease *Lease
	err := r.db.Query(ctx, func(rows pgx.Rows) error {
		lease = &Lease{db: r.db}
		return rows.Scan(&lease.id, &lease.attempt, &lease.failures)
	}, `UPDATE jobs SET attempt = attempt + 1, leased_until = now() + $2
		WHERE id = (
			SELECT id FROM jobs
			WHERE kind = $1 AND run_at <= now() AND (leased_until IS NULL OR leased_until <= now())
			ORDER BY run_at LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		RETURNING id, attempt, failures`, kind.Name, kind.Timeout)
	return lease, err
}

// release ends the lease also while the server stops, so that another one can go on.
func (l *Lease) release(ctx context.Context, next time.Duration) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	changed, err := l.db.Exec(ctx,
		"UPDATE jobs SET leased_until = NULL, run_at = now() + $3, failures = $4 WHERE id = $1 AND attempt = $2",
		l.id, l.attempt, next, l.failures)
	if err == nil && changed == 0 {
		return ErrLeaseLost
	}
	return err
}
