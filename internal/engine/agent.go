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
	"maps"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/podvalues"
)

const (
	// ReasonSentToAgent is the reason of the Ready condition when the agent of the cluster has a
	// change, and ReasonAgentRefused that of one it doesn't want.
	ReasonSentToAgent  = "SentToAgent"
	ReasonAgentRefused = "AgentRefused"

	// AppliedRefused and AppliedReplaced are reasons of a ChangeApplied that aren't from the agent.
	AppliedRefused  = "Refused"
	AppliedReplaced = "Replaced"
)

// prepareForAgent is prepareWriteBack for a change that the agent of the cluster applies.
func (e *Engine) prepareForAgent(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, target *writeback.AgentTarget,
	guarded func(*writeback.Guard), logger logr.Logger,
) (writeback.Request, writeback.Plan) {
	identity := t.TargetIdentity()
	req := writeback.Request{
		Cluster:  e.ClusterName,
		Target:   writeback.Target{Kind: identity.Kind, Name: identity.Name, Namespace: identity.Namespace},
		Workload: identity, Agent: target, Live: maps.Clone(target.Live),
		Title: fmt.Sprintf("Right-size %s %s/%s in %s", identity.Kind, identity.Namespace, identity.Name, e.ClusterName),
	}
	excluded := func(name string) bool { return slices.Contains(t.Spec.ExcludeContainers, name) }
	for _, name := range slices.Sorted(maps.Keys(target.Live)) {
		if !excluded(name) {
			req.Containers = append(req.Containers, name)
		}
	}
	recommendations := slices.DeleteFunc(slices.Clone(t.Status.LastAnalysis.Containers),
		func(c autoscalingv1alpha1.ContainerRecommendation) bool { return excluded(c.Name) || c.Role != "" })
	guard := e.WriteBackGuard(ctx, t, atelier, logger)
	guarded(&guard)
	limits := cmp.Or(target.Limits, &podvalues.Unlimited)
	guard.Agent = limits
	plan := writeback.BuildPlan(recommendations, target.Live, guard)
	plan.Updates = slices.DeleteFunc(plan.Updates, func(u writer.ResourceUpdate) bool {
		live := target.Live[u.ContainerName]
		return !newValue(u.Requests, live.Requests) && !newValue(u.Limits, live.Limits)
	})
	plan.Updates, plan.NotInPlace = onlyInPlace(plan.Updates, target, t.Status.Autoscalers, t.Status.LastAnalysis.Signals)
	plan.Updates = slices.DeleteFunc(plan.Updates, func(u writer.ResourceUpdate) bool {
		live := target.Live[u.ContainerName]
		return !newValue(u.Requests, live.Requests) && !newValue(u.Limits, live.Limits)
	})
	plan.Updates = slices.DeleteFunc(plan.Updates, func(u writer.ResourceUpdate) bool {
		live := target.Live[u.ContainerName]
		err := limits.Check(AppliedValuesOf(live), AppliedValuesOf(ValuesOf(complete(u, live))))
		if err != nil {
			plan.Skipped[u.ContainerName] = "the agent would refuse it: " + strings.ReplaceAll(err.Error(), "\n", ", ")
		}
		return err != nil
	})
	req.NoShrink, req.Current = guard.NoShrink, plan.Current
	req.Updates = slices.Clone(plan.Updates)
	if len(req.Updates) == 0 {
		return req, plan
	}
	// The change replaces the one before, so it has to have its containers too.
	for _, name := range target.Changed {
		live, there := target.Live[name]
		if there && !slices.ContainsFunc(req.Updates, func(u writer.ResourceUpdate) bool { return u.ContainerName == name }) {
			req.Updates = append(req.Updates, writer.ResourceUpdate{
				ContainerName: name, Requests: writerValues(live.Requests), Limits: writerValues(live.Limits),
			})
		}
	}
	for i, u := range req.Updates {
		req.Updates[i] = complete(u, target.Live[u.ContainerName])
	}
	return req, plan
}

// complete adds the values that stay as they are. The agent sets them too, so whoever approves
// the change has to see them, and the approval has to be about them.
func complete(u writer.ResourceUpdate, live autoscalingv1alpha1.ResourceRequirements) writer.ResourceUpdate {
	fill := func(update *writer.ResourceValues, live *autoscalingv1alpha1.ResourceValues) *writer.ResourceValues {
		if update == nil || live == nil {
			return cmp.Or(update, writerValues(live))
		}
		return &writer.ResourceValues{CPU: cmp.Or(update.CPU, live.CPU), Memory: cmp.Or(update.Memory, live.Memory)}
	}
	u.Requests, u.Limits = fill(u.Requests, live.Requests), fill(u.Limits, live.Limits)
	return u
}

// ValuesOf returns all that u sets.
func ValuesOf(u writer.ResourceUpdate) autoscalingv1alpha1.ResourceRequirements {
	return autoscalingv1alpha1.ResourceRequirements{Requests: mergeWritten(nil, u.Requests), Limits: mergeWritten(nil, u.Limits)}
}

// AppliedValuesOf returns r as an agent has it.
func AppliedValuesOf(r autoscalingv1alpha1.ResourceRequirements) (v autoscalingv1alpha1.AppliedValues) {
	if r.Requests != nil {
		v.CPURequest, v.MemoryRequest = r.Requests.CPU, r.Requests.Memory
	}
	if r.Limits != nil {
		v.CPULimit, v.MemoryLimit = r.Limits.CPU, r.Limits.Memory
	}
	return v
}

func newValue(update *writer.ResourceValues, live *autoscalingv1alpha1.ResourceValues) bool {
	if update == nil {
		return false
	}
	if live == nil {
		live = &autoscalingv1alpha1.ResourceValues{}
	}
	other := func(a, b *resource.Quantity) bool { return a != nil && (b == nil || a.Cmp(*b) != 0) }
	return other(update.CPU, live.CPU) || other(update.Memory, live.Memory)
}

func (e *Engine) sendToAgent(ctx context.Context, t *autoscalingv1alpha1.Tailoring, req *writeback.Request) (*writeback.Result, error) {
	if e.GitLog == nil || e.SendToAgent == nil {
		return nil, errors.New("there is no server that can reach the agent of the cluster")
	}
	return e.logged(ctx, t, req, false, func(begun Begun) (*writeback.Result, error) { return e.SendToAgent(ctx, req, begun.ChangeID) },
		func(*NotAllowedError) {})
}

// recordSent records what the agent said to req.
func (e *Engine) recordSent(t *autoscalingv1alpha1.Tailoring, req writeback.Request, result *writeback.Result) {
	now := e.Clock()
	t.Status.LastPRUpdateTime = &metav1.Time{Time: now}
	c := AppliedChange(&t.Status, result.ChangeID)
	if c == nil {
		record := ProposedChange(t, req, now)
		KeepKills(&record, result.Proposed)
		record.ID = result.ChangeID
		c = InsertApplied(&t.Status, record)
	}
	c.Applied.Automatic = result.Automatic
	if result.Outcome == writeback.OutcomeRefused {
		c.State = provider.StateClosed
		c.Applied = &autoscalingv1alpha1.ChangeApplied{
			Phase: autoscalingv1alpha1.AppliedFailed, Reason: AppliedRefused, Message: result.Message, Since: &metav1.Time{Time: now}, Over: true,
			Automatic: result.Automatic, Untried: true,
		}
		e.setCondition(t, ConditionTypeReady, metav1.ConditionFalse, ReasonAgentRefused,
			"Recommendations calculated but nothing applied: the agent of the cluster refused the change: "+result.Message)
		return
	}
	e.setCondition(t, ConditionTypeReady, metav1.ConditionTrue, ReasonSentToAgent, "Recommendations calculated. The agent of the cluster applies them")
}

// InsertApplied adds the record of a change that is new to s. The ones before stay as they are until
// the agent says what became of them: new pods keep their values until those of the new one have
// been tried.
func InsertApplied(s *autoscalingv1alpha1.TailoringStatus, record autoscalingv1alpha1.ChangeRecord) *autoscalingv1alpha1.ChangeRecord {
	record.State = provider.StateOpen
	return insertChange(s, record)
}

// AppliedChange returns the record of a change that an agent applies, or nil.
func AppliedChange(s *autoscalingv1alpha1.TailoringStatus, id string) *autoscalingv1alpha1.ChangeRecord {
	for i := range s.Changes {
		if c := &s.Changes[i]; c.Applied != nil && c.ID == id {
			return c
		}
	}
	return nil
}

// FollowedChanges returns the records of the changes that an agent can still do something about,
// the newest first. That one is done, undone or has failed doesn't end this: it can be undone
// again, also by the agent itself. There is more than one while new pods still get the values of
// an earlier one.
func FollowedChanges(s *autoscalingv1alpha1.TailoringStatus) (list []*autoscalingv1alpha1.ChangeRecord) {
	for i := range s.Changes {
		if c := &s.Changes[i]; c.Applied != nil && !c.Applied.Over {
			list = append(list, c)
		}
	}
	return list
}

// FollowedChange returns the newest of them, or nil.
func FollowedChange(s *autoscalingv1alpha1.TailoringStatus) *autoscalingv1alpha1.ChangeRecord {
	if list := FollowedChanges(s); len(list) > 0 {
		return list[0]
	}
	return nil
}

// RecordApplied copies what the agent says about the last change of a workload to the records in s.
// applied is nil when the agent has none. early is true while it can have a newer one that it
// hasn't reported. It returns whether that is something new.
func RecordApplied(s *autoscalingv1alpha1.TailoringStatus, applied *autoscalingv1alpha1.AppliedWorkload, early bool) (changed bool) {
	var undone *autoscalingv1alpha1.ChangeRecord
	if applied != nil && applied.Phase == autoscalingv1alpha1.AppliedUndone {
		if c := AppliedChange(s, applied.Change); c != nil && c.Applied.Phase != autoscalingv1alpha1.AppliedUndone {
			undone = c
		}
	}
	followed := FollowedChanges(s)
	if early && len(followed) > 0 {
		followed = followed[1:]
	}
	for i, c := range followed {
		switch {
		case applied != nil && applied.Change == c.ID:
			changed = recordEntry(s, c, applied, followed[i+1:]) || changed
		case applied != nil && applied.EarlierChange == c.ID:
			// New pods still get its values.
		case applied != nil && takenBack(applied) && applied.ActiveAt == nil && c.State != provider.StateClosed:
			// Its values are taken back together with the change after it.
			c.Applied = &autoscalingv1alpha1.ChangeApplied{
				Phase: autoscalingv1alpha1.AppliedUndone, Reason: applied.Reason, Message: applied.Message, Since: applied.Since.DeepCopy(), Over: true,
				Automatic: c.Applied.Automatic, InGit: c.Applied.InGit, Untried: c.Applied.Untried,
			}
			closeChange(c)
			changed = true
		default:
			replaced(c)
			changed = true
		}
	}
	if undone != nil {
		watchAgain(s, undone, applied)
	}
	return changed
}

// watchAgain starts the check of the change before c once more, if undoing c has given pods the
// values of that one again. When it hadn't reached all pods before c, its record was closed.
func watchAgain(s *autoscalingv1alpha1.TailoringStatus, c *autoscalingv1alpha1.ChangeRecord, applied *autoscalingv1alpha1.AppliedWorkload) {
	i := slices.IndexFunc(s.Changes, func(other autoscalingv1alpha1.ChangeRecord) bool { return other.ID == c.ID })
	for i++; i < len(s.Changes); i++ {
		b := &s.Changes[i]
		closed := b.State == provider.StateClosed && b.Applied != nil && b.MergedAt != nil &&
			b.Applied.Phase == autoscalingv1alpha1.AppliedSuperseded && b.Applied.Reason == AppliedReplaced
		if (closed || b.State == provider.StateMerged) && SameTarget(b.Target, c.Target) {
			if b.Applied != nil && b.Verification != nil && b.Verification.Phase != autoscalingv1alpha1.VerificationVerified && len(b.Baseline) > 0 && givesBack(applied, b.Written) {
				if closed {
					b.State = provider.StateMerged
					b.Applied.Phase, b.Applied.Reason = autoscalingv1alpha1.AppliedDone, ""
					b.Applied.Message = "New pods get its values again, because the change after it was undone."
				}
				b.RolledOutAt = applied.Since.DeepCopy()
				b.Verification = &autoscalingv1alpha1.ChangeVerification{
					Phase: autoscalingv1alpha1.VerificationObserving, ObserveUntil: &metav1.Time{Time: applied.Since.Add(verificationPeriod)},
				}
				b.Verification.Message = observingText(b.Verification)
			}
			return
		}
	}
}

// WatchedAgain returns the change whose values pods have again since c was undone, or nil.
func WatchedAgain(s *autoscalingv1alpha1.TailoringStatus, c *autoscalingv1alpha1.ChangeRecord) *autoscalingv1alpha1.ChangeRecord {
	if c.Applied.Phase != autoscalingv1alpha1.AppliedUndone || c.Applied.Since == nil {
		return nil
	}
	i := slices.IndexFunc(s.Changes, func(b autoscalingv1alpha1.ChangeRecord) bool {
		return b.ID != c.ID && b.Applied != nil && b.State == provider.StateMerged && b.RolledOutAt.Equal(c.Applied.Since)
	})
	if i < 0 {
		return nil
	}
	return &s.Changes[i]
}

// givesBack tells whether new pods get exactly what a change before has written, and all other
// containers what the workload has.
func givesBack(applied *autoscalingv1alpha1.AppliedWorkload, written []autoscalingv1alpha1.ContainerResourcesRecord) bool {
	if !applied.Active {
		return false
	}
	for _, w := range written {
		if _, ok := applied.Containers[w.Name]; !ok {
			return false
		}
	}
	for name, c := range applied.Containers {
		if c.NewPods == nil {
			return false
		}
		want, w := c.Template, containerRecord(written, name)
		if w != nil {
			want = withWritten(want, w)
		}
		if !equality.Semantic.DeepEqual(want, *c.NewPods) {
			return false
		}
	}
	return true
}

// withWritten returns the values of a container after a change.
func withWritten(v autoscalingv1alpha1.AppliedValues, w *autoscalingv1alpha1.ContainerResourcesRecord) autoscalingv1alpha1.AppliedValues {
	requests, limits := cmp.Or(w.Requests, &autoscalingv1alpha1.ResourceValues{}), cmp.Or(w.Limits, &autoscalingv1alpha1.ResourceValues{})
	return autoscalingv1alpha1.AppliedValues{
		CPURequest: cmp.Or(requests.CPU, v.CPURequest), MemoryRequest: cmp.Or(requests.Memory, v.MemoryRequest),
		CPULimit: cmp.Or(limits.CPU, v.CPULimit), MemoryLimit: cmp.Or(limits.Memory, v.MemoryLimit),
	}
}

func takenBack(a *autoscalingv1alpha1.AppliedWorkload) bool {
	return a.Phase == autoscalingv1alpha1.AppliedUndoing || a.Phase == autoscalingv1alpha1.AppliedUndone
}

// replaced ends the record of a change that the agent doesn't have any more.
func replaced(c *autoscalingv1alpha1.ChangeRecord) {
	c.Applied.Over = true
	switch c.Applied.Phase {
	case autoscalingv1alpha1.AppliedDone, autoscalingv1alpha1.AppliedUndone, autoscalingv1alpha1.AppliedSuperseded:
		return
	case autoscalingv1alpha1.AppliedFailed:
		closeChange(c)
		return
	}
	c.Applied.Reason, c.Applied.Message = AppliedReplaced, "The agent doesn't have the change any more."
	if c.RolledOutAt != nil && c.State == provider.StateMerged {
		c.Applied.Phase = autoscalingv1alpha1.AppliedDone
		return
	}
	c.Applied.Phase = autoscalingv1alpha1.AppliedSuperseded
	closeChange(c)
}

// closeChange ends the check of a change whose values pods don't get any more.
func closeChange(c *autoscalingv1alpha1.ChangeRecord) {
	c.State = provider.StateClosed
	if v := c.Verification; v != nil &&
		(v.Phase == autoscalingv1alpha1.VerificationAwaitingRollout || v.Phase == autoscalingv1alpha1.VerificationObserving) {
		v.Phase, v.Message = autoscalingv1alpha1.VerificationInconclusive, "Pods don't get the values any more."
	}
}

// recordEntry copies an entry of the agent to the record c of the same change. earlier are the
// ones before.
func recordEntry(
	s *autoscalingv1alpha1.TailoringStatus, c *autoscalingv1alpha1.ChangeRecord, applied *autoscalingv1alpha1.AppliedWorkload,
	earlier []*autoscalingv1alpha1.ChangeRecord,
) bool {
	before := c.DeepCopy()
	c.Applied = &autoscalingv1alpha1.ChangeApplied{
		Phase: applied.Phase, Reason: applied.Reason, Message: applied.Message, Since: applied.Since.DeepCopy(),
		Automatic: before.Applied.Automatic || applied.Automatic, // An older agent doesn't know it.
		InGit:     before.Applied.InGit, TriedAt: applied.TriedAt.DeepCopy(), Wanted: applied.Wanted, Untried: applied.Untried,
	}
	if applied.ActiveAt != nil {
		c.MergedAt = applied.ActiveAt.DeepCopy()
	}
	if applied.RolledOutAt != nil {
		c.RolledOutAt = applied.RolledOutAt.DeepCopy()
	}
	c.State = appliedState(applied)
	if c.State == provider.StateMerged && before.State != provider.StateMerged {
		if SameTarget(c.Target, s.ObservedTarget) && s.LastAnalysis != nil && c.MergedAt != nil && s.LastAnalysis.Timestamp.Before(c.MergedAt) {
			setPodCount(c, s.LastAnalysis)
			setBaseline(c, s.LastAnalysis)
			KeepKills(c, before)
		}
		inheritBaseline(c, earlier)
		c.Verification = &autoscalingv1alpha1.ChangeVerification{
			Phase: autoscalingv1alpha1.VerificationAwaitingRollout, Message: "Waiting until all pods have the values.",
		}
	}
	if c.State == provider.StateClosed {
		closeChange(c)
	}
	if before.Applied.Phase == c.Applied.Phase && before.Applied.Reason == c.Applied.Reason &&
		before.Applied.TriedAt.Equal(c.Applied.TriedAt) && before.Applied.Untried == c.Applied.Untried {
		before.Applied = c.Applied // How many pods have the values isn't worth a new version.
	}
	return !equality.Semantic.DeepEqual(before, c)
}

// KeepKills gives c the signals that it had before, when somebody was asked for it, if the OOM kills
// of a container can't be read any more. Otherwise nobody could tell later whether there are more.
// before is the same change, or nil.
func KeepKills(c, before *autoscalingv1alpha1.ChangeRecord) {
	if before == nil {
		return
	}
	lost := func(was autoscalingv1alpha1.ContainerSignals) bool {
		if was.OOMKills == nil || was.OOMKillsAtLeast {
			return false
		}
		i := slices.IndexFunc(c.Baseline, func(s autoscalingv1alpha1.ContainerSignals) bool { return s.Name == was.Name })
		return i < 0 || c.Baseline[i].OOMKills == nil || c.Baseline[i].OOMKillsAtLeast && *c.Baseline[i].OOMKills <= *was.OOMKills
	}
	if slices.ContainsFunc(before.Baseline, lost) {
		c.Baseline, c.BaselineWindow = before.DeepCopy().Baseline, before.BaselineWindow.DeepCopy()
	}
}

// inheritBaseline takes over what is known from before the last change whose values pods got. If it
// wasn't found to be good, the signals from its time would hide what it did.
func inheritBaseline(c *autoscalingv1alpha1.ChangeRecord, earlier []*autoscalingv1alpha1.ChangeRecord) {
	i := slices.IndexFunc(earlier, func(e *autoscalingv1alpha1.ChangeRecord) bool { return e.State == provider.StateMerged })
	if i < 0 || earlier[i].BaselineWindow == nil || earlier[i].Verification != nil && earlier[i].Verification.Phase == autoscalingv1alpha1.VerificationVerified {
		return
	}
	if signals := writtenSignals(c, earlier[i].Baseline); len(signals) > 0 && len(signals) >= len(c.Baseline) {
		c.Baseline, c.BaselineWindow = signals, earlier[i].BaselineWindow.DeepCopy()
	}
}

func appliedState(a *autoscalingv1alpha1.AppliedWorkload) string {
	merged := a.ActiveAt != nil
	switch a.Phase {
	case autoscalingv1alpha1.AppliedUndoing, autoscalingv1alpha1.AppliedUndone:
		return provider.StateClosed
	case autoscalingv1alpha1.AppliedFailed:
		merged = merged && a.Active
	case autoscalingv1alpha1.AppliedSuperseded:
		merged = a.RolledOutAt != nil
	}
	switch {
	case merged:
		return provider.StateMerged
	case a.Phase == autoscalingv1alpha1.AppliedFailed || a.Phase == autoscalingv1alpha1.AppliedSuperseded:
		return provider.StateClosed
	default:
		return provider.StateOpen
	}
}

// awaitAgent is awaitRollout while the agent hasn't said that all pods have the values of c.
func awaitAgent(c *autoscalingv1alpha1.ChangeRecord, newer []autoscalingv1alpha1.ChangeRecord) {
	v := c.Verification
	if n := replacement(c, newer); n != nil {
		v.Phase = autoscalingv1alpha1.VerificationInconclusive
		v.Message = numberedPullRequest(n) + " replaced the values before all pods had them."
		return
	}
	if c.Applied.Phase == autoscalingv1alpha1.AppliedFailed {
		v.Phase = autoscalingv1alpha1.VerificationInconclusive
		v.Message = "The agent doesn't go on with the change: " + c.Applied.Message
		return
	}
	v.Message = "Waiting for the rollout: " + c.Applied.Message
}
