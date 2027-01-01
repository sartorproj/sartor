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
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/service"
)

// How long it takes until a pull request for an automatic change is tried again. It gets longer
// with the time since pods have the values.
const (
	inGitFirst = 10 * time.Minute
	inGitMost  = 24 * time.Hour
)

// inGitRow is a change that an agent applied automatically, and whose values Git should have.
type inGitRow struct {
	place
	home   string
	record autoscalingv1alpha1.ChangeRecord
	// open is the one that has its pull request.
	open *autoscalingv1alpha1.ChangeRecord
}

// keepInGit opens a pull request for each change that an agent has applied automatically, and
// closes it when the change was undone before the merge. Without it, the next change in Git would
// bring back what the workload had before.
func (f *Fleet) keepInGit(ctx context.Context, l *lanes) error {
	var rows []inGitRow
	err := f.DB.Query(ctx, func(r pgx.Rows) error {
		var row inGitRow
		var changes []byte
		if err := r.Scan(&row.cluster, &row.Namespace, &row.Name, &row.home, &changes); err != nil {
			return err
		}
		var all []autoscalingv1alpha1.ChangeRecord
		if err := json.Unmarshal(changes, &all); err != nil {
			return fmt.Errorf("the changes of %s: %w", row.NamespacedName, err)
		}
		rows = append(rows, f.dueInGit(row, all)...)
		return nil
	}, `SELECT s.cluster_id, s.namespace, s.name, c.name, s.status->'changes' FROM tailoring_status s JOIN clusters c ON c.id = s.cluster_id
		WHERE jsonb_path_exists((s.status->'changes')::jsonb, '$[*].applied ? (@.automatic == true && !(@.inGit.state == "NotNeeded" || @.inGit.state == "Closed"))')`)
	if err != nil {
		return err
	}
	byCluster := map[int64][]inGitRow{}
	for _, r := range rows {
		byCluster[r.cluster] = append(byCluster[r.cluster], r)
	}
	for cluster, due := range byCluster {
		l.begin(ctx, "put what was applied automatically into Git", strconv.FormatInt(cluster, 10), func(ctx context.Context) error {
			var errs []error
			for _, r := range due {
				errs = append(errs, f.settleInGit(ctx, r))
			}
			return errors.Join(errs...)
		})
	}
	return nil
}

// dueInGit returns the changes among all that something has to be done for now.
func (f *Fleet) dueInGit(row inGitRow, all []autoscalingv1alpha1.ChangeRecord) (due []inGitRow) {
	for i, c := range all {
		a := c.Applied
		if a == nil || !a.Automatic {
			continue
		}
		row.record, row.open = c, nil
		switch {
		case a.InGit != nil && a.InGit.State == autoscalingv1alpha1.InGitOpened:
			undone := a.Phase == autoscalingv1alpha1.AppliedUndone || a.Phase == autoscalingv1alpha1.AppliedUndoing
			at := slices.IndexFunc(all, func(o autoscalingv1alpha1.ChangeRecord) bool { return o.ID == a.InGit.Change })
			if undone && at >= 0 && all[at].State == provider.StateOpen && all[at].PRNumber != 0 {
				row.open = &all[at]
				due = append(due, row)
			}
		case a.InGit != nil && a.InGit.State != autoscalingv1alpha1.InGitWaiting,
			a.Over, c.State != provider.StateMerged, c.MergedAt == nil:
		case a.InGit != nil && a.InGit.TryAt != nil && f.Now().Before(a.InGit.TryAt.Time):
		default:
			// The end of an earlier try can have got lost.
			at := slices.IndexFunc(all[:i], func(o autoscalingv1alpha1.ChangeRecord) bool { return hasPullRequestOf(&o, &c) })
			if at >= 0 {
				row.open = &all[at]
			}
			due = append(due, row)
		}
	}
	return due
}

// hasPullRequestOf tells whether o is an open pull request with what c has.
func hasPullRequestOf(o, c *autoscalingv1alpha1.ChangeRecord) bool {
	return o.Applied == nil && o.PRNumber != 0 && o.State == provider.StateOpen && !o.CreatedAt.Before(c.MergedAt) &&
		engine.SameTarget(o.Target, c.Target) && !otherValues(o, c)
}

// otherValues tells whether the pull request of o sets something that isn't from c.
func otherValues(o, c *autoscalingv1alpha1.ChangeRecord) bool {
	for _, w := range o.Written {
		i := slices.IndexFunc(c.Written, func(has autoscalingv1alpha1.ContainerResourcesRecord) bool { return has.Name == w.Name })
		if i < 0 || !within(w.Requests, c.Written[i].Requests) || !within(w.Limits, c.Written[i].Limits) {
			return true
		}
	}
	return len(o.Written) == 0
}

func within(v, all *autoscalingv1alpha1.ResourceValues) bool {
	if v == nil {
		return true
	}
	if all == nil {
		all = &autoscalingv1alpha1.ResourceValues{}
	}
	return (v.CPU == nil || equality.Semantic.DeepEqual(v.CPU, all.CPU)) && (v.Memory == nil || equality.Semantic.DeepEqual(v.Memory, all.Memory))
}

func (f *Fleet) settleInGit(ctx context.Context, r inGitRow) error {
	a := r.record.Applied
	if a.InGit != nil && a.InGit.State == autoscalingv1alpha1.InGitOpened {
		return f.closeInGit(ctx, r)
	}
	if r.open != nil {
		return f.noteInGit(ctx, r, autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitOpened, Change: r.open.ID})
	}
	id, err := f.WriteLive(ctx, r.record.ID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	out := autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitOpened, Change: id}
	if err != nil {
		out = autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitWaiting, Message: err.Error()}
		var none *NotLiveError
		if errors.As(err, &none) && none.Final {
			out.State = autoscalingv1alpha1.InGitNotNeeded
		} else {
			now := f.Now()
			wait := min(max(inGitFirst, now.Sub(r.record.MergedAt.Time)/2), inGitMost)
			out.TryAt = &metav1.Time{Time: now.Add(wait)}
		}
	}
	return f.noteInGit(ctx, r, out)
}

// closeInGit closes the pull request of a change that was undone. Its values weren't good.
func (f *Fleet) closeInGit(ctx context.Context, r inGitRow) error {
	out := *r.record.Applied.InGit
	err := f.withAnalysis(ctx, r.home, r.NamespacedName, writeOptions{write: true, toGit: true}, func(ctx context.Context, run *analysis, w *service.Writing) error {
		i := slices.IndexFunc(w.Tailoring.Status.Changes, func(c autoscalingv1alpha1.ChangeRecord) bool { return c.ID == r.open.ID })
		if i < 0 || w.Tailoring.Status.Changes[i].State != provider.StateOpen {
			return nil
		}
		open := w.Tailoring.Status.Changes[i]
		name := provider.WordingFor(open.Provider).Name
		if otherValues(&open, &r.record) || open.Fix != nil {
			out.State, out.Message = autoscalingv1alpha1.InGitNotNeeded, "The "+name+" has other values by now, so it stays open"
			return nil
		}
		gp := w.Atelier.Spec.GitProvider
		repository, err := provider.NormalizeRepository(string(gp.Type), gp.BaseURL, w.Tailoring.Spec.WriteBack.Repository)
		if err != nil {
			return err
		}
		var pr *provider.PullRequest
		err = run.git.Read(ctx, func() error {
			p, err := w.Engine.GitProvider(ctx, w.Atelier)
			if err != nil {
				return err
			}
			if pr, err = p.GetPullRequest(ctx, repository, open.PRNumber); err != nil || pr.State != provider.StateOpen {
				return err
			}
			url := pr.URL
			pr, err = p.ClosePullRequest(ctx, repository, open.PRNumber,
				"Sartor closed this "+name+", because pods got these values before the merge and the change was undone: "+r.record.Applied.Message)
			if err == nil {
				pr.URL = url
			}
			return err
		})
		if err != nil {
			return &GitError{err}
		}
		if pr.State == provider.StateMerged {
			out.Message = "It was merged before the change was undone"
		} else {
			out.State, out.Message = autoscalingv1alpha1.InGitClosed, "The change was undone before the merge"
		}
		return w.Save(ctx, r.NamespacedName, func(t *autoscalingv1alpha1.Tailoring) {
			engine.RecordPullRequestState(&t.Status, pr, open.Provider)
			if t.Status.PRNumber == pr.Number && pr.State == provider.StateClosed {
				t.Status.PRState = autoscalingv1alpha1.PRStateClosed
			}
		})
	})
	if err != nil {
		return err
	}
	return f.noteInGit(ctx, r, out)
}

// noteInGit keeps what became of the pull request with the change.
func (f *Fleet) noteInGit(ctx context.Context, r inGitRow, now autoscalingv1alpha1.AppliedInGit) error {
	results := NewStore(f.DB, r.cluster, nil, f.Own)
	results.record = f.recorder(r.home, nil)
	return results.UpdateStatus(ctx, r.NamespacedName, func(t *autoscalingv1alpha1.Tailoring) {
		if c := engine.AppliedChange(&t.Status, r.record.ID); c != nil {
			c.Applied.InGit = &now
		}
	})
}
