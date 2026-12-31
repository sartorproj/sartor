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
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

// ConditionTypeRuntimeMemoryCap reports whether a runtime heap or memory
// cap raised the recommended memory limit.
const ConditionTypeRuntimeMemoryCap = "RuntimeMemoryCap"

// recommendationPolicy resolves the effective policy of t.
func (e *Engine) recommendationPolicy(atelier *autoscalingv1alpha1.Atelier, t *autoscalingv1alpha1.Tailoring) policy.Config {
	var global *autoscalingv1alpha1.RecommendationPolicy
	if atelier != nil {
		global = atelier.Spec.RecommendationPolicy
	}
	c := policy.Resolve(global, t.Spec.RecommendationPolicy)
	if e.decided != nil && e.decided.PolicySource != "" {
		c.Source = strings.Replace(c.Source, "Atelier", e.decided.PolicySource, 1)
	}
	return c
}

// setRuntimeCapCondition reports whether a runtime cap raised a memory
// limit; it is removed when no container has a runtime cap.
func (e *Engine) setRuntimeCapCondition(t *autoscalingv1alpha1.Tailoring, results map[string]*policy.Result) {
	var clamped, fits []string
	names := make([]string, 0, len(results))
	for n := range results {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		for _, g := range results[n].Guards {
			if g.Guard != autoscalingv1alpha1.GuardRuntimeMemoryCap {
				continue
			}
			if g.Clamped {
				clamped = append(clamped, n+": "+g.Message)
			} else {
				fits = append(fits, n)
			}
		}
	}
	switch {
	case len(clamped) > 0:
		e.setCondition(t, ConditionTypeRuntimeMemoryCap, metav1.ConditionTrue, "LimitRaisedForRuntimeCap",
			strings.Join(clamped, "; ")+" Lower the runtime cap together with the memory limit to shrink it.")
	case len(fits) > 0:
		e.setCondition(t, ConditionTypeRuntimeMemoryCap, metav1.ConditionFalse, "LimitFitsRuntimeCap",
			"The recommended memory limit leaves room for the runtime cap of "+strings.Join(fits, ", "))
	default:
		meta.RemoveStatusCondition(&t.Status.Conditions, ConditionTypeRuntimeMemoryCap)
	}
}
