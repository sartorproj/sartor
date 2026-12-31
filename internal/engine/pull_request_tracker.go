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
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	// PRCheckInterval is the interval to check PR status.
	PRCheckInterval = 5 * time.Minute

	// MinPRCheckInterval is the shortest accepted --pr-check-interval.
	MinPRCheckInterval = time.Minute

	// closedPRCheckInterval is the time between checks of a closed pull
	// request, which can still be reopened, labeled or unlabeled. It also caps
	// the backoff after failures.
	closedPRCheckInterval = time.Hour

	// prCheckTimeout bounds one check, so a hanging provider does not block
	// the checks of the other Tailorings.
	prCheckTimeout = 30 * time.Second
)

// GitPause is how long nothing may be asked of the Git provider, because its rate
// limit is reached. That applies to the credentials all Tailorings share.
type GitPause interface {
	Until(ctx context.Context) (time.Time, error)
	Pause(ctx context.Context, until time.Time, why error) error
}

// MemoryPause is a GitPause of one process.
type MemoryPause struct {
	mu    sync.Mutex
	until time.Time
}

// Until implements GitPause.
func (p *MemoryPause) Until(context.Context) (time.Time, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.until, nil
}

// Pause implements GitPause.
func (p *MemoryPause) Pause(_ context.Context, until time.Time, _ error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.until = until
	return nil
}

// PullRequestTracker records in the Tailoring status what became of the pull
// request Sartor opened: open, merged, closed or ignored.
type PullRequestTracker struct {
	Store store.Store
	// Secrets reads the Git credentials, only from ControllerNamespace.
	Secrets             client.Reader
	ControllerNamespace string
	// NewGitProvider creates the Git provider; defaults to DefaultGitProviderFactory.
	NewGitProvider GitProviderFactory

	// CheckInterval is the time between checks of an open pull request, and
	// ClosedInterval that for closed ones. They default to PRCheckInterval and an hour.
	CheckInterval, ClosedInterval time.Duration

	Pause GitPause
	// Now returns the current time; defaults to time.Now.
	Now func() time.Time
}

// Check asks for the pull request of t once. It returns the time until the next
// check, or 0 when there is nothing left to check.
func (r *PullRequestTracker) Check(ctx context.Context, tailoring *autoscalingv1alpha1.Tailoring, logger logr.Logger) (time.Duration, error) {
	if !NeedsPullRequestCheck(tailoring) {
		return 0, nil
	}
	until, err := r.Pause.Until(ctx)
	if err != nil {
		return 0, err
	}
	if wait := until.Sub(r.clock()); wait > 0 {
		return wait, nil
	}

	pr, providerName, err := r.fetchPullRequest(ctx, tailoring, tailoring.Status.PRNumber, tailoring.Status.PRUrl)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return r.handleCheckError(ctx, tailoring, err, logger)
	}

	before := tailoring.Status
	if err := r.Store.UpdatePullRequest(ctx, tailoring, func(s *autoscalingv1alpha1.TailoringStatus) {
		ApplyPullRequest(s, pr)
		RecordPullRequestState(s, pr, providerName)
	}); err != nil {
		return 0, fmt.Errorf("failed to record the pull request state: %w", err)
	}
	if ignored := IsIgnored(pr); string(before.PRState) != pr.State || before.Ignored != ignored {
		logger.Info("Pull request state changed", "pr", pr.URL,
			"from", before.PRState, "to", pr.State, "ignored", ignored)
	}

	if len(OpenEarlierChanges(&tailoring.Status)) > 0 {
		stillOpen, err := r.checkEarlierPullRequests(ctx, tailoring)
		if err != nil {
			return r.handleEarlierCheckError(ctx, err, logger)
		}
		if stillOpen {
			return r.checkInterval(), nil
		}
	}

	switch pr.State {
	case provider.StateMerged:
		return 0, nil
	case provider.StateClosed:
		return r.SlowInterval(), nil
	default:
		return r.checkInterval(), nil
	}
}

// checkEarlierPullRequests records the outcome of earlier pull requests that
// was not seen before the current one was opened, for example when a pull
// request is merged and the next one applied within one check interval. It
// reports whether one of them is still open.
func (r *PullRequestTracker) checkEarlierPullRequests(ctx context.Context, t *autoscalingv1alpha1.Tailoring) (bool, error) {
	stillOpen := false
	for _, change := range OpenEarlierChanges(&t.Status) {
		pr, providerName, err := r.fetchPullRequest(ctx, t, change.PRNumber, change.PRUrl)
		if errors.Is(err, provider.ErrNotFound) {
			// Without an end, a deleted pull request or one in a former
			// repository would be asked for forever.
			pr, err = &provider.PullRequest{Number: change.PRNumber, URL: change.PRUrl, State: provider.StateClosed}, nil
		}
		if err != nil {
			return false, fmt.Errorf("failed to check the earlier pull request %s: %w", change.PRUrl, err)
		}
		stillOpen = stillOpen || pr.State == provider.StateOpen
		if err := r.Store.UpdatePullRequest(ctx, t, func(s *autoscalingv1alpha1.TailoringStatus) {
			RecordPullRequestState(s, pr, providerName)
		}); err != nil {
			return false, fmt.Errorf("failed to record the state of the earlier pull request %s: %w", change.PRUrl, err)
		}
	}
	return stillOpen, nil
}

// handleEarlierCheckError retries later. The PRMerged condition is about the
// current pull request, so it does not mention the failure.
func (r *PullRequestTracker) handleEarlierCheckError(ctx context.Context, err error, logger logr.Logger) (time.Duration, error) {
	var limited *provider.RateLimitError
	if errors.As(err, &limited) {
		until, err := r.pauseChecks(ctx, limited)
		if err != nil {
			return 0, err
		}
		logger.Info("Git provider rate limit reached, pausing pull request checks", "until", until, "error", limited.Error())
		return until.Sub(r.clock()), nil
	}
	return 0, err
}

// fetchPullRequest asks the provider for a pull request of the Tailoring and
// also returns the provider's name.
func (r *PullRequestTracker) fetchPullRequest(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, number int, url string,
) (*provider.PullRequest, string, error) {
	ctx, cancel := context.WithTimeout(ctx, prCheckTimeout)
	defer cancel()

	gitProvider, repository, err := r.gitAccess(ctx, t, url)
	if err != nil {
		return nil, "", err
	}
	pr, err := gitProvider.GetPullRequest(ctx, repository, number)
	if err != nil {
		return nil, "", err
	}
	// Numbers are per repository: after an edit of spec.writeBack.repository
	// the same number can be somebody else's pull request.
	same, err := provider.SamePullRequest(ctx, gitProvider, url, pr)
	if err != nil {
		return nil, "", err
	}
	if !same {
		return nil, "", fmt.Errorf("#%d in %s is %s: %w", number, repository, pr.URL, provider.ErrNotFound)
	}
	if url != "" {
		// Its record would not be found under the address after a rename.
		pr.URL = url
	}
	return pr, gitProvider.Name(), nil
}

// gitAccess returns the Git provider and the Tailoring's repository, resolved
// as the write-back resolves them. Without a Tailoring and an override that names it,
// it is that of the pull request at url.
func (r *PullRequestTracker) gitAccess(ctx context.Context, t *autoscalingv1alpha1.Tailoring, url string) (provider.Provider, string, error) {
	atelier, err := GetAtelier(ctx, r.Store)
	if err != nil {
		return nil, "", err
	}
	gp := atelier.Spec.GitProvider
	repository := t.Spec.WriteBack.Repository
	if repository == "" && store.WithoutTailoring(t) {
		repository = provider.RepositoryOf(url)
	}
	repository, err = provider.NormalizeRepository(string(gp.Type), gp.BaseURL, repository)
	if err != nil {
		return nil, "", err
	}
	gitProvider, err := NewGitProvider(ctx, r.Secrets, atelier, r.ControllerNamespace, r.NewGitProvider)
	return gitProvider, repository, err
}

// handleCheckError records why the pull request could not be checked. The last
// known state stays, and the next check waits longer than usual.
func (r *PullRequestTracker) handleCheckError(ctx context.Context, t *autoscalingv1alpha1.Tailoring, err error, logger logr.Logger) (time.Duration, error) {
	name := PullRequestName(&t.Status)
	record := func(reason, message string) error {
		return r.Store.UpdatePullRequest(ctx, t, func(s *autoscalingv1alpha1.TailoringStatus) { SetCheckFailure(s, reason, message) })
	}
	recordAndWait := func(wait time.Duration, reason, message string) (time.Duration, error) {
		if err := record(reason, message); err != nil {
			return 0, err
		}
		return wait, nil
	}

	var limited *provider.RateLimitError
	switch {
	case errors.As(err, &limited):
		until, err := r.pauseChecks(ctx, limited)
		if err != nil {
			return 0, err
		}
		logger.Info("Git provider rate limit reached, pausing pull request checks", "until", until, "error", limited.Error())
		return recordAndWait(until.Sub(r.clock()), ReasonRateLimited, fmt.Sprintf(
			"%s was not checked: the Git provider's rate limit is reached. Checks resume at %s; the last known state is kept",
			name, until.UTC().Format(time.RFC3339)))

	case errors.Is(err, provider.ErrNotFound):
		logger.Info("Pull request not found", "pr", t.Status.PRUrl, "error", err.Error())
		return recordAndWait(r.SlowInterval(), ReasonPullRequestNotFound, fmt.Sprintf(
			"%s was not found: it was deleted, spec.writeBack.repository changed, or the Git credentials cannot read it. "+
				"The last known state is kept (%v)", name, err))

	default:
		// Returning the error makes the caller wait longer each time.
		return 0, errors.Join(err, record(ReasonPullRequestCheckFailed,
			fmt.Sprintf("%s could not be checked; the last known state is kept: %v", name, err)))
	}
}

func (r *PullRequestTracker) pauseChecks(ctx context.Context, limited *provider.RateLimitError) (time.Time, error) {
	until := r.PauseUntil(limited.ResetAt)
	return until, r.Pause.Pause(ctx, until, limited.Err)
}

// PauseUntil returns when to go on after a rate limit that ends at resetAt, or in
// one check interval when the provider did not say.
func (r *PullRequestTracker) PauseUntil(resetAt time.Time) time.Time {
	now := r.clock()
	wait := r.checkInterval()
	if !resetAt.IsZero() {
		wait = min(max(resetAt.Sub(now), MinPRCheckInterval), r.SlowInterval())
	}
	return now.Add(wait)
}

func (r *PullRequestTracker) checkInterval() time.Duration {
	if r.CheckInterval > 0 {
		return r.CheckInterval
	}
	return PRCheckInterval
}

// SlowInterval is the interval for pull requests that are unlikely to change.
func (r *PullRequestTracker) SlowInterval() time.Duration {
	if r.ClosedInterval > 0 {
		return r.ClosedInterval
	}
	return max(closedPRCheckInterval, r.checkInterval())
}

func (r *PullRequestTracker) clock() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}
