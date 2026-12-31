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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

func TestSetConflictCondition(t *testing.T) {
	r := &Engine{}
	tl := &autoscalingv1alpha1.Tailoring{}

	tl.Status.Scaling = &autoscalingv1alpha1.ScalingSummary{
		Autoscalers: []string{"HorizontalPodAutoscaler/web", "VerticalPodAutoscaler/web"},
		Conflicts:   []autoscalingv1alpha1.ScalingConflict{{Resource: "cpu", Message: "both act on cpu"}, {Message: "two VPAs"}},
	}
	r.setConflictCondition(tl)
	c := condition(tl, ConditionTypeAutoscalerConflict)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, "AutoscalersConflict", c.Reason)
	assert.Equal(t, "both act on cpu; two VPAs", c.Message)

	tl.Status.Scaling.Conflicts = nil
	r.setConflictCondition(tl)
	c = condition(tl, ConditionTypeAutoscalerConflict)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, "NoConflict", c.Reason)

	tl.Status.Scaling = &autoscalingv1alpha1.ScalingSummary{}
	r.setConflictCondition(tl)
	assert.Nil(t, condition(tl, ConditionTypeAutoscalerConflict), "removed without autoscalers")
}

func TestSetScalingPointCondition_FixedReplicas(t *testing.T) {
	recs := []strategy.Recommendation{{ContainerName: "app", Requests: strategy.ResourceValues{CPU: ptr.To(resource.MustParse("100m"))}}}
	current := map[string]autoscalingv1alpha1.ResourceRequirements{"app": {Requests: &autoscalingv1alpha1.ResourceValues{CPU: ptr.To(resource.MustParse("200m"))}}}
	hpa := func(name string, minimum *int32, maximum int32) autoscalingv1alpha1.DetectedAutoscaler {
		return autoscalingv1alpha1.DetectedAutoscaler{
			Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: name, UtilizationResources: []string{"cpu"}, MinReplicas: minimum, MaxReplicas: &maximum,
		}
	}
	for name, tt := range map[string]struct {
		hpas []autoscalingv1alpha1.DetectedAutoscaler
		want metav1.ConditionStatus
		text string
	}{
		"same minimum and maximum": {[]autoscalingv1alpha1.DetectedAutoscaler{hpa("web", ptr.To(int32(3)), 3)}, metav1.ConditionFalse, "have no effect"},
		"at most one pod":          {[]autoscalingv1alpha1.DetectedAutoscaler{hpa("web", nil, 1)}, metav1.ConditionFalse, "have no effect"},
		"can scale":                {[]autoscalingv1alpha1.DetectedAutoscaler{hpa("web", ptr.To(int32(3)), 4)}, metav1.ConditionTrue, "HPA web (cpu)"},
		"one of two can scale": {
			[]autoscalingv1alpha1.DetectedAutoscaler{hpa("still", ptr.To(int32(3)), 3), hpa("web", nil, 4)}, metav1.ConditionTrue, "HPA web (cpu):",
		},
	} {
		t.Run(name, func(t *testing.T) {
			tl := &autoscalingv1alpha1.Tailoring{}
			tl.Status.Autoscalers = tt.hpas
			(&Engine{}).setScalingPointCondition(tl, recs, current, nil)
			c := condition(tl, ConditionTypeScalingPointShifted)
			require.NotNil(t, c)
			assert.Equal(t, tt.want, c.Status)
			assert.Contains(t, c.Message, tt.text)
		})
	}
}

func TestVPAWriteBackBounds(t *testing.T) {
	tl := &autoscalingv1alpha1.Tailoring{}
	assert.Nil(t, vpaWriteBackBounds(tl))
	assert.Nil(t, alignedResources(tl))

	cpu := resource.MustParse("1")
	tl.Status.Scaling = &autoscalingv1alpha1.ScalingSummary{
		AlignedResources: []string{"memory"},
		VPA: []autoscalingv1alpha1.VPARecommendation{
			{Name: "off", WriteBack: false, Containers: []autoscalingv1alpha1.VPAContainerBounds{{Name: "app", MaxAllowed: &autoscalingv1alpha1.ResourceValues{CPU: &cpu}}}},
			{Name: "empty", WriteBack: true},
			{Name: "web", WriteBack: true, Containers: []autoscalingv1alpha1.VPAContainerBounds{{Name: "app", MaxAllowed: &autoscalingv1alpha1.ResourceValues{CPU: &cpu}}}},
		},
	}
	got := vpaWriteBackBounds(tl)
	require.Len(t, got, 1)
	assert.Nil(t, got["web"]["app"].MinAllowed)
	assert.Equal(t, "1", got["web"]["app"].MaxAllowed.CPU.String())
	assert.Equal(t, []string{"memory"}, alignedResources(tl))
}
