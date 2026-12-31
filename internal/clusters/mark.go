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
	"crypto/rand"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrRestored means that nothing may be written for a cluster until Sartor has
// compared what it knows with Git.
var ErrRestored = errors.New("the database is older than what Sartor did last for the cluster, " +
	"so nothing is written until everything was compared with Git")

const restoredMessage = "The database doesn't know what it gave the agent last. It was restored from a backup, or the cluster was removed and " +
	"added again. Nothing is written to Git for the cluster until everything was compared with it."

// keepMarks is longer than an agent can be away without a new certificate.
const keepMarks = 400 * 24 * time.Hour

// NewMark returns the next mark for an agent. held is the one it has, or empty. It
// fails with ErrRestored while the database is older than what has happened.
func (s *Store) NewMark(ctx context.Context, session Session, held string) (mark string, err error) {
	restored := false
	err = s.inSession(ctx, session, func(tx pgx.Tx) error {
		if err := checkMark(ctx, tx, session.cluster, held); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM agent_problems WHERE cluster_id = $1 AND code = $2)", session.cluster, ProblemDatabaseRestored).
			Scan(&restored)
		if err != nil || restored {
			return err
		}
		mark = rand.Text()
		if _, err := tx.Exec(ctx, "DELETE FROM agent_marks WHERE cluster_id = $1 AND mark <> $2 AND created_at < now() - $3::interval",
			session.cluster, held, keepMarks); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO agent_marks (cluster_id, mark) VALUES ($1, $2)", session.cluster, mark)
		return err
	})
	if err == nil && restored {
		err = ErrRestored
	}
	return mark, err
}

// checkMark records a problem if the database doesn't know the mark of an agent.
// The mark is known from then on, so that the problem is over when it is removed.
func checkMark(ctx context.Context, tx pgx.Tx, cluster int64, held string) error {
	if held == "" {
		return nil
	}
	added, err := tx.Exec(ctx, "INSERT INTO agent_marks (cluster_id, mark) VALUES ($1, $2) ON CONFLICT DO NOTHING", cluster, held)
	if err != nil || added.RowsAffected() == 0 {
		return err
	}
	return setState(ctx, tx, cluster, ProblemDatabaseRestored, restoredMessage)
}
