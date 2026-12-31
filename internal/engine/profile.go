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

package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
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
func (e *Engine) setProfileRecommendation(ctx context.Context, t *autoscalingv1alpha1.Tailoring,
	rec *autoscalingv1alpha1.ProfileRecommendation, active resolvedFitProfile, logger logr.Logger) {
	if rec == nil {
		t.Status.ProfileRecommendation = nil
		return
	}
	switch p := pattern.Pattern(rec.Pattern); {
	case e.sizing() != nil: // There is no FitProfile to name.
	case rec.MatchesActive && !rec.Applied && active.fallback == "":
		ref := t.Spec.FitProfileRef
		rec.FitProfileRef = &ref
	case p != pattern.Unknown:
		ref, err := e.matchingFitProfile(ctx, t, p.Profile())
		if err != nil {
			logger.Error(err, "Failed to look for a FitProfile with the recommended settings")
		}
		rec.FitProfileRef = ref
	}
	if rec.Applied {
		e.setCondition(t, ConditionTypeFitProfileResolved, metav1.ConditionTrue, ReasonRecommendedProfileApplied,
			fmt.Sprintf("Using %s instead of %s", appliedProfileText(rec), &active))
	}
	t.Status.ProfileRecommendation = rec
}

// matchingFitProfile returns the FitProfile that sizes workloads about like
// want, from the namespace of the Tailoring or the one its FitProfile is in;
// nil without one. Of several, the highest priority wins, then the name.
func (e *Engine) matchingFitProfile(ctx context.Context, t *autoscalingv1alpha1.Tailoring, want pattern.Profile) (*autoscalingv1alpha1.FitProfileRef, error) {
	namespaces := []string{t.Namespace}
	if ns := t.Spec.FitProfileRef.Namespace; ns != "" && ns != t.Namespace {
		namespaces = append(namespaces, ns)
	}
	registry := recommender.NewCalculator().GetRegistry()
	for _, ns := range namespaces {
		profiles, err := e.Store.FitProfiles(ctx, ns)
		if err != nil {
			return nil, fmt.Errorf("failed to list FitProfiles in %s: %w", ns, err)
		}
		slices.SortFunc(profiles, func(a, b autoscalingv1alpha1.FitProfile) int {
			return cmp.Or(cmp.Compare(b.Spec.Priority, a.Spec.Priority), cmp.Compare(a.Name, b.Name))
		})
		for i := range profiles {
			fp := &profiles[i]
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

// resolvedFitProfile is the strategy configuration an analysis uses.
type resolvedFitProfile struct {
	// ref is the FitProfile as namespace/name, or "" without one.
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
	ctx context.Context, tailoring *autoscalingv1alpha1.Tailoring, registry *strategy.StrategyRegistry, logger logr.Logger,
) resolvedFitProfile {
	profile := e.readFitProfile(ctx, tailoring, registry, logger)
	e.limitChange(&profile)
	return profile
}

func (e *Engine) readFitProfile(
	ctx context.Context,
	tailoring *autoscalingv1alpha1.Tailoring,
	registry *strategy.StrategyRegistry,
	logger logr.Logger,
) resolvedFitProfile {
	if s := e.sizing(); s != nil {
		res := resolvedFitProfile{strategy: s.Strategy, params: maps.Clone(s.Parameters)}
		if res.params == nil {
			res.params = map[string]interface{}{}
		}
		res.enableFromParams()
		return res
	}
	key := types.NamespacedName{Name: tailoring.Spec.FitProfileRef.Name, Namespace: tailoring.Spec.FitProfileRef.Namespace}
	if key.Namespace == "" {
		key.Namespace = tailoring.Namespace
	}
	res := resolvedFitProfile{
		ref:      key.String(),
		strategy: strategy.StrategyNamePercentile,
		params:   map[string]interface{}{},
	}

	fitProfile, err := e.Store.FitProfile(ctx, key)
	if err != nil {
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

	res.enableFromParams()
	return res
}

// enableFromParams extracts the enable flags from the parameters (for DSP strategy).
func (p *resolvedFitProfile) enableFromParams() {
	if enablePeak, ok := p.params["enablePeakDetection"].(bool); ok {
		p.enablePeakDetection = enablePeak
	}
	if enableNorm, ok := p.params["enableNormalization"].(bool); ok {
		p.enableNormalization = enableNorm
	}
}

// String names what the settings are from.
func (p *resolvedFitProfile) String() string {
	if p.ref == "" {
		return "the strategy " + p.strategy
	}
	return "FitProfile " + p.ref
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
	if profile.ref == "" {
		e.setCondition(tailoring, ConditionTypeFitProfileResolved, metav1.ConditionTrue, "StrategyDecided",
			fmt.Sprintf("Using the %s strategy. Without a Tailoring there is no FitProfile", profile.strategy))
		return
	}
	e.setCondition(tailoring, ConditionTypeFitProfileResolved, metav1.ConditionTrue, "FitProfileResolved",
		fmt.Sprintf("Using FitProfile %s with the %s strategy", profile.ref, profile.strategy))
}
