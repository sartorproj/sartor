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
