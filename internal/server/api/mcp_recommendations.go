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
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// Tool names of the recommendation tools.
const (
	toolListRecommendations  = "list_recommendations"
	toolApplyRecommendations = "apply_recommendations"
)

const (
	defaultRecommendationsLimit = 50
	maxRecommendationsLimit     = 200
	// allNamespaces is the namespace that lets apply_recommendations select
	// every workload, so that applying everything is always explicit.
	allNamespaces          = "*"
	maxLabelSelectorLength = 1024
	// mcpApplyTimeout bounds one apply_recommendations call. Workloads not
	// written when it expires are reported as failed.
	mcpApplyTimeout = 3 * time.Minute
)

const maxReasonLength = 400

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

const filterHelp = "Filters are combined with AND and match across all clusters known to this server: " +
	"cluster matches spec.target.cluster, namespace the target workload's namespace, workload the target " +
	"workload's name and labelSelector the labels of the Tailoring object (not of the workload). " +
	"cluster, namespace and workload accept glob patterns (*, ?, [a-z])."

// recommendationFilterInput holds the filter arguments shared by
// list_recommendations and apply_recommendations.
type recommendationFilterInput struct {
	Cluster       string `json:"cluster,omitempty" jsonschema:"Cluster name or glob pattern (*, ?, [a-z]) matched against spec.target.cluster. Omit for all clusters."`
	Namespace     string `json:"namespace,omitempty" jsonschema:"Namespace name or glob pattern (*, ?, [a-z]) of the target workload (spec.target.namespace, else the Tailoring's namespace). Omit for all namespaces."`
	Workload      string `json:"workload,omitempty" jsonschema:"Target workload name or glob pattern (*, ?, [a-z]), matched in every cluster."`
	LabelSelector string `json:"labelSelector,omitempty" jsonschema:"Kubernetes label selector, such as team=example or tier in (web,api), matched against the labels of the Tailoring objects, not of the workloads."`
}

type listRecommendationsInput struct {
	recommendationFilterInput
	Limit  int `json:"limit,omitempty" jsonschema:"Page size, 1 to 200. Default 50."`
	Offset int `json:"offset,omitempty" jsonschema:"Number of matching workloads to skip, from nextOffset of the previous page."`
}

type applyRecommendationsInput struct {
	recommendationFilterInput
	DryRun  *bool `json:"dryRun,omitempty" jsonschema:"Default true: return the plan and change nothing. Set false together with confirm=true to write."`
	Confirm bool  `json:"confirm,omitempty" jsonschema:"Must be true, together with dryRun=false, to write to Git."`
	Offset  int   `json:"offset,omitempty" jsonschema:"Number of matching workloads to skip, from nextOffset of the previous call."`
}

// recommendationFilter is a validated recommendationFilterInput. Empty
// patterns and a nil selector match everything.
type recommendationFilter struct {
	cluster, namespace, workload string
	selector                     labels.Selector
}

var (
	workloadPatternChars  = regexp.MustCompile(`^[a-z0-9.*?\[\]^-]+$`)
	namespacePatternChars = regexp.MustCompile(`^[a-z0-9*?\[\]^-]+$`)
)

func validatePattern(name, pattern string) error {
	if _, err := path.Match(pattern, ""); err != nil {
		return fmt.Errorf("invalid %s pattern %q: %v", name, pattern, err)
	}
	return nil
}

func parseRecommendationFilter(in recommendationFilterInput) (recommendationFilter, error) {
	if err := checkLengths(map[string]string{paramCluster: in.Cluster, paramNamespace: in.Namespace, paramWorkload: in.Workload}); err != nil {
		return recommendationFilter{}, err
	}
	if len(in.LabelSelector) > maxLabelSelectorLength {
		return recommendationFilter{}, fmt.Errorf("labelSelector is longer than %d characters", maxLabelSelectorLength)
	}
	f := recommendationFilter{cluster: in.Cluster, namespace: in.Namespace, workload: in.Workload}
	if f.cluster != "" {
		if strings.ContainsFunc(f.cluster, func(r rune) bool { return !unicode.IsPrint(r) || unicode.IsSpace(r) }) {
			return recommendationFilter{}, fmt.Errorf("invalid cluster %q: must not contain spaces or control characters", f.cluster)
		}
		if err := validatePattern(paramCluster, f.cluster); err != nil {
			return recommendationFilter{}, err
		}
	}
	if f.namespace != "" {
		if !namespacePatternChars.MatchString(f.namespace) {
			return recommendationFilter{}, fmt.Errorf("invalid namespace %q: must be a namespace name or a glob pattern of one", f.namespace)
		}
		if err := validatePattern(paramNamespace, f.namespace); err != nil {
			return recommendationFilter{}, err
		}
	}
	if f.workload != "" {
		if !workloadPatternChars.MatchString(f.workload) {
			return recommendationFilter{}, fmt.Errorf("invalid workload %q: must be a Kubernetes object name or a glob pattern of one", f.workload)
		}
		if err := validatePattern(paramWorkload, f.workload); err != nil {
			return recommendationFilter{}, err
		}
	}
	if strings.TrimSpace(in.LabelSelector) != "" {
		sel, err := labels.Parse(in.LabelSelector)
		if err != nil {
			return recommendationFilter{}, fmt.Errorf("invalid labelSelector: %v", err)
		}
		f.selector = sel
	}
	return f, nil
}

// matchesAll reports whether a glob pattern is empty or only made of *.
func matchesAll(pattern string) bool {
	return strings.Trim(pattern, "*") == ""
}

// selective reports whether the filter can exclude any Tailoring; a filter
// whose patterns are empty or "*" selects everything.
func (f recommendationFilter) selective() bool {
	return !matchesAll(f.cluster) || !matchesAll(f.namespace) || !matchesAll(f.workload) ||
		(f.selector != nil && !f.selector.Empty())
}

func (f recommendationFilter) matches(t *autoscalingv1alpha1.Tailoring) bool {
	match := func(pattern, value string) bool {
		ok, _ := path.Match(pattern, value)
		return pattern == "" || ok
	}
	return match(f.cluster, t.Spec.Target.Cluster) &&
		match(f.namespace, t.TargetNamespace()) &&
		match(f.workload, t.Spec.Target.Name) &&
		(f.selector == nil || f.selector.Matches(labels.Set(t.Labels)))
}

// listMatchingTailorings returns the Tailorings that match f, sorted by
// cluster, target namespace, target name and Tailoring namespace and name.
func (s *Service) listMatchingTailorings(ctx context.Context, f recommendationFilter) ([]autoscalingv1alpha1.Tailoring, error) {
	items, err := s.Store.Tailorings(ctx, store.Filter{Labels: f.selector})
	if err != nil {
		return nil, fmt.Errorf("listing Tailorings: %w", err)
	}
	for i := range items {
		hideOtherTarget(&items[i])
	}
	items = slices.DeleteFunc(items, func(t autoscalingv1alpha1.Tailoring) bool { return !f.matches(&t) })
	slices.SortFunc(items, func(a, b autoscalingv1alpha1.Tailoring) int {
		return cmp.Or(
			strings.Compare(a.Spec.Target.Cluster, b.Spec.Target.Cluster),
			strings.Compare(a.TargetNamespace(), b.TargetNamespace()),
			strings.Compare(a.Spec.Target.Name, b.Spec.Target.Name),
			strings.Compare(a.Spec.Target.Component, b.Spec.Target.Component),
			strings.Compare(a.Namespace, b.Namespace),
			strings.Compare(a.Name, b.Name),
		)
	})
	return items, nil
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

// recommendationReason summarizes status.lastAnalysis.explanation: the
// strategy and window, what each request was calculated from, and the
// autoscaler and autoscaling advice reasons.
func recommendationReason(t *autoscalingv1alpha1.Tailoring) string {
	a := t.Status.LastAnalysis
	if a == nil || a.Explanation == nil {
		return buildExplanationResponse(t).Reason
	}
	e := a.Explanation
	parts := []string{fmt.Sprintf("%s strategy over %s", cmp.Or(e.Strategy, "unknown"), a.AnalysisWindow.Duration)}
	for _, c := range e.Containers {
		for _, r := range []struct {
			name string
			exp  autoscalingv1alpha1.ResourceExplanation
		}{{"cpu", c.CPU}, {"memory", c.Memory}} {
			switch {
			case r.exp.Reason != "":
				parts = append(parts, fmt.Sprintf("%s %s: %s", c.Name, r.name, r.exp.Reason))
			case len(r.exp.Request.Steps) > 0:
				parts = append(parts, fmt.Sprintf("%s %s request from %s", c.Name, r.name, strings.ToLower(r.exp.Request.Steps[0].Label)))
			case r.exp.Request.Reason != "":
				parts = append(parts, fmt.Sprintf("%s %s: %s", c.Name, r.name, r.exp.Request.Reason))
			}
		}
	}
	if fit := e.AutoscalingFit; fit != nil {
		for _, r := range []autoscalingv1alpha1.ResourceFit{fit.CPU, fit.Memory} {
			if r.Change && r.Reason != "" {
				parts = append(parts, r.Reason)
			}
		}
	}
	reason := strings.Join(parts, "; ")
	if runes := []rune(reason); len(runes) > maxReasonLength {
		reason = string(runes[:maxReasonLength-1]) + "…"
	}
	return reason
}

// MCPTailoringRef names a Tailoring.
type MCPTailoringRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// MCPTarget is the workload a Tailoring right-sizes.
type MCPTarget struct {
	// Group is the API group of the kind, unless that is apps.
	Group     string `json:"group,omitempty"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// Component is the part of the workload that is sized, for kinds with several.
	Component string `json:"component,omitempty"`
	Cluster   string `json:"cluster,omitempty"`
}

func refsOf(t *autoscalingv1alpha1.Tailoring) (MCPTailoringRef, MCPTarget) {
	return MCPTailoringRef{Namespace: t.Namespace, Name: t.Name}, MCPTarget{
		Group: targetGroup(t), Kind: t.Spec.Target.Kind, Name: t.Spec.Target.Name, Namespace: t.TargetNamespace(),
		Component: t.Spec.Target.Component, Cluster: t.Spec.Target.Cluster,
	}
}

// MCPEstimatedSaving is the request change of one workload: (current -
// recommended requests) x replicas, positive when requests go down.
type MCPEstimatedSaving struct {
	Replicas *int32 `json:"replicas,omitempty"`
	// PodSecondsPerDay is set instead for pods that run to completion. The
	// saving counts only the time they run.
	PodSecondsPerDay *int64   `json:"podSecondsPerDay,omitempty"`
	CPUCores         *float64 `json:"cpuCores,omitempty"`
	MemoryGiB        *float64 `json:"memoryGiB,omitempty"`
	// Unavailable is noAnalysis, targetNotFound, noReplicas or noCurrentRequest when no
	// saving can be estimated.
	Unavailable string `json:"unavailable,omitempty"`
}

func estimateSaving(t *autoscalingv1alpha1.Tailoring) MCPEstimatedSaving {
	ts, reason := evaluateSavings(t)
	row := buildWorkloadRow(t, ts, reason, SavingsPricing{})
	out := MCPEstimatedSaving{Replicas: row.Replicas, PodSecondsPerDay: row.PodSecondsPerDay, Unavailable: reason}
	if row.CPU != nil {
		out.CPUCores = &row.CPU.NetCores
	}
	if row.Memory != nil {
		out.MemoryGiB = &row.Memory.NetGiB
	}
	return out
}

// MCPPullRequest is the write-back pull request recorded in a Tailoring's status.
type MCPPullRequest struct {
	// Provider is the type of the Git provider, such as github or gitlab.
	Provider string `json:"provider,omitempty"`
	Number   int    `json:"number,omitempty"`
	URL      string `json:"url,omitempty"`
	State    string `json:"state,omitempty"`
	Branch   string `json:"branch,omitempty"`
}

// MCPRecommendation is one workload of the list_recommendations result.
type MCPRecommendation struct {
	Cluster    string                  `json:"cluster"`
	Tailoring  MCPTailoringRef         `json:"tailoring"`
	Target     MCPTarget               `json:"target"`
	AnalyzedAt *metav1.Time            `json:"analyzedAt,omitempty"`
	Containers []MCPContainerResources `json:"containers"`
	// EstimatedSaving is computed from the recommended values, before the
	// safety rails apply_recommendations enforces.
	EstimatedSaving MCPEstimatedSaving `json:"estimatedSaving"`
	Reason          string             `json:"reason"`
	// Confidence is unset for analyses made before it was introduced. The
	// controller lowers nothing while it is low; apply_recommendations does.
	Confidence *MCPConfidence `json:"confidence,omitempty"`
	// Policy is the recommendation policy the analysis applied.
	Policy *autoscalingv1alpha1.AppliedPolicy `json:"policy,omitempty"`
	// LimitRange holds the namespace's LimitRange constraints.
	LimitRange *autoscalingv1alpha1.LimitRangeConstraints `json:"limitRange,omitempty"`
	// Applicable is false when the state of the Tailoring blocks the
	// write-back; NotApplicableReason and NotApplicableMessage say why.
	Applicable           bool            `json:"applicable"`
	NotApplicableReason  string          `json:"notApplicableReason,omitempty"`
	NotApplicableMessage string          `json:"notApplicableMessage,omitempty"`
	PullRequest          *MCPPullRequest `json:"pullRequest,omitempty"`
}

// MCPConfidence tells how far the measured usage represents the workload.
type MCPConfidence struct {
	Score int32 `json:"score"`
	// Level is high, medium or low.
	Level   string                                 `json:"level"`
	Reasons []autoscalingv1alpha1.ConfidenceReason `json:"reasons,omitempty"`
}

func confidenceOf(t *autoscalingv1alpha1.Tailoring) *MCPConfidence {
	if t.Status.LastAnalysis == nil || t.Status.LastAnalysis.Confidence == nil {
		return nil
	}
	c := t.Status.LastAnalysis.Confidence
	return &MCPConfidence{Score: c.Score, Level: string(c.Level), Reasons: c.Reasons}
}

// MCPRecommendationList is the list_recommendations result.
type MCPRecommendationList struct {
	Total      int  `json:"total"`
	Offset     int  `json:"offset"`
	Limit      int  `json:"limit"`
	NextOffset *int `json:"nextOffset"`
	// ApplyEnabled tells whether apply_recommendations is available.
	ApplyEnabled    bool                `json:"applyEnabled"`
	Recommendations []MCPRecommendation `json:"recommendations"`
}

func pullRequestOf(t *autoscalingv1alpha1.Tailoring) *MCPPullRequest {
	s := t.Status
	if s.PRNumber == 0 && s.PRUrl == "" {
		return nil
	}
	return &MCPPullRequest{Provider: engine.PullRequestProvider(&s), Number: s.PRNumber, URL: s.PRUrl, State: string(s.PRState), Branch: s.BranchName}
}

func (h *Handler) mcpListRecommendations(applyEnabled bool) mcp.ToolHandlerFor[listRecommendationsInput, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in listRecommendationsInput) (*mcp.CallToolResult, any, error) {
		f, err := parseRecommendationFilter(in.recommendationFilterInput)
		if err != nil {
			return nil, nil, err
		}
		limit := cmp.Or(in.Limit, defaultRecommendationsLimit)
		if limit < 1 || limit > maxRecommendationsLimit {
			return nil, nil, fmt.Errorf("limit must be from 1 to %d", maxRecommendationsLimit)
		}
		if in.Offset < 0 {
			return nil, nil, errors.New("offset must not be negative")
		}
		ctx, cancel := context.WithTimeout(ctx, mcpReadTimeout)
		defer cancel()
		out, err := h.service.recommendations(ctx, f, in.Offset, limit)
		if err != nil {
			return nil, nil, err
		}
		out.ApplyEnabled = applyEnabled
		return nil, out, nil
	}
}

// recommendations returns up to limit of the recommendations that match f,
// after the first offset ones.
func (s *Service) recommendations(ctx context.Context, f recommendationFilter, offset, limit int) (MCPRecommendationList, error) {
	items, err := s.listMatchingTailorings(ctx, f)
	if err != nil {
		return MCPRecommendationList{}, err
	}
	start := min(offset, len(items))
	end := min(start+limit, len(items))
	out := MCPRecommendationList{
		Total: len(items), Offset: offset, Limit: limit,
		Recommendations: make([]MCPRecommendation, 0, end-start),
	}
	if end < len(items) {
		out.NextOffset = &end
	}
	for i := start; i < end; i++ {
		t := &items[i]
		ref, target := refsOf(t)
		rec := MCPRecommendation{
			Cluster: t.Spec.Target.Cluster, Tailoring: ref, Target: target,
			Containers:      []MCPContainerResources{},
			EstimatedSaving: estimateSaving(t),
			Reason:          recommendationReason(t),
			Confidence:      confidenceOf(t),
			PullRequest:     pullRequestOf(t),
		}
		if a := t.Status.LastAnalysis; a != nil {
			ts := a.Timestamp
			rec.AnalyzedAt = &ts
			explained := map[string]autoscalingv1alpha1.ContainerExplanation{}
			if ex := a.Explanation; ex != nil {
				rec.Policy, rec.LimitRange = ex.Policy, ex.LimitRange
				for _, c := range ex.Containers {
					explained[c.Name] = c
				}
			}
			for _, c := range a.Containers {
				rec.Containers = append(rec.Containers, MCPContainerResources{
					Name: c.Name, Role: c.Role, Current: c.Current, Recommended: c.Recommended,
					Guards: explained[c.Name].Guards, Warnings: explained[c.Name].Warnings,
				})
			}
		}
		rec.NotApplicableReason, rec.NotApplicableMessage = applyBlocker(t)
		rec.Applicable = rec.NotApplicableReason == ""
		out.Recommendations = append(out.Recommendations, rec)
	}
	return out, nil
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

func (h *Handler) mcpApplyRecommendations(writes *MCPWriteOptions) mcp.ToolHandlerFor[applyRecommendationsInput, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in applyRecommendationsInput) (*mcp.CallToolResult, any, error) {
		f, err := parseRecommendationFilter(in.recommendationFilterInput)
		if err != nil {
			return nil, nil, err
		}
		if !f.selective() && in.Namespace != allNamespaces {
			return nil, nil, errors.New("refusing to apply without a filter: set cluster, namespace, workload or labelSelector " +
				"(a pattern of only * matches everything and does not count), or set namespace to exactly \"*\" to apply " +
				"in every namespace")
		}
		if in.Offset < 0 {
			return nil, nil, errors.New("offset must not be negative")
		}
		dryRun := in.DryRun == nil || *in.DryRun
		write := !dryRun && in.Confirm

		ctx, cancel := context.WithTimeout(ctx, mcpApplyTimeout)
		defer cancel()
		logger := log.FromContext(ctx).WithName("mcp").WithValues("tool", toolApplyRecommendations)
		out, err := h.service.apply(ctx, writes, f, in.Offset, write, logger)
		if err != nil {
			return nil, nil, err
		}

		if !write {
			switch {
			case out.Planned == 0:
				out.Message = "Dry run: no matching workload has a recommendation to apply. Nothing was changed."
			case dryRun:
				out.Message = "Dry run: nothing was changed. To write these changes to Git, call again with the same filters, offset, dryRun=false and confirm=true."
			default:
				out.Message = "confirm is not true: nothing was changed. To write these changes to Git, call again with the same filters, offset, dryRun=false and confirm=true."
			}
			out.Message += moreWorkloadsMessage(out.NextOffset)
			return nil, out, nil
		}
		if out.Planned == 0 {
			out.Message = "No matching workload has a recommendation to apply. Nothing was changed." + moreWorkloadsMessage(out.NextOffset)
			return nil, out, nil
		}
		out.Message = fmt.Sprintf("Applied %d, failed %d, skipped %d.", out.Applied, out.Failed, out.Skipped) +
			moreWorkloadsMessage(out.NextOffset)
		return nil, out, nil
	}
}

func moreWorkloadsMessage(nextOffset *int) string {
	if nextOffset == nil {
		return ""
	}
	return fmt.Sprintf(" One call changes at most %d workloads and more matching workloads were not examined: "+
		"call again with offset=%d.", maxApplyWorkloads, *nextOffset)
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
