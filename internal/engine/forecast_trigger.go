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
	URL         string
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
	// TooOld is set when the trigger has to go because of FallbackProblem.
	TooOld bool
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

// triggerReadWithin is how long KEDA may take to read a trigger for the first time.
const triggerReadWithin = 10 * time.Minute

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
	switch {
	case !e.EnableGitWriteBack:
		setReason("WriteBackOff", "Write-back to Git is turned off, so the trigger isn't changed")
		return
	case t.Spec.Paused:
		setReason("Paused", "The Tailoring is paused, so the trigger stays as it is")
		return
	case e.blocked() != nil:
		setReason(e.blocked().Reason, e.blocked().Message)
		return
	case t.Status.Ignored:
		setReason(ReasonIgnored, "The last "+PullRequestWording(&t.Status).Name+
			" was closed with the "+SartorIgnoreLabel+" label, so the trigger isn't changed")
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
	if e.handRemoved(t, c, wish, rec, base, open, hasOpen, setReason) {
		return
	}
	if wish.Want != TriggerRemove && wish.DropFallback {
		values := req.TriggerPlace(autoscalingv1alpha1.AutoscalerKindScaledObject, wish.ScaledObject).IsHelmValues()
		foreign := func(state writer.TriggerState) bool {
			return state.Found && (state.HasFallback && !ownFallback(rec, state) && !others.wrote(state) || values && wish.LiveFallback)
		}
		if foreign(base) || foreign(open) {
			wish.Want, wish.TooOld = TriggerRemove, true
		}
	}
	if wish.Want == TriggerRemove {
		if !wish.TooOld && len(others.wishes) > 0 {
			return
		}
		e.removeTrigger(ctx, t, c, req, wish, rec, base, open, hasOpen, setReason, logger)
		return
	}
	e.keepTrigger(ctx, t, c, req, wish, rec, base, open, hasOpen, setReason, logger)
}

// triggerRecord returns the record of t, creating it and following a renamed
// ScaledObject.
func (e *Engine) triggerRecord(t *autoscalingv1alpha1.Tailoring, wish *TriggerWish) *autoscalingv1alpha1.ForecastTrigger {
	rec := t.Status.ForecastTrigger
	if rec == nil {
		rec = &autoscalingv1alpha1.ForecastTrigger{}
		t.Status.ForecastTrigger = rec
	}
	if wish.ScaledObject != "" && rec.ScaledObject != "" && rec.ScaledObject != wish.ScaledObject {
		rec.FallbackReplicas = nil // It is the fallback of the old ScaledObject.
	}
	rec.ScaledObject = wish.ScaledObject
	return rec
}

// triggerRequest builds the request of a write that only changes the trigger.
func (e *Engine) triggerRequest(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, logger logr.Logger,
) (writeback.Request, error) {
	req, _, err := e.PrepareWriteBack(ctx, t, c.atelier, c.view.Current, logger)
	if err != nil {
		return req, err
	}
	req.Updates, req.Autoscaler, req.Body, req.Title, req.CommitMessage = nil, nil, "", "", ""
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
			proposed := rec != nil && rec.State == autoscalingv1alpha1.ForecastTriggerProposed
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
// only left alone until the cooldown is over.
func (e *Engine) handRemoved(
	t *autoscalingv1alpha1.Tailoring, c *collected, wish *TriggerWish,
	rec *autoscalingv1alpha1.ForecastTrigger, base, open writer.TriggerState, hasOpen bool,
	setReason func(reason, message string),
) bool {
	if wish.Want == TriggerRemove || base.Found || open.Found || wish.LiveHas {
		return false
	}
	removed := func() bool {
		rec.State = autoscalingv1alpha1.ForecastTriggerRemoved
		rec.PRNumber, rec.PRUrl = 0, ""
		setReason("RemovedByHand", "The trigger was taken out of Git and of the cluster. Sartor doesn't add it "+
			"again until autoscaling.forecast goes through off or show and back to write")
		return true
	}
	switch {
	case rec.State == autoscalingv1alpha1.ForecastTriggerRemoved:
		if rec.Reason == "" {
			setReason("RemovedByHand", "The trigger was taken out of Git and of the cluster")
		}
		return true
	case rec.State == autoscalingv1alpha1.ForecastTriggerInGit:
		return removed()
	case rec.State == autoscalingv1alpha1.ForecastTriggerProposed && rec.PRNumber != 0:
		if t.Status.PRState == autoscalingv1alpha1.PRStateClosed && t.Status.PRNumber == rec.PRNumber &&
			!e.checkCooldownPeriod(t, c.atelier) {
			setReason("PullRequestClosed", fmt.Sprintf(
				"%s was closed without merging. Sartor proposes the trigger again after the cooldown",
				PullRequestWording(&t.Status).Numbered(rec.PRNumber)))
			return true
		}
		if hasOpen {
			return removed()
		}
	}
	return false
}

// removeTrigger takes the trigger out. When it is gone, the record goes too.
func (e *Engine) removeTrigger(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, req writeback.Request,
	wish *TriggerWish, rec *autoscalingv1alpha1.ForecastTrigger,
	base, open writer.TriggerState, hasOpen bool, setReason func(reason, message string), logger logr.Logger,
) {
	if wish.TooOld {
		setReason(ReasonKedaTooOld, wish.FallbackProblem)
	}
	switch {
	case hasOpen && open.Found:
		e.writeTrigger(ctx, t, c, req, wish, removeChange(rec, open), true, true, setReason, logger)
	case base.Found && hasOpen:
		setReason("OpenPullRequest", "The open "+PullRequestWording(&t.Status).Name+" doesn't have the trigger, "+
			"so taking it out of the base branch would not work through it. Sartor does it after it is merged or closed")
	case base.Found:
		e.writeTrigger(ctx, t, c, req, wish, removeChange(rec, base), true, false, setReason, logger)
	default:
		t.Status.ForecastTrigger = nil // So that it can be added again later.
	}
}

// keepTrigger makes sure Git has the trigger with the right address, and the
// fallback Sartor wrote. With Keep it never adds one where there never was one.
func (e *Engine) keepTrigger(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, req writeback.Request,
	wish *TriggerWish, rec *autoscalingv1alpha1.ForecastTrigger,
	base, open writer.TriggerState, hasOpen bool, setReason func(reason, message string), logger logr.Logger,
) {
	if wish.Want == TriggerKeep && wish.URL == "" {
		// The agent has no address (yet): leave Git alone, only follow it.
		switch {
		case base.Found || wish.LiveHas:
			e.recordFromState(t, wish, rec, base, false)
		case open.Found:
			e.recordFromState(t, wish, rec, open, true)
		}
		return
	}
	if wish.Want == TriggerKeep && !base.Found && !open.Found {
		if wish.LiveHas {
			e.recordFromState(t, wish, rec, base, false)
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
	change, needed := desiredChange(req, wish, rec, state)
	if !needed {
		e.recordFromState(t, wish, rec, state, onOpen)
		return
	}
	e.writeTrigger(ctx, t, c, req, wish, change, state.Found, onOpen, setReason, logger)
}

// desiredChange returns what the file needs so that it has the trigger from
// wish: the address, and Sartor's fallback while the other triggers are cpu
// or memory and KEDA is new enough. Somebody else's fallback, and one that was taken
// out, stay.
func desiredChange(
	req writeback.Request, wish *TriggerWish, rec *autoscalingv1alpha1.ForecastTrigger, state writer.TriggerState,
) (writer.TriggerChange, bool) {
	change := writer.TriggerChange{URL: wish.URL}
	ours := ownFallback(rec, state)
	if !req.TriggerPlace(autoscalingv1alpha1.AutoscalerKindScaledObject, wish.ScaledObject).IsHelmValues() {
		switch {
		case ours && (!state.Only || wish.DropFallback):
			change.RemoveFallback = true
		case ours && *rec.FallbackReplicas != wish.MinReplicas:
			fallback := wish.MinReplicas
			change.Fallback = &fallback
		case !state.HasFallback && state.Only && rec.FallbackReplicas == nil && !wish.NoFallback:
			fallback := wish.MinReplicas
			change.Fallback = &fallback
		}
	}
	needed := !state.Found || state.URL != wish.URL || change.Fallback != nil || change.RemoveFallback
	return change, needed
}

// removeChange takes the trigger out, with Sartor's fallback when it wrote one.
func removeChange(rec *autoscalingv1alpha1.ForecastTrigger, state writer.TriggerState) writer.TriggerChange {
	return writer.TriggerChange{RemoveFallback: ownFallback(rec, state)}
}

// ownFallback reports whether the fallback in the file is the one Sartor wrote.
func ownFallback(rec *autoscalingv1alpha1.ForecastTrigger, state writer.TriggerState) bool {
	return rec != nil && rec.FallbackReplicas != nil && state.Fallback != nil &&
		*state.Fallback == *rec.FallbackReplicas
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
	if !ownFallback(rec, state) && state.Fallback != nil {
		rec.FallbackReplicas = nil // Somebody else's fallback.
	}
	rec.Reason, rec.Message = "", ""
}

// writeTrigger writes the change through writeToGit and records the outcome.
// found says Git has the trigger already, and onOpen that the change goes into
// the open pull request.
func (e *Engine) writeTrigger(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, req writeback.Request,
	wish *TriggerWish, change writer.TriggerChange, found, onOpen bool,
	setReason func(reason, message string), logger logr.Logger,
) {
	edit := triggerEdit(req, wish, change, found)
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
		return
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
		t.Status.ForecastTrigger = nil
		return
	}
	rec := e.triggerRecord(t, wish)
	rec.URL = wish.URL
	switch {
	case change.RemoveFallback:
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
}

// applyTriggerToGit is writeback.ApplyTrigger through writeToGit, like
// ApplyToGit for the requests.
func (e *Engine) applyTriggerToGit(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier,
	req writeback.Request, correction bool,
) (*writeback.Result, error) {
	return e.writeToGit(ctx, t, atelier, req, correction, func(p provider.Provider, unfinished time.Time) (*writeback.Result, error) {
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
	// wishes are of those that want the trigger too, and records what they know about it.
	wishes  []*TriggerWish
	records []*autoscalingv1alpha1.ForecastTrigger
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
	if other != "" {
		setReason(writer.ReasonSharedFile, fmt.Sprintf(
			"%s has the triggers of %s too, which can have another address. Sartor doesn't change them together",
			req.AutoscalerPath(), other))
		return others, false
	}
	if url := others.agree(wish); url != "" {
		setReason(writer.ReasonSharedFile, fmt.Sprintf(
			"%s is also for another cluster, where KEDA would read the forecast from %s instead of %s. "+
				"One file can't have both", req.AutoscalerPath(), url, wish.URL))
		return others, false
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
		if wish == nil || wish.ScaledObject != scaledObject || wish.Want != TriggerAdd && wish.Want != TriggerKeep {
			continue
		}
		out.wishes = append(out.wishes, wish)
		if o.Status.ForecastTrigger != nil {
			out.records = append(out.records, o.Status.ForecastTrigger)
		}
	}
	return out, nil
}

// agree makes wish one that is right for the others too: the oldest KEDA decides about
// the fallback. It returns the address of one that needs another address.
func (s sameFile) agree(wish *TriggerWish) string {
	for _, o := range s.wishes {
		if o.URL != "" && wish.URL != "" && o.URL != wish.URL {
			return o.URL
		}
		if o.DropFallback && !wish.DropFallback || o.NoFallback && !wish.NoFallback {
			wish.FallbackProblem = o.FallbackProblem
		}
		wish.NoFallback = wish.NoFallback || o.NoFallback
		wish.DropFallback = wish.DropFallback || o.DropFallback
	}
	return ""
}

// wrote reports whether the fallback in the file is from one of the others, which then
// takes it out itself when it has to go.
func (s sameFile) wrote(state writer.TriggerState) bool {
	return slices.ContainsFunc(s.records, func(rec *autoscalingv1alpha1.ForecastTrigger) bool {
		return ownFallback(rec, state)
	})
}

// triggerEdit builds the texts of the write.
func triggerEdit(
	req writeback.Request, wish *TriggerWish, change writer.TriggerChange, found bool,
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
		if wish.TooOld {
			section = "### Forecast of the cpu load\n\nThis " + wording.Name + " takes Sartor's trigger out of the " +
				object + ". " + wish.FallbackProblem + ".\n"
		}
	} else {
		switch {
		case !found:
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
	body := "## Sartor forecast trigger\n\n" + writer.TargetLine(target) + "\n\n" + intro
	return &writeback.TriggerEdit{
		Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: wish.ScaledObject,
		Trigger: agentlink.ForecastTrigger, Change: change, New: !found, Title: title, Body: body,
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
		"that 0 pods from it; the other triggers still scale. If KEDA is down, pods are added on the cpu trigger, " +
		"and nothing scales down.\n")
	b.WriteString("- To turn it off, set `autoscaling.forecast` to `show` or `off` and merge the " + name +
		" Sartor then proposes, or take the trigger named `" + agentlink.ForecastTrigger + "` out by hand.\n")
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
