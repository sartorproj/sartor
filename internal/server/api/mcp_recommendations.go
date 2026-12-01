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

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/controller"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// Tool names of the recommendation tools.
const (
	toolListRecommendations  = "list_recommendations"
	toolApplyRecommendations = "apply_recommendations"
)

const (
	defaultRecommendationsLimit = 50
	maxRecommendationsLimit     = 200
	// maxApplyLimit bounds the Tailorings of one apply_recommendations call,
	// so that its Git writes fit in mcpApplyBudget.
	maxApplyLimit = 20
	// mcpApplyBudget bounds the Git writes of one apply_recommendations
	// call; it leaves room for the status updates within mcpWriteTimeout.
	mcpApplyBudget     = 40 * time.Second
	maxSelectorLength  = 1024
	maxReasonLength    = 400
	statusPlanned      = "planned"
	statusApplied      = "applied"
	statusSkipped      = "skipped"
	statusFailed       = "failed"
	modeActive         = "active"
	modePaused         = "paused"
	globMetacharacters = "*?"
)

// Reasons a Tailoring's recommendation cannot be applied, checked in this order.
const (
	ineligiblePaused           = "paused"
	ineligibleIgnored          = "ignored"
	ineligibleNoRecommendation = "noRecommendation"
	ineligibleTargetNotFound   = "targetNotFound"
	ineligiblePodsDisagree     = "podsDisagree"
	ineligibleInvalidWriteBack = "invalidWriteBack"
	ineligibleNoChange         = "noChange"
	// notAttempted is not about the Tailoring: the call ran out of time.
	notAttempted = "notAttempted"
)

// MCPOptions configures the MCP server.
type MCPOptions struct {
	// WriteBack registers apply_recommendations, which writes
	// recommendations to Git with it. Nil keeps the MCP server read-only.
	WriteBack *controller.GitWriteBack
	// Logger records every write of apply_recommendations.
	Logger logr.Logger
}

// RecommendationFilters select Tailorings for list_recommendations and
// apply_recommendations. Empty filters match everything.
type RecommendationFilters struct {
	Namespace     string `json:"namespace,omitempty" jsonschema:"Namespace of the target workload (spec.target.namespace, which defaults to the Tailoring's namespace): a name, a glob such as example-* (* matches any characters, ? one character), or * for every namespace."`
	Workload      string `json:"workload,omitempty" jsonschema:"Name of the target workload, or a glob such as api-* (* matches any characters, ? one character)."`
	LabelSelector string `json:"labelSelector,omitempty" jsonschema:"Kubernetes label selector, such as team=example or tier in (web,api),!canary, matched against the labels of the Tailoring (not of the workload)."`
	Cluster       string `json:"cluster,omitempty" jsonschema:"Cluster of the target workload (spec.target.cluster, set when the Atelier sets prometheus.clusterLabel), or a glob. Omit to match every cluster."`
}

type listRecommendationsInput struct {
	RecommendationFilters
	Limit  int `json:"limit,omitempty" jsonschema:"Maximum number of entries to return, from 1 to 200. Default 50."`
	Offset int `json:"offset,omitempty" jsonschema:"Number of matching entries to skip, for the next page: pass nextOffset of the previous result."`
}

type applyRecommendationsInput struct {
	RecommendationFilters
	DryRun  *bool `json:"dryRun,omitempty" jsonschema:"Default true: only return the plan. Set to false together with confirm=true to write to Git."`
	Confirm bool  `json:"confirm,omitempty" jsonschema:"Must be true, with dryRun=false, to write to Git. Only set it after the user approved the plan of a dry run."`
	Limit   int   `json:"limit,omitempty" jsonschema:"Maximum number of matching Tailorings to handle in this call, from 1 to 20. Default 20."`
	Offset  int   `json:"offset,omitempty" jsonschema:"Number of matching Tailorings to skip, for the next page: pass nextOffset of the previous result."`
}

// MCPTailoringRef names a Tailoring.
type MCPTailoringRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// MCPTargetRef names the workload of a Tailoring.
type MCPTargetRef struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Cluster   string `json:"cluster,omitempty"`
}

// MCPPullRequestRef is a write-back pull request.
type MCPPullRequestRef struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	State  string `json:"state,omitempty"`
}

// MCPIneligibility says why a recommendation cannot be applied.
type MCPIneligibility struct {
	// Reason is paused, ignored, noRecommendation, targetNotFound,
	// podsDisagree, invalidWriteBack or noChange.
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// MCPEstimatedSaving is the request change of the last analysis multiplied
// by the replica count, as in get_savings_summary. Positive values are
// savings, negative ones increases.
type MCPEstimatedSaving struct {
	Replicas  *int32   `json:"replicas,omitempty"`
	CPUCores  *float64 `json:"cpuCores,omitempty"`
	MemoryGiB *float64 `json:"memoryGiB,omitempty"`
	// ExcludedReason is noAnalysis, noReplicas or noCurrentRequest when no
	// saving can be estimated.
	ExcludedReason string `json:"excludedReason,omitempty"`
}

// MCPRecommendation is one entry of the list_recommendations result.
type MCPRecommendation struct {
	Tailoring       MCPTailoringRef         `json:"tailoring"`
	Target          MCPTargetRef            `json:"target"`
	Mode            string                  `json:"mode"`
	AnalyzedAt      string                  `json:"analyzedAt,omitempty"`
	Containers      []MCPContainerResources `json:"containers"`
	EstimatedSaving MCPEstimatedSaving      `json:"estimatedSaving"`
	// Reason summarizes how the recommendation was calculated
	// (status.lastAnalysis.explanation).
	Reason string `json:"reason"`
	// Applicable tells whether apply_recommendations would write this
	// recommendation; NotApplicable says why not.
	Applicable    bool               `json:"applicable"`
	NotApplicable *MCPIneligibility  `json:"notApplicable,omitempty"`
	PullRequest   *MCPPullRequestRef `json:"pullRequest,omitempty"`
}

// MCPRecommendationList is the list_recommendations result.
type MCPRecommendationList struct {
	// Total is the number of matching Tailorings over all pages.
	Total  int `json:"total"`
	Offset int `json:"offset"`
	Limit  int `json:"limit"`
	// NextOffset is the offset of the next page; absent on the last page.
	NextOffset      *int                `json:"nextOffset,omitempty"`
	Recommendations []MCPRecommendation `json:"recommendations"`
}

// MCPValueChange is one value apply_recommendations writes.
type MCPValueChange struct {
	Container string `json:"container"`
	// Value is requests.cpu, requests.memory, limits.cpu or limits.memory.
	Value string `json:"value"`
	// From is empty when the workload has no such value.
	From string `json:"from"`
	To   string `json:"to"`
}

// MCPApplyItem is the plan or the result of one Tailoring.
type MCPApplyItem struct {
	Tailoring MCPTailoringRef `json:"tailoring"`
	Target    MCPTargetRef    `json:"target"`
	// Status is planned (dry run), applied, skipped or failed.
	Status string `json:"status"`
	// Reason says why the Tailoring was skipped.
	Reason  string           `json:"reason,omitempty"`
	Message string           `json:"message,omitempty"`
	Error   string           `json:"error,omitempty"`
	Changes []MCPValueChange `json:"changes,omitempty"`
	// Repository, Path, BaseBranch and Branch say where the values are written.
	Repository string `json:"repository,omitempty"`
	Path       string `json:"path,omitempty"`
	BaseBranch string `json:"baseBranch,omitempty"`
	Branch     string `json:"branch,omitempty"`
	// Outcome is created (new pull request), updated (new commit on the open
	// pull request) or unchanged (Git already has the values).
	Outcome     string             `json:"outcome,omitempty"`
	PullRequest *MCPPullRequestRef `json:"pullRequest,omitempty"`
	CommitSHA   string             `json:"commitSha,omitempty"`
	// SkippedContainers were not written because they are not in the Git file.
	SkippedContainers []string `json:"skippedContainers,omitempty"`
	Warning           string   `json:"warning,omitempty"`

	request writeback.Request
}

// MCPApplySummary counts the Tailorings of an apply_recommendations call by status.
type MCPApplySummary struct {
	Planned int `json:"planned"`
	Applied int `json:"applied"`
	Skipped int `json:"skipped"`
	Failed  int `json:"failed"`
}

// MCPApplyResult is the apply_recommendations result.
type MCPApplyResult struct {
	// DryRun is true when the call changed nothing.
	DryRun  bool   `json:"dryRun"`
	Message string `json:"message"`
	// Total is the number of matching Tailorings over all pages.
	Total      int             `json:"total"`
	Offset     int             `json:"offset"`
	Limit      int             `json:"limit"`
	NextOffset *int            `json:"nextOffset,omitempty"`
	Summary    MCPApplySummary `json:"summary"`
	Workloads  []MCPApplyItem  `json:"workloads"`
}

func (h *Handler) addRecommendationTools(server *mcp.Server, opts MCPOptions) {
	mcp.AddTool(server, &mcp.Tool{
		Name:  toolListRecommendations,
		Title: "List recommendations",
		Description: "List the recommendations of the last analysis of the Tailorings matching the filters " +
			"(namespace, workload, labelSelector, cluster; all optional), sorted by Tailoring namespace and name, " +
			"at most 200 per page (limit, offset, nextOffset). Each entry has the Tailoring, its target workload, " +
			"the current and recommended requests/limits per container, the estimated saving (request change x " +
			"replicas), a short reason from the explanation, and whether the recommendation can be applied " +
			"(applicable, or notApplicable with a reason such as paused or noRecommendation). " +
			"Safety rails and maxChangePercent can still cap the values written; " + toolApplyRecommendations +
			" with dryRun=true, when enabled, shows the exact values.",
		InputSchema: mustInputSchema[listRecommendationsInput](nil),
		Annotations: readOnlyAnnotations("List recommendations"),
	}, h.mcpListRecommendations)

	if opts.WriteBack == nil {
		return
	}
	wb := *opts.WriteBack
	// Current values come from the last analysis, not from the workload spec.
	wb.LiveFromPods = true
	destructive, openWorld := true, true
	mcp.AddTool(server, &mcp.Tool{
		Name:  toolApplyRecommendations,
		Title: "Apply recommendations",
		Description: "Write the recommendations of the Tailorings matching the filters to Git through Sartor's " +
			"write-back: one pull request per Tailoring on its Sartor branch, updated if already open. " +
			"namespace is required (a name, a glob, or * for every namespace); workload, labelSelector and cluster " +
			"narrow it down. By default (dryRun=true) or without confirm=true it changes nothing and returns the plan: " +
			"per Tailoring the exact values to write (from -> to, after safety rails and maxChangePercent) and the " +
			"repository, file and branch, or why it is skipped (paused, ignored, noRecommendation, targetNotFound, " +
			"podsDisagree, invalidWriteBack, noChange). Show the plan to the user and only call again with " +
			"dryRun=false and confirm=true, the same filters, offset and limit, once they approve it. " +
			"Handles at most 20 Tailorings per call (limit, offset, nextOffset). The result has a status per " +
			"Tailoring: applied (with the pull request and commit), skipped (with the reason) or failed (with the error). " +
			"Re-applying is safe: an open pull request is reused and unchanged values are not committed again.",
		InputSchema: mustInputSchema[applyRecommendationsInput](nil),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Apply recommendations",
			ReadOnlyHint:    false,
			DestructiveHint: &destructive,
			IdempotentHint:  false,
			OpenWorldHint:   &openWorld,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in applyRecommendationsInput) (*mcp.CallToolResult, any, error) {
		return h.mcpApplyRecommendations(ctx, wb, opts.Logger, in)
	})
}

// recommendationQuery is a validated RecommendationFilters.
type recommendationQuery struct {
	namespace, workload, cluster string
	selector                     labels.Selector
}

var (
	namespaceGlob = regexp.MustCompile(`^[a-z0-9*?-]+$`)
	workloadGlob  = regexp.MustCompile(`^[a-z0-9.*?-]+$`)
	clusterGlob   = regexp.MustCompile(`^[A-Za-z0-9._:/*?-]+$`)
)

func isGlob(s string) bool {
	return strings.ContainsAny(s, globMetacharacters)
}

func parseRecommendationFilters(f RecommendationFilters) (recommendationQuery, error) {
	if err := checkLengths(map[string]string{
		paramNamespace: f.Namespace, paramWorkload: f.Workload, paramCluster: f.Cluster,
	}); err != nil {
		return recommendationQuery{}, err
	}
	if len(f.LabelSelector) > maxSelectorLength {
		return recommendationQuery{}, fmt.Errorf("labelSelector is longer than %d characters", maxSelectorLength)
	}
	switch {
	case f.Namespace == "":
	case isGlob(f.Namespace):
		if !namespaceGlob.MatchString(f.Namespace) {
			return recommendationQuery{}, fmt.Errorf("invalid namespace %q: use lowercase letters, digits, '-', '*' and '?'", f.Namespace)
		}
	default:
		if err := validateNamespace(f.Namespace); err != nil {
			return recommendationQuery{}, err
		}
	}
	switch {
	case f.Workload == "":
	case isGlob(f.Workload):
		if !workloadGlob.MatchString(f.Workload) {
			return recommendationQuery{}, fmt.Errorf("invalid workload %q: use lowercase letters, digits, '-', '.', '*' and '?'", f.Workload)
		}
	default:
		if errs := validation.IsDNS1123Subdomain(f.Workload); len(errs) > 0 {
			return recommendationQuery{}, fmt.Errorf("invalid workload %q: %s", f.Workload, strings.Join(errs, "; "))
		}
	}
	if f.Cluster != "" && !clusterGlob.MatchString(f.Cluster) {
		return recommendationQuery{}, fmt.Errorf("invalid cluster %q: use letters, digits, '-', '_', '.', ':', '/', '*' and '?'", f.Cluster)
	}
	selector, err := labels.Parse(f.LabelSelector)
	if err != nil {
		return recommendationQuery{}, fmt.Errorf("invalid labelSelector: %w", err)
	}
	return recommendationQuery{namespace: f.Namespace, workload: f.Workload, cluster: f.Cluster, selector: selector}, nil
}

// matchPattern matches value against a name or glob validated by
// parseRecommendationFilters; an empty pattern matches everything.
func matchPattern(pattern, value string) bool {
	if pattern == "" {
		return true
	}
	ok, err := path.Match(pattern, value)
	return err == nil && ok
}

func (q recommendationQuery) matches(t *autoscalingv1alpha1.Tailoring) bool {
	return matchPattern(q.namespace, t.TargetNamespace()) &&
		matchPattern(q.workload, t.Spec.Target.Name) &&
		matchPattern(q.cluster, t.Spec.Target.Cluster)
}

// matchingTailorings lists the Tailorings matching q, sorted by namespace and name.
func (h *Handler) matchingTailorings(ctx context.Context, q recommendationQuery) ([]autoscalingv1alpha1.Tailoring, error) {
	list := &autoscalingv1alpha1.TailoringList{}
	var opts []client.ListOption
	if !q.selector.Empty() {
		opts = append(opts, client.MatchingLabelsSelector{Selector: q.selector})
	}
	if err := h.client.List(ctx, list, opts...); err != nil {
		return nil, fmt.Errorf("listing Tailorings: %w", err)
	}
	out := make([]autoscalingv1alpha1.Tailoring, 0, len(list.Items))
	for i := range list.Items {
		if q.matches(&list.Items[i]) {
			out = append(out, list.Items[i])
		}
	}
	slices.SortFunc(out, func(a, b autoscalingv1alpha1.Tailoring) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return out, nil
}

// pageBounds validates limit and offset and returns the page [start, end) of
// total items and the offset of the next page.
func pageBounds(total, offset, limit, defaultLimit, maxLimit int) (start, end int, next *int, outLimit int, err error) {
	if limit == 0 {
		limit = defaultLimit
	}
	if limit < 1 || limit > maxLimit {
		return 0, 0, nil, 0, fmt.Errorf("limit must be from 1 to %d", maxLimit)
	}
	if offset < 0 {
		return 0, 0, nil, 0, errors.New("offset must not be negative")
	}
	start = min(offset, total)
	end = min(start+limit, total)
	if end < total {
		n := end
		next = &n
	}
	return start, end, next, limit, nil
}

func tailoringRef(t *autoscalingv1alpha1.Tailoring) (MCPTailoringRef, MCPTargetRef) {
	return MCPTailoringRef{Namespace: t.Namespace, Name: t.Name}, MCPTargetRef{
		Kind:      t.Spec.Target.Kind,
		Name:      t.Spec.Target.Name,
		Namespace: t.TargetNamespace(),
		Cluster:   t.Spec.Target.Cluster,
	}
}

// checkEligibility returns why the Tailoring's last analysis cannot be
// written to Git, or nil. It does not check the writeBack spec or whether
// the values change.
func checkEligibility(t *autoscalingv1alpha1.Tailoring) *MCPIneligibility {
	a := t.Status.LastAnalysis
	switch {
	case t.Spec.Paused:
		return &MCPIneligibility{ineligiblePaused, "the Tailoring is paused (spec.paused); paused Tailorings never write to Git"}
	case t.Status.Ignored:
		return &MCPIneligibility{ineligibleIgnored, "a Sartor pull request of this Tailoring was closed with the " +
			controller.SartorIgnoreLabel + " label"}
	case a == nil:
		return &MCPIneligibility{ineligibleNoRecommendation, "the Tailoring has not been analyzed yet"}
	case len(a.Containers) == 0:
		return &MCPIneligibility{ineligibleNoRecommendation, "the last analysis recommended nothing"}
	case !t.Status.TargetFound:
		return &MCPIneligibility{ineligibleTargetNotFound, "the target workload was not found by the last analysis"}
	}
	if c := meta.FindStatusCondition(t.Status.Conditions, controller.ConditionTypeReady); c != nil && c.Reason == controller.ReasonPodsDisagree {
		return &MCPIneligibility{ineligiblePodsDisagree, "the pods of the workload reported different requests/limits " +
			"at the last analysis (e.g. during a rollout); wait for the next analysis"}
	}
	return nil
}

// analyzedLive returns the current values the last analysis recorded for the
// containers that have any. A container without values is not in the
// workload spec (e.g. an injected sidecar seen in metrics) or has no
// resources at all; neither is written.
func analyzedLive(a *autoscalingv1alpha1.AnalysisResult) map[string]autoscalingv1alpha1.ResourceRequirements {
	live := make(map[string]autoscalingv1alpha1.ResourceRequirements, len(a.Containers))
	for _, c := range a.Containers {
		if hasValue(c.Current.Requests) || hasValue(c.Current.Limits) {
			live[c.Name] = c.Current
		}
	}
	return live
}

func hasValue(v *autoscalingv1alpha1.ResourceValues) bool {
	return v != nil && (v.CPU != nil || v.Memory != nil)
}

func cpuOf(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity {
	if v == nil {
		return nil
	}
	return v.CPU
}

func memoryOf(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity {
	if v == nil {
		return nil
	}
	return v.Memory
}

func writerCPU(v *writer.ResourceValues) *resource.Quantity {
	if v == nil {
		return nil
	}
	return v.CPU
}

func writerMemory(v *writer.ResourceValues) *resource.Quantity {
	if v == nil {
		return nil
	}
	return v.Memory
}

func quantityText(q *resource.Quantity) string {
	if q == nil {
		return ""
	}
	return q.String()
}

// valueChange returns the change from current to next, or nil when next is
// unset or equal to current.
func valueChange(container, name string, current, next *resource.Quantity) *MCPValueChange {
	if next == nil || (current != nil && current.Cmp(*next) == 0) {
		return nil
	}
	return &MCPValueChange{Container: container, Value: name, From: quantityText(current), To: next.String()}
}

// planChanges lists the values of the updates that differ from live.
func planChanges(updates []writer.ResourceUpdate, live map[string]autoscalingv1alpha1.ResourceRequirements) []MCPValueChange {
	var out []MCPValueChange
	for _, u := range updates {
		cur := live[u.ContainerName]
		for _, c := range []*MCPValueChange{
			valueChange(u.ContainerName, "requests.cpu", cpuOf(cur.Requests), writerCPU(u.Requests)),
			valueChange(u.ContainerName, "requests.memory", memoryOf(cur.Requests), writerMemory(u.Requests)),
			valueChange(u.ContainerName, "limits.cpu", cpuOf(cur.Limits), writerCPU(u.Limits)),
			valueChange(u.ContainerName, "limits.memory", memoryOf(cur.Limits), writerMemory(u.Limits)),
		} {
			if c != nil {
				out = append(out, *c)
			}
		}
	}
	return out
}

// recommendsChange tells whether a recommended value of a container with
// current values differs from it. Limits only count where the workload has
// one, since write-back never introduces limits.
func recommendsChange(a *autoscalingv1alpha1.AnalysisResult) bool {
	for _, c := range a.Containers {
		if !hasValue(c.Current.Requests) && !hasValue(c.Current.Limits) {
			continue
		}
		for _, change := range []*MCPValueChange{
			valueChange(c.Name, "", cpuOf(c.Current.Requests), cpuOf(c.Recommended.Requests)),
			valueChange(c.Name, "", memoryOf(c.Current.Requests), memoryOf(c.Recommended.Requests)),
		} {
			if change != nil {
				return true
			}
		}
		if cur := cpuOf(c.Current.Limits); cur != nil && valueChange(c.Name, "", cur, cpuOf(c.Recommended.Limits)) != nil {
			return true
		}
		if cur := memoryOf(c.Current.Limits); cur != nil && valueChange(c.Name, "", cur, memoryOf(c.Recommended.Limits)) != nil {
			return true
		}
	}
	return false
}

// recommendationReason summarizes status.lastAnalysis.explanation: the
// strategy and, per container, the first and the last calculation step of
// the CPU and memory requests.
func recommendationReason(a *autoscalingv1alpha1.AnalysisResult) string {
	if a == nil {
		return "The Tailoring has not been analyzed yet."
	}
	e := a.Explanation
	if e == nil {
		return "The last analysis did not record an explanation."
	}
	var parts []string
	if e.Strategy != "" {
		parts = append(parts, fmt.Sprintf("%s strategy over %s", e.Strategy, a.AnalysisWindow.Duration))
	}
	for _, c := range e.Containers {
		for _, r := range []struct {
			name string
			d    autoscalingv1alpha1.ValueDerivation
		}{{"cpu", c.CPU.Request}, {"memory", c.Memory.Request}} {
			switch steps := r.d.Steps; {
			case len(steps) > 1:
				parts = append(parts, fmt.Sprintf("%s %s request: %s, then %s", c.Name, r.name, steps[0].Label, steps[len(steps)-1].Label))
			case len(steps) == 1:
				parts = append(parts, fmt.Sprintf("%s %s request: %s", c.Name, r.name, steps[0].Label))
			case r.d.Reason != "":
				parts = append(parts, fmt.Sprintf("%s %s request: %s", c.Name, r.name, r.d.Reason))
			}
		}
	}
	if len(parts) == 0 {
		return "The last analysis found no usage samples for any container of the workload."
	}
	reason := strings.Join(parts, "; ")
	if !strings.HasSuffix(reason, ".") {
		reason += "."
	}
	if runes := []rune(reason); len(runes) > maxReasonLength {
		reason = string(runes[:maxReasonLength-1]) + "…"
	}
	return reason
}

func estimatedSaving(t *autoscalingv1alpha1.Tailoring) MCPEstimatedSaving {
	ts, excluded := evaluateSavings(t)
	row := buildWorkloadRow(t, ts, excluded, SavingsPricing{})
	out := MCPEstimatedSaving{Replicas: row.Replicas, ExcludedReason: excluded}
	if row.CPU != nil {
		out.CPUCores = &row.CPU.NetCores
	}
	if row.Memory != nil {
		out.MemoryGiB = &row.Memory.NetGiB
	}
	return out
}

func pullRequestOf(t *autoscalingv1alpha1.Tailoring) *MCPPullRequestRef {
	if t.Status.PRNumber == 0 && t.Status.PRUrl == "" {
		return nil
	}
	return &MCPPullRequestRef{Number: t.Status.PRNumber, URL: t.Status.PRUrl, State: string(t.Status.PRState)}
}

func (h *Handler) mcpListRecommendations(ctx context.Context, _ *mcp.CallToolRequest, in listRecommendationsInput) (*mcp.CallToolResult, any, error) {
	q, err := parseRecommendationFilters(in.RecommendationFilters)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, mcpReadTimeout)
	defer cancel()
	items, err := h.matchingTailorings(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	start, end, next, limit, err := pageBounds(len(items), in.Offset, in.Limit, defaultRecommendationsLimit, maxRecommendationsLimit)
	if err != nil {
		return nil, nil, err
	}
	atelier, err := h.getAtelier(ctx)
	var nf *notFoundError
	if err != nil && !errors.As(err, &nf) {
		return nil, nil, fmt.Errorf("reading the Atelier: %w", err)
	}

	out := MCPRecommendationList{
		Total: len(items), Offset: start, Limit: limit, NextOffset: next,
		Recommendations: make([]MCPRecommendation, 0, end-start),
	}
	for i := start; i < end; i++ {
		t := &items[i]
		rec := MCPRecommendation{
			Mode:            modeActive,
			Containers:      []MCPContainerResources{},
			EstimatedSaving: estimatedSaving(t),
			Reason:          recommendationReason(t.Status.LastAnalysis),
			PullRequest:     pullRequestOf(t),
		}
		rec.Tailoring, rec.Target = tailoringRef(t)
		if t.Spec.Paused {
			rec.Mode = modePaused
		}
		if a := t.Status.LastAnalysis; a != nil {
			rec.AnalyzedAt = a.Timestamp.UTC().Format(time.RFC3339)
			for _, c := range a.Containers {
				rec.Containers = append(rec.Containers, MCPContainerResources{Name: c.Name, Current: c.Current, Recommended: c.Recommended})
			}
		}
		rec.NotApplicable = checkEligibility(t)
		if rec.NotApplicable == nil {
			rec.NotApplicable = checkWriteBack(t, atelier)
		}
		if rec.NotApplicable == nil && !recommendsChange(t.Status.LastAnalysis) {
			rec.NotApplicable = &MCPIneligibility{ineligibleNoChange, "the recommended values equal the current ones"}
		}
		rec.Applicable = rec.NotApplicable == nil
		out.Recommendations = append(out.Recommendations, rec)
	}
	return nil, out, nil
}

// checkWriteBack validates the Tailoring's writeBack spec against the
// Atelier (nil when there is none) without contacting Git.
func checkWriteBack(t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier) *MCPIneligibility {
	if atelier == nil {
		return &MCPIneligibility{ineligibleInvalidWriteBack, "no Atelier found: the Git provider and pull request settings are configured in the Atelier"}
	}
	if err := controller.ValidateWriteBack(t, atelier); err != nil {
		return &MCPIneligibility{ineligibleInvalidWriteBack, "invalid spec.writeBack: " + err.Error()}
	}
	return nil
}

// errApplyNeedsNamespace is returned when apply_recommendations has no namespace filter.
var errApplyNeedsNamespace = errors.New("namespace is required: name a namespace, a glob such as example-*, " +
	"or \"*\" to apply in every namespace; workload, labelSelector and cluster can narrow it down")

func (h *Handler) mcpApplyRecommendations(
	ctx context.Context,
	wb controller.GitWriteBack,
	logger logr.Logger,
	in applyRecommendationsInput,
) (*mcp.CallToolResult, any, error) {
	if strings.TrimSpace(in.Namespace) == "" {
		return nil, nil, errApplyNeedsNamespace
	}
	q, err := parseRecommendationFilters(in.RecommendationFilters)
	if err != nil {
		return nil, nil, err
	}
	readCtx, cancel := context.WithTimeout(ctx, mcpReadTimeout)
	defer cancel()
	items, err := h.matchingTailorings(readCtx, q)
	if err != nil {
		return nil, nil, err
	}
	start, end, next, limit, err := pageBounds(len(items), in.Offset, in.Limit, maxApplyLimit, maxApplyLimit)
	if err != nil {
		return nil, nil, err
	}
	atelier, err := h.getAtelier(readCtx)
	if err != nil {
		var nf *notFoundError
		if errors.As(err, &nf) {
			return nil, nil, errors.New("no Atelier found: the Git provider and pull request settings are configured in the Atelier")
		}
		return nil, nil, fmt.Errorf("reading the Atelier: %w", err)
	}

	execute := in.DryRun != nil && !*in.DryRun && in.Confirm
	out := MCPApplyResult{
		DryRun: !execute, Total: len(items), Offset: start, Limit: limit, NextOffset: next,
		Workloads: make([]MCPApplyItem, 0, end-start),
	}
	for i := start; i < end; i++ {
		out.Workloads = append(out.Workloads, planTailoring(readCtx, wb, &items[i], atelier))
	}
	if execute {
		applyCtx, cancelApply := context.WithTimeout(ctx, mcpApplyBudget)
		defer cancelApply()
		for i := range out.Workloads {
			if out.Workloads[i].Status == statusPlanned {
				h.applyTailoring(ctx, applyCtx, wb, atelier, logger, &out.Workloads[i])
			}
		}
	}
	for i := range out.Workloads {
		switch out.Workloads[i].Status {
		case statusPlanned:
			out.Summary.Planned++
		case statusApplied:
			out.Summary.Applied++
		case statusSkipped:
			out.Summary.Skipped++
		case statusFailed:
			out.Summary.Failed++
		}
	}
	out.Message = applyMessage(in, out)
	return nil, out, nil
}

// planTailoring returns the plan of one Tailoring, or why it is skipped. It
// reads the FitProfile but neither Secrets nor Git.
func planTailoring(
	ctx context.Context,
	wb controller.GitWriteBack,
	t *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
) MCPApplyItem {
	item := MCPApplyItem{Status: statusSkipped}
	item.Tailoring, item.Target = tailoringRef(t)
	if inel := checkEligibility(t); inel != nil {
		item.Reason, item.Message = inel.Reason, inel.Message
		return item
	}
	live := analyzedLive(t.Status.LastAnalysis)
	req, err := wb.Plan(ctx, t, atelier, live, logr.Discard())
	if err != nil {
		item.Reason, item.Message = ineligibleInvalidWriteBack, "invalid spec.writeBack: "+err.Error()
		return item
	}
	item.Repository, item.Path, item.BaseBranch, item.Branch = req.Repository, req.Path, req.BaseBranch, req.Branch
	item.Changes = planChanges(req.Updates, live)
	if len(item.Changes) == 0 {
		item.Reason, item.Message = ineligibleNoChange, "after safety rails and maxChangePercent the values to write equal the current ones"
		return item
	}
	item.Status, item.request = statusPlanned, req
	return item
}

// applyTailoring writes a planned item to Git within applyCtx and records
// the outcome in the Tailoring status within ctx.
func (h *Handler) applyTailoring(
	ctx, applyCtx context.Context,
	wb controller.GitWriteBack,
	atelier *autoscalingv1alpha1.Atelier,
	logger logr.Logger,
	item *MCPApplyItem,
) {
	if applyCtx.Err() != nil {
		item.Status, item.Reason = statusSkipped, notAttempted
		item.Message = "the time budget of this call ran out before this Tailoring; call " +
			toolApplyRecommendations + " again (re-applying is safe)"
		return
	}
	key := client.ObjectKey{Namespace: item.Tailoring.Namespace, Name: item.Tailoring.Name}
	result, err := wb.Apply(applyCtx, atelier, item.request)
	if err != nil {
		logger.Error(err, "apply_recommendations: write-back failed", "tailoring", key.String())
		item.Status, item.Error = statusFailed, err.Error()
		return
	}
	item.Status = statusApplied
	item.Outcome = strings.ToLower(string(result.Outcome))
	item.CommitSHA = result.CommitSHA
	item.SkippedContainers = result.Skipped
	if result.PR != nil {
		item.PullRequest = &MCPPullRequestRef{Number: result.PR.Number, URL: result.PR.URL, State: string(autoscalingv1alpha1.PRStateOpen)}
	}
	logger.Info("apply_recommendations: write-back done", "tailoring", key.String(), "outcome", item.Outcome,
		"pullRequest", prURL(result), "commit", result.CommitSHA)

	statusCtx, cancel := context.WithTimeout(ctx, mcpReadTimeout)
	defer cancel()
	if err := h.recordWriteBack(statusCtx, key, item.request.Branch, result); err != nil {
		item.Warning = "written to Git, but recording it in the Tailoring status failed: " + err.Error()
	}
}

func prURL(result *writeback.Result) string {
	if result.PR == nil {
		return ""
	}
	return result.PR.URL
}

// recordWriteBack records a write-back in the Tailoring status as the
// controller does, without writing when nothing changes.
func (h *Handler) recordWriteBack(ctx context.Context, key client.ObjectKey, branch string, result *writeback.Result) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		t := &autoscalingv1alpha1.Tailoring{}
		if err := h.client.Get(ctx, key, t); err != nil {
			return err
		}
		before := t.Status.DeepCopy()
		controller.RecordWriteBack(t, branch, result)
		if apiequality.Semantic.DeepEqual(*before, t.Status) {
			return nil
		}
		return h.client.Status().Update(ctx, t)
	})
}

func applyMessage(in applyRecommendationsInput, out MCPApplyResult) string {
	var msg string
	switch {
	case !out.DryRun:
		msg = fmt.Sprintf("Applied %d, skipped %d, failed %d.", out.Summary.Applied, out.Summary.Skipped, out.Summary.Failed)
	case in.DryRun != nil && !*in.DryRun:
		msg = "confirm is not true: nothing was changed. This is the plan."
	default:
		msg = "Dry run: nothing was changed. This is the plan."
	}
	if out.DryRun && out.Summary.Planned > 0 {
		msg += fmt.Sprintf(" To write the %d planned Tailorings to Git, call %s again with the same filters, offset and limit, "+
			"dryRun=false and confirm=true, after the user approved this plan.", out.Summary.Planned, toolApplyRecommendations)
	}
	if out.NextOffset != nil {
		msg += fmt.Sprintf(" %d more Tailorings match: call again with offset=%d.", out.Total-*out.NextOffset, *out.NextOffset)
	}
	return msg
}
