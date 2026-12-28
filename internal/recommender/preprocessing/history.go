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
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

const (
	// MinSamples is the shortest series RegularSeries returns.
	MinSamples = 48
	// maxGapRatio is the largest share of missing samples that is
	// interpolated before the history is considered unusable.
	maxGapRatio = 0.2
)

// RegularSeries turns raw history into a regular series of at most
// maxSamples values. Samples that are not finite or negative are dropped,
// samples are aggregated with max into buckets of a common interval of at
// least sampleInterval (preserving peaks), and short gaps are filled by
// linear interpolation. It returns the values, the timestamp of the first
// bucket and the interval. An error means the history is unusable.
func RegularSeries(history []prometheus.TimeSeriesPoint, sampleInterval time.Duration, maxSamples int) ([]float64, int64, time.Duration, error) {
	points := make([]prometheus.TimeSeriesPoint, 0, len(history))
	for _, p := range history {
		if !math.IsNaN(p.Value) && !math.IsInf(p.Value, 0) && p.Value >= 0 {
			points = append(points, p)
		}
	}
	if len(points) < MinSamples {
		return nil, 0, 0, fmt.Errorf("history too short: %d valid samples, need %d", len(points), MinSamples)
	}
	sort.SliceStable(points, func(i, j int) bool { return points[i].Timestamp < points[j].Timestamp })

	diffs := make([]int64, 0, len(points)-1)
	for i := 1; i < len(points); i++ {
		if d := points[i].Timestamp - points[i-1].Timestamp; d > 0 {
			diffs = append(diffs, d)
		}
	}
	if len(diffs) == 0 {
		return nil, 0, 0, errors.New("history too short: all samples share one timestamp")
	}
	sort.Slice(diffs, func(i, j int) bool { return diffs[i] < diffs[j] })
	base := max(int64(sampleInterval/time.Second), diffs[len(diffs)/2], 1)

	first, last := points[0].Timestamp, points[len(points)-1].Timestamp
	if last-first <= 0 {
		return nil, 0, 0, errors.New("history timestamps are out of range")
	}
	factor := max((last-first)/base/int64(maxSamples)+1, 1)
	// Prefer an interval that divides a day so seasonal periods are whole.
	daySeconds := int64(24 * time.Hour / time.Second)
	for f := factor; f <= 2*factor && base*f <= daySeconds; f++ {
		if daySeconds%(base*f) == 0 {
			factor = f
			break
		}
	}
	interval := base * factor

	n := int((last-first)/interval) + 1
	values := make([]float64, n)
	filled := make([]bool, n)
	for _, p := range points {
		i := int((p.Timestamp - first) / interval)
		if !filled[i] || p.Value > values[i] {
			values[i] = p.Value
		}
		filled[i] = true
	}
	if n < MinSamples {
		return nil, 0, 0, fmt.Errorf("history too short: %d samples at %s, need %d", n, time.Duration(interval)*time.Second, MinSamples)
	}

	missing := 0
	for _, ok := range filled {
		if !ok {
			missing++
		}
	}
	if ratio := float64(missing) / float64(n); ratio > maxGapRatio {
		return nil, 0, 0, fmt.Errorf("history has too many gaps: %.0f%% of samples missing", ratio*100)
	}
	interpolateGaps(values, filled)
	return values, first, time.Duration(interval) * time.Second, nil
}

// interpolateGaps fills unfilled values linearly between their filled
// neighbours. The first and last values must be filled.
func interpolateGaps(values []float64, filled []bool) {
	prev := 0
	for i := 1; i < len(values); i++ {
		if !filled[i] {
			continue
		}
		for j := prev + 1; j < i; j++ {
			frac := float64(j-prev) / float64(i-prev)
			values[j] = values[prev] + frac*(values[i]-values[prev])
		}
		prev = i
	}
}
