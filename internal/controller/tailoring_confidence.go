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
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

const (
	// ConditionTypeLowConfidence reports that the measured usage may not
	// represent the workload, so nothing is lowered automatically.
	ConditionTypeLowConfidence = "LowConfidence"

	reasonLowConfidence        = "LowConfidence"
	reasonSufficientConfidence = "SufficientConfidence"
)

// setConfidence records whether the confidence is too low to lower anything.
func (r *TailoringReconciler) setConfidence(t *autoscalingv1alpha1.Tailoring, c *autoscalingv1alpha1.AnalysisConfidence) {
	if c == nil {
		return
	}
	status, reason, text := metav1.ConditionFalse, reasonSufficientConfidence, confidenceText(c)
	if c.Level == autoscalingv1alpha1.ConfidenceLow {
		status, reason = metav1.ConditionTrue, reasonLowConfidence
		text = append(text, fmt.Sprintf("Requests and limits are not lowered automatically until the score is at least %d.", analysis.MediumConfidence))
	}
	text[0] = "Confidence is " + text[0] + "."
	r.setCondition(t, ConditionTypeLowConfidence, status, reason, strings.Join(text, " "))
}

// confidenceText returns the level with the score, followed by the reasons.
func confidenceText(c *autoscalingv1alpha1.AnalysisConfidence) []string {
	if c == nil {
		return nil
	}
	out := []string{fmt.Sprintf("%s (%d of 100)", c.Level, c.Score)}
	for _, reason := range c.Reasons {
		out = append(out, reason.Message)
	}
	return out
}

// lowConfidenceHold keeps the write-back from lowering values when the
// confidence is low; nil when it isn't.
func lowConfidenceHold(t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier) *writeback.Hold {
	c := t.Status.LastAnalysis.Confidence
	if c == nil || c.Level != autoscalingv1alpha1.ConfidenceLow {
		return nil
	}
	hold := &writeback.Hold{
		Why:              fmt.Sprintf("the confidence in the recommendation is low (%d of 100)", c.Score),
		MinChangePercent: getMinChangePercent(atelier),
	}
	if t.Status.PRState == autoscalingv1alpha1.PRStateOpen {
		hold.Open = findChange(t.Status.Changes, t.Status.PRNumber, t.Status.PRUrl)
	}
	return hold
}

// withoutHeld drops the VPA bounds that belong to requests that stay as they
// are: they are derived from the recommended ones.
func withoutHeld(bounds map[string]map[string]writer.VPABounds, held map[string][]string) map[string]map[string]writer.VPABounds {
	for _, containers := range bounds {
		for name, resources := range held {
			b, ok := containers[name]
			if !ok {
				continue
			}
			for _, v := range []*writer.ResourceValues{b.MinAllowed, b.MaxAllowed} {
				if v != nil && slices.Contains(resources, policy.ResourceCPU) {
					v.CPU = nil
				}
				if v != nil && slices.Contains(resources, policy.ResourceMemory) {
					v.Memory = nil
				}
			}
		}
	}
	return bounds
}
