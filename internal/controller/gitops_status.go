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

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/owner"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/workload"
)

// setGitOpsStatus records which GitOps tools deploy the target. Only with
// spec.flux.enabled in the Atelier does it read anything for that.
func (r *TailoringReconciler) setGitOpsStatus(
	ctx context.Context,
	t *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
	target *workload.Target,
	view *analysis.WorkloadView,
) {
	t.Status.GitOps, t.Status.ArgoCDApp = nil, ""
	if view.Object == nil {
		return
	}
	options := owner.Options{
		WriteBack: t.Spec.WriteBack,
		// Only these kinds are patched, and never for a paused Tailoring.
		LivePatches: r.OOMPatching && target.Definition == nil && !t.Spec.Paused,
	}
	if atelier.Spec.Flux != nil && atelier.Spec.Flux.Enabled {
		var reader client.Reader = r.Client
		if r.APIReader != nil {
			reader = r.APIReader
		}
		options.Flux = targetkind.FromReader(reader)
	}
	gk := schema.GroupKind{Group: cmp.Or(target.ID.Group, "apps"), Kind: target.ID.Kind}
	t.Status.GitOps = owner.Check(ctx, gk, view.Object, options)
	for _, o := range t.Status.GitOps.Owners {
		if o.Tool == autoscalingv1alpha1.GitOpsToolArgoCD {
			t.Status.ArgoCDApp = o.Name
		}
	}
}

// PullRequestProvider returns the type of the Git provider that the pull
// request in a status is on; empty when it is not known.
func PullRequestProvider(s *autoscalingv1alpha1.TailoringStatus) string {
	if c := findChange(s.Changes, s.PRNumber, s.PRUrl); c != nil {
		return c.Provider
	}
	return ""
}
