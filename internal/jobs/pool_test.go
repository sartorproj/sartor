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
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

// addJobs creates jobs for the clusters 1 to n, and returns their ids.
func addJobs(t *testing.T, db *database.DB, n, perCluster int) (ids []int64) {
	t.Helper()
	for i := range n {
		var id int64
		require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&id) },
			"INSERT INTO clusters (name) VALUES ($1) RETURNING id", fmt.Sprint("c", i)))
		_, err := db.Exec(t.Context(), "INSERT INTO agents (cluster_id, created_by) VALUES ($1, '{}')", id)
		require.NoError(t, err)
		_, err = db.Exec(t.Context(), `INSERT INTO jobs (kind, key, cluster_id, version)
			SELECT 'test', $1::bigint || '/' || g, $1::bigint, 'a' FROM generate_series(1, $2::int) g`, id, perCluster)
		require.NoError(t, err)
		ids = append(ids, id)
	}
	return ids
}

func runPool(t *testing.T, db *database.DB, p Pool) (stop func()) {
	t.Helper()
	p.Poll = 5 * time.Millisecond
	p.Kind.Name, p.Kind.Timeout = "test", time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	var running sync.WaitGroup
	running.Go(func() { NewRunner(db, logr.Discard()).RunPool(ctx, p) })
	stop = sync.OnceFunc(func() { cancel(); running.Wait() })
	t.Cleanup(stop)
	return stop
}

func due(t *testing.T, db *database.DB) (n int) {
	t.Helper()
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) },
		"SELECT count(*) FROM jobs WHERE run_at <= now() OR leased_until IS NOT NULL"))
	return n
}

// TestPool_SlowCluster leaves room for the others.
func TestPool_SlowCluster(t *testing.T) {
	db := databasetest.New(t)
	ids := addJobs(t, db, 3, 10)
	slow, away := ids[0], ids[2]
	var mu sync.Mutex
	running, most, done := map[int64]int{}, map[int64]int{}, map[int64]int{}
	release := make(chan struct{})
	stop := runPool(t, db, Pool{
		Workers: 4, PerCluster: 2, Clusters: func(context.Context) ([]int64, error) { return ids[:2], nil },
		Kind: Kind{Every: time.Hour, Run: func(_ context.Context, l *Lease) error {
			mu.Lock()
			running[l.Cluster]++
			most[l.Cluster] = max(most[l.Cluster], running[l.Cluster])
			mu.Unlock()
			if l.Cluster == slow {
				<-release
			}
			mu.Lock()
			defer mu.Unlock()
			running[l.Cluster]--
			done[l.Cluster]++
			return nil
		}},
	})
	count := func(id int64) int { mu.Lock(); defer mu.Unlock(); return done[id] }
	require.Eventually(t, func() bool { return count(ids[1]) == 10 }, 10*time.Second, 5*time.Millisecond)
	assert.Zero(t, count(slow))
	close(release)
	require.Eventually(t, func() bool { return count(slow) == 10 && due(t, db) == 10 }, 10*time.Second, 5*time.Millisecond)
	stop()
	assert.Zero(t, done[away], "this server can't do them")
	assert.LessOrEqual(t, most[slow], 2)
	assert.LessOrEqual(t, most[ids[1]], 2)
}

func TestPool_NextRun(t *testing.T) {
	db := databasetest.New(t)
	ids := addJobs(t, db, 1, 1)
	runs := make(chan struct{}, 10)
	changed := false
	stop := runPool(t, db, Pool{
		Workers: 1, PerCluster: 1, Clusters: func(context.Context) ([]int64, error) { return ids, nil },
		Kind: Kind{Every: time.Hour, Run: func(ctx context.Context, l *Lease) error {
			if !changed {
				changed = true
				_, err := db.Exec(ctx, "UPDATE jobs SET version = 'b', run_at = now()")
				assert.NoError(t, err)
			}
			l.RunAgainIn(3 * time.Hour)
			runs <- struct{}{}
			return nil
		}},
	})
	<-runs
	<-runs // At once, because its version changed.
	require.Eventually(t, func() bool { return due(t, db) == 0 }, 10*time.Second, 5*time.Millisecond)
	stop()
	assert.Empty(t, runs)
	dueIn, _, _ := jobRow(t, db)
	assert.InDelta(t, 3*time.Hour.Seconds(), dueIn.Seconds(), 10)
}

// TestPool_DatabaseAway gives a job back once the database is there again.
func TestPool_DatabaseAway(t *testing.T) {
	url := databasetest.URL(t)
	db := databasetest.Connect(t, url)
	ids := addJobs(t, db, 1, 1)
	proxy := databasetest.NewProxy(t, url)
	runPool(t, databasetest.Connect(t, proxy.URL), Pool{
		Workers: 1, PerCluster: 1, Clusters: func(context.Context) ([]int64, error) { return ids, nil },
		Kind: Kind{Every: time.Hour, Run: func(context.Context, *Lease) error {
			proxy.Cut()
			time.AfterFunc(300*time.Millisecond, proxy.Restore)
			return errors.New("the database went away")
		}},
	})
	require.Eventually(t, func() bool { _, failures, leased := jobRow(t, db); return failures == 1 && !leased },
		10*time.Second, 5*time.Millisecond)
}

// TestRunner_StopWhileTaking has servers that stop at any moment while they take a job.
// The next one doesn't have to wait until its lease ends.
func TestRunner_StopWhileTaking(t *testing.T) {
	db := databasetest.New(t)
	ids := addJobs(t, db, 1, 1)
	p := Pool{
		Workers: 1, PerCluster: 1, Poll: time.Millisecond, Clusters: func(context.Context) ([]int64, error) { return ids, nil },
		Kind: Kind{Name: "test", Timeout: time.Minute, Run: func(ctx context.Context, _ *Lease) error { return ctx.Err() }},
	}
	for i := range 400 {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Duration(i%200)*20*time.Microsecond, cancel)
		NewRunner(db, logr.Discard()).RunPool(ctx, p)
		left := 0
		require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&left) },
			"SELECT count(*) FROM jobs WHERE leased_until IS NOT NULL"))
		require.Zero(t, left, "attempt %d", i)
	}
}
