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
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/token"
)

// Find is Check for somebody who looks after a key instead of using it, so it doesn't
// count as a use. An expired or revoked key is returned together with the error.
func (s *Store) Find(ctx context.Context, secret string) (Key, error) {
	id, ok := token.ID(prefix, secret)
	if !ok {
		return Key{}, ErrUnknown
	}
	key, hash, err := s.byID(ctx, id)
	// Only who has the whole key learns whether it has expired.
	if hash != nil && !token.Matches(secret, hash) {
		return Key{}, ErrUnknown
	}
	return key, err
}

// Get returns the key with this id, together with ErrExpired or ErrRevoked if it can't
// be used any more.
func (s *Store) Get(ctx context.Context, id string) (Key, error) {
	key, _, err := s.byID(ctx, id)
	return key, err
}

func (s *Store) byID(ctx context.Context, id string) (key Key, hash []byte, err error) {
	found, expired := false, false
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		found = true
		return rows.Scan(append(key.fields(), &hash, &expired)...)
	}, "SELECT "+keyColumns+", secret_hash, expires_at <= now() FROM api_keys WHERE id = $1", id)
	switch {
	case err != nil:
		return Key{}, nil, err
	case !found:
		return Key{}, nil, ErrUnknown
	case key.RevokedAt != nil:
		return key, hash, ErrRevoked
	case expired:
		return key, hash, ErrExpired
	}
	return key, hash, nil
}
