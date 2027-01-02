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
	"maps"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/store"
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
	SkipKillsUnread      = "signalsUnavailable"
	SkipInvalidWriteBack = "invalidWriteBack"
	SkipNoChange         = "noChange"
	SkipNotInPlace       = "notInPlace"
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
	// Allowed is asked before each workload is written, because the right can be gone by then. Nil allows all.
	Allowed func(cluster, namespace string) error
	// Audit records every workload that is written. Nil records nothing.
	Audit *audit.Log
}

// FleetStore is a store.Store with the Tailorings of several clusters, which are
// store.InCluster. A server analyzes most of them.
type FleetStore interface {
	store.Store
	// CheckWrites returns a *RecommendOnlyError when nothing can be written for any of them.
	CheckWrites(ctx context.Context) error
	// CheckWritesIn is that for the Tailorings in one cluster.
	CheckWritesIn(ctx context.Context, cluster string) error
	// Controlled returns the store of a cluster whose Tailorings a controller
	// analyzes and that can still be written from here, or nil.
	Controlled(ctx context.Context, cluster string) (store.Store, error)
	// WithEngine calls fn with what the server knows about a Tailoring in a cluster
	// now. With write, nobody else writes for it meanwhile.
	WithEngine(ctx context.Context, cluster string, key types.NamespacedName, write bool, fn func(context.Context, *Writing) error) error
}

// Writing is a Tailoring whose recommendation can be written to Git.
type Writing struct {
	Engine *engine.Engine
	// Tailoring and Atelier have the settings that count, also those from policies.
	Tailoring *autoscalingv1alpha1.Tailoring
	Atelier   *autoscalingv1alpha1.Atelier
	// Blocked says why nothing may be written, or is nil.
	Blocked *engine.Blocked
	// Save keeps what was written in the status.
	Save func(ctx context.Context, key types.NamespacedName, change func(*autoscalingv1alpha1.Tailoring)) error
}

// WritesOff is why a server that analyzes clusters changes nothing. The name of the flag only
// speaks of Git.
const WritesOff = "it was started without --enable-git-writeback. This flag allows all changes: pull requests, and " +
	"also those that an agent applies without Git, which need no Git provider"

// RecommendOnlyError says that the server analyzes a cluster and may change nothing.
type RecommendOnlyError struct{ Cluster string }

func (e *RecommendOnlyError) Error() string {
	return fmt.Sprintf("the server analyzes the Tailorings of the cluster %s and only recommends, because "+WritesOff, e.Cluster)
}

// checkWrites returns a *RecommendOnlyError when nothing can be applied.
func (s *Service) checkWrites(ctx context.Context) error {
	if fleet, ok := s.Store.(FleetStore); ok {
		return fleet.CheckWrites(ctx)
	}
	return nil
}

func (o *ApplyOptions) engine(s *Service, tailorings store.Store) *engine.Engine {
	return &engine.Engine{
		Store:               tailorings,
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
	// This is the last one, because it doesn't stop what is approved.
	if engine.KillsUnread(t) {
		return SkipKillsUnread, "the OOM kills could not be read, so it is unknown how much memory is needed; wait for an analysis that can read them"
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
	// ApplyWith is agent when the agent of the cluster applies the change without Git.
	ApplyWith policies.ApplyWith `json:"applyWith,omitempty"`
	// Reason is the skip reason, such as paused or noChange.
	Reason string `json:"reason,omitempty"`
	// Message explains a skip or a failure.
	Message string           `json:"message,omitempty"`
	Changes []ResourceChange `json:"changes,omitempty"`
	// Autoscaling has the scaling targets that the same commit converts.
	Autoscaling *autoscalingv1alpha1.ChangeAutoscaling `json:"autoscaling,omitempty"`
	// Confidence is unset when the workload is skipped for its state.
	Confidence *Confidence `json:"confidence,omitempty"`
	// Notes lists per container what the LimitRange changed in the plan.
	Notes map[string][]string `json:"notes,omitempty"`
	// Outcome is the write-back outcome: Created (new pull request), Updated
	// (commit added to the open pull request), Unchanged (Git already has
	// the values), or Sent (the agent has the change).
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
	// store has the Tailoring when a controller analyzes it. Without one the
	// server does, and cluster is where the Tailoring is.
	store   store.Store
	cluster string
}

// appliedWith is empty for a change that is written to Git.
func (w plannedWrite) appliedWith() policies.ApplyWith {
	if w.request.Agent == nil {
		return ""
	}
	return policies.ApplyWithAgent
}

// skipError says why nothing can be written for a workload.
type skipError struct{ code, message string }

func (e *skipError) Error() string { return e.message }

// policyBlocks are the reasons of the Ready condition for what policies, overrides,
// annotations and other Tailorings stop.
var policyBlocks = []string{
	"OptedOut", "Paused", "RecommendOnly", "GuardrailConflict", "NamespaceUnknown", engine.ReasonSuperseded, engine.ReasonControllerPullRequest,
	"AgentCannotApply", "KindNotSupported", "KubernetesTooOld", engine.ReasonRequesterUnknown,
}

// lastBlocker returns why the last analysis of t wrote nothing.
func lastBlocker(t *autoscalingv1alpha1.Tailoring) (code, message string) {
	c := meta.FindStatusCondition(t.Status.Conditions, engine.ConditionTypeReady)
	if c == nil || t.Status.ObservedGeneration != t.Generation || !slices.Contains(policyBlocks, c.Reason) {
		return "", ""
	}
	return blockCode(c.Reason), c.Message
}

// blockCode returns the skip reason for a reason of the Ready condition.
func blockCode(reason string) string { return strings.ToLower(reason[:1]) + reason[1:] }

// prepare returns what would be written for t.
func (s *Service) prepare(
	ctx context.Context, writes *ApplyOptions, atelier *autoscalingv1alpha1.Atelier, t *autoscalingv1alpha1.Tailoring, logger logr.Logger,
) (w plannedWrite, plan writeback.Plan, err error) {
	w = plannedWrite{Tailoring: t, store: s.Store}
	fleet, ok := s.Store.(FleetStore)
	if ok {
		w.cluster = store.ClusterOf(t)
		if w.store, err = fleet.Controlled(ctx, w.cluster); err != nil {
			return w, plan, err
		}
		if w.store != nil {
			// The pull request is worded for the names in the Tailoring.
			if w.Tailoring, err = w.store.Tailoring(ctx, client.ObjectKeyFromObject(t)); err != nil {
				return w, plan, err
			}
		}
	}
	if w.store != nil {
		w.request, plan, err = writes.engine(s, w.store).PrepareWriteBack(ctx, w.Tailoring, atelier, liveFromAnalysis(w.Tailoring), logger)
		return w, plan, err
	}
	err = fleet.WithEngine(ctx, w.cluster, client.ObjectKeyFromObject(t), false, func(ctx context.Context, now *Writing) error {
		w.Tailoring = now.Tailoring
		w.request, plan, err = now.prepare(ctx, false, logger)
		return err
	})
	var recommendOnly *RecommendOnlyError
	if errors.As(err, &recommendOnly) {
		err = &skipError{SkipRecommendOnly, err.Error()}
	}
	return w, plan, err
}

// Prepare returns the request for values that somebody has approved, or why nothing can be
// written. It has those of the last analysis.
func (w *Writing) Prepare(ctx context.Context, logger logr.Logger) (writeback.Request, error) {
	req, _, err := w.prepare(ctx, true, logger)
	return req, err
}

// Blocks tells whether err, of Writing.Prepare, says that nothing may be written, and won't be soon.
func Blocks(err error) bool {
	var skipped *skipError
	return errors.As(err, &skipped) && skipped.code != SkipPodsDisagree && skipped.code != SkipTargetNotFound
}

// Blocker returns why nothing may be written for the workload now, or nil. approved is true for
// values that somebody has approved.
func (w *Writing) Blocker(approved bool) error {
	if w.Blocked != nil {
		return &skipError{blockCode(w.Blocked.Reason), w.Blocked.Message}
	}
	if code, message := applyBlocker(w.Tailoring); code != "" && (!approved || code != SkipKillsUnread) {
		return &skipError{code, message}
	}
	return nil
}

func (w *Writing) prepare(ctx context.Context, approved bool, logger logr.Logger) (req writeback.Request, plan writeback.Plan, err error) {
	if err := w.Blocker(approved); err != nil {
		return req, plan, err
	}
	return w.Engine.PrepareWriteBack(ctx, w.Tailoring, w.Atelier, liveFromAnalysis(w.Tailoring), logger)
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

// notesOf returns the notes of plan, and for what it leaves out why.
func notesOf(plan writeback.Plan) map[string][]string {
	notes := maps.Clone(plan.Notes)
	for name, why := range plan.Skipped {
		if notes == nil {
			notes = map[string][]string{}
		}
		notes[name] = []string{"not written: " + why}
	}
	if len(notes) == 0 {
		return nil
	}
	return notes
}

// noteNotInPlace says what running pods can't get. It returns true when nothing is left of the change.
func noteNotInPlace(item *ApplyItem, why []string) bool {
	if len(why) > 0 {
		item.Message = "the agent can't give running pods everything: " + strings.Join(why, "; ")
	}
	return len(why) > 0 && len(item.Changes) == 0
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
		w, plan, err := s.prepare(ctx, writes, atelier, t, logger)
		if err != nil {
			reason := SkipInvalidWriteBack
			if refused := (*skipError)(nil); errors.As(err, &refused) {
				reason = refused.code
			}
			skip(item, reason, err.Error())
			continue
		}
		item.Changes, item.Confidence = planChanges(plan, liveFromAnalysis(w.Tailoring)), confidenceOf(t)
		item.ApplyWith = w.appliedWith()
		edit := w.request.Autoscaler
		if edit != nil {
			item.Autoscaling = edit.Converted
		}
		item.Notes = notesOf(plan)
		if len(plan.Updates) == 0 && len(plan.Skipped) > 0 {
			skip(item, SkipRanShort, "the containers ran short of cpu or memory, and a safety rail or LimitRange would lower their values (see notes)")
			continue
		}
		if noteNotInPlace(&item, plan.NotInPlace) {
			skip(item, SkipNotInPlace, item.Message)
			continue
		}
		if len(item.Changes) == 0 && edit != nil && len(edit.Edits) > 0 {
			item.Message = "the scaling targets in the open pull request change, and no request or limit does"
		} else if len(item.Changes) == 0 {
			skip(item, SkipNoChange, "after the safety rails and maxChangePercent, the values equal the current ones")
			continue
		}
		item.Result = ResultPlanned
		w.item = len(out.Workloads)
		planned = append(planned, w)
		out.Workloads = append(out.Workloads, item)
	}
	out.Planned = len(planned)
	out.DryRun = !write
	if !write || len(planned) == 0 {
		return out, nil
	}

	gitProvider, err := s.gitProvider(ctx, writes, atelier, planned)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("nothing was changed: %w", err)
	}
	apply := func(ctx context.Context, w plannedWrite, item *ApplyItem) {
		if w.store == nil {
			s.applyInFleet(ctx, w, item, logger)
			return
		}
		s.applyOne(ctx, writes.engine(s, w.store), gitProvider, w, item)
	}
	for _, p := range planned {
		item := &out.Workloads[p.item]
		if writes.Allowed != nil {
			if err := writes.Allowed(item.Target.Cluster, item.Target.Namespace); err != nil {
				item.Result, item.Message = ResultFailed, "nothing was written: "+err.Error()
				out.Failed++
				continue
			}
		}
		applyRecorded(ctx, writes.Audit, apply, p, item)
		logger.Info("Applied recommendation", "tailoring", p.Tailoring.Namespace+"/"+p.Tailoring.Name,
			"cluster", item.Cluster, "result", item.Result, "outcome", item.Outcome, "message", item.Message)
		switch item.Result {
		case ResultApplied:
			out.Applied++
		case ResultSkipped:
			out.Skipped++
			out.SkippedByReason[item.Reason]++
		default:
			out.Failed++
		}
	}
	return out, nil
}

// gitProvider returns nil when no change is written to Git.
func (s *Service) gitProvider(
	ctx context.Context, writes *ApplyOptions, atelier *autoscalingv1alpha1.Atelier, planned []plannedWrite,
) (provider.Provider, error) {
	if !slices.ContainsFunc(planned, func(w plannedWrite) bool { return w.request.Agent == nil }) {
		return nil, nil
	}
	return writes.engine(s, s.Store).GitProvider(ctx, atelier)
}

// applyRecorded calls apply with an event before and after it. Without the first
// one nothing is written.
func applyRecorded(
	ctx context.Context, log *audit.Log, apply func(context.Context, plannedWrite, *ApplyItem), w plannedWrite, item *ApplyItem,
) {
	target := item.Target
	planned := map[string]any{"tailoring": item.Tailoring, "changes": item.Changes}
	if item.ApplyWith != "" {
		planned["applyWith"] = item.ApplyWith
	}
	if item.Autoscaling != nil {
		planned["autoscaling"] = item.Autoscaling
	}
	operation, err := log.Begin(ctx, audit.Event{
		Action: audit.RecommendationApply,
		Object: audit.Object{
			Type: audit.TypeWorkload, Cluster: target.Cluster, Namespace: target.Namespace,
			Group: target.Group, Kind: target.Kind, Name: target.Name, Component: target.Component,
		},
		Details: planned,
	})
	if err != nil {
		item.Result, item.Message = ResultFailed, "nothing was written: "+err.Error()
		return
	}
	failure := "it stopped unexpectedly"
	details := map[string]any{}
	defer func() { operation.End(ctx, failure, details) }()
	apply(ctx, w, item)
	failure = ""
	if item.Result == ResultSkipped {
		details["skipped"], details["message"] = item.Reason, item.Message
		return
	}
	if item.Result != ResultApplied {
		failure = cmp.Or(item.Message, "it failed")
		return
	}
	for name, value := range map[string]string{"outcome": item.Outcome, "commit": item.CommitSHA, "warning": item.Warning} {
		if value != "" {
			details[name] = value
		}
	}
	if item.PullRequest != nil {
		details["pullRequest"] = item.PullRequest
	}
}

// applyOne writes one planned workload back to Git and records the result
// in the Tailoring status, like the controller does.
func (s *Service) applyOne(ctx context.Context, r *engine.Engine, p provider.Provider, w plannedWrite, item *ApplyItem) {
	if err := ctx.Err(); err != nil {
		item.Result, item.Message = ResultFailed, fmt.Sprintf("not attempted: %v", err)
		return
	}
	key := client.ObjectKeyFromObject(w.Tailoring)
	current, err := w.store.Tailoring(ctx, key)
	if err != nil {
		item.Result, item.Message = ResultFailed, fmt.Sprintf("nothing was written: reading the Tailoring: %v", err)
		return
	}
	if edited(current, w.Tailoring) {
		item.Result, item.Message = ResultFailed, editedMessage
		return
	}
	result, err := writeback.Apply(ctx, p, w.request)
	if err != nil {
		item.Result, item.Message = ResultFailed, err.Error()
		return
	}
	item.describe(r, w.request, result, func(change func(*autoscalingv1alpha1.Tailoring)) error {
		return w.store.UpdateStatus(ctx, key, change)
	})
}

const editedMessage = "nothing was written: the Tailoring was edited after the plan was made; call again"

func edited(current, planned *autoscalingv1alpha1.Tailoring) bool {
	return current.UID != planned.UID || current.Generation != planned.Generation
}

// applyInFleet is applyOne for a Tailoring that the server analyzes.
func (s *Service) applyInFleet(ctx context.Context, w plannedWrite, item *ApplyItem, logger logr.Logger) {
	key := client.ObjectKeyFromObject(w.Tailoring)
	err := s.Store.(FleetStore).WithEngine(ctx, w.cluster, key, true, func(ctx context.Context, now *Writing) error {
		if edited(now.Tailoring, w.Tailoring) {
			return errors.New(editedMessage)
		}
		req, plan, err := now.prepare(ctx, false, logger)
		if err != nil {
			return fmt.Errorf("nothing was written: %w", err)
		}
		if (req.Agent == nil) != (w.request.Agent == nil) || !slices.Equal(planChanges(plan, liveFromAnalysis(now.Tailoring)), item.Changes) ||
			!equality.Semantic.DeepEqual(req.Autoscaler, w.request.Autoscaler) {
			return errors.New("nothing was written: there is a new analysis or another policy since the plan was made; call again")
		}
		result, err := now.Engine.ApplyToGit(ctx, now.Tailoring, now.Atelier, &req)
		if err != nil {
			return err
		}
		item.describe(now.Engine, req, result, func(change func(*autoscalingv1alpha1.Tailoring)) error {
			return now.Save(ctx, key, change)
		})
		return nil
	})
	var refused *engine.NotAllowedError
	switch {
	case err == nil:
	case errors.As(err, &refused) && slices.Contains(approvalReasons, refused.Reason):
		item.Result, item.Reason, item.Message = ResultSkipped, blockCode(refused.Reason), err.Error()
	default:
		item.Result, item.Message = ResultFailed, err.Error()
	}
}

// approvalReasons are why nothing is written, although nothing failed, when a policy requires an
// approval.
var approvalReasons = []string{
	engine.ReasonWaitingForApproval, engine.ReasonSignInRequired, engine.ReasonRejected, engine.ReasonPullRequestCurrent,
	engine.ReasonRequesterUnknown, "ChangesPaused", "ChangesStopped", "EarlierChange",
}

// describe says what was written, and saves it in the status.
func (item *ApplyItem) describe(
	r *engine.Engine, req writeback.Request, result *writeback.Result,
	save func(func(*autoscalingv1alpha1.Tailoring)) error,
) {
	item.Result, item.Outcome, item.CommitSHA = ResultApplied, string(result.Outcome), result.CommitSHA
	if req.Agent == nil {
		item.PullRequest = &PullRequest{Provider: req.Provider, Branch: req.Branch}
	}
	if result.Outcome == writeback.OutcomeRefused {
		item.Result, item.Message = ResultFailed, "the agent of the cluster refused the change: "+result.Message
	}
	var warnings []string
	if result.PR != nil {
		item.PullRequest.Number, item.PullRequest.URL = result.PR.Number, result.PR.URL
		item.PullRequest.State = string(autoscalingv1alpha1.PRStateOpen)
		if result.PR.Warning != "" {
			warnings = append(warnings, "the "+provider.WordingFor(req.Provider).Name+" was opened, but Sartor "+result.PR.Warning)
		}
	}
	if text := engine.KeptText(result.Kept) + engine.ShortfallText(result, req.Provider); text != "" {
		warnings = append(warnings, strings.TrimPrefix(text, ". "))
	}
	err := save(func(current *autoscalingv1alpha1.Tailoring) {
		r.RecordWriteBack(current, req, result)
		engine.RecordPRMessage(current, req, result)
	})
	if err != nil {
		done := "written to Git"
		if req.Agent != nil {
			done = "sent to the agent of the cluster"
		}
		warnings = append(warnings, fmt.Sprintf("%s, but the Tailoring status could not be updated: %v", done, err))
	}
	item.Warning = strings.Join(warnings, "; ")
}
