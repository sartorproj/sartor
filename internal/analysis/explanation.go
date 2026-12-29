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
	"slices"
	"sort"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// buildExplanation assembles the calculation steps the strategy, the OOM
// floor and the autoscaler adjustment recorded on recs while they ran.
// Containers of the workload without usage samples are listed with a reason.
func buildExplanation(
	strategyName string,
	recs []strategy.Recommendation,
	current map[string]autoscalingv1alpha1.ResourceRequirements,
	excluded []string,
	summary *autoscalingv1alpha1.ScalingSummary,
	fit *autoscalingv1alpha1.AutoscalingFit,
) *autoscalingv1alpha1.RecommendationExplanation {
	out := &autoscalingv1alpha1.RecommendationExplanation{Strategy: strategyName, AutoscalingFit: fit}
	scalingOf := map[string]autoscalingv1alpha1.ContainerScaling{}
	if summary != nil {
		for _, c := range summary.Containers {
			scalingOf[c.Name] = c
		}
	}
	seen := map[string]bool{}
	for i := range recs {
		rec := &recs[i]
		seen[rec.ContainerName] = true
		sc := scalingOf[rec.ContainerName]
		out.Containers = append(out.Containers, autoscalingv1alpha1.ContainerExplanation{
			Name:   rec.ContainerName,
			CPU:    resourceExplanation(rec, strategy.CPURequest, strategy.CPULimit, sc.CPU),
			Memory: resourceExplanation(rec, strategy.MemoryRequest, strategy.MemoryLimit, sc.Memory),
		})
	}
	for name := range current {
		if !seen[name] {
			out.Containers = append(out.Containers, unmeasured(name, excluded))
		}
	}
	sort.Slice(out.Containers, func(i, j int) bool { return out.Containers[i].Name < out.Containers[j].Name })
	return out
}

// unmeasured explains why a container has no recommendation.
func unmeasured(name string, excluded []string) autoscalingv1alpha1.ContainerExplanation {
	reason := "No usage samples were found for this container in the analysis window, so nothing is recommended."
	if slices.Contains(excluded, name) {
		reason = "The container is excluded by spec.excludeContainers, so nothing is recommended."
	}
	missing := autoscalingv1alpha1.ValueDerivation{Reason: reason}
	return autoscalingv1alpha1.ContainerExplanation{
		Name:   name,
		CPU:    autoscalingv1alpha1.ResourceExplanation{Request: missing, Limit: missing},
		Memory: autoscalingv1alpha1.ResourceExplanation{Request: missing, Limit: missing},
	}
}

func resourceExplanation(rec *strategy.Recommendation, req, lim strategy.Value, rs *autoscalingv1alpha1.ResourceScaling) autoscalingv1alpha1.ResourceExplanation {
	out := autoscalingv1alpha1.ResourceExplanation{Request: derivation(rec, req), Limit: derivation(rec, lim)}
	if rs != nil {
		out.Reason = rs.Reason
	}
	return out
}

func derivation(rec *strategy.Recommendation, v strategy.Value) autoscalingv1alpha1.ValueDerivation {
	q := v.Get(rec)
	if q == nil {
		if reason := rec.Explanation.Omitted(v); reason != "" {
			return autoscalingv1alpha1.ValueDerivation{Reason: reason}
		}
		return autoscalingv1alpha1.ValueDerivation{
			Reason: "No " + v.Resource() + " usage was measured for this container in the analysis window, so no " + v.String() + " is recommended.",
		}
	}
	value := q.DeepCopy()
	return autoscalingv1alpha1.ValueDerivation{Value: &value, Steps: rec.Explanation.Steps(v)}
}
