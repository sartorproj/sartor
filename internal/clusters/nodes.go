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

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/nodes"
)

// SetNodes keeps the nodes and pods of a session's cluster, and replaces the last
// ones.
func (s *Store) SetNodes(ctx context.Context, session Session, n *nodes.Snapshot) error {
	return s.inSession(ctx, session, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO node_snapshots (cluster_id, collected_at, partial, facts) VALUES ($1, $2, $3, $4)
			ON CONFLICT (cluster_id) DO UPDATE SET collected_at = excluded.collected_at, received_at = now(), partial = excluded.partial,
				facts = excluded.facts`, session.cluster, n.CollectedAt, n.Partial, n.Data)
		return err
	})
}

// Nodes returns the last nodes and pods of a cluster, or nil if there are none.
func (s *Store) Nodes(ctx context.Context, cluster string) (*nodes.Snapshot, error) {
	var out *nodes.Snapshot
	err := s.db.Query(ctx, func(rows pgx.Rows) error {
		out = &nodes.Snapshot{}
		return rows.Scan(&out.CollectedAt, &out.Partial, &out.Data)
	}, `SELECT collected_at, partial, facts FROM node_snapshots n JOIN clusters c ON c.id = n.cluster_id WHERE c.name = $1`, cluster)
	return out, err
}
