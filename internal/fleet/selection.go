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
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	selectionKind = "select-workloads"

	// selectEvery is how long a new policy or workload can wait until it is noticed.
	selectEvery   = 15 * time.Second
	selectTimeout = 2 * time.Minute

	// maxWaiting is how many first analyses can be due while workloads are added. A policy for
	// everything can select thousands at once, and the Tailorings shouldn't wait for them.
	maxWaiting = 200
)

// selection is the job that finds the workloads without a Tailoring to analyze. One
// server does it for all.
func (f *Fleet) selection() jobs.Kind {
	return jobs.Kind{Name: selectionKind, Every: selectEvery, Timeout: selectTimeout, Run: func(ctx context.Context, lease *jobs.Lease) error {
		return f.selectWorkloads(ctx, lease.InTx)
	}}
}

// selected is a row of policy_tailorings.
type selected struct {
	workload      policies.Workload
	hash, content []byte
}

// selectWorkloads makes sure that policy_tailorings has the workloads that a policy
// applies to and that no Tailoring targets, and no others.
func (f *Fleet) selectWorkloads(ctx context.Context, inTx func(context.Context, func(pgx.Tx) error) error) error {
	wanted, err := f.withoutTailoring(ctx)
	if err != nil {
		return err
	}
	var gone []place
	known := map[place]bool{}
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var key place
		var hash []byte
		if err := rows.Scan(&key.cluster, &key.Namespace, &key.Name, &hash); err != nil {
			return err
		}
		if w, ok := wanted[key]; !ok {
			gone = append(gone, key)
		} else if bytes.Equal(w.hash, hash) {
			delete(wanted, key)
		}
		known[key] = true
		return nil
	}, "SELECT cluster_id, namespace, name, hash FROM policy_tailorings")
	if err != nil {
		return err
	}
	takeOver, err := f.limit(ctx, wanted, known)
	if err != nil || len(gone)+len(wanted) == 0 {
		return err
	}
	return inTx(ctx, func(tx pgx.Tx) error {
		ids, namespaces, names := columnsOf(gone)
		_, err := tx.Exec(ctx, `DELETE FROM policy_tailorings WHERE (cluster_id, namespace, name) IN
			(SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[]))`, ids, namespaces, names)
		if err != nil {
			return err
		}
		keys := make([]place, 0, len(wanted))
		for key := range wanted {
			keys = append(keys, key)
		}
		for part := range slices.Chunk(keys, decodeAtOnce) {
			ids, namespaces, names := columnsOf(part)
			hashes, contents := make([][]byte, len(part)), make([]string, len(part))
			for i, key := range part {
				hashes[i], contents[i] = wanted[key].hash, string(wanted[key].content)
			}
			// A cluster can have been removed in the meantime. The time of creation stays.
			_, err := tx.Exec(ctx, `INSERT INTO policy_tailorings AS old (cluster_id, namespace, name, hash, content)
				SELECT n.id, n.namespace, n.name, n.hash, jsonb_set(n.content, '{metadata,creationTimestamp}',
					to_jsonb(to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')))
				FROM unnest($1::bigint[], $2::text[], $3::text[], $4::bytea[], $5::jsonb[]) n (id, namespace, name, hash, content)
				WHERE EXISTS (SELECT FROM agents a WHERE a.cluster_id = n.id)
				ON CONFLICT (cluster_id, namespace, name) DO UPDATE SET hash = excluded.hash,
					content = jsonb_set(excluded.content, '{metadata,creationTimestamp}', old.content->'metadata'->'creationTimestamp')`,
				ids, namespaces, names, hashes, contents)
			if err != nil {
				return err
			}
		}
		// Until its first analysis, nobody follows the pull request that a Tailoring has left.
		for _, key := range takeOver {
			_, err := tx.Exec(ctx, `INSERT INTO jobs (kind, key, cluster_id, version, run_at)
				SELECT $1, $2, cluster_id, encode(hash, 'hex'), '-infinity' FROM policy_tailorings WHERE cluster_id = $3 AND namespace = $4 AND name = $5
				ON CONFLICT DO NOTHING`, analysisKind, keyOf(key.cluster, key.NamespacedName), key.cluster, key.Namespace, key.Name)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// limit leaves out of wanted what has to wait for its first analysis. It returns those
// that go on with what a Tailoring has left, and so can have an open pull request.
func (f *Fleet) limit(ctx context.Context, wanted map[place]selected, known map[place]bool) (takeOver []place, err error) {
	added := map[place]bool{}
	for key := range wanted {
		if !known[key] {
			added[key] = true
		}
	}
	if len(added) == 0 {
		return nil, nil
	}
	before, left, err := f.analyzedBefore(ctx)
	if err != nil {
		return nil, err
	}
	for key := range added {
		w := wanted[key].workload
		if left[w] {
			takeOver = append(takeOver, key)
		}
		if left[w] || before[w] {
			delete(added, key)
		}
	}
	online, err := f.connected(ctx)
	if err != nil {
		return nil, err
	}
	// Repeated analyses don't count. When a server can't keep up with them, there are always
	// many, and nothing would be added any more.
	room := maxWaiting
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var waiting int
		err := rows.Scan(&waiting)
		room -= waiting
		return err
	}, `SELECT (SELECT count(*) FROM jobs WHERE kind = $1 AND attempt = 0 AND run_at <= now() AND cluster_id = ANY ($2))
			+ (SELECT count(*) FROM policy_tailorings o WHERE cluster_id = ANY ($2)
				AND NOT EXISTS (SELECT FROM jobs j WHERE j.kind = $1 AND j.key = o.cluster_id || '/' || o.namespace || '/' || o.name))`, analysisKind, online)
	if err != nil {
		return nil, err
	}
	waiting := 0
	for key := range added {
		// Without its agent, a workload can't be analyzed anyway.
		if slices.Contains(online, key.cluster) && room > 0 {
			room--
			continue
		}
		delete(wanted, key)
		waiting++
	}
	if waiting > 0 {
		f.Log.V(1).Info("Workloads that a policy applies to wait until others had their first analysis", "waiting", waiting)
	}
	return takeOver, nil
}

// connected returns the clusters where analyses can run: their agents are connected and
// have sent all objects.
func (f *Fleet) connected(ctx context.Context) (ids []int64, err error) {
	places, err := f.Clusters.Places(ctx)
	for _, p := range places {
		if p.Complete && p.Connected && !p.Controller {
			ids = append(ids, p.ID)
		}
	}
	return ids, err
}

// analyzedBefore returns the workloads that have a history or a result, and in left those
// whose result is from a Tailoring that is gone.
func (f *Fleet) analyzedBefore(ctx context.Context) (before, left map[policies.Workload]bool, err error) {
	before, left = map[policies.Workload]bool{}, map[policies.Workload]bool{}
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var w policies.Workload
		var gone bool
		err := rows.Scan(&w.Cluster, &w.Group, &w.Kind, &w.Namespace, &w.Name, &w.Component, &gone)
		before[w] = true
		if gone {
			left[w] = true
		}
		return err
	}, `SELECT c.name, w.api_group, w.kind, w.namespace, w.name, w.component, false FROM workloads w JOIN clusters c ON c.id = w.cluster_id
		UNION ALL SELECT COALESCE(NULLIF(i.cluster, ''), c.name), COALESCE(i."group", ''), i.kind, i.namespace, i.name, COALESCE(i.component, ''),
				NOT starts_with(s.uid, $1)
			FROM (`+orphans+`) s JOIN clusters c ON c.id = s.cluster_id
				CROSS JOIN json_to_record(s.status->'observedTarget') i ("group" text, kind text, namespace text, name text, component text, cluster text)
			WHERE i.kind <> '' AND i.namespace <> '' AND i.name <> ''`, store.PolicyUID)
	return before, left, err
}

// orphans selects the results of what isn't there any more.
const orphans = `SELECT * FROM tailoring_status s
	WHERE NOT EXISTS (SELECT FROM tailorings o WHERE o.cluster_id = s.cluster_id AND o.namespace = s.namespace AND o.name = s.name)`

func columnsOf(keys []place) (ids []int64, namespaces, names []string) {
	ids, namespaces, names = make([]int64, len(keys)), make([]string, len(keys)), make([]string, len(keys))
	for i, key := range keys {
		ids[i], namespaces[i], names[i] = key.cluster, key.Namespace, key.Name
	}
	return ids, namespaces, names
}

func (f *Fleet) withoutTailoring(ctx context.Context) (map[place]selected, error) {
	all, err := f.policies.All(ctx)
	if err != nil {
		return nil, err
	}
	all = slices.DeleteFunc(all, func(p policies.Policy) bool { return !p.Enabled })
	if len(all) == 0 {
		return nil, nil
	}
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return nil, err
	}
	ids := map[string]int64{}
	for _, p := range places {
		if p.Complete && !p.Controller {
			ids[p.Name] = p.ID
		}
	}
	items, err := f.Tailorings(ctx, access.Everything())
	if err != nil {
		return nil, err
	}
	targeted := make(map[policies.Workload]bool, len(items))
	for i := range items {
		if t := &items[i]; !store.WithoutTailoring(t) {
			targeted[workloadOf(t, store.ClusterOf(t))] = true
		}
	}
	overrides, err := f.policies.Overrides(ctx, policies.OverrideQuery{Scope: access.Everything()})
	if err != nil {
		return nil, err
	}
	writeBacks := map[policies.Workload]*policies.WriteBack{}
	for _, o := range overrides {
		writeBacks[o.Workload] = o.WriteBack
	}
	workloads, err := Workloads(ctx, f.DB, f.TargetKinds, WorkloadFilter{Scope: access.Everything()})
	if err != nil {
		return nil, err
	}
	wanted := map[place]selected{}
	for _, w := range workloads {
		id, ok := ids[w.ID.Cluster]
		if !ok || targeted[w.ID] || len(policies.Matching(all, w.ID)) == 0 {
			continue
		}
		t := tailoringFor(w, writeBacks[w.ID])
		content, err := json.Marshal(t)
		if err != nil {
			return nil, err
		}
		hash := sha256.Sum256(content)
		wanted[place{id, client.ObjectKeyFromObject(t)}] = selected{w.ID, hash[:], content}
	}
	return wanted, nil
}

// tailoringFor returns what the server uses instead of a Tailoring for w. What the
// policies and the override say otherwise is decided at each analysis.
func tailoringFor(w Workload, wb *policies.WriteBack) *autoscalingv1alpha1.Tailoring {
	id := w.ID
	name := nameFor(id)
	t := &autoscalingv1alpha1.Tailoring{
		TypeMeta: metav1.TypeMeta{APIVersion: autoscalingv1alpha1.GroupVersion.String(), Kind: "Tailoring"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: id.Namespace, Name: name, Generation: 1, UID: types.UID(store.PolicyUID + id.Namespace + "/" + name),
		},
		Spec: autoscalingv1alpha1.TailoringSpec{Target: autoscalingv1alpha1.TargetRef{
			APIVersion: schema.GroupVersion{Group: id.Group, Version: w.Version}.String(), Kind: id.Kind, Name: id.Name, Component: id.Component,
		}},
	}
	if wb != nil {
		t.Spec.WriteBack = *wb
	}
	return t
}

// nameFor returns the name of what the server uses instead of a Tailoring. No object in
// Kubernetes has one with a colon.
func nameFor(w policies.Workload) string {
	name := w.Kind + "." + w.Group + ":" + w.Name
	if w.Component != "" {
		name += ":" + w.Component
	}
	return name
}

// former is a result that another Tailoring, or none, had for the same workload.
type former struct {
	place
	clusterName, uid string
}

// adopt makes the result that a workload had without a Tailoring, or with one that is
// deleted, part of that of t, which is another Tailoring for it or what the server uses
// without one. It tells whether it did. Only the holder of the lease of the job for t may call it.
func (f *Fleet) adopt(ctx context.Context, results *Store, home *clusters.Place, t *autoscalingv1alpha1.Tailoring) (bool, error) {
	w := workloadOf(t, home.Name)
	from, err := f.formerOf(ctx, t, w)
	if err != nil || from == nil {
		return false, err
	}
	if !store.WithoutTailoring(t) {
		if other, err := f.supersededBy(ctx, home.Name, t); err != nil || other != "" {
			return false, err // That one gets it.
		}
	}
	return f.moveFrom(ctx, results, home, from, t)
}

func (f *Fleet) moveFrom(ctx context.Context, results *Store, home *clusters.Place, from *former, t *autoscalingv1alpha1.Tailoring) (moved bool, err error) {
	err = results.inTx(ctx, func(tx pgx.Tx) error {
		moved, err = f.move(ctx, tx, home, from, t, workloadOf(t, home.Name))
		return err
	})
	return moved, err
}

func (f *Fleet) formerOf(ctx context.Context, t *autoscalingv1alpha1.Tailoring, w policies.Workload) (from *former, err error) {
	read := func(rows pgx.Rows) error {
		from = &former{}
		return rows.Scan(&from.cluster, &from.Namespace, &from.Name, &from.clusterName, &from.uid)
	}
	if !store.WithoutTailoring(t) {
		err = f.DB.Query(ctx, read, `SELECT s.cluster_id, s.namespace, s.name, c.name, s.uid FROM tailoring_status s JOIN clusters c ON c.id = s.cluster_id
			WHERE c.name = $1 AND s.namespace = $2 AND s.name = $3 AND starts_with(s.uid, $4)`,
			w.Cluster, w.Namespace, nameFor(w), store.PolicyUID)
		if err != nil || from != nil {
			return from, err
		}
	}
	_, revision, err := parseVersion(t.ResourceVersion)
	// While there were two Tailorings, the other one opened the pull requests.
	second := !store.WithoutTailoring(t) && (t.Status.LastAnalysis == nil || superseded(t))
	if err != nil || revision != 0 && !second {
		return nil, err // It has a result of its own, and nobody else had one since.
	}
	err = f.DB.Query(ctx, read, `WITH orphans AS MATERIALIZED (`+orphans+` AND NOT starts_with(s.uid, $1))
		SELECT s.cluster_id, s.namespace, s.name, c.name, s.uid FROM orphans s JOIN clusters c ON c.id = s.cluster_id
			CROSS JOIN json_to_record(s.status->'observedTarget') i ("group" text, kind text, namespace text, name text, component text, cluster text)
		WHERE (COALESCE(NULLIF(i.cluster, ''), c.name), COALESCE(i."group", ''), i.kind, i.namespace, i.name, COALESCE(i.component, ''))
			= ($2, $3, $4, $5, $6, $7)
		ORDER BY s.updated_at DESC LIMIT 1`,
		store.PolicyUID, w.Cluster, w.Group, w.Kind, w.Namespace, w.Name, w.Component)
	return from, err
}

var errResultChanged = errors.New("the result was changed while a former one was taken over")

// move is adopt for one former result. It returns false when that is gone already.
func (f *Fleet) move(
	ctx context.Context, tx pgx.Tx, home *clusters.Place, from *former, t *autoscalingv1alpha1.Tailoring, w policies.Workload,
) (bool, error) {
	var status []byte
	err := tx.QueryRow(ctx, "DELETE FROM tailoring_status WHERE cluster_id = $1 AND namespace = $2 AND name = $3 AND uid = $4 RETURNING status",
		from.cluster, from.Namespace, from.Name, from.uid).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	old := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Namespace: from.Namespace, Name: from.Name, UID: types.UID(from.uid)}}
	if err := json.Unmarshal(status, &old.Status); err != nil {
		return false, fmt.Errorf("the former result for the workload %s can't be read: %w", w, err)
	}
	target := t.TargetIdentity()
	if old.Status.ObservedTarget == nil {
		old.Status.ObservedTarget = &w
	}
	for i, c := range history.ChangesOf(old, from.clusterName) {
		// The record keeps the id and the workload it had under the other name.
		record := &old.Status.Changes[i]
		record.ID, record.Target = c.ID, new(policies.Workload(c.Workload))
		if *record.Target == w {
			record.Target = &target
		}
	}
	old.Status.ObservedTarget = &target

	merged := t.DeepCopy()
	if merged.TargetChanged() {
		engine.ForgetTarget(&merged.Status)
		merged.Status.ObservedTarget = &target
	}
	merged.Status = merge(merged.Status, old.Status)
	merged.Status.ObservedGeneration = t.Generation
	if !store.WithoutTailoring(t) {
		// It can have other settings, and somebody waits for its result.
		merged.Status.NextAnalysisTime = new(metav1.NewTime(f.Now()))
	}
	encoded, err := json.Marshal(merged.Status)
	if err != nil {
		return false, err
	}
	_, revision, err := parseVersion(t.ResourceVersion)
	if err != nil {
		return false, err
	}
	if there, err := lockResult(ctx, tx, place{home.ID, client.ObjectKeyFromObject(t)}, string(t.UID), revision); err != nil || !there {
		return false, cmp.Or(err, errResultChanged)
	}
	// It has to be compared with Git again, because the other job can still have written something.
	tag, err := tx.Exec(ctx, `INSERT INTO tailoring_status AS old (cluster_id, namespace, name, uid, status, pull_request)
		VALUES ($1, $2, $3, $4, $5, $7)
		ON CONFLICT (cluster_id, namespace, name) DO UPDATE SET uid = excluded.uid, status = excluded.status, pull_request = excluded.pull_request,
			imported = CASE WHEN old.uid = excluded.uid THEN old.imported ELSE '' END,
			git_checked_at = NULL, updated_at = now(), revision = old.revision + 1, send_after = now(), send_failures = 0
		WHERE old.uid <> excluded.uid OR old.revision = $6`,
		home.ID, t.Namespace, t.Name, string(t.UID), string(encoded), revision, tracked(merged))
	if err == nil && tag.RowsAffected() == 0 {
		return false, errResultChanged
	}
	if err != nil {
		return false, err
	}
	err = history.MoveProposal(ctx, tx, history.JobRef{Kind: analysisKind, Key: keyOf(from.cluster, from.NamespacedName)},
		history.JobRef{Kind: analysisKind, Key: keyOf(home.ID, client.ObjectKeyFromObject(t))}, history.Workload(w), home.Name, nameOf(t))
	if err != nil {
		return false, err
	}
	return true, f.recordHistory(ctx, tx, merged, home.Name, func(tx pgx.Tx) error {
		return history.RecordTailoring(ctx, tx, merged, home.Name, nil)
	})
}
