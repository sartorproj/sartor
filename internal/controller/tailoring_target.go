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
	"slices"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// ReasonOtherTargetPullRequest is the reason of the Ready condition when the
// open pull request was made for the workload the Tailoring had before.
const ReasonOtherTargetPullRequest = "PullRequestForOtherTarget"

// observeTarget makes the status describe the workload spec.target selects. It
// reports whether it changed the status.
//
// A status without a target is from a version that did not record it. When the
// spec is still the one that was analyzed, the target is too. Otherwise it is
// not known, and stays so until the next successful analysis.
func observeTarget(t *autoscalingv1alpha1.Tailoring) bool {
	s := &t.Status
	switch {
	case s.ObservedTarget == nil:
		if s.LastAnalysis != nil && s.ObservedGeneration != t.Generation {
			return false
		}
	case !t.TargetChanged():
		return false
	default:
		ForgetTarget(s)
	}
	target := t.TargetIdentity()
	s.ObservedTarget = &target
	return true
}

// recordTarget saves the target of an analysis made before targets were
// recorded, so that a later change of it is noticed.
func (r *TailoringReconciler) recordTarget(ctx context.Context, t *autoscalingv1alpha1.Tailoring, logger logr.Logger) {
	if t.Status.LastAnalysis == nil || !observeTarget(t) {
		return
	}
	if err := r.Status().Update(ctx, t); err != nil {
		logger.Error(err, "Failed to record the target of the last analysis")
	}
}

// ForgetTarget removes what the status says about its workload, as if that was
// never analyzed. The pull requests and what they saved stay: they happened.
func ForgetTarget(s *autoscalingv1alpha1.TailoringStatus) {
	// Records without a target were made before it was recorded, so for the
	// workload the status described until now.
	for i := range s.Changes {
		if s.Changes[i].Target == nil {
			s.Changes[i].Target = s.ObservedTarget.DeepCopy()
		}
	}
	s.Conditions = slices.DeleteFunc(s.Conditions, func(c metav1.Condition) bool {
		return c.Type != ConditionTypePRCreated && c.Type != ConditionTypePRMerged && c.Type != ConditionTypeSavingsVerified
	})
	s.LastAnalysis, s.ObservedGeneration, s.PodSource = nil, 0, nil
	s.ProfileRecommendation, s.RecommendationHistory = nil, nil
	s.VPADetected, s.Autoscalers, s.Scaling = false, nil, nil
	s.OOMKilledContainers, s.Provisioning = nil, ""
	s.GitOps, s.ArgoCDApp = nil, ""
	s.TargetFound, s.ConsecutiveFailures, s.NextAnalysisTime = false, 0, nil
}

// AnalysisTargetUnknown reports whether the last analysis may be of another
// workload than spec.target: it does not record its target, and the spec was
// changed after it.
func AnalysisTargetUnknown(t *autoscalingv1alpha1.Tailoring) bool {
	s := &t.Status
	return s.LastAnalysis != nil && s.ObservedTarget == nil && s.ObservedGeneration != 0 && s.ObservedGeneration != t.Generation
}

// SameTarget reports whether two parts of a status are about the same
// workload. One that is not known counts as the same.
func SameTarget(a, b *autoscalingv1alpha1.TargetIdentity) bool {
	return a == nil || b == nil || *a == *b
}

// OtherTargetPullRequest returns the record of the Tailoring's pull request
// when it is known to be open and to change another workload than spec.target,
// else nil. The state is only known while pull requests are tracked: otherwise
// the record stays open, and only the write-back, which asks Git, can tell.
func OtherTargetPullRequest(t *autoscalingv1alpha1.Tailoring) *autoscalingv1alpha1.ChangeRecord {
	s := &t.Status
	target := t.TargetIdentity()
	c := findChange(s.Changes, s.PRNumber, s.PRUrl)
	if c == nil || c.State != provider.StateOpen || SameTarget(c.Target, &target) ||
		meta.FindStatusCondition(s.Conditions, ConditionTypePRMerged) == nil {
		return nil
	}
	return c
}

// unchanged reports whether the Tailoring is still the one that was read, so
// that what was calculated for it can be written to Git and recorded. The
// check does not use the cache, which can miss a pull request just recorded.
func (r *TailoringReconciler) unchanged(ctx context.Context, read *autoscalingv1alpha1.Tailoring) (bool, error) {
	current, err := r.readLive(ctx, read)
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return current.UID == read.UID && current.ResourceVersion == read.ResourceVersion, nil
}

func (r *TailoringReconciler) readLive(ctx context.Context, t *autoscalingv1alpha1.Tailoring) (*autoscalingv1alpha1.Tailoring, error) {
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	current := &autoscalingv1alpha1.Tailoring{}
	return current, reader.Get(ctx, client.ObjectKeyFromObject(t), current)
}

// saveAnalysis writes the status after an analysis. When only the spec was
// edited since read, the Tailoring as it was before the analysis, the status is
// still written: it names the target and the generation it is about, and
// without it a pull request opened just now would be forgotten.
func (r *TailoringReconciler) saveAnalysis(ctx context.Context, tailoring, read *autoscalingv1alpha1.Tailoring) error {
	err := r.Status().Update(ctx, tailoring)
	if !apierrors.IsConflict(err) {
		return err
	}
	current, getErr := r.readLive(ctx, tailoring)
	if getErr != nil || current.UID != read.UID || !equality.Semantic.DeepEqual(current.Status, read.Status) {
		return err
	}
	current.Status = tailoring.Status
	if err := r.Status().Update(ctx, current); err != nil {
		return err
	}
	*tailoring = *current
	return nil
}
