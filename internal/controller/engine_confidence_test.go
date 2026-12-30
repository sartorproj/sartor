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
	"testing"

	"github.com/stretchr/testify/assert"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

func TestLowConfidenceHold(t *testing.T) {
	atelier := &autoscalingv1alpha1.Atelier{}
	tl := wbTailoring("60m")
	tl.Status.LastAnalysis.Confidence = &autoscalingv1alpha1.AnalysisConfidence{Score: 40, Level: autoscalingv1alpha1.ConfidenceLow}
	assert.NotNil(t, lowConfidenceHold(tl, atelier))
	tl.Status.LastAnalysis.Confidence.Level = autoscalingv1alpha1.ConfidenceMedium
	assert.Nil(t, lowConfidenceHold(tl, atelier))
	tl.Status.LastAnalysis.Confidence = nil
	assert.Nil(t, lowConfidenceHold(tl, atelier), "analyzed before confidence was introduced")
}

func TestWithoutHeld(t *testing.T) {
	values := func() *writer.ResourceValues { return &writer.ResourceValues{CPU: q("1"), Memory: q("1Gi")} }
	got := withoutHeld(map[string]map[string]writer.VPABounds{"example": {
		"app": {MinAllowed: values(), MaxAllowed: values()}, "sidecar": {MinAllowed: values()},
	}}, map[string][]string{"app": {"cpu"}, "gone": {"cpu", "memory"}})
	memory := &writer.ResourceValues{Memory: q("1Gi")}
	assert.Equal(t, map[string]map[string]writer.VPABounds{"example": {
		"app": {MinAllowed: memory, MaxAllowed: memory}, "sidecar": {MinAllowed: values()},
	}}, got)
}
