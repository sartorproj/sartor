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
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/service"
)

const (
	// lowPercent is how much too low an open pull request has to be at least to be closed, unless
	// smaller changes are written too.
	lowPercent = 10

	// applyAgain is when what somebody approved is tried again.
	applyAgain      = time.Minute
	approvedAtOnce  = 4
	approvedPerPass = 20

	// renewAgain is when an analysis is asked for again whose request has former policies.
	renewAgain = time.Minute
)

// gate is what a policy that requires an approval makes of a write.
type gate struct {
	engine.Begun
	// approval is what has to be used before the write, or nil when none is required.
	approval *approval.Request
	// stop is why nothing is written now, or nil.
	stop *engine.NotAllowedError
}

func (g *gitLog) configured() bool { return g.fleet.People != nil && g.fleet.People.Configured() }

// gate proposes the write of req. When a policy requires an approval for it, req gets the values
// that somebody has approved, or a request for one is made. Every write goes through here.
func (g *gitLog) gate(
	ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, req *writeback.Request, correction bool, atelier *autoscalingv1alpha1.Atelier,
) (out gate, err error) {
	workload := history.In(g.home, req.Workload)
	matching, override, err := policies.Locked(ctx, tx, policies.Workload(workload))
	if err != nil {
		return out, err
	}
	terms, rules := policies.ApprovalFor(matching), policies.RulesOf(matching, override)
	minChange := engine.MinChangePercent(atelier)
	closeLow := max(min(minChange, lowPercent), 1)
	if correction {
		if terms != nil {
			out.stop = &engine.NotAllowedError{CloseLow: closeLow, Blocked: engine.Blocked{
				Reason: engine.ReasonWaitingForApproval, Message: "A policy requires an approval before the open pull request is corrected",
			}}
		}
		return out, nil
	}

	old, err := history.ProposalIn(ctx, tx, g.job)
	if err != nil {
		return out, err
	}
	var last *approval.Request
	if old != nil {
		if last, err = approval.Last(ctx, tx, old.ID); err != nil {
			return out, err
		}
	}
	change := history.Change{Workload: workload, Tailoring: nameOf(t), TailoringCluster: g.home}
	propose := func() error {
		change.Record = engine.ProposedChange(t, *req, g.fleet.Now())
		change.ID, out.Unfinished, err = history.Propose(ctx, tx, g.job, change, req.Repository, req.Branch)
		out.ChangeID = change.ID
		return err
	}
	end := func(message string) error {
		if last == nil || !last.Open() {
			return nil
		}
		return last.End(ctx, tx, approval.Unusable{State: approval.Ended, Message: message})
	}
	if terms == nil {
		if err := end("No policy requires an approval for this workload any more"); err != nil {
			return out, err
		}
		return out, propose()
	}

	change.Held = true
	if !rules.Equal(g.rules) {
		return out, policiesChanged()
	}
	by := actor.From(ctx)
	if by.Kind == actor.System && by.Origin == "" && old != nil && old.Held {
		change.RequestedBy = old.RequestedBy
	}
	compared := *req
	if g.approved && last != nil {
		compared.Updates = last.Content.Updates // The last analysis can have others.
	}
	low := writeback.OpenTooLow(compared, closeLow)
	if !low {
		closeLow = 0
	}
	content, err := approval.ContentOf(workload, &compared, rules, !low)
	if err != nil {
		return out, err
	}

	usable := last != nil && (last.Open() || last.State == approval.Used && !old.Held)
	if usable && last.Content.SamePlace(content) && last.Content.Rules.Equal(rules) && (g.approved || last.Content.Close(content, minChange)) {
		*req = last.Content.Fill(*req)
		if last.State == approval.Pending && !g.approved {
			asking, err := approval.RequestersOf(ctx, tx, by, rules.Override)
			if err != nil {
				return out, err
			}
			if err := last.Join(ctx, tx, asking); err != nil {
				return out, err
			}
		}
		if err := propose(); err != nil {
			return out, err
		}
		if last.State != approval.Pending && g.configured() {
			out.approval = last
			return out, nil
		}
		out.stop = g.waiting(closeLow)
		return out, nil
	}
	if g.approved {
		out.stop = refuse(engine.ReasonPullRequestFound, "The workload, its pull request or its policies changed after the approval", 0)
		return out, g.giveUp(ctx, tx, end, out.stop.Message)
	}

	if o := req.Change; o != nil && o.State == provider.StateOpen && !low && req.InOpen(minChange) {
		out.stop = refuse(engine.ReasonPullRequestCurrent, "Recommendations calculated. The open "+provider.WordingFor(req.Provider).Name+" has about these values already", 0)
		return out, g.giveUp(ctx, tx, end, "The open pull request has about these values already")
	}
	rejected, err := approval.RecentlyRejected(ctx, tx, content, minChange, engine.Cooldown(atelier))
	if err != nil {
		return out, err
	}
	if rejected != nil {
		out.stop = refuse(engine.ReasonRejected, fmt.Sprintf("Recommendations calculated but nothing written to Git: %s rejected about the same values: %s",
			rejected.DecidedBy.Name, rejected.Comment), closeLow)
		return out, g.giveUp(ctx, tx, end, "Somebody has rejected about the same values before")
	}
	asking, err := approval.RequestersOf(ctx, tx, by, rules.Override)
	if err != nil {
		return out, err
	}
	if usable {
		asking = last.And(asking)
		why := "Sartor calculated other values"
		if !last.Content.Rules.Equal(rules) {
			why = "The policies or the override of the workload changed"
		} else if !last.Content.SamePlace(content) {
			why = "The workload, its file or its pull request changed"
		}
		if err := end(why); err != nil {
			return out, err
		}
	}
	if err := propose(); err != nil {
		return out, err
	}
	if _, err := approval.Ask(ctx, tx, &change, content, asking, *terms); err != nil {
		return out, err
	}
	out.stop = g.waiting(closeLow)
	return out, nil
}

func refuse(reason, message string, closeLow int32) *engine.NotAllowedError {
	return &engine.NotAllowedError{Blocked: engine.Blocked{Reason: reason, Message: message}, CloseLow: closeLow}
}

func policiesChanged() error {
	return foundError{refuse(engine.ReasonPullRequestFound,
		"Recommendations calculated but nothing written to Git yet: the policies have just changed. The next analysis takes them into account", 0)}
}

// waiting says that the proposal waits for a decision.
func (g *gitLog) waiting(closeLow int32) *engine.NotAllowedError {
	reason, wait := engine.ReasonWaitingForApproval, history.WaitApproval
	message := "Recommendations calculated but nothing written to Git: a policy requires that somebody approves the change first"
	if !g.configured() {
		reason, wait = engine.ReasonSignInRequired, history.WaitSignIn
		message = "Recommendations calculated but nothing written to Git: a policy requires an approval, and nobody can approve anything, because sign-in is turned off"
	}
	g.wait = &history.Wait{Code: wait, Message: message}
	return refuse(reason, message, closeLow)
}

func (g *gitLog) giveUp(ctx context.Context, tx pgx.Tx, end func(string) error, message string) error {
	if err := end(message); err != nil {
		return err
	}
	return history.Withdraw(ctx, tx, g.job, message)
}

// stopped returns the reason why nothing is written. Before the open pull request is closed, Git
// has to be allowed to be asked.
func (g *gitLog) stopped(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, req writeback.Request, begun engine.Begun, stop *engine.NotAllowedError, unavailable string,
) error {
	if stop.CloseLow == 0 {
		return stop
	}
	until, err := g.pause.Until(ctx)
	if err != nil {
		return err
	}
	if unavailable != "" || g.fleet.Now().Before(until) || !writeback.OpenTooLow(req, stop.CloseLow) {
		stop.CloseLow = 0
		return stop
	}
	if err := g.compare(ctx, t, req, begun); err != nil {
		g.wait = nil
		return err
	}
	return stop
}

// use uses the approval r in the transaction that lets the write begin. Everything that it depends on
// is checked there once more.
func (g *gitLog) use(ctx context.Context, t *autoscalingv1alpha1.Tailoring, req writeback.Request, r *approval.Request) error {
	var stop error
	err := g.results.inTx(ctx, func(tx pgx.Tx) error {
		stop = nil
		matching, override, err := policies.Locked(ctx, tx, policies.Workload(r.Content.Workload))
		if err != nil {
			return err
		}
		terms := policies.ApprovalFor(matching)
		if terms == nil || !policies.RulesOf(matching, override).Equal(r.Content.Rules) {
			return policiesChanged()
		}
		now, err := approval.Last(ctx, tx, r.ChangeID)
		if err != nil {
			return err
		}
		if now == nil || now.ID != r.ID || now.State != approval.Approved && now.State != approval.Used {
			return foundError{refuse(engine.ReasonPullRequestFound, "Recommendations calculated but nothing written to Git yet: the approval has just ended", 0)}
		}
		if !g.configured() {
			stop = g.waiting(0)
			return nil
		}
		err = now.Check(ctx, tx, g.fleet.People)
		var unusable *approval.Unusable
		if !errors.As(err, &unusable) {
			return cmp.Or(err, now.Use(ctx, tx, g.job))
		}
		if now.Open() {
			if err := now.End(ctx, tx, *unusable); err != nil {
				return err
			}
		}
		change := history.Change{ID: now.ChangeID, Workload: now.Content.Workload, Record: engine.ProposedChange(t, req, g.fleet.Now())}
		if _, err := approval.Ask(ctx, tx, &change, now.Content, now.Requesters, *terms); err != nil {
			return err
		}
		waiting := g.waiting(0)
		waiting.Message += ". " + unusable.Message
		stop = waiting
		return nil
	})
	return cmp.Or(err, stop)
}

// closed tells whether the open pull request was closed since Begin.
func (g *gitLog) closed() bool {
	return g.tailoring != nil && g.prState == autoscalingv1alpha1.PRStateOpen && g.tailoring.Status.PRState == autoscalingv1alpha1.PRStateClosed
}

// request returns the last request for the proposal of the job, or nil.
func (g *gitLog) request(ctx context.Context, tx pgx.Tx) (*approval.Request, *history.Proposal, error) {
	p, err := history.ProposalIn(ctx, tx, g.job)
	if err != nil || p == nil {
		return nil, nil, err
	}
	r, err := approval.Last(ctx, tx, p.ID)
	return r, p, err
}

// postpone says what the proposal waits for, unless somebody has decided about it meanwhile.
func (g *gitLog) postpone(ctx context.Context, tx pgx.Tx) error {
	if g.wait.Code == history.WaitApproval {
		if r, _, err := g.request(ctx, tx); err != nil || r == nil || r.State != approval.Pending {
			return err
		}
	}
	return history.Postpone(ctx, tx, g.job, *g.wait)
}

// finish ends the proposal after it was written. What was approved belongs to the change of the
// pull request then.
func (g *gitLog) finish(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring) error {
	r, p, err := g.request(ctx, tx)
	if err != nil {
		return err
	}
	if r != nil {
		for i, c := range t.Status.Changes {
			if c.PRNumber != t.Status.PRNumber || c.PRUrl != t.Status.PRUrl {
				continue
			}
			if id := history.ChangesOf(t, g.home)[i].ID; id != p.ID {
				if err := approval.Moved(ctx, tx, p.ID, id); err != nil {
					return err
				}
			}
			break
		}
	}
	return history.Finish(ctx, tx, g.job)
}

// endRequest ends the open request of the proposal after an analysis that wrote nothing for this
// reason. It returns true when both stay, because the reason goes away on its own or somebody
// asked for the change.
func (g *gitLog) endRequest(ctx context.Context, tx pgx.Tx, why metav1.Condition) (kept bool, err error) {
	r, _, err := g.request(ctx, tx)
	if err != nil || r == nil || !r.Open() {
		return false, err
	}
	soon := []string{"CooldownActive", engine.ReasonPodsDisagree}
	if !r.None() {
		soon = append(soon, "BelowThreshold", engine.ReasonWriteBackSkipped)
	}
	if slices.Contains(soon, why.Reason) && r.Content.Rules.Equal(g.rules) {
		return true, nil
	}
	return false, r.End(ctx, tx, approval.Unusable{State: approval.Ended, Message: why.Message})
}

// applyApproved applies what somebody has approved in the clusters that this server can analyze.
func (f *Fleet) applyApproved(ctx context.Context) error {
	ready, err := f.ready(ctx)
	if err != nil || len(ready) == 0 {
		return err
	}
	due, err := approval.Claim(ctx, f.DB, ready, applyAgain, approvedPerPass)
	if err != nil {
		return err
	}
	slots := make(chan struct{}, approvedAtOnce)
	var running sync.WaitGroup
	for _, d := range due {
		slots <- struct{}{}
		running.Go(func() {
			defer func() { <-slots }()
			err := f.apply(ctx, d)
			var refused *engine.NotAllowedError
			if err != nil && ctx.Err() == nil && !errors.As(err, &refused) {
				f.Log.Error(err, "Could not apply an approved change yet", "change", d.Change)
			}
		})
	}
	running.Wait()
	return nil
}

// apply writes the approved values of d, and not what an analysis found since.
func (f *Fleet) apply(ctx context.Context, d approval.Due) error {
	_, key, err := parseKey(d.Key)
	if err != nil {
		return err
	}
	ctx = actor.Into(ctx, d.RequestedBy)
	log := f.Log.WithValues("cluster", d.Cluster, "namespace", key.Namespace, "name", key.Name)
	return f.withAnalysis(ctx, d.Cluster, key, true, func(ctx context.Context, run *analysis, w *service.Writing) error {
		req, err := w.Prepare(ctx, log)
		if service.Blocks(err) {
			why := &approval.Unusable{State: approval.Ended, Message: err.Error()}
			return approval.GiveUp(actor.Into(ctx, actor.From(context.Background())), f.DB, d.Change,
				func(pgx.Tx, *approval.Request, bool) (*approval.Unusable, error) { return why, nil })
		}
		if err != nil {
			return err
		}
		run.git.approved = true
		result, err := w.Engine.ApplyToGit(ctx, w.Tailoring, w.Atelier, &req)
		if err != nil {
			return err
		}
		log.Info("Applied an approved change", "change", d.Change, "outcome", result.Outcome)
		return w.Save(ctx, key, func(t *autoscalingv1alpha1.Tailoring) { w.Engine.RecordWritten(t, req, result) })
	})
}

// renewed is what renewRequests has done.
type renewed struct {
	// rules stands for all policies and overrides when no request had former ones.
	rules string
	asked map[string]time.Time
}

// renewRequests lets the workloads be analyzed whose open requests have former policies, so that
// they get new ones.
func (f *Fleet) renewRequests(ctx context.Context) error {
	var rules string
	err := f.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&rules) }, `SELECT concat_ws(' ',
		(SELECT concat_ws(' ', count(*), sum(revision), max(updated_at)) FROM policies),
		(SELECT concat_ws(' ', count(*), sum(revision), max(updated_at)) FROM workload_overrides))`)
	if err != nil || rules == f.renewed.rules {
		return err
	}
	stale, err := approval.Stale(ctx, f.DB)
	if err != nil {
		return err
	}
	if len(stale) == 0 {
		f.renewed = renewed{rules: rules}
		return nil
	}
	asked := map[string]time.Time{}
	var errs []error
	for _, d := range stale {
		if at, ok := f.renewed.asked[d.Change]; ok && time.Since(at) < renewAgain {
			asked[d.Change] = at
			continue
		}
		asked[d.Change] = time.Now()
		home, key, err := parseKey(d.Key)
		if err == nil {
			err = NewStore(f.DB, home, nil, f.Own).UpdateStatus(ctx, key, func(t *autoscalingv1alpha1.Tailoring) {
				t.Status.NextAnalysisTime = &metav1.Time{Time: f.Now()}
			})
		}
		if err == nil {
			_, err = f.DB.Exec(ctx, "UPDATE jobs SET run_at = now() WHERE kind = $1 AND key = $2 AND run_at > now()", d.Kind, d.Key)
		}
		err = client.IgnoreNotFound(err)
		errs = append(errs, err)
	}
	f.renewed.asked = asked
	return errors.Join(errs...)
}
