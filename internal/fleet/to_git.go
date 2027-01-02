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
	"maps"
	"slices"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	sizing "github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/service"
)

// NotLiveError says why there are no values of a change to put into a pull request.
type NotLiveError struct {
	Message string
	// Final is true when that doesn't change later.
	Final bool
}

func (e *NotLiveError) Error() string { return e.Message }

// GitError is an error of writing to Git.
type GitError struct{ error }

func (e *GitError) Unwrap() error { return e.error }

// WriteLive opens a pull request with the values that an agent gives to new pods for a change. It
// returns the id of the change that has the pull request, or that waits for an approval.
func (f *Fleet) WriteLive(ctx context.Context, change string) (id string, err error) {
	id, _, err = f.writeLive(ctx, change)
	return id, err
}

// writeLive is WriteLive. asked is true when the change with the id waits for an approval.
func (f *Fleet) writeLive(ctx context.Context, change string) (id string, asked bool, err error) {
	var cluster string
	var key types.NamespacedName
	err = f.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&cluster, &key.Namespace, &key.Name) },
		"SELECT c.name, s.namespace, s.name FROM tailoring_status s JOIN clusters c ON c.id = s.cluster_id WHERE s.applied_change = $1", change)
	if err != nil {
		return "", false, err
	}
	if cluster == "" {
		return "", false, &NotLiveError{Message: "This isn't the last change that an agent applied to the workload", Final: true}
	}
	err = f.withAnalysis(ctx, cluster, key, writeOptions{write: true, toGit: true}, func(ctx context.Context, run *analysis, w *service.Writing) error {
		template, live, err := run.liveValues(ctx, w.Tailoring, change)
		switch {
		case err != nil:
			return err
		case PullRequestOpen(w.Tailoring):
			return &NotLiveError{Message: "A pull request for the workload is open already. Merge or close it first"}
		}
		if err := w.Blocker(false); err != nil {
			// Without a file, there is nothing to wait for.
			return &NotLiveError{Message: "Nothing was written to Git: " + err.Error(), Final: w.Tailoring.Spec.WriteBack.Repository == ""}
		}
		req, plan, err := w.Engine.PrepareLive(ctx, w.Tailoring, w.Atelier, template, live, f.Log)
		if err != nil {
			return &NotLiveError{Message: "Nothing was written to Git: " + err.Error()}
		}
		if names := slices.Sorted(maps.Keys(plan.Skipped)); len(names) > 0 {
			return &NotLiveError{Message: "Nothing was written to Git, because the container " + names[0] + " ran short of resources: " + plan.Skipped[names[0]]}
		}
		result, err := w.Engine.ApplyToGit(ctx, w.Tailoring, w.Atelier, &req)
		var refused *engine.NotAllowedError
		if errors.As(err, &refused) && refused.Reason == engine.ReasonWaitingForApproval {
			p, err := history.ProposalOf(ctx, f.DB, run.git.job)
			if err != nil {
				return err
			}
			if p != nil {
				id = p.ID
			}
			return refused
		}
		if errors.As(err, &refused) {
			return err
		}
		if err != nil {
			return &GitError{err}
		}
		if result.PR == nil {
			if len(result.Kept) > 0 {
				return &NotLiveError{Message: "Nothing was written to Git" + engine.KeptText(result.Kept), Final: true}
			}
			return &NotLiveError{Message: "Git has these values already", Final: true}
		}
		return w.Save(ctx, key, func(t *autoscalingv1alpha1.Tailoring) {
			w.Engine.RecordWritten(t, req, result)
			for i, c := range t.Status.Changes {
				if c.PRNumber == result.PR.Number && c.PRUrl == result.PR.URL {
					id = history.ChangesOf(t, cluster)[i].ID
				}
			}
		})
	})
	var refused *engine.NotAllowedError
	switch {
	case id != "" && errors.As(err, &refused):
		return id, true, nil
	case errors.As(err, &refused):
		return "", false, &NotLiveError{Message: refused.Message + engine.KeptText(refused.Kept)}
	}
	return id, false, err
}

// prepareApproved is Writing.Prepare for a request that somebody has approved.
func (a *analysis) prepareApproved(ctx context.Context, w *service.Writing, change string, log logr.Logger) (writeback.Request, error) {
	found, err := approval.Of(ctx, a.fleet.DB, []string{change})
	if err != nil {
		return writeback.Request{}, err
	}
	if r := found[change]; r != nil && r.Content.ApplyWith != approval.WithAgent && w.Blocker(true) == nil {
		template, live, err := a.liveValues(ctx, w.Tailoring, "")
		var none *NotLiveError
		if err != nil && !errors.As(err, &none) {
			return writeback.Request{}, err
		}
		forLive := len(live) > 0
		for name, was := range r.Content.Live {
			forLive = forLive && equality.Semantic.DeepEqual(was, template[name])
		}
		if forLive {
			req, _, err := w.Engine.PrepareLive(ctx, w.Tailoring, w.Atelier, template, live, log)
			return req, err
		}
	}
	return w.Prepare(ctx, log)
}

// liveValues returns what the workload of t says, and what new pods get instead for change, or for
// any change if that is empty.
func (a *analysis) liveValues(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, change string,
) (template, live map[string]autoscalingv1alpha1.ResourceRequirements, err error) {
	object, err := a.target(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	if object == nil {
		return nil, nil, &NotLiveError{Message: "There is no agent in the cluster of the workload"}
	}
	id := t.TargetIdentity()
	applied, err := appliedIn(ctx, a.objects(), id.Namespace)
	if err != nil {
		return nil, nil, err
	}
	containers, err := containersOf(object)
	if err != nil {
		return nil, nil, err
	}
	template, live = map[string]autoscalingv1alpha1.ResourceRequirements{}, map[string]autoscalingv1alpha1.ResourceRequirements{}
	for i := range containers {
		template[containers[i].Name] = sizing.CurrentResources(&containers[i])
	}
	stopped := false
	if entry, ok := entryOf(applied, id.Kind, id.Name, object); ok && (change == "" || change == cmp.Or(entry.EarlierChange, entry.Change)) {
		stopped = applied.Stopped && entry.Active
		for name, c := range newPods(applied, entry, containers) {
			live[name] = sizing.CurrentResources(c)
		}
	}
	if len(live) == 0 && stopped {
		return nil, nil, &NotLiveError{Message: "Everything that the agent changes is stopped, so new pods don't get the values now"}
	}
	if len(live) == 0 {
		return nil, nil, &NotLiveError{Message: "New pods don't get the values of this change, so there is nothing to put into a pull request", Final: true}
	}
	return template, live, nil
}

// askedForGit tells whether somebody asked for a pull request that waits for an approval with these
// rules, although the agent applies the changes otherwise.
func (g *gitLog) askedForGit(ctx context.Context, rules policies.Rules) (asked bool, err error) {
	err = g.results.inTx(ctx, func(tx pgx.Tx) error {
		r, _, err := g.request(ctx, tx)
		if err != nil || r == nil || !r.Open() || r.Content.ApplyWith == approval.WithAgent || !r.Content.Rules.Equal(rules) {
			return err
		}
		digest, err := r.Content.Digest()
		asked = digest == r.Digest
		return err
	})
	return asked, err
}
