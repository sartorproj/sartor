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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database/databasetest"
)

func TestStore_Find(t *testing.T) {
	db := databasetest.New(t)
	s := NewStore(db)
	value, created, err := s.Create(t.Context(), Key{Name: "ui", Role: "viewer", CreatedBy: creator}, time.Hour)
	require.NoError(t, err)

	found, err := s.Find(t.Context(), value)
	require.NoError(t, err)
	assert.Equal(t, created, found)
	found, err = s.Get(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, created, found, "it still wasn't used")

	other := value[:len(value)-1] + map[bool]string{true: "b", false: "a"}[value[len(value)-1] == 'a']
	for _, unknown := range []string{"", "something", other} {
		_, err = s.Find(t.Context(), unknown)
		require.ErrorIs(t, err, ErrUnknown)
	}
	_, err = s.Get(t.Context(), "nothing")
	require.ErrorIs(t, err, ErrUnknown)

	_, err = db.Exec(t.Context(), "UPDATE api_keys SET expires_at = now()")
	require.NoError(t, err)
	found, err = s.Find(t.Context(), value)
	require.ErrorIs(t, err, ErrExpired)
	assert.Equal(t, created.ID, found.ID)
	_, err = s.Find(t.Context(), other)
	require.ErrorIs(t, err, ErrUnknown, "only who has the whole key learns more")
	require.NoError(t, s.Revoke(t.Context(), created.ID, creator))
	_, err = s.Get(t.Context(), created.ID)
	require.ErrorIs(t, err, ErrRevoked)
}
