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

package jobs

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

func jobRow(t *testing.T, db *database.DB) (dueIn time.Duration, failures int, leased bool) {
	t.Helper()
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&dueIn, &failures, &leased) },
		"SELECT run_at - now(), failures, leased_until IS NOT NULL FROM jobs"))
	return dueIn, failures, leased
}

func makeDue(t *testing.T, db *database.DB) {
	t.Helper()
	_, err := db.Exec(t.Context(), "UPDATE jobs SET run_at = now()")
	require.NoError(t, err)
}

func TestRunner_OneServerAtATime(t *testing.T) {
	url := databasetest.URL(t)
	var running, runs atomic.Int32
	kind := Kind{Name: "test", Every: time.Millisecond, Timeout: time.Minute, Run: func(ctx context.Context, lease *Lease) error {
		assert.Equal(t, int32(1), running.Add(1), "two servers do the job at once")
		time.Sleep(5 * time.Millisecond)
		running.Add(-1)
		runs.Add(1)
		return nil
	}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	const servers = 4
	for range servers {
		runner := NewRunner(databasetest.Connect(t, url), logr.Discard())
		runner.poll = 2 * time.Millisecond
		go func() {
			runner.Run(ctx, kind)
			done <- struct{}{}
		}()
	}
	require.Eventually(t, func() bool { return runs.Load() >= 20 }, 10*time.Second, 10*time.Millisecond)
	cancel()
	for range servers {
		<-done
	}
}

func TestRunner_PollsAsOftenAsAKindWants(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runs := make(chan struct{}, 100)
	kind := Kind{Name: "test", Every: time.Millisecond, Timeout: time.Minute, Poll: 2 * time.Millisecond, Run: func(context.Context, *Lease) error {
		runs <- struct{}{}
		return nil
	}}
	go NewRunner(databasetest.New(t), logr.Discard()).Run(ctx, Kind{Name: "slow", Every: time.Hour, Timeout: time.Minute, Run: func(context.Context, *Lease) error { return nil }}, kind)
	for range 3 {
		select {
		case <-runs:
		case <-time.After(4 * time.Second):
			t.Fatal("it only looks every 10 seconds")
		}
	}
}

func TestRunner_FailuresWaitLongerAndLonger(t *testing.T) {
	db := databasetest.New(t)
	runner := NewRunner(db, logr.Discard())
	fail := true
	kind := Kind{Name: "test", Every: time.Hour, Timeout: time.Minute, Run: func(context.Context, *Lease) error {
		if fail {
			panic("broken")
		}
		return nil
	}}
	for i, want := range []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second} {
		require.NoError(t, runner.runDue(t.Context(), []Kind{kind}))
		dueIn, failures, leased := jobRow(t, db)
		assert.InDelta(t, want.Seconds(), dueIn.Seconds(), 5)
		assert.Equal(t, i+1, failures)
		assert.False(t, leased)
		makeDue(t, db)
	}
	fail = false
	require.NoError(t, runner.runDue(t.Context(), []Kind{kind}))
	dueIn, failures, _ := jobRow(t, db)
	assert.InDelta(t, time.Hour.Seconds(), dueIn.Seconds(), 5)
	assert.Zero(t, failures)

	require.NoError(t, runner.runDue(t.Context(), []Kind{{Name: "test", Run: func(context.Context, *Lease) error {
		t.Error("the job is not due")
		return nil
	}}}))
	assert.Equal(t, maxBackoff, backoff(50, time.Hour))
	assert.Equal(t, time.Minute, backoff(50, time.Minute), "a failure doesn't make it wait longer than success")
}

func TestLease_ServerThatWasAwaySavesNothing(t *testing.T) {
	db := databasetest.New(t)
	runner := NewRunner(db, logr.Discard())
	insert := func(name string) func(pgx.Tx) error {
		return func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), "INSERT INTO clusters (name) VALUES ($1)", name)
			return err
		}
	}
	kind := Kind{Name: "test", Every: time.Hour, Timeout: time.Hour}

	old, err := runner.take(t.Context(), kind)
	require.NoError(t, err)
	require.NotNil(t, old)
	none, err := runner.take(t.Context(), kind)
	require.NoError(t, err)
	assert.Nil(t, none, "the job is taken")

	_, err = db.Exec(t.Context(), "UPDATE jobs SET leased_until = leased_until - interval '1 hour'")
	require.NoError(t, err)
	require.NoError(t, old.InTx(t.Context(), insert("late, but nobody else has the job")))

	current, err := runner.take(t.Context(), kind)
	require.NoError(t, err)
	require.NotNil(t, current)
	require.ErrorIs(t, old.InTx(t.Context(), insert("old")), ErrLeaseLost)
	require.ErrorIs(t, old.release(t.Context(), 0), ErrLeaseLost)
	require.NoError(t, current.InTx(t.Context(), insert("current")))
	require.NoError(t, current.release(t.Context(), time.Hour))

	var names []string
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error {
		names = append(names, "")
		return rows.Scan(&names[len(names)-1])
	}, "SELECT name FROM clusters ORDER BY id"))
	assert.Equal(t, []string{"late, but nobody else has the job", "current"}, names)
}

func TestRunner_StoppedServerLeavesTheJobToOthers(t *testing.T) {
	db := databasetest.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	NewRunner(db, logr.Discard()).Run(ctx, Kind{Name: "test", Every: time.Hour, Timeout: time.Minute,
		Run: func(ctx context.Context, _ *Lease) error {
			cancel()
			<-ctx.Done()
			return ctx.Err()
		}})
	dueIn, failures, leased := jobRow(t, db)
	assert.LessOrEqual(t, dueIn, time.Duration(0))
	assert.Zero(t, failures)
	assert.False(t, leased)
}

func TestRunner_GoesOnAfterAnOutage(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	db := databasetest.Connect(t, proxy.URL)
	var logged atomic.Int32
	runner := NewRunner(db, funcr.New(func(_, _ string) { logged.Add(1) }, funcr.Options{}))
	runner.poll = 5 * time.Millisecond
	var runs atomic.Int32
	cut := make(chan struct{})
	running, stop := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	kind := Kind{Name: "test", Every: time.Millisecond, Timeout: time.Second,
		Run: func(ctx context.Context, lease *Lease) error {
			if runs.Add(1) == 2 {
				proxy.Cut()
				close(cut)
			}
			err := lease.InTx(ctx, func(pgx.Tx) error { return nil })
			if err != nil && !errors.Is(err, ErrLeaseLost) && running.Err() == nil {
				assert.ErrorIs(t, err, database.ErrUnavailable)
			}
			return err
		}}
	go func() {
		defer close(stopped)
		runner.Run(running, kind)
	}()
	defer func() {
		stop()
		<-stopped
	}()
	<-cut
	time.Sleep(200 * time.Millisecond)
	before := runs.Load()
	assert.Equal(t, int32(2), before)
	proxy.Restore()
	require.Eventually(t, func() bool { return runs.Load() > before+1 }, 10*time.Second, 10*time.Millisecond)
	assert.Less(t, logged.Load(), int32(10), "an outage doesn't fill the log")
}

func TestNow(t *testing.T) {
	db := databasetest.New(t)
	_, err := db.Exec(t.Context(), `WITH c AS (INSERT INTO clusters (name) VALUES ('east') RETURNING id)
		INSERT INTO agents (cluster_id, created_by) SELECT id, '{}' FROM c`)
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), `INSERT INTO jobs (kind, key, cluster_id, run_at, failures)
		SELECT 'test', 'a', id, now() + interval '1 hour', 2 FROM clusters`)
	require.NoError(t, err)
	refused := errors.New("no")
	err = Now(t.Context(), db, "test", "a", time.Minute, func(ctx context.Context, lease *Lease) error {
		assert.Equal(t, "a", lease.Key)
		require.NoError(t, lease.InTx(ctx, func(pgx.Tx) error { return nil }))
		again := Now(ctx, db, "test", "a", time.Minute, func(context.Context, *Lease) error { t.Error("two at once"); return nil })
		require.ErrorIs(t, again, ErrBusy)
		return refused
	})
	require.ErrorIs(t, err, refused)
	due, failures, leased := jobRow(t, db)
	assert.InDelta(t, time.Hour, due, float64(time.Minute), "it is due as before")
	assert.Equal(t, 2, failures)
	assert.False(t, leased)
	require.ErrorIs(t, Now(t.Context(), db, "test", "b", time.Minute, nil), ErrMissing)

	// A server that lost the job can't save anything.
	err = Now(t.Context(), db, "test", "a", time.Minute, func(ctx context.Context, lease *Lease) error {
		_, err := db.Exec(ctx, "UPDATE jobs SET attempt = attempt + 1, leased_until = now() + interval '1 hour'")
		require.NoError(t, err)
		return lease.InTx(ctx, func(pgx.Tx) error { t.Error("it saves"); return nil })
	})
	require.Error(t, err)
	_, _, leased = jobRow(t, db)
	assert.True(t, leased, "the other one keeps it")
}
