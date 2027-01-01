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

package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/gitops/owner"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// TriggerWant is what should happen with the trigger that lets KEDA scale on
// the forecast.
type TriggerWant int

const (
	// TriggerNothing leaves Git alone; Reason says why.
	TriggerNothing TriggerWant = iota
	// TriggerAdd makes sure Git has the trigger whenever the forecast can be used.
	TriggerAdd
	// TriggerKeep makes sure Git keeps it, and changes it when it has it, but
	// doesn't add it where it never was.
	TriggerKeep
	// TriggerRemove takes it out of Git, with the fallback Sartor wrote.
	TriggerRemove
)

// TriggerWish is what a server wants in Git about the trigger, from what it
// knows about the forecast, the agent and the live ScaledObject.
type TriggerWish struct {
	Want         TriggerWant
	ScaledObject string
	// URL is where KEDA reads the forecast. Empty with Keep leaves it alone.
	URL string
	// Address is that of the agent, or empty when it doesn't answer KEDA.
	Address     string
	MinReplicas int32
	// LiveHas and LiveOnly are of the ScaledObject in the cluster.
	LiveHas, LiveOnly bool
	// NoFallback is true for a KEDA that may scale to a fallback too early, and
	// DropFallback for one that surely does.
	NoFallback, DropFallback bool
	// FallbackProblem says why the trigger can't be next to a fallback, with NoFallback.
	FallbackProblem string
	// LiveFallback is whether the ScaledObject in the cluster has any fallback.
	LiveFallback bool
	// TooOld is set when the trigger has to go because of FallbackProblem, and Because
	// says why it has to go although the mode is write.
	TooOld  bool
	Because string
	// Reason and Message are set with Nothing.
	Reason, Message string
	// What the pull request text says, from the last check of the forecast.
	LeadMinutes                        int32
	ErrorPercent, ExtraPodHoursPercent *float64
	BadMinutesBefore, BadMinutesAfter  int32
	PodHoursBefore, PodHoursAfter      float64
}

// ForecastTriggerFunc returns the wish for t. mode is the decided mode of t,
// or "" for another Tailoring, whose mode the function resolves itself.
type ForecastTriggerFunc func(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, mode autoscalingv1alpha1.ForecastMode,
) (*TriggerWish, error)

// TriggerSeen is what the cluster and the agent say about a trigger.
type TriggerSeen struct {
	// Has is whether the ScaledObject has it, and URL its address.
	Has bool
	URL string
	// Fallback is the number of pods of its fallback, nil without one.
	Fallback *int32
	// LastReadAt is when KEDA last read it, at most 5 minutes late.
	LastReadAt *time.Time
}

// ReasonKedaTooOld is for a trigger that can't be next to the fallback of a ScaledObject.
const ReasonKedaTooOld = "KedaTooOld"

// ReasonNeedsApproval is for a trigger that isn't written because a policy requires approvals,
// or because the agent applies the changes of the workload, which somebody always has to approve.
const ReasonNeedsApproval = "NeedsApproval"

// Reasons for a trigger that has to go.
const (
	ReasonRemovalProposed = "RemovalProposed"
	ReasonNotDeployed     = "NotDeployed"
)

// triggerReadWithin is how long KEDA may take to read a trigger for the first time.
const triggerReadWithin = 10 * time.Minute

// urgentWait is how long Sartor waits after somebody closed a change that can't wait for
// the cooldown.
const urgentWait = 24 * time.Hour

// followTrigger notes what came of the trigger in c, a merged change. newer are the
// changes after c.
func (e *Engine) followTrigger(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *autoscalingv1alpha1.ChangeRecord,
	newer []autoscalingv1alpha1.ChangeRecord, logger logr.Logger,
) {
	trigger, now := c.Trigger, e.Clock()
	removed := trigger.Action == autoscalingv1alpha1.ChangeTriggerRemoved
	if e.TriggerSeen == nil || trigger.Result == autoscalingv1alpha1.ChangeTriggerRead ||
		removed && trigger.Result == autoscalingv1alpha1.ChangeTriggerApplied {
		return
	}
	if slices.ContainsFunc(newer, func(n autoscalingv1alpha1.ChangeRecord) bool {
		return n.State == provider.StateMerged && n.Trigger != nil && SameTarget(n.Target, c.Target)
	}) {
		return // What is in the cluster comes from the newer one.
	}
	seen, err := e.TriggerSeen(ctx, t, trigger.ScaledObject)
	if err != nil {
		logger.Error(err, "Could not read what came of the forecast trigger", "pr", c.PRUrl)
		return
	}
	applied := !seen.Has
	if !removed {
		applied = seen.Has && seen.URL == trigger.URL
		if want := trigger.FallbackReplicas; want != nil {
			live := int32(0)
			if seen.Fallback != nil {
				live = *seen.Fallback
			}
			applied = applied && live == *want
		}
	}
	if applied && trigger.AppliedAt == nil {
		trigger.AppliedAt = &metav1.Time{Time: now}
		if c.OnlyTrigger() {
			c.RolledOutAt = trigger.AppliedAt.DeepCopy()
		}
	}
	// KEDA only reads a new trigger once it is there. It may have read an old one
	// until the change was applied.
	since := c.CreatedAt.Time
	if trigger.Action == autoscalingv1alpha1.ChangeTriggerUpdated && trigger.AppliedAt != nil {
		since = trigger.AppliedAt.Time
	} else if c.MergedAt != nil {
		since = c.MergedAt.Time
	}
	switch {
	case !applied:
		trigger.Result = autoscalingv1alpha1.ChangeTriggerNotApplied
	case removed:
		trigger.Result = autoscalingv1alpha1.ChangeTriggerApplied
	case seen.LastReadAt != nil && seen.LastReadAt.After(since):
		trigger.Result = autoscalingv1alpha1.ChangeTriggerRead
	case now.Sub(trigger.AppliedAt.Time) >= triggerReadWithin:
		trigger.Result = autoscalingv1alpha1.ChangeTriggerNotRead
	default:
		trigger.Result = autoscalingv1alpha1.ChangeTriggerApplied
	}
}

// leavesTriggerAlone returns why nothing is written to Git for t, or "".
func (e *Engine) leavesTriggerAlone(t *autoscalingv1alpha1.Tailoring) (reason, message string) {
	switch {
	case !e.EnableGitWriteBack:
		return "WriteBackOff", "Write-back to Git is turned off, so the trigger isn't changed"
	case t.Spec.Paused:
		return reasonPaused, "The Tailoring is paused, so the trigger stays as it is"
	case e.blocked() != nil:
		return e.blocked().Reason, e.blocked().Message
	case t.Status.Ignored:
		return ReasonIgnored, "The last " + PullRequestWording(&t.Status).Name +
			" was closed with the " + SartorIgnoreLabel + " label, so the trigger isn't changed"
	}
	return "", ""
}

// holdsTrigger returns why a change of the trigger that Git needs isn't written now, or "".
// With an urgent change, the message begins with what somebody has to do now.
func (e *Engine) holdsTrigger(t *autoscalingv1alpha1.Tailoring, urgent bool) (reason, message string) {
	danger := ""
	if urgent {
		danger = "Take the fallback of the ScaledObject out of Git by hand now, or update KEDA to 2.17 or newer: an older one is in use, " +
			"and it scales to the fallback as soon as the agent doesn't answer once, however much load there is. "
	}
	switch {
	case e.agent() != nil:
		return ReasonNeedsApproval, danger + "The agent applies the changes of this workload without Git, so Sartor doesn't add, change or take out " +
			"the trigger or its fallback. Do it in Git by hand"
	case e.decided != nil && e.decided.NeedsApproval:
		// A request for approval shows only requests, limits and scaling targets.
		return ReasonNeedsApproval, danger + "A policy requires an approval for changes of this workload, and Sartor can't ask for one " +
			"for the trigger yet. So it doesn't add, change or take out the trigger or its fallback. Do it in Git by hand, or " +
			"leave the workload out of the policy"
	case KillsUnread(t):
		return ReasonSignalsUnavailable, danger + "The OOM kills could not be read, so nothing new is written to Git until they can be read again"
	}
	return "", ""
}

// forecastTriggerStep is the step after carryOut: it writes only the trigger,
// in its own commit and through writeToGit, so approvals see it like every
// other write to Git. Without a hook it does nothing and reads no Git.
func (e *Engine) forecastTriggerStep(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, logger logr.Logger,
) {
	if e.ForecastTrigger == nil {
		return
	}
	rec := t.Status.ForecastTrigger
	setReason := func(reason, message string) {
		if rec == nil {
			return
		}
		rec.Reason, rec.Message = reason, message
	}
	if reason, message := e.leavesTriggerAlone(t); reason != "" {
		setReason(reason, message)
		return
	}
	wish, err := e.ForecastTrigger(ctx, t, e.decidedForecast())
	if err != nil {
		logger.Error(err, "Could not decide about the forecast trigger")
		return
	}
	if wish == nil {
		return
	}
	if wish.Want == TriggerNothing {
		// Without a record there is nothing to explain, and none is created:
		// workloads that never had the trigger keep their status as it was.
		if rec != nil {
			if wish.ScaledObject != "" {
				rec.ScaledObject = wish.ScaledObject
			}
			setReason(wish.Reason, wish.Message)
		}
		return
	}
	if wish.ScaledObject == "" {
		return
	}
	wish = new(*wish) // What the others with the same file need changes it.
	rec = e.triggerRecord(t, wish)

	req, err := e.triggerRequest(ctx, t, c, logger)
	if err != nil {
		setReason(writer.ReasonNotEditable, err.Error())
		return
	}
	others, ok := e.withTheSameFile(ctx, t, c, req, wish, setReason, logger)
	if !ok {
		return
	}
	base, open, hasOpen, ok := e.readTriggers(ctx, t, c, req, wish, setReason, logger)
	if !ok {
		return
	}
	if !others.wrote(base) {
		adoptFallback(rec, wish, base)
	}
	if e.handRemoved(t, c, wish, rec, &others, base, open, hasOpen, setReason) {
		return
	}
	if others.problem != "" && wish.Want != TriggerRemove && !mayStay(wish, rec, &others, base, open, setReason) {
		return
	}
	notNextToAFallback(req, wish, rec, &others, base, open)
	if wish.Want == TriggerRemove {
		values := req.TriggerPlace(autoscalingv1alpha1.AutoscalerKindScaledObject, wish.ScaledObject).IsHelmValues()
		if wish.Because == "" && others.wanted && (base.Found || open.Found) {
			if base.Found && !values && wish.DropFallback && (ownFallback(rec, base) || others.wrote(base)) {
				// The others can be paused, and KEDA here scales to the fallback.
				wish.Want, wish.URL = TriggerKeep, base.URL
				e.keepTrigger(ctx, t, c, req, wish, rec, &others, base, open, hasOpen, setReason, logger)
				return
			}
			setReason(writer.ReasonSharedFile, "The file "+req.AutoscalerPath()+" is also for "+others.wanting()+
				", where autoscaling.forecast is still write. Sartor takes the trigger out when nobody wants it any more")
			return
		}
		e.removeTrigger(ctx, t, c, req, wish, rec, &others, base, open, hasOpen, setReason, logger)
		return
	}
	e.keepTrigger(ctx, t, c, req, wish, rec, &others, base, open, hasOpen, setReason, logger)
	if others.problem != "" {
		setReason(writer.ReasonSharedFile, others.problem)
	}
}

// notNextToAFallback makes wish take the trigger out when an old KEDA would scale to a
// fallback that isn't Sartor's.
func notNextToAFallback(
	req writeback.Request, wish *TriggerWish, rec *autoscalingv1alpha1.ForecastTrigger, others *sameFile,
	base, open writer.TriggerState,
) {
	if wish.Want == TriggerRemove || !wish.DropFallback {
		return
	}
	values := req.TriggerPlace(autoscalingv1alpha1.AutoscalerKindScaledObject, wish.ScaledObject).IsHelmValues()
	foreign := func(state writer.TriggerState) bool {
		return state.Found && (state.HasFallback && !ownFallback(rec, state) && !others.wrote(state) || values && wish.LiveFallback)
	}
	if foreign(base) || foreign(open) {
		wish.Want, wish.TooOld, wish.Because = TriggerRemove, true, wish.FallbackProblem
	}
}

// mayStay decides about a trigger that isn't right for everybody with the same file. One
// that is in the base branch stays, because an agent can be away for a while, unless
// another namespace gets this forecast with it. It returns false when there is no trigger.
func mayStay(
	wish *TriggerWish, rec *autoscalingv1alpha1.ForecastTrigger, others *sameFile,
	base, open writer.TriggerState, setReason func(reason, message string),
) bool {
	switch {
	case !base.Found && !open.Found:
		rec.State, rec.PRNumber, rec.PRUrl = "", 0, ""
		setReason(writer.ReasonSharedFile, others.problem)
		return false
	case others.foreign || !base.Found:
		wish.Want, wish.Because = TriggerRemove, others.problem
	default:
		wish.Want, wish.URL = TriggerKeep, base.URL
	}
	return true
}

// adoptFallback takes the fallback as Sartor's when the record of it was lost, and it
// looks exactly like the one Sartor writes.
func adoptFallback(rec *autoscalingv1alpha1.ForecastTrigger, wish *TriggerWish, base writer.TriggerState) {
	if rec.State == "" && rec.FallbackReplicas == nil && base.Found && base.Only && base.Fallback != nil &&
		*base.Fallback == fallbackPods(wish) {
		rec.FallbackReplicas = base.Fallback
	}
}

// fallbackPods is at least 1. KEDA would accept 0, and take the workload down with it.
func fallbackPods(wish *TriggerWish) int32 { return max(wish.MinReplicas, 1) }

// triggerRecord returns the record of t, creating it and following a renamed
// ScaledObject.
func (e *Engine) triggerRecord(t *autoscalingv1alpha1.Tailoring, wish *TriggerWish) *autoscalingv1alpha1.ForecastTrigger {
	rec := t.Status.ForecastTrigger
	if rec == nil {
		rec = &autoscalingv1alpha1.ForecastTrigger{}
		t.Status.ForecastTrigger = rec
	}
	if wish.ScaledObject != "" && rec.ScaledObject != "" && rec.ScaledObject != wish.ScaledObject {
		rec.FallbackReplicas, rec.ReplacedFallbackReplicas = nil, nil // They are of the old ScaledObject.
	}
	rec.ScaledObject = wish.ScaledObject
	return rec
}

// triggerRequest builds the request of a write that only changes the trigger.
func (e *Engine) triggerRequest(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, logger logr.Logger,
) (writeback.Request, error) {
	if decided := e.decided; e.agent() != nil {
		// The trigger is only in Git, also when the agent applies the requests and limits.
		git := *decided
		git.Agent = nil
		e.decided = &git
		defer func() { e.decided = decided }()
	}
	req, _, err := e.PrepareWriteBack(ctx, t, c.atelier, c.view.Current, logger)
	if err != nil {
		return req, err
	}
	req.Updates, req.Autoscaler, req.Body, req.Title, req.CommitMessage = nil, nil, "", "", ""
	req.KeepHigher = false // This compares no values, so it knows nothing about those that stay.
	return req, nil
}

// readTriggers reads the trigger on the base branch and on the branch of the
// open pull request, through GitLog.Read. ok is false when the step ends here.
func (e *Engine) readTriggers(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, req writeback.Request,
	wish *TriggerWish,
	setReason func(reason, message string), logger logr.Logger,
) (base, open writer.TriggerState, hasOpen, ok bool) {
	read := func(ref string) error {
		run := func() error {
			p, err := e.GitProvider(ctx, c.atelier)
			if err != nil {
				return err
			}
			state, rerr := writeback.ReadTriggerAt(ctx, p, req, ref,
				autoscalingv1alpha1.AutoscalerKindScaledObject, wish.ScaledObject, agentlink.ForecastTrigger)
			if ref == req.BaseBranch {
				base = state
			} else {
				open = state
			}
			return rerr
		}
		if e.GitLog != nil {
			return e.GitLog.Read(ctx, run)
		}
		return run()
	}
	fail := func(err error, ref string) bool {
		var why *writer.TargetsError
		var paused *PausedError
		switch {
		case errors.As(err, &paused):
			setReason("GitPaused", err.Error())
		case errors.As(err, &why):
			setReason(why.Reason, fmt.Sprintf("%s: %s", req.AutoscalerPath(), why.Message))
		default:
			logger.Error(err, "Could not read the trigger in Git", "branch", ref)
			setReason("GitUnavailable", err.Error())
		}
		return false
	}
	// The open pull request is read first. If it is merged in between, the base
	// branch then has the trigger, and it doesn't look as if somebody removed it.
	if ref := openBranch(t, c.atelier); ref != "" {
		hasOpen = true
		if err := read(ref); err != nil {
			rec := t.Status.ForecastTrigger
			proposed := rec != nil && rec.State == autoscalingv1alpha1.ForecastTriggerProposed && rec.PRNumber == t.Status.PRNumber
			var why *writer.TargetsError
			if proposed || !errors.As(err, &why) || (why.Reason != writer.ReasonAutoscalerNotInGit &&
				why.Reason != writer.ReasonListNotInFile) {
				// A proposed trigger was in this file, so the branch or the file is
				// gone. That doesn't say that somebody took the trigger out.
				return base, open, hasOpen, fail(err, ref)
			}
			// The branch has no ScaledObject to change in, or no triggers:
			// the trigger isn't there, and a write says why in full.
			open = writer.TriggerState{Only: true}
		}
	}
	if err := read(req.BaseBranch); err != nil {
		return base, open, hasOpen, fail(err, req.BaseBranch)
	}
	return base, open, hasOpen, true
}

// handRemoved reports whether the trigger was taken out by hand, and ends the
// step then. It stays out until the mode goes through off or show, which
// deletes the record. A proposed trigger whose pull request was closed is
// only left alone until the cooldown is over. The cluster can still have the
// trigger, until the change is applied.
func (e *Engine) handRemoved(
	t *autoscalingv1alpha1.Tailoring, c *collected, wish *TriggerWish,
	rec *autoscalingv1alpha1.ForecastTrigger, others *sameFile, base, open writer.TriggerState, hasOpen bool,
	setReason func(reason, message string),
) bool {
	if wish.Want == TriggerRemove || base.Found || open.Found {
		return false
	}
	if others.foreign && rec.State != autoscalingv1alpha1.ForecastTriggerRemoved {
		return false // Sartor takes it out itself then, maybe for another cluster.
	}
	if wish.NoFallback && base.HasFallback && !ownFallback(rec, base) && rec.State == autoscalingv1alpha1.ForecastTriggerInGit {
		rec.State = "" // The same, for an old KEDA next to somebody's fallback.
		return false
	}
	explain := func() bool {
		message := "The trigger was taken out of Git. Sartor doesn't add it " +
			"again until autoscaling.forecast goes through off or show and back to write"
		if len(others.users) > 0 {
			message += ", in every cluster and namespace that uses the file"
		}
		if base.HasFallback && base.Only {
			message += ". The fallback is still there. Take it out too, because KEDA 2.17 and newer refuse a " +
				"ScaledObject with a fallback when all its triggers are for cpu or memory"
		}
		setReason("RemovedByHand", message)
		return true
	}
	removed := func() bool {
		rec.State = autoscalingv1alpha1.ForecastTriggerRemoved
		rec.PRNumber, rec.PRUrl = 0, ""
		return explain()
	}
	switch {
	case rec.State == autoscalingv1alpha1.ForecastTriggerRemoved:
		return removed()
	case rec.State == autoscalingv1alpha1.ForecastTriggerInGit:
		return removed()
	case rec.State == autoscalingv1alpha1.ForecastTriggerProposed && rec.PRNumber != 0:
		if e.closedLately(t, c, rec, false, setReason) {
			return true
		}
		// A merged one that the cluster had too was taken out since then.
		// Another open pull request, for example with new sizes, says nothing about that.
		current := t.Status.PRNumber == rec.PRNumber
		merged := current && t.Status.PRState == autoscalingv1alpha1.PRStateMerged ||
			slices.ContainsFunc(t.Status.Changes, func(c autoscalingv1alpha1.ChangeRecord) bool {
				return c.PRNumber == rec.PRNumber && c.State == provider.StateMerged && SameTarget(c.Target, new(t.TargetIdentity()))
			})
		if hasOpen && current || merged && wish.LiveHas {
			return removed()
		}
	}
	return others.takenOut() && explain()
}

// closedLately reports whether the pull request with the last change of the trigger was
// closed, and the cooldown isn't over. An urgent change comes back after at most a day.
func (e *Engine) closedLately(
	t *autoscalingv1alpha1.Tailoring, c *collected, rec *autoscalingv1alpha1.ForecastTrigger, urgent bool,
	setReason func(reason, message string),
) bool {
	if rec.PRNumber == 0 || t.Status.PRNumber != rec.PRNumber ||
		t.Status.PRState != autoscalingv1alpha1.PRStateClosed || e.checkCooldownPeriod(t, c.atelier) {
		return false
	}
	when := "after the cooldown"
	if urgent {
		if last := t.Status.LastPRUpdateTime; last == nil || e.Clock().Sub(last.Time) >= urgentWait {
			return false
		}
		when = "a day after the last one, or after the cooldown if that is shorter, because KEDA before 2.17 " +
			"scales to the fallback when the agent doesn't answer once"
	}
	setReason("PullRequestClosed", fmt.Sprintf("%s was closed without merging. Sartor proposes the change of the trigger again %s",
		PullRequestWording(&t.Status).Numbered(rec.PRNumber), when))
	return true
}

// removeTrigger takes the trigger out. When it is gone from the base branch, the record
// goes too. Until then it knows Sartor's fallback, and which pull request takes it out.
func (e *Engine) removeTrigger(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, req writeback.Request,
	wish *TriggerWish, rec *autoscalingv1alpha1.ForecastTrigger, others *sameFile,
	base, open writer.TriggerState, hasOpen bool, setReason func(reason, message string), logger logr.Logger,
) {
	change := func(state writer.TriggerState) writer.TriggerChange {
		return writer.TriggerChange{RemoveFallback: ownFallback(rec, state) || others.wrote(state)}
	}
	ours := rec.State == "" && rec.PRNumber != 0 && rec.PRNumber == t.Status.PRNumber
	proposed := func() {
		setReason(ReasonRemovalProposed, "The open "+PullRequestWording(&t.Status).Numbered(t.Status.PRNumber)+
			" takes the trigger out")
	}
	switch {
	case wish.TooOld:
		setReason(ReasonKedaTooOld, wish.Because)
	case wish.Because != "":
		setReason(writer.ReasonSharedFile, wish.Because)
	}
	switch {
	case hasOpen && open.Found:
		if e.writeTrigger(ctx, t, c, req, wish, change(open), open, true, setReason, logger) && wish.Because == "" {
			proposed()
			if !base.Found {
				t.Status.ForecastTrigger = nil
			}
		}
	case base.Found && hasOpen && wish.Because != "":
		// The reason says it already. The open one is the one that takes it out, or an older one.
	case base.Found && hasOpen && (ours || removes(t)):
		proposed()
	case base.Found && hasOpen:
		setReason("OpenPullRequest", "The open "+PullRequestWording(&t.Status).Name+" doesn't have the trigger, "+
			"so taking it out of the base branch would not work through it. Sartor does it after it is merged or closed")
	case base.Found && ours && e.closedLately(t, c, rec, urgentRemoval(wish, change(base)), setReason):
	case base.Found:
		if e.writeTrigger(ctx, t, c, req, wish, change(base), base, false, setReason, logger) &&
			t.Status.ForecastTrigger != nil && wish.Because == "" {
			proposed()
		}
	case wish.LiveHas && wish.Because == "":
		*rec = autoscalingv1alpha1.ForecastTrigger{ScaledObject: wish.ScaledObject}
		setReason(ReasonNotDeployed, "Git doesn't have the trigger any more, but the ScaledObject in the cluster still does. "+
			"It goes when the change is deployed")
	default:
		t.Status.ForecastTrigger = nil // So that it can be added again later.
	}
}

// removes reports whether the current pull request of t takes the trigger out.
func removes(t *autoscalingv1alpha1.Tailoring) bool {
	return slices.ContainsFunc(t.Status.Changes, func(c autoscalingv1alpha1.ChangeRecord) bool {
		return c.PRNumber == t.Status.PRNumber && c.Trigger != nil && c.Trigger.Action == autoscalingv1alpha1.ChangeTriggerRemoved &&
			SameTarget(c.Target, new(t.TargetIdentity()))
	})
}

func urgentRemoval(wish *TriggerWish, change writer.TriggerChange) bool {
	return wish.TooOld || wish.DropFallback && change.RemoveFallback
}

// keepTrigger makes sure Git has the trigger with the right address, and the
// fallback Sartor wrote. With Keep it never adds one where there never was one.
func (e *Engine) keepTrigger(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, req writeback.Request,
	wish *TriggerWish, rec *autoscalingv1alpha1.ForecastTrigger, others *sameFile,
	base, open writer.TriggerState, hasOpen bool, setReason func(reason, message string), logger logr.Logger,
) {
	if wish.URL == "" && wish.DropFallback {
		// Without an answer, an old KEDA scales to the fallback, so that has to go now.
		wish.URL = cmp.Or(open.URL, base.URL)
	}
	if wish.Want == TriggerKeep && wish.URL == "" {
		// The agent has no address (yet): leave Git alone, only follow it.
		switch {
		case base.Found:
			e.recordFromState(t, wish, rec, base, false)
		case open.Found:
			e.recordFromState(t, wish, rec, open, true)
		case wish.LiveHas:
			rec.Reason, rec.Message = "", "" // It comes from another file.
		}
		return
	}
	if wish.Want == TriggerKeep && !base.Found && !open.Found {
		if wish.LiveHas {
			rec.URL, rec.Reason, rec.Message = wish.URL, "", "" // It comes from another file.
		}
		return
	}
	if hasOpen && !open.Found && base.Found {
		// The branch is behind the base branch about the trigger. Writing it
		// there again would conflict when the pull request is merged, so wait
		// until it is merged or closed.
		setReason("OpenPullRequest", "The open "+PullRequestWording(&t.Status).Name+" doesn't have the trigger "+
			"that the base branch has. Sartor leaves it alone until that "+PullRequestWording(&t.Status).Name+" is merged or closed")
		return
	}

	state, onOpen := base, false
	switch {
	case hasOpen && open.Found:
		state, onOpen = open, true
	case hasOpen && !base.Found:
		state, onOpen = open, true
	}
	if !state.Found && state.HasFallback && wish.NoFallback && (!wish.DropFallback || !ownFallback(rec, state)) {
		setReason(ReasonKedaTooOld, wish.FallbackProblem)
		return
	}
	change, needed := desiredChange(req, wish, rec, others, state)
	if !needed {
		e.recordFromState(t, wish, rec, state, onOpen)
		return
	}
	// A fallback that an old KEDA scales to can't wait long, and not because of a pull
	// request that was about something else.
	urgent := change.RemoveFallback
	if (!urgent || rec.FallbackReplicas == nil) && e.closedLately(t, c, rec, urgent, setReason) {
		return
	}
	e.writeTrigger(ctx, t, c, req, wish, change, state, onOpen, setReason, logger)
}

// desiredChange returns what the file needs so that it has the trigger from
// wish: the address, and Sartor's fallback while the other triggers are cpu
// or memory and KEDA is new enough. Somebody else's fallback, and one that was taken
// out, stay.
func desiredChange(
	req writeback.Request, wish *TriggerWish, rec *autoscalingv1alpha1.ForecastTrigger, others *sameFile,
	state writer.TriggerState,
) (writer.TriggerChange, bool) {
	change := writer.TriggerChange{URL: wish.URL}
	ours := ownFallback(rec, state)
	if !req.TriggerPlace(autoscalingv1alpha1.AutoscalerKindScaledObject, wish.ScaledObject).IsHelmValues() {
		switch {
		case ours && !state.Only, wish.DropFallback && (ours || others.wrote(state)):
			// The one that wrote it can be paused or off, and leave it there.
			change.RemoveFallback = true
		case ours && *state.Fallback != fallbackPods(wish):
			change.Fallback = new(fallbackPods(wish))
		case !state.HasFallback && state.Only && (!state.Found || rec.FallbackReplicas == nil) && !wish.NoFallback:
			change.Fallback = new(fallbackPods(wish))
		}
	}
	needed := !state.Found || state.URL != wish.URL || change.Fallback != nil || change.RemoveFallback
	return change, needed
}

// ownFallback reports whether the fallback in the file is the one Sartor wrote.
func ownFallback(rec *autoscalingv1alpha1.ForecastTrigger, state writer.TriggerState) bool {
	is := func(pods *int32) bool { return pods != nil && *state.Fallback == *pods }
	return rec != nil && state.Fallback != nil && (is(rec.FallbackReplicas) || is(rec.ReplacedFallbackReplicas))
}

// recordFromState follows what Git has, without a write.
func (e *Engine) recordFromState(
	t *autoscalingv1alpha1.Tailoring, wish *TriggerWish, rec *autoscalingv1alpha1.ForecastTrigger,
	state writer.TriggerState, onOpen bool,
) {
	rec.ScaledObject = wish.ScaledObject
	if wish.URL != "" {
		rec.URL = wish.URL
	}
	if onOpen {
		rec.State = autoscalingv1alpha1.ForecastTriggerProposed
		rec.PRNumber, rec.PRUrl = t.Status.PRNumber, t.Status.PRUrl
	} else {
		rec.State = autoscalingv1alpha1.ForecastTriggerInGit
		rec.PRNumber, rec.PRUrl = 0, ""
	}
	switch {
	case ownFallback(rec, state):
		rec.FallbackReplicas = state.Fallback
		if !onOpen {
			rec.ReplacedFallbackReplicas = nil
		}
	case state.Fallback != nil:
		rec.FallbackReplicas, rec.ReplacedFallbackReplicas = nil, nil // Somebody else's fallback.
	case !onOpen:
		rec.ReplacedFallbackReplicas = nil
	}
	rec.Reason, rec.Message = "", ""
}

// writeTrigger writes the change through writeToGit, records the outcome, and reports
// whether that worked.
// state is what Git has, and onOpen says that the change goes into the open pull
// request.
func (e *Engine) writeTrigger(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, req writeback.Request,
	wish *TriggerWish, change writer.TriggerChange, state writer.TriggerState, onOpen bool,
	setReason func(reason, message string), logger logr.Logger,
) (ok bool) {
	if reason, message := e.holdsTrigger(t, urgentRemoval(wish, change)); reason != "" {
		rec := t.Status.ForecastTrigger
		if state.Found && !onOpen && rec.State == autoscalingv1alpha1.ForecastTriggerProposed {
			// Its pull request is merged. Without this, a trigger that somebody takes out by hand later comes back.
			rec.State, rec.PRNumber, rec.PRUrl = autoscalingv1alpha1.ForecastTriggerInGit, 0, ""
		}
		setReason(reason, message)
		return false
	}
	edit := triggerEdit(req, wish, change, state, owner.WriteBackWarnings(t.Status.GitOps))
	req.Trigger = edit
	result, err := e.applyTriggerToGit(ctx, t, c.atelier, req, onOpen)
	if err != nil {
		var refused *NotAllowedError
		switch {
		case errors.As(err, &refused):
			e.recordNotAllowed(t, err)
			setReason(refused.Reason, refused.Message)
		case errors.Is(err, writeback.ErrOtherTarget):
			setReason(ReasonOtherTargetPullRequest, err.Error())
		default:
			logger.Error(err, "Could not write the forecast trigger to Git")
			setReason("WriteFailed", err.Error())
		}
		return false
	}
	switch result.Outcome {
	case writeback.OutcomeCreated:
		e.RecordWriteBack(t, req, result)
	case writeback.OutcomeUpdated:
		if result.PR != nil {
			recordWrittenChange(&t.Status, req, result, e.Clock())
		}
	}
	if wish.Want == TriggerRemove {
		rec := t.Status.ForecastTrigger
		rec.State, rec.URL, rec.PRNumber, rec.PRUrl = "", "", 0, ""
		if wish.Because == "" {
			rec.Reason, rec.Message = "", ""
		}
		switch {
		case result.PR != nil:
			rec.PRNumber, rec.PRUrl = result.PR.Number, result.PR.URL
		case wish.Because == "":
			t.Status.ForecastTrigger = nil
		}
		return true
	}
	rec := e.triggerRecord(t, wish)
	if change.Fallback != nil && (!onOpen || rec.ReplacedFallbackReplicas == nil) && ownFallback(rec, state) {
		rec.ReplacedFallbackReplicas = state.Fallback
	}
	rec.URL = wish.URL
	switch {
	case change.RemoveFallback:
		if result.PR != nil && (!onOpen || rec.ReplacedFallbackReplicas == nil) {
			rec.ReplacedFallbackReplicas = state.Fallback // The base branch still has it.
		}
		rec.FallbackReplicas = nil
	case change.Fallback != nil:
		rec.FallbackReplicas = change.Fallback
	}
	switch {
	case result.Outcome == writeback.OutcomeCreated:
		rec.State = autoscalingv1alpha1.ForecastTriggerProposed
		rec.PRNumber, rec.PRUrl = result.PR.Number, result.PR.URL
	case onOpen && result.PR != nil:
		rec.State = autoscalingv1alpha1.ForecastTriggerProposed
		rec.PRNumber, rec.PRUrl = result.PR.Number, result.PR.URL
	case result.PR != nil:
		rec.State = autoscalingv1alpha1.ForecastTriggerProposed
		rec.PRNumber, rec.PRUrl = result.PR.Number, result.PR.URL
	default:
		rec.State = autoscalingv1alpha1.ForecastTriggerInGit
		rec.PRNumber, rec.PRUrl = 0, ""
	}
	rec.Reason, rec.Message = "", ""
	logger.Info("Wrote the forecast trigger to Git", "outcome", result.Outcome, "scaledObject", wish.ScaledObject)
	return true
}

// applyTriggerToGit is writeback.ApplyTrigger through writeToGit, like
// ApplyToGit for the requests.
func (e *Engine) applyTriggerToGit(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier,
	req writeback.Request, correction bool,
) (*writeback.Result, error) {
	return e.writeToGit(ctx, t, atelier, &req, correction, func(p provider.Provider, unfinished time.Time) (*writeback.Result, error) {
		if err := e.checkController(ctx, p, t, atelier, req); err != nil {
			return nil, err
		}
		if !unfinished.IsZero() {
			if lost, err := lostPullRequest(ctx, p, t, req, unfinished); lost != nil || err != nil {
				return lost, err
			}
		}
		return writeback.ApplyTrigger(ctx, p, req)
	})
}

// sameFile is about the other Tailorings whose ScaledObject is in the same place in
// Git, which are those for other clusters with the same files.
type sameFile struct {
	// users get the trigger with the file, also when they don't want it. wanted is whether
	// one of them wants it.
	users  []fileUser
	wanted bool
	// problem says why the trigger isn't right for all of them, and foreign is whether one
	// is in another namespace, which would get the forecast of this one.
	problem string
	foreign bool
}

type fileUser struct {
	target autoscalingv1alpha1.TargetIdentity
	wish   *TriggerWish
	record *autoscalingv1alpha1.ForecastTrigger
}

// name is how messages call it.
func (u fileUser) name() string {
	if u.target.Cluster != "" {
		return "the cluster " + u.target.Cluster
	}
	return u.target.String()
}

// withTheSameFile returns what the others want, and makes wish right for all of them. ok
// is false when the step ends here.
func (e *Engine) withTheSameFile(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, req writeback.Request, wish *TriggerWish,
	setReason func(reason, message string), logger logr.Logger,
) (others sameFile, ok bool) {
	other, err := e.sharesTargets(ctx, t, c.atelier, req, wish.ScaledObject)
	if err == nil {
		others, err = e.wishesForTheSameFile(ctx, t, c, req, wish.ScaledObject)
	}
	if err != nil {
		logger.Error(err, "Could not check what other workloads with the same file want")
		setReason("GitUnavailable", err.Error())
		return others, false
	}
	if wish.Want == TriggerRemove {
		return others, true
	}
	others.agree(req.AutoscalerPath(), t.TargetIdentity().Namespace, wish)
	if other != "" && others.problem == "" {
		others.problem = fmt.Sprintf(
			"%s has the triggers of %s too, which can have another address. Sartor doesn't change them together",
			req.AutoscalerPath(), other)
	}
	return others, true
}

func (e *Engine) wishesForTheSameFile(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, req writeback.Request, scaledObject string,
) (sameFile, error) {
	var out sameFile
	others, err := e.others(ctx, t)
	if err != nil {
		return out, err
	}
	for i := range others {
		o := &others[i]
		other, err := buildWriteBackRequest(o, c.atelier, "")
		if err != nil || other.Repository != req.Repository || other.BaseBranch != req.BaseBranch ||
			other.AutoscalerPath() != req.AutoscalerPath() || valuePath(&other) != valuePath(&req) {
			continue
		}
		wish, err := e.ForecastTrigger(ctx, o, "")
		if err != nil {
			return out, fmt.Errorf("the forecast of %s, which has the same file: %w", o.TargetIdentity(), err)
		}
		if wish == nil {
			wish = &TriggerWish{}
		}
		// Values are for each release, whatever its ScaledObject is called. A manifest is only
		// for the workload with the same name while its ScaledObject isn't known.
		same := valuePath(&req) != "" || wish.ScaledObject == scaledObject ||
			wish.ScaledObject == "" && o.TargetIdentity().Kind == t.TargetIdentity().Kind && other.Target.Name == req.Target.Name
		if !same {
			continue
		}
		out.users = append(out.users, fileUser{o.TargetIdentity(), wish, o.Status.ForecastTrigger})
		out.wanted = out.wanted || wish.Want == TriggerAdd || wish.Want == TriggerKeep
	}
	return out, nil
}

// wanting names those that want the trigger.
func (s *sameFile) wanting() string {
	var names []string
	for _, u := range s.users {
		if u.wish.Want == TriggerAdd || u.wish.Want == TriggerKeep {
			names = append(names, u.target.Namespace+"/"+u.wish.ScaledObject+" of "+u.name())
		}
	}
	return strings.Join(names, " and ")
}

// agree finds out whether the trigger is right for the others too. The oldest KEDA
// decides about the fallback in wish, also of those that don't want the trigger.
func (s *sameFile) agree(path, namespace string, wish *TriggerWish) {
	var problems []string
	for _, u := range s.users {
		if u.wish.DropFallback && !wish.DropFallback || u.wish.NoFallback && !wish.NoFallback {
			wish.FallbackProblem = "In " + u.name() + ": " + u.wish.FallbackProblem
		}
		wish.NoFallback = wish.NoFallback || u.wish.NoFallback
		wish.DropFallback = wish.DropFallback || u.wish.DropFallback

		name := cmp.Or(u.wish.ScaledObject, wish.ScaledObject)
		url := u.wish.URL
		if url == "" && u.wish.Address != "" {
			url = agentlink.ForecastURL(u.wish.Address, u.target.Namespace, name)
		}
		switch {
		case u.target.Namespace != namespace || name != wish.ScaledObject:
			s.foreign = true
			problems = append(problems, fmt.Sprintf("it is also for the ScaledObject %s/%s of %s, which would get the forecast of %s/%s",
				u.target.Namespace, name, u.name(), namespace, wish.ScaledObject))
		case url == "":
			problems = append(problems, "the agent of "+u.name()+" doesn't answer KEDA with forecasts. Turn on "+
				"--forecast-bind-address there, also when that workload has no forecast")
		case wish.URL != "" && url != wish.URL:
			problems = append(problems, fmt.Sprintf("KEDA in %s would read the forecast from %s instead of %s", u.name(), url, wish.URL))
		}
	}
	if len(problems) > 0 {
		s.problem = "The file " + path + " is for several workloads, and can only have a trigger that is right for all of them: " +
			strings.Join(problems, "; ")
	}
}

// wrote reports whether the fallback in the file is from one of the others, which then
// takes it out itself when it has to go.
func (s *sameFile) wrote(state writer.TriggerState) bool {
	return slices.ContainsFunc(s.users, func(u fileUser) bool { return ownFallback(u.record, state) })
}

// takenOut reports whether somebody took the trigger out of the file, as far as one of the
// others that want it knows.
func (s *sameFile) takenOut() bool {
	return slices.ContainsFunc(s.users, func(u fileUser) bool {
		return (u.wish.Want == TriggerAdd || u.wish.Want == TriggerKeep) && u.record != nil &&
			(u.record.State == autoscalingv1alpha1.ForecastTriggerRemoved || u.record.State == autoscalingv1alpha1.ForecastTriggerInGit)
	})
}

// triggerEdit builds the texts of the write.
func triggerEdit(
	req writeback.Request, wish *TriggerWish, change writer.TriggerChange, state writer.TriggerState, warnings []string,
) *writeback.TriggerEdit {
	wording := provider.WordingFor(req.Provider)
	target := req.TargetName()
	suffix := ""
	if target.Component != "" {
		suffix += " (" + target.Component + ")"
	}
	if req.Cluster != "" {
		suffix += " in " + req.Cluster
	}
	object := fmt.Sprintf("%s %s/%s", autoscalingv1alpha1.AutoscalerKindScaledObject, target.Namespace, wish.ScaledObject)
	var title, commit, section string
	if change.URL == "" {
		title = fmt.Sprintf("chore(sartor): take the forecast trigger out of %s", object) + suffix
		commit = title
		section = "### Forecast of the cpu load\n\nThis " + wording.Name + " takes Sartor's trigger out of the " +
			object + ". KEDA scales on its other triggers alone again, and Sartor no longer sends it a forecast.\n\n" +
			"To turn it back on, set `autoscaling.forecast: write` again; Sartor then proposes the trigger in a new " +
			wording.Name + ".\n"
		if wish.Because != "" {
			section = "### Forecast of the cpu load\n\nThis " + wording.Name + " takes Sartor's trigger out of the " +
				object + ". " + wish.Because + ".\n"
		}
		values := req.TriggerPlace(autoscalingv1alpha1.AutoscalerKindScaledObject, wish.ScaledObject).IsHelmValues()
		switch {
		case change.RemoveFallback:
			section += "\nIt also takes out the fallback that Sartor added with the trigger.\n"
		case state.Only && (state.HasFallback || values && wish.LiveFallback):
			section += "\n**The ScaledObject has a fallback that isn't Sartor's, so it stays. KEDA 2.17 and newer refuse a " +
				"ScaledObject with a fallback when all its triggers are for cpu or memory. Take the fallback out in this " +
				wording.Name + " too.**\n"
		}
	} else {
		switch {
		case !state.Found:
			title = fmt.Sprintf("chore(sartor): let KEDA scale %s on the forecast of the cpu load", object) + suffix
		case change.Fallback != nil || change.RemoveFallback:
			title = fmt.Sprintf("chore(sartor): update the fallback of the forecast trigger of %s", object) + suffix
		default:
			title = fmt.Sprintf("chore(sartor): update the address of the forecast trigger of %s", object) + suffix
		}
		commit = title
		section = forecastSection(wish, change, wording.Name)
	}
	intro := "Sartor adds a trigger to the ScaledObject that reads how many pods the forecast of the cpu load needs " +
		"before the load arrives. The trigger is named `" + agentlink.ForecastTrigger + "`.\n"
	if change.URL == "" {
		intro = "Sartor takes its trigger out of the ScaledObject. The trigger is named `" + agentlink.ForecastTrigger + "`.\n"
	}
	body := "## Sartor forecast trigger\n\n" + writer.TargetLine(target) + "\n\n" + writer.GitOpsWarnings(warnings) + intro
	return &writeback.TriggerEdit{
		Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: wish.ScaledObject,
		Trigger: agentlink.ForecastTrigger, Change: change, New: !state.Found, Title: title, Body: body,
		CommitMessage: commit, Section: section,
	}
}

// forecastSection is the marked part of the description.
func forecastSection(
	wish *TriggerWish, change writer.TriggerChange, name string,
) string {
	var b strings.Builder
	b.WriteString("### Forecast of the cpu load\n\n")
	fmt.Fprintf(&b, "This %s lets KEDA scale the `%s` ScaledObject also on Sartor's forecast of the cpu load, "+
		"so pods can start before the load arrives. It can only add pods; the other triggers stay as they are.\n", name, wish.ScaledObject)
	if wish.BadMinutesBefore > 0 {
		fmt.Fprintf(&b, "\n- On the past week, starting pods earlier would have left %d of %d minutes with too few pods.\n",
			wish.BadMinutesAfter, wish.BadMinutesBefore)
	}
	if wish.PodHoursBefore > 0 {
		fmt.Fprintf(&b, "- That is %s pod hours instead of %s pod hours, %.0f%% more.\n",
			trimFloat(wish.PodHoursAfter), trimFloat(wish.PodHoursBefore), ptrValue(wish.ExtraPodHoursPercent))
	}
	if wish.LeadMinutes > 0 {
		fmt.Fprintf(&b, "- Pods have to start %d minutes before the load.\n", wish.LeadMinutes)
	}
	if wish.ErrorPercent != nil {
		fmt.Fprintf(&b, "- The forecast was wrong by at most %.0f%% of the load in the checks.\n", *wish.ErrorPercent)
	}
	switch {
	case change.Fallback != nil:
		fmt.Fprintf(&b, "- If the agent doesn't answer, KEDA counts the forecast as %d pods after 3 failed reads. "+
			"Without this fallback, nothing would scale down.\n", *change.Fallback)
	case wish.NoFallback && wish.LiveOnly:
		b.WriteString("- If the agent doesn't answer, the other triggers still add pods, but nothing scales down until it answers " +
			"again. KEDA before 2.17 can't have a fallback for that, because it would scale to the fallback after one failed read, " +
			"however much load there is. Sartor adds one after an update of KEDA.\n")
	}
	b.WriteString("- If the server is down, KEDA gets the last forecast for up to a day, and after " +
		"that the forecast doesn't count; the other triggers still scale. If KEDA is down, pods are added on the cpu trigger, " +
		"and nothing scales down.\n")
	b.WriteString("- To turn it off, set `autoscaling.forecast` to `show` or `off` and merge the " + name +
		" Sartor then proposes, or take the trigger named `" + agentlink.ForecastTrigger + "` out by hand. Take the " +
		"fallback out with it when all other triggers are for cpu or memory, because KEDA 2.17 and newer refuse it then.\n")
	b.WriteString("- Take the trigger out before uninstalling Sartor, and before removing the service that the agent serves it on.\n")
	return b.String()
}

func trimFloat(f float64) string {
	text := fmt.Sprintf("%.1f", f)
	return strings.TrimSuffix(text, ".0")
}

func ptrValue(f *float64) float64 {
	if f == nil {
		return 0
	}
	return *f
}
