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
	"cmp"
	"context"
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
	"github.com/sartorproj/sartor/internal/store"
)

const (
	// PRCheckInterval is the interval to check PR status.
	PRCheckInterval = engine.PRCheckInterval

	// MinPRCheckInterval is the shortest accepted --pr-check-interval.
	MinPRCheckInterval = engine.MinPRCheckInterval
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
	// closedInterval replaces the interval for closed pull requests in tests.
	closedInterval time.Duration

	pause engine.MemoryPause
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
	wait, err := r.tracker().Check(ctx, tailoring, log.FromContext(ctx))
	return ctrl.Result{RequeueAfter: wait}, err
}

func (r *PullRequestReconciler) store() store.Store {
	return store.Kubernetes{Client: r.Client, Live: r.APIReader}
}

func (r *PullRequestReconciler) tracker() *engine.PullRequestTracker {
	return &engine.PullRequestTracker{
		Store: r.store(), Secrets: r.Client, ControllerNamespace: r.ControllerNamespace, NewGitProvider: r.NewGitProvider,
		CheckInterval: r.CheckInterval, ClosedInterval: r.closedInterval, Pause: &r.pause, Now: r.now,
	}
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
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](cmp.Or(r.CheckInterval, PRCheckInterval), r.tracker().SlowInterval()),
		}).
		Complete(r)
}
