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

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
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
	plan := writeback.BuildPlan(recommendations, target.Live, guard)
	plan.Updates = slices.DeleteFunc(plan.Updates, func(u writer.ResourceUpdate) bool {
		live := target.Live[u.ContainerName]
		return !newValue(u.Requests, live.Requests) && !newValue(u.Limits, live.Limits)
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
		record.ID = result.ChangeID
		c = InsertApplied(&t.Status, record, result.Outcome == writeback.OutcomeSent)
	}
	if result.Outcome == writeback.OutcomeRefused {
		c.State = provider.StateClosed
		c.Applied = &autoscalingv1alpha1.ChangeApplied{
			Phase: autoscalingv1alpha1.AppliedFailed, Reason: AppliedRefused, Message: result.Message, Since: &metav1.Time{Time: now},
		}
		e.setCondition(t, ConditionTypeReady, metav1.ConditionFalse, ReasonAgentRefused,
			"Recommendations calculated but nothing applied: the agent of the cluster refused the change: "+result.Message)
		return
	}
	e.setCondition(t, ConditionTypeReady, metav1.ConditionTrue, ReasonSentToAgent, "Recommendations calculated. The agent of the cluster applies them")
}

// InsertApplied adds the record of a change that is new to s. If the agent took it, the one before
// is over.
func InsertApplied(s *autoscalingv1alpha1.TailoringStatus, record autoscalingv1alpha1.ChangeRecord, taken bool) *autoscalingv1alpha1.ChangeRecord {
	if former := FollowedChange(s); former != nil && taken {
		RecordApplied(s, former, nil)
	}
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

// FollowedChange returns the newest record of a change that an agent can still do something
// about, or nil. That it is done doesn't end this: somebody can undo it.
func FollowedChange(s *autoscalingv1alpha1.TailoringStatus) *autoscalingv1alpha1.ChangeRecord {
	for i := range s.Changes {
		c := &s.Changes[i]
		if c.Applied == nil {
			continue
		}
		switch c.Applied.Phase {
		case autoscalingv1alpha1.AppliedUndone, autoscalingv1alpha1.AppliedSuperseded:
			return nil
		case autoscalingv1alpha1.AppliedFailed:
			if c.State == provider.StateClosed {
				return nil
			}
		}
		return c
	}
	return nil
}

// RecordApplied copies what the agent says about a change to its record c. applied is nil when
// the agent doesn't have the change any more. It returns whether that is something new.
func RecordApplied(s *autoscalingv1alpha1.TailoringStatus, c *autoscalingv1alpha1.ChangeRecord, applied *autoscalingv1alpha1.AppliedWorkload) bool {
	before := c.DeepCopy()
	if applied == nil {
		c.Applied.Reason, c.Applied.Message = AppliedReplaced, "The agent doesn't have the change any more."
		if c.RolledOutAt != nil && c.State == provider.StateMerged {
			c.Applied.Phase = autoscalingv1alpha1.AppliedDone
		} else {
			c.Applied.Phase, c.State = autoscalingv1alpha1.AppliedSuperseded, provider.StateClosed
		}
	} else {
		c.Applied = &autoscalingv1alpha1.ChangeApplied{
			Phase: applied.Phase, Reason: applied.Reason, Message: applied.Message, Since: applied.Since.DeepCopy(),
		}
		if applied.ActiveAt != nil {
			c.MergedAt = applied.ActiveAt.DeepCopy()
		}
		if applied.RolledOutAt != nil {
			c.RolledOutAt = applied.RolledOutAt.DeepCopy()
		}
		c.State = appliedState(applied)
	}
	if c.State == provider.StateMerged && before.State != provider.StateMerged {
		if SameTarget(c.Target, s.ObservedTarget) && s.LastAnalysis != nil && c.MergedAt != nil && s.LastAnalysis.Timestamp.Before(c.MergedAt) {
			setPodCount(c, s.LastAnalysis)
			setBaseline(c, s.LastAnalysis)
		}
		c.Verification = &autoscalingv1alpha1.ChangeVerification{
			Phase: autoscalingv1alpha1.VerificationAwaitingRollout, Message: "New pods get the values. Waiting until all pods have them.",
		}
	}
	if v := c.Verification; v != nil && c.State == provider.StateClosed &&
		(v.Phase == autoscalingv1alpha1.VerificationAwaitingRollout || v.Phase == autoscalingv1alpha1.VerificationObserving) {
		v.Phase, v.Message = autoscalingv1alpha1.VerificationInconclusive, "Pods don't get the values any more."
	}
	if before.Applied.Phase == c.Applied.Phase && before.Applied.Reason == c.Applied.Reason {
		before.Applied = c.Applied // How many pods have the values isn't worth a new version.
	}
	return !equality.Semantic.DeepEqual(before, c)
}

func appliedState(a *autoscalingv1alpha1.AppliedWorkload) string {
	merged := a.ActiveAt != nil
	switch a.Phase {
	case autoscalingv1alpha1.AppliedUndoing, autoscalingv1alpha1.AppliedUndone:
		return provider.StateClosed
	case autoscalingv1alpha1.AppliedFailed:
		merged = a.Active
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
