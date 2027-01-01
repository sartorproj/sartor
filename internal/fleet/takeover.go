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

package fleet

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
)

// takeOver makes what a controller has left in the status of a Tailoring part of
// the result in the database, unless that was done already.
func (s *Store) takeOver(ctx context.Context, key types.NamespacedName) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var cluster, uid, mark string
		var content, left, saved []byte
		var revision *int64
		err := tx.QueryRow(ctx, `SELECT o.content, (SELECT name FROM clusters WHERE id = o.cluster_id), o.content->'metadata'->>'uid', l.content->>'mark', l.content->'status', s.status, s.revision
			FROM cluster_objects o
			JOIN cluster_objects l ON l.cluster_id = o.cluster_id AND l.api_group = o.api_group AND l.kind = $5
				AND l.namespace = o.namespace AND l.name = o.name
				AND l.content->'metadata'->>'uid' = o.content->'metadata'->>'uid'
			LEFT JOIN tailoring_status s ON s.cluster_id = o.cluster_id AND s.namespace = o.namespace AND s.name = o.name
				AND s.uid = o.content->'metadata'->>'uid'
			WHERE o.cluster_id = $1 AND o.api_group = $2 AND o.kind = 'Tailoring' AND o.namespace = $3 AND o.name = $4
				AND s.imported IS DISTINCT FROM l.content->>'mark'`,
			s.cluster, tailoringResource.Group, key.Namespace, key.Name, agentlink.KindTailoringStatus).Scan(&content, &cluster, &uid, &mark, &left, &saved, &revision)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var status autoscalingv1alpha1.TailoringStatus
		if err := json.Unmarshal(left, &status); err != nil {
			return fmt.Errorf("what the controller left in the status of the Tailoring %s can't be read: %w", key, err)
		}
		if there, err := lockResult(ctx, tx, place{s.cluster, key}, uid, ptr.Deref(revision, 0)); err != nil || !there {
			return cmp.Or(err, errResultChanged)
		}
		if saved != nil {
			var own autoscalingv1alpha1.TailoringStatus
			if err := json.Unmarshal(saved, &own); err != nil {
				return fmt.Errorf("the result for the Tailoring %s can't be read: %w", key, err)
			}
			status = merge(own, status)
		}
		t := &autoscalingv1alpha1.Tailoring{}
		if err := json.Unmarshal(content, t); err != nil {
			return fmt.Errorf("the Tailoring %s can't be read: %w", key, err)
		}
		t.Status = status
		if err := history.Recognize(ctx, tx, t, cluster); err != nil {
			return err
		}
		merged, err := json.Marshal(t.Status)
		if err != nil {
			return err
		}
		// Only the holder of the lease gets here, but others can save the state of a
		// pull request. Then the next attempt merges with that.
		tag, err := tx.Exec(ctx, `INSERT INTO tailoring_status AS old (cluster_id, namespace, name, uid, status, imported, pull_request)
			VALUES ($1, $2, $3, $4, $5, $6, $8)
			ON CONFLICT (cluster_id, namespace, name) DO UPDATE SET uid = excluded.uid, status = excluded.status, imported = excluded.imported,
				pull_request = excluded.pull_request, git_checked_at = NULL, updated_at = now(), revision = old.revision + 1, send_after = now(), send_failures = 0
			WHERE old.uid <> excluded.uid OR old.revision = $7`, s.cluster, key.Namespace, key.Name, uid, string(merged), mark, revision, tracked(t))
		if err == nil && tag.RowsAffected() == 0 {
			return errors.New("the result was changed while that of the controller was taken over")
		}
		if err != nil || s.recordLeft == nil {
			return err
		}
		return s.recordLeft(ctx, tx, t)
	})
}

// merge joins the result of the server with what a controller has left that was in
// charge before or in between. What describes the workload is that of the later
// analysis, and the pull request the later one.
func merge(server, controller autoscalingv1alpha1.TailoringStatus) autoscalingv1alpha1.TailoringStatus {
	last, other := server, controller
	if analyzedAt(&server).Before(analyzedAt(&controller)) {
		last, other = controller, server
	}
	out := last
	if engine.SameTarget(last.ObservedTarget, other.ObservedTarget) {
		out.RecommendationHistory = history.MergePoints(other.RecommendationHistory, last.RecommendationHistory)
	}
	out.Changes = slices.Clone(last.Changes)
	for _, c := range other.Changes {
		at := slices.IndexFunc(out.Changes, func(l autoscalingv1alpha1.ChangeRecord) bool {
			if l.Applied != nil || c.Applied != nil {
				return l.ID == c.ID
			}
			return l.PRNumber == c.PRNumber && l.PRUrl == c.PRUrl
		})
		if at < 0 {
			out.Changes = append(out.Changes, c)
			continue
		}
		same := &out.Changes[at]
		id, createdAt := cmp.Or(same.ID, c.ID), same.CreatedAt
		if c.CreatedAt.Before(&createdAt) {
			createdAt = c.CreatedAt
		}
		if c.State == provider.StateMerged && same.State != provider.StateMerged {
			*same = c
		}
		// A controller that finds the pull request of a server doesn't know these.
		same.ID, same.CreatedAt = id, createdAt
	}
	slices.SortStableFunc(out.Changes, func(a, b autoscalingv1alpha1.ChangeRecord) int { return b.CreatedAt.Compare(a.CreatedAt.Time) })
	out.Changes = out.Changes[:min(len(out.Changes), autoscalingv1alpha1.MaxChangeRecords)]
	// Nothing follows on a merge, so whoever knows of it is right.
	noticed := last.PRNumber == other.PRNumber && last.PRUrl == other.PRUrl &&
		other.PRState == autoscalingv1alpha1.PRStateMerged && last.PRState != autoscalingv1alpha1.PRStateMerged
	if noticed || writtenAt(&last).Before(writtenAt(&other)) {
		out.PRState, out.PRUrl, out.PRNumber, out.PRMessage = other.PRState, other.PRUrl, other.PRNumber, other.PRMessage
		out.CommitSHA, out.BranchName, out.Ignored = other.CommitSHA, other.BranchName, other.Ignored
		out.MergedAt, out.LastPRUpdateTime = other.MergedAt, other.LastPRUpdateTime
		out.ArgoCDSyncTriggered, out.ArgoCDSyncTime = other.ArgoCDSyncTriggered, other.ArgoCDSyncTime
	}
	return out
}

func analyzedAt(s *autoscalingv1alpha1.TailoringStatus) (at time.Time) {
	if s.LastAnalysis != nil {
		at = s.LastAnalysis.Timestamp.Time
	}
	return at
}

// writtenAt is when a pull request was last opened or updated, or zero.
func writtenAt(s *autoscalingv1alpha1.TailoringStatus) (at time.Time) {
	if s.LastPRUpdateTime != nil {
		at = s.LastPRUpdateTime.Time
	}
	if len(s.Changes) > 0 && at.Before(s.Changes[0].CreatedAt.Time) {
		at = s.Changes[0].CreatedAt.Time
	}
	return at
}
