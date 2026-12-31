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

func TestRole(t *testing.T) {
	assert.True(t, Admin.Includes(Viewer))
	assert.True(t, Operator.Includes(Operator))
	assert.False(t, Viewer.Includes(Operator))
	assert.False(t, Role("").Includes(Viewer))
	assert.False(t, Role("root").Includes(Viewer))
	assert.Equal(t, Viewer, Admin.Weaker(Viewer))
	assert.Equal(t, Viewer, Viewer.Weaker(Admin))
	_, err := ParseRole("Admin")
	require.ErrorContains(t, err, `unknown role "Admin"`)
}

func TestStore(t *testing.T) {
	db := databasetest.New(t)
	s := NewStore(db)
	exists, err := s.Any(t.Context())
	require.NoError(t, err)
	assert.False(t, exists)

	token, created, err := s.Create(t.Context(), Key{Name: "ci", Role: Viewer, Clusters: []string{"a", "b"}, CreatedBy: creator}, time.Hour)
	require.NoError(t, err)
	assert.True(t, Issued(token))
	assert.WithinDuration(t, time.Now().Add(time.Hour), created.ExpiresAt, time.Minute)
	other, _, err := s.Create(t.Context(), Key{Name: "ci", Role: Admin, Clusters: []string{}, CreatedBy: creator}, MaxLifetime)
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

func TestStore_LastUse(t *testing.T) {
	db := databasetest.New(t)
	s := NewStore(db)
	token, _, err := s.Create(t.Context(), Key{Name: "ci", Role: Viewer, CreatedBy: creator}, time.Hour)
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
	token, _, err := NewStore(db).Create(t.Context(), Key{Name: "ci", Role: Viewer, CreatedBy: creator}, time.Hour)
	require.NoError(t, err)
	var row string
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&row) }, "SELECT api_keys::text FROM api_keys"))
	secret := token[len(prefix)+idLength+1:]
	assert.NotContains(t, row, secret)
	assert.NotContains(t, row, fmt.Sprintf("%x", secret))
}

func TestStore_CreateRefuses(t *testing.T) {
	s := NewStore(nil)
	valid := Key{Name: "ci", Role: Viewer, CreatedBy: creator}
	for name, test := range map[string]struct {
		change   func(*Key)
		lifetime time.Duration
		want     string
	}{
		"no name":       {func(k *Key) { k.Name = " " }, time.Hour, "needs a name"},
		"control":       {func(k *Key) { k.Name = "a\nb" }, time.Hour, "needs a name"},
		"long name":     {func(k *Key) { k.Name = strings.Repeat("a", 101) }, time.Hour, "needs a name"},
		"no role":       {func(k *Key) { k.Role = "" }, time.Hour, "unknown role"},
		"empty cluster": {func(k *Key) { k.Clusters = []string{"a", ""} }, time.Hour, "cluster is empty"},
		"nobody":        {func(k *Key) { k.CreatedBy = actor.Actor{} }, time.Hour, "nobody creates"},
		"no expiry":     {func(*Key) {}, 0, "must expire"},
		"too long":      {func(*Key) {}, MaxLifetime + time.Second, "must expire"},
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
	token, key, err := s.Create(t.Context(), Key{Name: "ci", Role: Viewer, CreatedBy: creator}, time.Hour)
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
