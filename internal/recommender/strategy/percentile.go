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

package strategy

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

const (
	cappedAtQuotaCPU    = "capped at ResourceQuota CPU limit"
	cappedAtQuotaMemory = "capped at ResourceQuota memory limit"
)

// PercentileStrategy implements percentile-based recommendation (P95/P99).
// This is the default strategy used by Sartor.
type PercentileStrategy struct {
	intentConfigs map[autoscalingv1alpha1.Intent]IntentConfig
}

// IntentConfig defines multipliers for each intent profile.
type IntentConfig struct {
	RequestsBufferPercent float64
	LimitsBufferPercent   float64
	MaxChangePercent      float64
}

// DefaultIntentConfigs provides default configurations.
var DefaultIntentConfigs = map[autoscalingv1alpha1.Intent]IntentConfig{
	autoscalingv1alpha1.IntentEco: {
		RequestsBufferPercent: 10,
		LimitsBufferPercent:   20,
		MaxChangePercent:      100,
	},
	autoscalingv1alpha1.IntentBalanced: {
		RequestsBufferPercent: 20,
		LimitsBufferPercent:   30,
		MaxChangePercent:      50,
	},
	autoscalingv1alpha1.IntentCritical: {
		RequestsBufferPercent: 40,
		LimitsBufferPercent:   50,
		MaxChangePercent:      30,
	},
}

// NewPercentileStrategy creates a new percentile-based strategy.
func NewPercentileStrategy() *PercentileStrategy {
	return &PercentileStrategy{
		intentConfigs: DefaultIntentConfigs,
	}
}

// Name returns the strategy name.
func (s *PercentileStrategy) Name() string {
	return StrategyNamePercentile
}

// Calculate computes recommendations using P95 for requests and P99 for limits.
func (s *PercentileStrategy) Calculate(
	ctx context.Context,
	metrics []prometheus.ContainerMetrics,
	currentResources map[string]autoscalingv1alpha1.ResourceRequirements,
	config StrategyConfig,
) ([]Recommendation, error) {
	// Extract intent config from parameters if provided
	intentConfig := s.getIntentConfigFromParameters(config)

	recommendations := make([]Recommendation, 0, len(metrics))

	for _, m := range metrics {
		rec := s.calculateForContainer(m, currentResources[m.ContainerName], intentConfig, config)
		recommendations = append(recommendations, rec)
	}

	return recommendations, nil
}

// getIntentConfigFromParameters extracts IntentConfig from strategy parameters.
func (s *PercentileStrategy) getIntentConfigFromParameters(config StrategyConfig) IntentConfig {
	// Default to Balanced if no parameters
	intentConfig := s.intentConfigs[autoscalingv1alpha1.IntentBalanced]

	if config.Parameters != nil {
		if requestsBuffer, ok := toFloat(config.Parameters["requestsBufferPercent"]); ok {
			intentConfig.RequestsBufferPercent = requestsBuffer
		}
		if limitsBuffer, ok := toFloat(config.Parameters["limitsBufferPercent"]); ok {
			intentConfig.LimitsBufferPercent = limitsBuffer
		}
		if maxChange, ok := toFloat(config.Parameters["maxChangePercent"]); ok {
			intentConfig.MaxChangePercent = maxChange
		}
	}

	// If Intent is specified, use it as base (for backward compatibility)
	if config.Intent != "" {
		if baseConfig, exists := s.intentConfigs[config.Intent]; exists {
			intentConfig = baseConfig
			// Override with parameters if provided
			if config.Parameters != nil {
				if requestsBuffer, ok := toFloat(config.Parameters["requestsBufferPercent"]); ok {
					intentConfig.RequestsBufferPercent = requestsBuffer
				}
				if limitsBuffer, ok := toFloat(config.Parameters["limitsBufferPercent"]); ok {
					intentConfig.LimitsBufferPercent = limitsBuffer
				}
				if maxChange, ok := toFloat(config.Parameters["maxChangePercent"]); ok {
					intentConfig.MaxChangePercent = maxChange
				}
			}
		}
	}

	return intentConfig
}

// usageSource is the usage a recommended value is calculated from, and the
// calculation step that describes it.
type usageSource struct {
	q     *resource.Quantity
	key   string
	label string
	// margin replaces the requests or limits buffer, in percent.
	margin *float64
}

// percentileSources returns the P95 (requests) and P99 (limits) usage of m.
// The memory request uses the configured percentile of the busiest pod when
// m.PeakPodMemory is set. For runs, all are the highest usage.
func percentileSources(m prometheus.ContainerMetrics) [numValues]usageSource {
	if m.Runs > 0 {
		cpu := usageSource{q: m.P99CPU, key: "runPeak", label: "Highest CPU usage of a pod in " + metricsapi.RunsText(m.Runs)}
		memory := usageSource{q: m.P99Memory, key: "runPeak", label: "Highest memory working set of a pod in " + metricsapi.RunsText(m.Runs)}
		return [numValues]usageSource{CPURequest: cpu, CPULimit: cpu, MemoryRequest: memory, MemoryLimit: memory}
	}
	memReq := usageSource{q: m.P95Memory, key: "p95", label: "P95 memory working set of the busiest pod over the analysis window"}
	if m.PeakPodMemory != nil && m.MemoryRequestPercentile > 0 && m.MemoryRequestPercentile != 95 {
		memReq = usageSource{q: m.PeakPodMemory, key: fmt.Sprintf("p%d", m.MemoryRequestPercentile),
			label: fmt.Sprintf("P%d memory working set of the busiest pod over the analysis window", m.MemoryRequestPercentile)}
	}
	return [numValues]usageSource{
		CPURequest:    {q: m.P95CPU, key: "p95", label: "P95 CPU usage of the busiest pod over the analysis window"},
		CPULimit:      {q: m.P99CPU, key: "p99", label: "P99 CPU usage of the busiest pod over the analysis window"},
		MemoryRequest: memReq,
		MemoryLimit:   {q: m.P99Memory, key: "p99", label: "P99 memory working set of the busiest pod over the analysis window"},
	}
}

var percentileMetadataKeys = [numValues]string{
	CPURequest: "cpu_p95", CPULimit: "cpu_p99", MemoryRequest: "memory_p95", MemoryLimit: "memory_p99",
}

// calculateForContainer computes recommendation for a single container.
func (s *PercentileStrategy) calculateForContainer(
	metrics prometheus.ContainerMetrics,
	current autoscalingv1alpha1.ResourceRequirements,
	intentConfig IntentConfig,
	config StrategyConfig,
) Recommendation {
	return s.calculateFromSources(metrics.ContainerName, percentileSources(metrics), current, intentConfig, config)
}

// calculateFromSources sizes every value with a source: requests are the
// source plus the requests buffer, limits the source plus the limits buffer
// (or the margin of the source), each then limited to maxChangePercent from
// its current value, kept within the safety rails and capped at the quota.
func (s *PercentileStrategy) calculateFromSources(
	containerName string,
	sources [numValues]usageSource,
	current autoscalingv1alpha1.ResourceRequirements,
	intentConfig IntentConfig,
	config StrategyConfig,
) Recommendation {
	rec := Recommendation{
		ContainerName: containerName,
		Method:        StrategyNamePercentile,
		Confidence:    0.8, // Default confidence for percentile method
		Metadata:      make(map[string]interface{}),
	}

	for _, v := range Values {
		src := sources[v]
		if src.q == nil {
			continue
		}
		res := v.Resource()
		buffer, bufferKey, bufferName := intentConfig.RequestsBufferPercent, "requestsBuffer", "requests buffer"
		currentValue, minQ, maxQ := getCPU(current.Requests), config.SafetyRails.MinCPU, config.SafetyRails.MaxCPU
		if v.IsLimit() {
			buffer, bufferKey, bufferName = intentConfig.LimitsBufferPercent, "limitsBuffer", "limits buffer"
			currentValue = getCPU(current.Limits)
		}
		if res == resourceTypeMemory {
			currentValue, minQ, maxQ = getMemory(current.Requests), config.SafetyRails.MinMemory, config.SafetyRails.MaxMemory
			if v.IsLimit() {
				currentValue = getMemory(current.Limits)
			}
		}
		if src.margin != nil {
			buffer, bufferName = *src.margin, "margin"
		}

		rec.Explanation.Add(v, NewStep(src.key, src.label, autoscalingv1alpha1.StepBasisBusiestPod, QuantityValue("", res, src.q)))
		q := applyBuffer(src.q, buffer)
		rec.Explanation.Add(v, NewStep(bufferKey, "Added the "+formatDecimal(buffer)+"% "+bufferName,
			autoscalingv1alpha1.StepBasisBusiestPod, QuantityValue("", res, q),
			QuantityValue("usage", res, src.q), PercentValue("buffer", buffer)))
		if limited := s.applyGradualChange(q, currentValue, intentConfig.MaxChangePercent); limited.Cmp(*q) != 0 {
			rec.Explanation.Add(v, NewStep("maxChange",
				"Limited to a "+formatDecimal(intentConfig.MaxChangePercent)+"% change from the current "+v.String(),
				autoscalingv1alpha1.StepBasisRule, QuantityValue("", res, limited),
				QuantityValue("value", res, q), QuantityValue("current", res, currentValue),
				PercentValue("maxChange", intentConfig.MaxChangePercent)))
			q = limited
		}
		*v.field(&rec) = s.applySafetyRails(q, minQ, maxQ, &rec, v)

		rec.Metadata[percentileMetadataKeys[v]] = src.q.String()
		switch v {
		case CPURequest:
			rec.Metadata["requests_buffer_percent"] = buffer
		case CPULimit:
			rec.Metadata["limits_buffer_percent"] = buffer
		}
	}

	// Apply quota limits
	if config.ResourceQuota != nil {
		s.applyQuotaLimits(&rec, config.ResourceQuota)
	}

	EnsureLimitsCoverRequests(&rec)

	return rec
}

// applyBuffer adds a percentage buffer to a quantity.
func applyBuffer(q *resource.Quantity, bufferPercent float64) *resource.Quantity {
	if q == nil {
		return nil
	}
	value := q.AsApproximateFloat64()
	buffered := value * (1 + bufferPercent/100)

	if q.Format == resource.DecimalSI {
		return resource.NewMilliQuantity(int64(buffered*1000), resource.DecimalSI)
	}
	return resource.NewQuantity(int64(buffered), resource.BinarySI)
}

// applyGradualChange limits the change to maxChangePercent from current.
func (s *PercentileStrategy) applyGradualChange(recommended, current *resource.Quantity, maxChangePercent float64) *resource.Quantity {
	if current == nil || recommended == nil || maxChangePercent >= 100 {
		return recommended
	}

	currentValue := current.AsApproximateFloat64()
	recommendedValue := recommended.AsApproximateFloat64()

	if currentValue == 0 {
		return recommended
	}

	changePercent := ((recommendedValue - currentValue) / currentValue) * 100

	const (
		mib        = 1 << 20
		floatSlack = 1e-6
	)
	if changePercent > maxChangePercent {
		cappedValue := currentValue * (1 + maxChangePercent/100)
		var out *resource.Quantity
		if recommended.Format == resource.DecimalSI {
			out = resource.NewMilliQuantity(int64(math.Max(0, math.Floor(cappedValue*1000+floatSlack))), resource.DecimalSI)
		} else {
			out = resource.NewQuantity(int64(math.Max(0, math.Floor(cappedValue/mib+floatSlack)))*mib, resource.BinarySI)
		}
		if out.Cmp(*current) < 0 {
			m := current.DeepCopy()
			return &m
		}
		return out
	} else if changePercent < -maxChangePercent {
		cappedValue := currentValue * (1 - maxChangePercent/100)
		var out *resource.Quantity
		if recommended.Format == resource.DecimalSI {
			out = resource.NewMilliQuantity(int64(math.Max(0, math.Ceil(cappedValue*1000-floatSlack))), resource.DecimalSI)
		} else {
			out = resource.NewQuantity(int64(math.Max(0, math.Ceil(cappedValue/mib-floatSlack)))*mib, resource.BinarySI)
		}
		if out.Cmp(*current) > 0 {
			m := current.DeepCopy()
			return &m
		}
		return out
	}

	return recommended
}

// applySafetyRails ensures the value v is within min/max bounds.
func (s *PercentileStrategy) applySafetyRails(q, min, max *resource.Quantity, rec *Recommendation, v Value) *resource.Quantity {
	if q == nil {
		return nil
	}

	result := q.DeepCopy()

	if min != nil && result.Cmp(*min) < 0 {
		rec.Explanation.RecordRail(v, "min", &result, min)
		result = min.DeepCopy()
		rec.Capped = true
		rec.CappedReason = "capped at minimum safety rail"
	}

	if max != nil && result.Cmp(*max) > 0 {
		rec.Explanation.RecordRail(v, "max", &result, max)
		result = max.DeepCopy()
		rec.Capped = true
		rec.CappedReason = "capped at maximum safety rail"
	}

	return &result
}

// applyQuotaLimits caps recommendations at quota limits.
func (s *PercentileStrategy) applyQuotaLimits(rec *Recommendation, quota *ResourceQuotaConfig) {
	capAtQuota(rec, quota)
}

// capAtQuota caps every request and limit of rec at the quota's limit for
// its resource.
func capAtQuota(rec *Recommendation, quota *ResourceQuotaConfig) {
	if quota == nil {
		return
	}
	for _, v := range Values {
		limit, reason, field := quota.CPULimit, cappedAtQuotaCPU, "limits.cpu"
		if v.Resource() == resourceTypeMemory {
			limit, reason, field = quota.MemoryLimit, cappedAtQuotaMemory, "limits.memory"
		}
		q := v.field(rec)
		if limit == nil || *q == nil || (*q).Cmp(*limit) <= 0 {
			continue
		}
		capped := limit.DeepCopy()
		rec.Explanation.recordRule(v, "resourceQuota", "Capped at the namespace ResourceQuota "+field,
			*q, &capped, "quota", &capped)
		*q = &capped
		rec.Capped = true
		rec.CappedReason = reason
	}
}

// ValidateConfig validates the strategy configuration.
func (s *PercentileStrategy) ValidateConfig(config StrategyConfig) error {
	// Intent is optional now (can use FitProfile instead)
	return nil
}

// ValidateFitProfileParameters validates FitProfile parameters for percentile strategy.
func (s *PercentileStrategy) ValidateFitProfileParameters(parameters map[string]interface{}) error {
	if parameters == nil {
		return nil // Parameters are optional
	}

	// Validate requestsBufferPercent
	if requestsBuffer, ok := toFloat(parameters["requestsBufferPercent"]); ok {
		if requestsBuffer < 0 || requestsBuffer > 1000 {
			return fmt.Errorf("requestsBufferPercent must be between 0 and 1000, got %f", requestsBuffer)
		}
	}

	// Validate limitsBufferPercent
	if limitsBuffer, ok := toFloat(parameters["limitsBufferPercent"]); ok {
		if limitsBuffer < 0 || limitsBuffer > 1000 {
			return fmt.Errorf("limitsBufferPercent must be between 0 and 1000, got %f", limitsBuffer)
		}
	}

	// Validate maxChangePercent
	if maxChange, ok := toFloat(parameters["maxChangePercent"]); ok {
		if maxChange < 0 || maxChange > 1000 {
			return fmt.Errorf("maxChangePercent must be between 0 and 1000, got %f", maxChange)
		}
	}

	return nil
}

// GetDefaultFitProfileSpec returns the default FitProfile spec for percentile strategy.
func (s *PercentileStrategy) GetDefaultFitProfileSpec() FitProfileSpec {
	exampleParams := map[string]interface{}{
		"requestsBufferPercent": 20.0,
		"limitsBufferPercent":   30.0,
		"maxChangePercent":      50.0,
	}

	var paramsSchema map[string]interface{}
	_ = json.Unmarshal([]byte(`{
		"type": "object",
		"properties": {
			"requestsBufferPercent": {
				"type": "number",
				"description": "Buffer percentage for requests (P95)",
				"minimum": 0,
				"maximum": 1000,
				"default": 20
			},
			"limitsBufferPercent": {
				"type": "number",
				"description": "Buffer percentage for limits (P99)",
				"minimum": 0,
				"maximum": 1000,
				"default": 30
			},
			"maxChangePercent": {
				"type": "number",
				"description": "Maximum change percentage per recommendation",
				"minimum": 0,
				"maximum": 1000,
				"default": 50
			}
		}
	}`), &paramsSchema)

	return FitProfileSpec{
		Strategy:          StrategyNamePercentile,
		DisplayName:       "Percentile-based Optimization",
		Description:       "Uses P95 for requests and P99 for limits with configurable buffers",
		ParametersSchema:  paramsSchema,
		ExampleParameters: exampleParams,
	}
}

// GetChartLines returns chart lines for percentile strategy (P95 requests, P99 limits).
func (s *PercentileStrategy) GetChartLines(
	ctx context.Context,
	metrics []prometheus.ContainerMetrics,
	currentResources map[string]autoscalingv1alpha1.ResourceRequirements,
	recommendations []Recommendation,
	config StrategyConfig,
) (map[string]map[int64]float64, error) {
	lines := make(map[string]map[int64]float64)
	now := time.Now().Unix()

	for _, rec := range recommendations {
		containerName := rec.ContainerName

		// Get P95 and P99 values from metrics
		for _, m := range metrics {
			if m.ContainerName != containerName {
				continue
			}

			// CPU P95 requests line
			if m.P95CPU != nil {
				if lines["cpu_p95_requests"] == nil {
					lines["cpu_p95_requests"] = make(map[int64]float64)
				}
				lines["cpu_p95_requests"][now] = float64(m.P95CPU.MilliValue()) / 1000.0
			}

			// CPU P99 limits line
			if m.P99CPU != nil {
				if lines["cpu_p99_limits"] == nil {
					lines["cpu_p99_limits"] = make(map[int64]float64)
				}
				lines["cpu_p99_limits"][now] = float64(m.P99CPU.MilliValue()) / 1000.0
			}

			// Memory P95 requests line
			if m.P95Memory != nil {
				if lines["memory_p95_requests"] == nil {
					lines["memory_p95_requests"] = make(map[int64]float64)
				}
				lines["memory_p95_requests"][now] = float64(m.P95Memory.Value())
			}

			// Memory P99 limits line
			if m.P99Memory != nil {
				if lines["memory_p99_limits"] == nil {
					lines["memory_p99_limits"] = make(map[int64]float64)
				}
				lines["memory_p99_limits"][now] = float64(m.P99Memory.Value())
			}
		}
	}

	return lines, nil
}

// Helper functions
func getCPU(rv *autoscalingv1alpha1.ResourceValues) *resource.Quantity {
	if rv == nil {
		return nil
	}
	return rv.CPU
}

func getMemory(rv *autoscalingv1alpha1.ResourceValues) *resource.Quantity {
	if rv == nil {
		return nil
	}
	return rv.Memory
}
