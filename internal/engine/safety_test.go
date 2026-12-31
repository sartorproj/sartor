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
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/workload"
)

func TestSetProvisioning(t *testing.T) {
	yes, no := true, false
	for under, want := range map[*bool]metav1.ConditionStatus{nil: metav1.ConditionUnknown, &no: metav1.ConditionFalse, &yes: metav1.ConditionTrue} {
		tl := &autoscalingv1alpha1.Tailoring{}
		(&Engine{}).setProvisioning(tl, analysis.Provisioning{
			State: autoscalingv1alpha1.ProvisioningOver, Under: under, Reason: "Example", Message: "example",
		})
		assert.Equal(t, autoscalingv1alpha1.ProvisioningOver, tl.Status.Provisioning)
		c := meta.FindStatusCondition(tl.Status.Conditions, ConditionTypeUnderProvisioned)
		require.NotNil(t, c)
		assert.Equal(t, want, c.Status)
	}
}

func TestDecide_OpenPullRequestBelowRecommendation(t *testing.T) {
	qty := func(s string) *resource.Quantity { return new(resource.MustParse(s)) }
	atelier := &autoscalingv1alpha1.Atelier{
		Spec: autoscalingv1alpha1.AtelierSpec{
			PRSettings: &autoscalingv1alpha1.PRSettingsConfig{MinChangePercent: new(int32(20))},
		},
	}
	collected := &collected{
		atelier: atelier,
		target:  &workload.Target{},
		view: &analysis.WorkloadView{
			Current: map[string]autoscalingv1alpha1.ResourceRequirements{
				"app": {Requests: &autoscalingv1alpha1.ResourceValues{CPU: qty("500m"), Memory: qty("256Mi")}},
			},
		},
	}
	tailoringWithOpenPR := func(cpu, mem string) *autoscalingv1alpha1.Tailoring {
		return &autoscalingv1alpha1.Tailoring{
			Status: autoscalingv1alpha1.TailoringStatus{
				PRNumber: 42,
				PRState:  autoscalingv1alpha1.PRStateOpen,
				Changes: []autoscalingv1alpha1.ChangeRecord{{
					PRNumber: 42,
					State:    string(autoscalingv1alpha1.PRStateOpen),
					Written: []autoscalingv1alpha1.ContainerResourcesRecord{{
						Name: "app",
						ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{
							Requests: &autoscalingv1alpha1.ResourceValues{CPU: qty(cpu), Memory: qty(mem)},
						},
					}},
				}},
			},
		}
	}

	e := &Engine{}
	ctx := t.Context()

	// Reproduces 256Mi live, 128Mi in open PR, 234Mi recommended (within 20% of live).
	rec := &analyzed{Result: &analysis.Result{Recommendations: []strategy.Recommendation{{
		ContainerName: "app",
		Requests:      strategy.ResourceValues{CPU: qty("500m"), Memory: qty("234Mi")},
	}}}}
	d := e.decide(ctx, tailoringWithOpenPR("500m", "128Mi"), collected, rec, logr.Discard())
	assert.Equal(t, gitWritten, d.git, "open PR at 128Mi must be raised toward 234Mi")

	// Small difference (< 10%) must not flap.
	d = e.decide(ctx, tailoringWithOpenPR("500m", "220Mi"), collected, rec, logr.Discard())
	assert.Equal(t, gitCorrected, d.git)
	assert.Equal(t, "BelowThreshold", d.reason)

	// Same for CPU.
	recCPU := &analyzed{Result: &analysis.Result{Recommendations: []strategy.Recommendation{{
		ContainerName: "app",
		Requests:      strategy.ResourceValues{CPU: qty("450m"), Memory: qty("256Mi")},
	}}}}
	d = e.decide(ctx, tailoringWithOpenPR("250m", "256Mi"), collected, recCPU, logr.Discard())
	assert.Equal(t, gitWritten, d.git, "open PR at 250m CPU must be raised toward 450m")

	// Without an open PR, BelowThreshold stays unchanged.
	d = e.decide(ctx, &autoscalingv1alpha1.Tailoring{}, collected, rec, logr.Discard())
	assert.Equal(t, gitCorrected, d.git)
	assert.Equal(t, "BelowThreshold", d.reason)

	// Paused tailoring stays untouched even with a too-low open PR.
	paused := tailoringWithOpenPR("500m", "128Mi")
	paused.Spec.Paused = true
	d = e.decide(ctx, paused, collected, rec, logr.Discard())
	assert.Equal(t, gitUntouched, d.git)
	assert.Equal(t, "Paused", d.reason)
}
