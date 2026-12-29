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

package preprocessing

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

const testStart = int64(1_700_000_000)

// history returns n samples taken every 5 minutes.
func history(n int, f func(i int) float64) []prometheus.TimeSeriesPoint {
	points := make([]prometheus.TimeSeriesPoint, n)
	for i := range points {
		points[i] = prometheus.TimeSeriesPoint{Timestamp: testStart + int64(i)*300, Value: f(i)}
	}
	return points
}

func TestRegularSeries(t *testing.T) {
	values, start, interval, err := RegularSeries(history(30*288, func(i int) float64 { return float64(i) }), 5*time.Minute, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(values) > 1000 || interval != 45*time.Minute || start != testStart || int64(24*time.Hour)%int64(interval) != 0 {
		t.Errorf("len %d interval %s start %d", len(values), interval, start)
	}
	if values[0] != 8 || values[1] != 17 {
		t.Errorf("buckets keep the max sample: %v", values[:2])
	}

	gaps := history(60, func(i int) float64 { return float64(i) })
	gaps = append(gaps[:10], gaps[13:]...)
	values, _, interval, err = RegularSeries(gaps, 5*time.Minute, 1000)
	if err != nil || interval != 5*time.Minute || len(values) != 60 {
		t.Fatalf("len %d interval %s err %v", len(values), interval, err)
	}
	for i := 9; i <= 13; i++ {
		if values[i] != float64(i) {
			t.Errorf("values[%d] = %v, want linear interpolation %d", i, values[i], i)
		}
	}

	hourly := make([]prometheus.TimeSeriesPoint, 200)
	for i := range hourly {
		hourly[i] = prometheus.TimeSeriesPoint{Timestamp: testStart + int64(i)*3600, Value: float64(i % 24)}
	}
	if _, _, interval, err = RegularSeries(hourly, 5*time.Minute, 1000); err != nil || interval != time.Hour {
		t.Errorf("coarser history keeps its resolution: %s %v", interval, err)
	}

	same := make([]prometheus.TimeSeriesPoint, 60)
	if _, _, _, err = RegularSeries(same, 5*time.Minute, 1000); err == nil || !strings.Contains(err.Error(), "one timestamp") {
		t.Errorf("err = %v", err)
	}

	stale := append([]prometheus.TimeSeriesPoint{{Timestamp: 0, Value: 1}}, history(100, func(int) float64 { return 1 })...)
	if _, _, _, err = RegularSeries(stale, 5*time.Minute, 1000); err == nil || !strings.Contains(err.Error(), "gaps") {
		t.Errorf("a single stale sample leaves the buckets empty: %v", err)
	}

	extreme := history(100, func(int) float64 { return 1 })
	extreme[0].Timestamp, extreme[99].Timestamp = math.MinInt64, math.MaxInt64
	if _, _, _, err = RegularSeries(extreme, 5*time.Minute, 1000); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Errorf("err = %v", err)
	}
}
