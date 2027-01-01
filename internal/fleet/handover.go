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
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/store"
)

// handOverTimeout is for one result, which only needs the database.
const handOverTimeout = 30 * time.Second

// heir is a Tailoring for the workload of one in the same namespace that is deleted, or
// what the server uses without one.
type heir struct {
	place
	from former
	// of is the workload of the former one.
	of policies.Workload
}

// handOver gives the results of deleted Tailorings to others for the same workloads.
// Their next analysis would do that too, but until then nobody follows the pull request.
// It looks at what is there, so it doesn't matter how the server learns of a deletion.
//
// What the server uses without a Tailoring is among them. Its next analysis can be hours
// away when a Tailoring took its result and was deleted before selectWorkloads saw it.
//
// Tailorings in other clusters wait for their analysis: those of a whole cluster can be
// missing for a while.
func (f *Fleet) handOver(ctx context.Context) error {
	heirs, err := f.heirs(ctx)
	if err != nil || len(heirs) == 0 {
		return err
	}
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return err
	}
	var failed error
	for _, h := range heirs {
		i := slices.IndexFunc(places, func(p clusters.Place) bool { return p.ID == h.cluster })
		if i < 0 || !places[i].Complete || places[i].Controller {
			continue
		}
		if err := f.handOverTo(ctx, &places[i], h); err != nil {
			failed = errors.Join(failed, fmt.Errorf("the Tailoring %s in the cluster %s can't take over from %s: %w", h.NamespacedName, places[i].Name, h.from.NamespacedName, err))
		}
	}
	return failed
}

// heirs returns those that can be for the same workload.
func (f *Fleet) heirs(ctx context.Context) (list []heir, err error) {
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var h heir
		err := rows.Scan(&h.cluster, &h.Namespace, &h.Name, &h.from.Name, &h.from.clusterName, &h.from.uid,
			&h.of.Cluster, &h.of.Group, &h.of.Kind, &h.of.Namespace, &h.of.Name, &h.of.Component)
		h.from.cluster, h.from.Namespace = h.cluster, h.Namespace
		list = append(list, h)
		return err
	}, `WITH orphans AS MATERIALIZED (`+orphans+` AND NOT starts_with(s.uid, $1))
		SELECT o.cluster_id, o.namespace, o.name, s.name, c.name, s.uid,
			COALESCE(NULLIF(i.cluster, ''), c.name), COALESCE(i."group", ''), i.kind, i.namespace, i.name, COALESCE(i.component, '')
		FROM orphans s JOIN clusters c ON c.id = s.cluster_id
			CROSS JOIN json_to_record(s.status->'observedTarget') i ("group" text, kind text, namespace text, name text, component text, cluster text)
			JOIN tailorings o ON o.cluster_id = s.cluster_id AND o.namespace = s.namespace
				AND o.content->'spec'->'target'->>'name' = i.name
		WHERE i.kind <> '' AND i.namespace <> ''
		ORDER BY s.updated_at DESC, o.name`, store.PolicyUID)
	return list, err
}

func (f *Fleet) handOverTo(ctx context.Context, home *clusters.Place, h heir) error {
	results := NewStore(f.DB, home.ID, nil, f.Own)
	read := func(ctx context.Context) (*autoscalingv1alpha1.Tailoring, error) {
		t, err := results.Tailoring(ctx, h.NamespacedName)
		if err != nil || workloadOf(t, home.Name) != h.of || !inherits(t) {
			return nil, client.IgnoreNotFound(err)
		}
		other, err := f.supersededBy(ctx, home.Name, t)
		if err != nil || other != "" {
			return nil, err
		}
		return t, nil
	}
	if t, err := read(ctx); err != nil || t == nil {
		return err
	}
	key, moved := keyOf(home.ID, h.NamespacedName), false
	err := jobs.Now(ctx, f.DB, analysisKind, key, handOverTimeout, func(ctx context.Context, lease *jobs.Lease) error {
		t, err := read(ctx)
		if err != nil || t == nil {
			return err
		}
		return lease.InTx(ctx, func(tx pgx.Tx) error {
			if moved, err = f.move(ctx, tx, home, &h.from, t, h.of); err != nil || !moved {
				return err
			}
			// Its own last analysis can be from when the other one counted. Once the result
			// is moved, no later round would do this.
			_, err = tx.Exec(ctx, "UPDATE jobs SET run_at = '-infinity' WHERE kind = $1 AND key = $2", analysisKind, key)
			return err
		})
	})
	if errors.Is(err, jobs.ErrBusy) || errors.Is(err, jobs.ErrMissing) {
		return nil // The next round comes soon.
	}
	if err != nil || !moved {
		return err
	}
	f.Log.Info("A Tailoring took over from one for the same workload that was deleted", "cluster", home.Name, "namespace", h.Namespace, "name", h.Name, "from", h.from.Name)
	return nil
}

// inherits tells whether t can go on with what another Tailoring has left. One that has
// a pull request of its own, for example for its former workload, keeps that.
func inherits(t *autoscalingv1alpha1.Tailoring) bool {
	return t.Status.LastAnalysis == nil || t.Status.PRNumber == 0 || superseded(t)
}

// superseded tells whether another Tailoring opened the pull requests at the last analysis.
func superseded(t *autoscalingv1alpha1.Tailoring) bool {
	return meta.IsStatusConditionTrue(t.Status.Conditions, engine.ConditionTypeSuperseded)
}
