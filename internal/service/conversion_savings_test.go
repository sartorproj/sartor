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

package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func conversionRequests(cpu, memory string) autoscalingv1alpha1.ResourceRequirements {
	v := &autoscalingv1alpha1.ResourceValues{}
	if cpu != "" {
		v.CPU = ptr.To(resource.MustParse(cpu))
	}
	if memory != "" {
		v.Memory = ptr.To(resource.MustParse(memory))
	}
	return autoscalingv1alpha1.ResourceRequirements{Requests: v}
}

// convertibleTailoring has three containers, and a cpu target only for app.
func convertibleTailoring() *autoscalingv1alpha1.Tailoring {
	t := &autoscalingv1alpha1.Tailoring{}
	t.Status.LastAnalysis = &autoscalingv1alpha1.AnalysisResult{
		Replicas: ptr.To[int32](4),
		Containers: []autoscalingv1alpha1.ContainerRecommendation{
			{Name: "app", Current: conversionRequests("1", "1Gi"), Recommended: conversionRequests("900m", "512Mi")},
			{Name: "proxy", Current: conversionRequests("500m", "1Gi"), Recommended: conversionRequests("250m", "1Gi")},
			{Name: "init", Role: autoscalingv1alpha1.ContainerRoleInit, Current: conversionRequests("2", "4Gi"), Recommended: conversionRequests("1", "1Gi")},
		},
	}
	t.Status.Scaling = &autoscalingv1alpha1.ScalingSummary{Conversion: &autoscalingv1alpha1.TargetConversion{
		Targets: []autoscalingv1alpha1.ConversionTarget{
			{Resource: "cpu", Container: "app", State: autoscalingv1alpha1.TargetConvertible},
			{Resource: "memory", State: autoscalingv1alpha1.TargetNotConvertible, Reason: "NotLowered"},
		},
		Containers: []autoscalingv1alpha1.ConversionContainer{{Name: "app", Recommended: conversionRequests("700m", "")}},
	}}
	return t
}

func TestConversionSavingsOf(t *testing.T) {
	tl := convertibleTailoring()
	prices := SavingsPricing{CPUPricePerCoreHour: ptr.To(1.0), MemPricePerGiBHour: ptr.To(0.5)}
	normal := SavingsOf(tl, prices)
	assert.InDelta(t, 1.4, normal.CPU.NetCores, 1e-9)

	s := ConversionSavingsOf(tl, prices)
	require.NotNil(t, s)
	assert.Equal(t, *normal.Replicas, s.Replicas)
	assert.InDelta(t, 4*(0.3+0.25), *s.CPUCores, 1e-9, "the container without a target counts with its recommendation")
	assert.Nil(t, s.MemoryGiB, "no memory target is convertible")
	assert.InDelta(t, 2.2+0.5*2, s.Cost.NetPerHour, 1e-9)
	assert.InDelta(t, normal.Cost.NetPerHour+0.8, s.Cost.NetPerHour, 1e-9)
	assert.Equal(t, "900m", tl.Status.LastAnalysis.Containers[0].Recommended.Requests.CPU.String(), "the recommendation stays")

	totals := BuildSavings([]autoscalingv1alpha1.Tailoring{*Converted(tl)}, prices).Totals
	assert.InDelta(t, *s.CPUCores, totals.CPU.NetCores, 1e-9)
	assert.Equal(t, s.Cost, totals.Cost)

	assert.Nil(t, ConversionSavingsOf(tl, SavingsPricing{}).Cost)
	tl.Status.LastAnalysis.Replicas = nil
	assert.Nil(t, ConversionSavingsOf(tl, prices))
	tl = convertibleTailoring()
	tl.Status.Scaling.Conversion.Targets[0].State = autoscalingv1alpha1.TargetWaiting
	assert.Nil(t, ConversionSavingsOf(tl, prices))
	assert.Same(t, tl, Converted(tl))
}
