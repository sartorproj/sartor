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

package database_test

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

func count(t *testing.T, db *database.DB, query string) (n int) {
	t.Helper()
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, query))
	return n
}

func migrations(t *testing.T) int {
	t.Helper()
	files, err := fs.Glob(os.DirFS("migrations"), "*.sql")
	require.NoError(t, err)
	return len(files)
}

const appliedMigrations = "SELECT count(*) FROM goose_db_version WHERE version_id > 0"

func TestPrepare_EmptyAndMigratedDatabase(t *testing.T) {
	url := databasetest.URL(t)
	first := databasetest.Connect(t, url)
	assert.Equal(t, migrations(t), count(t, first, appliedMigrations))
	_, err := first.Exec(t.Context(), "INSERT INTO clusters (name) VALUES ('kept')")
	require.NoError(t, err)

	second := databasetest.Connect(t, url)
	assert.Equal(t, migrations(t), count(t, second, appliedMigrations), "a second start applies nothing")
	assert.Equal(t, 1, count(t, second, "SELECT count(*) FROM clusters"))
}

func TestPrepare_ServersMigrateAtOnce(t *testing.T) {
	url := databasetest.URL(t)
	var servers errgroup.Group
	for range 5 {
		db, err := database.Open(url)
		require.NoError(t, err)
		t.Cleanup(db.Close)
		servers.Go(func() error {
			// One attempt must be enough: nothing may fail and be tried again.
			log := funcr.New(func(_, args string) {
				if strings.Contains(args, "trying again") {
					t.Error(args)
				}
			}, funcr.Options{})
			return db.Prepare(t.Context(), log)
		})
	}
	require.NoError(t, servers.Wait())
	assert.Equal(t, migrations(t), count(t, databasetest.Connect(t, url), appliedMigrations))
}

func TestPrepare_NewerSchema(t *testing.T) {
	url := databasetest.URL(t)
	db := databasetest.Connect(t, url)
	_, err := db.Exec(t.Context(), "INSERT INTO goose_db_version (version_id, is_applied) VALUES (999, true)")
	require.NoError(t, err)
	databasetest.Connect(t, url) // a newer server only added something

	_, err = db.Exec(t.Context(), "UPDATE schema_requirement SET minimum_version = 999")
	require.NoError(t, err)
	old, err := database.Open(url)
	require.NoError(t, err)
	defer old.Close()
	err = old.Prepare(t.Context(), logr.Discard())
	require.ErrorIs(t, err, database.ErrServerTooOld)
	assert.ErrorContains(t, err, "needs schema version 999")
	assert.False(t, old.Ready())
}

func TestPrepare_WaitsForTheDatabase(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	proxy.Cut()
	db, err := database.Open(proxy.URL)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.Exec(t.Context(), "SELECT 1")
	require.ErrorIs(t, err, database.ErrUnavailable)
	require.ErrorIs(t, db.Query(t.Context(), nil, "SELECT 1"), database.ErrUnavailable)
	require.ErrorIs(t, db.InTx(t.Context(), nil), database.ErrUnavailable)

	done := make(chan error, 1)
	go func() { done <- db.Prepare(t.Context(), logr.Discard()) }()
	time.Sleep(200 * time.Millisecond)
	assert.False(t, db.Ready())
	proxy.Restore()
	require.NoError(t, <-done)
	assert.True(t, db.Ready())

	// The connection is lost while it is used, and comes back by itself.
	started := make(chan struct{})
	go func() {
		<-started
		proxy.Cut()
	}()
	err = db.InTx(t.Context(), func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "INSERT INTO clusters (name) VALUES ('lost')"); err != nil {
			return err
		}
		close(started)
		_, err := tx.Exec(t.Context(), "SELECT pg_sleep(20)")
		return err
	})
	require.ErrorIs(t, err, database.ErrUnavailable)
	_, err = db.Exec(t.Context(), "SELECT 1")
	require.ErrorIs(t, err, database.ErrUnavailable)
	proxy.Restore()
	assert.Zero(t, count(t, db, "SELECT count(*) FROM clusters"))
}

func TestPrepare_StopsWithTheServer(t *testing.T) {
	db, err := database.Open("postgres://user:secret@127.0.0.1:1/none?sslmode=disable")
	require.NoError(t, err)
	defer db.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	var logged []string
	log := funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{})
	require.ErrorIs(t, db.Prepare(ctx, log), context.DeadlineExceeded)
	require.Len(t, logged, 1, "the same problem is logged once")
	assert.NotContains(t, logged[0], "secret")
}

func TestReplacedDatabase(t *testing.T) {
	const add = "INSERT INTO clusters (name) VALUES ('east')"
	db := databasetest.New(t)
	_, err := db.Exec(t.Context(), "DROP SCHEMA public CASCADE")
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), "CREATE SCHEMA public")
	require.NoError(t, err)

	var requests errgroup.Group
	for range 5 {
		requests.Go(func() error {
			_, err := db.Exec(t.Context(), add)
			return err
		})
	}
	require.ErrorIs(t, requests.Wait(), database.ErrUnavailable)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := db.Exec(t.Context(), add+" ON CONFLICT DO NOTHING")
		require.NoError(c, err)
		// Requests can work before the last tables are there.
		applied := 0
		require.NoError(c, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&applied) }, appliedMigrations))
		assert.Equal(c, migrations(t), applied)
	}, 20*time.Second, 20*time.Millisecond)
	assert.Equal(t, 1, count(t, db, "SELECT count(*) FROM clusters"))
	assert.True(t, db.Ready())
}

func TestErrors(t *testing.T) {
	url := databasetest.URL(t)
	db := databasetest.Connect(t, url)

	_, err := db.Exec(t.Context(), "SELECT nonsense")
	require.Error(t, err)
	assert.NotErrorIs(t, err, database.ErrUnavailable)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = db.Exec(canceled, "SELECT 1")
	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, database.ErrUnavailable)

	// The administrator stops the server.
	other, err := sql.Open("pgx", url)
	require.NoError(t, err)
	defer func() { _ = other.Close() }()
	err = db.InTx(t.Context(), func(tx pgx.Tx) error {
		_, err := other.ExecContext(t.Context(),
			"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()")
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), "SELECT 1")
		return err
	})
	require.ErrorIs(t, err, database.ErrUnavailable)
	assert.Equal(t, 1, count(t, db, "SELECT 1"))
}

func TestOpen_InvalidURL(t *testing.T) {
	for _, url := range []string{
		"postgres://user:p@ss/w%rd@host:port/db", "postgres://user:hunter2@host:99999999/db", "host=a password='hunter2 port=b",
	} {
		_, err := database.Open(url)
		require.Error(t, err, url)
		assert.NotContains(t, err.Error(), "hunter2")
		assert.NotContains(t, err.Error(), "w%rd")
		assert.ErrorContains(t, err, database.URLVariable)
	}
}

// TestPrepare_FormerIDs adds the index for former ids of changes while somebody else reads and
// writes them for long. The server gives up, lets others write, and tries again.
func TestPrepare_FormerIDs(t *testing.T) {
	url := databasetest.URL(t)
	db, err := pgxpool.New(t.Context(), url)
	require.NoError(t, err)
	defer db.Close()
	before, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(db), os.DirFS("migrations"))
	require.NoError(t, err)
	_, err = before.UpTo(t.Context(), 18)
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), `INSERT INTO clusters (name) VALUES ('east');
		INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters`)
	require.NoError(t, err)
	number := func(query string) (n int) {
		require.NoError(t, db.QueryRow(t.Context(), query).Scan(&n))
		return n
	}
	const write = `INSERT INTO changes (id, workload_id, tailoring_cluster, tailoring_namespace, tailoring_name, state, created_at, record)
		SELECT $1, id, 'east', 'shop', 'web', 'open', now(), '{"formerIds": ["chg_old"]}' FROM workloads`
	const valid = "SELECT count(*) FROM pg_index WHERE indexrelid = to_regclass('changes_former_ids') AND indisvalid"

	reader, err := db.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	defer func() { _ = reader.Rollback(context.Background()) }()
	_, err = reader.Exec(t.Context(), "SELECT count(*) FROM changes")
	require.NoError(t, err)
	writer, err := db.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = writer.Rollback(context.Background()) }()
	_, err = writer.Exec(t.Context(), write, "chg_slow")
	require.NoError(t, err)

	server, err := database.Open(url)
	require.NoError(t, err)
	defer server.Close()
	gaveUp := make(chan string, 10)
	done := make(chan error, 1)
	go func() {
		done <- server.Prepare(t.Context(), funcr.New(func(_, args string) {
			if strings.Contains(args, "trying again") {
				gaveUp <- args
			}
		}, funcr.Options{}))
	}()
	select {
	case why := <-gaveUp:
		assert.Contains(t, why, "lock timeout")
	case err := <-done:
		require.Fail(t, "it didn't wait for the writer", "%v", err)
	case <-time.After(20 * time.Second):
		require.Fail(t, "it waits for too long")
	}
	assert.False(t, server.Ready())
	assert.Zero(t, number("SELECT count(*) FROM pg_class WHERE relname LIKE 'changes_former_ids%'"))
	assert.Equal(t, 18, number("SELECT max(version_id) FROM goose_db_version"))
	// At the latest when the next attempt has given up too.
	waiting, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	_, err = db.Exec(waiting, write, "chg_meanwhile")
	require.NoError(t, err, "nobody else can write")

	require.NoError(t, writer.Commit(t.Context()))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		require.Fail(t, "it doesn't try again, or waits for the reader")
	}
	assert.True(t, server.Ready())
	assert.Equal(t, 1, number(valid))
	assert.Equal(t, migrations(t), number(appliedMigrations))
	assert.Equal(t, 2, number("SELECT count(*) FROM changes"))
}

// What a server of the version before has written still works once a drain can be approved too.
func TestPrepare_ApprovalsBeforeDrains(t *testing.T) {
	url := databasetest.URL(t)
	pool, err := pgxpool.New(t.Context(), url)
	require.NoError(t, err)
	defer pool.Close()
	before, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(pool), os.DirFS("migrations"))
	require.NoError(t, err)
	_, err = before.UpTo(t.Context(), 24)
	require.NoError(t, err)
	const old = `INSERT INTO approvals (change_id, workload_id, digest, content, requesters, requester_unknown, allow_self, valid_for, expires_at)
		SELECT $1, id, 'sha256:1', '{}', '[]', false, false, '1 day', now() + interval '1 day' FROM workloads`
	_, err = pool.Exec(t.Context(), `INSERT INTO clusters (name) VALUES ('east');
		INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters`)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), old, "chg_before")
	require.NoError(t, err)

	db := databasetest.Connect(t, url)
	assert.Equal(t, migrations(t), count(t, db, appliedMigrations))
	assert.Equal(t, 1, count(t, db, "SELECT count(*) FROM approvals WHERE state = 'pending' AND workload_id IS NOT NULL AND cluster_id IS NULL"))
	_, err = db.Exec(t.Context(), old, "chg_rollout")
	require.NoError(t, err, "a server of the version before still runs during a rollout")
	const drain = `INSERT INTO approvals (change_id, cluster_id, workload_id, digest, content, requesters, requester_unknown, allow_self, valid_for, expires_at)
		SELECT 'drn_1', cluster_id, %s, 'sha256:1', '{}', '[]', false, false, '1 day', now() + interval '1 day' FROM workloads`
	_, err = db.Exec(t.Context(), strings.Replace(drain, "%s", "NULL", 1))
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), strings.NewReplacer("%s", "id", "drn_1", "drn_2").Replace(drain))
	require.ErrorContains(t, err, "check constraint", "it is for a workload or a cluster")
}
