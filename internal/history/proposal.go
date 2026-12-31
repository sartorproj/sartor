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
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/actor"
)

// Wait says what a proposed change waits for.
type Wait struct {
	Code    string     `json:"code"`
	Message string     `json:"message"`
	Until   *time.Time `json:"until,omitempty"`
}

// What a change can wait for.
const (
	WaitRateLimit   = "gitRateLimit"
	WaitUnavailable = "gitUnavailable"
	WaitRefused     = "gitRefused"
	WaitCluster     = "clusterUnavailable"
)

// JobRef names the job a proposal belongs to.
type JobRef struct{ Kind, Key string }

// Propose saves c, a change without a pull request, before Git is asked for
// anything. There is one for each job. It returns when the write began that left one
// for the same branch behind, or the zero time.
func Propose(ctx context.Context, tx pgx.Tx, job JobRef, c Change, repository, branch string) (unfinished time.Time, err error) {
	workload, err := workloadID(ctx, tx, c.Workload)
	if err != nil {
		return time.Time{}, err
	}
	record, err := json.Marshal(c.Record)
	if err != nil {
		return time.Time{}, err
	}
	by, err := json.Marshal(cmp.Or(c.RequestedBy, new(actor.From(ctx))))
	if err != nil {
		return time.Time{}, err
	}
	err = tx.QueryRow(ctx, `SELECT p.created_at FROM change_proposals p JOIN jobs j ON j.id = p.job_id
		WHERE j.kind = $1 AND j.key = $2 AND p.repository = $3 AND p.branch = $4`, job.Kind, job.Key, repository, branch).Scan(&unfinished)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO change_proposals AS old (job_id, id, workload_id, tailoring_cluster, tailoring_namespace, tailoring_name,
			repository, branch, record, requested_by)
		SELECT id, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, $11::jsonb FROM jobs WHERE kind = $1 AND key = $2
		ON CONFLICT (job_id) DO UPDATE SET record = excluded.record, requested_by = excluded.requested_by, waiting_for = NULL,
			workload_id = excluded.workload_id, repository = excluded.repository, branch = excluded.branch,
			created_at = CASE WHEN (old.repository, old.branch) = (excluded.repository, excluded.branch) THEN old.created_at ELSE now() END`,
		job.Kind, job.Key, "chg_"+strings.ToLower(rand.Text()), workload, c.TailoringCluster, c.Tailoring.Namespace, c.Tailoring.Name,
		repository, branch, string(record), string(by))
	if err == nil && tag.RowsAffected() == 0 {
		err = fmt.Errorf("the Tailoring %s isn't analyzed here any more", c.Tailoring)
	}
	return unfinished, err
}

// Settle ends the proposal of the job, or says what it waits for.
func Settle(ctx context.Context, tx pgx.Tx, job JobRef, wait *Wait) error {
	const which = " WHERE job_id = (SELECT id FROM jobs WHERE kind = $1 AND key = $2)"
	if wait == nil {
		_, err := tx.Exec(ctx, "DELETE FROM change_proposals"+which, job.Kind, job.Key)
		return err
	}
	encoded, err := json.Marshal(wait)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE change_proposals SET waiting_for = $3::jsonb"+which, job.Kind, job.Key, string(encoded))
	return err
}

// proposals returns the changes without a pull request that q selects, the newest first.
func (r *Reader) proposals(ctx context.Context, q ChangeQuery) (changes []Change, err error) {
	if q.State != "" || q.Phases == nil && q.PullRequests || q.Phases != nil && !slices.Contains(q.Phases, Proposed) {
		return nil, nil
	}
	where := q.conditions()
	if q.ID != "" {
		where.add("h.id = %s", q.ID)
	}
	if q.After != nil {
		where.add(`(h.created_at < %s OR h.created_at = %s AND h.id > %s)`, q.After.CreatedAt, q.After.CreatedAt, q.After.ID)
	}
	err = r.db.Query(ctx, func(rows pgx.Rows) error {
		c := Change{Proposed: true}
		var record, by, wait []byte
		var created time.Time
		fields := append(workloadFields(&c.Workload), &c.ID, &c.TailoringCluster, &c.Tailoring.Namespace, &c.Tailoring.Name, &created, &record, &by, &wait)
		if err := rows.Scan(fields...); err != nil {
			return err
		}
		if err := errors.Join(json.Unmarshal(record, &c.Record), json.Unmarshal(by, &c.RequestedBy)); err != nil {
			return err
		}
		if wait != nil {
			if err := json.Unmarshal(wait, &c.WaitingFor); err != nil {
				return err
			}
		}
		c.Record.CreatedAt.Time = created
		changes = append(changes, c)
		return nil
	}, "SELECT "+workloadColumns+`, h.id, h.tailoring_cluster, h.tailoring_namespace, h.tailoring_name, h.created_at, h.record, h.requested_by, h.waiting_for
		FROM change_proposals h JOIN workloads w ON w.id = h.workload_id JOIN clusters c ON c.id = w.cluster_id
		WHERE `+where.String()+fmt.Sprintf(` ORDER BY h.created_at DESC, h.id LIMIT %d`, q.Limit), where.args...)
	return changes, err
}

// RequestedBy returns who asked for these changes, by their ids, as far as that is known.
func (r *Reader) RequestedBy(ctx context.Context, ids []string) (map[string]actor.Actor, error) {
	by := map[string]actor.Actor{}
	err := r.db.Query(ctx, func(rows pgx.Rows) error {
		var id string
		var encoded []byte
		if err := rows.Scan(&id, &encoded); err != nil {
			return err
		}
		var a actor.Actor
		err := json.Unmarshal(encoded, &a)
		by[id] = a
		return err
	}, "SELECT id, requested_by FROM changes WHERE id = ANY($1) AND requested_by IS NOT NULL", ids)
	return by, err
}
