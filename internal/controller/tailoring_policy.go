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
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

// ConditionTypeRuntimeMemoryCap reports whether a runtime heap or memory
// cap raised the recommended memory limit.
const ConditionTypeRuntimeMemoryCap = "RuntimeMemoryCap"

// recommendationPolicy resolves the effective policy of t.
func recommendationPolicy(atelier *autoscalingv1alpha1.Atelier, t *autoscalingv1alpha1.Tailoring) policy.Config {
	var global *autoscalingv1alpha1.RecommendationPolicy
	if atelier != nil {
		global = atelier.Spec.RecommendationPolicy
	}
	return policy.Resolve(global, t.Spec.RecommendationPolicy)
}

// readLimitRanges returns the Container constraints of the namespace's
// LimitRanges.
func (r *TailoringReconciler) readLimitRanges(ctx context.Context, ns string) ([]policy.LimitRangeItem, error) {
	list := &corev1.LimitRangeList{}
	if err := r.List(ctx, list, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	return policy.FromLimitRanges(list.Items), nil
}

// metricsLimitRanges converts the LimitRanges kube-state-metrics reports.
func metricsLimitRanges(in []metricsapi.LimitRangeInfo) []policy.LimitRangeItem {
	out := make([]policy.LimitRangeItem, 0, len(in))
	conv := func(v metricsapi.ResourceValues) autoscalingv1alpha1.ResourceValues {
		return autoscalingv1alpha1.ResourceValues{CPU: v.CPU, Memory: v.Memory}
	}
	for _, lr := range in {
		out = append(out, policy.LimitRangeItem{
			Name: lr.Name, Min: conv(lr.Min), Max: conv(lr.Max), Default: conv(lr.Default),
			MaxLimitRequestRatio: conv(lr.MaxLimitRequestRatio),
		})
	}
	return out
}

// setRuntimeCapCondition reports whether a runtime cap raised a memory
// limit; it is removed when no container has a runtime cap.
func (r *TailoringReconciler) setRuntimeCapCondition(t *autoscalingv1alpha1.Tailoring, results map[string]*policy.Result) {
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
		r.setCondition(t, ConditionTypeRuntimeMemoryCap, metav1.ConditionTrue, "LimitRaisedForRuntimeCap",
			strings.Join(clamped, "; ")+" Lower the runtime cap together with the memory limit to shrink it.")
	case len(fits) > 0:
		r.setCondition(t, ConditionTypeRuntimeMemoryCap, metav1.ConditionFalse, "LimitFitsRuntimeCap",
			"The recommended memory limit leaves room for the runtime cap of "+strings.Join(fits, ", "))
	default:
		meta.RemoveStatusCondition(&t.Status.Conditions, ConditionTypeRuntimeMemoryCap)
	}
}
