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
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

const (
	// ConditionTypeSavingsVerified reports whether the workload still had
	// enough cpu and memory after the last merged pull request.
	ConditionTypeSavingsVerified = "SavingsVerified"

	// verificationPeriod is how long a workload is observed after a rollout.
	verificationPeriod = 72 * time.Hour
	// rolloutTimeout is how long after the merge the written values have to be
	// live.
	rolloutTimeout = 7 * 24 * time.Hour
	// signalsTimeout is how long after the observation the signals are asked
	// for again when the metrics backend fails.
	signalsTimeout = 24 * time.Hour
	// minObservation is the shortest period the signals are read for: they are
	// sampled every five minutes.
	minObservation = 10 * time.Minute
	// runTimeout is how long after the observation the first run with the
	// written values may end.
	runTimeout = 7 * 24 * time.Hour
)

// verifyChanges follows the merged pull requests until it is known whether the
// workload still had enough cpu and memory with the written values.
func (e *Engine) verifyChanges(
	ctx context.Context, src metricsapi.Source, t *autoscalingv1alpha1.Tailoring, in analysis.Input, logger logr.Logger,
) {
	target := t.TargetIdentity()
	var newest *autoscalingv1alpha1.ChangeRecord
	for i := range t.Status.Changes {
		c := &t.Status.Changes[i]
		if c.State != provider.StateMerged {
			continue
		}
		if c.Trigger != nil && SameTarget(c.Target, &target) {
			e.followTrigger(ctx, t, c, t.Status.Changes[:i], logger)
		}
		if c.OnlyTrigger() {
			continue
		}
		if newest == nil {
			newest = c
		}
		if c.Verification == nil {
			c.Verification = &autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationAwaitingRollout}
		}
		before := c.Verification.Phase
		if !SameTarget(c.Target, &target) {
			e.leaveUnverified(c)
			continue
		}
		switch before {
		case autoscalingv1alpha1.VerificationAwaitingRollout:
			e.awaitRollout(c, t.Status.Changes[:i], &in.View)
		case autoscalingv1alpha1.VerificationObserving:
			e.observe(ctx, src, c, in, logger)
		default:
			continue
		}
		c.Verification.CheckedAt = &metav1.Time{Time: e.Clock()}
		if after := c.Verification.Phase; after != before {
			logger.Info("Verification of a merged pull request", "pr", c.PRUrl, "phase", after, "message", c.Verification.Message)
		}
	}
	if newest != nil {
		e.setSavingsVerified(t, newest)
	}
	e.setAutoscalerNotUpdated(t, newest, &in.View)
}

// awaitRollout starts the observation once the written values are live. newer
// are the changes after c.
func (e *Engine) awaitRollout(c *autoscalingv1alpha1.ChangeRecord, newer []autoscalingv1alpha1.ChangeRecord, view *analysis.WorkloadView) {
	v, now := c.Verification, e.Clock()
	inconclusive := func(format string, args ...any) {
		v.Phase, v.Message = autoscalingv1alpha1.VerificationInconclusive, fmt.Sprintf(format, args...)
	}
	if len(c.Written) == 0 {
		inconclusive("It was opened before Sartor recorded the values it changes.")
		return
	}
	if c.Applied != nil && c.RolledOutAt == nil {
		awaitAgent(c, newer)
		return
	}
	targets := targetsNotLive(c, view)
	if a := c.Autoscaling; a != nil && a.LiveAt == nil && targets == "" {
		a.LiveAt = &metav1.Time{Time: now}
	}
	waiting := cmp.Or(notLive(c.Written, view), targets)
	if waiting == "" {
		if c.Applied == nil {
			c.RolledOutAt = &metav1.Time{Time: now}
		}
		if len(c.Baseline) == 0 {
			inconclusive("The values are live, but OOM kills and cpu throttling from before the change are unknown.")
			return
		}
		v.Phase = autoscalingv1alpha1.VerificationObserving
		v.ObserveUntil = &metav1.Time{Time: now.Add(verificationPeriod)}
		v.Message = observingText(v)
		return
	}
	mergedAt := c.CreatedAt.Time
	if c.MergedAt != nil {
		mergedAt = c.MergedAt.Time
	}
	if n := replacement(c, newer); n != nil {
		inconclusive("%s replaced the values before they were seen live.", numberedPullRequest(n))
	} else if now.Sub(mergedAt) > rolloutTimeout && !e.lookedAway(v) {
		inconclusive("More than 7 days after the merge the written values are not live: %s.", waiting)
	} else {
		v.Message = fmt.Sprintf("Waiting for the rollout: %s.", waiting)
	}
}

// observe looks for signs that the written values are too low. An OOM kill
// counts right away, throttling only over the whole observation because pods
// are busier while they start.
func (e *Engine) observe(
	ctx context.Context, src metricsapi.Source, c *autoscalingv1alpha1.ChangeRecord, in analysis.Input, logger logr.Logger,
) {
	v, now := c.Verification, e.Clock()
	conclude := func(phase autoscalingv1alpha1.VerificationPhase, message string) { v.Phase, v.Message = phase, message }
	if c.RolledOutAt == nil || v.ObserveUntil == nil {
		conclude(autoscalingv1alpha1.VerificationInconclusive, "It is not known when the values became live.")
		return
	}
	in.Window = now.Sub(c.RolledOutAt.Time)
	if in.Window < minObservation {
		return
	}
	over := !now.Before(v.ObserveUntil.Time)
	signals, err := analysis.ReadSignals(ctx, src, in)
	runs := 0
	if err == nil && over && in.LastRuns > 0 {
		runs, err = analysis.MeasuredRuns(ctx, src, in)
	}
	written := writtenSignals(c, signals)
	names := make([]string, 0, len(c.Written))
	for _, w := range c.Written {
		names = append(names, w.Name)
	}
	before := analysis.SignalPeriod{Signals: c.Baseline, Runs: in.LastRuns > 0}
	if c.BaselineWindow != nil {
		before.Length = c.BaselineWindow.Duration
	}
	compared := analysis.CompareSignals(names, before, analysis.SignalPeriod{Signals: written, Length: in.Window, Runs: in.LastRuns > 0})
	if err != nil {
		logger.Error(err, "Failed to read the signals after a change", "pr", c.PRUrl, "change", c.ID)
		if len(compared.MoreOOMKills) == 0 {
			if now.Sub(v.ObserveUntil.Time) >= signalsTimeout && !e.lookedAway(v) {
				conclude(autoscalingv1alpha1.VerificationInconclusive, fmt.Sprintf("OOM kills and cpu throttling after the rollout could not be read: %v", err))
			}
			return
		}
		// The kills that are known are enough, whatever else there was.
	}
	v.After = written
	drift := ""
	if len(in.View.Disagreeing) == 0 {
		drift = cmp.Or(notLive(c.Written, &in.View), targetsNotLive(c, &in.View))
	}
	switch {
	case len(compared.MoreOOMKills) > 0:
		conclude(autoscalingv1alpha1.VerificationRegressed, strings.Join(compared.MoreOOMKills, " "))
	case drift != "":
		conclude(autoscalingv1alpha1.VerificationInconclusive, fmt.Sprintf("The values were changed again before the observation was over: %s.", drift))
	case !over:
		v.Message = observingText(v)
	case in.LastRuns > 0 && runs == 0:
		if now.Sub(v.ObserveUntil.Time) < runTimeout || e.lookedAway(v) {
			v.Message = "The values are live. Waiting until a run with them has ended."
			return
		}
		conclude(autoscalingv1alpha1.VerificationInconclusive, fmt.Sprintf("No run with the values could be measured since %s.", c.RolledOutAt.UTC().Format("2006-01-02 15:04 UTC")))
	case in.View.RollingOut || len(in.View.Disagreeing) > 0:
		conclude(autoscalingv1alpha1.VerificationInconclusive, "Pods with the values from before the change are still running.")
	default:
		conclude(compared.Result(in.Window))
	}
}

// lookedAway tells whether a server couldn't check the change for a while, because
// the agent of the cluster was away. No time limit ends at the first check after
// that, so that what happened in the meantime can be seen.
func (e *Engine) lookedAway(v *autoscalingv1alpha1.ChangeVerification) bool {
	return e.GitLog != nil && (v.CheckedAt == nil || e.Clock().Sub(v.CheckedAt.Time) > max(2*e.analysisInterval(), 24*time.Hour))
}

// leaveUnverified handles a change of a workload that the Tailoring no longer
// targets, so that is not looked at. The check goes on when the target is
// changed back in time.
func (e *Engine) leaveUnverified(c *autoscalingv1alpha1.ChangeRecord) {
	v, now := c.Verification, e.Clock()
	switch v.Phase {
	case autoscalingv1alpha1.VerificationAwaitingRollout, autoscalingv1alpha1.VerificationObserving:
	default:
		return
	}
	end := c.CreatedAt.Add(rolloutTimeout)
	if c.MergedAt != nil {
		end = c.MergedAt.Add(rolloutTimeout)
	}
	if v.ObserveUntil != nil {
		end = v.ObserveUntil.Add(signalsTimeout)
	}
	v.Message = fmt.Sprintf("The Tailoring no longer targets %s, so the change is not checked.", c.Target)
	if now.After(end) {
		v.Phase = autoscalingv1alpha1.VerificationInconclusive
	}
}

func observingText(v *autoscalingv1alpha1.ChangeVerification) string {
	return fmt.Sprintf("The values are live. Watching for OOM kills and cpu throttling until %s.", v.ObserveUntil.UTC().Format("2006-01-02 15:04 UTC"))
}

// notLive describes the first written value the workload does not have; empty
// when it has all of them.
func notLive(written []autoscalingv1alpha1.ContainerResourcesRecord, view *analysis.WorkloadView) string {
	if len(view.Disagreeing) > 0 {
		return fmt.Sprintf("the pods report different requests or limits for %s", strings.Join(view.Disagreeing, ", "))
	}
	for i := range written {
		w := &written[i]
		live, ok := view.Resources(w.Name)
		if !ok {
			return fmt.Sprintf("the workload has no container %s", w.Name)
		}
		for _, x := range []struct {
			kind          string
			written, live *autoscalingv1alpha1.ResourceValues
		}{{"request", w.Requests, live.Requests}, {"limit", w.Limits, live.Limits}} {
			if x.written == nil {
				continue
			}
			if x.live == nil {
				x.live = &autoscalingv1alpha1.ResourceValues{}
			}
			for _, v := range []struct {
				res           string
				written, live *resource.Quantity
			}{{policy.ResourceCPU, x.written.CPU, x.live.CPU}, {policy.ResourceMemory, x.written.Memory, x.live.Memory}} {
				switch {
				case v.written == nil:
				case v.live == nil:
					return fmt.Sprintf("container %s has no %s %s, but %s was written", w.Name, v.res, x.kind, v.written)
				case v.written.Cmp(*v.live) != 0:
					return fmt.Sprintf("container %s has a %s %s of %s, but %s was written", w.Name, v.res, x.kind, v.live, v.written)
				}
			}
		}
	}
	return ""
}

// replacement returns the merged change among newer that writes to a container
// of c, or nil.
func replacement(c *autoscalingv1alpha1.ChangeRecord, newer []autoscalingv1alpha1.ChangeRecord) *autoscalingv1alpha1.ChangeRecord {
	for i := range newer {
		n := &newer[i]
		if n.State == provider.StateMerged && SameTarget(n.Target, c.Target) && slices.ContainsFunc(n.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool {
			return containerRecord(c.Written, w.Name) != nil
		}) {
			return n
		}
	}
	return nil
}

// setSavingsVerified reports the verification of c, the last merged change.
func (e *Engine) setSavingsVerified(t *autoscalingv1alpha1.Tailoring, c *autoscalingv1alpha1.ChangeRecord) {
	status := metav1.ConditionUnknown
	switch c.Verification.Phase {
	case autoscalingv1alpha1.VerificationVerified:
		status = metav1.ConditionTrue
	case autoscalingv1alpha1.VerificationRegressed:
		status = metav1.ConditionFalse
	}
	e.setCondition(t, ConditionTypeSavingsVerified, status, string(c.Verification.Phase),
		fmt.Sprintf("%s: %s", numberedPullRequest(c), c.Verification.Message))
}

// numberedPullRequest names the pull request of c at the start of a sentence.
func numberedPullRequest(c *autoscalingv1alpha1.ChangeRecord) string {
	if c.Applied != nil {
		return "The change of " + c.CreatedAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	return provider.Sentence(provider.WordingFor(c.Provider).Numbered(c.PRNumber))
}
