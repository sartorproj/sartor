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
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// PullRequestProvider returns the type of the Git provider that the pull
// request in a status is on; empty when it is not known.
func PullRequestProvider(s *autoscalingv1alpha1.TailoringStatus) string {
	if c := findChange(s.Changes, s.PRNumber, s.PRUrl); c != nil {
		return c.Provider
	}
	return ""
}

// Reasons of the PRMerged condition; ReasonIgnored is the fourth outcome.
const (
	// ReasonPullRequestOpen means the pull request awaits review.
	ReasonPullRequestOpen = "PullRequestOpen"
	// ReasonPullRequestMerged means the pull request was merged.
	ReasonPullRequestMerged = "PullRequestMerged"
	// ReasonPullRequestClosed means the pull request was closed without merging.
	ReasonPullRequestClosed = "PullRequestClosed"
	// ReasonPullRequestNotFound means the provider does not return the pull request.
	ReasonPullRequestNotFound = "PullRequestNotFound"
	// ReasonRateLimited means the provider's rate limit is reached.
	ReasonRateLimited = "RateLimited"
	// ReasonPullRequestCheckFailed means the last check failed for another reason.
	ReasonPullRequestCheckFailed = "PullRequestCheckFailed"
)

// PullRequestWording returns how the provider of the current pull request
// calls it.
func PullRequestWording(s *autoscalingv1alpha1.TailoringStatus) provider.Wording {
	return provider.WordingFor(PullRequestProvider(s))
}

// PullRequestName returns the current pull request as the start of a sentence.
func PullRequestName(s *autoscalingv1alpha1.TailoringStatus) string {
	wording := PullRequestWording(s)
	if s.PRUrl != "" {
		return provider.Sentence(wording.Name) + " " + s.PRUrl
	}
	return provider.Sentence(wording.Numbered(s.PRNumber))
}

// ApplyPullRequest copies the provider's view of the pull request to the status.
func ApplyPullRequest(s *autoscalingv1alpha1.TailoringStatus, pr *provider.PullRequest) {
	name := PullRequestName(s)
	s.PRState = autoscalingv1alpha1.PRState(pr.State)
	s.Ignored = IsIgnored(pr)
	s.MergedAt = mergeTime(pr)
	record := func(status metav1.ConditionStatus, reason, message string) {
		if pr.Warning != "" {
			message += ". Sartor " + pr.Warning
		}
		setPRMerged(s, status, reason, message)
	}

	switch {
	case pr.State == provider.StateMerged:
		message := name + " was merged"
		if s.MergedAt != nil {
			message += " at " + s.MergedAt.UTC().Format(time.RFC3339)
		}
		record(metav1.ConditionTrue, ReasonPullRequestMerged, message)
	case s.Ignored:
		record(metav1.ConditionFalse, ReasonIgnored, fmt.Sprintf(
			"%s was closed with the %s label: nothing is written to Git until the label is removed or the %s is reopened",
			name, SartorIgnoreLabel, PullRequestWording(s).Name))
	case pr.State == provider.StateClosed:
		record(metav1.ConditionFalse, ReasonPullRequestClosed,
			name+" was closed without merging: a new one can be opened after the cooldown")
	default:
		record(metav1.ConditionFalse, ReasonPullRequestOpen, name+" is open")
	}
}

// IsIgnored reports whether the pull request was rejected for good. The label
// has no effect while the pull request is open or once it is merged.
func IsIgnored(pr *provider.PullRequest) bool {
	return pr.State == provider.StateClosed && slices.Contains(pr.Labels, SartorIgnoreLabel)
}

// SetCheckFailure explains a failed check without changing what is known about
// the pull request: the condition keeps its status, or is Unknown.
func SetCheckFailure(s *autoscalingv1alpha1.TailoringStatus, reason, message string) {
	status := metav1.ConditionUnknown
	if c := meta.FindStatusCondition(s.Conditions, ConditionTypePRMerged); c != nil {
		status = c.Status
	}
	setPRMerged(s, status, reason, message)
}

func setPRMerged(s *autoscalingv1alpha1.TailoringStatus, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&s.Conditions, metav1.Condition{
		Type: ConditionTypePRMerged, Status: status, Reason: reason, Message: message,
	})
}

// NeedsPullRequestCheck reports whether the Tailoring has a pull request whose
// state can still change or whose merge is not recorded yet. Paused Tailorings
// never touch Git.
func NeedsPullRequestCheck(t *autoscalingv1alpha1.Tailoring) bool {
	s := &t.Status
	return t.DeletionTimestamp.IsZero() && !t.Spec.Paused && s.PRNumber != 0 &&
		(s.PRState != autoscalingv1alpha1.PRStateMerged || needsMergeRecord(s) || len(OpenEarlierChanges(s)) > 0)
}
