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

package alertlogs

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/visible"
)

const (
	jobKind = "alert-logs"
	// readTime is how long all logs of an alert can take, and jobTime has room for saving.
	readTime = 90 * time.Second
	jobTime  = readTime + 30*time.Second

	poll = 5 * time.Second
	// deleteAtOnce is how many rows a statement deletes, so that none takes long.
	deleteAtOnce = 1000
)

// Run reads the logs of the alerts in the clusters whose agents are connected to this
// server, and in those without an agent that can read logs if there is a service for logs,
// until ctx ends. Without a key to store them, it does nothing.
func (s *Store) Run(ctx context.Context) {
	if s.Sealer == nil || s.Agents == nil && len(s.sources()) == 0 {
		return
	}
	jobs.NewRunner(s.DB, s.Log).RunPool(ctx, jobs.Pool{
		Kind:    jobs.Kind{Name: jobKind, Every: time.Minute, Timeout: jobTime, Run: s.job},
		Workers: 4, PerCluster: 1, Clusters: s.due, Poll: poll,
	})
}

// due adds the jobs that are missing, and returns the clusters whose logs this server can read.
func (s *Store) due(ctx context.Context) ([]int64, error) {
	names := []string{}
	if s.Agents != nil {
		names = append(names, s.Agents.Connected(agentlink.CapabilityPodLogs)...)
	}
	outside := len(s.sources()) > 0
	if len(names) == 0 && !outside {
		return nil, nil
	}
	var ids []int64
	err := s.DB.Query(ctx, func(rows pgx.Rows) error {
		var id int64
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, `SELECT c.id FROM clusters c LEFT JOIN agents g ON g.cluster_id = c.id WHERE g.cluster_id IS NOT NULL AND c.name = ANY($1)
		OR $2 AND (g.cluster_id IS NULL OR $3 OR g.last_seen_at IS NULL OR NOT coalesce($4 = ANY(g.capabilities), false) OR `+lostSQL+`)`,
		names, outside, s.Agents == nil, agentlink.CapabilityPodLogs)
	if err != nil {
		return nil, err
	}
	// An alert that fires again after it ended has another generation, and new logs. One that
	// went to another cluster while its job was added needs it there.
	_, err = s.DB.Exec(ctx, `INSERT INTO jobs (kind, key, cluster_id, version)
		SELECT $1, a.id, a.cluster_id, a.generation::text FROM alerts a
		WHERE a.ended_at IS NULL AND a.name <> '' AND a.cluster_id = ANY($2) AND `+startedSQL+` > now() - $3::interval
			AND NOT EXISTS (SELECT FROM alert_logs l WHERE l.alert_id = a.id AND l.pod = '' AND l.generation = a.generation)
			AND NOT EXISTS (SELECT FROM jobs j WHERE j.kind = $1 AND j.key = a.id AND j.version = a.generation::text AND j.cluster_id = a.cluster_id)
		ORDER BY a.id COLLATE "C"
		ON CONFLICT (kind, key) DO UPDATE SET version = excluded.version, cluster_id = excluded.cluster_id, run_at = now(), failures = 0
			WHERE (jobs.version, jobs.cluster_id) <> (excluded.version, excluded.cluster_id)`, jobKind, ids, latest)
	return ids, err
}

// job reads the logs of an alert. What was read is kept when only some could be, and the
// others are tried again. A job for a cluster that the alert has left is removed, so that
// due adds one where its agent is connected.
//
// The alert can fire again between the lease and here. This job is then done as well: what
// it read is of the new time, or due adds another one.
func (s *Store) job(ctx context.Context, lease *jobs.Lease) error {
	a, err := s.Find(ctx, visible.Everything(), lease.Key)
	if errors.Is(err, ErrNotFound) || err == nil && (!a.firing || a.Name == "" || a.clusterID != lease.Cluster || s.now().Sub(a.started) > latest) {
		return lease.InTx(ctx, func(tx pgx.Tx) error { return lease.Remove(ctx, tx) })
	}
	if err != nil {
		return err
	}
	var there []Item
	var last outside
	if stored, err := s.stored(ctx, a); err != nil {
		return err
	} else if stored != nil {
		there = slices.DeleteFunc(stored.Items, func(i Item) bool { return len(i.Lines) == 0 })
		last = stored.outside
	}
	reading, cancel := context.WithTimeout(ctx, readTime)
	defer cancel()
	r, err := s.read(reading, a, there, last, true)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err() // The server stops, and another one can go on.
	}
	next := r.again(s.now().Sub(a.started))
	err = lease.InTx(ctx, func(tx pgx.Tx) error {
		if err := s.save(ctx, tx, a, r); err != nil || next > 0 {
			return err
		}
		return lease.Remove(ctx, tx)
	})
	if err != nil {
		return err
	}
	lease.RunAgainIn(max(next, poll))
	s.Log.Info("Read the logs of an alert", "alert", a.ID, "cluster", a.Cluster, "containers", len(r.items), "missing", len(r.problems),
		"status", r.outcome().Status, "again", next)
	return nil
}

// Forget removes the logs of alerts that are about other workloads from now on, which change
// says in the same batch. They are for those who may see the ones before. The logs of the
// new ones are read next.
//
// The jobs go before the change, because one that saves locks its job and then the alert.
// In another order, each could wait for the other. They go in the order in which due adds
// them. The logs go after the change: save holds the alert until what it stored can be seen,
// and is deleted too.
func Forget(changes *pgx.Batch, ids []string, change func()) {
	ids = slices.Sorted(slices.Values(ids))
	for _, id := range ids {
		changes.Queue("DELETE FROM jobs WHERE kind = $1 AND key = $2", jobKind, id)
	}
	change()
	for _, id := range ids {
		changes.Queue("DELETE FROM alert_logs WHERE alert_id = $1", id)
	}
}

// save stores what was read, unless the alert was deleted, fired again or is about another
// workload since.
func (s *Store) save(ctx context.Context, tx pgx.Tx, a Alert, r *result) error {
	one := 0
	err := tx.QueryRow(ctx, `SELECT 1 FROM alerts WHERE id = $1 AND generation = $2
		AND (coalesce(cluster_id, 0), namespace, api_group, kind, name) = ($3, $4, $5, $6, $7) FOR SHARE`, a.storedArgs()...).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM alert_logs WHERE alert_id = $1", a.ID); err != nil {
		return err
	}
	lines, redacted, now := 0, 0, s.now()
	insert := func(i Item, count int, v any) error {
		sealed, err := s.seal(a, i.name(), v)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO alert_logs (alert_id, pod, container, previous, generation, source, sealed, line_count, truncated, redacted, read_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			a.ID, i.Pod, i.Container, i.Previous, a.generation, i.Source, sealed, count, i.Truncated, i.Redacted, i.ReadAt, i.ReadAt.Add(Kept))
		return err
	}
	for _, i := range r.items {
		if err := insert(i, len(i.Lines), i.Lines); err != nil {
			return err
		}
		lines, redacted = lines+len(i.Lines), redacted+i.Redacted
	}
	return insert(Item{Source: sourceAgent, Redacted: redacted, ReadAt: now}, lines, r.outcome())
}

// Cleanup returns the job that deletes logs that are too old, and jobs without an alert. It
// leaves out what others work with, because both could wait for each other.
func Cleanup() jobs.Kind {
	return jobs.Kind{Name: "alert-logs-cleanup", Every: 10 * time.Minute, Timeout: 5 * time.Minute, Run: func(ctx context.Context, lease *jobs.Lease) error {
		for deleted := int64(deleteAtOnce); deleted == deleteAtOnce; {
			err := lease.InTx(ctx, func(tx pgx.Tx) error {
				tag, err := tx.Exec(ctx, `DELETE FROM alert_logs WHERE ctid = ANY(ARRAY(
					SELECT ctid FROM alert_logs WHERE expires_at <= now() ORDER BY expires_at LIMIT $1 FOR UPDATE SKIP LOCKED))`, deleteAtOnce)
				deleted = tag.RowsAffected()
				return err
			})
			if err != nil {
				return err
			}
		}
		return lease.InTx(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM jobs WHERE id = ANY(ARRAY(
				SELECT id FROM jobs j WHERE kind = $1 AND (leased_until IS NULL OR leased_until <= now())
					AND NOT EXISTS (SELECT FROM alerts a WHERE a.id = j.key AND a.ended_at IS NULL) FOR UPDATE SKIP LOCKED))`, jobKind)
			return err
		})
	}}
}
