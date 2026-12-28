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
	"fmt"
	"maps"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
)

const (
	// ConditionTypeUnderProvisioned reports that the workload has too little
	// cpu or memory: OOM kills, cpu throttling, or requests below its needs.
	ConditionTypeUnderProvisioned = "UnderProvisioned"

	// ReasonWriteBackSkipped is the reason of the Ready condition when no
	// container was written, because the values would have taken resources
	// from a container that ran short of them.
	ReasonWriteBackSkipped = "WriteBackSkipped"
)

// setProvisioning records whether the workload has too much or too little.
func (r *TailoringReconciler) setProvisioning(t *autoscalingv1alpha1.Tailoring, p analysis.Provisioning) {
	t.Status.Provisioning = p.State
	status := metav1.ConditionUnknown
	if p.Under != nil {
		status = metav1.ConditionFalse
		if *p.Under {
			status = metav1.ConditionTrue
		}
	}
	r.setCondition(t, ConditionTypeUnderProvisioned, status, p.Reason, p.Message)
}

// noShrink returns the containers of the last analysis whose cpu or memory
// write-back must not lower.
func noShrink(ex *autoscalingv1alpha1.RecommendationExplanation) map[string]writeback.NoShrink {
	out := map[string]writeback.NoShrink{}
	for _, c := range ex.Containers {
		for _, g := range c.Guards {
			n := out[c.Name]
			switch g.Guard {
			case autoscalingv1alpha1.GuardOOMHistory:
				n.Memory = "the container was OOM-killed"
			case autoscalingv1alpha1.GuardCPUThrottling:
				n.CPU = "the container was throttled"
			default:
				continue
			}
			out[c.Name] = n
		}
	}
	return out
}

// skippedText describes the containers write-back left alone; empty when none.
func skippedText(plan writeback.Plan) string {
	parts := make([]string, 0, len(plan.Skipped))
	for _, name := range slices.Sorted(maps.Keys(plan.Skipped)) {
		parts = append(parts, fmt.Sprintf("container %s was not written: %s", name, plan.Skipped[name]))
	}
	return strings.Join(parts, "; ")
}

// skippedMessage is the Ready message of a write-back that left containers
// alone. An open pull request keeps what earlier analyses wrote to it.
func skippedMessage(t *autoscalingv1alpha1.Tailoring, plan writeback.Plan) string {
	msg := "Recommendations calculated, but " + skippedText(plan)
	if t.Status.PRState == autoscalingv1alpha1.PRStateOpen {
		msg += fmt.Sprintf(". Pull request #%d may still hold older values for it: check them before merging", t.Status.PRNumber)
	}
	return msg
}
