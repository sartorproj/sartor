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

package database

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// ErrServerTooOld means that a newer server changed the database in a way this
// one can't work with.
var ErrServerTooOld = errors.New("this server is too old for the database")

// migrate applies the missing migrations and returns the version of the schema.
// Only one server at a time does so; the others wait for it. The lock belongs to
// a session, so this needs a direct connection to PostgreSQL and not PgBouncer in
// transaction mode.
//
// A migration only adds. What is no longer used is removed one release later, so
// that the servers of the release before keep working during an update.
func (d *DB) migrate(ctx context.Context) (int64, error) {
	files, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return 0, err
	}
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(1, 300))
	if err != nil {
		return 0, err
	}
	// Migrations get a connection of their own, because sessions of the pool
	// must not keep the lock.
	db := stdlib.OpenDB(*d.pool.Config().ConnConfig)
	defer func() { _ = db.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files, goose.WithSessionLocker(locker))
	if err != nil {
		return 0, err
	}
	if _, err := provider.Up(ctx); err != nil {
		return 0, fmt.Errorf("applying migrations: %w", err)
	}

	sources := provider.ListSources()
	newest := sources[len(sources)-1].Version
	var minimum, version int64
	err = db.QueryRowContext(ctx,
		"SELECT minimum_version, (SELECT max(version_id) FROM goose_db_version) FROM schema_requirement").Scan(&minimum, &version)
	if err != nil {
		return 0, fmt.Errorf("reading the schema version: %w", err)
	}
	if minimum > newest {
		return 0, fmt.Errorf("%w: it needs schema version %d, this server knows %d; update the server", ErrServerTooOld, minimum, newest)
	}
	return version, nil
}
