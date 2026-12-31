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
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/store"
)

// place names a Tailoring in the database.
type place struct {
	cluster int64
	types.NamespacedName
}

// listed is a Tailoring as it was read. Nobody may change it.
type listed struct {
	cluster   string
	version   string
	tailoring *autoscalingv1alpha1.Tailoring
}

// list keeps the Tailorings of the clusters with an agent, because decoding
// thousands of them takes long, and few change between two requests.
type list struct {
	mu    sync.Mutex
	ready bool
	items map[place]listed
	// order has the keys of items by cluster, namespace and name.
	order []place
	// own is the id of the cluster the server runs in while its Tailorings are
	// analyzed here, or else 0.
	own int64
}

// decodeAtOnce is how many Tailorings are read with one query.
const decodeAtOnce = 500

// Tailorings returns the Tailorings for the workloads in scope with their results, and what
// store.WithoutTailoring is true for. Each is store.InCluster. While the database is away, those of the clusters with an agent
// are the last ones that were read. What the items refer to must not be changed.
func (f *Fleet) Tailorings(ctx context.Context, scope access.Scope) ([]autoscalingv1alpha1.Tailoring, error) {
	order, items, ownHere, err := f.known(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]autoscalingv1alpha1.Tailoring, 0, len(order))
	if ownHere == 0 {
		own, err := f.Own.Tailorings(ctx, store.Filter{})
		if err != nil {
			return nil, err
		}
		for _, t := range own {
			out = append(out, store.InCluster(t, f.Cluster))
		}
	}
	for _, key := range order {
		l := items[key]
		// What the agent sent is of no use while a controller does the work here.
		if l.cluster != f.Cluster || ownHere != 0 {
			out = append(out, store.InCluster(*l.tailoring, l.cluster))
		}
	}
	if scope.All() {
		return out, nil
	}
	return slices.DeleteFunc(out, func(t autoscalingv1alpha1.Tailoring) bool {
		return !scope.Includes(t.Spec.Target.Cluster, t.TargetNamespace())
	}), nil
}

// others returns all Tailorings except the one with this name in a cluster. Those of
// workloads without one have the file that is set for the workload.
func (f *Fleet) others(ctx context.Context, home string, key types.NamespacedName) ([]autoscalingv1alpha1.Tailoring, error) {
	all, err := f.Tailorings(ctx, access.Everything())
	if err != nil {
		return nil, err
	}
	all = slices.DeleteFunc(all, func(t autoscalingv1alpha1.Tailoring) bool {
		return store.ClusterOf(&t) == home && client.ObjectKeyFromObject(&t) == key
	})
	overrides, err := f.policies.Overrides(ctx, policies.OverrideQuery{Scope: access.Everything()})
	if err != nil {
		return nil, err
	}
	files := map[policies.Workload]*policies.WriteBack{}
	for _, o := range overrides {
		files[o.Workload] = o.WriteBack
	}
	for i := range all {
		if t := &all[i]; store.WithoutTailoring(t) {
			t.Spec.WriteBack = policies.WriteBack{}
			if file := files[workloadOf(t, store.ClusterOf(t))]; file != nil {
				t.Spec.WriteBack = *file
			}
		}
	}
	return all, nil
}

// known brings the list up to date. The caller must not change what it returns.
func (f *Fleet) known(ctx context.Context) (order []place, items map[place]listed, own int64, err error) {
	l := &f.list
	l.mu.Lock()
	defer l.mu.Unlock()
	err = f.refresh(ctx, l)
	if err != nil && (!l.ready || !errors.Is(err, database.ErrUnavailable)) {
		return nil, nil, 0, err
	}
	return l.order, l.items, l.own, nil
}

// ownPlace returns the id of the cluster the server runs in while its Tailorings are
// analyzed here, or else 0.
func (f *Fleet) ownPlace(ctx context.Context) (id int64, err error) {
	err = f.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&id) },
		`SELECT a.cluster_id FROM agents a JOIN clusters c ON c.id = a.cluster_id
		WHERE c.name = $1 AND a.registered_at IS NOT NULL AND a.revoked_at IS NULL AND a.snapshot_at IS NOT NULL
			AND NOT EXISTS (SELECT FROM agent_problems p WHERE p.cluster_id = a.cluster_id AND p.code = $2)`,
		f.Cluster, clusters.ProblemControllerRunning)
	return id, err
}

func (f *Fleet) refresh(ctx context.Context, l *list) error {
	own, err := f.ownPlace(ctx)
	if err != nil {
		return err
	}
	order := make([]place, 0, len(l.order))
	items := make(map[place]listed, len(l.items))
	var changed []place
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var key place
		var current listed
		var hash []byte
		var revision *int64
		if err := rows.Scan(&key.cluster, &current.cluster, &key.Namespace, &key.Name, &hash, &revision); err != nil {
			return err
		}
		order = append(order, key)
		current.version = resourceVersion(hash, revision)
		if last := l.items[key]; last.version == current.version {
			current.tailoring = last.tailoring
		} else {
			changed = append(changed, key)
		}
		items[key] = current
		return nil
	}, `SELECT o.cluster_id, (SELECT name FROM clusters c WHERE c.id = o.cluster_id), o.namespace, o.name, o.hash, s.revision `+
		tailoringsFrom+" ORDER BY 2, 3, 4")
	if err != nil {
		return err
	}
	for part := range slices.Chunk(changed, decodeAtOnce) {
		if err := f.read(ctx, part, items); err != nil {
			return err
		}
	}
	// Some can be gone since the first query.
	order = slices.DeleteFunc(order, func(key place) bool { return items[key].tailoring == nil })
	l.order, l.items, l.own, l.ready = order, items, own, true
	return nil
}

func (f *Fleet) read(ctx context.Context, keys []place, into map[place]listed) error {
	ids, namespaces, names := make([]int64, len(keys)), make([]string, len(keys)), make([]string, len(keys))
	for i, key := range keys {
		ids[i], namespaces[i], names[i] = key.cluster, key.Namespace, key.Name
		into[key] = listed{cluster: into[key].cluster} // It can be gone already.
	}
	return f.DB.Query(ctx, func(rows pgx.Rows) error {
		var key place
		var content, hash, status []byte
		var revision *int64
		if err := rows.Scan(&key.cluster, &key.Namespace, &key.Name, &content, &hash, &status, &revision); err != nil {
			return err
		}
		// One that can't be read must not hide the others.
		t, err := decode(content, hash, status, revision)
		if err != nil {
			f.Log.Error(err, "Leaving out a Tailoring", "cluster", into[key].cluster, "namespace", key.Namespace, "name", key.Name)
			t = nil
		}
		into[key] = listed{cluster: into[key].cluster, version: resourceVersion(hash, revision), tailoring: t}
		return nil
	}, "SELECT o.cluster_id, o.namespace, o.name, o.content, o.hash, s.status, s.revision "+tailoringsFrom+
		" AND (o.cluster_id, o.namespace, o.name) IN (SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[]))", ids, namespaces, names)
}

// FitProfile is one of a cluster.
type FitProfile struct {
	Cluster string
	autoscalingv1alpha1.FitProfile
}

// FitProfiles returns the Fit Profiles in scope of the clusters with an agent, except the
// one the server runs in.
func (f *Fleet) FitProfiles(ctx context.Context, scope access.Scope) (list []FitProfile, err error) {
	args := []any{f.Cluster}
	where := scope.SQL("c.name", "o.namespace", func(arg any) string {
		args = append(args, arg)
		return fmt.Sprintf("$%d", len(args))
	})
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var p FitProfile
		var content []byte
		var name string
		if err := rows.Scan(&p.Cluster, &p.Namespace, &name, &content); err != nil {
			return err
		}
		if err := json.Unmarshal(content, &p.FitProfile); err != nil {
			f.Log.Error(err, "Leaving out a Fit Profile", "cluster", p.Cluster, "namespace", p.Namespace, "name", name)
			return nil
		}
		list = append(list, p)
		return nil
	}, `SELECT c.name, o.namespace, o.name, o.content FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id
		WHERE o.kind = 'FitProfile' AND o.api_group = 'autoscaling.sartorproj.io' AND c.name <> $1 AND `+where+" ORDER BY 1, 2, 3", args...)
	return list, err
}

// OwnStore returns the Tailorings of the cluster the server runs in, from
// wherever their results are now: in the cluster while a controller analyzes them,
// or in the database when that is done here.
func (f *Fleet) OwnStore() store.Store { return ownStore{Store: f.Own, fleet: f} }

type ownStore struct {
	store.Store
	fleet *Fleet
}

// Tailoring implements store.Store.
func (s ownStore) Tailoring(ctx context.Context, key types.NamespacedName) (*autoscalingv1alpha1.Tailoring, error) {
	_, items, own, err := s.fleet.known(ctx)
	switch {
	case err != nil:
		return nil, err
	case own == 0:
		return s.Store.Tailoring(ctx, key)
	}
	if l, ok := items[place{own, key}]; ok && !store.WithoutTailoring(l.tailoring) {
		return l.tailoring.DeepCopy(), nil
	}
	return nil, notFound(key)
}

// Tailorings implements store.Store.
func (s ownStore) Tailorings(ctx context.Context, f store.Filter) ([]autoscalingv1alpha1.Tailoring, error) {
	order, items, own, err := s.fleet.known(ctx)
	switch {
	case err != nil:
		return nil, err
	case own == 0:
		return s.Store.Tailorings(ctx, f)
	}
	var out []autoscalingv1alpha1.Tailoring
	for _, key := range order {
		t := items[key].tailoring
		if key.cluster == own && !store.WithoutTailoring(t) && f.Matches(t) {
			out = append(out, *t.DeepCopy())
		}
	}
	return out, nil
}
