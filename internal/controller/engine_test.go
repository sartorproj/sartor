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

package controller

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
)

// Names of the engine that the tests use.
type WorkloadSource = engine.WorkloadSource

const (
	ConditionTypeAnalyzed            = engine.ConditionTypeAnalyzed
	ConditionTypeAutoscalerConflict  = engine.ConditionTypeAutoscalerConflict
	ConditionTypeFitProfileResolved  = engine.ConditionTypeFitProfileResolved
	ConditionTypeLowConfidence       = engine.ConditionTypeLowConfidence
	ConditionTypeOOMKilled           = engine.ConditionTypeOOMKilled
	ConditionTypeOwnedByResource     = engine.ConditionTypeOwnedByResource
	ConditionTypePRCreated           = engine.ConditionTypePRCreated
	ConditionTypePRMerged            = engine.ConditionTypePRMerged
	ConditionTypeReady               = engine.ConditionTypeReady
	ConditionTypeRuntimeMemoryCap    = engine.ConditionTypeRuntimeMemoryCap
	ConditionTypeSavingsVerified     = engine.ConditionTypeSavingsVerified
	ConditionTypeScalingPointShifted = engine.ConditionTypeScalingPointShifted
	ConditionTypeTargetFound         = engine.ConditionTypeTargetFound
	ConditionTypeUnderProvisioned    = engine.ConditionTypeUnderProvisioned
	DefaultAnalysisInterval          = engine.DefaultAnalysisInterval
	DefaultRequeueInterval           = engine.DefaultRequeueInterval
	ReasonAtelierNotFound            = engine.ReasonAtelierNotFound
	ReasonFitProfileFallback         = engine.ReasonFitProfileFallback
	ReasonIgnored                    = engine.ReasonIgnored
	ReasonInvalidAnalysisWindow      = engine.ReasonInvalidAnalysisWindow
	ReasonInvalidTarget              = engine.ReasonInvalidTarget
	ReasonOtherTargetPullRequest     = engine.ReasonOtherTargetPullRequest
	ReasonOwnerTargeted              = engine.ReasonOwnerTargeted
	ReasonPodsDisagree               = engine.ReasonPodsDisagree
	ReasonSignalsUnavailable         = engine.ReasonSignalsUnavailable
	ReasonPullRequestCheckFailed     = engine.ReasonPullRequestCheckFailed
	ReasonPullRequestClosed          = engine.ReasonPullRequestClosed
	ReasonPullRequestMerged          = engine.ReasonPullRequestMerged
	ReasonPullRequestNotFound        = engine.ReasonPullRequestNotFound
	ReasonPullRequestOpen            = engine.ReasonPullRequestOpen
	ReasonRateLimited                = engine.ReasonRateLimited
	ReasonRecommendedProfileApplied  = engine.ReasonRecommendedProfileApplied
	ReasonResourcesOverridden        = engine.ReasonResourcesOverridden
	ReasonSecretNamespaceNotAllowed  = engine.ReasonSecretNamespaceNotAllowed
	ReasonTargetForbidden            = engine.ReasonTargetForbidden
	ReasonTargetImmutable            = engine.ReasonTargetImmutable
	ReasonTargetNotFound             = engine.ReasonTargetNotFound
	ReasonTargetHasNoPods            = engine.ReasonTargetHasNoPods
	ReasonTargetNotReported          = engine.ReasonTargetNotReported
	ReasonTargetUnreadable           = engine.ReasonTargetUnreadable
	ReasonWriteBackFailed            = engine.ReasonWriteBackFailed
	ReasonWriteBackSkipped           = engine.ReasonWriteBackSkipped
	SartorIgnoreLabel                = engine.SartorIgnoreLabel
	WorkloadSourceKubernetes         = engine.WorkloadSourceKubernetes
	WorkloadSourceMetrics            = engine.WorkloadSourceMetrics

	maxStartupSpread = 10 * time.Minute
)

var (
	AnalysisTargetUnknown  = engine.AnalysisTargetUnknown
	ForgetTarget           = engine.ForgetTarget
	ParseWorkloadSource    = engine.ParseWorkloadSource
	PullRequestProvider    = engine.PullRequestProvider
	RecordPullRequestState = engine.RecordPullRequestState
	ShortfallText          = engine.ShortfallText
)

func scale(d time.Duration, f float64) time.Duration { return time.Duration(float64(d) * f) }

func quantityString(q *resource.Quantity) string {
	if q == nil {
		return ""
	}
	return q.String()
}

func containerRoles(a *autoscalingv1alpha1.AnalysisResult) map[string]autoscalingv1alpha1.ContainerRole {
	roles := map[string]autoscalingv1alpha1.ContainerRole{}
	for _, c := range a.Containers {
		roles[c.Name] = c.Role
	}
	for _, c := range a.Explanation.Containers {
		if c.Role != "" {
			roles[c.Name] = c.Role
		}
	}
	return roles
}

func setPRMerged(s *autoscalingv1alpha1.TailoringStatus, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&s.Conditions, metav1.Condition{Type: ConditionTypePRMerged, Status: status, Reason: reason, Message: message})
}

// The tests set up a TailoringReconciler and call single steps of its analysis.

func (r *TailoringReconciler) reconcileGitOps(ctx context.Context, t *autoscalingv1alpha1.Tailoring, a *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements, logger logr.Logger) {
	r.engine().WriteBack(ctx, t, a, live, logger)
}

func (r *TailoringReconciler) PrepareWriteBack(ctx context.Context, t *autoscalingv1alpha1.Tailoring, a *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements, logger logr.Logger) (writeback.Request, writeback.Plan, error) {
	return r.engine().PrepareWriteBack(ctx, t, a, live, logger)
}

func (r *TailoringReconciler) writeBackGuard(ctx context.Context, t *autoscalingv1alpha1.Tailoring, a *autoscalingv1alpha1.Atelier, logger logr.Logger) writeback.Guard {
	return r.engine().WriteBackGuard(ctx, t, a, logger)
}
