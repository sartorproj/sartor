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

package history

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	recordEvery  = 5 * time.Minute
	pruneEvery   = 24 * time.Hour
	jobTimeout   = 10 * time.Minute
	tailoringsTx = 100 // in one transaction
	// recordAllEvery is how often Tailorings that didn't change are recorded
	// too, in case the database was restored from a backup.
	recordAllEvery = time.Hour

	// Retention is how long points and pull requests are kept.
	Retention = 400 * 24 * time.Hour
)

// Recorder copies what the status of Tailorings says into the database before
// it is dropped there.
type Recorder struct {
	tailorings Lister
	ownCluster string
	log        logr.Logger

	// recorded has the resource versions that are in the database. Only the
	// job uses it, which never runs twice at once.
	recorded               map[recordedKey]string
	lastFullRun, lastPrune time.Time
}

// Lister returns all Tailorings. One that isn't store.InCluster is in the cluster
// Sartor runs in.
type Lister func(context.Context) ([]autoscalingv1alpha1.Tailoring, error)

// recordedKey has the cluster too, because one that was restored from the backup
// of another has the same UIDs.
type recordedKey struct {
	cluster string
	uid     types.UID
}

// NewRecorder returns a recorder of the Tailorings in list. ownCluster is the
// cluster Sartor runs in.
func NewRecorder(list Lister, ownCluster string, log logr.Logger) *Recorder {
	return &Recorder{tailorings: list, ownCluster: ownCluster, log: log}
}

// Job returns the job that records, and once a day removes what is too old. It
// is one job, so that a workload isn't removed while its history is saved.
func (r *Recorder) Job() jobs.Kind {
	return jobs.Kind{Name: "record-history", Every: recordEvery, Timeout: jobTimeout, Run: func(ctx context.Context, lease *jobs.Lease) error {
		if err := r.record(ctx, lease); err != nil {
			return err
		}
		if time.Since(r.lastPrune) < pruneEvery {
			return nil
		}
		if err := prune(ctx, lease, time.Now().Add(-Retention)); err != nil {
			return err
		}
		r.lastPrune = time.Now()
		return nil
	}}
}

func (r *Recorder) record(ctx context.Context, lease *jobs.Lease) error {
	items, err := r.tailorings(ctx)
	if err != nil {
		return err
	}
	if time.Since(r.lastFullRun) > recordAllEvery {
		r.recorded, r.lastFullRun = nil, time.Now()
	}
	recorded := make(map[recordedKey]string, len(items))
	changed := make([]*autoscalingv1alpha1.Tailoring, 0, len(items))
	for i := range items {
		t := &items[i]
		if version, ok := r.recorded[keyOf(t)]; ok && version == t.ResourceVersion {
			recorded[keyOf(t)] = version
			continue
		}
		changed = append(changed, t)
	}
	r.recorded = recorded
	for start := 0; start < len(changed); start += tailoringsTx {
		part := changed[start:min(start+tailoringsTx, len(changed))]
		err := lease.InTx(ctx, func(tx pgx.Tx) error {
			for _, t := range part {
				// One Tailoring that can't be saved must not stop the others.
				err := pgx.BeginFunc(ctx, tx, func(tx pgx.Tx) error {
					return RecordTailoring(ctx, tx, t, cmp.Or(store.ClusterOf(t), r.ownCluster), nil)
				})
				switch {
				case database.Refused(err):
					r.log.Error(err, "Could not record the history of a Tailoring", "namespace", t.Namespace, "name", t.Name)
				case err != nil:
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, t := range part {
			recorded[keyOf(t)] = t.ResourceVersion
		}
	}
	return nil
}

func keyOf(t *autoscalingv1alpha1.Tailoring) recordedKey {
	return recordedKey{store.ClusterOf(t), t.UID}
}

// RecordTailoring saves the history in the status of t, a Tailoring in cluster. by is
// who asked for a pull request that is new, or nil if that isn't known.
func RecordTailoring(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, cluster string, by *actor.Actor) error {
	return recordTailoring(ctx, tx, t, cluster, by, false)
}

// RecordLeft is RecordTailoring for what a controller has left some time ago.
func RecordLeft(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, cluster string) error {
	return recordTailoring(ctx, tx, t, cluster, nil, true)
}

func recordTailoring(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, cluster string, by *actor.Actor, left bool) error {
	workload, points := PointsOf(t, cluster)
	if len(points) > 0 {
		id, err := workloadID(ctx, tx, workload)
		if err != nil {
			return err
		}
		rows, err := json.Marshal(points)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO recommendation_points AS old
				(workload_id, day, analyzed_at, replicas, pod_seconds_per_day, cpu_request_milli, memory_request_mib)
			SELECT DISTINCT ON (1, 2) $1::bigint, (p."time" AT TIME ZONE 'UTC')::date, p."time",
				p.replicas, p."podSecondsPerDay", p."cpuRequestMilli", p."memoryRequestMiB"
			FROM jsonb_to_recordset($2::jsonb) AS p("time" timestamptz, replicas integer, "podSecondsPerDay" bigint,
				"cpuRequestMilli" bigint, "memoryRequestMiB" bigint)
			ORDER BY 1, 2, 3 DESC
			ON CONFLICT (workload_id, day) DO UPDATE SET analyzed_at = excluded.analyzed_at, replicas = excluded.replicas,
				pod_seconds_per_day = excluded.pod_seconds_per_day, cpu_request_milli = excluded.cpu_request_milli,
				memory_request_mib = excluded.memory_request_mib
			WHERE excluded.analyzed_at > old.analyzed_at`, id, string(rows)); err != nil {
			return err
		}
	}
	changes := ChangesOf(t, cluster)
	if err := recognize(ctx, tx, changes); err != nil {
		return err
	}
	for _, change := range changes {
		change.RequestedBy, change.left = by, left
		id, err := workloadID(ctx, tx, change.Workload)
		if err != nil {
			return err
		}
		if err := saveChange(ctx, tx, change, id); err != nil {
			return err
		}
	}
	return nil
}

// Recognize gives the changes in the status of t the ids that a server has given them. A
// controller that goes on with a pull request of a server doesn't know its id, and
// a Tailoring that was created again has lost it.
func Recognize(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, cluster string) error {
	changes := ChangesOf(t, cluster)
	err := recognize(ctx, tx, changes)
	for i := range changes {
		t.Status.Changes[i].ID = changes[i].Record.ID
	}
	return err
}

func recognize(ctx context.Context, tx pgx.Tx, changes []Change) error {
	for i := range changes {
		c := &changes[i]
		if c.Record.ID != "" || c.Record.PRUrl == "" {
			continue
		}
		w := c.Workload
		var id string
		err := tx.QueryRow(ctx, "SELECT h.id FROM changes"+joinWorkloads+`(c.name, w.namespace, w.api_group, w.kind, w.name, w.component) = ($1, $2, $3, $4, $5, $6)
			AND h.tailoring_cluster = $7 AND h.tailoring_namespace = $8 AND h.tailoring_name = $9 AND `+namedByServer+" AND h.record->>'prUrl' = $10 LIMIT 1",
			w.Cluster, w.Namespace, w.Group, w.Kind, w.Name, w.Component, c.TailoringCluster, c.Tailoring.Namespace, c.Tailoring.Name, c.Record.PRUrl).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		c.ID, c.Record.ID = id, id
	}
	return nil
}

// workloadID returns the id of the workload, which is added when it is new.
func workloadID(ctx context.Context, tx pgx.Tx, w Workload) (id int64, err error) {
	key := []any{w.Cluster, w.Namespace, w.Group, w.Kind, w.Name, w.Component}
	const find = `SELECT w.id FROM workloads w JOIN clusters c ON c.id = w.cluster_id
		WHERE (c.name, w.namespace, w.api_group, w.kind, w.name, w.component) = ($1, $2, $3, $4, $5, $6)`
	err = tx.QueryRow(ctx, find, key...).Scan(&id)
	if !errors.Is(err, pgx.ErrNoRows) {
		return id, err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO clusters (name) VALUES ($1) ON CONFLICT DO NOTHING", w.Cluster); err != nil {
		return 0, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component)
		SELECT id, $2, $3, $4, $5, $6 FROM clusters WHERE name = $1 ON CONFLICT DO NOTHING`, key...); err != nil {
		return 0, err
	}
	// Another server can have added it in the meantime.
	err = tx.QueryRow(ctx, find, key...).Scan(&id)
	return id, err
}

// prune removes what is older than before, and workloads without a history.
func prune(ctx context.Context, lease *jobs.Lease, before time.Time) error {
	return lease.InTx(ctx, func(tx pgx.Tx) error {
		for _, sql := range []string{
			"DELETE FROM recommendation_points WHERE day < ($1::timestamptz AT TIME ZONE 'UTC')::date",
			"DELETE FROM changes WHERE created_at < $1",
			"DELETE FROM withdrawn_changes WHERE created_at < $1",
			`DELETE FROM approvals a WHERE requested_at < $1 AND NOT EXISTS (SELECT FROM changes WHERE id = a.change_id)
				AND NOT EXISTS (SELECT FROM withdrawn_changes WHERE id = a.change_id) AND NOT EXISTS (SELECT FROM change_proposals WHERE id = a.change_id)`,
		} {
			if _, err := tx.Exec(ctx, sql, before); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `DELETE FROM workloads w
			WHERE NOT EXISTS (SELECT FROM recommendation_points WHERE workload_id = w.id)
			AND NOT EXISTS (SELECT FROM changes WHERE workload_id = w.id)
			AND NOT EXISTS (SELECT FROM change_proposals WHERE workload_id = w.id)
			AND NOT EXISTS (SELECT FROM withdrawn_changes WHERE workload_id = w.id)`)
		return err
	})
}
