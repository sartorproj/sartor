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
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// ConditionTypeRuntimeMemoryCap reports whether a runtime heap or memory
// cap raised the recommended memory limit.
const ConditionTypeRuntimeMemoryCap = "RuntimeMemoryCap"

// peakMemoryReader reads a percentile of the busiest pod's memory.
type peakMemoryReader interface {
	GetPeakPodMemory(ctx context.Context, namespace string, workload prometheus.Workload, window time.Duration, percentile int32) (map[string]*resource.Quantity, error)
}

// nodeMemoryReader reads the largest allocatable node memory.
type nodeMemoryReader interface {
	GetLargestNodeMemory(ctx context.Context, cluster string) (*resource.Quantity, error)
}

// recommendationPolicy resolves the effective policy of t.
func recommendationPolicy(atelier *autoscalingv1alpha1.Atelier, t *autoscalingv1alpha1.Tailoring) policy.Config {
	var global *autoscalingv1alpha1.RecommendationPolicy
	if atelier != nil {
		global = atelier.Spec.RecommendationPolicy
	}
	return policy.Resolve(global, t.Spec.RecommendationPolicy)
}

// setPeakPodMemory sets the configured percentile of the busiest pod's
// memory on every container, falling back to P95 when it cannot be read.
// It returns per container the notes about a fallback.
func setPeakPodMemory(
	ctx context.Context,
	reader peakMemoryReader,
	t *autoscalingv1alpha1.Tailoring,
	metrics []prometheus.ContainerMetrics,
	window time.Duration,
	pct int32,
	logger logr.Logger,
) map[string][]string {
	notes := map[string][]string{}
	var queried map[string]*resource.Quantity
	var queryErr error
	if pct != 95 && pct != 99 {
		queried, queryErr = reader.GetPeakPodMemory(ctx, t.TargetNamespace(), targetWorkload(t), window, pct)
		if queryErr != nil {
			logger.Error(queryErr, "Failed to get peak-pod memory, using P95", "percentile", pct)
		}
	}
	for i := range metrics {
		m := &metrics[i]
		var v *resource.Quantity
		switch pct {
		case 95:
			v = m.P95Memory
		case 99:
			v = m.P99Memory
		default:
			v = queried[m.ContainerName]
		}
		if v != nil {
			m.PeakPodMemory, m.MemoryRequestPercentile = v, pct
			continue
		}
		if m.P95Memory == nil {
			continue
		}
		m.PeakPodMemory, m.MemoryRequestPercentile = m.P95Memory, 95
		why := "no series was returned for the container"
		if queryErr != nil {
			why = "the query failed"
		}
		notes[m.ContainerName] = append(notes[m.ContainerName],
			fmt.Sprintf("The P%d memory of the busiest pod could not be read (%s); the memory request uses P95 instead.", pct, why))
	}
	return notes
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
func metricsLimitRanges(in []prometheus.LimitRangeInfo) []policy.LimitRangeItem {
	out := make([]policy.LimitRangeItem, 0, len(in))
	conv := func(v prometheus.ResourceValues) autoscalingv1alpha1.ResourceValues {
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

// policyOutcome is what applyRecommendationPolicy produced for the
// explanation and the status.
type policyOutcome struct {
	applied    *autoscalingv1alpha1.AppliedPolicy
	limitRange *autoscalingv1alpha1.LimitRangeConstraints
	results    map[string]*policy.Result
}

// applyRecommendationPolicy applies the limit policy and the guards to recs.
func applyRecommendationPolicy(
	ctx context.Context,
	cfg policy.Config,
	t *autoscalingv1alpha1.Tailoring,
	view *workloadView,
	metrics []prometheus.ContainerMetrics,
	recs []strategy.Recommendation,
	summary *autoscalingv1alpha1.ScalingSummary,
	rails recommender.SafetyRails,
	notes map[string][]string,
	nodes nodeMemoryReader,
	logger logr.Logger,
) policyOutcome {
	lrc, lrWarnings := policy.Combine(view.limitRanges)
	in := policy.Input{
		Config:     cfg,
		Containers: map[string]policy.ContainerInput{},
		LimitRange: lrc,
		Rails:      policy.Rails{MinCPU: rails.MinCPU, MaxCPU: rails.MaxCPU, MinMemory: rails.MinMemory, MaxMemory: rails.MaxMemory},
	}
	vpaBaseline := map[string]bool{}
	if summary != nil {
		for _, c := range summary.Containers {
			if c.Memory != nil && c.Memory.Sizing == autoscalingv1alpha1.ScalingSizingVPABaseline {
				vpaBaseline[c.Name] = true
			}
		}
	}
	specs := map[string]corev1.Container{}
	for _, c := range view.containers {
		specs[c.Name] = c
	}
	anyCap := false
	for _, m := range metrics {
		ci := policy.ContainerInput{PeakPodMemory: m.PeakPodMemory, VPABaseline: vpaBaseline[m.ContainerName]}
		ci.Warnings = append(ci.Warnings, cfg.Warnings...)
		ci.Warnings = append(ci.Warnings, lrWarnings...)
		ci.Warnings = append(ci.Warnings, notes[m.ContainerName]...)
		if spec, ok := specs[m.ContainerName]; ok && cfg.RuntimeCap {
			d := runtimecap.Detect(spec)
			ci.Caps = d.Caps
			ci.Warnings = append(ci.Warnings, d.Warnings...)
			anyCap = anyCap || len(d.Caps) > 0
		}
		in.Containers[m.ContainerName] = ci
	}
	// Only a runtime cap can push the memory past what any node offers, so
	// the node size is only read then.
	if anyCap && nodes != nil {
		node, err := nodes.GetLargestNodeMemory(ctx, t.Spec.Target.Cluster)
		if err != nil {
			logger.Error(err, "Failed to get node allocatable memory, skipping the node size guard")
		}
		in.NodeMemory = node
	}
	return policyOutcome{
		applied:    cfg.Applied(view.containers != nil),
		limitRange: lrc,
		results:    policy.Apply(recs, in),
	}
}

// addPolicyExplanation adds the policy, the LimitRange constraints and the
// guards and warnings of every container to the explanation.
func addPolicyExplanation(ex *autoscalingv1alpha1.RecommendationExplanation, out policyOutcome,
	summary *autoscalingv1alpha1.ScalingSummary, recs []strategy.Recommendation) {
	if ex == nil {
		return
	}
	ex.Policy, ex.LimitRange = out.applied, out.limitRange
	scalingOf := map[string]autoscalingv1alpha1.ContainerScaling{}
	if summary != nil {
		for _, c := range summary.Containers {
			scalingOf[c.Name] = c
		}
	}
	recOf := map[string]*strategy.Recommendation{}
	for i := range recs {
		recOf[recs[i].ContainerName] = &recs[i]
	}
	for i := range ex.Containers {
		c := &ex.Containers[i]
		if r := out.results[c.Name]; r != nil {
			c.Guards = append(c.Guards, r.Guards...)
			c.Warnings = append(c.Warnings, r.Warnings...)
			c.RuntimeMemoryCaps = r.Caps
		}
		sc, rec := scalingOf[c.Name], recOf[c.Name]
		for _, x := range []struct {
			res string
			rs  *autoscalingv1alpha1.ResourceScaling
			v   strategy.Value
		}{{scaling.ResourceCPU, sc.CPU, strategy.CPURequest}, {scaling.ResourceMemory, sc.Memory, strategy.MemoryRequest}} {
			if x.rs == nil || x.rs.Impact == nil || rec == nil {
				continue
			}
			c.Guards = append(c.Guards, autoscalingv1alpha1.AppliedGuard{
				Guard: autoscalingv1alpha1.GuardAutoscaler, Resource: x.res,
				Clamped: hasStep(rec.Explanation.Steps(x.v), scaling.StepUtilizationGuard),
				Message: x.rs.Impact.Message,
			})
			if est, im := x.rs.Impact.EstimatedReplicas, x.rs.Impact; est != nil && *est > im.TypicalReplicas && im.TypicalReplicas > 0 {
				c.Warnings = append(c.Warnings, fmt.Sprintf("%s is estimated to scale out from %d to %d replicas with the recommended %s request.",
					im.Autoscaler, im.TypicalReplicas, *est, x.res))
			}
		}
		sort.SliceStable(c.Guards, func(a, b int) bool { return guardOrder(c.Guards[a]) < guardOrder(c.Guards[b]) })
		c.Warnings = dedupeStrings(c.Warnings)
	}
}

var guardRank = map[autoscalingv1alpha1.GuardKind]int{
	autoscalingv1alpha1.GuardAutoscaler: 0, autoscalingv1alpha1.GuardPeakPodMemory: 1, autoscalingv1alpha1.GuardObservedPeak: 2,
	autoscalingv1alpha1.GuardRuntimeMemoryCap: 3, autoscalingv1alpha1.GuardLimitRange: 4, autoscalingv1alpha1.GuardNodeAllocatable: 5,
}

func guardOrder(g autoscalingv1alpha1.AppliedGuard) int {
	r := guardRank[g.Guard] * 2
	if g.Resource == scaling.ResourceMemory {
		r++
	}
	return r
}

func hasStep(steps []autoscalingv1alpha1.CalculationStep, key string) bool {
	for _, s := range steps {
		if s.Key == key {
			return true
		}
	}
	return false
}

func dedupeStrings(s []string) []string {
	seen := map[string]bool{}
	out := s[:0]
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// setRuntimeCapCondition reports whether a runtime cap raised a memory
// limit; it is removed when no container has a runtime cap.
func (r *TailoringReconciler) setRuntimeCapCondition(t *autoscalingv1alpha1.Tailoring, out policyOutcome) {
	var clamped, fits []string
	names := make([]string, 0, len(out.results))
	for n := range out.results {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		for _, g := range out.results[n].Guards {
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
