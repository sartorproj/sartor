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
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

func TestRunForecast_WaitsForASlot(t *testing.T) {
	s := New(Options{})
	history := make([]metrics.TimeSeriesPoint, 7*24)
	start := time.Now().Truncate(time.Hour).Add(-7 * 24 * time.Hour)
	for i := range history {
		history[i] = metrics.TimeSeriesPoint{
			Timestamp: start.Add(time.Duration(i) * time.Hour).Unix(), Value: 1 + 0.5*math.Sin(2*math.Pi*float64(i)/24),
		}
	}
	cfg, err := strategy.NewForecastConfig(24*time.Hour, 0.95, nil)
	require.NoError(t, err)
	arima := strategy.NewARIMAStrategy(strategy.DefaultARIMASampleInterval)

	for range maxConcurrentForecasts {
		s.forecastSlots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = s.runForecast(ctx, arima, history, cfg)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "waiting for a forecast slot")

	for range maxConcurrentForecasts {
		<-s.forecastSlots
	}
	fc, err := s.runForecast(t.Context(), arima, history, cfg)
	require.NoError(t, err)
	assert.NotEmpty(t, fc.Points)
	// The result comes a moment before the slot is free again.
	assert.Eventually(t, func() bool { return len(s.forecastSlots) == 0 }, 5*time.Second, time.Millisecond, "every slot is released")
}
