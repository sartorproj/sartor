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

// Package apikey keeps API keys in the database: with a role, an expiry and,
// if wanted, a list of clusters. Only a hash of a key is stored.
package apikey

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/token"
)

// Role is what a key can be used for.
type Role string

const (
	// Viewer reads everything.
	Viewer Role = "viewer"
	// Operator also starts what changes workloads, such as writing a
	// recommendation to Git.
	Operator Role = "operator"
	// Admin also changes the settings of Sartor.
	Admin Role = "admin"
)

// Roles has every role, the weakest first.
var Roles = []Role{Viewer, Operator, Admin}

// ParseRole returns the role with this name.
func ParseRole(name string) (Role, error) {
	if !slices.Contains(Roles, Role(name)) {
		return "", fmt.Errorf("unknown role %q: use viewer, operator or admin", name)
	}
	return Role(name), nil
}

// Includes tells whether r can do what needed can.
func (r Role) Includes(needed Role) bool {
	return slices.Contains(Roles, r) && slices.Index(Roles, r) >= slices.Index(Roles, needed)
}

// Weaker returns the weaker one of r and other.
func (r Role) Weaker(other Role) Role {
	if r.Includes(other) {
		return other
	}
	return r
}

// MaxLifetime is the longest time until a key expires.
const MaxLifetime = 366 * 24 * time.Hour

// Errors of a key that can't be used.
var (
	ErrUnknown = errors.New("unknown API key")
	ErrExpired = errors.New("the API key has expired")
	ErrRevoked = errors.New("the API key was revoked")
)

// Key is an API key without its secret.
type Key struct {
	ID   string
	Name string
	Role Role
	// Clusters are the only ones the key can be used for, or nil for all.
	Clusters   []string
	CreatedAt  time.Time
	CreatedBy  actor.Actor
	ExpiresAt  time.Time
	RevokedAt  *time.Time
	LastUsedAt *time.Time
}

// Store has the keys in the database.
type Store struct {
	db *database.DB
	// any is true once there was a key. Keys are never deleted.
	any atomic.Bool
}

// NewStore returns the keys in db.
func NewStore(db *database.DB) *Store { return &Store{db: db} }

const (
	prefix     = "sartor_"
	usedPeriod = time.Minute
	keyColumns = "id, name, role, clusters, created_at, created_by, expires_at, revoked_at, last_used_at"
)

func (k *Key) fields() []any {
	return []any{&k.ID, &k.Name, &k.Role, &k.Clusters, &k.CreatedAt, &k.CreatedBy, &k.ExpiresAt, &k.RevokedAt, &k.LastUsedAt}
}

// Issued tells whether text looks like a key made by Create.
func Issued(text string) bool {
	_, ok := token.ID(prefix, text)
	return ok
}

// Create makes a key with the name, role, clusters and creator of k that expires after
// lifetime. The secret is what a client sends. It can't be read again.
func (s *Store) Create(ctx context.Context, k Key, lifetime time.Duration) (secret string, created Key, err error) {
	switch {
	case strings.TrimSpace(k.Name) == "" || len(k.Name) > 100 || strings.ContainsFunc(k.Name, unicode.IsControl):
		return "", Key{}, errors.New("a key needs a name of at most 100 characters")
	case !slices.Contains(Roles, k.Role):
		_, err := ParseRole(string(k.Role))
		return "", Key{}, err
	case slices.Contains(k.Clusters, ""):
		return "", Key{}, errors.New("the name of a cluster is empty")
	case k.CreatedBy.Kind == "":
		return "", Key{}, errors.New("nobody creates the key")
	case lifetime < time.Minute || lifetime > MaxLifetime:
		return "", Key{}, errors.New("a key must expire after at least a minute and at most a year")
	}
	if len(k.Clusters) == 0 {
		k.Clusters = nil
	}
	secret, id := token.New(prefix)
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			"INSERT INTO api_keys (id, name, secret_hash, role, clusters, created_by, expires_at) VALUES ($1, $2, $3, $4, $5, $6, now() + $7) RETURNING "+keyColumns,
			id, k.Name, token.Hash(secret), k.Role, k.Clusters, k.CreatedBy, lifetime).Scan(created.fields()...)
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, created.event(audit.APIKeyCreate, k.CreatedBy))
	})
	if err != nil {
		return "", Key{}, err
	}
	return secret, created, nil
}

// List returns all keys, also those that can't be used any more, oldest first.
func (s *Store) List(ctx context.Context) (keys []Key, err error) {
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var k Key
		if err := rows.Scan(k.fields()...); err != nil {
			return err
		}
		keys = append(keys, k)
		return nil
	}, "SELECT "+keyColumns+" FROM api_keys ORDER BY created_at, id")
	return keys, err
}

// Revoke makes the key with this id useless at once. Revoking it again changes
// nothing. The error is ErrUnknown when there is no such key.
func (s *Store) Revoke(ctx context.Context, id string, by actor.Actor) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		var k Key
		err := tx.QueryRow(ctx, "UPDATE api_keys SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL RETURNING "+keyColumns, id).
			Scan(k.fields()...)
		if err == nil {
			return audit.Record(ctx, tx, k.event(audit.APIKeyRevoke, by))
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM api_keys WHERE id = $1)", id).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrUnknown
		}
		return nil
	})
}

func (k *Key) event(action audit.Action, by actor.Actor) audit.Event {
	details := map[string]any{"role": k.Role, "expiresAt": k.ExpiresAt.UTC()}
	if k.Clusters != nil {
		details["clusters"] = k.Clusters
	}
	return audit.Event{Actor: by, Action: action, Object: audit.Object{Type: audit.TypeAPIKey, ID: k.ID, Name: k.Name}, Details: details}
}

// Any tells whether there is a key, also one that can't be used any more.
func (s *Store) Any(ctx context.Context) (exists bool, err error) {
	if s.any.Load() {
		return true, nil
	}
	err = s.db.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&exists) }, "SELECT EXISTS (SELECT FROM api_keys)")
	if exists {
		s.any.Store(true)
	}
	return exists, err
}

// Check returns the key that secret is, or one of the errors above.
func (s *Store) Check(ctx context.Context, secret string) (Key, error) {
	id, ok := token.ID(prefix, secret)
	if !ok {
		return Key{}, ErrUnknown
	}
	var (
		key                Key
		hash               []byte
		expired, recordUse bool
	)
	err := s.db.Query(ctx, func(rows pgx.Rows) error {
		return rows.Scan(append(key.fields(), &hash, &expired, &recordUse)...)
	}, "SELECT "+keyColumns+", secret_hash, expires_at <= now(), last_used_at IS NULL OR last_used_at < now() - $2::interval "+
		"FROM api_keys WHERE id = $1", id, usedPeriod)
	if err != nil {
		return Key{}, err
	}
	// Only who has the whole key learns whether it has expired.
	switch {
	case !token.Matches(secret, hash):
		return Key{}, ErrUnknown
	case key.RevokedAt != nil:
		return Key{}, ErrRevoked
	case expired:
		return Key{}, ErrExpired
	}
	if recordUse {
		// The time of the last use is only informative, so a failure is not
		// a reason to refuse the request.
		_, _ = s.db.Exec(ctx, "UPDATE api_keys SET last_used_at = now() WHERE id = $1", id)
	}
	return key, nil
}
