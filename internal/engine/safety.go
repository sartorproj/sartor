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
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

const (
	// ConditionTypeUnderProvisioned reports that the workload has too little
	// cpu or memory: OOM kills, cpu throttling, or requests below its needs.
	ConditionTypeUnderProvisioned = "UnderProvisioned"

	// ReasonWriteBackSkipped is the reason of the Ready condition when no
	// container was written, because the values would have taken resources
	// from a container that ran short of them, or because the confidence is
	// too low to lower anything.
	ReasonWriteBackSkipped = "WriteBackSkipped"

	// ConditionTypePRNeedsCheck is only there while the open pull request has values
	// that are or may be too low, and Sartor leaves them as they are.
	ConditionTypePRNeedsCheck = "PRNeedsCheck"
	// ReasonValuesTooLow is its reason.
	ReasonValuesTooLow = "ValuesTooLow"
)

// setProvisioning records whether the workload has too much or too little.
func (e *Engine) setProvisioning(t *autoscalingv1alpha1.Tailoring, p analysis.Provisioning) {
	t.Status.Provisioning = p.State
	status := metav1.ConditionUnknown
	if p.Under != nil {
		status = metav1.ConditionFalse
		if *p.Under {
			status = metav1.ConditionTrue
		}
	}
	e.setCondition(t, ConditionTypeUnderProvisioned, status, p.Reason, p.Message)
}

// noShrink returns the containers of the last analysis whose cpu or memory
// write-back must not lower.
func noShrink(ex *autoscalingv1alpha1.RecommendationExplanation) map[string]writeback.NoShrink {
	out := map[string]writeback.NoShrink{}
	for _, c := range ex.Containers {
		for _, g := range c.Guards {
			n := out[c.Name]
			switch g.Guard {
			case autoscalingv1alpha1.GuardOOMHistory:
				n.Memory = "the container " + strategy.OOMText(maybeKilled(&g))
			case autoscalingv1alpha1.GuardCPUThrottling:
				n.CPU = "the container was throttled"
			default:
				continue
			}
			out[c.Name] = n
		}
	}
	return out
}

// maybeKilled reports whether g protects a container only because its OOM kills could not be read.
func maybeKilled(g *autoscalingv1alpha1.AppliedGuard) bool {
	return g.Guard == autoscalingv1alpha1.GuardOOMHistory && strings.Contains(g.Message, strategy.OOMText(true))
}

// KillsUnread reports whether the last analysis could not read the OOM kills of a container. Its
// memory is then only kept, and the next analysis can lower it. Until all can be read, nothing is
// written that nobody has approved, also when an OOM kill of another container is known.
func KillsUnread(t *autoscalingv1alpha1.Tailoring) bool { return killsUnread(t.Status.LastAnalysis) }

func killsUnread(a *autoscalingv1alpha1.AnalysisResult) bool {
	return a != nil && a.Explanation != nil && slices.ContainsFunc(a.Explanation.Containers, func(c autoscalingv1alpha1.ContainerExplanation) bool {
		return slices.ContainsFunc(c.Guards, func(g autoscalingv1alpha1.AppliedGuard) bool { return maybeKilled(&g) })
	})
}

// skippedText describes the containers write-back left alone; empty when none.
func skippedText(plan writeback.Plan) string {
	parts := make([]string, 0, len(plan.Skipped))
	for _, name := range slices.Sorted(maps.Keys(plan.Skipped)) {
		parts = append(parts, fmt.Sprintf("container %s was not written: %s", name, plan.Skipped[name]))
	}
	return strings.Join(parts, "; ")
}

// skippedMessage is the Ready message of a write-back that left containers
// alone.
func skippedMessage(plan writeback.Plan) string {
	return "Recommendations calculated, but " + skippedText(plan)
}

// withholdWriteBack reports why the recommendation is not written now. The one
// thing that does not wait is a value in the open pull request that is too low by
// now: merging it would make things worse.
func (e *Engine) withholdWriteBack(
	ctx context.Context,
	tailoring *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements,
	reason, message string,
	logger logr.Logger,
) {
	behind := e.compareWithGit(ctx, tailoring, atelier, live, logger)
	if behind != nil {
		e.setKept(tailoring, behind.kept)
	}
	if kept := KeptInGit(tailoring); kept != "" {
		message += ". " + kept
	}
	result, note, err := e.correctOpenPullRequest(ctx, tailoring, atelier, live, behind, logger)
	if err != nil {
		logger.Error(err, "Failed to correct the open pull request")
		problem := "it may lower values of a container that ran short"
		if ex := tailoring.Status.LastAnalysis.Explanation; ex == nil || len(noShrink(ex)) == 0 {
			problem = "some of its values may be too low by now"
		}
		problem = fmt.Sprintf("Check %s before merging it: %s, and it could not be corrected: %v",
			PullRequestWording(&tailoring.Status).Numbered(tailoring.Status.PRNumber), problem, err)
		e.setCondition(tailoring, ConditionTypeReady, metav1.ConditionFalse, ReasonWriteBackFailed, problem)
		e.setNeedsCheck(tailoring, problem)
		return
	}
	e.setReady(tailoring, reason, message+note, result, string(atelier.Spec.GitProvider.Type))
}

// setReady sets the Ready condition after the open pull request was looked at. What to
// check in it is a condition of its own as well, which is shown next to the pull request.
func (e *Engine) setReady(t *autoscalingv1alpha1.Tailoring, reason, message string, result *writeback.Result, providerType string) {
	check := checkText(result, providerType) + unknownText(t)
	e.setCondition(t, ConditionTypeReady, metav1.ConditionTrue, reason, message+correctedText(result, providerType)+check)
	e.setNeedsCheck(t, strings.TrimPrefix(check, ". "))
}

func (e *Engine) setNeedsCheck(t *autoscalingv1alpha1.Tailoring, message string) {
	if message == "" {
		meta.RemoveStatusCondition(&t.Status.Conditions, ConditionTypePRNeedsCheck)
		return
	}
	e.setCondition(t, ConditionTypePRNeedsCheck, metav1.ConditionTrue, ReasonValuesTooLow, message)
}

// unknownText names the requests that the open pull request lowers while their scaling
// target waits. Until that is over, nothing says how much the workload needs.
func unknownText(t *autoscalingv1alpha1.Tailoring) (text string) {
	s := &t.Status
	open := openChange(s)
	if open == nil || s.LastAnalysis == nil {
		return ""
	}
	for _, target := range conversionOf(t) {
		if target.State != autoscalingv1alpha1.TargetWaiting {
			continue
		}
		var lowered []string
		for _, w := range open.Written {
			i := slices.IndexFunc(s.LastAnalysis.Containers, func(c autoscalingv1alpha1.ContainerRecommendation) bool { return c.Name == w.Name })
			if i < 0 || target.Container != "" && target.Container != w.Name {
				continue
			}
			written, live := valueOf(w.Requests, target.Resource), valueOf(s.LastAnalysis.Containers[i].Current.Requests, target.Resource)
			if below(written, live) {
				lowered = append(lowered, fmt.Sprintf("the %s request of container %s from %s to %s", target.Resource, w.Name, live, written))
			}
		}
		if len(lowered) == 0 {
			continue
		}
		text += fmt.Sprintf(". Check %s before merging it: it lowers %s. Sartor can't tell now whether that is enough and doesn't raise it",
			PullRequestWording(s).Numbered(s.PRNumber), strings.Join(lowered, " and "))
		if why := strings.TrimSuffix(target.Message, "."); why != "" {
			text += ". The reason: " + why
		}
	}
	return text
}

func valueOf(v *autoscalingv1alpha1.ResourceValues, res string) *resource.Quantity {
	switch {
	case v == nil:
		return nil
	case res == scaling.ResourceCPU:
		return v.CPU
	}
	return v.Memory
}

// correctOpenPullRequest sets the values the open pull request lowers for
// containers that ran short back to the live ones, and raises those that are clearly
// below what would be written now. With behind, it also stops lowering what Git is ahead with.
// It does not start the cooldown again, which would delay the next change. When that isn't
// allowed, it returns what was done instead, to continue a message.
func (e *Engine) correctOpenPullRequest(
	ctx context.Context,
	tailoring *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements,
	behind *behindGit,
	logger logr.Logger,
) (*writeback.Result, string, error) {
	s := &tailoring.Status
	req, short, low, err := e.openTooLow(ctx, tailoring, atelier, live, logger)
	if err != nil || !low && (behind == nil || !behind.lowers) {
		return nil, "", err
	}
	message := "chore(sartor): raise %s %s/%s, which needs more now"
	switch {
	case !low:
		req = behind.req
		req.MinChangePercent = MinChangePercent(atelier)
		message = "chore(sartor): stop lowering what Git has for %s %s/%s"
	case short:
		message = "chore(sartor): stop lowering %s %s/%s, which ran short of resources"
	}
	req.Autoscaler = nil
	req.CommitMessage = fmt.Sprintf(message, req.Target.Kind, req.Target.Namespace, req.Target.Name)
	if component := req.Workload.Component; component != "" {
		req.CommitMessage += " (" + component + ")"
	}
	if req.Cluster != "" {
		req.CommitMessage += " in " + req.Cluster
	}
	result, err := e.writeToGit(ctx, tailoring, atelier, &req, true, func(gitProvider provider.Provider, _ time.Time) (*writeback.Result, error) {
		return writeback.CorrectOpen(ctx, gitProvider, req, func(plan writeback.Plan) string {
			return fixReason(tailoring, plan) + writer.GeneratePRDescriptionDetailed(plan.Updates, prDescriptionOptions(tailoring, plan, req.TargetName(), req.Provider))
		})
	})
	var refused *NotAllowedError
	if errors.As(err, &refused) {
		if refused.Reason == ReasonWaitingForApproval {
			return nil, ". " + refused.Message, nil
		}
		return nil, "", nil
	}
	if errors.Is(err, writeback.ErrOtherTarget) {
		return nil, "", nil
	}
	if result != nil && result.CommitSHA != "" {
		logger.Info("Corrected the open pull request", "pr", result.PR.URL,
			"corrected", slices.Concat(result.Shortfall.Corrected, result.Shortfall.NoLonger(), result.Shortfall.Raised))
	}
	if result != nil && result.PR != nil && (result.CommitSHA != "" || len(result.Shortfall.Found) > 0) {
		req.Updates = nil
		recordWrittenChange(s, req, result, e.Clock())
	}
	return result, "", err
}

// openTooLow tells whether the open pull request lowers values of containers that ran short, or
// has some that are clearly below what would be written now, and returns the request that corrects it.
func (e *Engine) openTooLow(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements, logger logr.Logger,
) (req writeback.Request, short, low bool, err error) {
	s := &t.Status
	if !e.EnableGitWriteBack || s.Ignored || s.PRNumber == 0 || s.PRState != autoscalingv1alpha1.PRStateOpen || s.LastAnalysis == nil {
		return req, false, false, nil
	}
	short = s.LastAnalysis.Explanation != nil && len(noShrink(s.LastAnalysis.Explanation)) > 0
	if !short && !openBelowRecommended(s) {
		return req, false, false, nil
	}
	req, plan, err := e.PrepareWriteBack(ctx, t, atelier, live, logger)
	if err != nil {
		return req, short, false, err
	}
	req.Needed, req.MinChangePercent = needed(t, plan), MinChangePercent(atelier)
	return req, short, writeback.OpenLowers(req), nil
}

// openBelowRecommended reports whether the open pull request has a value below the
// recommendation. Without one, nothing else is read or calculated.
func openBelowRecommended(s *autoscalingv1alpha1.TailoringStatus) bool {
	open := openChange(s)
	if open == nil {
		return false
	}
	low := func(written, recommended *autoscalingv1alpha1.ResourceValues) bool {
		return written != nil && recommended != nil && (below(written.CPU, recommended.CPU) || below(written.Memory, recommended.Memory))
	}
	return slices.ContainsFunc(s.LastAnalysis.Containers, func(c autoscalingv1alpha1.ContainerRecommendation) bool {
		// Containers can share their values in Git, so any of them counts.
		return slices.ContainsFunc(open.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool {
			return low(w.Requests, c.Recommended.Requests) || low(w.Limits, c.Recommended.Limits)
		})
	})
}

// needed returns by container what plan writes. While a scaling target waits, its
// resource is only the live value, which says nothing about what the workload needs,
// unless it is raised.
func needed(t *autoscalingv1alpha1.Tailoring, plan writeback.Plan) map[string]writer.ResourceUpdate {
	out := make(map[string]writer.ResourceUpdate, len(plan.Updates))
	for _, u := range plan.Updates {
		need := writer.ResourceUpdate{Requests: &writer.ResourceValues{}, Limits: &writer.ResourceValues{}}
		if u.Requests != nil {
			*need.Requests = *u.Requests
		}
		if u.Limits != nil {
			*need.Limits = *u.Limits
		}
		for _, target := range conversionOf(t) {
			if target.State != autoscalingv1alpha1.TargetWaiting || target.Container != "" && target.Container != u.ContainerName {
				continue
			}
			request, limit := writerValue(need.Requests, target.Resource), writerValue(need.Limits, target.Resource)
			if request == nil || limit == nil {
				continue
			}
			live := writerValue(plan.Current[u.ContainerName], target.Resource)
			if live == nil || !below(*live, *request) {
				*request, *limit = nil, nil
			}
		}
		out[u.ContainerName] = need
	}
	return out
}

// ShortfallText continues a message with what was done about an open pull
// request with values that are too low; empty when it has none.
func ShortfallText(result *writeback.Result, providerType string) string {
	return correctedText(result, providerType) + checkText(result, providerType)
}

func correctedText(result *writeback.Result, providerType string) string {
	if result == nil || result.PR == nil || result.Shortfall == nil {
		return ""
	}
	text, wording := "", provider.WordingFor(providerType)
	if lowered := slices.Concat(result.Shortfall.Corrected, result.Shortfall.NoLonger()); result.CommitSHA != "" && len(lowered) > 0 {
		text += fmt.Sprintf(". %s was corrected: it no longer lowers %s",
			provider.Sentence(wording.Numbered(result.PR.Number)), strings.Join(lowered, "; "))
	}
	if result.CommitSHA != "" && len(result.Shortfall.Raised) > 0 {
		text += fmt.Sprintf(". %s was updated, because the workload needs more now: it raises %s",
			provider.Sentence(wording.Numbered(result.PR.Number)), strings.Join(result.Shortfall.Raised, "; "))
		if result.Shortfall.CanClose {
			text += ". What it still changes is less than minChangePercent, so it can be closed"
		}
	}
	return text + emptyText(result, wording)
}

// checkText says which low values were left as they are.
func checkText(result *writeback.Result, providerType string) string {
	if result == nil || result.PR == nil || result.Shortfall == nil {
		return ""
	}
	text, wording := "", provider.WordingFor(providerType)
	if len(result.Shortfall.Edited) > 0 {
		text += fmt.Sprintf(". Check %s before merging it: it sets %s. Somebody else changed this, so Sartor left it as it is",
			wording.Numbered(result.PR.Number), strings.Join(result.Shortfall.Edited, "; "))
	}
	if len(result.Shortfall.Kept) > 0 {
		text += fmt.Sprintf(". Check %s before merging it: it lowers %s although the container ran short, "+
			"and Sartor cannot tell that it wrote this, so it left the %s as it is",
			wording.Numbered(result.PR.Number), strings.Join(result.Shortfall.Kept, "; "), wording.Name)
	}
	return text
}
