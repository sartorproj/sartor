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

package metrics

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMarkGaps(t *testing.T) {
	// In points, v has a value, g is a gap and m is missing samples.
	for name, tt := range map[string]struct {
		points  string
		resumed map[int64]float64
		pods    []float64
	}{
		"between two runs":        {"gvvggvg", map[int64]float64{1: 0, 2: 1, 5: 0}, []float64{0, 1, 1, 0, 0, 1, 0}},
		"samples missing":         {"vmmvg", map[int64]float64{0: 0, 3: 2}, []float64{1, 2, 2, 1, 0}},
		"a new run after a hole":  {"vggv", map[int64]float64{0: 0, 3: 0}, []float64{1, 0, 0, 1}},
		"a sample without a rate": {"vmmv", map[int64]float64{0: 0, 2: 1, 3: 1}, []float64{1, 1, 1, 1}},
		"a single sample":         {"gg", map[int64]float64{1: 0}, []float64{0, 0}},
		"no points":               {"", nil, []float64{}},
	} {
		t.Run(name, func(t *testing.T) {
			s := UsageSeries{Points: []NullablePoint{}, PodCount: []TimeSeriesPoint{}}
			for i, kind := range tt.points {
				p, pods := NullablePoint{Timestamp: int64(i)}, 0.0
				if kind == 'v' {
					p.Value, pods = new(0.5), 1
				}
				s.Points = append(s.Points, p)
				s.PodCount = append(s.PodCount, TimeSeriesPoint{Timestamp: int64(i), Value: pods})
			}
			withoutPods := UsageSeries{Points: append([]NullablePoint{}, s.Points...)}
			s.MarkGaps(tt.resumed)
			got, pods := "", make([]float64, 0, len(s.Points))
			for i, p := range s.Points {
				switch {
				case p.Value != nil:
					got += "v"
				case p.Gap:
					got += "g"
				default:
					got += "m"
				}
				pods = append(pods, s.PodCount[i].Value)
			}
			assert.Equal(t, tt.points, got)
			assert.Equal(t, tt.pods, pods)

			withoutPods.MarkGaps(tt.resumed)
			assert.Equal(t, s.Points, withoutPods.Points)
			assert.Nil(t, withoutPods.PodCount)
		})
	}
}

// A gap is always longer than the threshold, and every time without samples that
// is a step longer than that is a gap, wherever it is between the steps.
func TestMarkLongGaps(t *testing.T) {
	const m = 60
	for step, windowName := range map[int64]string{15: "50m", 18: "1h", 108: "6h", 432: "24h", 3024: "168h", 13392: "744h"} {
		t.Run(windowName, func(t *testing.T) {
			threshold := int64(GapThreshold(time.Duration(step)*time.Second) / time.Second)
			require.GreaterOrEqual(t, threshold, max(15*m, step))
			for _, hole := range []int64{m, 5 * m, 14 * m, 15 * m, 15*m + step, threshold - 30, threshold, threshold + step, threshold + 3*step, 3 * threshold} {
				for offset := int64(0); offset < step; offset += max(step/20, 7) {
					first := 100*step + offset
					next := first + hole
					// lastSample is the last of the samples, 30 seconds apart, at a time.
					lastSample := func(at int64) int64 {
						switch {
						case at < first:
							return at - (at-first)%30 - 30
						case at < next:
							return first
						}
						return at - (at-next)%30
					}
					s, sampled := UsageSeries{Step: time.Duration(step) * time.Second}, map[int64]float64{}
					for ts := int64(0); ts <= next+2*threshold; ts += step {
						p := NullablePoint{Timestamp: ts}
						if ts-lastSample(ts) < 5*m {
							p.Value = new(0.5)
						}
						if ts-lastSample(ts) < threshold {
							sampled[ts] = 1
						}
						s.Points = append(s.Points, p)
					}
					s.MarkLongGaps(sampled)
					gaps := 0
					for _, p := range s.Points {
						if p.Gap {
							gaps++
							assert.Nil(t, p.Value)
							assert.True(t, first < p.Timestamp && p.Timestamp < next)
						}
					}
					if hole <= threshold {
						assert.Zero(t, gaps, "%d seconds from %d", hole, first)
					}
					if hole >= threshold+step {
						assert.NotZero(t, gaps, "%d seconds from %d", hole, first)
					}
				}
			}
		})
	}
}

func TestMarkLongGaps_Ends(t *testing.T) {
	series := func(points string) *UsageSeries {
		s := &UsageSeries{Step: 10 * time.Minute}
		for i, kind := range points {
			p := NullablePoint{Timestamp: int64(i) * 600}
			if kind == 'v' {
				p.Value = new(0.5)
			}
			s.Points = append(s.Points, p)
		}
		return s
	}
	gaps := func(s *UsageSeries) string {
		out := ""
		for _, p := range s.Points {
			out += map[bool]string{true: "g", false: "."}[p.Gap]
		}
		return out
	}
	s := series("..v..")
	first, last, ok := s.Missing()
	assert.True(t, ok)
	assert.Equal(t, []int64{0, 2400}, []int64{first.Unix(), last.Unix()})
	s.MarkLongGaps(map[int64]float64{600: 1, 1200: 1, 1800: 1})
	assert.Equal(t, "g..gg", gaps(s), "created and deleted")

	s = series("..v..")
	s.MarkLongGaps(map[int64]float64{0: 1, 600: 1, 1200: 1, 1800: 1, 2400: 1})
	assert.Equal(t, ".....", gaps(s), "samples shortly before the first step, and not long enough ago for the last")

	_, _, ok = series("vvv").Missing()
	assert.False(t, ok)
}

func TestRunSampling(t *testing.T) {
	for step, want := range map[time.Duration][2]time.Duration{
		15 * time.Second:    {15 * time.Second, time.Minute},
		432 * time.Second:   {15 * time.Second, time.Minute},
		3024 * time.Second:  {30 * time.Second, time.Minute},
		13392 * time.Second: {134 * time.Second, 134 * time.Second},
	} {
		every, recent := RunSampling(step)
		assert.Equal(t, want, [2]time.Duration{every, recent}, step)
	}
}
