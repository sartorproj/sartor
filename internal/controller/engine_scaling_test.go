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
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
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
