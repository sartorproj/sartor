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
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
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

// TestForecast has usage with a daily cycle, and memory of the same shape times 512 MiB.
func TestForecast(t *testing.T) {
	daily := func(i int) (float64, bool) {
		return 1 + 0.5*math.Sin(2*math.Pi*float64(i)/288) + 0.05*math.Sin(float64(i*i)), true
	}
	always := func(v float64) func(int) (float64, bool) { return func(int) (float64, bool) { return v, true } }
	forecast := func(t *testing.T, resource string, window, horizon time.Duration, usage func(int) (float64, bool)) *ForecastResponse {
		t.Helper()
		source := &metricstest.Source{GetContainerHistoryFunc: func(_ context.Context, _ string, _ metrics.Workload, window, step time.Duration) (map[string]metrics.ContainerHistory, error) {
			var h metrics.ContainerHistory
			for i := range int(window/step) + 1 {
				if v, ok := usage(i); ok {
					at := 1767606600 + int64(i)*int64(step/time.Second)
					h.CPU = append(h.CPU, metrics.TimeSeriesPoint{Timestamp: at, Value: v})
					h.Memory = append(h.Memory, metrics.TimeSeriesPoint{Timestamp: at, Value: v * 512 * bytesPerMiB})
				}
			}
			return map[string]metrics.ContainerHistory{"app": h}, nil
		}}
		cfg, err := strategy.NewForecastConfig(horizon, 0.95, nil)
		require.NoError(t, err)
		got, err := New(Options{}).Forecast(t.Context(), ContainerQuery{
			Namespace: "apps", ContainerName: "app", ResourceType: resource, Window: window, Source: source,
		}, cfg, horizon, 0.95)
		require.NoError(t, err)
		return got
	}
	const week, day = 7 * 24 * time.Hour, 24 * time.Hour
	points := func(t *testing.T, got *ForecastResponse) {
		t.Helper()
		require.Empty(t, got.FallbackReason)
		require.Len(t, got.Forecast, 96)
		assert.Equal(t, "15m0s", got.SampleInterval)
		last := got.History[len(got.History)-1].Timestamp
		for i, p := range got.Forecast {
			assert.True(t, 0 <= p.Lower && p.Lower <= p.Value && p.Value <= p.Upper, "point %d: %+v", i, p)
			assert.Equal(t, last+int64(i+1)*900, p.Timestamp)
		}
	}

	t.Run("units", func(t *testing.T) {
		cpu, memory := forecast(t, "cpu", week, day, daily), forecast(t, "memory", week, day, daily)
		points(t, cpu)
		points(t, memory)
		assert.Equal(t, cpu.Model, memory.Model)
		assert.InDelta(t, 1, cpu.History[0].Value, 0.2, "cores")
		assert.InDelta(t, cpu.History[0].Value*512, memory.History[0].Value, 1e-6, "MiB")
		assert.InEpsilon(t, cpu.Forecast[0].Upper*512, memory.Forecast[0].Upper, 1e-3)
	})
	t.Run("invalid samples are left out", func(t *testing.T) {
		got := forecast(t, "cpu", week, day, func(i int) (float64, bool) {
			switch {
			case i%10 == 5:
				return math.NaN(), true
			case i%97 == 1:
				return math.Inf(1), true
			case i%101 == 1:
				return -5, true
			}
			return daily(i)
		})
		points(t, got)
		for _, p := range got.History {
			assert.False(t, math.IsNaN(p.Value) || math.IsInf(p.Value, 0) || p.Value < 0, "%+v", p)
		}
	})
	for name, tt := range map[string]struct {
		window  time.Duration
		usage   func(int) (float64, bool)
		reason  string
		history int
	}{
		"no history":    {week, func(int) (float64, bool) { return 0, false }, "no usage history", 0},
		"constant":      {week, always(0.25), "usage history is constant", 2017},
		"all zero":      {week, always(0), "usage history is constant", 2017},
		"only NaN":      {week, always(math.NaN()), "0 valid samples", 0},
		"only negative": {week, always(-1), "0 valid samples", 0},
		"infinite":      {week, always(math.Inf(1)), "0 valid samples", 0},
		"short":         {time.Hour, daily, "history too short: 13 valid samples", 13},
		"gaps": {week, func(i int) (float64, bool) {
			v, _ := daily(i)
			return v, i <= 300 || i >= 1500
		}, "too many gaps", 2017 - 1199},
	} {
		t.Run(name, func(t *testing.T) {
			for _, resource := range []string{"cpu", "memory"} {
				got := forecast(t, resource, tt.window, min(tt.window, day), tt.usage)
				assert.Contains(t, got.FallbackReason, tt.reason)
				assert.NotNil(t, got.Forecast)
				assert.Empty(t, got.Forecast)
				assert.Empty(t, got.Model)
				assert.Equal(t, "5m0s", got.SampleInterval)
				assert.Len(t, got.History, tt.history)
			}
		})
	}
}

func TestForecast_Fails(t *testing.T) {
	source := &metricstest.Source{}
	cfg, err := strategy.NewForecastConfig(time.Hour, 0.95, nil)
	require.NoError(t, err)
	s := New(Options{ForecastTimeout: 20 * time.Millisecond})
	forecast := func(ctx context.Context, window time.Duration) error {
		_, err := s.Forecast(ctx, ContainerQuery{ContainerName: "app", ResourceType: "cpu", Window: window, Source: source}, cfg, time.Hour, 0.95)
		return err
	}
	var invalid *InvalidError
	require.ErrorAs(t, forecast(t.Context(), time.Minute), &invalid)

	source.GetContainerHistoryFunc = func(context.Context, string, metrics.Workload, time.Duration, time.Duration) (map[string]metrics.ContainerHistory, error) {
		return nil, errors.New("refused")
	}
	err = forecast(t.Context(), time.Hour)
	require.ErrorContains(t, err, "refused")
	var timeout *TimeoutError
	require.NotErrorAs(t, err, &timeout)

	source.GetContainerHistoryFunc = func(ctx context.Context, _ string, _ metrics.Workload, _, _ time.Duration) (map[string]metrics.ContainerHistory, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	err = forecast(t.Context(), time.Hour)
	require.ErrorAs(t, err, &timeout)
	require.ErrorContains(t, err, "deadline exceeded")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	err = forecast(canceled, time.Hour)
	require.ErrorAs(t, err, &timeout)
	require.ErrorContains(t, err, "context canceled")
}
