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
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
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
	for _, c := range all {
		if c.Applied == nil || !c.Applied.Automatic {
			continue
		}
		in := autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitWaiting}
		if c.Applied.InGit != nil {
			in = *c.Applied.InGit
		}
		if in.State == autoscalingv1alpha1.InGitNotNeeded || in.State == autoscalingv1alpha1.InGitClosed {
			continue
		}
		// The end of an earlier try can have got lost, and an approval opens it later.
		at := slices.IndexFunc(all, func(o autoscalingv1alpha1.ChangeRecord) bool {
			if in.Change != "" && o.ID == in.Change {
				return true
			}
			// After the undo, somebody can want the same values again.
			again := c.Applied.Phase == autoscalingv1alpha1.AppliedUndone && c.Applied.Since != nil && o.CreatedAt.After(c.Applied.Since.Time)
			return !again && hasPullRequestOf(&o, &c)
		})
		row.record, row.open = c, nil
		if at >= 0 && all[at].State == provider.StateOpen && all[at].PRNumber != 0 {
			row.open = &all[at]
		}
		later := in.TryAt != nil && f.Now().Before(in.TryAt.Time)
		switch {
		case takenBack(&c):
			// Only the wait of a close that failed counts here.
			if row.open != nil && (!later || in.State != autoscalingv1alpha1.InGitOpened) || in.State == autoscalingv1alpha1.InGitWaitingForApproval {
				due = append(due, row)
			}
		case in.State == autoscalingv1alpha1.InGitOpened:
		case row.open != nil:
			due = append(due, row)
		case !later && !c.Applied.Over && c.State == provider.StateMerged && c.MergedAt != nil && tried(&c):
			due = append(due, row)
		}
	}
	return due
}

// tried tells whether pods have shown that the values of c are good. An agent of an earlier version
// doesn't say when the first one did, so all of them have to have been watched until the end.
// With no pods at all nothing has shown it either.
func tried(c *autoscalingv1alpha1.ChangeRecord) bool {
	return c.Applied.TriedAt != nil || c.Applied.Phase == autoscalingv1alpha1.AppliedDone && c.Applied.Wanted > 0
}

// takenBack tells whether the agent takes back the values of c, or has done that.
func takenBack(c *autoscalingv1alpha1.ChangeRecord) bool {
	return c.Applied.Phase == autoscalingv1alpha1.AppliedUndone || c.Applied.Phase == autoscalingv1alpha1.AppliedUndoing
}

// hasPullRequestOf tells whether o is an open pull request with what c has.
func hasPullRequestOf(o, c *autoscalingv1alpha1.ChangeRecord) bool {
	return c.MergedAt != nil && o.Applied == nil && o.PRNumber != 0 && o.State == provider.StateOpen && !o.CreatedAt.Before(c.MergedAt) &&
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
	switch in := r.record.Applied.InGit; {
	case takenBack(&r.record) && r.open != nil:
		return f.closeInGit(ctx, r)
	case r.open != nil:
		return f.noteInGit(ctx, r, autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitOpened, Change: r.open.ID})
	case in != nil && in.State == autoscalingv1alpha1.InGitWaitingForApproval:
		return f.settleApproval(ctx, r)
	}
	id, asked, err := f.writeLive(ctx, r.record.ID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	out := autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitOpened, Change: id}
	var none *NotLiveError
	switch {
	case errors.As(err, &none) && none.Final:
		out = autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitNotNeeded, Message: err.Error()}
	case err != nil:
		out = autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitWaiting, Message: err.Error(), TryAt: f.nextInGit(r.record.MergedAt)}
	case asked:
		out.State, out.TryAt = autoscalingv1alpha1.InGitWaitingForApproval, f.nextInGit(r.record.MergedAt)
	}
	return f.noteInGit(ctx, r, out)
}

// nextInGit is when Git is asked again for what has been so since this time.
func (f *Fleet) nextInGit(since *metav1.Time) *metav1.Time {
	now := f.Now()
	wait := inGitFirst
	if since != nil {
		wait = min(max(wait, now.Sub(since.Time)/2), inGitMost)
	}
	return &metav1.Time{Time: now.Add(wait)}
}

// settleApproval looks after a pull request that needs an approval. Nobody is asked any more for the
// values of a change that was undone.
func (f *Fleet) settleApproval(ctx context.Context, r inGitRow) error {
	out := *r.record.Applied.InGit
	undone := takenBack(&r.record)
	if undone {
		err := approval.GiveUp(ctx, f.DB, out.Change, func(pgx.Tx, *approval.Request, bool) (*approval.Unusable, error) {
			return &approval.Unusable{State: approval.Ended, Message: "The change was undone"}, nil
		})
		if err != nil {
			return err
		}
	}
	found, err := approval.Of(ctx, f.DB, []string{out.Change})
	if err != nil {
		return err
	}
	asked := found[out.Change]
	switch {
	case asked != nil && (asked.Open() || asked.State == approval.Used && f.Now().Before(asked.ExpiresAt)):
		if undone {
			return nil
		}
		out.TryAt = f.nextInGit(nil)
	case undone:
		out = autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitNotNeeded, Message: "The change was undone before it got into Git"}
	case asked != nil && asked.State == approval.Rejected:
		out = autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitNotNeeded, Message: "Somebody rejected it"}
	default:
		out = autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitWaiting, Message: "The request for an approval ended"}
	}
	return f.noteInGit(ctx, r, out)
}

// closeInGit closes the pull request of a change that was undone. Its values weren't good.
func (f *Fleet) closeInGit(ctx context.Context, r inGitRow) error {
	out := autoscalingv1alpha1.AppliedInGit{State: autoscalingv1alpha1.InGitOpened, Change: r.open.ID}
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
		req, err := w.Prepare(ctx, f.Log)
		if err != nil {
			return err
		}
		gp := w.Atelier.Spec.GitProvider
		repository, err := provider.NormalizeRepository(string(gp.Type), gp.BaseURL, w.Tailoring.Spec.WriteBack.Repository)
		if err != nil {
			return err
		}
		var pr *provider.PullRequest
		same, edited := true, false
		err = run.git.Read(ctx, func() error {
			p, err := w.Engine.GitProvider(ctx, w.Atelier)
			if err != nil {
				return err
			}
			if pr, err = p.GetPullRequest(ctx, repository, open.PRNumber); err != nil || pr.State != provider.StateOpen {
				return err
			}
			if same, err = provider.SamePullRequest(ctx, p, open.PRUrl, pr); err != nil || !same {
				return err
			}
			if edited, err = writeback.Edited(ctx, p, req, pr, open.Written); err != nil || edited {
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
		if !same {
			out.State, out.Message = autoscalingv1alpha1.InGitNotNeeded, "The "+name+" is in another repository by now, so it stays open"
			return nil
		}
		if edited {
			out.State, out.Message = autoscalingv1alpha1.InGitNotNeeded, "Somebody has changed the values in the "+name+", so it stays open"
			return nil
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
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		out.State, out.Message, out.TryAt = autoscalingv1alpha1.InGitOpened, "It couldn't be closed yet: "+err.Error(), f.nextInGit(r.record.Applied.Since)
		return errors.Join(err, f.noteInGit(ctx, r, out))
	}
	return f.noteInGit(ctx, r, out)
}

// noteInGit keeps what became of the pull request with the change.
func (f *Fleet) noteInGit(ctx context.Context, r inGitRow, now autoscalingv1alpha1.AppliedInGit) error {
	results := NewStore(f.DB, r.cluster, nil, f.Own)
	results.record = f.recorder(r.home, nil)
	return results.UpdateStatus(ctx, r.NamespacedName, func(t *autoscalingv1alpha1.Tailoring) {
		c := engine.AppliedChange(&t.Status, r.record.ID)
		// Another server can have been faster.
		if c != nil && equality.Semantic.DeepEqual(c.Applied.InGit, r.record.Applied.InGit) {
			c.Applied.InGit = &now
		}
	})
}
