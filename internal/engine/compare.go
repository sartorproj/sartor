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

package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// ReasonPullRequestFound is the reason of the Ready condition when Git has something
// about the pull requests of a Tailoring that Sartor didn't know.
const ReasonPullRequestFound = "PullRequestFound"

// PausedError means that Git wasn't asked, because a rate limit was reached before. It
// isn't a provider.RateLimitError: only an answer of the provider starts a pause or
// makes it longer.
type PausedError struct{ Until time.Time }

func (e *PausedError) Error() string {
	return "waiting until the Git provider accepts requests again, at " + e.Until.UTC().Format(time.RFC3339)
}

// Comparison says where to look for the pull requests of a Tailoring.
type Comparison struct {
	// Cluster is that of the target.
	Cluster string
	// Shared is true when a Tailoring of another cluster can have used the branch
	// that a controller uses for this one.
	Shared bool
	// Writing is true right before a write to Branch. An unknown pull request there
	// is left to that write if it is open, or was opened after Since by one whose
	// end nobody saw.
	Writing bool
	Branch  string
	Since   time.Time
}

type foundPullRequest struct {
	*provider.PullRequest
	branch string
}

// Compare looks in Git for the pull requests of t, and changes its status without
// saving it. It is for when others may have opened some, or the status is from a
// backup. decisive tells whether what is written to Git can depend on what it found.
func (r *PullRequestTracker) Compare(ctx context.Context, t *autoscalingv1alpha1.Tailoring, c Comparison) (decisive bool, err error) {
	until, err := r.Pause.Until(ctx)
	if err != nil {
		return false, err
	}
	if r.clock().Before(until) {
		return false, &PausedError{until}
	}
	atelier, err := GetAtelier(ctx, r.Store)
	if err != nil {
		return false, err
	}
	req, err := buildWriteBackRequest(t, atelier, c.Cluster)
	if err != nil {
		return false, err
	}
	branches := []string{cmp.Or(c.Branch, req.Branch), req.Branch, t.Status.BranchName}
	if !c.Shared {
		branches = append(branches, controllerBranch(t, atelier))
	}
	name := req.Provider
	found, err := r.findPullRequests(ctx, t, branches, req.TargetName())
	if err != nil {
		return false, err
	}
	s := &t.Status
	before := s.DeepCopy()
	known, err := r.knownPullRequest(ctx, t, found)
	if err != nil {
		return false, err
	}
	if known != nil {
		ApplyPullRequest(s, known)
		RecordPullRequestState(s, known, name)
	}
	var unknown []foundPullRequest
	for _, pr := range found {
		switch {
		case isCurrent(s, pr.PullRequest):
		case findChange(s.Changes, pr.Number, pr.URL) != nil:
			RecordPullRequestState(s, pr.PullRequest, name)
		default:
			unknown = append(unknown, pr)
		}
	}
	if len(unknown) > 0 && !s.Ignored && (s.PRNumber == 0 || s.PRState != autoscalingv1alpha1.PRStateOpen) {
		newest := slices.MaxFunc(unknown, func(a, b foundPullRequest) int {
			open := func(pr foundPullRequest) int {
				if pr.State == provider.StateOpen {
					return 1
				}
				return 0
			}
			return cmp.Or(cmp.Compare(open(a), open(b)), cmp.Compare(a.Number, b.Number))
		})
		if !c.leaves(newest) && (newest.State == provider.StateOpen || newest.Number > s.PRNumber) {
			r.adopt(s, newest, name)
		}
	}
	return !equality.Semantic.DeepEqual(decisiveParts(before), decisiveParts(s)), nil
}

func (c Comparison) leaves(pr foundPullRequest) bool {
	if !c.Writing || pr.branch != c.Branch {
		return false
	}
	return pr.State == provider.StateOpen ||
		!c.Since.IsZero() && pr.CreatedAt != nil && !pr.CreatedAt.Before(c.Since.Add(-clockSkew))
}

func decisiveParts(s *autoscalingv1alpha1.TailoringStatus) []any {
	return []any{s.PRNumber, s.PRUrl, s.PRState, s.Ignored, s.MergedAt, s.LastPRUpdateTime}
}

func isCurrent(s *autoscalingv1alpha1.TailoringStatus, pr *provider.PullRequest) bool {
	return s.PRNumber == pr.Number && (s.PRUrl == "" || strings.EqualFold(s.PRUrl, pr.URL))
}

// findPullRequests returns the last pull request of each of the branches, if it is
// about target.
func (r *PullRequestTracker) findPullRequests(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, branches []string, target writer.TargetName,
) (found []foundPullRequest, err error) {
	ctx, cancel := context.WithTimeout(ctx, prCheckTimeout)
	defer cancel()
	p, repository, err := r.gitAccess(ctx, t, "")
	if err != nil {
		return nil, err
	}
	slices.Sort(branches)
	for _, branch := range slices.Compact(branches) {
		if branch == "" {
			continue
		}
		pr, err := p.GetPullRequestByBranch(ctx, repository, branch)
		if err != nil && !errors.Is(err, provider.ErrNotFound) {
			return nil, fmt.Errorf("the pull requests of the branch %s can't be read: %w", branch, err)
		}
		if err == nil && pr != nil && writer.SameTarget(writer.DescribedTarget(pr.Body), target) {
			found = append(found, foundPullRequest{pr, branch})
		}
	}
	return found, nil
}

// knownPullRequest returns the one in the status, or nil if it can't change any
// more or isn't there.
func (r *PullRequestTracker) knownPullRequest(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, found []foundPullRequest,
) (*provider.PullRequest, error) {
	s := &t.Status
	if s.PRNumber == 0 || s.PRState == autoscalingv1alpha1.PRStateMerged {
		return nil, nil
	}
	for _, pr := range found {
		if isCurrent(s, pr.PullRequest) {
			return pr.PullRequest, nil
		}
	}
	pr, _, err := r.fetchPullRequest(ctx, t, s.PRNumber, s.PRUrl)
	if errors.Is(err, provider.ErrNotFound) {
		return nil, nil
	}
	return pr, err
}

// adopt makes pr the current one of the status. What it changes isn't known.
func (r *PullRequestTracker) adopt(s *autoscalingv1alpha1.TailoringStatus, pr foundPullRequest, providerName string) {
	createdAt := metav1.NewTime(r.clock().UTC().Truncate(time.Second))
	if pr.CreatedAt != nil {
		createdAt = metav1.NewTime(pr.CreatedAt.UTC().Truncate(time.Second))
	}
	s.PRNumber, s.PRUrl, s.BranchName, s.CommitSHA, s.PRMessage = pr.Number, pr.URL, pr.branch, "", ""
	s.LastPRUpdateTime = &createdAt
	s.ArgoCDSyncTriggered, s.ArgoCDSyncTime = false, nil
	meta.RemoveStatusCondition(&s.Conditions, ConditionTypePRMerged)
	addChange(s, autoscalingv1alpha1.ChangeRecord{
		Provider: providerName, PRNumber: pr.Number, PRUrl: pr.URL, CreatedAt: createdAt, State: provider.StateOpen,
	})
	ApplyPullRequest(s, pr.PullRequest)
	RecordPullRequestState(s, pr.PullRequest, providerName)
}
