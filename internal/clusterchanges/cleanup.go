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

package clusterchanges

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/jobs"
)

const (
	// maxKept is how many changes of a cluster are kept.
	maxKept = 200_000
	// deleteAtOnce is how many a statement deletes, so that none takes long.
	deleteAtOnce = 5000
)

// Job deletes what is too old, or too much.
func Job() jobs.Kind { return JobFor(maxKept, deleteAtOnce) }

// JobFor is Job with other limits, for tests.
func JobFor(kept, atOnce int) jobs.Kind {
	return jobs.Kind{Name: "cluster-changes-cleanup", Every: 30 * time.Minute, Timeout: 10 * time.Minute, Run: func(ctx context.Context, lease *jobs.Lease) error {
		oldest := time.Now().Add(-Kept)
		for {
			n := int64(0)
			err := lease.InTx(ctx, func(tx pgx.Tx) error {
				tag, err := tx.Exec(ctx, "DELETE FROM cluster_changes WHERE id IN (SELECT id FROM cluster_changes WHERE at < $1 ORDER BY at LIMIT $2)", oldest, atOnce)
				n = tag.RowsAffected()
				return err
			})
			if err != nil {
				return err
			}
			if n < int64(atOnce) {
				break
			}
		}
		excess := map[int64]int{}
		err := lease.InTx(ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "DELETE FROM recorder_gaps WHERE to_at < $1", oldest); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, "SELECT cluster_id, count(*) FROM cluster_changes GROUP BY 1 HAVING count(*) > $1", kept)
			if err != nil {
				return err
			}
			var cluster int64
			var n int
			_, err = pgx.ForEachRow(rows, []any{&cluster, &n}, func() error {
				excess[cluster] = n - kept
				return nil
			})
			return err
		})
		if err != nil {
			return err
		}
		for cluster, n := range excess {
			for ; n > 0; n -= atOnce {
				err := lease.InTx(ctx, func(tx pgx.Tx) error { return deleteOldest(ctx, tx, cluster, min(n, atOnce)) })
				if err != nil {
					return err
				}
			}
		}
		return nil
	}}
}

// deleteOldest deletes the oldest events of Kubernetes, then other changes, and rollouts
// last. For each of them, it notes until when something is missing now.
func deleteOldest(ctx context.Context, tx pgx.Tx, cluster int64, n int) error {
	_, err := tx.Exec(ctx, `WITH gone AS (
			DELETE FROM cluster_changes WHERE id IN (
				SELECT id FROM cluster_changes WHERE cluster_id = $1
				ORDER BY CASE kind WHEN $3 THEN 0 WHEN $4 THEN 2 ELSE 1 END, at, id LIMIT $2)
			RETURNING at, kind
		), missing AS (
			SELECT ARRAY[kind] AS of, max(at) + interval '1 microsecond' AS until, count(*) AS n FROM gone GROUP BY kind
		), longer AS (
			UPDATE recorder_gaps SET to_at = greatest(to_at, until), dropped = dropped + n FROM missing
			WHERE cluster_id = $1 AND reason = $5 AND to_at IS NOT NULL AND kinds = of RETURNING kinds
		)
		INSERT INTO recorder_gaps (cluster_id, from_at, to_at, kinds, reason, dropped)
		SELECT $1, to_timestamp(0), until, of, $5, n FROM missing WHERE NOT EXISTS (SELECT FROM longer WHERE kinds = of)`,
		cluster, n, KubernetesEvent, Rollout, Expired)
	return err
}
