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

// Decided returns the settings that an override or a policy decides. The others are
// what the Tailoring and the Atelier say anyway.
func (r *Result) Decided() (s Settings) {
	for _, v := range r.Settings {
		if v.Source.Type != FromOverride && v.Source.Type != FromPolicy {
			continue
		}
		p := &s.RecommendationPolicy
		switch v.Name {
		case "analysisWindow":
			s.AnalysisWindow = as[string](v)
		case settingApplyWith:
			s.ApplyWith = as[ApplyWith](v)
		case settingApplyAutomatically:
			s.ApplyAutomatically = as[bool](v)
		case "autoscaling.cpuRequestFloor":
			s.Autoscaling.CPURequestFloor = as[autoscalingv1alpha1.CPURequestFloor](v)
		case "autoscaling.forecast":
			s.Autoscaling.Forecast = as[autoscalingv1alpha1.ForecastMode](v)
		case "autoscaling.utilizationTargets":
			s.Autoscaling.UtilizationTargets = as[autoscalingv1alpha1.UtilizationTargetMode](v)
		case "cooldownPeriod":
			s.CooldownPeriod = as[string](v)
		case "excludeContainers":
			s.ExcludeContainers = *as[[]string](v)
		case "fitProfileMinConfidence":
			s.FitProfileMinConfidence = as[int32](v)
		case "fitProfileMode":
			s.FitProfileMode = as[autoscalingv1alpha1.FitProfileMode](v)
		case "keepHigherGitValues":
			s.KeepHigherGitValues = as[bool](v)
		case "minChangePercent":
			s.MinChangePercent = as[int32](v)
		case "recommendationPolicy.limits.cpu":
			p.Limits.CPU = as[autoscalingv1alpha1.CPULimitPolicy](v)
		case "recommendationPolicy.limits.cpuLimitRatio":
			p.Limits.CPULimitRatio = as[string](v)
		case "recommendationPolicy.limits.memory":
			p.Limits.Memory = as[autoscalingv1alpha1.MemoryLimitPolicy](v)
		case "recommendationPolicy.limits.memoryHeadroomPercent":
			p.Limits.MemoryHeadroomPercent = as[int32](v)
		case "recommendationPolicy.memoryRequestPercentile":
			p.MemoryRequestPercentile = as[int32](v)
		case "recommendationPolicy.runtimeMemoryCap.enabled":
			p.RuntimeMemoryCap.Enabled = as[bool](v)
		case "recommendationPolicy.runtimeMemoryCap.minOverhead":
			p.RuntimeMemoryCap.MinOverhead = as[resource.Quantity](v)
		case "recommendationPolicy.runtimeMemoryCap.overheadPercent":
			p.RuntimeMemoryCap.OverheadPercent = as[int32](v)
		case "strategy":
			s.Strategy = as[string](v)
		case settingStrategyParameters:
			s.StrategyParameters = *as[map[string]any](v)
		}
	}
	return s
}

func as[T any](s Setting) *T {
	v := s.Value.Value.(T)
	return &v
}

// Limits returns the guardrails that apply, or nil if they are those of the Fit
// Profile and the Atelier. When a minimum is above a maximum, the minimum counts.
func (r *Result) Limits() *Guardrails {
	var g Guardrails
	// The engine knows the other limits for changes, which can have a fraction.
	g.MaxChangePercent = r.changeGuardrail
	policy := g.MaxChangePercent != nil
	for _, v := range r.Guardrails {
		if v.Name == railForecastError || v.Name == railForecastExtra || v.Name == railForecastAge {
			continue // They don't limit the requests.
		}
		policy = policy || v.Name != railMaxChange && v.Source.Type == FromPolicy
		switch v.Name {
		case "minCPU":
			g.MinCPU = as[resource.Quantity](v)
		case "minMemory":
			g.MinMemory = as[resource.Quantity](v)
		case "maxCPU":
			g.MaxCPU = as[resource.Quantity](v)
		case "maxMemory":
			g.MaxMemory = as[resource.Quantity](v)
		}
	}
	if !policy {
		return nil
	}
	if g.MinCPU != nil && g.MaxCPU != nil && g.MinCPU.Cmp(*g.MaxCPU) > 0 {
		g.MaxCPU = g.MinCPU
	}
	if g.MinMemory != nil && g.MaxMemory != nil && g.MinMemory.Cmp(*g.MaxMemory) > 0 {
		g.MaxMemory = g.MinMemory
	}
	return &g
}

// Forecast returns whether to forecast the cpu load of the workload. It is off when
// an annotation opts the workload out.
func (r *Result) Forecast() autoscalingv1alpha1.ForecastMode {
	if slices.ContainsFunc(r.Blocks, func(b Block) bool { return b.Code == BlockOptedOut }) {
		return autoscalingv1alpha1.ForecastOff
	}
	for _, v := range r.Settings {
		if v.Name == "autoscaling.forecast" {
			return *as[autoscalingv1alpha1.ForecastMode](v)
		}
	}
	return autoscalingv1alpha1.ForecastOff
}

// ForecastLimits returns the guardrails for the forecast, or nil for those that no
// policy sets.
func (r *Result) ForecastLimits() (maxError, maxExtraPodHours, maxAgeHours *int32) {
	for _, v := range r.Guardrails {
		switch v.Name {
		case railForecastError:
			maxError = as[int32](v)
		case railForecastExtra:
			maxExtraPodHours = as[int32](v)
		case railForecastAge:
			maxAgeHours = as[int32](v)
		}
	}
	return maxError, maxExtraPodHours, maxAgeHours
}
