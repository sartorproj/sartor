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

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// TailoringReconciler reconciles a Tailoring object.
type TailoringReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// AnalysisInterval is the minimum time between analyses of a Tailoring
	// whose spec has not changed. Defaults to DefaultAnalysisInterval.
	AnalysisInterval time.Duration

	// ControllerNamespace is the only namespace credential Secrets are read from.
	ControllerNamespace string

	// EnableGitWriteBack allows the controller to push changes and open PRs
	// (--enable-git-writeback). When false the controller never touches git.
	EnableGitWriteBack bool

	// NewGitProvider creates the Git provider; defaults to DefaultGitProviderFactory.
	NewGitProvider engine.GitProviderFactory

	// WorkloadSource selects where workload state is read from
	// (--workload-source). Defaults to WorkloadSourceKubernetes.
	WorkloadSource engine.WorkloadSource

	// TargetKinds are the kinds a Tailoring can target besides Deployment,
	// StatefulSet and DaemonSet (--target-kinds-config). Nil means none. They
	// are not used with WorkloadSourceMetrics.
	TargetKinds *targetkind.Registry

	// OOMPatching is true when Sartor also raises memory limits in the cluster
	// (--enable-oom-patching).
	OOMPatching bool

	// APIReader reads autoscalers without the cache; defaults to the client.
	APIReader client.Reader

	// now returns the current time; overridable in tests.
	now func() time.Time
	// jitter returns the spread offset in [0, 1); overridable in tests.
	jitter func(*autoscalingv1alpha1.Tailoring) float64
	// startedAt is when the controller started; analyses that fell due
	// before it are spread after it.
	startedAt time.Time
}

func (r *TailoringReconciler) store() store.Store {
	return store.Kubernetes{Client: r.Client, Live: r.APIReader}
}

// engine returns the engine with the current settings.
func (r *TailoringReconciler) engine() *engine.Engine {
	return &engine.Engine{
		Store:               r.store(),
		Cluster:             r.Client,
		AnalysisInterval:    r.AnalysisInterval,
		ControllerNamespace: r.ControllerNamespace,
		EnableGitWriteBack:  r.EnableGitWriteBack,
		NewGitProvider:      r.NewGitProvider,
		WorkloadSource:      r.WorkloadSource,
		TargetKinds:         r.TargetKinds,
		OOMPatching:         r.OOMPatching,
		APIReader:           r.APIReader,
		Now:                 r.now,
		Jitter:              r.jitter,
		StartedAt:           r.startedAt,
	}
}

// +kubebuilder:rbac:groups=autoscaling.sartorproj.io,resources=tailorings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=autoscaling.sartorproj.io,resources=tailorings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=autoscaling.sartorproj.io,resources=tailorings/finalizers,verbs=update
// +kubebuilder:rbac:groups=autoscaling.sartorproj.io,resources=ateliers,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list
// +kubebuilder:rbac:groups=autoscaling.k8s.io,resources=verticalpodautoscalers,verbs=get;list
// +kubebuilder:rbac:groups=keda.sh,resources=scaledobjects,verbs=get;list
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups="",resources=resourcequotas,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=limitranges,verbs=get;list;watch

// Reconcile implements the reconciliation loop for Tailoring resources.
func (r *TailoringReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	tailoring, err := r.store().Tailoring(ctx, req.NamespacedName)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	wait, err := r.engine().Run(ctx, tailoring, log.FromContext(ctx))
	return ctrl.Result{RequeueAfter: wait}, err
}

// tailoringPredicates filters Tailoring events: only creation, deletion and
// spec changes (metadata.generation bumps) trigger a reconcile, so the
// controller's own status writes do not re-run the analysis.
func tailoringPredicates() predicate.Predicate {
	return predicate.GenerationChangedPredicate{}
}

// SetupWithManager sets up the controller with the Manager.
func (r *TailoringReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.startedAt.IsZero() {
		r.startedAt = r.engine().Clock()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&autoscalingv1alpha1.Tailoring{}, builder.WithPredicates(tailoringPredicates())).
		Named("tailoring").
		Complete(r)
}
