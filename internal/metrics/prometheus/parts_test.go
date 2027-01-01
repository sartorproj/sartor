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

package prometheus

import (
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/sartorproj/sartor/internal/metrics"
)

var rangeRE = regexp.MustCompile(`\[(\w+)(?::\w+)?\]`)

func longestRange(t *testing.T, query string) (longest time.Duration) {
	for _, m := range rangeRE.FindAllStringSubmatch(query, -1) {
		d, err := model.ParseDuration(m[1])
		require.NoError(t, err)
		longest = max(longest, time.Duration(d))
	}
	return longest
}

// What is read in parts is never lower than over the whole window, also for a workload that
// is down most of the time.
func TestPartsAreNeverLower(t *testing.T) {
	for name, tt := range map[string]struct{ every, up, peak time.Duration }{
		"always up":             {24 * h, 24 * h, 75 * m},
		"up in working hours":   {24 * h, 9 * h, 25 * m},
		"up for an hour":        {24 * h, h, 5 * m},
		"up for a few minutes":  {6 * h, 20 * m, 5 * m},
		"a peak in each hour":   {h, 40 * m, 5 * m},
		"a part without a peak": {48 * h, 30 * h, 2 * h},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSimulation(t)
			s.now = 48 * h
			w := Workload{Kind: "StatefulSet", Name: "db"}
			for pod := range 2 {
				for start := time.Duration(0); start < s.now; start += tt.every {
					s.add(fmt.Sprintf(`container_memory_working_set_bytes{namespace="apps",pod="db-%d",container="app"}`, pod), start+m, start+tt.up, func(age time.Duration) float64 {
						if age < tt.peak {
							return float64(1000 * (pod + 1))
						}
						return 300 + age.Minutes()/10
					})
				}
			}
			read := func(longest time.Duration) (metrics.ContainerMetrics, float64, metrics.UsageStats) {
				s.longest = longest
				c := s.client(Config{})
				got, err := c.GetContainerMetrics(t.Context(), "apps", w, 48*h)
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, longest > 0, got[0].InParts)
				peak, err := c.GetPeakPodMemory(t.Context(), "apps", w, 48*h, 90)
				require.NoError(t, err)
				signals, err := c.GetScalingSignals(t.Context(), "apps", w, 48*h)
				require.NoError(t, err)
				return got[0], peak["app"].AsApproximateFloat64(), signals.Containers["app"].Memory
			}
			whole, wholePeak, wholeSignals := read(0)
			for _, longest := range []time.Duration{24 * h, 3 * h} {
				parts, peak, signals := read(longest)
				assert.GreaterOrEqual(t, parts.P95Memory.Value(), whole.P95Memory.Value(), longest)
				assert.GreaterOrEqual(t, parts.P99Memory.Value(), whole.P99Memory.Value(), longest)
				assert.GreaterOrEqual(t, peak, wholePeak, longest)
				assert.GreaterOrEqual(t, *signals.P50, *wholeSignals.P50, longest)
				assert.GreaterOrEqual(t, *signals.TotalMedian, *wholeSignals.TotalMedian, longest)
				assert.InDelta(t, *wholeSignals.Max, *signals.Max, 0, longest)
			}
		})
	}
}

// Throttling and the cpu limit are the same in parts, which their averages are not.
func TestSafetySignals_ThrottlingInParts(t *testing.T) {
	s := newSimulation(t)
	s.now = 12 * h
	const id = `namespace="apps",pod="db-0",container="app"`
	s.add(`container_cpu_cfs_periods_total{`+id+`}`, 0, 13*h, func(age time.Duration) float64 { return age.Seconds() * 10 })
	s.add(`container_cpu_cfs_throttled_periods_total{`+id+`}`, 0, 13*h, func(age time.Duration) float64 { return max(0, age-9*h).Seconds() * 8 })
	s.add(`kube_pod_container_resource_limits{`+id+`,resource="cpu"}`, 0, 13*h, func(age time.Duration) float64 {
		if age > 10*h {
			return 4
		}
		return 1
	})
	s.add(`kube_pod_container_resource_requests{`+id+`,resource="cpu"}`, 0, 13*h, func(time.Duration) float64 { return 1 })
	s.add(`kube_pod_container_status_restarts_total{`+id+`,uid="a"}`, 0, 13*h, func(time.Duration) float64 { return 0 })
	read := func(longest time.Duration) metrics.SafetySignals {
		s.longest = longest
		got, err := s.client(Config{}).GetSafetySignals(t.Context(), "apps", Workload{Kind: "StatefulSet", Name: "db"}, 8*h)
		require.NoError(t, err)
		return got["app"]
	}
	whole, parts := read(0), read(90*m)
	assert.InDelta(t, 30, *whole.ThrottledPercent, 2)
	assert.InDelta(t, *whole.ThrottledPercent, *parts.ThrottledPercent, 1e-6)
	assert.InDelta(t, *whole.CPULimit, *parts.CPULimit, 1e-6)
	assert.Equal(t, whole.OldestSample, parts.OldestSample)
	assert.Equal(t, ptr.To[int32](0), parts.OOMKills)

	s.longest = 30 * m
	_, err := s.client(Config{}).GetSafetySignals(t.Context(), "apps", Workload{Kind: "StatefulSet", Name: "db"}, 8*h)
	var tooLarge *metrics.TooLargeError
	require.ErrorAs(t, err, &tooLarge)
	assert.Less(t, len(err.Error()), 200)
}
