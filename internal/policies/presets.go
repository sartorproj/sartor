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

package policies

import (
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// Preset is what a policy can start from.
type Preset struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Settings    Settings   `json:"settings"`
	Guardrails  Guardrails `json:"guardrails"`
}

// Presets returns those that come with Sartor.
func Presets() []Preset {
	limits := func(memory autoscalingv1alpha1.MemoryLimitPolicy) Limits { return Limits{Memory: &memory} }
	return []Preset{{
		Name:        "conservative",
		Description: "For workloads that must not run short: looks at two weeks, leaves room above the memory request, and changes little at a time.",
		Settings: Settings{
			AnalysisWindow: new("14d"), MinChangePercent: new(int32(20)), CooldownPeriod: new("14d"),
			RecommendationPolicy: RecommendationPolicy{
				MemoryRequestPercentile: new(int32(99)), Limits: limits(autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom),
			},
		},
		Guardrails: Guardrails{MinCPU: quantity("25m"), MinMemory: quantity("64Mi"), MaxChangePercent: new(int32(25))},
	}, {
		Name:        "balanced",
		Description: "For most workloads: looks at one week, and halves a request at most.",
		Settings: Settings{
			AnalysisWindow: new("7d"), MinChangePercent: new(int32(20)), CooldownPeriod: new("7d"),
			RecommendationPolicy: RecommendationPolicy{
				MemoryRequestPercentile: new(int32(95)), Limits: limits(autoscalingv1alpha1.MemoryLimitEqualsRequest),
			},
		},
		Guardrails: Guardrails{MinCPU: quantity("10m"), MinMemory: quantity("32Mi"), MaxChangePercent: new(int32(50))},
	}, {
		Name:        "savings",
		Description: "For development and other workloads that can be restarted: follows the usage closely and often.",
		Settings: Settings{
			AnalysisWindow: new("3d"), MinChangePercent: new(int32(10)), CooldownPeriod: new("1d"),
			RecommendationPolicy: RecommendationPolicy{
				MemoryRequestPercentile: new(int32(90)), Limits: limits(autoscalingv1alpha1.MemoryLimitEqualsRequest),
			},
		},
		Guardrails: Guardrails{MaxChangePercent: new(int32(80))},
	}}
}

func quantity(s string) *resource.Quantity { return new(resource.MustParse(s)) }

func preset(name string) (Preset, bool) {
	all := Presets()
	if i := slices.IndexFunc(all, func(p Preset) bool { return p.Name == name }); i >= 0 {
		return all[i], true
	}
	return Preset{}, false
}
