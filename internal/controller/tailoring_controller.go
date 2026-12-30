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
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/recommender"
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
	NewGitProvider GitProviderFactory

	// WorkloadSource selects where workload state is read from
	// (--workload-source). Defaults to WorkloadSourceKubernetes.
	WorkloadSource WorkloadSource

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

// engine returns the engine with the current settings.
func (r *TailoringReconciler) engine() *Engine {
	return &Engine{
		Client:              r.Client,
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
	logger := log.FromContext(ctx)
	e := r.engine()

	// Fetch the Tailoring instance
	tailoring := &autoscalingv1alpha1.Tailoring{}
	if err := r.Get(ctx, req.NamespacedName, tailoring); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if dueIn := e.analysisDueIn(tailoring); dueIn > 0 {
		logger.V(1).Info("Last analysis is fresh, skipping", "name", tailoring.Name, "namespace", tailoring.Namespace, "nextAnalysisIn", dueIn)
		e.recordTarget(ctx, tailoring, logger)
		return ctrl.Result{RequeueAfter: dueIn}, nil
	}

	logger.Info("Reconciling Tailoring", "name", tailoring.Name, "namespace", tailoring.Namespace)
	read := tailoring.DeepCopy()
	if before := tailoring.Status.ObservedTarget; observeTarget(tailoring) && before != nil {
		logger.Info("The target changed, discarding the last analysis", "from", before.String(), "to", tailoring.Status.ObservedTarget.String())
	}

	if err := e.checkStatusWritable(ctx, tailoring); err != nil {
		logger.Error(err, "Tailoring can't be analyzed until its spec is corrected", "name", tailoring.Name, "namespace", tailoring.Namespace)
		return ctrl.Result{RequeueAfter: e.analysisInterval()}, nil
	}

	// Get the Atelier configuration
	atelier, err := e.getAtelier(ctx)
	if err != nil {
		logger.Error(err, "Failed to get Atelier")
		return e.handleReconcileError(ctx, tailoring, logger, ConditionTypeReady, ReasonAtelierNotFound, err.Error())
	}
	clearNotReady(tailoring, ReasonAtelierNotFound)

	promClient, err := factory.New(ctx, e.Client, atelier, e.ControllerNamespace, factory.Options{
		// Without the Kubernetes API, ownership always comes from kube-state-metrics.
		OwnerJoinOnly: e.metricsOnly(),
	})
	if err != nil {
		logger.Error(err, "Failed to create metrics client")
		reason, message := metricsSourceFailure(atelier, err)
		return e.handleReconcileError(ctx, tailoring, logger, ConditionTypeAnalyzed, reason, message)
	}

	target, view, err := e.readWorkload(ctx, tailoring, promClient, logger)
	if err != nil {
		logger.Error(err, "Failed to read target workload")
		return e.handleTargetError(ctx, tailoring, logger, err)
	}
	tailoring.Status.TargetFound = true
	tailoring.Status.PodSource = target.PodSource()
	e.setCondition(tailoring, ConditionTypeTargetFound, metav1.ConditionTrue, "TargetFound", targetFoundMessage(target))
	clearNotReady(tailoring, ReasonTargetNotFound)
	clearUnusableTarget(tailoring)
	if tailoring.Spec.WriteBack.IncludeInitContainers {
		view.IncludeSidecars()
	}
	currentResources := view.Current
	ownerTargeted := e.checkOwner(ctx, tailoring, logger)
	e.setWorkloadStatus(tailoring, view)
	e.setGitOpsStatus(ctx, tailoring, atelier, target, view)

	profile := e.resolveFitProfile(ctx, tailoring, recommender.NewCalculator().GetRegistry(), logger)
	if target.LastRuns() > 0 {
		profile.sizeRuns(target.ID.Kind)
	}
	input, windowFallback := e.analysisInput(atelier, tailoring, target, view, profile)
	result, err := analysis.Analyze(ctx, promClient, input)
	var calcErr *analysis.CalculationError
	switch {
	case errors.Is(err, analysis.ErrNoMetrics):
		logger.Info("No metrics found for target workload")
		return e.handleReconcileError(ctx, tailoring, logger, ConditionTypeAnalyzed, "NoMetrics", noMetricsMessage(target, err))
	case errors.As(err, &calcErr):
		logger.Error(err, "Failed to calculate recommendations")
		e.setFitProfileCondition(tailoring, profile)
		return e.handleReconcileError(ctx, tailoring, logger, ConditionTypeAnalyzed, "CalculationError", err.Error())
	case err != nil:
		logger.Error(err, "Failed to get container metrics")
		return e.handleReconcileError(ctx, tailoring, logger, ConditionTypeAnalyzed, "MetricsQueryError", err.Error())
	}
	recommendations := result.Recommendations

	e.setFitProfileCondition(tailoring, profile)
	e.setProfileRecommendation(ctx, tailoring, result.Profile, profile, logger)
	tailoring.Status.Scaling = result.Scaling
	e.setRuntimeCapCondition(tailoring, result.Policy)
	e.setProvisioning(tailoring, result.Provisioning)
	e.setConfidence(tailoring, result.Analysis.Confidence)
	e.setConflictCondition(tailoring)
	e.setScalingPointCondition(tailoring, recommendations, currentResources, assumedKeptBy(tailoring))
	identity := tailoring.TargetIdentity()
	tailoring.Status.ObservedTarget = &identity
	tailoring.Status.LastAnalysis = result.Analysis
	tailoring.Status.RecommendationHistory = appendRecommendation(tailoring.Status.RecommendationHistory, result.Analysis, result.Analysis.Timestamp.Time)
	tailoring.Status.ObservedGeneration = tailoring.Generation
	tailoring.Status.ConsecutiveFailures = 0
	e.verifyChanges(ctx, promClient, tailoring, input, logger)
	tailoring.Status.NextAnalysisTime = &metav1.Time{Time: e.nextAnalysisAt(tailoring)}
	switch {
	case profile.fallback != "":
		e.setCondition(tailoring, ConditionTypeAnalyzed, metav1.ConditionTrue, ReasonFitProfileFallback,
			strings.TrimSpace("Resource analysis completed with a fallback: "+profile.fallback+" "+windowFallback))
	case windowFallback != "":
		e.setCondition(tailoring, ConditionTypeAnalyzed, metav1.ConditionTrue, ReasonInvalidAnalysisWindow,
			"Resource analysis completed with a fallback: "+windowFallback)
	default:
		e.setCondition(tailoring, ConditionTypeAnalyzed, metav1.ConditionTrue, "AnalysisComplete", "Resource analysis completed")
	}

	// Check if Tailoring is paused (dry-run mode)
	if tailoring.Spec.Paused {
		logger.Info("Tailoring is paused, skipping Cut creation")
		e.setCondition(tailoring, ConditionTypeReady, metav1.ConditionTrue, "Paused", "Tailoring is paused, recommendations calculated but no Cut created")
		return e.updateStatusAndRequeue(ctx, tailoring, read, logger)
	}

	if reason, message := withheld(target, ownerTargeted); reason != "" {
		logger.Info("Nothing is written to Git", "reason", reason, "message", message)
		e.setCondition(tailoring, ConditionTypeReady, metav1.ConditionFalse, reason, message)
		return e.updateStatusAndRequeue(ctx, tailoring, read, logger)
	}

	if len(view.Disagreeing) > 0 {
		logger.Info("Pods disagree on requests/limits, skipping write-back until the next analysis", "containers", view.Disagreeing)
		e.setCondition(tailoring, ConditionTypeReady, metav1.ConditionFalse, ReasonPodsDisagree,
			fmt.Sprintf("Pods of the target report different requests/limits for %s (e.g. during a rollout); write-back skipped until the next analysis",
				strings.Join(view.Disagreeing, ", ")))
		return e.updateStatusAndRequeue(ctx, tailoring, read, logger)
	}

	if e.EnableGitWriteBack {
		if same, err := e.unchanged(ctx, read); err != nil || !same {
			logger.Info("The Tailoring was changed during the analysis, starting over", "name", tailoring.Name, "namespace", tailoring.Namespace)
			return ctrl.Result{RequeueAfter: time.Second}, err
		}
	}

	// Check cooldown period
	if !e.checkCooldownPeriod(tailoring, atelier) {
		logger.Info("Cooldown period not elapsed, skipping PR creation")
		e.withholdWriteBack(ctx, tailoring, atelier, currentResources, "CooldownActive", "Cooldown period has not elapsed", logger)
		return e.updateStatusAndRequeue(ctx, tailoring, read, logger)
	}

	// Check if changes exceed threshold
	minChangePercent := MinChangePercent(atelier)
	if !result.NeedsHigherLimit && !recommender.ShouldCreateCut(recommendations, currentResources, minChangePercent) {
		logger.Info("Changes do not exceed threshold, skipping PR creation")
		e.withholdWriteBack(ctx, tailoring, atelier, currentResources, "BelowThreshold", "Resource changes below threshold", logger)
		return e.updateStatusAndRequeue(ctx, tailoring, read, logger)
	}

	if notes := e.reconcileGitOps(ctx, tailoring, atelier, currentResources, logger); len(notes) > 0 {
		keptBy := map[string]bool{}
		for _, n := range notes {
			if n.Kind == writer.KindScaledObject && n.KeepsScalingPoint {
				keptBy[n.Name] = true
			}
		}
		e.setScalingPointCondition(tailoring, recommendations, currentResources, keptBy)
	}
	return e.updateStatusAndRequeue(ctx, tailoring, read, logger)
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
		r.startedAt = r.engine().clock()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&autoscalingv1alpha1.Tailoring{}, builder.WithPredicates(tailoringPredicates())).
		Named("tailoring").
		Complete(r)
}
