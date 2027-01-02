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
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/meta"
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
	// applyAgain is when what somebody approved is tried again.
	applyAgain = time.Minute
	// approvedAtOnce and approvedPerPass are for each cluster.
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
	// unknown is a request of which it isn't known what it changes in Git, or nil. Nothing else
	// has happened then.
	unknown *unknownWrite
}

// unknownWrite is a write whose edits have to be found out.
type unknownWrite struct {
	digest string
	req    writeback.Request
	// closing is true when the open pull request is closed before.
	closing bool
}

// preview is what a write would change in Git.
type preview struct {
	digest string
	writeback.Previewed
	err error
}

// maxPreviews is how often one write asks Git what it would change, when that changes meanwhile.
const maxPreviews = 3

// pass is gate in a transaction of its own. In between, it finds out what would be written, because
// nobody may wait for Git in a transaction.
func (g *gitLog) pass(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, req *writeback.Request, correction bool, atelier *autoscalingv1alpha1.Atelier,
) (gate, error) {
	var known *preview
	for range maxPreviews + 1 {
		var out gate
		var filled writeback.Request
		err := g.results.inTx(ctx, func(tx pgx.Tx) (err error) {
			filled = *req
			out, err = g.gate(ctx, tx, t, &filled, correction, atelier, known)
			return err
		})
		if err != nil {
			return gate{}, err
		}
		u := out.unknown
		if u == nil {
			if out.stop != nil && known != nil && known.err == nil && req.KeepHigher && req.Raise == nil {
				out.stop.Compared, out.stop.Kept = true, known.Kept
			}
			if out.stop != nil {
				// Nothing is written, and these say whether the open pull request is too low.
				filled.NoShrink = req.NoShrink
			}
			*req = filled
			return out, nil
		}
		known = &preview{digest: u.digest}
		known.err = g.Read(ctx, func() error {
			p, err := engine.NewGitProvider(ctx, g.fleet.Kubernetes, atelier, g.fleet.Namespace, g.fleet.watchedGit(func() string { return g.pause.check }))
			if err != nil {
				return err
			}
			written, err := writeback.Preview(ctx, p, u.req, u.closing)
			if err == nil {
				known.Previewed = *written
			}
			return err
		})
		if err := ctx.Err(); err != nil {
			return gate{}, err
		}
	}
	return gate{}, foundError{refuse(engine.ReasonPullRequestFound,
		"Recommendations calculated but nothing written to Git yet: what would be written has just changed several times. The next analysis tries it again", 0)}
}

// gitAway tells whether err only means that Git can't be asked now.
func gitAway(err error) bool {
	var paused *engine.PausedError
	var limited *provider.RateLimitError
	return provider.Unavailable(err) || errors.As(err, &paused) || errors.As(err, &limited)
}

func (g *gitLog) configured() bool { return g.fleet.People != nil && g.fleet.People.Configured() }

// gate proposes the write of req. When a policy requires an approval for it, req gets the values
// that somebody has approved, or a request for one is made. Every write goes through here. known is
// what the write is known to change in Git, or nil.
func (g *gitLog) gate(
	ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, req *writeback.Request, correction bool, atelier *autoscalingv1alpha1.Atelier,
	known *preview,
) (gate, error) {
	workload := history.In(g.home, req.Workload)
	matching, override, err := policies.Locked(ctx, tx, policies.Workload(workload))
	if err != nil {
		return gate{}, err
	}
	if req.Trigger != nil && policies.ApprovalFor(matching, override, false) != nil {
		// Requests for approval don't show the trigger, and one for other values stays as it is.
		// The analysis didn't know the policy yet, otherwise it wouldn't be here.
		return gate{}, g.policiesChanged()
	}
	p := proposal{
		gitLog: g, tx: tx, t: t, req: req, known: known, terms: policies.ApprovalFor(matching, override, req.Agent != nil), rules: policies.RulesOf(matching, override),
		matching: matching, override: override,
		change:    history.Change{Workload: workload, Tailoring: nameOf(t), TailoringCluster: g.home},
		minChange: engine.MinChangePercent(atelier), cooldown: engine.Cooldown(atelier),
	}
	p.closeLow = engine.CloseLowPercent(atelier)
	if correction {
		if p.terms == nil {
			return gate{}, nil
		}
		if !p.rules.Equal(g.rules) {
			// The analysis didn't know that somebody has to be asked for higher values.
			return gate{}, g.policiesChanged()
		}
		return gate{stop: refuse(engine.ReasonWaitingForApproval, "A policy requires an approval before the open pull request is corrected", p.closeLow)}, nil
	}

	if p.old, err = history.ProposalIn(ctx, tx, g.job); err != nil {
		return gate{}, err
	}
	if p.old != nil {
		if p.last, err = approval.Last(ctx, tx, p.old.ID); err != nil {
			return gate{}, err
		}
	}
	if p.old != nil && p.usable() && askedFor(p.old) {
		req.MinChangePercent = 0
	}
	if p.terms == nil && p.approved {
		// These would be the values of the last analysis, and it can be incomplete.
		return gate{}, g.policiesChanged()
	}
	if p.terms == nil {
		if err := p.end(ctx, "No policy requires an approval for this workload any more"); err != nil {
			return gate{}, err
		}
		return p.propose(ctx, nil)
	}
	if !p.rules.Equal(g.rules) {
		return gate{}, g.policiesChanged()
	}
	return p.withApproval(ctx)
}

// proposal is a write that is proposed in tx.
type proposal struct {
	*gitLog
	tx     pgx.Tx
	t      *autoscalingv1alpha1.Tailoring
	req    *writeback.Request
	known  *preview
	change history.Change
	// terms and rules are those in force. Without terms, nobody has to approve.
	terms *policies.Approval
	rules policies.Rules
	// matching and override are what they come from.
	matching []policies.Policy
	override *policies.Override
	// old is the last proposal of the job, and last the last request for it. Both can be nil.
	old  *history.Proposal
	last *approval.Request
	// Values that differ by less than minChange percent are about the same. An open pull request is
	// closed when it is too low by closeLow percent, or never when that is zero.
	minChange, closeLow int32
	cooldown            time.Duration
	// automatic is true when Sartor itself approves the change. It never does that for what a
	// person asked for.
	automatic bool
}

// propose saves the change. before is its record from an earlier time, or nil.
func (p *proposal) propose(ctx context.Context, before *autoscalingv1alpha1.ChangeRecord) (out gate, err error) {
	req := *p.req
	if p.terms != nil && p.known != nil && p.known.err == nil {
		req.Updates = p.known.Updates
	}
	p.change.Record = engine.ProposedChange(p.t, req, p.fleet.Now())
	if p.agent {
		engine.KeepKills(&p.change.Record, before)
		out.Proposed = &p.change.Record
	}
	p.change.ID, out.Unfinished, err = history.Propose(ctx, p.tx, p.job, p.change, p.req.Repository, p.req.Branch)
	out.ChangeID = p.change.ID
	return out, err
}

// end ends the last request if it is open.
func (p *proposal) end(ctx context.Context, message string) error {
	if p.last == nil || !p.last.Open() {
		return nil
	}
	return p.last.End(ctx, p.tx, approval.Unusable{State: approval.Ended, Message: message})
}

// giveUp ends the last request and the proposal, because of stop.
func (p *proposal) giveUp(ctx context.Context, stop *engine.NotAllowedError, message string) (gate, error) {
	if err := p.end(ctx, message); err != nil {
		return gate{}, err
	}
	return gate{stop: stop}, history.Withdraw(ctx, p.tx, p.job, message)
}

// leaveGit withdraws a proposal that was for Git, which doesn't have it, when the agent applies the
// changes now.
func (p *proposal) leaveGit(ctx context.Context) error {
	if !p.agent || p.old == nil || p.old.Held || p.old.Record.Applied != nil {
		return nil
	}
	p.old, p.last = nil, nil
	return history.Withdraw(ctx, p.tx, p.job, "The agent of the cluster applies the changes now")
}

func (p *proposal) withApproval(ctx context.Context) (gate, error) {
	if err := p.leaveGit(ctx); err != nil {
		return gate{}, err
	}
	p.change.Held = true
	by := actor.From(ctx)
	p.automatic = approval.ByItself(by) && p.mayBeAutomatic()
	if approval.ByItself(by) && !p.automatic && p.old != nil && p.old.Held {
		p.change.RequestedBy = p.old.RequestedBy
	}
	content, low, fix, err := p.wanted(p.keepsFix(by))
	if err != nil {
		return gate{}, err
	}
	asking, err := p.requesters(ctx, by, &content)
	if err != nil {
		return gate{}, err
	}
	if p.agent && asking.Unknown && !p.approved && !p.terms.AllowSelf && !p.automatic {
		return gate{stop: p.requesterUnknown()}, nil // Others can have asked for it too.
	}
	// What somebody asked for before doesn't hold up what needs no approval.
	if fix || p.counts(content) && (!p.automatic || p.last.State != approval.Pending) {
		return p.again(ctx, asking)
	}
	if p.approved && p.agent && p.old != nil && !p.old.Held {
		return gate{}, &unconfirmedError{errors.New("the workload or its policies have changed since it was asked")}
	}
	if p.approved {
		message := cmp.Or(p.changed(content), "The change is another one") + " after the approval"
		return p.giveUp(ctx, refuse(engine.ReasonPullRequestFound, message, 0), message)
	}
	if o := p.req.Change; o != nil && o.State == provider.StateOpen && !low {
		current, unknown, err := p.current(content)
		if err != nil || unknown != nil {
			return gate{unknown: unknown}, err
		}
		if current {
			return p.giveUp(ctx, refuse(engine.ReasonPullRequestCurrent,
				"Recommendations calculated. The open "+provider.WordingFor(p.req.Provider).Name+" has about these values already", 0),
				"The open pull request has about these values already")
		}
	}
	return p.askUnlessHeldUp(ctx, content, asking)
}

// mayBeAutomatic tells whether Sartor itself can approve the change. What somebody asked for after a
// change was undone keeps waiting for a person, as long as Sartor applies nothing automatically.
func (p *proposal) mayBeAutomatic() bool {
	if !p.agent || !p.terms.Automatic {
		return false
	}
	waits := p.last != nil && p.last.State == approval.Pending && p.old != nil && askedFor(p.old)
	return !waits || !p.fleet.Now().Before(undoneUntil(&p.t.Status, p.cooldown))
}

func (p *proposal) askUnlessHeldUp(ctx context.Context, content approval.Content, asking approval.Requesters) (gate, error) {
	stop, message, err := p.holdUp(ctx, content)
	if err != nil {
		return gate{}, err
	}
	if stop != nil {
		return p.giveUp(ctx, stop, message)
	}
	return p.askFor(ctx, content, asking)
}

// current tells whether the open pull request has about the values of content already, or what has
// to be found out for that.
func (p *proposal) current(content approval.Content) (bool, *unknownWrite, error) {
	inOpen, keeps := p.req.InOpen(p.minChange), p.req.KeepHigher && p.req.Raise == nil
	if !keeps && (!inOpen || p.req.Raise == nil) {
		return inOpen, nil, nil
	}
	if unknown, err := p.changes(content); err != nil || unknown != nil {
		return false, unknown, err
	}
	if !inOpen && keeps && p.known.err == nil && len(p.known.Updates) > 0 {
		// It can't have the values that stay as they are in Git.
		rest := *p.req
		rest.Updates, rest.Autoscaler = p.known.Updates, p.known.Autoscaler
		inOpen = rest.InOpen(p.minChange)
	}
	// It still has to change while it lowers something in Git that isn't live yet.
	return inOpen && !p.known.SetsBack, nil, nil
}

// requesters returns who asks for content, and puts the edits into it that can be the cause.
func (p *proposal) requesters(ctx context.Context, by actor.Actor, content *approval.Content) (asking approval.Requesters, err error) {
	if content.Edits, err = policies.EditsOf(ctx, p.tx, policies.Workload(p.change.Workload), p.matching, p.override); err != nil {
		return asking, err
	}
	if p.agent {
		return approval.AgentRequestersOf(ctx, p.tx, by, content.Edits)
	}
	return approval.RequestersOf(ctx, p.tx, by, content.Edits)
}

// holdUp returns why nobody is asked for content now, also in short for the last request, or nil.
func (p *proposal) holdUp(ctx context.Context, content approval.Content) (*engine.NotAllowedError, string, error) {
	rejected, err := approval.RecentlyRejected(ctx, p.tx, content, p.minChange, p.cooldown)
	if err != nil {
		return nil, "", err
	}
	if rejected != nil {
		return refuse(engine.ReasonRejected, fmt.Sprintf("%s: %s rejected about the same values: %s", nothing(p.agent), rejected.DecidedBy.Name, rejected.Comment),
			p.closeLow), "Somebody has rejected about the same values before", nil
	}
	if !p.agent {
		return nil, "", nil
	}
	if until := undoneUntil(&p.t.Status, p.cooldown); p.automatic && p.fleet.Now().Before(until) {
		return refuse(reasonUndone, fmt.Sprintf("%s: a change was undone or failed, so none is applied automatically until %s. Somebody can still ask for it",
			nothing(true), until.UTC().Format("2006-01-02 15:04 UTC")), 0), "A change was undone or failed before", nil
	}
	// The values that count are only known when the agent is done.
	applied, err := appliedIn(ctx, p.run.objects(), p.req.Target.Namespace)
	if err != nil || !busy(applied, p.t, "") {
		return nil, "", err
	}
	return refuse(reasonEarlier, nothing(true)+" yet: the agent isn't done with the change before", 0),
		"The agent isn't done with the change before", nil
}

// undoneHold is how long nothing is applied automatically at least after a change was undone.
const undoneHold = 7 * 24 * time.Hour

// failedHold is that after the agent couldn't make an automatic one, and no pull request can have it.
const failedHold = 24 * time.Hour

const reasonUndone = "ChangeUndone"

// undoneUntil returns until when nothing is applied automatically because a change was undone or
// failed. The same would happen again and again otherwise.
func undoneUntil(s *autoscalingv1alpha1.TailoringStatus, cooldown time.Duration) (until time.Time) {
	for i := range s.Changes {
		a := s.Changes[i].Applied
		if a == nil || a.Since == nil {
			continue
		}
		hold := time.Duration(0)
		switch {
		case a.Phase == autoscalingv1alpha1.AppliedUndone, a.Phase == autoscalingv1alpha1.AppliedUndoing:
			hold = undoneHold
		case a.Phase == autoscalingv1alpha1.AppliedFailed && a.Automatic:
			hold = failedHold
		default:
			continue
		}
		if t := a.Since.Add(max(cooldown, hold)); t.After(until) {
			until = t
		}
	}
	return until
}

// askFor asks for content once it is known what would change in Git.
func (p *proposal) askFor(ctx context.Context, content approval.Content, asking approval.Requesters) (gate, error) {
	unknown, err := p.changes(content)
	if err != nil {
		return gate{}, err
	}
	switch {
	case unknown != nil:
		return gate{unknown: unknown}, nil
	case p.known.err != nil && p.closeLow > 0 && !gitAway(p.known.err):
		// Nobody can approve this, but nobody should merge the open pull request either.
		p.wait = p.waitFor(p.known.err)
		return gate{stop: refuse(engine.ReasonWriteBackFailed, "Recommendations calculated but nothing written to Git: "+p.known.err.Error(), p.closeLow)}, nil
	case p.known.err != nil:
		return gate{}, p.known.err
	}
	if p.needless() {
		return p.nothingToWrite(ctx, content)
	}
	content.Preview(p.known.Previewed)
	return p.ask(ctx, content, asking, cmp.Or(p.changed(content), "Sartor calculated other values"))
}

// otherRules is why values that were calculated before count no longer.
const otherRules = "The policies or the override of the workload changed"

// changed says what is different since the last request, apart from the values of content, or "".
func (p *proposal) changed(content approval.Content) string {
	switch {
	case !p.usable():
		return ""
	case !p.last.Content.Rules.Equal(p.rules):
		return otherRules
	}
	return p.last.Content.Moved(content)
}

// needless tells whether there is nothing to approve: Git has all values already, or only the open
// pull request hasn't, which is about to be closed. When it couldn't be closed before, it needs them.
func (p *proposal) needless() bool {
	return !p.agent && !slices.ContainsFunc(p.known.Edits, func(e writeback.FileEdit) bool {
		return !e.OpenPullRequest || engine.NotClosed(&p.t.Status)
	})
}

// replaces tells whether the approved change replaces an open pull request that could not be closed.
// While OOM kills can't be read, a known one doesn't count, which can be all that makes it too low.
func (p *proposal) replaces() bool {
	return p.approved && p.last != nil && p.last.Content.PullRequest == nil && engine.KillsUnread(p.t) &&
		meta.FindStatusCondition(p.t.Status.Conditions, engine.ConditionTypePRNeedsCheck) != nil
}

// nothingToWrite gives up because nobody has to approve what doesn't change anything.
func (p *proposal) nothingToWrite(ctx context.Context, content approval.Content) (gate, error) {
	if content.OnlyRaises {
		return p.giveUp(ctx, refuse(engine.ReasonPullRequestCurrent, NothingToRaise, p.closeLow), NothingToRaise)
	}
	if p.known.Small {
		return p.giveUp(ctx, refuse(engine.ReasonWriteBackSkipped, "Recommendations calculated"+engine.SmallText, p.closeLow), "Too little is left to change next to higher values in Git")
	}
	if len(p.known.Kept) > 0 {
		return p.giveUp(ctx, refuse(engine.ReasonWriteBackSkipped, "Recommendations calculated", p.closeLow), "Git has higher values than what is running, and they stay")
	}
	return p.giveUp(ctx, refuse(engine.ReasonWriteBackSkipped, "Recommendations calculated. Git has these values already", p.closeLow), "Git has these values already")
}

// changes makes sure that it is known what writing content changes in Git. Otherwise it returns
// what has to be found out.
func (p *proposal) changes(content approval.Content) (*unknownWrite, error) {
	if p.agent {
		// Nothing changes in Git.
		p.known = &preview{Previewed: writeback.Previewed{Updates: content.Updates, Body: content.Texts.Body}}
		return nil, nil
	}
	closing := p.closeLow > 0
	digest, err := approval.Content{Place: content.Place, Values: content.Values}.Digest()
	if err != nil {
		return nil, err
	}
	digest = fmt.Sprint(digest, " ", closing, " ", p.req.MinChangePercent)
	if p.known != nil && p.known.digest == digest {
		return nil, nil
	}
	return &unknownWrite{digest: digest, req: content.Fill(*p.req), closing: closing}, nil
}

// wanted returns what the write asks for, and whether the open pull request is too low for that,
// which closeLow says too afterwards. A fix that somebody asked for is kept while its place is the same.
func (p *proposal) wanted(fix bool) (content approval.Content, low, kept bool, err error) {
	limit, compared := p.closeLow, *p.req
	if p.approved && p.last != nil || fix {
		compared.Updates = p.last.Content.Updates // The last analysis can have others.
	}
	if low = writeback.OpenTooLow(compared, limit) || p.replaces(); !low {
		p.closeLow = 0
	}
	content, err = approval.ContentOf(p.change.Workload, &compared, p.rules, !low)
	if err == nil && fix && !p.last.Content.SamePlace(content) {
		// The workload or its pull request is another one by now, so the analysis counts.
		p.closeLow = limit
		return p.wanted(false)
	}
	return content, low, fix, err
}

// keepsFix tells whether an analysis finds a request for the fix of an alert. Somebody asked for
// that, so what is recommended by now doesn't take its place.
func (p *proposal) keepsFix(by actor.Actor) bool {
	return approval.ByItself(by) && !p.automatic && !p.approved && p.usable() && p.last.Content.OnlyRaises && p.last.Content.Rules.Equal(p.rules)
}

// usable tells whether the last request is open, or used by a write that is tried again.
func (p *proposal) usable() bool {
	return p.last != nil && (p.last.Open() || p.last.State == approval.Used && !p.old.Held)
}

// counts tells whether the last request is still for content.
func (p *proposal) counts(content approval.Content) bool {
	near := p.minChange
	if p.automatic && p.last != nil && p.last.Automatic() && p.last.State == approval.Approved {
		near = 0 // What the analysis holds back by now can be as little.
	}
	return p.usable() && p.last.Content.SamePlace(content) && p.last.Content.Rules.Equal(p.rules) &&
		(p.approved || p.last.Content.Close(content, near))
}

// again goes on with the last request and its values, unless they would change more in Git by now
// than it says.
func (p *proposal) again(ctx context.Context, asking approval.Requesters) (gate, error) {
	if p.last.State != approval.Pending {
		p.req.MinChangePercent = 0 // What was approved is written, however little it is.
	}
	unknown, err := p.changes(p.last.Content)
	if err != nil {
		return gate{}, err
	}
	switch {
	case unknown != nil:
		return gate{unknown: unknown}, nil
	case p.known.err != nil && (p.last.State != approval.Pending || p.closeLow == 0 && !gitAway(p.known.err)):
		return gate{}, p.known.err
	case p.known.err == nil && p.needless() && p.last.State == approval.Pending:
		return p.nothingToWrite(ctx, p.last.Content)
	case p.known.err == nil && writeback.NotCovered(p.last.Content.FileChanges, p.known.Edits) != nil:
		content := p.last.Content
		if content.OnlyRaises && content.FileChanges != nil && writeback.OtherFields(content.FileChanges, p.known.Edits) {
			// Its text doesn't name all of that. The alert offers a fix that does.
			return p.giveUp(ctx, refuse(engine.ReasonPullRequestFound, lowerInGit, p.closeLow), lowerInGit)
		}
		content.Preview(p.known.Previewed)
		why := "The files in Git changed, so it would write something else"
		if p.last.Content.FileChanges == nil { // It is from a version that didn't have them.
			why = "The request has no list of what changes in Git, which Sartor shows by now"
		}
		*p.req = content.Fill(*p.req)
		return p.ask(ctx, content, asking, why)
	}
	*p.req = p.last.Content.Fill(*p.req)
	if p.last.State == approval.Pending && !p.approved {
		if err := p.last.Join(ctx, p.tx, asking); err != nil {
			return gate{}, err
		}
	}
	var before *autoscalingv1alpha1.ChangeRecord
	if p.old != nil {
		before = &p.old.Record
	}
	out, err := p.propose(ctx, before)
	switch {
	case err != nil:
		return gate{}, err
	case p.last.State != approval.Pending && (p.configured() || p.last.Automatic()):
		out.approval = p.last
	default:
		out.stop = p.waiting(p.closeLow)
	}
	return out, nil
}

// lowerInGit is why a request for the fix of an alert ends that would raise more than it says.
const lowerInGit = "Git has lower values than when somebody asked for the fix, so it would change more than was shown"

// ask makes a new request, also for those who asked for the last one, which ends because of why.
func (p *proposal) ask(ctx context.Context, content approval.Content, asking approval.Requesters, why string) (gate, error) {
	if p.usable() {
		asking = p.last.And(asking)
		if err := p.end(ctx, why); err != nil {
			return gate{}, err
		}
	}
	if p.agent && asking.Unknown && !p.terms.AllowSelf && !p.automatic {
		return p.giveUp(ctx, p.requesterUnknown(), "Nobody knows who asked for the change")
	}
	out, err := p.propose(ctx, nil)
	if err != nil {
		return gate{}, err
	}
	r, err := approval.Ask(ctx, p.tx, &p.change, content, asking, *p.terms)
	if err != nil {
		return gate{}, err
	}
	if p.automatic {
		out.approval = r
		return out, r.ApproveItself(ctx, p.tx, applyAgain)
	}
	out.stop = p.waiting(p.closeLow)
	return out, nil
}

func refuse(reason, message string, closeLow int32) *engine.NotAllowedError {
	return &engine.NotAllowedError{Blocked: engine.Blocked{Reason: reason, Message: message}, CloseLow: closeLow}
}

func (g *gitLog) policiesChanged() error {
	return foundError{refuse(engine.ReasonPullRequestFound,
		nothing(g.agent)+" yet: the policies have just changed. The next analysis takes them into account", 0)}
}

// waiting says that the proposal waits for a decision.
func (g *gitLog) waiting(closeLow int32) *engine.NotAllowedError {
	reason, wait := engine.ReasonWaitingForApproval, history.WaitApproval
	message := nothing(g.agent) + ": a policy requires that somebody approves the change first"
	if g.agent {
		message = nothing(g.agent) + ": somebody has to approve the change first"
	}
	if !g.configured() {
		reason, wait = engine.ReasonSignInRequired, history.WaitSignIn
		message = nothing(g.agent) + ": a policy requires an approval, and nobody can approve anything, because sign-in is turned off"
	}
	g.wait = &history.Wait{Code: wait, Message: message}
	return refuse(reason, message, closeLow)
}

// stopped returns the reason why nothing is written. Before the open pull request is closed, Git
// has to be allowed to be asked. What was asked for is saved by then.
func (g *gitLog) stopped(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, req writeback.Request, begun engine.Begun, stop *engine.NotAllowedError, unavailable string,
) error {
	if stop.CloseLow == 0 || engine.KillsUnread(t) {
		stop.CloseLow = 0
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
	if err := g.endCooldown(ctx, t); err != nil {
		g.fleet.Log.Error(err, "Could not close a pull request whose values are too low yet", "pr", t.Status.PRUrl)
		stop.CloseLow = 0
	}
	return stop
}

// endCooldown saves that nothing waits for the cooldown any more, before the open pull request is
// closed. When the server is killed in between, nobody can tell later why it was closed.
func (g *gitLog) endCooldown(ctx context.Context, t *autoscalingv1alpha1.Tailoring) error {
	saved, err := g.results.Tailoring(ctx, client.ObjectKeyFromObject(t))
	if err != nil {
		return err
	}
	if saved.UID != t.UID || saved.ResourceVersion != t.ResourceVersion {
		return errors.New("another result was saved")
	}
	if saved.Status.LastPRUpdateTime == nil {
		return nil
	}
	saved.Status.LastPRUpdateTime = nil
	if err := g.results.saveOnce(ctx, saved, false); err != nil {
		return err
	}
	t.ResourceVersion = saved.ResourceVersion
	return nil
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
		terms := policies.ApprovalFor(matching, override, req.Agent != nil)
		if terms == nil || !policies.RulesOf(matching, override).Equal(r.Content.Rules) {
			return g.policiesChanged()
		}
		now, err := approval.Last(ctx, tx, r.ChangeID)
		if err != nil {
			return err
		}
		if now == nil || now.ID != r.ID || now.State != approval.Approved && now.State != approval.Used {
			return foundError{refuse(engine.ReasonPullRequestFound, nothing(g.agent)+" yet: the approval has just ended", 0)}
		}
		if !now.Automatic() && !g.configured() {
			stop = g.waiting(0)
			return nil
		}
		if now.TooUnknown() {
			stop = g.requesterUnknown()
			return g.endAsked(ctx, tx, now, approval.Unusable{State: approval.Ended, Message: "Nobody knows who asked for the change"})
		}
		err = now.Check(ctx, tx, g.fleet.People)
		if err == nil && now.Automatic() && now.State == approval.Approved && meta.IsStatusConditionFalse(t.Status.Conditions, engine.ConditionTypeAnalyzed) {
			err = &approval.Unusable{State: approval.Ended, Message: "the last analysis failed"}
		}
		var unusable *approval.Unusable
		if !errors.As(err, &unusable) {
			g.using = now
			return cmp.Or(err, now.Use(ctx, tx, g.job))
		}
		if g.agent && now.State == approval.Used {
			stop = &unconfirmedError{unusable}
			return nil
		}
		if now.Open() {
			if err := now.End(ctx, tx, *unusable); err != nil {
				return err
			}
		}
		if now.Automatic() {
			stop = refuse(engine.ReasonPullRequestFound, nothing(g.agent)+" yet: "+unusable.Message+". The next analysis tries it again", 0)
			return history.Withdraw(ctx, tx, g.job, unusable.Message)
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

// endAsked ends the request r and its proposal.
func (g *gitLog) endAsked(ctx context.Context, tx pgx.Tx, r *approval.Request, why approval.Unusable) error {
	if r.Open() {
		if err := r.End(ctx, tx, why); err != nil {
			return err
		}
	}
	return history.Withdraw(ctx, tx, g.job, why.Message)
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
// pull request then, and the id of the proposal leads there.
func (g *gitLog) finish(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring) error {
	r, p, err := g.request(ctx, tx)
	if err != nil || p == nil {
		return err
	}
	into := p.ID
	if !g.agent {
		// A status that has lost the id of its change would name one that isn't saved.
		if err := history.Recognize(ctx, tx, t, g.home); err != nil {
			return err
		}
		for _, c := range history.ChangesOf(t, g.home) {
			if c.Record.PRNumber == t.Status.PRNumber && c.Record.PRUrl == t.Status.PRUrl {
				into = c.ID
				break
			}
		}
	}
	if r != nil && into != p.ID {
		if err := approval.Moved(ctx, tx, p.ID, into); err != nil {
			return err
		}
	}
	return history.Finish(ctx, tx, g.job, into)
}

// askedFor tells whether somebody asked for the change, which counts however little it is.
func askedFor(p *history.Proposal) bool {
	return p.RequestedBy != nil && !approval.ByItself(*p.RequestedBy)
}

// endRequest ends the open request of the proposal after an analysis that wrote nothing for this
// reason. It returns true when both stay, because the reason goes away on its own or somebody
// asked for the change. An approval whose write failed stays like an open request, so that the
// write is tried again.
func (g *gitLog) endRequest(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, why metav1.Condition) (kept bool, err error) {
	r, p, err := g.request(ctx, tx)
	if err != nil || r == nil || !r.Open() && (r.State != approval.Used || p.Held) {
		return false, err
	}
	if r.Open() && why.Reason == "CooldownActive" && t.Status.PRState == autoscalingv1alpha1.PRStateOpen && r.Content.PullRequest == nil &&
		meta.FindStatusCondition(t.Status.Conditions, engine.ConditionTypePRNeedsCheck) == nil {
		// It would have replaced the open pull request, which could not be closed.
		return false, r.End(ctx, tx, approval.Unusable{State: approval.Ended, Message: "The values in the open pull request aren't too low any more"})
	}
	soon := []string{"CooldownActive", engine.ReasonPodsDisagree, engine.ReasonSignalsUnavailable}
	if askedFor(p) {
		soon = append(soon, "BelowThreshold", engine.ReasonWriteBackSkipped)
	}
	if r.Open() && r.Automatic() {
		soon = nil // Nobody has looked at it, so it counts only while each analysis still says so.
	}
	message := why.Message
	if slices.Contains(soon, why.Reason) {
		if r.Content.Rules.Equal(g.rules) {
			return true, nil
		}
		message = otherRules
	}
	if !r.Open() {
		return false, nil
	}
	return false, r.End(ctx, tx, approval.Unusable{State: approval.Ended, Message: message})
}

// applyApproved applies what somebody has approved in the clusters that this server can analyze.
func (f *Fleet) applyApproved(ctx context.Context, l *lanes) error {
	ready, err := f.ready(ctx)
	for _, id := range ready {
		l.begin(ctx, "apply the approved changes", strconv.FormatInt(id, 10), func(ctx context.Context) error { return f.applyIn(ctx, id) })
	}
	return err
}

func (f *Fleet) applyIn(ctx context.Context, cluster int64) error {
	due, err := approval.Claim(ctx, f.DB, []int64{cluster}, applyAgain, approvedPerPass)
	if err != nil || len(due) == 0 {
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
	return f.withAnalysis(ctx, d.Cluster, key, writeOptions{write: true}, func(ctx context.Context, run *analysis, w *service.Writing) error {
		req, err := run.prepareApproved(ctx, w, d.Change, log)
		if service.Blocks(err) {
			why := &approval.Unusable{State: approval.Ended, Message: err.Error()}
			return approval.GiveUp(actor.Into(ctx, actor.From(context.Background())), f.DB, d.Change,
				func(pgx.Tx, *approval.Request, bool) (*approval.Unusable, error) { return why, nil })
		}
		if err != nil {
			return err
		}
		if asked, err := approval.Of(ctx, f.DB, []string{d.Change}); err != nil {
			return err
		} else if r := asked[d.Change]; r != nil && r.Content.OnlyRaises {
			// A fix is for what the workload had then, which can be newer than the last analysis.
			if req.Live, err = w.Engine.LiveNow(ctx, w.Tailoring, log); err != nil {
				return err
			}
		}
		run.git.approved = true
		result, err := w.Engine.ApplyToGit(ctx, w.Tailoring, w.Atelier, &req)
		if err != nil {
			return err
		}
		log.Info("Applied an approved change", "change", d.Change, "outcome", result.Outcome)
		if req.Raise != nil && result.PR == nil {
			return run.results.inTx(ctx, func(tx pgx.Tx) error { return history.Withdraw(ctx, tx, run.git.job, NothingToRaise) })
		}
		return w.Save(ctx, key, func(t *autoscalingv1alpha1.Tailoring) { w.Engine.RecordWritten(t, req, result) })
	})
}

// NothingToRaise is why a fix that somebody approved was given up.
const NothingToRaise = "Git has these values already, or higher ones"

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
