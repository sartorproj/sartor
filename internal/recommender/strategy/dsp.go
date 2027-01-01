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
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/recommender/dsp"
	"github.com/sartorproj/sartor/internal/recommender/preprocessing"
)

const (
	// DefaultDSPSampleInterval is the default history resolution. It matches
	// the 5m resolution of the percentile queries.
	DefaultDSPSampleInterval = 5 * time.Minute

	// methodFFT is the FFT prediction method.
	methodFFT = "fft"
	// methodMaxValue is the max value prediction method.
	methodMaxValue = "maxValue"
	// resourceTypeCPU is the CPU resource type.
	resourceTypeCPU = "cpu"
	// resourceTypeMemory is the memory resource type.
	resourceTypeMemory = "memory"

	// dspMinCyclesOfPeriod is how many cycles of a configured period the
	// history must cover.
	dspMinCyclesOfPeriod = 2

	minDSPPeriodSeconds = 600
	maxDSPPeriodSeconds = 30 * 24 * 3600
	maxDSPSpectrumItems = 100

	paramMethod                 = "method"
	paramPeriod                 = "period"
	paramMarginFraction         = "marginFraction"
	paramLowAmplitudeThreshold  = "lowAmplitudeThreshold"
	paramHighFrequencyThreshold = "highFrequencyThreshold"
	paramMinSpectrumItems       = "minNumOfSpectrumItems"
	paramMaxSpectrumItems       = "maxNumOfSpectrumItems"
)

// DSPStrategy predicts the next cycle of CPU and memory usage that repeats
// (for example daily) and recommends the P95 of that cycle as the request and
// its maximum as the limit, plus a margin. Resources whose history does not
// repeat fall back to the percentile strategy; the reason is recorded in the
// recommendation's metadata and explanation.
// Inspired by Crane's DSP algorithm: https://gocrane.io/docs/core-concept/timeseries-forecasting-by-dsp/
type DSPStrategy struct {
	sampleInterval time.Duration
	percentile     *PercentileStrategy
	preprocessor   *preprocessing.Preprocessor
	peakDetector   *preprocessing.PeakDetector
}

// NewDSPStrategy creates a DSP strategy that requests usage history at
// sampleInterval resolution (DefaultDSPSampleInterval if not positive).
func NewDSPStrategy(sampleInterval time.Duration) *DSPStrategy {
	if sampleInterval <= 0 {
		sampleInterval = DefaultDSPSampleInterval
	}
	return &DSPStrategy{
		sampleInterval: sampleInterval,
		percentile:     NewPercentileStrategy(),
		preprocessor:   preprocessing.NewPreprocessor(),
		peakDetector:   preprocessing.NewPeakDetector(),
	}
}

// Name returns the strategy name.
func (s *DSPStrategy) Name() string {
	return StrategyNameDSP
}

// HistoryStep returns the sample interval, coarsened for long windows so the
// history stays within prometheus.MaxHistoryPoints samples.
func (s *DSPStrategy) HistoryStep(window time.Duration) time.Duration {
	return historyStep(s.sampleInterval, window)
}

// dspParams holds the parsed FitProfile parameters.
type dspParams struct {
	method         string
	marginFraction float64
	// period replaces the detected period when positive.
	period time.Duration
	filter dsp.SpectrumFilter
}

func (p dspParams) marginPercent() float64 { return p.marginFraction * 100 }

// dspPrediction is the predicted next cycle of one resource, without margin.
type dspPrediction struct {
	period     time.Duration
	confidence float64
	interval   time.Duration
	samples    int
	peaks      int
	// p95 and max summarize the predicted cycle.
	p95, max float64
	// observedMin and observedMax are the range of the history.
	observedMin, observedMax float64
	// last is the timestamp of the newest sample.
	last int64
}

// Calculate computes recommendations from the predicted next cycle of each
// container's usage history, using the percentile strategy's gradual change,
// safety rails and quota handling.
func (s *DSPStrategy) Calculate(
	_ context.Context,
	metrics []prometheus.ContainerMetrics,
	currentResources map[string]autoscalingv1alpha1.ResourceRequirements,
	config StrategyConfig,
) ([]Recommendation, error) {
	params, paramErr := parseDSPParameters(config.Parameters)
	if paramErr != nil {
		paramErr = fmt.Errorf("invalid dsp parameters: %w", paramErr)
		config.Parameters = nil
	}
	intentConfig := s.percentile.getIntentConfigFromParameters(config)

	recommendations := make([]Recommendation, 0, len(metrics))
	for _, m := range metrics {
		predict := func(history []prometheus.TimeSeriesPoint) (dspPrediction, error) {
			if paramErr != nil {
				return dspPrediction{}, paramErr
			}
			return s.predict(history, params, config)
		}
		recommendations = append(recommendations,
			s.calculateForContainer(m, currentResources[m.ContainerName], intentConfig, config, params, predict))
	}
	return recommendations, nil
}

// calculateForContainer replaces the P95/P99 inputs of the percentile
// calculation with the prediction of every resource whose usage repeats, so
// both paths share the same post-processing.
func (s *DSPStrategy) calculateForContainer(
	metrics prometheus.ContainerMetrics,
	current autoscalingv1alpha1.ResourceRequirements,
	intentConfig IntentConfig,
	config StrategyConfig,
	params dspParams,
	predict func([]prometheus.TimeSeriesPoint) (dspPrediction, error),
) Recommendation {
	sources := percentileSources(metrics)
	metadata := make(map[string]interface{})
	confidence := 1.0
	for _, r := range []struct {
		name           string
		history        []prometheus.TimeSeriesPoint
		request, limit Value
		quantity       func(float64) *resource.Quantity
	}{
		{resourceTypeCPU, metrics.CPUHistory, CPURequest, CPULimit, cpuQuantity},
		{resourceTypeMemory, metrics.MemoryHistory, MemoryRequest, MemoryLimit, memoryQuantity},
	} {
		p, err := predict(r.history)
		if err != nil {
			metadata[r.name+metaFallback] = "percentile: " + err.Error()
			for _, v := range []Value{r.request, r.limit} {
				sources[v].label += ", because the dsp strategy cannot predict from the usage history: " + err.Error()
			}
			confidence = math.Min(confidence, 0.8)
			continue
		}
		confidence = math.Min(confidence, p.confidence)
		sources[r.request] = params.source(p, sources[r.request], "dspPrediction", "P95", r.quantity(p.p95))
		sources[r.limit] = params.source(p, sources[r.limit], "dspPredictionMax", "Maximum", r.quantity(p.max))
		metadata[r.name+"_period"] = p.period.String()
		metadata[r.name+"_sample_interval"] = p.interval.String()
		metadata[r.name+"_samples"] = p.samples
		if config.EnablePeakDetection {
			metadata[r.name+"_peaks"] = p.peaks
		}
	}

	rec := s.percentile.calculateFromSources(metrics.ContainerName, sources, current, intentConfig, config)
	rec.Method = StrategyNameDSP
	rec.Confidence = confidence
	for key, value := range metadata {
		rec.Metadata[key] = value
	}
	return rec
}

// source returns the usage a value is sized from: the predicted value, or the
// measured usage if that is higher. Smoothing can put a prediction below what
// the workload already uses, which must not lower a request or limit.
func (p dspParams) source(prediction dspPrediction, measured usageSource, key, statistic string, predicted *resource.Quantity) usageSource {
	margin := p.marginPercent()
	if measured.q != nil && measured.q.Cmp(*predicted) > 0 {
		measured.label += fmt.Sprintf(", which is above the %s predicted by the dsp strategy", predicted)
		measured.margin = &margin
		return measured
	}
	return usageSource{
		q:   predicted,
		key: key,
		label: fmt.Sprintf("%s of the next cycle of %s predicted by the DSP method %s from the busiest pod's usage history",
			statistic, metricsapi.WindowText(prediction.period), p.method),
		margin: &margin,
	}
}

// predict predicts the next cycle of history. Any error means the resource
// falls back to the percentile calculation.
func (s *DSPStrategy) predict(history []prometheus.TimeSeriesPoint, params dspParams, config StrategyConfig) (dspPrediction, error) {
	var p dspPrediction
	if len(history) == 0 {
		return p, errors.New("no usage history")
	}
	values, start, interval, err := preprocessing.RegularSeries(history, s.sampleInterval, prometheus.MaxHistoryPoints+1)
	if err != nil {
		return p, err
	}
	p.interval, p.samples = interval, len(values)
	p.last = start + int64(len(values)-1)*int64(interval/time.Second)
	p.observedMin, p.observedMax = minMax(values)
	if config.EnablePeakDetection {
		p.peaks = len(s.peakDetector.DetectPeaks(values))
	}
	if config.EnableOutlierRemoval {
		values = s.withoutOutliers(values)
	}

	span := time.Duration(len(values)) * interval
	if params.period > 0 {
		p.period, p.confidence = params.period, 0.8
		if span < dspMinCyclesOfPeriod*p.period {
			return p, fmt.Errorf("history too short: %s covers less than %d cycles of the configured period of %s",
				metricsapi.WindowText(span), dspMinCyclesOfPeriod, metricsapi.WindowText(p.period))
		}
	} else if p.period, p.confidence = dsp.DetectPeriod(values, interval); p.period == 0 {
		return p, fmt.Errorf("no pattern repeats at least %d times in %s of usage", dsp.MinCycles, metricsapi.WindowText(span))
	}

	var cycle []float64
	cycleSamples := float64(p.period) / float64(interval)
	if params.method == methodMaxValue {
		cycle = dsp.PredictMaxValue(values, cycleSamples)
	} else {
		cycle = dsp.PredictFFT(values, interval, cycleSamples, params.filter)
	}
	if len(cycle) == 0 {
		return p, fmt.Errorf("the %s period is shorter than one %s sample", p.period, interval)
	}
	slices.Sort(cycle)
	p.p95, p.max = cycle[int(math.Ceil(0.95*float64(len(cycle))))-1], cycle[len(cycle)-1]
	switch {
	case !(p.p95 > 0):
		return p, errors.New("the predicted cycle has no usage")
	case p.max > arimaMaxValue:
		return p, fmt.Errorf("the predicted usage %.4g is out of range", p.max)
	}
	return p, nil
}

func (s *DSPStrategy) withoutOutliers(values []float64) []float64 {
	series := make([]preprocessing.TimeSeries, len(values))
	for i, v := range values {
		series[i].Value = v
	}
	return preprocessing.ExtractValues(s.preprocessor.Process(series))
}

// parseDSPParameters validates FitProfile parameters and applies defaults.
// Unknown parameters are ignored.
func parseDSPParameters(parameters map[string]interface{}) (dspParams, error) {
	p := dspParams{
		method:         methodFFT,
		marginFraction: 0.2,
		filter: dsp.SpectrumFilter{
			MinAmplitude: 1.0,
			MaxFrequency: 0.05,
			MinItems:     10,
			MaxItems:     20,
		},
	}
	if v, ok := parameters[paramMethod]; ok {
		method, isString := v.(string)
		if !isString || (method != methodFFT && method != methodMaxValue) {
			return p, fmt.Errorf("method must be '%s' or '%s', got %v", methodFFT, methodMaxValue, v)
		}
		p.method = method
	}

	var err error
	if p.marginFraction, err = numberParam(parameters, paramMarginFraction, p.marginFraction, 0, 2); err != nil {
		return p, err
	}
	if _, ok := parameters[paramPeriod]; ok {
		seconds, err := numberParam(parameters, paramPeriod, 0, minDSPPeriodSeconds, maxDSPPeriodSeconds)
		if err != nil {
			return p, err
		}
		p.period = time.Duration(seconds * float64(time.Second))
	}
	if p.filter.MinAmplitude, err = numberParam(parameters, paramLowAmplitudeThreshold, p.filter.MinAmplitude, 0, math.MaxFloat64); err != nil {
		return p, err
	}
	if p.filter.MaxFrequency, err = numberParam(parameters, paramHighFrequencyThreshold, p.filter.MaxFrequency, 0, 1); err != nil {
		return p, err
	}
	if p.filter.MinItems, err = spectrumItemsParam(parameters, paramMinSpectrumItems, p.filter.MinItems); err != nil {
		return p, err
	}
	if p.filter.MaxItems, err = spectrumItemsParam(parameters, paramMaxSpectrumItems, p.filter.MaxItems); err != nil {
		return p, err
	}
	_, hasMin := parameters[paramMinSpectrumItems]
	_, hasMax := parameters[paramMaxSpectrumItems]
	if hasMin && hasMax && p.filter.MinItems > p.filter.MaxItems {
		return p, fmt.Errorf("%s (%d) must be <= %s (%d)",
			paramMinSpectrumItems, p.filter.MinItems, paramMaxSpectrumItems, p.filter.MaxItems)
	}
	for _, key := range postProcessingKeys {
		if _, err := numberParam(parameters, key, 0, 0, 1000); err != nil {
			return p, err
		}
	}
	return p, nil
}

func spectrumItemsParam(parameters map[string]interface{}, key string, def int) (int, error) {
	n, err := numberParam(parameters, key, float64(def), 0, maxDSPSpectrumItems)
	if err != nil {
		return 0, err
	}
	if n != math.Trunc(n) {
		return 0, fmt.Errorf("%s must be a whole number, got %g", key, n)
	}
	return int(n), nil
}

// ValidateConfig accepts every configuration: with invalid parameters the
// strategy falls back to percentiles instead of failing the analysis.
func (s *DSPStrategy) ValidateConfig(_ StrategyConfig) error {
	return nil
}

// ValidateFitProfileParameters validates FitProfile parameters for DSP strategy.
func (s *DSPStrategy) ValidateFitProfileParameters(parameters map[string]interface{}) error {
	_, err := parseDSPParameters(parameters)
	return err
}

// GetDefaultFitProfileSpec returns the default FitProfile spec for DSP strategy.
func (s *DSPStrategy) GetDefaultFitProfileSpec() FitProfileSpec {
	exampleParams := map[string]interface{}{
		paramMethod:                 methodFFT,
		paramMarginFraction:         0.2,
		paramLowAmplitudeThreshold:  1.0,
		paramHighFrequencyThreshold: 0.05,
		paramMinSpectrumItems:       10,
		paramMaxSpectrumItems:       20,
		paramRequestsBufferPercent:  20.0,
		paramLimitsBufferPercent:    30.0,
		paramMaxChangePercent:       50.0,
	}

	var paramsSchema map[string]interface{}
	_ = json.Unmarshal([]byte(`{
		"type": "object",
		"properties": {
			"method": {
				"type": "string",
				"enum": ["fft", "maxValue"],
				"description": "Prediction method: 'fft' for the highest smoothed usage across cycles, 'maxValue' for the highest measured usage across cycles",
				"default": "fft"
			},
			"marginFraction": {
				"type": "number",
				"description": "Margin added to predicted values: they are multiplied by 1 + marginFraction",
				"minimum": 0,
				"maximum": 2.0,
				"default": 0.2
			},
			"period": {
				"type": "number",
				"description": "Length of a cycle in seconds; detected from the usage history when not set",
				"minimum": 600,
				"maximum": 2592000
			},
			"lowAmplitudeThreshold": {
				"type": "number",
				"description": "Method 'fft' only: minimum spectral amplitude to keep",
				"minimum": 0,
				"default": 1.0
			},
			"highFrequencyThreshold": {
				"type": "number",
				"description": "Method 'fft' only: maximum frequency (Hz) to keep",
				"minimum": 0,
				"maximum": 1.0,
				"default": 0.05
			},
			"minNumOfSpectrumItems": {
				"type": "integer",
				"description": "Method 'fft' only: strongest frequency components to keep even below lowAmplitudeThreshold",
				"minimum": 0,
				"maximum": 100,
				"default": 10
			},
			"maxNumOfSpectrumItems": {
				"type": "integer",
				"description": "Method 'fft' only: maximum frequency components to keep",
				"minimum": 0,
				"maximum": 100,
				"default": 20
			},
			"requestsBufferPercent": {
				"type": "number",
				"description": "Buffer percentage added to the P95 when falling back to percentiles",
				"minimum": 0,
				"maximum": 1000,
				"default": 20
			},
			"limitsBufferPercent": {
				"type": "number",
				"description": "Buffer percentage added to the P99 when falling back to percentiles",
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
		Strategy:          StrategyNameDSP,
		DisplayName:       "DSP-based Time Series Prediction",
		Description:       "Uses FFT and autocorrelation to detect usage that repeats and sizes for its next cycle; falls back to percentiles",
		ParametersSchema:  paramsSchema,
		ExampleParameters: exampleParams,
	}
}

// GetChartLines returns the predicted request and limit (with margin) and the
// range of the usage history of each resource whose usage repeats.
func (s *DSPStrategy) GetChartLines(
	_ context.Context,
	metrics []prometheus.ContainerMetrics,
	_ map[string]autoscalingv1alpha1.ResourceRequirements,
	recommendations []Recommendation,
	config StrategyConfig,
) (map[string]map[int64]float64, error) {
	params, err := parseDSPParameters(config.Parameters)
	if err != nil {
		return nil, fmt.Errorf("invalid dsp parameters: %w", err)
	}
	lines := make(map[string]map[int64]float64)
	for _, rec := range recommendations {
		m := findContainerMetrics(metrics, rec.ContainerName)
		if m == nil {
			continue
		}
		for name, history := range map[string][]prometheus.TimeSeriesPoint{
			resourceTypeCPU:    m.CPUHistory,
			resourceTypeMemory: m.MemoryHistory,
		} {
			p, err := s.predict(history, params, config)
			if err != nil {
				continue
			}
			for key, value := range map[string]float64{
				name + "_predicted_requests": p.p95 * (1 + params.marginFraction),
				name + "_predicted_limits":   p.max * (1 + params.marginFraction),
				name + "_min":                p.observedMin,
				name + "_max":                p.observedMax,
			} {
				if lines[key] == nil {
					lines[key] = make(map[int64]float64)
				}
				lines[key][p.last] = value
			}
		}
	}
	return lines, nil
}

// findContainerMetrics finds metrics for a specific container.
func findContainerMetrics(metrics []prometheus.ContainerMetrics, containerName string) *prometheus.ContainerMetrics {
	for i := range metrics {
		if metrics[i].ContainerName == containerName {
			return &metrics[i]
		}
	}
	return nil
}
