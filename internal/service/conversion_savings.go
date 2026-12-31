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
	"slices"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
)

// ConversionSavings is what a workload would save with its convertible scaling
// targets converted. It replaces the savings of the recommendation.
type ConversionSavings struct {
	// Replicas is the count that the savings of the recommendation use too.
	Replicas int32
	// CPUCores and MemoryGiB are only set for a resource with a convertible target.
	CPUCores, MemoryGiB *float64
	// Cost is for both resources, as in SavingsAmounts.
	Cost *CostSavings
}

// Convertible tells whether a scaling target of the workload can be converted.
// An empty resource means any.
func Convertible(t *autoscalingv1alpha1.Tailoring, resource string) bool {
	s := t.Status.Scaling
	return s != nil && s.Conversion != nil &&
		slices.ContainsFunc(s.Conversion.Targets, func(t autoscalingv1alpha1.ConversionTarget) bool {
			return t.State == autoscalingv1alpha1.TargetConvertible && (resource == "" || t.Resource == resource)
		})
}

// Converted returns t with the requests recommended for a conversion, where there
// are any, in place of the recommended ones. It shares the rest with t.
func Converted(t *autoscalingv1alpha1.Tailoring) *autoscalingv1alpha1.Tailoring {
	if t.Status.LastAnalysis == nil || !Convertible(t, "") {
		return t
	}
	out, analysis := *t, *t.Status.LastAnalysis
	analysis.Containers = slices.Clone(analysis.Containers)
	for i := range analysis.Containers {
		c := &analysis.Containers[i]
		for _, converted := range t.Status.Scaling.Conversion.Containers {
			if converted.Name != c.Name || converted.Recommended.Requests == nil {
				continue
			}
			requests := autoscalingv1alpha1.ResourceValues{}
			if c.Recommended.Requests != nil {
				requests = *c.Recommended.Requests
			}
			if q := converted.Recommended.Requests.CPU; q != nil {
				requests.CPU = q
			}
			if q := converted.Recommended.Requests.Memory; q != nil {
				requests.Memory = q
			}
			c.Recommended.Requests = &requests
		}
	}
	out.Status.LastAnalysis = &analysis
	return &out
}

// ConversionSavingsOf returns nil when nothing is convertible or the workload
// isn't included in the savings.
func ConversionSavingsOf(t *autoscalingv1alpha1.Tailoring, prices SavingsPricing) *ConversionSavings {
	if !Convertible(t, "") {
		return nil
	}
	s := SavingsOf(Converted(t), prices)
	if !s.Included || s.Replicas == nil {
		return nil
	}
	out := &ConversionSavings{Replicas: *s.Replicas, Cost: s.Cost}
	if s.CPU != nil && Convertible(t, scaling.ResourceCPU) {
		out.CPUCores = &s.CPU.NetCores
	}
	if s.Memory != nil && Convertible(t, scaling.ResourceMemory) {
		out.MemoryGiB = &s.Memory.NetGiB
	}
	return out
}
