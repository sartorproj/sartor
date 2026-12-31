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

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/token"
)

// Roles has every role that a key can have. A key can never approve, because it isn't a
// person.
var Roles = []access.Role{access.Viewer, access.Operator, access.Admin}

// ParseRole returns the role with this name.
func ParseRole(name string) (access.Role, error) {
	if !slices.Contains(Roles, access.Role(name)) {
		return "", fmt.Errorf("unknown role %q: use viewer, operator or admin", name)
	}
	return access.Role(name), nil
}

// MaxLifetime is the longest time until a key expires.
const MaxLifetime = 366 * 24 * time.Hour

// Errors of a key that can't be used.
var (
	ErrUnknown = errors.New("unknown API key")
	ErrExpired = errors.New("the API key has expired")
	ErrRevoked = errors.New("the API key was revoked")
)

// ErrLastAdmin means that a change would leave nobody with the role admin everywhere.
var ErrLastAdmin = errors.New("nobody would have the role admin for all clusters any more")

// Key is an API key without its secret.
type Key struct {
	ID   string
	Name string
	Role access.Role
	// Clusters are the only ones the key can be used for, or nil for all. In names, *
	// stands for any characters.
	Clusters []string
	// Namespaces are the only ones in these clusters, or nil for whole clusters.
	Namespaces []string
	CreatedAt  time.Time
	CreatedBy  actor.Actor
	ExpiresAt  time.Time
	RevokedAt  *time.Time
	LastUsedAt *time.Time
	// Rules are what access rules give it besides that. Only Check sets them.
	Rules []access.Grant
}

// Grants returns everything that the key can be used for.
func (k *Key) Grants() []access.Grant {
	return append([]access.Grant{{Role: k.Role, Clusters: k.Clusters, Namespaces: k.Namespaces}}, k.Rules...)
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
	// Names in the first column aren't patterns, so those with a * are for nothing, as they
	// always were.
	keyColumns = `id, name, role, CASE WHEN clusters IS NOT NULL AND limit_clusters IS NULL AND limit_namespaces IS NULL
			THEN ARRAY(SELECT c FROM unnest(clusters) WITH ORDINALITY u (c, i) WHERE strpos(c, '*') = 0 ORDER BY i)
			ELSE limit_clusters END,
		limit_namespaces, created_at, created_by, expires_at, revoked_at, last_used_at`
	// seeLimits is the only cluster of a key whose limits an older server can't know. No
	// cluster has this name.
	seeLimits = "(see its limits)"
	// usable is the condition for a key k that somebody can use now.
	usable = "k.revoked_at IS NULL AND k.expires_at > now()"
)

func (k *Key) fields() []any {
	return []any{&k.ID, &k.Name, &k.Role, &k.Clusters, &k.Namespaces, &k.CreatedAt, &k.CreatedBy, &k.ExpiresAt, &k.RevokedAt, &k.LastUsedAt}
}

// Issued tells whether text looks like a key made by Create.
func Issued(text string) bool {
	_, ok := token.ID(prefix, text)
	return ok
}

// Create makes a key with the name, role, clusters, namespaces and creator of k that expires after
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
	case slices.Contains(k.Namespaces, ""):
		return "", Key{}, errors.New("the name of a namespace is empty")
	case k.Role == access.Admin && len(k.Namespaces) > 0:
		return "", Key{}, errors.New("a key with the role admin can't be limited to namespaces, because it could give itself more")
	case k.CreatedBy.Kind == "":
		return "", Key{}, errors.New("nobody creates the key")
	case lifetime < time.Minute || lifetime > MaxLifetime:
		return "", Key{}, errors.New("a key must expire after at least a minute and at most a year")
	}
	if len(k.Clusters) == 0 {
		k.Clusters = nil
	}
	if len(k.Namespaces) == 0 {
		k.Namespaces = nil
	}
	clusters, limit := k.Clusters, []string(nil)
	if k.Namespaces != nil || slices.ContainsFunc(k.Clusters, access.IsPattern) {
		clusters, limit = []string{seeLimits}, k.Clusters
	}
	secret, id := token.New(prefix)
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`INSERT INTO api_keys (id, name, secret_hash, role, clusters, created_by, expires_at, limit_clusters, limit_namespaces)
			VALUES ($1, $2, $3, $4, $5, $6, now() + $7, $8, $9) RETURNING `+keyColumns,
			id, k.Name, token.Hash(secret), k.Role, clusters, k.CreatedBy, lifetime, limit, k.Namespaces).Scan(created.fields()...)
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

// Position is a place in the list of Page.
type Position struct {
	CreatedAt time.Time `json:"t"`
	ID        string    `json:"id"`
}

// Page returns at most limit keys after that one, the newest first, also those that
// can't be used any more. scope has to be everything, because keys aren't in a cluster.
func (s *Store) Page(ctx context.Context, scope access.Scope, after *Position, limit int) (keys []Key, err error) {
	if !scope.All() {
		return nil, nil
	}
	var last Position
	if after != nil {
		last = *after
	}
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var k Key
		err := rows.Scan(k.fields()...)
		keys = append(keys, k)
		return err
	}, "SELECT "+keyColumns+" FROM api_keys WHERE $1 OR (created_at, id) < ($2, $3) ORDER BY created_at DESC, id DESC LIMIT $4",
		after == nil, last.CreatedAt, last.ID, limit)
	return keys, err
}

// Revoke makes the key with this id useless at once. Revoking it again changes
// nothing. The error is ErrUnknown when there is no such key, and ErrLastAdmin when it
// is the last one in the database with the role admin everywhere.
func (s *Store) Revoke(ctx context.Context, id string, by actor.Actor) error {
	return s.revoke(ctx, id, by, false)
}

// RevokeAnyway is Revoke also for the last admin.
func (s *Store) RevokeAnyway(ctx context.Context, id string, by actor.Actor) error {
	return s.revoke(ctx, id, by, true)
}

func (s *Store) revoke(ctx context.Context, id string, by actor.Actor, anyway bool) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		return KeepAdmin(ctx, tx, anyway, func() error { return revoke(ctx, tx, id, by) })
	})
}

// KeepAdmin runs change, which can take the role admin from somebody. If nobody in the
// database has it everywhere after that, although somebody had it before, the error is
// ErrLastAdmin, unless anyway is true. Changes like this wait for each other.
func KeepAdmin(ctx context.Context, tx pgx.Tx, anyway bool, change func() error) error {
	if _, err := tx.Exec(ctx, "LOCK TABLE access_rules IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return err
	}
	admins := func() (some bool, err error) {
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM api_keys k WHERE `+usable+` AND (k.role = 'admin' AND k.clusters IS NULL
			OR EXISTS (SELECT FROM access_rules r WHERE r.subject_type = 'apiKey' AND r.subject_id = k.id AND r.role = 'admin')))`).Scan(&some)
		return some, err
	}
	before, err := admins()
	if err != nil {
		return err
	}
	if err := change(); err != nil {
		return err
	}
	after, err := admins()
	if err == nil && before && !after && !anyway {
		return ErrLastAdmin
	}
	return err
}

func revoke(ctx context.Context, tx pgx.Tx, id string, by actor.Actor) error {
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
}

func (k *Key) event(action audit.Action, by actor.Actor) audit.Event {
	details := map[string]any{"role": k.Role, "expiresAt": k.ExpiresAt.UTC()}
	if k.Clusters != nil {
		details["clusters"] = k.Clusters
	}
	if k.Namespaces != nil {
		details["namespaces"] = k.Namespaces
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
		return rows.Scan(append(key.fields(), &hash, &expired, &recordUse, &key.Rules)...)
	}, "SELECT "+keyColumns+`, secret_hash, expires_at <= now(), last_used_at IS NULL OR last_used_at < now() - $2::interval,
			(SELECT jsonb_agg(jsonb_build_object('role', r.role, 'clusters', r.clusters, 'namespaces', r.namespaces) ORDER BY r.name)
				FROM access_rules r WHERE r.subject_type = 'apiKey' AND r.subject_id = api_keys.id)
		FROM api_keys WHERE id = $1`, id, usedPeriod)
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
