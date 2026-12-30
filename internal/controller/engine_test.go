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

	"github.com/go-logr/logr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/workload"
)

// The tests set up a TailoringReconciler and call single steps of its analysis.

func (r *TailoringReconciler) reconcileGitOps(ctx context.Context, t *autoscalingv1alpha1.Tailoring, a *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements, logger logr.Logger) {
	r.engine().reconcileGitOps(ctx, t, a, live, logger)
}

func (r *TailoringReconciler) PrepareWriteBack(ctx context.Context, t *autoscalingv1alpha1.Tailoring, a *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements, logger logr.Logger) (writeback.Request, writeback.Plan, error) {
	return r.engine().PrepareWriteBack(ctx, t, a, live, logger)
}

func (r *TailoringReconciler) RecordWriteBack(t *autoscalingv1alpha1.Tailoring, req writeback.Request, result *writeback.Result) {
	r.engine().RecordWriteBack(t, req, result)
}

func (r *TailoringReconciler) writeBackGuard(ctx context.Context, t *autoscalingv1alpha1.Tailoring, a *autoscalingv1alpha1.Atelier, logger logr.Logger) writeback.Guard {
	return r.engine().writeBackGuard(ctx, t, a, logger)
}

func (r *TailoringReconciler) targetDefinition(id autoscalingv1alpha1.TargetIdentity) (*targetkind.Definition, error) {
	return r.engine().targetDefinition(id)
}

func (r *TailoringReconciler) readWorkload(ctx context.Context, t *autoscalingv1alpha1.Tailoring, src metricsapi.Source, logger logr.Logger) (*workload.Target, *analysis.WorkloadView, error) {
	return r.engine().readWorkload(ctx, t, src, logger)
}

func (r *TailoringReconciler) setGitOpsStatus(ctx context.Context, t *autoscalingv1alpha1.Tailoring, a *autoscalingv1alpha1.Atelier, target *workload.Target, view *analysis.WorkloadView) {
	r.engine().setGitOpsStatus(ctx, t, a, target, view)
}

func (r *TailoringReconciler) resolveFitProfile(ctx context.Context, t *autoscalingv1alpha1.Tailoring, registry *strategy.StrategyRegistry, logger logr.Logger) resolvedFitProfile {
	return r.engine().resolveFitProfile(ctx, t, registry, logger)
}

func (r *TailoringReconciler) setFitProfileCondition(t *autoscalingv1alpha1.Tailoring, p resolvedFitProfile) {
	r.engine().setFitProfileCondition(t, p)
}

func (r *TailoringReconciler) matchingFitProfile(ctx context.Context, t *autoscalingv1alpha1.Tailoring, want pattern.Profile) (*autoscalingv1alpha1.FitProfileRef, error) {
	return r.engine().matchingFitProfile(ctx, t, want)
}

func (r *TailoringReconciler) setProvisioning(t *autoscalingv1alpha1.Tailoring, p analysis.Provisioning) {
	r.engine().setProvisioning(t, p)
}

func (r *TailoringReconciler) setConflictCondition(t *autoscalingv1alpha1.Tailoring) {
	r.engine().setConflictCondition(t)
}

func (r *TailoringReconciler) observe(ctx context.Context, src metricsapi.Source, c *autoscalingv1alpha1.ChangeRecord, in analysis.Input, logger logr.Logger) {
	r.engine().observe(ctx, src, c, in, logger)
}

func (r *TailoringReconciler) analysisInterval() time.Duration { return r.engine().analysisInterval() }

func (r *TailoringReconciler) startupSpread() time.Duration { return r.engine().startupSpread() }

func (r *TailoringReconciler) analysisDueIn(t *autoscalingv1alpha1.Tailoring) time.Duration {
	return r.engine().analysisDueIn(t)
}
