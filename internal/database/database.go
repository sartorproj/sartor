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

// Package database connects to PostgreSQL and keeps its schema up to date.
package database

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// URLVariable is the environment variable with the connection URL. It is not a
// flag, because the arguments of a process are easier to see than its
// environment.
const URLVariable = "SARTOR_DATABASE_URL"

const (
	connectTimeout = 5 * time.Second
	maxRetryWait   = 30 * time.Second
	// queryTimeout also ends queries whose connection is dead without being
	// closed. The server's answers must be complete after 15 seconds.
	queryTimeout = 10 * time.Second
	// repairPeriod is the shortest time between attempts to create missing tables.
	repairPeriod  = 10 * time.Second
	repairTimeout = 5 * time.Minute
)

// ownAddress is the part of a network error that is different every time.
var ownAddress = regexp.MustCompile(`\S+->`)

// ErrUnavailable is the error of everything that needs the database while it
// can't be used.
var ErrUnavailable = errors.New("the database is not available")

// DB is a PostgreSQL database. It can't be used before Prepare is done.
// Connections that are lost later are replaced by themselves.
type DB struct {
	pool  *pgxpool.Pool
	ready atomic.Bool
	log   atomic.Pointer[logr.Logger]
	// background ends with the DB, and repairs holds what runs until then.
	background context.Context
	stop       context.CancelFunc
	mu         sync.Mutex
	repairs    sync.WaitGroup
	repairing  bool
	repairedAt time.Time
}

// Open checks the URL, but doesn't connect yet.
func Open(url string) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		// The error quotes the URL. pgx removes the password only if it can
		// find it, so the URL is left out completely.
		return nil, errors.New("invalid " + URLVariable + ": it must look like " +
			"postgres://user:password@host:5432/database?sslmode=verify-full, with special characters in the password percent-encoded")
	}
	if cfg.ConnConfig.ConnectTimeout == 0 {
		cfg.ConnConfig.ConnectTimeout = connectTimeout
	}
	if cfg.ConnConfig.RuntimeParams["application_name"] == "" {
		cfg.ConnConfig.RuntimeParams["application_name"] = "sartor"
	}
	// Nothing connects before the first query.
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		return nil, fmt.Errorf("creating the connection pool: %w", err)
	}
	d := &DB{pool: pool}
	d.background, d.stop = context.WithCancel(context.Background())
	return d, nil
}

// Close waits for running queries and closes the connections.
func (d *DB) Close() {
	d.mu.Lock()
	d.stop()
	d.mu.Unlock()
	d.repairs.Wait()
	d.pool.Close()
}

// Prepare connects and applies the missing migrations, and tries again until
// that worked or ctx ends. It gives up when the database needs a newer server.
func (d *DB) Prepare(ctx context.Context, log logr.Logger) error {
	last := ""
	for wait := time.Second; ; wait = min(2*wait, maxRetryWait) {
		err := d.PrepareOnce(ctx, log)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrServerTooOld) {
			return err
		}
		if text := ownAddress.ReplaceAllString(err.Error(), ""); text != last {
			last = text
			log.Error(err, "Database is not ready, trying again")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// PrepareOnce is Prepare without trying again.
func (d *DB) PrepareOnce(ctx context.Context, log logr.Logger) error {
	version, err := d.migrate(ctx)
	if err != nil {
		return err
	}
	log.Info("Database is ready", "schemaVersion", version)
	d.log.Store(&log)
	d.ready.Store(true)
	return nil
}

// repair applies the missing migrations in the background when err says that the
// schema isn't there: the database was replaced by an empty or an older one.
func (d *DB) repair(err error) {
	if !schemaMissing(err) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.repairing || d.background.Err() != nil || time.Since(d.repairedAt) < repairPeriod {
		return
	}
	d.repairing = true
	d.repairs.Go(func() {
		log := *d.log.Load()
		log.Info("The database has no tables of Sartor or is older, updating it", "reason", err.Error())
		ctx, cancel := context.WithTimeout(d.background, repairTimeout)
		defer cancel()
		if err := d.PrepareOnce(ctx, log); err != nil && d.background.Err() == nil {
			log.Error(err, "Could not update the database, trying again with the next request")
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		d.repairing, d.repairedAt = false, time.Now()
	})
}

// Ready tells whether Prepare is done.
func (d *DB) Ready() bool { return d.ready.Load() }

type checkKey struct{}

// WithCheck returns a ctx with which InTx only commits when check has no error. A nil check
// removes the one that ctx has. check is the last in each transaction. A transaction that changes
// what check locks, or what is locked after it by whoever ends sessions, such as webhooks for the
// audit event, calls CheckIn before that. Otherwise the two can wait for each other.
func WithCheck(ctx context.Context, check func(context.Context, pgx.Tx) error) context.Context {
	return context.WithValue(ctx, checkKey{}, check)
}

// CheckIn does the check of ctx, if there is one.
func CheckIn(ctx context.Context, tx pgx.Tx) error {
	if check, _ := ctx.Value(checkKey{}).(func(context.Context, pgx.Tx) error); check != nil {
		return check(ctx, tx)
	}
	return nil
}

// InTx runs fn in a transaction, which is committed when fn returns no error.
// Its errors are ErrUnavailable when the database is the problem.
func (d *DB) InTx(ctx context.Context, fn func(pgx.Tx) error) error {
	if !d.Ready() {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return d.classify(pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return CheckIn(ctx, tx)
	}))
}

// Reader runs statements that only read.
type Reader interface {
	Query(ctx context.Context, scan func(pgx.Rows) error, sql string, args ...any) error
}

// InSnapshot runs fn with a Reader whose statements all see the same state of the database,
// also when something is written between them.
func (d *DB) InSnapshot(ctx context.Context, fn func(Reader) error) error {
	if !d.Ready() {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return d.classify(pgx.BeginTxFunc(ctx, d.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		func(tx pgx.Tx) error { return fn(snapshot{tx}) }))
}

type snapshot struct{ tx pgx.Tx }

func (s snapshot) Query(ctx context.Context, scan func(pgx.Rows) error, sql string, args ...any) error {
	rows, err := s.tx.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	return scanAll(rows, scan)
}

func scanAll(rows pgx.Rows, scan func(pgx.Rows) error) error {
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Ping asks the database whether it is there.
func (d *DB) Ping(ctx context.Context) error {
	return d.Query(ctx, func(pgx.Rows) error { return nil }, "SELECT 1")
}

// Query runs one statement and passes every row to scan.
func (d *DB) Query(ctx context.Context, scan func(pgx.Rows) error, sql string, args ...any) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return d.Stream(ctx, scan, sql, args...)
}

// Stream is Query for results that take longer. Only ctx limits its time, and it keeps one
// of the few connections until then.
func (d *DB) Stream(ctx context.Context, scan func(pgx.Rows) error, sql string, args ...any) error {
	if !d.Ready() {
		return ErrUnavailable
	}
	rows, err := d.pool.Query(ctx, sql, args...)
	if err != nil {
		return d.classify(err)
	}
	return d.classify(scanAll(rows, scan))
}

// Exec runs one statement and returns how many rows it changed.
func (d *DB) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	if !d.Ready() {
		return 0, ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	tag, err := d.pool.Exec(ctx, sql, args...)
	return tag.RowsAffected(), d.classify(err)
}

// classify adds ErrUnavailable to the errors of a database that is away,
// starting, stopping, full or without tables. A request that was cancelled is none of these.
func (d *DB) classify(err error) error {
	d.repair(err)
	if err == nil || errors.Is(err, ErrUnavailable) || !unavailable(err) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// Refused tells whether PostgreSQL answered that it can't do what it was asked,
// so that trying again can't help.
func Refused(err error) bool {
	var answer *pgconn.PgError
	return errors.As(err, &answer) && !unavailable(err)
}

// The answers of PostgreSQL when a migration is missing.
const (
	undefinedTable  = "42P01"
	undefinedColumn = "42703"
)

func schemaMissing(err error) bool {
	var answer *pgconn.PgError
	return errors.As(err, &answer) && (answer.Code == undefinedTable || answer.Code == undefinedColumn)
}

func unavailable(err error) bool {
	var answer *pgconn.PgError
	if errors.As(err, &answer) {
		switch answer.Code[:min(2, len(answer.Code))] {
		case "08", "53", "57": // connection, resources, operator intervention
			return true
		}
		if answer.Code == undefinedTable {
			return true
		}
	}
	var connect *pgconn.ConnectError
	var network net.Error
	return errors.As(err, &connect) || errors.As(err, &network) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, pgconn.ErrConnClosed) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)
}
