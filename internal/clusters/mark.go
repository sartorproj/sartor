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
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/signin"
)

const restoredMessage = "The database doesn't know what it gave the agent last. It was restored from a backup, or the cluster was removed and " +
	"added again. Before the next write to Git for a workload, Sartor compares what it knows with the pull requests there."

// keepMarks is longer than an agent can be away without a new certificate.
const keepMarks = 400 * 24 * time.Hour

// NewMark returns the next mark for an agent. held is the one it has, or empty. If
// the database doesn't know that one, everything has to be compared with Git again.
func (s *Store) NewMark(ctx context.Context, session Session, held string) (mark string, err error) {
	err = s.inSession(ctx, session, func(tx pgx.Tx) error {
		if err := checkMark(ctx, tx, session.cluster, held); err != nil {
			return err
		}
		mark = rand.Text()
		if _, err := tx.Exec(ctx, "DELETE FROM agent_marks WHERE cluster_id = $1 AND mark <> $2 AND created_at < now() - $3::interval",
			session.cluster, held, keepMarks); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO agent_marks (cluster_id, mark) VALUES ($1, $2)", session.cluster, mark)
		return err
	})
	return mark, err
}

// checkMark records a problem if the database doesn't know the mark of an agent, and
// that nothing for its cluster was compared with Git. The mark is known from then on.
func checkMark(ctx context.Context, tx pgx.Tx, cluster int64, held string) error {
	if held == "" {
		return nil
	}
	// One without any is of a cluster that was added again.
	var others bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM agent_marks WHERE cluster_id = $1)", cluster).Scan(&others); err != nil {
		return err
	}
	added, err := tx.Exec(ctx, "INSERT INTO agent_marks (cluster_id, mark) VALUES ($1, $2) ON CONFLICT DO NOTHING", cluster, held)
	if err != nil || added.RowsAffected() == 0 {
		return err
	}
	if others {
		if err := signin.EndRestored(ctx, tx); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE tailoring_status s SET git_checked_at = NULL WHERE git_checked_at IS NOT NULL AND (cluster_id = $1 OR EXISTS (
		SELECT FROM cluster_objects o JOIN clusters c ON c.name = o.content->'spec'->'target'->>'cluster'
		WHERE o.cluster_id = s.cluster_id AND o.api_group = 'autoscaling.sartorproj.io' AND o.kind = 'Tailoring'
			AND o.namespace = s.namespace AND o.name = s.name AND c.id = $1))`, cluster)
	if err != nil {
		return err
	}
	return setState(ctx, tx, cluster, ProblemDatabaseRestored, restoredMessage)
}
