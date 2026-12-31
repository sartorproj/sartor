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

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/store"
)

// foundError means that Git has something that the decision to write didn't take
// into account.
type foundError struct{ *engine.NotAllowedError }

func (e foundError) Unwrap() error { return e.NotAllowedError }

// outdated tells whether err means that the next analysis has to decide again at once.
func outdated(err error) bool {
	var found foundError
	var refused *engine.NotAllowedError
	return errors.As(err, &found) || errors.As(err, &refused) && refused.Outdated
}

// compare makes sure that the result was compared with Git before the first write.
// What it finds is in the status of t afterwards, and can call for another decision.
func (g *gitLog) compare(ctx context.Context, t *autoscalingv1alpha1.Tailoring, req writeback.Request, begun engine.Begun) error {
	// Later than this, a copy of the database has to be compared again.
	if g.secure != "" {
		if err := g.fleet.Agents.Secure(ctx, g.secure); err != nil {
			return fmt.Errorf("the agent of the cluster %s could not be prepared for a write to Git: %w", g.secure, err)
		}
	}
	checked, current, err := g.results.compared(ctx, t)
	switch {
	case err != nil:
		return err
	case !current:
		return foundError{&engine.NotAllowedError{Blocked: engine.Blocked{Reason: engine.ReasonPullRequestFound, Message: "Recommendations calculated but nothing " +
			"written to Git yet: what Sartor knows about the pull requests has just changed. The next analysis takes it into account"}}}
	case checked:
		return nil
	}
	decisive, err := g.fleet.tracker(g.results, g.pause).Compare(ctx, t, engine.Comparison{
		Cluster: g.target, Shared: g.shared, Writing: true, Branch: req.Branch, Since: begun.Unfinished,
	})
	if err != nil {
		return fmt.Errorf("what Sartor knows could not be compared with Git: %w", err)
	}
	g.results.nowCompared = true
	if !decisive {
		return nil
	}
	return foundError{&engine.NotAllowedError{Blocked: engine.Blocked{Reason: engine.ReasonPullRequestFound, Message: fmt.Sprintf(
		"Recommendations calculated but nothing written to Git yet: Sartor didn't know the state of %s. The next analysis takes it into account",
		provider.WordingFor(req.Provider).Numbered(t.Status.PRNumber))}}}
}

// compared tells whether the result was compared with Git, and whether t still has the
// current one. The job that follows its pull request can have saved another, also
// one that it has compared.
func (s *Store) compared(ctx context.Context, t *autoscalingv1alpha1.Tailoring) (checked, current bool, err error) {
	_, read, err := parseVersion(t.ResourceVersion)
	if err != nil {
		return false, false, err
	}
	err = s.db.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&checked, &current) },
		"SELECT s.git_checked_at IS NOT NULL, COALESCE(s.revision, 0) = $4 "+tailoringsFrom+" AND o.cluster_id = $1 AND o.namespace = $2 AND o.name = $3",
		s.cluster, t.Namespace, t.Name, read)
	return checked, current, err
}

// shared tells whether a controller of another cluster can have used the same branch
// as one in the cluster home for the Tailoring t.
func (f *Fleet) shared(
	ctx context.Context, home int64, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier,
) (bool, error) {
	if store.WithoutTailoring(t) {
		return true, nil // No controller knows its name.
	}
	gp := atelier.Spec.GitProvider
	normal := func(repository string) string {
		if n, err := provider.NormalizeRepository(string(gp.Type), gp.BaseURL, repository); err == nil {
			return n
		}
		return repository
	}
	var others []string
	var own bool
	err := f.DB.Query(ctx, func(rows pgx.Rows) error {
		var repository string
		var cluster string
		err := rows.Scan(&repository, &cluster)
		others = append(others, repository)
		own = own || cluster == f.Cluster
		return err
	}, `SELECT COALESCE(o.content->'spec'->'writeBack'->>'repository', ''), c.name FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id
		WHERE o.kind = 'Tailoring' AND o.api_group = $1 AND o.namespace = $2 AND o.name = $3 AND o.cluster_id <> $4`,
		tailoringResource.Group, t.Namespace, t.Name, home)
	if err != nil {
		return false, err
	}
	// The cluster of the server can have a controller but no agent.
	if !own {
		found, err := f.Own.Tailoring(ctx, client.ObjectKeyFromObject(t))
		switch {
		case err == nil && found.UID != t.UID:
			others = append(others, found.Spec.WriteBack.Repository)
		case err != nil && !apierrors.IsNotFound(err):
			return false, err
		}
	}
	return slices.ContainsFunc(others, func(r string) bool { return normal(r) == normal(t.Spec.WriteBack.Repository) }), nil
}

// uncompared is true for a Tailoring in tailoringsFrom that has to be compared with
// Git although nothing is about to be written, because the database was restored.
const uncompared = `(s.git_checked_at IS NULL AND o.content->'spec'->'writeBack'->>'repository' <> '' AND NOT COALESCE((o.content->'spec'->>'paused')::boolean, false)
	AND EXISTS (SELECT FROM agent_problems r JOIN clusters c ON c.id = r.cluster_id WHERE r.code = '` + string(clusters.ProblemDatabaseRestored) + `'
		AND (c.id = o.cluster_id OR c.name = o.content->'spec'->'target'->>'cluster')))`

// endRestored removes the problem of clusters where everything was compared with Git.
// Until then, the jobs of the others try again.
func (f *Fleet) endRestored(ctx context.Context) error {
	_, err := f.DB.Exec(ctx, `DELETE FROM agent_problems p WHERE p.code = $1 AND NOT EXISTS (
		SELECT FROM (SELECT o.cluster_id, o.content->'spec'->'target'->>'cluster' AS target `+tailoringsFrom+` AND `+uncompared+`
				AND NOT EXISTS (SELECT FROM agent_problems c WHERE c.cluster_id = o.cluster_id AND c.code = $2)) u
		WHERE u.cluster_id = p.cluster_id OR u.target = (SELECT name FROM clusters WHERE id = p.cluster_id))`,
		clusters.ProblemDatabaseRestored, clusters.ProblemControllerRunning)
	return err
}

// compareRestored compares one Tailoring with Git after a backup was restored. It
// returns when to try again if Git can't be asked now.
func (f *Fleet) compareRestored(
	ctx context.Context, results *Store, home *clusters.Place, key types.NamespacedName, log logr.Logger,
) (again time.Time, err error) {
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		t, err := results.Tailoring(ctx, key)
		if err != nil {
			return client.IgnoreNotFound(err)
		}
		atelier, err := engine.GetAtelier(ctx, results)
		if err != nil {
			return err
		}
		shared, err := f.shared(ctx, home.ID, t, atelier)
		if err != nil {
			return err
		}
		before := t.Status.PRNumber
		pause := f.pauseOf(atelier)
		_, err = f.tracker(results, pause).Compare(ctx, t, engine.Comparison{
			Cluster: cmp.Or(t.Spec.Target.Cluster, home.Name), Shared: shared,
		})
		if until, ok := f.pausedUntil(ctx, results, pause, err); ok {
			again = f.resumeAt(t, until)
			return nil
		}
		if err != nil {
			return err
		}
		if t.Status.PRNumber != before {
			log.Info("Found a pull request in Git that the database didn't know", "pr", t.Status.PRUrl)
		}
		results.nowCompared = true
		return results.saveOnce(ctx, t, false)
	})
	return again, err
}

// restored tells whether a Tailoring has to be compared because of a restored database.
func (f *Fleet) restored(ctx context.Context, home int64, key types.NamespacedName) (yes bool, err error) {
	err = f.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&yes) },
		"SELECT "+uncompared+" "+tailoringsFrom+" AND o.cluster_id = $1 AND o.namespace = $2 AND o.name = $3", home, key.Namespace, key.Name)
	return yes, err
}
