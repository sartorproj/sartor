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
	"fmt"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/workload"
)

// Engine analyzes Tailorings and writes the results back to Git. It does not
// know what triggers an analysis.
type Engine struct {
	client.Client

	// AnalysisInterval is the minimum time between analyses of a Tailoring
	// whose spec has not changed. Defaults to DefaultAnalysisInterval.
	AnalysisInterval time.Duration

	// ControllerNamespace is the only namespace credential Secrets are read from.
	ControllerNamespace string

	// EnableGitWriteBack allows analyses to push changes and open PRs. When
	// false they never touch git.
	EnableGitWriteBack bool

	// NewGitProvider creates the Git provider; defaults to DefaultGitProviderFactory.
	NewGitProvider GitProviderFactory

	// WorkloadSource selects where workload state is read from. Defaults to
	// WorkloadSourceKubernetes.
	WorkloadSource WorkloadSource

	// TargetKinds are the kinds a Tailoring can target besides Deployment,
	// StatefulSet and DaemonSet. Nil means none. They are not used with
	// WorkloadSourceMetrics.
	TargetKinds *targetkind.Registry

	// OOMPatching is true when Sartor also raises memory limits in the cluster.
	OOMPatching bool

	// APIReader reads without the cache; defaults to the client.
	APIReader client.Reader

	// Now returns the current time; defaults to time.Now.
	Now func() time.Time
	// Jitter returns the spread offset of a Tailoring in [0, 1); defaults to
	// one that is derived from its UID.
	Jitter func(*autoscalingv1alpha1.Tailoring) float64
	// StartedAt is when the process started; analyses that fell due before it
	// are spread after it.
	StartedAt time.Time
}

// analysisInterval returns the configured analysis interval or the default.
func (e *Engine) analysisInterval() time.Duration {
	if e.AnalysisInterval > 0 {
		return e.AnalysisInterval
	}
	return DefaultAnalysisInterval
}

func (e *Engine) clock() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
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
