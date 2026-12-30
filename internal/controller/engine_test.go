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

	"github.com/go-logr/logr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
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

func (r *TailoringReconciler) writeBackGuard(ctx context.Context, t *autoscalingv1alpha1.Tailoring, a *autoscalingv1alpha1.Atelier, logger logr.Logger) writeback.Guard {
	return r.engine().writeBackGuard(ctx, t, a, logger)
}
