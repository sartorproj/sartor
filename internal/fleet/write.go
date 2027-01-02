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
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	// writeTimeout is how long one write that somebody asked for can take.
	writeTimeout = 2 * time.Minute
	// busyTimeout is how long it waits for an analysis of the same Tailoring.
	busyTimeout = 15 * time.Second
	busyPoll    = 500 * time.Millisecond
)

// ErrController means that a controller does the work in a cluster.
var ErrController = errors.New("a controller analyzes this cluster and opens its pull requests, not the server")

// AllStore returns the Tailorings for the workloads in scope, which depends on who asks.
// Each is store.InCluster.
func (f *Fleet) AllStore(scope func(context.Context) access.Scope) service.FleetStore {
	return allStore{ownStore{Store: f.Own, fleet: f}, scope}
}

type allStore struct {
	ownStore
	scope func(context.Context) access.Scope
}

// Tailorings implements store.Store.
func (s allStore) Tailorings(ctx context.Context, filter store.Filter) ([]autoscalingv1alpha1.Tailoring, error) {
	all, err := s.fleet.Tailorings(ctx, s.scope(ctx))
	if err != nil {
		return nil, err
	}
	all = slices.DeleteFunc(all, func(t autoscalingv1alpha1.Tailoring) bool {
		return store.WithoutTailoring(&t) || !filter.Matches(&t)
	})
	service.ForgetOtherTargets(all)
	return all, nil
}

// Controlled implements service.FleetStore.
func (s allStore) Controlled(ctx context.Context, cluster string) (store.Store, error) {
	_, _, own, err := s.fleet.known(ctx)
	if err != nil || own != 0 || cluster != s.fleet.Cluster {
		return nil, err
	}
	return s.Store, nil
}

// CheckWrites implements service.FleetStore.
func (s allStore) CheckWrites(ctx context.Context) error {
	if own, err := s.Controlled(ctx, s.fleet.Cluster); err != nil || own != nil {
		return err
	}
	return s.fleet.CheckWrites(ctx, s.fleet.Cluster)
}

// CheckWritesIn implements service.FleetStore.
func (s allStore) CheckWritesIn(ctx context.Context, cluster string) error {
	return s.fleet.CheckWrites(ctx, cluster)
}

// WithEngine implements service.FleetStore.
func (s allStore) WithEngine(
	ctx context.Context, cluster string, key types.NamespacedName, write bool, fn func(context.Context, *service.Writing) error,
) error {
	return s.fleet.withEngine(ctx, cluster, key, write, fn)
}

// CheckWrites returns a *service.RecommendOnlyError when the Tailorings in this
// cluster are analyzed here, and this server doesn't write to Git.
func (f *Fleet) CheckWrites(ctx context.Context, cluster string) error {
	if f.WriteToGit {
		return nil
	}
	if cluster == f.Cluster {
		if _, _, own, err := f.known(ctx); err != nil || own == 0 {
			return err
		}
	}
	return &service.RecommendOnlyError{Cluster: cluster}
}

func (f *Fleet) withEngine(
	ctx context.Context, cluster string, key types.NamespacedName, write bool, fn func(context.Context, *service.Writing) error,
) error {
	return f.withAnalysis(ctx, cluster, key, writeOptions{write: write}, func(ctx context.Context, _ *analysis, w *service.Writing) error { return fn(ctx, w) })
}

// writeOptions are for withAnalysis. Without write, nothing can be written. With toGit, a pull
// request is meant also when the agent applies the changes otherwise.
type writeOptions struct{ write, toGit bool }

func (f *Fleet) withAnalysis(
	ctx context.Context, cluster string, key types.NamespacedName, o writeOptions, fn func(context.Context, *analysis, *service.Writing) error,
) error {
	if !f.WriteToGit {
		return &service.RecommendOnlyError{Cluster: cluster}
	}
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(places, func(p clusters.Place) bool { return p.Name == cluster })
	switch {
	case i < 0:
		return fmt.Errorf("the cluster %s was removed", cluster)
	case places[i].Controller:
		return ErrController
	}
	home := &places[i]
	if !o.write {
		run, w, err := f.writing(ctx, home, key, nil, o)
		if err != nil {
			return err
		}
		run.engine.GitLog = nil
		return fn(ctx, run, w)
	}

	if home.LeftoverUnread {
		return errors.New("what the controller of this cluster has left can't be read yet; try again in a minute")
	}
	asked := time.Now()
	for {
		// The one who analyzes a Tailoring is the only one who writes for it.
		err := jobs.Now(ctx, f.DB, analysisKind, keyOf(home.ID, key), writeTimeout, func(ctx context.Context, lease *jobs.Lease) error {
			run, w, err := f.writing(ctx, home, key, lease, o)
			if err != nil {
				return err
			}
			w.Save = run.save
			err = fn(ctx, run, w)
			if outdated(err) {
				// The next attempt has to know it. After a conflict, it reads what is newer.
				lease.RunAgainIn(0)
				saved := run.results.saveOnce(ctx, w.Tailoring, false)
				if apierrors.IsConflict(saved) {
					return err
				}
				return errors.Join(err, client.IgnoreNotFound(saved))
			}
			if err != nil && run.git.closed() {
				err = errors.Join(err, run.results.saveOnce(ctx, w.Tailoring, false))
			}
			if err != nil && run.git.wait != nil {
				// The next analysis tries it again.
				err = errors.Join(err, lease.InTx(ctx, func(tx pgx.Tx) error { return run.git.postpone(ctx, tx) }))
				if resume := run.git.resume; !resume.IsZero() {
					lease.RunAgainIn(resume.Sub(f.Now()))
					err = errors.Join(err, run.results.UpdateStatus(ctx, key, func(t *autoscalingv1alpha1.Tailoring) {
						if next := t.Status.NextAnalysisTime; next == nil || resume.Before(next.Time) {
							t.Status.NextAnalysisTime = &metav1.Time{Time: resume}
						}
					}))
				}
			}
			return err
		})
		if errors.Is(err, jobs.ErrMissing) {
			return errNotAnalyzed
		}
		if !errors.Is(err, jobs.ErrBusy) {
			return err
		}
		if time.Since(asked) > busyTimeout {
			return errors.New("the workload is being analyzed at the moment; try again in a minute")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(busyPoll):
		}
	}
}

// writing returns the last analysis of a Tailoring with what is decided about it now.
func (f *Fleet) writing(
	ctx context.Context, home *clusters.Place, key types.NamespacedName, lease *jobs.Lease, o writeOptions,
) (*analysis, *service.Writing, error) {
	run, t, err := f.prepare(ctx, home, key, lease)
	if err != nil {
		return nil, nil, err
	}
	if run.git != nil {
		run.git.toGit = o.toGit
	}
	atelier, err := engine.GetAtelier(ctx, run.results)
	if err != nil {
		return nil, nil, err
	}
	object, err := run.target(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	decided, err := run.engine.Decide(ctx, t, atelier, object)
	if err != nil {
		return nil, nil, err
	}
	run.engine.ApplyDecided(t, decided)
	return run, &service.Writing{Engine: run.engine, Tailoring: t, Atelier: decided.Atelier, Blocked: decided.Blocked}, nil
}

// errNotSeen starts the error for a workload that is gone.
var errNotSeen = errors.New("the agent sees no")

var errNotAnalyzed = errors.New("the Tailoring isn't analyzed yet; try again in a minute")

// target returns the workload of t for its annotations, or nil without an agent in its cluster.
func (a *analysis) target(ctx context.Context, t *autoscalingv1alpha1.Tailoring) (metav1.Object, error) {
	objects := a.objects()
	if objects == nil {
		return nil, nil
	}
	id := t.TargetIdentity()
	version := "v1"
	if gv, err := schema.ParseGroupVersion(t.Spec.Target.APIVersion); err == nil {
		version = cmp.Or(gv.Version, version)
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: id.Group, Version: version, Kind: id.Kind})
	err := objects.Get(ctx, client.ObjectKey{Namespace: id.Namespace, Name: id.Name}, u)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, fmt.Errorf("%w %s", errNotSeen, id)
	}
	return u, err
}

// save keeps what was written, like the end of an analysis.
func (a *analysis) save(ctx context.Context, key types.NamespacedName, change func(*autoscalingv1alpha1.Tailoring)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := a.results.Tailoring(ctx, key)
		if err != nil {
			return err
		}
		change(current)
		return a.results.saveOnce(ctx, current, true)
	})
}
