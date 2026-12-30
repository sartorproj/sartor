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

package clusters

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/token"
)

// SetupResult is what Setup did, or why it did nothing.
type SetupResult string

// The results of Setup.
const (
	// SetupNewToken: the agent got a new token.
	SetupNewToken SetupResult = "newToken"
	// SetupHasToken: the agent has a token already that it can use.
	SetupHasToken SetupResult = "hasToken"
	// SetupRegistered: the cluster is registered, also if that was revoked.
	SetupRegistered SetupResult = "registered"
	// SetupRevoked: its tokens were revoked before an agent used one.
	SetupRevoked SetupResult = "revoked"
)

// TokenSecret is where the agent of a cluster gets its bootstrap token from.
type TokenSecret interface {
	// Token returns the token that is there, or "".
	Token(ctx context.Context) (string, error)
	// Store writes the token and what else the agent needs to register.
	Store(ctx context.Context, bootstrap string) error
}

// Setup prepares a cluster for its first registration. It can be repeated, and
// never gives another token to a cluster that was registered or revoked.
func (s *Store) Setup(
	ctx context.Context, name string, by actor.Actor, lifetime time.Duration, secret TokenSecret,
) (result SetupResult, err error) {
	if err := errors.Join(checkName(name), checkLifetime(lifetime)); err != nil {
		return "", err
	}
	// The Secret is written before the commit, so that no token is left that nobody
	// has. If the commit fails, the token in the Secret is unknown, and the next run
	// replaces it. The lock on the cluster makes a second run wait.
	var secretErr error // must not look like one of the database
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := create(ctx, tx, name, by); err != nil {
			return err
		}
		cluster, err := lockCluster(ctx, tx, name)
		if err != nil {
			return err
		}
		var registered, revoked bool
		err = tx.QueryRow(ctx, `SELECT registered_at IS NOT NULL,
				EXISTS (SELECT FROM agent_tokens t WHERE t.cluster_id = a.cluster_id AND t.revoked_at IS NOT NULL)
			FROM agents a WHERE cluster_id = $1`, cluster).Scan(&registered, &revoked)
		switch {
		case err != nil:
			return err
		case registered:
			result = SetupRegistered
			return nil
		case revoked:
			result = SetupRevoked
			return nil
		}
		value, err := secret.Token(ctx)
		if err != nil {
			secretErr = err
			return err
		}
		usable, err := usableToken(ctx, tx, cluster, value)
		if err != nil {
			return err
		}
		result = SetupHasToken
		if !usable {
			result = SetupNewToken
			if value, _, err = createToken(ctx, tx, cluster, name, by, false, lifetime); err != nil {
				return err
			}
		}
		secretErr = secret.Store(ctx, value)
		return secretErr
	})
	switch {
	case secretErr != nil:
		return "", secretErr
	case err != nil:
		return "", err
	}
	return result, nil
}

func usableToken(ctx context.Context, tx pgx.Tx, cluster int64, value string) (bool, error) {
	id, ok := agentlink.TokenID(value)
	if !ok {
		return false, nil
	}
	var hash []byte
	err := tx.QueryRow(ctx, `SELECT secret_hash FROM agent_tokens
		WHERE id = $1 AND cluster_id = $2 AND used_at IS NULL AND revoked_at IS NULL AND expires_at > now()`, id, cluster).Scan(&hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && token.Matches(value, hash), err
}
