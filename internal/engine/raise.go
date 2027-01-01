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
	"math"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// Short is a container that ran short of memory or cpu.
type Short struct {
	Container string `json:"container"`
	Memory    bool   `json:"memory,omitempty"`
	CPU       bool   `json:"cpu,omitempty"`
	// Patched is the memory limit from before the agent raised the live one, or nil. Git
	// still has that one, so the live limit is worth writing.
	Patched *resource.Quantity `json:"patched,omitempty"`
}

// Basis is an analysis that values are raised from. It is kept until somebody asks for
// them, so that they get what they have seen, also when the metrics can't be read then.
type Basis struct {
	Analysis    *autoscalingv1alpha1.AnalysisResult                 `json:"analysis"`
	Scaling     *autoscalingv1alpha1.ScalingSummary                 `json:"scaling,omitempty"`
	Autoscalers []autoscalingv1alpha1.DetectedAutoscaler            `json:"autoscalers,omitempty"`
	Live        map[string]autoscalingv1alpha1.ResourceRequirements `json:"live"`
	// KilledAt is the memory that containers had when they were killed, and ThrottledAt the
	// cpu limit at which they were slowed down. Those of which it isn't known are missing.
	KilledAt    map[string]*resource.Quantity `json:"killedAt,omitempty"`
	ThrottledAt map[string]*resource.Quantity `json:"throttledAt,omitempty"`
	// Pod has the containers and resources of the pod template, as far as they are known.
	Pod *corev1.PodSpec `json:"-"`
}

func kubeResources(r autoscalingv1alpha1.ResourceRequirements) corev1.ResourceRequirements {
	list := func(v *autoscalingv1alpha1.ResourceValues) corev1.ResourceList {
		out := corev1.ResourceList{}
		if v != nil && v.CPU != nil {
			out[corev1.ResourceCPU] = *v.CPU
		}
		if v != nil && v.Memory != nil {
			out[corev1.ResourceMemory] = *v.Memory
		}
		return out
	}
	return corev1.ResourceRequirements{Requests: list(r.Requests), Limits: list(r.Limits)}
}

// use makes t have the analysis.
func (b *Basis) use(t *autoscalingv1alpha1.Tailoring) {
	t.Status.LastAnalysis = b.Analysis.DeepCopy()
	t.Status.Scaling, t.Status.Autoscalers = b.Scaling.DeepCopy(), b.Autoscalers
	t.Status.ObservedTarget = new(t.TargetIdentity())
	t.Status.ProfileRecommendation = nil // Its reason is about values that aren't raised.
}

// NoRaise says why no value is raised.
type NoRaise struct{ Reason, Message string }

func (e *NoRaise) Error() string { return e.Message }

const reasonPaused = "Paused"

// The reasons of NoRaise besides those of conditions.
const (
	ReasonEnoughAlready   = "EnoughAlready"
	ReasonGuardrailLimit  = "GuardrailLimit"
	ReasonLimitUnknown    = "LimitUnknown"
	ReasonNoCPULimit      = "NoCPULimit"
	ReasonNotOften        = "NotOftenEnough"
	ReasonNotAnalyzed     = "NotAnalyzed"
	ReasonExcluded        = "ContainerExcluded"
	ReasonInvalidGitPlace = "InvalidWriteBack"

	// ReasonAppliedWithoutGit is why a fix is blocked for a workload that the agent changes.
	ReasonAppliedWithoutGit = "AppliedWithoutGit"
)

// UnreadKills is why nothing is raised with ReasonSignalsUnavailable.
const UnreadKills = "The OOM kills of the workload can't be read at the moment, so it isn't known how much memory it needs. Sartor looks again in a few minutes"

// AnalyzeForRaise analyzes t now, without saving anything or writing to Git. It returns
// the Atelier with what was decided. A *NoRaise says why there is no analysis, and
// unavailable is true when that can be another time.
func (e *Engine) AnalyzeForRaise(ctx context.Context, t *autoscalingv1alpha1.Tailoring, logger logr.Logger) (
	basis *Basis, atelier *autoscalingv1alpha1.Atelier, unavailable bool, err error,
) {
	observeTarget(t)
	c, failed := e.collect(ctx, t, logger)
	if failed != nil {
		return nil, nil, true, &NoRaise{failed.reason, failed.message}
	}
	if reason, message := withheld(c.target, c.ownerTargeted); reason != "" {
		return nil, nil, false, &NoRaise{reason, message}
	}
	if len(c.view.Disagreeing) > 0 {
		return nil, nil, true, &NoRaise{ReasonPodsDisagree, "Pods of the workload have different requests or limits at the moment, for example during a rollout: " +
			strings.Join(c.view.Disagreeing, ", ")}
	}
	a, failed := e.analyze(ctx, t, c, logger)
	if failed != nil {
		return nil, nil, true, &NoRaise{failed.reason, failed.message}
	}
	if killsUnread(a.Analysis) {
		return nil, nil, true, &NoRaise{ReasonSignalsUnavailable, UnreadKills}
	}
	basis = &Basis{
		Analysis: a.Analysis, Scaling: a.Scaling, Autoscalers: t.Status.Autoscalers, Live: c.view.Current,
		KilledAt: map[string]*resource.Quantity{}, ThrottledAt: map[string]*resource.Quantity{},
	}
	basis.Pod = &corev1.PodSpec{Containers: c.view.Containers, InitContainers: c.view.InitContainers}
	if r := kubeResources(c.view.PodResources); len(r.Requests)+len(r.Limits) > 0 {
		basis.Pod.Resources = &r
	}
	for name, s := range a.Signals {
		if v := s.OOMKillMemory; v != nil && *v > 0 {
			basis.KilledAt[name] = resource.NewQuantity(int64(*v), resource.BinarySI)
		}
		if v := s.CPULimit; v != nil && *v > 0 {
			basis.ThrottledAt[name] = resource.NewMilliQuantity(int64(math.Round(*v*1000)), resource.DecimalSI)
		}
	}
	return basis, c.atelier, false, nil
}

// Raised is what is raised for containers that ran short.
type Raised struct {
	// Before and After have only the values that change.
	Before, After []autoscalingv1alpha1.ContainerResourcesRecord
	// Notes say what limits the values, by container.
	Notes map[string][]string
	// Request writes them to Git. Blocked is set when that isn't possible.
	Request writeback.Request
	Blocked *Blocked
}

// PlanRaise returns what to raise for the containers that ran short. All settings and
// limits count as for every other change, but nothing is lowered. why explains it in the
// description of the pull request.
func (e *Engine) PlanRaise(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, basis *Basis, short []Short, why string, logger logr.Logger,
) (*Raised, error) {
	basis.use(t)
	recommendations, err := e.shortOnly(t, basis, short)
	if err != nil {
		return nil, err
	}
	t.Status.LastAnalysis.Containers = recommendations

	guard := e.WriteBackGuard(ctx, t, atelier, logger)
	plan := writeback.BuildPlan(recommendations, basis.Live, guard)
	for _, s := range short {
		if text := plan.Skipped[s.Container]; text != "" {
			return nil, &NoRaise{ReasonGuardrailLimit, "The container " + s.Container + " can't get more: " + text}
		}
	}
	out := &Raised{Notes: plan.Notes}
	updates := onlyHigher(plan.Updates, basis, short)
	if len(updates) == 0 {
		return nil, nothingHigher(recommendations, basis, guard, short)
	}
	for _, u := range updates {
		before, after := changedValues(u, basis.Live[u.ContainerName], short)
		out.Before, out.After = append(out.Before, before), append(out.After, after)
	}
	if out.Blocked = e.raiseBlocked(t); out.Blocked != nil && (e.agent() != nil || out.Blocked.Reason == "NoFile") {
		return out, nil
	}

	req, _, err := e.PrepareWriteBack(ctx, t, atelier, basis.Live, logger)
	if err != nil {
		out.Blocked = cmp.Or(out.Blocked, &Blocked{Reason: ReasonInvalidGitPlace, Message: "Sartor can't write the values to Git: " + err.Error()})
		return out, nil
	}
	if req.Updates = onlyHigher(req.Updates, basis, short); len(req.Updates) == 0 {
		out.Blocked = cmp.Or(out.Blocked, &Blocked{Reason: ReasonWriteBackSkipped, Message: "Nothing is written until the scaling targets are the same in Git and in the cluster"})
		return out, nil
	}
	// The bounds and scaling targets are for all containers, and can be lower than now.
	req.VPABounds, req.Autoscaler, req.AlignedResources = nil, nil, nil
	req.Raise = &writeback.Raise{Why: why, Notes: plan.Notes}
	describeRaise(t, &req)
	req.Body = req.Raise.Describe(writeback.Plan{Updates: req.Updates, Current: plan.Current, CurrentLimits: plan.CurrentLimits})
	req.CommitMessage = fmt.Sprintf("chore(sartor): raise resources of %s %s/%s, which ran short", req.Target.Kind, req.Target.Namespace, req.Target.Name)
	if c := req.Workload.Component; c != "" {
		req.CommitMessage += " (" + c + ")"
	}
	if req.Cluster != "" {
		req.CommitMessage += " in " + req.Cluster
	}
	out.Request = req
	return out, nil
}

// describeRaise lets a request that only raises values describe them. One that somebody had to
// approve can't do that by itself.
func describeRaise(t *autoscalingv1alpha1.Tailoring, req *writeback.Request) {
	if req.Raise == nil || req.Raise.Describe != nil {
		return
	}
	raise, target, git := req.Raise, req.TargetName(), req.Provider
	_, asked := RecordsOf(req.Updates, nil)
	raise.Describe = func(p writeback.Plan) string {
		p.Notes = raise.Notes
		return withHigher(raise.Why, asked, p) + buildPRBody(t, p, target, git, true)
	}
}

// LiveNow returns the requests and limits that the containers of t have now.
func (e *Engine) LiveNow(ctx context.Context, t *autoscalingv1alpha1.Tailoring, logger logr.Logger) (map[string]autoscalingv1alpha1.ResourceRequirements, error) {
	c, failed := e.collect(ctx, t.DeepCopy(), logger)
	if failed != nil {
		return nil, errors.New(failed.message)
	}
	return c.view.Current, nil
}

// raiseBlocked returns why the values can't be sent to Git, although they are known.
func (e *Engine) raiseBlocked(t *autoscalingv1alpha1.Tailoring) *Blocked {
	if b := e.blocked(); b != nil {
		return b
	}
	switch s := &t.Status; {
	case e.agent() != nil:
		return &Blocked{Reason: ReasonAppliedWithoutGit, Message: "The agent of the cluster applies the changes of the workload without Git, and a fix only goes into a pull request"}
	case t.Spec.Paused:
		return &Blocked{Reason: reasonPaused, Message: "The workload is paused, so Sartor opens no pull requests for it"}
	case s.Ignored:
		return &Blocked{Reason: ReasonIgnored, Message: fmt.Sprintf("The last %s of the workload was closed with the label %s, so Sartor opens no more",
			PullRequestWording(s).Name, SartorIgnoreLabel)}
	}
	if c := OtherTargetPullRequest(t); c != nil {
		return &Blocked{Reason: ReasonOtherTargetPullRequest, Message: "A pull request for " + c.Target.String() + " is still open: " + c.PRUrl + ". Merge or close it"}
	}
	return nil
}

// shortOnly returns the recommendations of the containers that ran short, only with what
// they ran short of.
func (e *Engine) shortOnly(t *autoscalingv1alpha1.Tailoring, basis *Basis, short []Short) ([]autoscalingv1alpha1.ContainerRecommendation, error) {
	var out []autoscalingv1alpha1.ContainerRecommendation
	var refused *NoRaise
	for _, s := range short {
		all := t.Status.LastAnalysis.Containers
		i := slices.IndexFunc(all, func(c autoscalingv1alpha1.ContainerRecommendation) bool { return c.Name == s.Container })
		switch {
		case slices.Contains(t.Spec.ExcludeContainers, s.Container):
			refused = &NoRaise{ReasonExcluded, "The container " + s.Container + " is excluded, so Sartor doesn't change it"}
			continue
		case i < 0:
			refused = &NoRaise{ReasonNotAnalyzed, "There is no usage of the container " + s.Container + ", so Sartor can't tell what it needs"}
			continue
		case !t.WritesRole(all[i].Role):
			refused = &NoRaise{ReasonExcluded, "The container " + s.Container + " is an init container, and Sartor is told not to change those"}
			continue
		}
		c := *all[i].DeepCopy()
		now, want := c.Current, c.Recommended
		c.Recommended = autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{}, Limits: &autoscalingv1alpha1.ResourceValues{}}
		if s.Memory {
			if basis.KilledAt[s.Container] == nil {
				refused = &NoRaise{ReasonLimitUnknown, "It isn't known how much memory the container " + s.Container + " had when it was killed, so Sartor can't tell how much more it needs"}
				if !s.CPU {
					continue
				}
			} else {
				c.Recommended.Requests.Memory, c.Recommended.Limits.Memory = memoryIn(want.Requests), memoryIn(want.Limits)
			}
		}
		if s.CPU {
			switch {
			case cpuIn(now.Limits) == nil && !s.Memory:
				refused = &NoRaise{ReasonNoCPULimit, "The container " + s.Container + " has no CPU limit of its own, so there is none to raise"}
				continue
			case basis.ThrottledAt[s.Container] == nil && !s.Memory:
				refused = &NoRaise{ReasonLimitUnknown, "It isn't known at which CPU limit the container " + s.Container + " was slowed down, so Sartor can't tell how much more it needs"}
				continue
			}
			// The live request only makes the limit pass a LimitRange.
			c.Recommended.Requests.CPU, c.Recommended.Limits.CPU = cpuIn(now.Requests), cpuIn(want.Limits)
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		if refused == nil {
			refused = &NoRaise{ReasonNotAnalyzed, "No container ran short"}
		}
		return nil, refused
	}
	return out, nil
}

// onlyHigher returns the values of updates that are above the live ones, or that the agent
// has raised already. A higher request alone doesn't help a container that ran into its limit,
// and neither does a limit that it was killed at.
func onlyHigher(updates []writer.ResourceUpdate, basis *Basis, short []Short) []writer.ResourceUpdate {
	var out []writer.ResourceUpdate
	for _, u := range updates {
		s := shortOf(short, u.ContainerName)
		if s == nil {
			continue
		}
		now, killedAt := basis.Live[u.ContainerName], basis.KilledAt[u.ContainerName]
		higher := func(v, live *resource.Quantity, patched bool) *resource.Quantity {
			if v == nil || live != nil && v.Cmp(*live) <= 0 && (!patched || v.Cmp(*live) < 0) {
				return nil
			}
			return v
		}
		requests, limits := writer.ResourceValues{}, writer.ResourceValues{}
		if u.Requests != nil {
			requests = writer.ResourceValues{CPU: higher(u.Requests.CPU, cpuIn(now.Requests), false), Memory: higher(u.Requests.Memory, memoryIn(now.Requests), false)}
		}
		if u.Limits != nil {
			limits = writer.ResourceValues{CPU: higher(u.Limits.CPU, cpuIn(now.Limits), false), Memory: higher(u.Limits.Memory, memoryIn(now.Limits), s.Patched != nil)}
		}
		if killedAt != nil && limits.Memory != nil && limits.Memory.Cmp(*killedAt) <= 0 || memoryIn(now.Limits) != nil && limits.Memory == nil {
			requests.Memory, limits.Memory = nil, nil
		}
		if cpuIn(now.Limits) != nil && limits.CPU == nil {
			requests.CPU = nil
		}
		u.Requests, u.Limits = nil, nil
		if requests != (writer.ResourceValues{}) {
			u.Requests = &requests
		}
		if limits != (writer.ResourceValues{}) {
			u.Limits = &limits
		}
		if u.Requests != nil || u.Limits != nil {
			out = append(out, u)
		}
	}
	return out
}

func nothingHigher(recommendations []autoscalingv1alpha1.ContainerRecommendation, basis *Basis, guard writeback.Guard, short []Short) *NoRaise {
	for _, c := range recommendations {
		s, now := shortOf(short, c.Name), basis.Live[c.Name]
		for _, v := range []struct {
			what      string
			ran       bool
			live, max *resource.Quantity
		}{
			{"memory", s.Memory, cmp.Or(memoryIn(now.Limits), memoryIn(now.Requests)), guard.MaxMemory},
			{"CPU", s.CPU, cpuIn(now.Limits), guard.MaxCPU},
		} {
			if v.ran && v.live != nil && v.max != nil && v.live.Cmp(*v.max) >= 0 {
				return &NoRaise{ReasonGuardrailLimit, fmt.Sprintf("The container %s has %s of %s already, and the settings allow at most %s", c.Name, v.live, v.what, v.max)}
			}
		}
		if at, limit := basis.KilledAt[c.Name], memoryIn(now.Limits); s.Memory && at != nil && limit != nil && limit.Cmp(*at) <= 0 {
			return &NoRaise{ReasonGuardrailLimit, fmt.Sprintf("The container %s was killed with %s of memory, and the settings don't allow it more than that", c.Name, at)}
		}
		if at, limit := basis.ThrottledAt[c.Name], cpuIn(now.Limits); s.CPU && !s.Memory && at != nil && limit != nil && limit.Cmp(*at) <= 0 {
			return &NoRaise{ReasonNotOften, "The container " + c.Name + " was slowed down around the alert, but not often enough in the whole time that Sartor looks at to need a higher limit"}
		}
	}
	return &NoRaise{ReasonEnoughAlready, "The workload has more now than when it ran short, so Sartor waits for whether that is enough"}
}

// changedValues returns the values that u changes, before and after.
func changedValues(u writer.ResourceUpdate, live autoscalingv1alpha1.ResourceRequirements, short []Short) (before, after autoscalingv1alpha1.ContainerResourcesRecord) {
	before.Name, after.Name = u.ContainerName, u.ContainerName
	if r := u.Requests; r != nil {
		after.Requests = &autoscalingv1alpha1.ResourceValues{CPU: r.CPU, Memory: r.Memory}
		before.Requests = only(after.Requests, live.Requests)
	}
	if l := u.Limits; l != nil {
		after.Limits = &autoscalingv1alpha1.ResourceValues{CPU: l.CPU, Memory: l.Memory}
		before.Limits = only(after.Limits, live.Limits)
		if s := shortOf(short, u.ContainerName); l.Memory != nil && s.Patched != nil {
			before.Limits.Memory = s.Patched
		}
	}
	return before, after
}

func only(changed, live *autoscalingv1alpha1.ResourceValues) *autoscalingv1alpha1.ResourceValues {
	out := &autoscalingv1alpha1.ResourceValues{}
	if changed.CPU != nil {
		out.CPU = cpuIn(live)
	}
	if changed.Memory != nil {
		out.Memory = memoryIn(live)
	}
	return out
}

func shortOf(short []Short, container string) *Short {
	for i := range short {
		if short[i].Container == container {
			return &short[i]
		}
	}
	return nil
}

// WriteRaise writes req, which PlanRaise has made, and saves that. The result is Unchanged
// without a pull request when Git has all of it already.
func (e *Engine) WriteRaise(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, req writeback.Request,
	save func(change func(*autoscalingv1alpha1.Tailoring)) error,
) (*writeback.Result, error) {
	result, err := e.ApplyToGit(ctx, t, atelier, &req)
	if err != nil {
		return nil, err
	}
	err = save(func(current *autoscalingv1alpha1.Tailoring) {
		if result.PR == nil {
			return
		}
		// The signals from before the change are those of the newer analysis: the last one
		// that was saved can be from before the container ran short.
		last := current.Status.LastAnalysis
		if last == nil || last.Timestamp.Before(&t.Status.LastAnalysis.Timestamp) {
			current.Status.LastAnalysis = t.Status.LastAnalysis
		}
		e.RecordWriteBack(current, req, result)
		current.Status.LastAnalysis = last
		RecordPRMessage(current, req, result)
	})
	if err != nil {
		return result, errors.Join(errors.New("it was written to Git, but not saved"), err)
	}
	return result, nil
}

func cpuIn(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity {
	if v == nil {
		return nil
	}
	return v.CPU
}

func memoryIn(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity {
	if v == nil {
		return nil
	}
	return v.Memory
}
