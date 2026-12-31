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

package apikey

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

var creator = actor.Actor{Kind: actor.APIKey, ID: "x", Name: "admin", CredentialID: "x", Origin: "api"}

// The parts of a key.
const idLength, secretLength = 12, 52

func TestParseRole(t *testing.T) {
	for _, name := range []string{"Admin", "", "root", "approver"} {
		_, err := ParseRole(name)
		require.ErrorContains(t, err, fmt.Sprintf("unknown role %q", name))
	}
	role, err := ParseRole("operator")
	require.NoError(t, err)
	assert.Equal(t, access.Operator, role)
}

func TestStore(t *testing.T) {
	db := databasetest.New(t)
	s := NewStore(db)
	exists, err := s.Any(t.Context())
	require.NoError(t, err)
	assert.False(t, exists)

	token, created, err := s.Create(t.Context(), Key{Name: "ci", Role: access.Viewer, Clusters: []string{"a", "b"}, CreatedBy: creator}, time.Hour)
	require.NoError(t, err)
	assert.True(t, Issued(token))
	assert.WithinDuration(t, time.Now().Add(time.Hour), created.ExpiresAt, time.Minute)
	other, _, err := s.Create(t.Context(), Key{Name: "ci", Role: access.Admin, Clusters: []string{}, CreatedBy: creator}, MaxLifetime)
	require.NoError(t, err)

	key, err := s.Check(t.Context(), token)
	require.NoError(t, err)
	assert.Equal(t, created, key)
	assert.Equal(t, []string{"a", "b"}, key.Clusters)
	assert.Equal(t, creator, key.CreatedBy)
	key, err = s.Check(t.Context(), other)
	require.NoError(t, err)
	assert.Nil(t, key.Clusters)

	// The id of one key with the secret of another one.
	mixed := token[:len(prefix)+idLength] + other[len(prefix)+idLength:]
	for _, bad := range []string{
		"", "sartor_", mixed, token[:len(token)-1], token + "a", strings.ToUpper(token), token[:len(token)-1] + "0", " " + token, prefix + strings.Repeat("\xff", idLength) + "_" + strings.Repeat("a", secretLength),
		prefix + "aaaaaaaaaaaa_" + strings.Repeat("a", secretLength), prefix + "' OR true --_" + strings.Repeat("a", secretLength),
	} {
		_, err := s.Check(t.Context(), bad)
		require.ErrorIs(t, err, ErrUnknown, bad)
	}

	require.NoError(t, s.Revoke(t.Context(), created.ID, creator))
	_, err = s.Check(t.Context(), token)
	require.ErrorIs(t, err, ErrRevoked)
	keys, err := s.List(t.Context())
	require.NoError(t, err)
	require.Len(t, keys, 2)
	revokedAt := *keys[0].RevokedAt
	require.NoError(t, s.Revoke(t.Context(), created.ID, creator))
	keys, err = s.List(t.Context())
	require.NoError(t, err)
	assert.Equal(t, revokedAt, *keys[0].RevokedAt, "the first revocation counts")
	require.ErrorIs(t, s.Revoke(t.Context(), "nothing", creator), ErrUnknown)
	events, err := audit.NewLog(db, "home", logr.Discard()).Events(t.Context(), audit.Query{Scope: access.Everything(), Limit: 10})
	require.NoError(t, err)
	actions := make([]audit.Action, 0, len(events))
	for _, e := range events {
		actions = append(actions, e.Action)
		assert.Equal(t, creator, e.Actor)
		assert.Equal(t, "ci", e.Object.Name)
	}
	assert.Equal(t, []audit.Action{audit.APIKeyRevoke, audit.APIKeyCreate, audit.APIKeyCreate}, actions, "revoking it again is no news")

	_, err = db.Exec(t.Context(), "UPDATE api_keys SET expires_at = now()")
	require.NoError(t, err)
	_, err = s.Check(t.Context(), other)
	require.ErrorIs(t, err, ErrExpired)
	exists, err = s.Any(t.Context())
	require.NoError(t, err)
	assert.True(t, exists, "keys that can't be used count too")
}

// A key can't have more after an update of the server, nor in an older server that knows
// only the first column.
func TestStore_Limits(t *testing.T) {
	db := databasetest.New(t)
	s := NewStore(db)
	for name, test := range map[string]struct {
		clusters, namespaces, old []string
	}{
		"all":        {nil, nil, nil},
		"clusters":   {[]string{"a", "b"}, nil, []string{"a", "b"}},
		"pattern":    {[]string{"prod-*", "a"}, nil, []string{seeLimits}},
		"namespaces": {nil, []string{"shop"}, []string{seeLimits}},
		"both":       {[]string{"a"}, []string{"shop-*"}, []string{seeLimits}},
	} {
		token, created, err := s.Create(t.Context(), Key{Name: name, Role: access.Operator, Clusters: test.clusters, Namespaces: test.namespaces, CreatedBy: creator}, time.Hour)
		require.NoError(t, err, name)
		key, err := s.Check(t.Context(), token)
		require.NoError(t, err, name)
		assert.Equal(t, created, key, name)
		assert.Equal(t, []access.Grant{{Role: access.Operator, Clusters: test.clusters, Namespaces: test.namespaces}}, key.Grants(), name)
		var old []string
		require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&old) }, "SELECT clusters FROM api_keys WHERE id = $1", key.ID))
		assert.Equal(t, test.old, old, name)
	}

	// An older server took any name, and none was a pattern.
	token, key, err := s.Create(t.Context(), Key{Name: "old", Role: access.Viewer, Clusters: []string{"b", "a"}, CreatedBy: creator}, time.Hour)
	require.NoError(t, err)
	for old, want := range map[string][]string{"{b,*,a}": {"b", "a"}, "{*}": {}, "{prod-*}": {}} {
		_, err := db.Exec(t.Context(), "UPDATE api_keys SET clusters = $2::text::text[] WHERE id = $1", key.ID, old)
		require.NoError(t, err)
		key, err := s.Check(t.Context(), token)
		require.NoError(t, err)
		assert.Equal(t, want, key.Clusters, old)
		assert.False(t, key.Grants()[0].Scope(access.Read).Some("prod-1"), old)
	}
	for _, wrong := range []string{
		"UPDATE api_keys SET clusters = NULL, limit_namespaces = '{shop}'", "UPDATE api_keys SET role = 'admin', limit_namespaces = '{shop}'",
		"UPDATE api_keys SET limit_clusters = '{}'",
	} {
		_, err := db.Exec(t.Context(), wrong)
		require.Error(t, err, wrong)
	}
}

func TestStore_LastAdmin(t *testing.T) {
	db := databasetest.New(t)
	s := NewStore(db)
	create := func(role access.Role, clusters ...string) string {
		t.Helper()
		_, k, err := s.Create(t.Context(), Key{Name: "k", Role: role, Clusters: clusters, CreatedBy: creator}, time.Hour)
		require.NoError(t, err)
		return k.ID
	}
	first, viewer := create(access.Admin), create(access.Viewer)
	create(access.Admin, "east")
	require.ErrorIs(t, s.Revoke(t.Context(), first, creator), ErrLastAdmin)
	events, err := audit.NewLog(db, "home", logr.Discard()).Events(t.Context(), audit.Query{Scope: access.Everything(), Action: "api_key.revoke", Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, events)
	second := create(access.Admin)
	require.NoError(t, s.Revoke(t.Context(), first, creator), "there is another one")
	require.ErrorIs(t, s.Revoke(t.Context(), second, creator), ErrLastAdmin)

	_, err = db.Exec(t.Context(), `INSERT INTO access_rules (name, description, subject_type, subject_id, role, created_by, updated_by)
		VALUES ('ops', '', 'apiKey', $1, 'admin', '{}', '{}')`, viewer)
	require.NoError(t, err)
	require.NoError(t, s.Revoke(t.Context(), second, creator), "a rule makes another key one")
	require.ErrorIs(t, s.Revoke(t.Context(), viewer, creator), ErrLastAdmin)
	_, err = db.Exec(t.Context(), "UPDATE api_keys SET expires_at = now() WHERE id = $1", viewer)
	require.NoError(t, err)
	require.NoError(t, s.Revoke(t.Context(), viewer, creator), "it wasn't one any more")
	last := create(access.Admin)
	require.NoError(t, s.RevokeAnyway(t.Context(), last, creator))
}

// Two admins who revoke each other at the same time don't lock everybody out.
func TestStore_LastAdminAtOnce(t *testing.T) {
	s := NewStore(databasetest.New(t))
	for range 10 {
		var ids [2]string
		for i := range ids {
			_, k, err := s.Create(t.Context(), Key{Name: "k", Role: access.Admin, CreatedBy: creator}, time.Hour)
			require.NoError(t, err)
			ids[i] = k.ID
		}
		var errs [2]error
		var wg sync.WaitGroup
		for i := range ids {
			wg.Go(func() { errs[i] = s.Revoke(t.Context(), ids[i], creator) })
		}
		wg.Wait()
		failed := 0
		for i, err := range errs {
			if err != nil {
				require.ErrorIs(t, err, ErrLastAdmin)
				failed++
				require.NoError(t, s.RevokeAnyway(t.Context(), ids[i], creator))
			}
		}
		assert.Equal(t, 1, failed)
	}
}

func TestStore_LastUse(t *testing.T) {
	db := databasetest.New(t)
	s := NewStore(db)
	token, _, err := s.Create(t.Context(), Key{Name: "ci", Role: access.Viewer, CreatedBy: creator}, time.Hour)
	require.NoError(t, err)
	lastUse := func() time.Time {
		_, err := s.Check(t.Context(), token)
		require.NoError(t, err)
		keys, err := s.List(t.Context())
		require.NoError(t, err)
		require.NotNil(t, keys[0].LastUsedAt)
		return *keys[0].LastUsedAt
	}
	first := lastUse()
	assert.Equal(t, first, lastUse(), "not written on each request")
	_, err = db.Exec(t.Context(), "UPDATE api_keys SET last_used_at = now() - interval '2 minutes'")
	require.NoError(t, err)
	assert.False(t, lastUse().Before(first))
}

func TestStore_KeepsNoSecret(t *testing.T) {
	db := databasetest.New(t)
	token, _, err := NewStore(db).Create(t.Context(), Key{Name: "ci", Role: access.Viewer, CreatedBy: creator}, time.Hour)
	require.NoError(t, err)
	var row string
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&row) }, "SELECT api_keys::text FROM api_keys"))
	secret := token[len(prefix)+idLength+1:]
	assert.NotContains(t, row, secret)
	assert.NotContains(t, row, fmt.Sprintf("%x", secret))
}

func TestStore_CreateRefuses(t *testing.T) {
	s := NewStore(nil)
	valid := Key{Name: "ci", Role: access.Viewer, CreatedBy: creator}
	for name, test := range map[string]struct {
		change   func(*Key)
		lifetime time.Duration
		want     string
	}{
		"no name":         {func(k *Key) { k.Name = " " }, time.Hour, "needs a name"},
		"control":         {func(k *Key) { k.Name = "a\nb" }, time.Hour, "needs a name"},
		"long name":       {func(k *Key) { k.Name = strings.Repeat("a", 101) }, time.Hour, "needs a name"},
		"no role":         {func(k *Key) { k.Role = "" }, time.Hour, "unknown role"},
		"empty cluster":   {func(k *Key) { k.Clusters = []string{"a", ""} }, time.Hour, "cluster is empty"},
		"approver":        {func(k *Key) { k.Role = access.Approver }, time.Hour, "unknown role"},
		"empty namespace": {func(k *Key) { k.Namespaces = []string{""} }, time.Hour, "namespace is empty"},
		"limited admin":   {func(k *Key) { k.Role, k.Namespaces = access.Admin, []string{"shop"} }, time.Hour, "can't be limited to namespaces"},
		"nobody":          {func(k *Key) { k.CreatedBy = actor.Actor{} }, time.Hour, "nobody creates"},
		"no expiry":       {func(*Key) {}, 0, "must expire"},
		"too long":        {func(*Key) {}, MaxLifetime + time.Second, "must expire"},
	} {
		k := valid
		test.change(&k)
		_, _, err := s.Create(t.Context(), k, test.lifetime)
		require.ErrorContains(t, err, test.want, name)
	}
}

func TestStore_DatabaseAway(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	s := NewStore(databasetest.Connect(t, proxy.URL))
	token, key, err := s.Create(t.Context(), Key{Name: "ci", Role: access.Viewer, CreatedBy: creator}, time.Hour)
	require.NoError(t, err)
	proxy.Cut()
	_, err = s.Check(t.Context(), token)
	require.ErrorIs(t, err, database.ErrUnavailable)
	_, err = NewStore(s.db).Any(t.Context())
	require.ErrorIs(t, err, database.ErrUnavailable)
	require.ErrorIs(t, s.Revoke(t.Context(), key.ID, creator), database.ErrUnavailable)
	for _, bad := range []string{"something else", token[:20] + "0" + token[21:]} {
		assert.False(t, Issued(bad))
		_, err = s.Check(t.Context(), bad)
		require.ErrorIs(t, err, ErrUnknown, "the database isn't asked")
	}

	proxy.Restore()
	_, err = s.Check(t.Context(), token)
	require.NoError(t, err)
}
