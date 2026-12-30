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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/workload"
)

const (
	// ConditionTypeReady indicates the Tailoring is ready.
	ConditionTypeReady = "Ready"
	// ConditionTypeAnalyzed indicates analysis has been performed.
	ConditionTypeAnalyzed = "Analyzed"
	// ConditionTypeTargetFound indicates the target workload exists.
	ConditionTypeTargetFound = "TargetFound"
	// ConditionTypePRCreated indicates if the PR was created.
	ConditionTypePRCreated = "PRCreated"
	// ConditionTypePRMerged indicates if the PR was merged.
	ConditionTypePRMerged = "PRMerged"
	// ConditionTypeFitProfileResolved indicates whether the referenced
	// FitProfile was used as configured.
	ConditionTypeFitProfileResolved = "FitProfileResolved"

	// ReasonFitProfileFallback is set on the FitProfileResolved and Analyzed
	// conditions when the analysis could not use the FitProfile as
	// configured and fell back to default strategy settings.
	ReasonFitProfileFallback = "FitProfileFallback"

	// ReasonInvalidAnalysisWindow is set on the Analyzed condition when the
	// configured analysis window can't be read and another one was used.
	ReasonInvalidAnalysisWindow = "InvalidAnalysisWindow"

	// ReasonAtelierNotFound is set on the Ready condition when there is no
	// Atelier to analyze with.
	ReasonAtelierNotFound = "AtelierNotFound"

	// ReasonTargetNotFound is set on the TargetFound and Ready conditions when
	// the target workload could not be read.
	ReasonTargetNotFound = "TargetNotFound"

	// SartorIgnoreLabel is the label that indicates the PR should be ignored.
	SartorIgnoreLabel = "sartor-ignore"

	// DefaultRequeueInterval is the retry interval after a failed reconciliation.
	DefaultRequeueInterval = 5 * time.Minute
	// DefaultAnalysisInterval is the default minimum time between analyses of
	// an unchanged Tailoring (--analysis-interval).
	DefaultAnalysisInterval = 6 * time.Hour
	// PRCheckInterval is the interval to check PR status.
	PRCheckInterval = 5 * time.Minute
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

// checkStatusWritable returns an error when the API server refuses status
// updates because of an unreadable analysisWindow in the spec, as Kubernetes
// before 1.33 does. Without a saved status every retry would analyze again,
// and open another pull request after the last one was closed.
func (e *Engine) checkStatusWritable(ctx context.Context, tailoring *autoscalingv1alpha1.Tailoring) error {
	if tailoring.Spec.AnalysisWindow == nil {
		return nil
	}
	if _, err := tailoring.Spec.AnalysisWindow.Parse(); err == nil {
		return nil
	}
	if err := e.Status().Update(ctx, tailoring.DeepCopy(), client.DryRunAll); apierrors.IsInvalid(err) {
		return err
	}
	return nil
}

// analysisInput resolves the settings of the analysis of tailoring.
// windowFallback says which analysis window could not be read, if any.
func (e *Engine) analysisInput(
	atelier *autoscalingv1alpha1.Atelier,
	tailoring *autoscalingv1alpha1.Tailoring,
	target *workload.Target,
	view *analysis.WorkloadView,
	profile resolvedFitProfile,
) (input analysis.Input, windowFallback string) {
	window, windowFallback := analysis.ConfiguredWindow(tailoring, atelier)
	safetyRails := SafetyRails(atelier)
	applySafetyRailsOverride(&safetyRails, profile.safetyRails)
	if target.Definition != nil {
		safetyRails.RequireCPU()
	}

	return analysis.Input{
		Namespace:           tailoring.TargetNamespace(),
		Workload:            target.Metrics,
		View:                *view,
		Window:              window,
		ExcludeContainers:   tailoring.Spec.ExcludeContainers,
		Containers:          target.SizedContainers(),
		LastRuns:            target.LastRuns(),
		WriteBackType:       tailoring.Spec.WriteBack.Type,
		Strategy:            profile.strategy,
		Parameters:          profile.params,
		EnablePeakDetection: profile.enablePeakDetection,
		EnableNormalization: profile.enableNormalization,
		Policy:              recommendationPolicy(atelier, tailoring),
		SafetyRails:         safetyRails,
		MinChangePercent:    MinChangePercent(atelier),
		Profile:             profileOptions(tailoring, profile),
		Now:                 e.clock,
	}, windowFallback
}

// updateStatusAndRequeue persists the status after an analysis and schedules
// the next one. The status write itself does not trigger a reconcile because
// the controller only reacts to generation (spec) changes.
func (e *Engine) updateStatusAndRequeue(
	ctx context.Context,
	tailoring, read *autoscalingv1alpha1.Tailoring,
	logger logr.Logger,
) (ctrl.Result, error) {
	if err := e.saveAnalysis(ctx, tailoring, read); err != nil {
		logger.Error(err, "Failed to update status")
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: max(e.analysisDueIn(tailoring), time.Second)}, nil
}

// handleReconcileError records a failed analysis and retries with exponential
// backoff (persisted in the status, so restarts and spec edits keep it).
func (e *Engine) handleReconcileError(
	ctx context.Context,
	tailoring *autoscalingv1alpha1.Tailoring,
	logger logr.Logger,
	conditionType, reason, message string,
) (ctrl.Result, error) {
	e.setCondition(tailoring, conditionType, metav1.ConditionFalse, reason, message)
	wait := e.scheduleRetry(tailoring)
	if updateErr := e.Status().Update(ctx, tailoring); updateErr != nil {
		logger.Error(updateErr, "Failed to update status")
	}
	return ctrl.Result{RequeueAfter: wait}, nil
}

// applySafetyRailsOverride applies FitProfile safety rails overrides to the base safety rails.
func applySafetyRailsOverride(safetyRails *recommender.SafetyRails, override *autoscalingv1alpha1.SafetyRailsConfig) {
	if override == nil {
		return
	}
	if override.MinCPU != nil {
		safetyRails.MinCPU = override.MinCPU
	}
	if override.MinMemory != nil {
		safetyRails.MinMemory = override.MinMemory
	}
	if override.MaxCPU != nil {
		safetyRails.MaxCPU = override.MaxCPU
	}
	if override.MaxMemory != nil {
		safetyRails.MaxMemory = override.MaxMemory
	}
}

// defaultCooldown applies when the Atelier has no readable cooldownPeriod.
const defaultCooldown = 7 * 24 * time.Hour

// checkCooldownPeriod checks if the cooldown period has elapsed since the last PR update.
func (e *Engine) checkCooldownPeriod(tailoring *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier) bool {
	if tailoring.Status.LastPRUpdateTime == nil {
		return true // No previous PR, cooldown doesn't apply
	}
	cooldown := defaultCooldown
	if atelier.Spec.PRSettings != nil && atelier.Spec.PRSettings.CooldownPeriod != nil {
		if d, err := atelier.Spec.PRSettings.CooldownPeriod.Parse(); err == nil {
			cooldown = d
		}
	}
	return time.Since(tailoring.Status.LastPRUpdateTime.Time) >= cooldown
}

// MinChangePercent returns the minimum change percentage threshold from atelier settings.
func MinChangePercent(atelier *autoscalingv1alpha1.Atelier) int32 {
	minChangePercent := int32(analysis.DefaultMinChangePercent)
	if atelier.Spec.PRSettings != nil && atelier.Spec.PRSettings.MinChangePercent != nil {
		minChangePercent = *atelier.Spec.PRSettings.MinChangePercent
	}
	return minChangePercent
}

// getAtelier retrieves the Atelier configuration.
func (e *Engine) getAtelier(ctx context.Context) (*autoscalingv1alpha1.Atelier, error) {
	atelierList := &autoscalingv1alpha1.AtelierList{}
	if err := e.List(ctx, atelierList); err != nil {
		return nil, fmt.Errorf("failed to list Ateliers: %w", err)
	}

	if len(atelierList.Items) == 0 {
		return nil, fmt.Errorf("no Atelier found")
	}

	// Use the first Atelier (single Atelier per cluster)
	return &atelierList.Items[0], nil
}

// metricsSourceFailure returns the reason and message of the Analyzed
// condition for an error of factory.New.
func metricsSourceFailure(atelier *autoscalingv1alpha1.Atelier, err error) (reason, message string) {
	prefix := "MetricsSource"
	if atelier.Spec.MetricsSourceType() == autoscalingv1alpha1.MetricsSourcePrometheus {
		prefix = "Prometheus"
	}
	if !factory.IsCredentialsError(err) {
		return prefix + "ClientError", err.Error()
	}
	reason = prefix + "ConfigError"
	if IsSecretNamespaceError(err) {
		reason = ReasonSecretNamespaceNotAllowed
	}
	return reason, fmt.Sprintf("failed to get %s secret: %v", factory.DisplayName(atelier), err)
}

// SafetyRails extracts safety rails from the Atelier.
func SafetyRails(atelier *autoscalingv1alpha1.Atelier) recommender.SafetyRails {
	rails := recommender.SafetyRails{}

	if atelier.Spec.SafetyRails != nil {
		rails.MinCPU = atelier.Spec.SafetyRails.MinCPU
		rails.MinMemory = atelier.Spec.SafetyRails.MinMemory
		rails.MaxCPU = atelier.Spec.SafetyRails.MaxCPU
		rails.MaxMemory = atelier.Spec.SafetyRails.MaxMemory
	}

	return rails
}

// resolvedFitProfile is the strategy configuration an analysis uses.
type resolvedFitProfile struct {
	// ref is the FitProfile as namespace/name.
	ref                 string
	strategy            string
	params              map[string]interface{}
	enablePeakDetection bool
	enableNormalization bool
	safetyRails         *autoscalingv1alpha1.SafetyRailsConfig
	// fallback explains why the FitProfile could not be used as configured;
	// empty when it was.
	fallback string
}

// resolveFitProfile resolves the FitProfile reference and extracts its
// configuration. A missing FitProfile falls back to the percentile strategy
// with default parameters, invalid parameters to default parameters, and an
// unknown strategy to the percentile strategy; fallback records why.
func (e *Engine) resolveFitProfile(
	ctx context.Context,
	tailoring *autoscalingv1alpha1.Tailoring,
	registry *strategy.StrategyRegistry,
	logger logr.Logger,
) resolvedFitProfile {
	key := types.NamespacedName{Name: tailoring.Spec.FitProfileRef.Name, Namespace: tailoring.Spec.FitProfileRef.Namespace}
	if key.Namespace == "" {
		key.Namespace = tailoring.Namespace
	}
	res := resolvedFitProfile{
		ref:      key.String(),
		strategy: strategy.StrategyNamePercentile,
		params:   map[string]interface{}{},
	}

	fitProfile := &autoscalingv1alpha1.FitProfile{}
	if err := e.Get(ctx, key, fitProfile); err != nil {
		logger.Error(err, "Failed to get FitProfile, falling back to the percentile strategy", "fitProfile", res.ref)
		if apierrors.IsNotFound(err) {
			res.fallback = fmt.Sprintf("FitProfile %s not found; using the percentile strategy with default parameters", res.ref)
		} else {
			res.fallback = fmt.Sprintf("FitProfile %s could not be read (%v); using the percentile strategy with default parameters", res.ref, err)
		}
		return res
	}
	res.safetyRails = fitProfile.Spec.SafetyRailsOverride

	var fallbacks []string
	if fitProfile.Spec.Parameters != nil && fitProfile.Spec.Parameters.Raw != nil {
		var params map[string]interface{}
		if err := json.Unmarshal(fitProfile.Spec.Parameters.Raw, &params); err != nil {
			logger.Error(err, "Failed to parse FitProfile parameters, using default parameters", "fitProfile", res.ref)
			fallbacks = append(fallbacks, fmt.Sprintf("FitProfile %s has invalid parameters (%v); using default parameters", res.ref, err))
		} else if params != nil {
			res.params = params
		}
	}

	if _, ok := registry.Get(fitProfile.Spec.Strategy); ok {
		res.strategy = fitProfile.Spec.Strategy
	} else {
		logger.Info("FitProfile references an unknown strategy, falling back to the percentile strategy",
			"fitProfile", res.ref, "strategy", fitProfile.Spec.Strategy)
		fallbacks = append(fallbacks, fmt.Sprintf("FitProfile %s references unknown strategy %q; using the percentile strategy", res.ref, fitProfile.Spec.Strategy))
	}
	res.fallback = strings.Join(fallbacks, "; ")

	// Extract enable flags from parameters (for DSP strategy)
	if enablePeak, ok := res.params["enablePeakDetection"].(bool); ok {
		res.enablePeakDetection = enablePeak
	}
	if enableNorm, ok := res.params["enableNormalization"].(bool); ok {
		res.enableNormalization = enableNorm
	}
	return res
}

// sizeRuns replaces the settings that don't fit pods that run to completion: a
// forecast needs usage over time, and each run has only a peak.
func (p *resolvedFitProfile) sizeRuns(kind string) {
	if p.strategy == strategy.StrategyNamePercentile {
		return
	}
	params := map[string]interface{}{}
	if v, ok := p.params[analysis.ParamMaxChangePercent]; ok {
		params[analysis.ParamMaxChangePercent] = v
	}
	text := fmt.Sprintf("the pods of a %s run to completion, so they are sized from the highest usage of the last runs and not with the %s strategy", kind, p.strategy)
	if p.fallback != "" {
		text = p.fallback + "; " + text
	}
	p.strategy, p.params, p.fallback = strategy.StrategyNamePercentile, params, text
}

// setFitProfileCondition records whether the FitProfile was used as configured.
func (e *Engine) setFitProfileCondition(tailoring *autoscalingv1alpha1.Tailoring, profile resolvedFitProfile) {
	if profile.fallback != "" {
		e.setCondition(tailoring, ConditionTypeFitProfileResolved, metav1.ConditionFalse, ReasonFitProfileFallback, profile.fallback)
		return
	}
	e.setCondition(tailoring, ConditionTypeFitProfileResolved, metav1.ConditionTrue, "FitProfileResolved",
		fmt.Sprintf("Using FitProfile %s with the %s strategy", profile.ref, profile.strategy))
}

// setCondition sets a condition on the Tailoring status.
func (e *Engine) setCondition(tailoring *autoscalingv1alpha1.Tailoring, conditionType string, status metav1.ConditionStatus, reason, message string) {
	condition := metav1.Condition{
		Type:               conditionType,
		Status:             status,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	}
	meta.SetStatusCondition(&tailoring.Status.Conditions, condition)
}

// clearNotReady removes a Ready condition that is False only because of reason,
// once that is resolved. A successful analysis sets Ready again; until then the
// Tailoring is like one that was never analyzed, and Ready must not blame a
// problem that is gone.
func clearNotReady(tailoring *autoscalingv1alpha1.Tailoring, reason string) {
	c := meta.FindStatusCondition(tailoring.Status.Conditions, ConditionTypeReady)
	if c != nil && c.Status == metav1.ConditionFalse && c.Reason == reason {
		meta.RemoveStatusCondition(&tailoring.Status.Conditions, ConditionTypeReady)
	}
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
