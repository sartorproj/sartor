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

package api

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	// maxApplyWorkloads bounds the workloads one apply_recommendations call
	// may change, so that the Git calls fit in mcpApplyTimeout; the call
	// stops there and returns nextOffset.
	maxApplyWorkloads = 20
	// maxListedSkips bounds the skipped workloads apply_recommendations
	// lists; skippedByReason counts all of them.
	maxListedSkips = 50
)

// Why a workload's recommendation is not applied.
const (
	skipNoRecommendation = "noRecommendation"
	skipPaused           = "paused"
	skipIgnored          = "ignored"
	skipTargetNotFound   = "targetNotFound"
	skipPodsDisagree     = "podsDisagree"
	skipInvalidWriteBack = "invalidWriteBack"
	skipNoChange         = "noChange"
	skipRanShort         = "ranShort"
	skipTargetChanged    = "targetChanged"
	skipTargetUnknown    = "targetUnknown"
	skipOtherTargetPR    = "otherTargetPullRequest"
	skipOwnerTargeted    = "ownerTargeted"
	skipOverridden       = "resourcesOverridden"
	skipImmutable        = "targetImmutable"
)

// Results of one workload of apply_recommendations.
const (
	applyPlanned = "planned"
	applyApplied = "applied"
	applySkipped = "skipped"
	applyFailed  = "failed"
)

// MCPWriteOptions enables apply_recommendations, which writes
// recommendations to Git through the controller's write-back.
type MCPWriteOptions struct {
	// ControllerNamespace is the only namespace the Git credentials Secret
	// referenced by the Atelier is read from.
	ControllerNamespace string
	// WorkloadSource is the controller's --workload-source; it decides how
	// containers missing from the Git file are handled.
	WorkloadSource engine.WorkloadSource
	// TargetKinds is Engine.TargetKinds.
	TargetKinds *targetkind.Registry
	// NewGitProvider creates the Git provider; defaults to
	// engine.DefaultGitProviderFactory.
	NewGitProvider engine.GitProviderFactory
}

func (o *MCPWriteOptions) engine(s *Service) *engine.Engine {
	return &engine.Engine{
		Store:               s.Store,
		Cluster:             s.Cluster,
		ControllerNamespace: o.ControllerNamespace,
		WorkloadSource:      o.WorkloadSource,
		TargetKinds:         o.TargetKinds,
		NewGitProvider:      o.NewGitProvider,
	}
}

// applyBlocker returns why the last analysis of t cannot be written back,
// judged from the Tailoring alone; empty when nothing blocks it.
func applyBlocker(t *autoscalingv1alpha1.Tailoring) (code, message string) {
	a := t.Status.LastAnalysis
	switch {
	case t.TargetChanged():
		return skipTargetChanged, fmt.Sprintf("the last analysis is of %s, and the Tailoring now targets %s: wait for the analysis of that workload",
			t.Status.ObservedTarget, t.TargetIdentity())
	case a == nil || len(a.Containers) == 0:
		return skipNoRecommendation, "no recommendation yet: the Tailoring has not been analyzed, or no container had usage samples"
	case t.Spec.Paused:
		return skipPaused, "spec.paused is true: recommendations are calculated but never written to Git"
	case t.Status.Ignored:
		return skipIgnored, "status.ignored is true: the last " + engine.PullRequestWording(&t.Status).Name + " was closed with the sartor-ignore label"
	case !t.Status.TargetFound:
		return skipTargetNotFound, "status.targetFound is false: the target workload was not found by the last reconciliation"
	}
	if c := meta.FindStatusCondition(t.Status.Conditions, engine.ConditionTypeReady); c != nil {
		switch c.Reason {
		case engine.ReasonPodsDisagree:
			return skipPodsDisagree, "the workload's pods report different requests or limits (for example during a rollout); " +
				"the controller writes nothing until the next analysis"
		case engine.ReasonOwnerTargeted:
			return skipOwnerTargeted, c.Message
		case engine.ReasonResourcesOverridden:
			return skipOverridden, c.Message
		case engine.ReasonTargetImmutable:
			return skipImmutable, c.Message
		}
	}
	if engine.AnalysisTargetUnknown(t) {
		return skipTargetUnknown, "the spec was edited after the last analysis, which does not say which workload it is of; it can be applied after the next successful analysis"
	}
	if c := engine.OtherTargetPullRequest(t); c != nil {
		return skipOtherTargetPR, fmt.Sprintf("%s for %s is still open; merge or close it, so that the values for %s get their own",
			provider.WordingFor(c.Provider).Numbered(c.PRNumber), c.Target, t.TargetIdentity())
	}
	if a.Explanation == nil {
		switch wb := t.Spec.WriteBack; {
		case wb.HelmValuePath != "" && (wb.Type == autoscalingv1alpha1.WriteBackTypeHelm || wb.Type == autoscalingv1alpha1.WriteBackTypeFluxHelmRelease):
			return skipNoRecommendation, "the last analysis did not record every container of the workload, so it is not known " +
				"whose values spec.writeBack.helmValuePath holds; wait for the next analysis"
		case wb.Type == autoscalingv1alpha1.WriteBackTypeFluxKustomization:
			return skipNoRecommendation, "the last analysis did not record every container of the workload, so it is not known " +
				"which ones the patches change; wait for the next analysis"
		}
	}
	return "", ""
}

// MCPResourceChange is one value apply_recommendations writes.
type MCPResourceChange struct {
	Container string `json:"container"`
	// Field is requests or limits.
	Field string `json:"field"`
	// Resource is cpu or memory.
	Resource string `json:"resource"`
	// From is the current value; empty when the workload sets none.
	From string `json:"from,omitempty"`
	To   string `json:"to"`
}

// MCPApplyItem is one workload of the apply_recommendations result.
type MCPApplyItem struct {
	Cluster   string          `json:"cluster"`
	Tailoring MCPTailoringRef `json:"tailoring"`
	Target    MCPTarget       `json:"target"`
	// Result is planned (dry run), applied, skipped or failed.
	Result string `json:"result"`
	// Reason is the skip reason, such as paused or noChange.
	Reason string `json:"reason,omitempty"`
	// Message explains a skip or a failure.
	Message string              `json:"message,omitempty"`
	Changes []MCPResourceChange `json:"changes,omitempty"`
	// Confidence is unset when the workload is skipped for its state.
	Confidence *MCPConfidence `json:"confidence,omitempty"`
	// Notes lists per container what the LimitRange changed in the plan.
	Notes map[string][]string `json:"notes,omitempty"`
	// Outcome is the write-back outcome: Created (new pull request), Updated
	// (commit added to the open pull request) or Unchanged (Git already has
	// the values).
	Outcome     string          `json:"outcome,omitempty"`
	CommitSHA   string          `json:"commitSha,omitempty"`
	PullRequest *MCPPullRequest `json:"pullRequest,omitempty"`
	// Warning reports a problem after a successful write, such as labels that
	// could not be added or a status that could not be recorded.
	Warning string `json:"warning,omitempty"`
}

// MCPApplyResult is the apply_recommendations result.
type MCPApplyResult struct {
	// DryRun is true when nothing was written.
	DryRun  bool   `json:"dryRun"`
	Message string `json:"message"`
	// Matched is the number of Tailorings that match the filters.
	Matched int `json:"matched"`
	Offset  int `json:"offset"`
	// NextOffset is set when this call stopped after maxApplyWorkloads
	// planned workloads; the following matching workloads were not examined.
	NextOffset *int `json:"nextOffset,omitempty"`
	// Planned is the number of workloads with values to write.
	Planned int `json:"planned"`
	Applied int `json:"applied"`
	Skipped int `json:"skipped"`
	Failed  int `json:"failed"`
	// SkippedByReason counts the skipped workloads by reason, including the
	// ones not listed in Workloads.
	SkippedByReason map[string]int `json:"skippedByReason"`
	// Workloads lists the planned, applied and failed workloads and at most
	// 50 skipped ones.
	Workloads []MCPApplyItem `json:"workloads"`
	// UnlistedSkipped is the number of skipped workloads not listed.
	UnlistedSkipped int `json:"unlistedSkipped,omitempty"`
}

// plannedWrite is a workload apply_recommendations writes back.
type plannedWrite struct {
	tailoring *autoscalingv1alpha1.Tailoring
	request   writeback.Request
	item      int
}

func quantityOrEmpty(q *resource.Quantity) string {
	if q == nil {
		return ""
	}
	return q.String()
}

// planChanges lists the values of plan that differ from live.
func planChanges(plan writeback.Plan, live map[string]autoscalingv1alpha1.ResourceRequirements) []MCPResourceChange {
	var changes []MCPResourceChange
	add := func(container, field, res string, from, to *resource.Quantity) {
		if to == nil || (from != nil && from.Cmp(*to) == 0) {
			return
		}
		changes = append(changes, MCPResourceChange{Container: container, Field: field, Resource: res, From: quantityOrEmpty(from), To: to.String()})
	}
	for _, u := range plan.Updates {
		cur := live[u.ContainerName]
		var curReq, curLim autoscalingv1alpha1.ResourceValues
		if cur.Requests != nil {
			curReq = *cur.Requests
		}
		if cur.Limits != nil {
			curLim = *cur.Limits
		}
		if u.Requests != nil {
			add(u.ContainerName, "requests", "cpu", curReq.CPU, u.Requests.CPU)
			add(u.ContainerName, "requests", "memory", curReq.Memory, u.Requests.Memory)
		}
		if u.Limits != nil {
			add(u.ContainerName, "limits", "cpu", curLim.CPU, u.Limits.CPU)
			add(u.ContainerName, "limits", "memory", curLim.Memory, u.Limits.Memory)
		}
	}
	return changes
}

// liveFromAnalysis returns the requests and limits the last analysis saw,
// which its recommendation was calculated against. Containers without a
// recommendation are only named by the explanation and have no values.
func liveFromAnalysis(t *autoscalingv1alpha1.Tailoring) map[string]autoscalingv1alpha1.ResourceRequirements {
	live := map[string]autoscalingv1alpha1.ResourceRequirements{}
	for _, c := range t.Status.LastAnalysis.Containers {
		live[c.Name] = c.Current
	}
	if ex := t.Status.LastAnalysis.Explanation; ex != nil {
		for _, c := range ex.Containers {
			if _, ok := live[c.Name]; !ok {
				live[c.Name] = autoscalingv1alpha1.ResourceRequirements{}
			}
		}
	}
	return live
}

// apply plans the write-back of the recommendations that match f, after the
// first offset ones, and with write also writes them to Git. It stops after
// maxApplyWorkloads workloads that change.
func (s *Service) apply(
	ctx context.Context, writes *MCPWriteOptions, f recommendationFilter, offset int, write bool, logger logr.Logger,
) (MCPApplyResult, error) {
	items, err := s.listMatchingTailorings(ctx, f)
	if err != nil {
		return MCPApplyResult{}, err
	}
	atelier, err := s.getAtelier(ctx)
	if err != nil {
		var nf *NotFoundError
		if errors.As(err, &nf) {
			return MCPApplyResult{}, errors.New("no Atelier found: the write-back settings are read from the Atelier")
		}
		return MCPApplyResult{}, fmt.Errorf("reading the Atelier: %w", err)
	}

	r := writes.engine(s)
	out := MCPApplyResult{
		Matched: len(items), Offset: offset, SkippedByReason: map[string]int{}, Workloads: []MCPApplyItem{},
	}
	var planned []plannedWrite
	skip := func(item MCPApplyItem, reason, message string) {
		out.Skipped++
		out.SkippedByReason[reason]++
		if out.Skipped > maxListedSkips {
			out.UnlistedSkipped++
			return
		}
		item.Result, item.Reason, item.Message = applySkipped, reason, message
		out.Workloads = append(out.Workloads, item)
	}
	for i := min(offset, len(items)); i < len(items); i++ {
		if len(planned) == maxApplyWorkloads {
			out.NextOffset = &i
			break
		}
		t := &items[i]
		ref, target := refsOf(t)
		item := MCPApplyItem{Cluster: t.Spec.Target.Cluster, Tailoring: ref, Target: target}
		if code, msg := applyBlocker(t); code != "" {
			skip(item, code, msg)
			continue
		}
		live := liveFromAnalysis(t)
		req, plan, err := r.PrepareWriteBack(ctx, t, atelier, live, logger)
		if err != nil {
			skip(item, skipInvalidWriteBack, err.Error())
			continue
		}
		item.Changes, item.Confidence = planChanges(plan, live), confidenceOf(t)
		if len(plan.Notes) > 0 {
			item.Notes = plan.Notes
		}
		for name, why := range plan.Skipped {
			if item.Notes == nil {
				item.Notes = map[string][]string{}
			}
			item.Notes[name] = []string{"not written: " + why}
		}
		if len(plan.Updates) == 0 && len(plan.Skipped) > 0 {
			skip(item, skipRanShort, "the containers ran short of cpu or memory, and a safety rail or LimitRange would lower their values (see notes)")
			continue
		}
		if len(item.Changes) == 0 {
			skip(item, skipNoChange, "after the safety rails and maxChangePercent, the values equal the current ones")
			continue
		}
		item.Result = applyPlanned
		planned = append(planned, plannedWrite{tailoring: t, request: req, item: len(out.Workloads)})
		out.Workloads = append(out.Workloads, item)
	}
	out.Planned = len(planned)
	out.DryRun = !write
	if !write || len(planned) == 0 {
		return out, nil
	}

	gitProvider, err := r.GitProvider(ctx, atelier)
	if err != nil {
		return MCPApplyResult{}, fmt.Errorf("nothing was changed: %w", err)
	}
	for _, p := range planned {
		item := &out.Workloads[p.item]
		s.applyOne(ctx, r, gitProvider, p, item)
		logger.Info("Applied recommendation", "tailoring", p.tailoring.Namespace+"/"+p.tailoring.Name,
			"cluster", p.tailoring.Spec.Target.Cluster, "result", item.Result, "outcome", item.Outcome, "message", item.Message)
		if item.Result == applyApplied {
			out.Applied++
		} else {
			out.Failed++
		}
	}
	return out, nil
}

// applyOne writes one planned workload back to Git and records the result
// in the Tailoring status, like the controller does.
func (s *Service) applyOne(ctx context.Context, r *engine.Engine, p provider.Provider, w plannedWrite, item *MCPApplyItem) {
	if err := ctx.Err(); err != nil {
		item.Result, item.Message = applyFailed, fmt.Sprintf("not attempted: %v", err)
		return
	}
	key := client.ObjectKeyFromObject(w.tailoring)
	current, err := s.Store.Tailoring(ctx, key)
	if err != nil {
		item.Result, item.Message = applyFailed, fmt.Sprintf("nothing was written: reading the Tailoring: %v", err)
		return
	}
	if current.UID != w.tailoring.UID || current.Generation != w.tailoring.Generation {
		item.Result, item.Message = applyFailed, "nothing was written: the Tailoring was edited after the plan was made; call again"
		return
	}
	result, err := writeback.Apply(ctx, p, w.request)
	if err != nil {
		item.Result, item.Message = applyFailed, err.Error()
		return
	}
	item.Result, item.Outcome, item.CommitSHA = applyApplied, string(result.Outcome), result.CommitSHA
	item.PullRequest = &MCPPullRequest{Provider: w.request.Provider, Branch: w.request.Branch}
	var warnings []string
	if result.PR != nil {
		item.PullRequest.Number, item.PullRequest.URL = result.PR.Number, result.PR.URL
		item.PullRequest.State = string(autoscalingv1alpha1.PRStateOpen)
		if result.PR.Warning != "" {
			warnings = append(warnings, "the "+provider.WordingFor(w.request.Provider).Name+" was opened, but Sartor "+result.PR.Warning)
		}
	}
	if text := engine.ShortfallText(result, w.request.Provider); text != "" {
		warnings = append(warnings, strings.TrimPrefix(text, ". "))
	}
	err = s.Store.UpdateStatus(ctx, key, func(current *autoscalingv1alpha1.Tailoring) {
		r.RecordWriteBack(current, w.request, result)
		engine.RecordPRMessage(current, w.request, result)
	})
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("written to Git, but the Tailoring status could not be updated: %v", err))
	}
	item.Warning = strings.Join(warnings, "; ")
}
