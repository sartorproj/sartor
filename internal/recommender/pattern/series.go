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

package pattern

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/recommender/dsp"
	"github.com/sartorproj/sartor/internal/recommender/preprocessing"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
)

const (
	day  = 24 * time.Hour
	week = 7 * day

	// SampleInterval is the finest resolution that is judged, and the one
	// histories should have.
	SampleInterval = 5 * time.Minute
	// MaxWindow is the longest history that is useful: it covers a weekly
	// cycle four times.
	MaxWindow = 4 * week

	// Usage below these floors counts as the floor. A nearly idle container
	// is shaped by its health checks, and its ratios mean nothing.
	cpuFloor    = 0.01     // cores
	memoryFloor = 16 << 20 // bytes

	// minShare is the share of the workload's P99 usage of a resource below
	// which a container does not influence the pattern.
	minShare = 0.1
)

// Thresholds of the patterns, and how far beyond a threshold a value counts as
// a clear case (confidence 100, or 0 in the other direction).
const (
	minAutocorrelation, clearAutocorrelation = 0.5, 0.2
	minSwing, clearSwing                     = 1.5, 0.5
	minBurstRatio, clearBurstRatio           = 3, 1.5
	maxSteadyPeakRatio, clearPeakRatio       = 1.3, 0.15
	maxSteadyMaxRatio, clearMaxRatio         = 2, 0.5
	maxSteadyLevelChange, clearLevelChange   = 0.2, 0.1
	// maxBurstLevelChange is relative to the P99: usage whose level moved by
	// half of its peak changed for good, it did not burst.
	maxBurstLevelChange, clearBurstLevelChange = 0.5, 0.25
	// noPeriodMargin applies when no distinct period is found, however high
	// the autocorrelation is: slowly changing usage resembles itself too.
	noPeriodMargin = -0.75
)

// usageSeries is the prepared usage of one resource of a container.
type usageSeries struct {
	container, resource string
	interval            time.Duration
	samples             int

	// period is a day or a week when the usage may repeat; autocorrelation
	// and swing (the high to low ratio of a typical cycle) belong to it.
	// distinct tells whether it stands out from slow changes.
	period                 time.Duration
	autocorrelation, swing float64
	distinct               bool

	median, p99, max float64
	// first and last are the medians of the first and last quarter.
	first, last float64
}

// significantSeries prepares the series that shape the workload. problems lists
// the usage that could not be judged; it is not empty when series is.
func significantSeries(containers []Container) (series []*usageSeries, problems []string) {
	if len(containers) == 0 {
		return nil, []string{"there are no containers"}
	}
	for _, r := range []struct {
		name    string
		floor   float64
		history func(Container) []prometheus.TimeSeriesPoint
	}{
		{scaling.ResourceCPU, cpuFloor, func(c Container) []prometheus.TimeSeriesPoint { return c.CPU }},
		{scaling.ResourceMemory, memoryFloor, func(c Container) []prometheus.TimeSeriesPoint { return c.Memory }},
	} {
		var candidates []*usageSeries
		total := 0.0
		for _, c := range containers {
			s := &usageSeries{container: c.Name, resource: r.name}
			if err := s.prepare(r.history(c), r.floor); err != nil {
				problems = append(problems, fmt.Sprintf("%s: %v", s.name(), err))
				continue
			}
			candidates = append(candidates, s)
			total += s.p99
		}
		for _, s := range candidates {
			if s.p99 >= minShare*total {
				series = append(series, s)
			}
		}
	}
	return series, problems
}

// prepare measures the shape of history. An error means it cannot be judged.
func (s *usageSeries) prepare(history []prometheus.TimeSeriesPoint, floor float64) error {
	if len(history) == 0 {
		return errors.New("no history")
	}
	values, _, interval, err := preprocessing.RegularSeries(history, SampleInterval, prometheus.MaxHistoryPoints+1)
	if err != nil {
		return err
	}
	s.interval, s.samples = interval, len(values)
	if s.span() < minHistory {
		return fmt.Errorf("history too short: %.0f hours, need %.0f", s.span().Hours(), minHistory.Hours())
	}
	for i, v := range values {
		values[i] = math.Max(v, floor)
	}
	s.findCycle(values)

	quarter := len(values) / 4
	s.first, s.last = median(values[:quarter]), median(values[len(values)-quarter:])
	sorted := slices.Sorted(slices.Values(values))
	s.median, s.p99, s.max = quantile(sorted, 0.5), quantile(sorted, 0.99), sorted[len(sorted)-1]
	return nil
}

// findCycle looks for a daily or weekly cycle. A shorter period also repeats
// daily when it divides a day; the swing tells whether days have a shape.
func (s *usageSeries) findCycle(values []float64) {
	if s.span() < dsp.MinCycles*day {
		return
	}
	period, _ := dsp.DetectPeriod(values, s.interval)
	s.period = day
	if period == week {
		s.period = week
	}
	s.distinct = period == week || (period > 0 && day%period == 0)
	lag := int(math.Round(float64(s.period) / float64(s.interval)))
	s.autocorrelation = dsp.Autocorrelation(values, lag)
	s.swing = swing(values, lag, max(1, int(time.Hour/s.interval)))
}

// swing returns the ratio of the highest to the lowest hour of a typical
// cycle. The typical cycle is the median over all cycles at each position, so
// a peak that happened once does not count.
func swing(values []float64, cycle, hour int) float64 {
	typical := make([]float64, cycle)
	position := make([]float64, 0, len(values)/cycle+1)
	for i := range typical {
		position = position[:0]
		for j := i; j < len(values); j += cycle {
			position = append(position, values[j])
		}
		typical[i] = median(position)
	}
	low, high := math.Inf(1), 0.0
	for i := range typical {
		sum := 0.0
		for j := range hour {
			sum += typical[(i+j)%cycle]
		}
		low, high = math.Min(low, sum), math.Max(high, sum)
	}
	return high / low
}

func (s *usageSeries) span() time.Duration { return time.Duration(s.samples) * s.interval }

func (s *usageSeries) peakRatio() float64 { return s.p99 / s.median }

func (s *usageSeries) maxRatio() float64 { return s.max / s.median }

// levelChange is how far the usage moved for good, relative to its median.
func (s *usageSeries) levelChange() float64 { return (s.last - s.first) / s.median }

func (s *usageSeries) name() string {
	return fmt.Sprintf("%s usage of container %s", resourceName(s.resource), s.container)
}

// The margins say how clearly a series matches a pattern: 0 at a threshold, 1
// or more for a clear match, negative for no match. The condition that fails
// the most decides.

func (s *usageSeries) seasonalMargin() float64 {
	if s.period == 0 {
		return -1
	}
	margin := math.Min(
		(s.autocorrelation-minAutocorrelation)/clearAutocorrelation,
		(s.swing-minSwing)/clearSwing)
	if !s.distinct {
		margin = math.Min(margin, noPeriodMargin)
	}
	return margin
}

func (s *usageSeries) burstyMargin() float64 {
	return math.Min(
		(s.peakRatio()-minBurstRatio)/clearBurstRatio,
		(maxBurstLevelChange-math.Abs(s.last-s.first)/s.p99)/clearBurstLevelChange)
}

func (s *usageSeries) steadyMargin() float64 {
	return min(
		(maxSteadyPeakRatio-s.peakRatio())/clearPeakRatio,
		(maxSteadyMaxRatio-s.maxRatio())/clearMaxRatio,
		(maxSteadyLevelChange-math.Abs(s.levelChange()))/clearLevelChange)
}

func median(values []float64) float64 {
	return quantile(slices.Sorted(slices.Values(values)), 0.5)
}

// quantile interpolates between samples, like PromQL's quantile_over_time.
func quantile(sorted []float64, q float64) float64 {
	rank := q * float64(len(sorted)-1)
	lower := int(rank)
	upper := min(lower+1, len(sorted)-1)
	return sorted[lower] + (rank-float64(lower))*(sorted[upper]-sorted[lower])
}

func resourceName(resource string) string {
	if resource == scaling.ResourceCPU {
		return "CPU"
	}
	return resource
}
