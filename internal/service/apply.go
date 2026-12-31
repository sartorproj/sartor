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

package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	// MaxApplyWorkloads bounds the workloads one apply_recommendations call
	// may change, so that the Git calls fit in mcpApplyTimeout; the call
	// stops there and returns nextOffset.
	MaxApplyWorkloads = 20
	// MaxListedSkips bounds the skipped workloads apply_recommendations
	// lists; skippedByReason counts all of them.
	MaxListedSkips = 50
)

// Why a workload's recommendation is not applied.
const (
	SkipNoRecommendation = "noRecommendation"
	SkipPaused           = "paused"
	SkipIgnored          = "ignored"
	SkipTargetNotFound   = "targetNotFound"
	SkipPodsDisagree     = "podsDisagree"
	SkipInvalidWriteBack = "invalidWriteBack"
	SkipNoChange         = "noChange"
	SkipRanShort         = "ranShort"
	SkipTargetChanged    = "targetChanged"
	SkipTargetUnknown    = "targetUnknown"
	SkipOtherTargetPR    = "otherTargetPullRequest"
	SkipOwnerTargeted    = "ownerTargeted"
	SkipOverridden       = "resourcesOverridden"
	SkipImmutable        = "targetImmutable"
	SkipRecommendOnly    = "recommendOnly"
)

// Results of one workload of apply_recommendations.
const (
	ResultPlanned = "planned"
	ResultApplied = "applied"
	ResultSkipped = "skipped"
	ResultFailed  = "failed"
)

// ApplyOptions enables apply_recommendations, which writes
// recommendations to Git through the controller's write-back.
type ApplyOptions struct {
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
	// Audit records every workload that is written. Nil records nothing.
	Audit *audit.Log
}

// WriteChecker is a store.Store that can refuse that recommendations for its
// Tailorings are written to Git, with a *RecommendOnlyError.
type WriteChecker interface {
	CheckWrites(ctx context.Context) error
}

// RecommendOnlyError says that the server analyzes a cluster without writing to Git.
type RecommendOnlyError struct{ Cluster string }

func (e *RecommendOnlyError) Error() string {
	return fmt.Sprintf("the server analyzes the Tailorings of the cluster %s and can only recommend for now: it doesn't write to Git", e.Cluster)
}

// checkWrites returns a *RecommendOnlyError when nothing can be applied.
func (s *Service) checkWrites(ctx context.Context) error {
	if checker, ok := s.Store.(WriteChecker); ok {
		return checker.CheckWrites(ctx)
	}
	return nil
}

func (o *ApplyOptions) engine(s *Service) *engine.Engine {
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
		return SkipTargetChanged, fmt.Sprintf("the last analysis is of %s, and the Tailoring now targets %s: wait for the analysis of that workload",
			t.Status.ObservedTarget, t.TargetIdentity())
	case a == nil || len(a.Containers) == 0:
		return SkipNoRecommendation, "no recommendation yet: the Tailoring has not been analyzed, or no container had usage samples"
	case t.Spec.Paused:
		return SkipPaused, "spec.paused is true: recommendations are calculated but never written to Git"
	case t.Status.Ignored:
		return SkipIgnored, "status.ignored is true: the last " + engine.PullRequestWording(&t.Status).Name + " was closed with the sartor-ignore label"
	case !t.Status.TargetFound:
		return SkipTargetNotFound, "status.targetFound is false: the target workload was not found by the last reconciliation"
	}
	if c := meta.FindStatusCondition(t.Status.Conditions, engine.ConditionTypeReady); c != nil {
		switch c.Reason {
		case engine.ReasonPodsDisagree:
			return SkipPodsDisagree, "the workload's pods report different requests or limits (for example during a rollout); " +
				"the controller writes nothing until the next analysis"
		case engine.ReasonOwnerTargeted:
			return SkipOwnerTargeted, c.Message
		case engine.ReasonResourcesOverridden:
			return SkipOverridden, c.Message
		case engine.ReasonTargetImmutable:
			return SkipImmutable, c.Message
		}
	}
	if engine.AnalysisTargetUnknown(t) {
		return SkipTargetUnknown, "the spec was edited after the last analysis, which does not say which workload it is of; it can be applied after the next successful analysis"
	}
	if c := engine.OtherTargetPullRequest(t); c != nil {
		return SkipOtherTargetPR, fmt.Sprintf("%s for %s is still open; merge or close it, so that the values for %s get their own",
			provider.WordingFor(c.Provider).Numbered(c.PRNumber), c.Target, t.TargetIdentity())
	}
	if a.Explanation == nil {
		switch wb := t.Spec.WriteBack; {
		case wb.HelmValuePath != "" && (wb.Type == autoscalingv1alpha1.WriteBackTypeHelm || wb.Type == autoscalingv1alpha1.WriteBackTypeFluxHelmRelease):
			return SkipNoRecommendation, "the last analysis did not record every container of the workload, so it is not known " +
				"whose values spec.writeBack.helmValuePath holds; wait for the next analysis"
		case wb.Type == autoscalingv1alpha1.WriteBackTypeFluxKustomization:
			return SkipNoRecommendation, "the last analysis did not record every container of the workload, so it is not known " +
				"which ones the patches change; wait for the next analysis"
		}
	}
	return "", ""
}

// ResourceChange is one value apply_recommendations writes.
type ResourceChange struct {
	Container string `json:"container"`
	// Field is requests or limits.
	Field string `json:"field"`
	// Resource is cpu or memory.
	Resource string `json:"resource"`
	// From is the current value; empty when the workload sets none.
	From string `json:"from,omitempty"`
	To   string `json:"to"`
}

// ApplyItem is one workload of the apply_recommendations result.
type ApplyItem struct {
	Cluster   string       `json:"cluster"`
	Tailoring TailoringRef `json:"tailoring"`
	Target    Target       `json:"target"`
	// Result is planned (dry run), applied, skipped or failed.
	Result string `json:"result"`
	// Reason is the skip reason, such as paused or noChange.
	Reason string `json:"reason,omitempty"`
	// Message explains a skip or a failure.
	Message string           `json:"message,omitempty"`
	Changes []ResourceChange `json:"changes,omitempty"`
	// Confidence is unset when the workload is skipped for its state.
	Confidence *Confidence `json:"confidence,omitempty"`
	// Notes lists per container what the LimitRange changed in the plan.
	Notes map[string][]string `json:"notes,omitempty"`
	// Outcome is the write-back outcome: Created (new pull request), Updated
	// (commit added to the open pull request) or Unchanged (Git already has
	// the values).
	Outcome     string       `json:"outcome,omitempty"`
	CommitSHA   string       `json:"commitSha,omitempty"`
	PullRequest *PullRequest `json:"pullRequest,omitempty"`
	// Warning reports a problem after a successful write, such as labels that
	// could not be added or a status that could not be recorded.
	Warning string `json:"warning,omitempty"`
}

// ApplyResult is the apply_recommendations result.
type ApplyResult struct {
	// DryRun is true when nothing was written.
	DryRun  bool   `json:"dryRun"`
	Message string `json:"message"`
	// Matched is the number of Tailorings that match the filters.
	Matched int `json:"matched"`
	Offset  int `json:"offset"`
	// NextOffset is set when this call stopped after MaxApplyWorkloads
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
	Workloads []ApplyItem `json:"workloads"`
	// UnlistedSkipped is the number of skipped workloads not listed.
	UnlistedSkipped int `json:"unlistedSkipped,omitempty"`
}

// plannedWrite is a workload apply_recommendations writes back.
type plannedWrite struct {
	Tailoring *autoscalingv1alpha1.Tailoring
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
func planChanges(plan writeback.Plan, live map[string]autoscalingv1alpha1.ResourceRequirements) []ResourceChange {
	var changes []ResourceChange
	add := func(container, field, res string, from, to *resource.Quantity) {
		if to == nil || (from != nil && from.Cmp(*to) == 0) {
			return
		}
		changes = append(changes, ResourceChange{Container: container, Field: field, Resource: res, From: quantityOrEmpty(from), To: to.String()})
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

// Apply plans the write-back of the recommendations that match f, after the
// first offset ones, and with write also writes them to Git. It stops after
// MaxApplyWorkloads workloads that change.
func (s *Service) Apply(
	ctx context.Context, writes *ApplyOptions, f RecommendationFilter, offset int, write bool, logger logr.Logger,
) (ApplyResult, error) {
	items, err := s.listMatchingTailorings(ctx, f)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := s.checkWrites(ctx); err != nil {
		return ApplyResult{}, err
	}
	atelier, err := s.Atelier(ctx)
	if err != nil {
		var nf *NotFoundError
		if errors.As(err, &nf) {
			return ApplyResult{}, errors.New("no Atelier found: the write-back settings are read from the Atelier")
		}
		return ApplyResult{}, fmt.Errorf("reading the Atelier: %w", err)
	}

	r := writes.engine(s)
	out := ApplyResult{
		Matched: len(items), Offset: offset, SkippedByReason: map[string]int{}, Workloads: []ApplyItem{},
	}
	var planned []plannedWrite
	skip := func(item ApplyItem, reason, message string) {
		out.Skipped++
		out.SkippedByReason[reason]++
		if out.Skipped > MaxListedSkips {
			out.UnlistedSkipped++
			return
		}
		item.Result, item.Reason, item.Message = ResultSkipped, reason, message
		out.Workloads = append(out.Workloads, item)
	}
	for i := min(offset, len(items)); i < len(items); i++ {
		if len(planned) == MaxApplyWorkloads {
			out.NextOffset = &i
			break
		}
		t := &items[i]
		ref, target := refsOf(t)
		item := ApplyItem{Cluster: t.Spec.Target.Cluster, Tailoring: ref, Target: target}
		if code, msg := applyBlocker(t); code != "" {
			skip(item, code, msg)
			continue
		}
		live := liveFromAnalysis(t)
		req, plan, err := r.PrepareWriteBack(ctx, t, atelier, live, logger)
		if err != nil {
			skip(item, SkipInvalidWriteBack, err.Error())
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
			skip(item, SkipRanShort, "the containers ran short of cpu or memory, and a safety rail or LimitRange would lower their values (see notes)")
			continue
		}
		if len(item.Changes) == 0 {
			skip(item, SkipNoChange, "after the safety rails and maxChangePercent, the values equal the current ones")
			continue
		}
		item.Result = ResultPlanned
		planned = append(planned, plannedWrite{Tailoring: t, request: req, item: len(out.Workloads)})
		out.Workloads = append(out.Workloads, item)
	}
	out.Planned = len(planned)
	out.DryRun = !write
	if !write || len(planned) == 0 {
		return out, nil
	}

	gitProvider, err := r.GitProvider(ctx, atelier)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("nothing was changed: %w", err)
	}
	for _, p := range planned {
		item := &out.Workloads[p.item]
		s.applyRecorded(ctx, writes.Audit, r, gitProvider, p, item)
		logger.Info("Applied recommendation", "tailoring", p.Tailoring.Namespace+"/"+p.Tailoring.Name,
			"cluster", p.Tailoring.Spec.Target.Cluster, "result", item.Result, "outcome", item.Outcome, "message", item.Message)
		if item.Result == ResultApplied {
			out.Applied++
		} else {
			out.Failed++
		}
	}
	return out, nil
}

// applyRecorded is applyOne with an event before and after it. Without the first
// one nothing is written.
func (s *Service) applyRecorded(
	ctx context.Context, log *audit.Log, r *engine.Engine, p provider.Provider, w plannedWrite, item *ApplyItem,
) {
	target := item.Target
	operation, err := log.Begin(ctx, audit.Event{
		Action: audit.RecommendationApply,
		Object: audit.Object{
			Type: audit.TypeWorkload, Cluster: target.Cluster, Namespace: target.Namespace,
			Group: target.Group, Kind: target.Kind, Name: target.Name, Component: target.Component,
		},
		Details: map[string]any{"tailoring": item.Tailoring, "changes": item.Changes},
	})
	if err != nil {
		item.Result, item.Message = ResultFailed, "nothing was written: "+err.Error()
		return
	}
	failure := "it stopped unexpectedly"
	details := map[string]any{}
	defer func() { operation.End(ctx, failure, details) }()
	s.applyOne(ctx, r, p, w, item)
	failure = ""
	if item.Result != ResultApplied {
		failure = cmp.Or(item.Message, "it failed")
		return
	}
	for name, value := range map[string]string{"outcome": item.Outcome, "commit": item.CommitSHA, "warning": item.Warning} {
		if value != "" {
			details[name] = value
		}
	}
	details["pullRequest"] = item.PullRequest
}

// applyOne writes one planned workload back to Git and records the result
// in the Tailoring status, like the controller does.
func (s *Service) applyOne(ctx context.Context, r *engine.Engine, p provider.Provider, w plannedWrite, item *ApplyItem) {
	if err := ctx.Err(); err != nil {
		item.Result, item.Message = ResultFailed, fmt.Sprintf("not attempted: %v", err)
		return
	}
	key := client.ObjectKeyFromObject(w.Tailoring)
	current, err := s.Store.Tailoring(ctx, key)
	if err != nil {
		item.Result, item.Message = ResultFailed, fmt.Sprintf("nothing was written: reading the Tailoring: %v", err)
		return
	}
	if current.UID != w.Tailoring.UID || current.Generation != w.Tailoring.Generation {
		item.Result, item.Message = ResultFailed, "nothing was written: the Tailoring was edited after the plan was made; call again"
		return
	}
	result, err := writeback.Apply(ctx, p, w.request)
	if err != nil {
		item.Result, item.Message = ResultFailed, err.Error()
		return
	}
	item.Result, item.Outcome, item.CommitSHA = ResultApplied, string(result.Outcome), result.CommitSHA
	item.PullRequest = &PullRequest{Provider: w.request.Provider, Branch: w.request.Branch}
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
