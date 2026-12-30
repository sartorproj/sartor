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

package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

const (
	// defaultForecastTimeout stays below the server's 15s WriteTimeout, so a
	// timeout is still answered with a JSON error.
	defaultForecastTimeout = 12 * time.Second
	maxConcurrentForecasts = 4
)

// ForecastResponse is the data returned by GetPrometheusForecast. Values are
// in cores for CPU and in MiB for memory, as for GetPrometheusMetrics.
type ForecastResponse struct {
	// History is the usage history the forecast is based on, at the
	// strategy's query resolution.
	History []metrics.TimeSeriesPoint `json:"history"`
	// Forecast is empty when the history cannot be forecast.
	Forecast []strategy.ForecastPoint `json:"forecast"`
	// Level is the confidence level of the prediction interval.
	Level float64 `json:"level"`
	// Model is the fitted model, empty without a forecast.
	Model string `json:"model"`
	// SampleInterval is the interval of the forecast points, or of the
	// history query without a forecast.
	SampleInterval string `json:"sampleInterval"`
	// FallbackReason explains why there is no forecast.
	FallbackReason string `json:"fallbackReason,omitempty"`
}

// forecast forecasts the usage of a container. A history that cannot be
// forecast is not an error: the answer says why.
func (s *Service) forecast(
	ctx context.Context, q containerQuery, cfg strategy.ForecastConfig, horizon time.Duration, confidence float64,
) (*ForecastResponse, error) {
	if q.window < horizon {
		return nil, &InvalidError{message: fmt.Sprintf("window (%s) must not be shorter than horizon (%s)", q.window, horizon)}
	}

	ctx, cancel := context.WithTimeout(ctx, s.forecastTimeout)
	defer cancel()
	fail := func(err error) error {
		if ctx.Err() != nil {
			return &TimeoutError{message: fmt.Sprintf("Forecast cancelled: %v", ctx.Err())}
		}
		return err
	}

	atelier, err := s.getAtelier(ctx)
	if err != nil {
		return nil, fail(err)
	}
	if err := factory.ValidateCluster(atelier, q.workload.Cluster); err != nil {
		return nil, &InvalidError{message: err.Error()}
	}
	promClient, err := s.createPrometheusClient(ctx, atelier)
	if err != nil {
		return nil, fail(internalError("Failed to create %s client: %v", factory.DisplayName(atelier), err))
	}

	arima := strategy.NewARIMAStrategy(strategy.DefaultARIMASampleInterval)
	step := arima.HistoryStep(q.window)
	histories, err := promClient.GetContainerHistory(ctx, q.namespace, q.workload, q.window, step)
	if err != nil {
		return nil, fail(internalError("Failed to get usage history: %v", err))
	}
	history, scale := histories[q.containerName].CPU, 1.0
	if q.resourceType == metrics.ResourceTypeMemory {
		history, scale = histories[q.containerName].Memory, 1.0/bytesPerMiB
	}

	data := &ForecastResponse{
		History:        usagePoints(history, scale),
		Forecast:       []strategy.ForecastPoint{},
		Level:          confidence,
		SampleInterval: step.String(),
	}
	fc, err := s.runForecast(ctx, arima, history, cfg)
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return nil, fail(&TimeoutError{message: fmt.Sprintf("Forecast cancelled: %v", err)})
	case err != nil:
		data.FallbackReason = err.Error()
	default:
		data.Model = fc.Model
		data.SampleInterval = fc.SampleInterval.String()
		for _, p := range fc.Points {
			data.Forecast = append(data.Forecast, strategy.ForecastPoint{
				Timestamp: p.Timestamp, Value: p.Value * scale, Lower: p.Lower * scale, Upper: p.Upper * scale,
			})
		}
	}
	return data, nil
}

// runForecast fits the model in a goroutine, so the request returns when ctx
// is done even if a fit does not. A fit holds one of the forecast slots until
// it returns, which bounds the CPU used by fits whose request has gone.
func (s *Service) runForecast(
	ctx context.Context,
	arima *strategy.ARIMAStrategy,
	history []metrics.TimeSeriesPoint,
	cfg strategy.ForecastConfig,
) (strategy.Forecast, error) {
	select {
	case s.forecastSlots <- struct{}{}:
	case <-ctx.Done():
		return strategy.Forecast{}, fmt.Errorf("waiting for a forecast slot: %w", ctx.Err())
	}
	type result struct {
		fc  strategy.Forecast
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-s.forecastSlots }()
		var res result
		// A panic in this goroutine would take down the server.
		defer func() {
			if p := recover(); p != nil {
				res.err = fmt.Errorf("forecast failed: %v", p)
			}
			done <- res
		}()
		res.fc, res.err = arima.Forecast(ctx, history, cfg)
	}()
	select {
	case res := <-done:
		return res.fc, res.err
	case <-ctx.Done():
		return strategy.Forecast{}, ctx.Err()
	}
}

// usagePoints returns the finite, non-negative samples of history multiplied
// by scale. JSON cannot encode NaN or infinite values.
func usagePoints(history []metrics.TimeSeriesPoint, scale float64) []metrics.TimeSeriesPoint {
	points := make([]metrics.TimeSeriesPoint, 0, len(history))
	for _, p := range history {
		if math.IsNaN(p.Value) || math.IsInf(p.Value, 0) || p.Value < 0 {
			continue
		}
		points = append(points, metrics.TimeSeriesPoint{Timestamp: p.Timestamp, Value: p.Value * scale})
	}
	return points
}
