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

package analysis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// peakMemoryReader reads a percentile of the busiest pod's memory.
type peakMemoryReader interface {
	GetPeakPodMemory(ctx context.Context, namespace string, workload metricsapi.Workload, window time.Duration, percentile int32) (map[string]*resource.Quantity, error)
}

// nodeMemoryReader reads the largest allocatable node memory.
type nodeMemoryReader interface {
	GetLargestNodeMemory(ctx context.Context, cluster string) (*resource.Quantity, error)
}

// setPeakPodMemory sets the configured percentile of the busiest pod's
// memory on every container. It returns per container the notes about a fallback
// to P95, for a source that doesn't have it and where P95 is the higher one.
func setPeakPodMemory(
	ctx context.Context,
	reader peakMemoryReader,
	in *Input,
	metrics []metricsapi.ContainerMetrics,
	logger logr.Logger,
) (map[string][]string, error) {
	pct := in.Policy.MemoryRequestPercentile
	notes := map[string][]string{}
	var queried map[string]*resource.Quantity
	var queryErr error
	if pct != 95 && pct != 99 {
		queried, queryErr = reader.GetPeakPodMemory(ctx, in.Namespace, in.Workload, in.Window, pct)
		if queryErr != nil && pct > 95 && !errors.Is(queryErr, metricsapi.ErrNotSupported) {
			return nil, fmt.Errorf("the P%d memory of the busiest pod can't be read: %w", pct, queryErr)
		}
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
	return notes, nil
}

// addPartNotes says when the usage is not that of the window as a whole.
func addPartNotes(metrics []metricsapi.ContainerMetrics, notes map[string][]string) {
	for _, m := range metrics {
		if m.InParts {
			notes[m.ContainerName] = append(notes[m.ContainerName],
				"The metrics backend has too little memory for the whole analysis window, so it was read in parts. The part with the highest usage counts, so the recommendation can be higher than it needs to be.")
		}
	}
}

// policyOutcome is what applyRecommendationPolicy produced for the
// explanation and the status.
type policyOutcome struct {
	applied    *autoscalingv1alpha1.AppliedPolicy
	limitRange *autoscalingv1alpha1.LimitRangeConstraints
	results    map[string]*policy.Result
	// input is what the policy was applied to.
	input policy.Input
}

// newPolicyOutcome collects what the limit policy and the guards are applied with.
func newPolicyOutcome(
	ctx context.Context,
	nodes nodeMemoryReader,
	in *Input,
	metrics []metricsapi.ContainerMetrics,
	summary *autoscalingv1alpha1.ScalingSummary,
	safety *safetyState,
	notes map[string][]string,
	floors map[string]map[string]policy.LimitFloor,
	logger logr.Logger,
) (policyOutcome, error) {
	cfg, view, rails := in.Policy, in.View, in.SafetyRails
	lrc, lrWarnings := policy.Combine(view.LimitRanges)
	policyIn := policy.Input{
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
	for _, c := range view.Containers {
		specs[c.Name] = c
	}
	anyCap := false
	for _, m := range metrics {
		ci := policy.ContainerInput{PeakPodMemory: m.PeakPodMemory, Runs: m.Runs, VPABaseline: vpaBaseline[m.ContainerName], LimitFloors: floors[m.ContainerName]}
		ci.Warnings = append(ci.Warnings, cfg.Warnings...)
		ci.Warnings = append(ci.Warnings, lrWarnings...)
		ci.Warnings = append(ci.Warnings, notes[m.ContainerName]...)
		ci.Safety = safety.policyInput(m.ContainerName, view.Current[m.ContainerName], in.Window)
		if safety.undetected[m.ContainerName] {
			ci.Warnings = append(ci.Warnings, ThrottlingNotDetected)
		}
		if p, ok := safety.throttledBefore[m.ContainerName]; ok {
			ci.Warnings = append(ci.Warnings, fmt.Sprintf("The container was throttled in %d%% of its cpu periods in the analysis window. It has no cpu limit anymore, "+
				"but the throttling kept its measured cpu usage low, so the %s is a lower bound of what it needs.", p, policy.UsageName(m.Runs)))
		}
		if spec, ok := specs[m.ContainerName]; ok && cfg.RuntimeCap {
			d, set := runtimecap.Detect(spec), view.MemorySettings[m.ContainerName]
			ci.Caps = slices.Concat(d.Caps, set.Caps)
			ci.Warnings = slices.Concat(ci.Warnings, d.Warnings, set.Warnings)
			anyCap = anyCap || len(ci.Caps) > 0
		}
		policyIn.Containers[m.ContainerName] = ci
	}
	// Only a runtime cap can push the memory past what any node offers, so
	// the node size is only read then.
	if anyCap && nodes != nil {
		node, err := nodes.GetLargestNodeMemory(ctx, in.Workload.Cluster)
		if err != nil && !errors.Is(err, metricsapi.ErrNotSupported) {
			return policyOutcome{}, fmt.Errorf("the memory of the largest node can't be read: %w", err)
		}
		if err != nil {
			logger.Info("The metrics backend doesn't have the memory of the nodes, skipping the node size guard")
		}
		policyIn.NodeMemory = node
	}
	return policyOutcome{
		applied:    cfg.Applied(view.Containers != nil),
		limitRange: lrc,
		input:      policyIn,
	}, nil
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
	autoscalingv1alpha1.GuardRuntimeMemoryCap: 3, autoscalingv1alpha1.GuardScalingTarget: 4, autoscalingv1alpha1.GuardOOMHistory: 5,
	autoscalingv1alpha1.GuardCPUThrottling: 6, autoscalingv1alpha1.GuardLimitRange: 7, autoscalingv1alpha1.GuardNodeAllocatable: 8,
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
