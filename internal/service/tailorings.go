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
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/store"
)

// TailoringSummary is a summary of a Tailoring resource.
type TailoringSummary struct {
	Name       string `json:"name"`
	Namespace  string `json:"namespace"`
	TargetKind string `json:"targetKind"`
	TargetName string `json:"targetName"`
	// TargetGroup is the API group of the target, unless that is apps.
	TargetGroup string `json:"targetGroup,omitempty"`
	// TargetComponent is the part of the target that is sized, for kinds with
	// several.
	TargetComponent string `json:"targetComponent,omitempty"`
	FitProfile      string `json:"fitProfile"`
	Paused          bool   `json:"paused"`
	TargetFound     bool   `json:"targetFound"`
	VPADetected     bool   `json:"vpaDetected"`
	LastAnalysis    string `json:"lastAnalysis,omitempty"`
	ContainerCount  int    `json:"containerCount"`
	ReadyCondition  string `json:"readyCondition"`
	PRState         string `json:"prState,omitempty"`
	PRNumber        *int   `json:"prNumber,omitempty"`
	PRUrl           string `json:"prUrl,omitempty"`
	// GitProvider is the type of the Git provider that the pull request is on,
	// such as github or gitlab; absent when it is not known.
	GitProvider string `json:"gitProvider,omitempty"`
	// GitOps is status.gitOps: which GitOps tools deploy the target. Absent when
	// that was not checked.
	GitOps *autoscalingv1alpha1.GitOpsStatus `json:"gitOps,omitempty"`
	// NotReadyReason and NotReadyMessage tell why ReadyCondition is not True;
	// absent when it is, and before the first analysis attempt.
	NotReadyReason  string `json:"notReadyReason,omitempty"`
	NotReadyMessage string `json:"notReadyMessage,omitempty"`
	// AnalyzedCondition, AnalyzedReason and AnalyzedMessage are the status,
	// reason and message of the Analyzed condition.
	AnalyzedCondition string `json:"analyzedCondition,omitempty"`
	AnalyzedReason    string `json:"analyzedReason,omitempty"`
	AnalyzedMessage   string `json:"analyzedMessage,omitempty"`
	// NextAnalysisTime is when the next analysis is scheduled (RFC 3339).
	NextAnalysisTime string `json:"nextAnalysisTime,omitempty"`
	// ConsecutiveFailures counts the failed analyses since the last successful one.
	ConsecutiveFailures int32 `json:"consecutiveFailures"`
	// AutoscalerKinds lists HPA, KEDA and VPA, in this order, when detected;
	// an HPA owned by a KEDA ScaledObject counts as KEDA.
	AutoscalerKinds []string `json:"autoscalerKinds"`
	// AutoscalerConflicts is the number of entries in status.scaling.conflicts.
	AutoscalerConflicts int `json:"autoscalerConflicts"`
	// Provisioning is status.provisioning.
	Provisioning string `json:"provisioning,omitempty"`
	// OOMKills is the number of OOM kills of all containers in the analysis
	// window; absent when unknown.
	OOMKills *int32 `json:"oomKills,omitempty"`
	// OOMKillsAtLeast is true when there can be more than OOMKills.
	OOMKillsAtLeast bool `json:"oomKillsAtLeast,omitempty"`
	// MaxCPUThrottledPercent is the throttled share of cpu periods of the most
	// throttled container; 0 when no container has a cpu limit, absent when
	// unknown.
	MaxCPUThrottledPercent *int32 `json:"maxCpuThrottledPercent,omitempty"`
	// NoCPULimit is true when no container has a cpu limit, so none can be
	// throttled.
	NoCPULimit bool `json:"noCPULimit,omitempty"`
	// SignalsUnknown is true when the OOM kills or the throttling of at least
	// one container are unknown; OOMKills and MaxCPUThrottledPercent are then
	// about the others.
	SignalsUnknown bool `json:"signalsUnknown,omitempty"`
	// ConfidenceScore (0 to 100) and ConfidenceLevel (high, medium, low) are
	// those of status.lastAnalysis.confidence; absent when it has none.
	ConfidenceScore *int32 `json:"confidenceScore,omitempty"`
	ConfidenceLevel string `json:"confidenceLevel,omitempty"`

	ProfileFitSummary
}

// Tailorings lists the Tailorings in namespace, or in all namespaces when
// namespace is empty.
func (s *Service) Tailorings(ctx context.Context, namespace string) ([]autoscalingv1alpha1.Tailoring, error) {
	tailorings, err := s.Store.Tailorings(ctx, store.Filter{Namespace: namespace})
	if err != nil {
		return nil, err
	}
	for i := range tailorings {
		hideOtherTarget(&tailorings[i])
	}
	return tailorings, nil
}

// Tailoring returns one Tailoring.
func (s *Service) Tailoring(ctx context.Context, namespace, name string) (*autoscalingv1alpha1.Tailoring, error) {
	t, err := s.Store.Tailoring(ctx, types.NamespacedName{Namespace: namespace, Name: name})
	if err != nil {
		return nil, err
	}
	hideOtherTarget(t)
	return t, nil
}

// SummaryOf returns the TailoringSummary of t.
func SummaryOf(t *autoscalingv1alpha1.Tailoring) TailoringSummary {
	summary := TailoringSummary{
		Name:       t.Name,
		Namespace:  t.Namespace,
		TargetKind: t.Spec.Target.Kind,
		TargetName: t.Spec.Target.Name,

		TargetGroup: targetGroup(t), TargetComponent: t.Spec.Target.Component,

		FitProfile:  t.Spec.FitProfileRef.Name, // Use FitProfile name instead
		Paused:      t.Spec.Paused,
		TargetFound: t.Status.TargetFound,
		VPADetected: t.Status.VPADetected,
		GitOps:      t.Status.GitOps,
		GitProvider: engine.PullRequestProvider(&t.Status),
	}
	if !TargetGone(t) {
		summary.Provisioning = string(t.Status.Provisioning)
	}
	summary.ProfileFitSummary = profileFitSummary(t.Status.ProfileRecommendation)
	summary.AutoscalerKinds, summary.AutoscalerConflicts = autoscalerSummary(&t.Status)

	if t.Status.LastAnalysis != nil {
		summary.LastAnalysis = t.Status.LastAnalysis.Timestamp.Format("2006-01-02T15:04:05Z")
		summary.ContainerCount = len(t.Status.LastAnalysis.Containers)
		signals := summarizeSignals(t.Status.LastAnalysis)
		summary.OOMKills, summary.MaxCPUThrottledPercent = signals.oomKills, signals.maxThrottled
		summary.OOMKillsAtLeast = signals.oomKillsAtLeast
		summary.NoCPULimit, summary.SignalsUnknown = signals.noCPULimit, signals.unknown
		if c := t.Status.LastAnalysis.Confidence; c != nil {
			score := c.Score
			summary.ConfidenceScore, summary.ConfidenceLevel = &score, string(c.Level)
		}
	}

	for _, c := range t.Status.Conditions {
		switch c.Type {
		case "Ready":
			summary.ReadyCondition = string(c.Status)
		case "Analyzed":
			summary.AnalyzedCondition = string(c.Status)
			summary.AnalyzedReason = c.Reason
			summary.AnalyzedMessage = c.Message
		}
	}
	if c := notReadyCause(t.Status.Conditions); c != nil {
		summary.NotReadyReason, summary.NotReadyMessage = c.Reason, c.Message
	}
	summary.ConsecutiveFailures = t.Status.ConsecutiveFailures
	if t.Status.NextAnalysisTime != nil {
		summary.NextAnalysisTime = t.Status.NextAnalysisTime.UTC().Format(time.RFC3339)
	}

	// Add PR status fields
	if t.Status.PRState != "" {
		summary.PRState = string(t.Status.PRState)
	}
	if t.Status.PRNumber != 0 {
		prNumber := t.Status.PRNumber
		summary.PRNumber = &prNumber
	}
	if t.Status.PRUrl != "" {
		summary.PRUrl = t.Status.PRUrl
	}
	return summary
}

// notReadyCause returns the condition that explains why a Tailoring is not
// ready, or nil when it is ready or no condition is False. An analysis goes
// through the Atelier, the target, the metrics and the write-back, and stops at
// the first that fails. So the first failure in this order is what to fix, and
// a later one is left from an earlier analysis.
func notReadyCause(conditions []metav1.Condition) *metav1.Condition {
	failed := func(conditionType string) *metav1.Condition {
		if c := meta.FindStatusCondition(conditions, conditionType); c != nil && c.Status == metav1.ConditionFalse {
			return c
		}
		return nil
	}
	ready := failed(engine.ConditionTypeReady)
	if ready == nil && meta.IsStatusConditionTrue(conditions, engine.ConditionTypeReady) {
		return nil
	}
	if ready != nil && ready.Reason == engine.ReasonAtelierNotFound {
		return ready
	}
	return cmp.Or(failed(engine.ConditionTypeTargetFound), failed(engine.ConditionTypeAnalyzed), ready)
}

// ExplanationResponse is the data returned by
// GET /api/v1/tailorings/{namespace}/{name}/explanation: how each recommended
// value of the last analysis was calculated, and advice on which autoscaler
// fits each resource. Containers is empty, with a Reason, when there is no
// explanation yet.
type ExplanationResponse struct {
	Namespace  string                                     `json:"namespace"`
	Name       string                                     `json:"name"`
	AnalyzedAt *metav1.Time                               `json:"analyzedAt,omitempty"`
	Window     string                                     `json:"analysisWindow,omitempty"`
	Strategy   string                                     `json:"strategy,omitempty"`
	Containers []autoscalingv1alpha1.ContainerExplanation `json:"containers"`
	// AutoscalingFit is advice only: Sartor never creates or modifies autoscalers.
	AutoscalingFit *autoscalingv1alpha1.AutoscalingFit `json:"autoscalingFit,omitempty"`
	// Policy is the recommendation policy the analysis applied.
	Policy *autoscalingv1alpha1.AppliedPolicy `json:"policy,omitempty"`
	// LimitRange holds the namespace's LimitRange constraints.
	LimitRange *autoscalingv1alpha1.LimitRangeConstraints `json:"limitRange,omitempty"`
	Reason     string                                     `json:"reason,omitempty"`
}

func ExplanationOf(t *autoscalingv1alpha1.Tailoring) ExplanationResponse {
	out := ExplanationResponse{Namespace: t.Namespace, Name: t.Name, Containers: []autoscalingv1alpha1.ContainerExplanation{}}
	last := t.Status.LastAnalysis
	switch {
	case last == nil:
		out.Reason = "The Tailoring has not been analyzed yet."
		return out
	case last.Explanation == nil:
		out.Reason = "The last analysis did not record an explanation; it is recorded from the next analysis on."
	default:
		out.Strategy = last.Explanation.Strategy
		out.AutoscalingFit = last.Explanation.AutoscalingFit
		out.Policy, out.LimitRange = last.Explanation.Policy, last.Explanation.LimitRange
		if len(last.Explanation.Containers) > 0 {
			out.Containers = last.Explanation.Containers
		} else {
			out.Reason = "The last analysis found no usage samples for any container of the workload."
		}
	}
	ts := last.Timestamp
	out.AnalyzedAt = &ts
	out.Window = last.AnalysisWindow.Duration.String()
	return out
}
