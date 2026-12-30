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
	"errors"
	"fmt"
	"sync"
	"time"

	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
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

// PullRequestReconciler records in the Tailoring status what became of the
// pull request Sartor opened: open, merged, closed or ignored. It is separate
// from the TailoringReconciler because pull requests change between analyses.
type PullRequestReconciler struct {
	client.Client

	// APIReader reads Tailorings without the cache before a status write;
	// defaults to the client.
	APIReader client.Reader

	// ControllerNamespace is the only namespace credential Secrets are read from.
	ControllerNamespace string

	// CheckInterval is the time between checks of an open pull request
	// (--pr-check-interval). Defaults to PRCheckInterval.
	CheckInterval time.Duration

	// NewGitProvider creates the Git provider; defaults to DefaultGitProviderFactory.
	NewGitProvider engine.GitProviderFactory

	// now returns the current time; overridable in tests.
	now func() time.Time
	// closedInterval replaces closedPRCheckInterval in tests.
	closedInterval time.Duration

	mu sync.Mutex
	// pausedUntil holds back every check after the provider reported a rate
	// limit, which applies to the credentials all Tailorings share.
	pausedUntil time.Time
}

// +kubebuilder:rbac:groups=autoscaling.sartorproj.io,resources=tailorings,verbs=get;list;watch
// +kubebuilder:rbac:groups=autoscaling.sartorproj.io,resources=tailorings/status,verbs=get;patch
// +kubebuilder:rbac:groups=autoscaling.sartorproj.io,resources=ateliers,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get

// Reconcile checks the Tailoring's pull request once and schedules the next check.
func (r *PullRequestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	tailoring, err := r.store().Tailoring(ctx, req.NamespacedName)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !engine.NeedsPullRequestCheck(tailoring) {
		return ctrl.Result{}, nil
	}
	if wait := r.rateLimitWait(); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	pr, providerName, err := r.fetchPullRequest(ctx, tailoring, tailoring.Status.PRNumber, tailoring.Status.PRUrl)
	if err != nil {
		if ctx.Err() != nil {
			return ctrl.Result{}, ctx.Err()
		}
		return r.handleCheckError(ctx, tailoring, err)
	}

	before := tailoring.Status
	if err := r.store().UpdatePullRequest(ctx, tailoring, func(s *autoscalingv1alpha1.TailoringStatus) {
		engine.ApplyPullRequest(s, pr)
		engine.RecordPullRequestState(s, pr, providerName)
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to record the pull request state: %w", err)
	}
	if ignored := engine.IsIgnored(pr); string(before.PRState) != pr.State || before.Ignored != ignored {
		log.FromContext(ctx).Info("Pull request state changed", "pr", pr.URL,
			"from", before.PRState, "to", pr.State, "ignored", ignored)
	}

	if len(engine.OpenEarlierChanges(&tailoring.Status)) > 0 {
		stillOpen, err := r.checkEarlierPullRequests(ctx, tailoring)
		if err != nil {
			return r.handleEarlierCheckError(ctx, err)
		}
		if stillOpen {
			return ctrl.Result{RequeueAfter: r.checkInterval()}, nil
		}
	}

	switch pr.State {
	case provider.StateMerged:
		return ctrl.Result{}, nil
	case provider.StateClosed:
		return ctrl.Result{RequeueAfter: r.slowInterval()}, nil
	default:
		return ctrl.Result{RequeueAfter: r.checkInterval()}, nil
	}
}

func (r *PullRequestReconciler) store() store.Store {
	return store.Kubernetes{Client: r.Client, Live: r.APIReader}
}

// checkEarlierPullRequests records the outcome of earlier pull requests that
// was not seen before the current one was opened, for example when a pull
// request is merged and the next one applied within one check interval. It
// reports whether one of them is still open.
func (r *PullRequestReconciler) checkEarlierPullRequests(ctx context.Context, t *autoscalingv1alpha1.Tailoring) (bool, error) {
	stillOpen := false
	for _, change := range engine.OpenEarlierChanges(&t.Status) {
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
		if err := r.store().UpdatePullRequest(ctx, t, func(s *autoscalingv1alpha1.TailoringStatus) {
			engine.RecordPullRequestState(s, pr, providerName)
		}); err != nil {
			return false, fmt.Errorf("failed to record the state of the earlier pull request %s: %w", change.PRUrl, err)
		}
	}
	return stillOpen, nil
}

// handleEarlierCheckError retries later. The PRMerged condition is about the
// current pull request, so it does not mention the failure.
func (r *PullRequestReconciler) handleEarlierCheckError(ctx context.Context, err error) (ctrl.Result, error) {
	var limited *provider.RateLimitError
	if errors.As(err, &limited) {
		until := r.pauseChecks(limited.ResetAt)
		log.FromContext(ctx).Info("Git provider rate limit reached, pausing pull request checks", "until", until, "error", err.Error())
		return ctrl.Result{RequeueAfter: until.Sub(r.clock())}, nil
	}
	return ctrl.Result{}, err
}

// fetchPullRequest asks the provider for a pull request of the Tailoring and
// also returns the provider's name.
func (r *PullRequestReconciler) fetchPullRequest(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, number int, url string,
) (*provider.PullRequest, string, error) {
	ctx, cancel := context.WithTimeout(ctx, prCheckTimeout)
	defer cancel()

	gitProvider, repository, err := r.gitAccess(ctx, t)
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
// as the write-back resolves them.
func (r *PullRequestReconciler) gitAccess(ctx context.Context, t *autoscalingv1alpha1.Tailoring) (provider.Provider, string, error) {
	atelier, err := engine.GetAtelier(ctx, r.store())
	if err != nil {
		return nil, "", err
	}
	gp := atelier.Spec.GitProvider
	repository, err := provider.NormalizeRepository(string(gp.Type), gp.BaseURL, t.Spec.WriteBack.Repository)
	if err != nil {
		return nil, "", err
	}
	gitProvider, err := engine.NewGitProvider(ctx, r.Client, atelier, r.ControllerNamespace, r.NewGitProvider)
	return gitProvider, repository, err
}

// handleCheckError records why the pull request could not be checked. The last
// known state stays, and the next check waits longer than usual.
func (r *PullRequestReconciler) handleCheckError(ctx context.Context, t *autoscalingv1alpha1.Tailoring, err error) (ctrl.Result, error) {
	name := engine.PullRequestName(&t.Status)
	record := func(reason, message string) error {
		return r.store().UpdatePullRequest(ctx, t, func(s *autoscalingv1alpha1.TailoringStatus) { engine.SetCheckFailure(s, reason, message) })
	}
	recordAndWait := func(wait time.Duration, reason, message string) (ctrl.Result, error) {
		if err := record(reason, message); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	var limited *provider.RateLimitError
	switch {
	case errors.As(err, &limited):
		until := r.pauseChecks(limited.ResetAt)
		log.FromContext(ctx).Info("Git provider rate limit reached, pausing pull request checks", "until", until, "error", err.Error())
		return recordAndWait(until.Sub(r.clock()), engine.ReasonRateLimited, fmt.Sprintf(
			"%s was not checked: the Git provider's rate limit is reached. Checks resume at %s; the last known state is kept",
			name, until.UTC().Format(time.RFC3339)))

	case errors.Is(err, provider.ErrNotFound):
		log.FromContext(ctx).Info("Pull request not found", "pr", t.Status.PRUrl, "error", err.Error())
		return recordAndWait(r.slowInterval(), engine.ReasonPullRequestNotFound, fmt.Sprintf(
			"%s was not found: it was deleted, spec.writeBack.repository changed, or the Git credentials cannot read it. "+
				"The last known state is kept (%v)", name, err))

	default:
		// Returning the error makes the queue back off; see SetupWithManager.
		return ctrl.Result{}, errors.Join(err, record(engine.ReasonPullRequestCheckFailed,
			fmt.Sprintf("%s could not be checked; the last known state is kept: %v", name, err)))
	}
}

// pauseChecks holds back all checks until resetAt, or for one check interval
// when the provider did not say, and returns when they resume.
func (r *PullRequestReconciler) pauseChecks(resetAt time.Time) time.Time {
	now := r.clock()
	wait := r.checkInterval()
	if !resetAt.IsZero() {
		wait = min(max(resetAt.Sub(now), MinPRCheckInterval), r.slowInterval())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pausedUntil = now.Add(wait)
	return r.pausedUntil
}

// rateLimitWait returns how long checks are still held back.
func (r *PullRequestReconciler) rateLimitWait() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pausedUntil.Sub(r.clock())
}

func (r *PullRequestReconciler) checkInterval() time.Duration {
	if r.CheckInterval > 0 {
		return r.CheckInterval
	}
	return PRCheckInterval
}

// slowInterval is the interval for pull requests that are unlikely to change.
func (r *PullRequestReconciler) slowInterval() time.Duration {
	if r.closedInterval > 0 {
		return r.closedInterval
	}
	return max(closedPRCheckInterval, r.checkInterval())
}

func (r *PullRequestReconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// pullRequestPredicates lets through existing Tailorings at start, a changed
// pull request, and pausing or unpausing. Everything else waits for the next
// scheduled check.
func pullRequestPredicates() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			before, ok := e.ObjectOld.(*autoscalingv1alpha1.Tailoring)
			if !ok {
				return false
			}
			after, ok := e.ObjectNew.(*autoscalingv1alpha1.Tailoring)
			if !ok {
				return false
			}
			return before.Status.PRNumber != after.Status.PRNumber ||
				before.Status.PRState != after.Status.PRState ||
				before.Spec.Paused != after.Spec.Paused
		},
	}
}

// SetupWithManager sets up the controller with the Manager. Failed checks are
// retried after the check interval, doubling up to the slow interval, instead
// of controller-runtime's default that starts at a few milliseconds.
func (r *PullRequestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&autoscalingv1alpha1.Tailoring{}, builder.WithPredicates(pullRequestPredicates())).
		Named("pullrequest").
		WithOptions(ctrlcontroller.Options{
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](r.checkInterval(), r.slowInterval()),
		}).
		Complete(r)
}
