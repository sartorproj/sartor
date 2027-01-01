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
	"path"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/store"
)

// RecommendationFilter is a validated recommendationFilterInput. Empty
// patterns and a nil selector match everything.
type RecommendationFilter struct {
	Cluster, Namespace, Workload string
	Selector                     labels.Selector
}

// matchesAll reports whether a glob pattern is empty or only made of *.
func matchesAll(pattern string) bool {
	return strings.Trim(pattern, "*") == ""
}

// Selective reports whether the filter can exclude any Tailoring; a filter
// whose patterns are empty or "*" selects everything.
func (f RecommendationFilter) Selective() bool {
	return !matchesAll(f.Cluster) || !matchesAll(f.Namespace) || !matchesAll(f.Workload) ||
		(f.Selector != nil && !f.Selector.Empty())
}

func (f RecommendationFilter) matches(t *autoscalingv1alpha1.Tailoring) bool {
	match := func(pattern, value string) bool {
		ok, _ := path.Match(pattern, value)
		return pattern == "" || ok
	}
	return match(f.Cluster, t.Spec.Target.Cluster) &&
		match(f.Namespace, t.TargetNamespace()) &&
		match(f.Workload, t.Spec.Target.Name) &&
		(f.Selector == nil || f.Selector.Matches(labels.Set(t.Labels)))
}

// listMatchingTailorings returns the Tailorings that match f, sorted by
// cluster, target namespace, target name and Tailoring namespace and name.
func (s *Service) listMatchingTailorings(ctx context.Context, f RecommendationFilter) ([]autoscalingv1alpha1.Tailoring, error) {
	items, err := s.Store.Tailorings(ctx, store.Filter{Labels: f.Selector})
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

const maxReasonLength = 400

// recommendationReason summarizes status.lastAnalysis.explanation: the
// strategy and window, what each request was calculated from, and the
// autoscaler and autoscaling advice reasons.
func recommendationReason(t *autoscalingv1alpha1.Tailoring) string {
	a := t.Status.LastAnalysis
	if a == nil || a.Explanation == nil {
		return ExplanationOf(t).Reason
	}
	e := a.Explanation
	parts := []string{fmt.Sprintf("%s strategy over %s", cmp.Or(e.Strategy, "unknown"), metrics.WindowText(a.AnalysisWindow.Duration))}
	for _, c := range e.Containers {
		for _, r := range []struct {
			Name string
			exp  autoscalingv1alpha1.ResourceExplanation
		}{{"cpu", c.CPU}, {"memory", c.Memory}} {
			switch {
			case r.exp.Reason != "":
				parts = append(parts, fmt.Sprintf("%s %s: %s", c.Name, r.Name, r.exp.Reason))
			case len(r.exp.Request.Steps) > 0:
				parts = append(parts, fmt.Sprintf("%s %s request from %s", c.Name, r.Name, strings.ToLower(r.exp.Request.Steps[0].Label)))
			case r.exp.Request.Reason != "":
				parts = append(parts, fmt.Sprintf("%s %s: %s", c.Name, r.Name, r.exp.Request.Reason))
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

// TailoringRef names a Tailoring.
type TailoringRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Cluster is the cluster it is in. Those who know only one cluster don't say.
	Cluster string `json:"cluster,omitempty"`
}

// Target is the workload a Tailoring right-sizes.
type Target struct {
	// Group is the API group of the kind, unless that is apps.
	Group     string `json:"group,omitempty"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// Component is the part of the workload that is sized, for kinds with several.
	Component string `json:"component,omitempty"`
	Cluster   string `json:"cluster,omitempty"`
}

func refsOf(t *autoscalingv1alpha1.Tailoring) (TailoringRef, Target) {
	return TailoringRef{Cluster: store.ClusterOf(t), Namespace: t.Namespace, Name: t.Name}, Target{
		Group: targetGroup(t), Kind: t.Spec.Target.Kind, Name: t.Spec.Target.Name, Namespace: t.TargetNamespace(),
		Component: t.Spec.Target.Component, Cluster: t.Spec.Target.Cluster,
	}
}

// EstimatedSaving is the request change of one workload: (current -
// recommended requests) x replicas, positive when requests go down.
type EstimatedSaving struct {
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

func estimateSaving(t *autoscalingv1alpha1.Tailoring) EstimatedSaving {
	row := SavingsOf(t, SavingsPricing{})
	out := EstimatedSaving{Replicas: row.Replicas, PodSecondsPerDay: row.PodSecondsPerDay, Unavailable: ptr.Deref(row.ExcludedReason, "")}
	if row.CPU != nil {
		out.CPUCores = &row.CPU.NetCores
	}
	if row.Memory != nil {
		out.MemoryGiB = &row.Memory.NetGiB
	}
	return out
}

// PullRequest is the write-back pull request recorded in a Tailoring's status.
type PullRequest struct {
	// Provider is the type of the Git provider, such as github or gitlab.
	Provider string `json:"provider,omitempty"`
	Number   int    `json:"number,omitempty"`
	URL      string `json:"url,omitempty"`
	State    string `json:"state,omitempty"`
	Branch   string `json:"branch,omitempty"`
	// Warning is what to check before merging it while it is open, because some of its
	// values are or may be too low.
	Warning string `json:"warning,omitempty"`
}

// PullRequestOf returns the last pull request for t, or nil without one.
func PullRequestOf(t *autoscalingv1alpha1.Tailoring) *PullRequest {
	s := t.Status
	if s.PRNumber == 0 && s.PRUrl == "" {
		return nil
	}
	out := &PullRequest{Provider: engine.PullRequestProvider(&s), Number: s.PRNumber, URL: s.PRUrl, State: string(s.PRState), Branch: s.BranchName}
	if c := meta.FindStatusCondition(s.Conditions, engine.ConditionTypePRNeedsCheck); c != nil && s.PRState == autoscalingv1alpha1.PRStateOpen {
		out.Warning = c.Message
	}
	return out
}

// Recommendation is one workload of the list_recommendations result.
type Recommendation struct {
	Cluster    string               `json:"cluster"`
	Tailoring  TailoringRef         `json:"tailoring"`
	Target     Target               `json:"target"`
	AnalyzedAt *metav1.Time         `json:"analyzedAt,omitempty"`
	Containers []ContainerResources `json:"containers"`
	// EstimatedSaving is computed from the recommended values, before the
	// safety rails apply_recommendations enforces.
	EstimatedSaving EstimatedSaving `json:"estimatedSaving"`
	Reason          string          `json:"reason"`
	// Confidence is unset for analyses made before it was introduced. The
	// controller lowers nothing while it is low; apply_recommendations does.
	Confidence *Confidence `json:"confidence,omitempty"`
	// Policy is the recommendation policy the analysis applied.
	Policy *autoscalingv1alpha1.AppliedPolicy `json:"policy,omitempty"`
	// LimitRange holds the namespace's LimitRange constraints.
	LimitRange *autoscalingv1alpha1.LimitRangeConstraints `json:"limitRange,omitempty"`
	// Applicable is false when the state of the Tailoring blocks the
	// write-back; NotApplicableReason and NotApplicableMessage say why.
	Applicable           bool         `json:"applicable"`
	NotApplicableReason  string       `json:"notApplicableReason,omitempty"`
	NotApplicableMessage string       `json:"notApplicableMessage,omitempty"`
	PullRequest          *PullRequest `json:"pullRequest,omitempty"`
}

// Confidence tells how far the measured usage represents the workload.
type Confidence struct {
	Score int32 `json:"score"`
	// Level is high, medium or low.
	Level   string                                 `json:"level"`
	Reasons []autoscalingv1alpha1.ConfidenceReason `json:"reasons,omitempty"`
}

func confidenceOf(t *autoscalingv1alpha1.Tailoring) *Confidence {
	if t.Status.LastAnalysis == nil || t.Status.LastAnalysis.Confidence == nil {
		return nil
	}
	c := t.Status.LastAnalysis.Confidence
	return &Confidence{Score: c.Score, Level: string(c.Level), Reasons: c.Reasons}
}

// RecommendationList is the list_recommendations result.
type RecommendationList struct {
	Total      int  `json:"total"`
	Offset     int  `json:"offset"`
	Limit      int  `json:"limit"`
	NextOffset *int `json:"nextOffset"`
	// ApplyEnabled tells whether apply_recommendations is available.
	ApplyEnabled    bool             `json:"applyEnabled"`
	Recommendations []Recommendation `json:"recommendations"`
}

// Recommendations returns up to limit of the recommendations that match f,
// after the first offset ones.
func (s *Service) Recommendations(ctx context.Context, f RecommendationFilter, offset, limit int) (RecommendationList, error) {
	items, err := s.listMatchingTailorings(ctx, f)
	if err != nil {
		return RecommendationList{}, err
	}
	recommendOnly, err := recommendOnlyOf(s.checkWrites(ctx))
	if err != nil {
		return RecommendationList{}, err
	}
	start := min(offset, len(items))
	end := min(start+limit, len(items))
	out := RecommendationList{
		Total: len(items), Offset: offset, Limit: limit, ApplyEnabled: recommendOnly == nil,
		Recommendations: make([]Recommendation, 0, end-start),
	}
	if end < len(items) {
		out.NextOffset = &end
	}
	for i := start; i < end; i++ {
		if fleet, ok := s.Store.(FleetStore); ok {
			if recommendOnly, err = recommendOnlyOf(fleet.CheckWritesIn(ctx, store.ClusterOf(&items[i]))); err != nil {
				return RecommendationList{}, err
			}
		}
		out.Recommendations = append(out.Recommendations, RecommendationOf(&items[i], recommendOnly))
	}
	return out, nil
}

func recommendOnlyOf(err error) (*RecommendOnlyError, error) {
	var recommendOnly *RecommendOnlyError
	if errors.As(err, &recommendOnly) {
		return recommendOnly, nil
	}
	return nil, err
}

// RecommendationOf returns the recommendation of the last analysis of t.
// recommendOnly is nil unless nothing can be applied in its cluster.
func RecommendationOf(t *autoscalingv1alpha1.Tailoring, recommendOnly *RecommendOnlyError) Recommendation {
	ref, target := refsOf(t)
	rec := Recommendation{
		Cluster: t.Spec.Target.Cluster, Tailoring: ref, Target: target,
		Containers:      []ContainerResources{},
		EstimatedSaving: estimateSaving(t),
		Reason:          recommendationReason(t),
		Confidence:      confidenceOf(t),
		PullRequest:     PullRequestOf(t),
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
			rec.Containers = append(rec.Containers, ContainerResources{
				Name: c.Name, Role: c.Role, Current: c.Current, Recommended: c.Recommended,
				Guards: explained[c.Name].Guards, Warnings: explained[c.Name].Warnings,
			})
		}
	}
	rec.NotApplicableReason, rec.NotApplicableMessage = applyBlocker(t)
	if rec.NotApplicableReason == "" {
		rec.NotApplicableReason, rec.NotApplicableMessage = lastBlocker(t)
	}
	if rec.NotApplicableReason == "" && recommendOnly != nil {
		rec.NotApplicableReason, rec.NotApplicableMessage = SkipRecommendOnly, recommendOnly.Error()
	}
	rec.Applicable = rec.NotApplicableReason == ""
	return rec
}

// ContainerResources are the current and recommended values of one
// container of a Tailoring's last analysis.
type ContainerResources struct {
	Name string `json:"name"`
	// Role is Init or Sidecar for an init container.
	Role        autoscalingv1alpha1.ContainerRole        `json:"role,omitempty"`
	Current     autoscalingv1alpha1.ResourceRequirements `json:"current"`
	Recommended autoscalingv1alpha1.ResourceRequirements `json:"recommended"`
	// Guards are the guards the recommendation passed (list_recommendations only).
	Guards []autoscalingv1alpha1.AppliedGuard `json:"guards,omitempty"`
	// Warnings say what to change, such as a runtime memory cap to lower
	// together with the memory limit (list_recommendations only).
	Warnings []string `json:"warnings,omitempty"`
}
