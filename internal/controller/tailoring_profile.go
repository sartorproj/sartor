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
	"encoding/json"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
)

// ReasonRecommendedProfileApplied is set on the FitProfileResolved condition
// when the analysis used the recommended settings instead of the FitProfile.
const ReasonRecommendedProfileApplied = "RecommendedProfileApplied"

// profileOptions returns what the analysis does with the recommended strategy
// settings. Auto mode needs a usable FitProfile: without it neither the
// fallback nor the safety rails are what the user asked for.
func profileOptions(t *autoscalingv1alpha1.Tailoring, profile resolvedFitProfile) *analysis.ProfileOptions {
	out := &analysis.ProfileOptions{
		Auto:          t.Spec.FitProfileMode == autoscalingv1alpha1.FitProfileModeAuto && profile.fallback == "",
		MinConfidence: autoscalingv1alpha1.DefaultFitProfileMinConfidence,
		Previous:      t.Status.ProfileRecommendation,
	}
	if v := t.Spec.FitProfileMinConfidence; v != nil {
		out.MinConfidence = *v
	}
	return out
}

// setProfileRecommendation records rec with an existing FitProfile that has
// about its settings, and names the settings in the FitProfileResolved
// condition when they were applied.
func (r *TailoringReconciler) setProfileRecommendation(ctx context.Context, t *autoscalingv1alpha1.Tailoring,
	rec *autoscalingv1alpha1.ProfileRecommendation, active resolvedFitProfile, logger logr.Logger) {
	if rec == nil {
		t.Status.ProfileRecommendation = nil
		return
	}
	if rec.MatchesActive && !rec.Applied && active.fallback == "" {
		ref := t.Spec.FitProfileRef
		rec.FitProfileRef = &ref
	} else if p := pattern.Pattern(rec.Pattern); p != pattern.Unknown {
		ref, err := r.matchingFitProfile(ctx, t, p.Profile())
		if err != nil {
			logger.Error(err, "Failed to look for a FitProfile with the recommended settings")
		}
		rec.FitProfileRef = ref
	}
	if rec.Applied {
		r.setCondition(t, ConditionTypeFitProfileResolved, metav1.ConditionTrue, ReasonRecommendedProfileApplied,
			fmt.Sprintf("Using %s instead of FitProfile %s", appliedProfileText(rec), active.ref))
	}
	t.Status.ProfileRecommendation = rec
}

// matchingFitProfile returns the FitProfile that sizes workloads about like
// want, from the namespace of the Tailoring or the one its FitProfile is in;
// nil without one. Of several, the highest priority wins, then the name.
func (r *TailoringReconciler) matchingFitProfile(ctx context.Context, t *autoscalingv1alpha1.Tailoring, want pattern.Profile) (*autoscalingv1alpha1.FitProfileRef, error) {
	namespaces := []string{t.Namespace}
	if ns := t.Spec.FitProfileRef.Namespace; ns != "" && ns != t.Namespace {
		namespaces = append(namespaces, ns)
	}
	registry := recommender.NewCalculator().GetRegistry()
	for _, ns := range namespaces {
		list := &autoscalingv1alpha1.FitProfileList{}
		if err := r.List(ctx, list, client.InNamespace(ns)); err != nil {
			return nil, fmt.Errorf("failed to list FitProfiles in %s: %w", ns, err)
		}
		slices.SortFunc(list.Items, func(a, b autoscalingv1alpha1.FitProfile) int {
			return cmp.Or(cmp.Compare(b.Spec.Priority, a.Spec.Priority), cmp.Compare(a.Name, b.Name))
		})
		for i := range list.Items {
			fp := &list.Items[i]
			// Other safety rails would change more than the sizing.
			if fp.Spec.SafetyRailsOverride != nil {
				continue
			}
			parameters := map[string]interface{}{}
			if p := fp.Spec.Parameters; p != nil && p.Raw != nil && json.Unmarshal(p.Raw, &parameters) != nil {
				continue
			}
			s, ok := registry.Get(fp.Spec.Strategy)
			if !ok || s.ValidateFitProfileParameters(parameters) != nil || !want.Matches(fp.Spec.Strategy, parameters) {
				continue
			}
			ref := &autoscalingv1alpha1.FitProfileRef{Name: fp.Name}
			if ns != t.Namespace {
				ref.Namespace = ns
			}
			return ref, nil
		}
	}
	return nil, nil
}

// appliedProfileText describes the settings auto mode used.
func appliedProfileText(rec *autoscalingv1alpha1.ProfileRecommendation) string {
	return fmt.Sprintf("the %s strategy recommended for its usage pattern %s (confidence %d%%)", rec.Strategy, rec.Pattern, rec.Confidence)
}
