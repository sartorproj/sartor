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
	"math"
	"math/rand"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

const (
	perHour = 12
	perDay  = 24 * perHour
	// start is a Monday at midnight UTC.
	start = 1764547200
)

// history samples usage every 5 minutes.
func history(days float64, usage func(i int) float64) []prometheus.TimeSeriesPoint {
	points := make([]prometheus.TimeSeriesPoint, int(days*perDay))
	for i := range points {
		points[i] = prometheus.TimeSeriesPoint{
			Timestamp: start + int64(i)*int64(SampleInterval/time.Second),
			Value:     math.Max(usage(i), 0),
		}
	}
	return points
}

func hourOfDay(i int) float64 { return float64(i%perDay) / perHour }

func isWeekday(i int) bool { return (i/perDay)%7 < 5 }

func sine(i int) float64 { return math.Sin(2 * math.Pi * float64(i) / perDay) }

// scenario generates usage around one core with random parameters.
type scenario struct {
	name string
	want Pattern
	// usage returns a new random series of n samples. Sample 0 of days with a
	// shape is Monday at midnight; the test shifts it to any time of the week.
	usage func(r *rand.Rand, n int) func(i int) float64
}

func between(r *rand.Rand, low, high float64) float64 { return low + (high-low)*r.Float64() }

// bursts returns how many times the base usage is multiplied at each sample.
func bursts(r *rand.Rand, n int, perDayCount float64, minSamples, maxSamples int, low, high float64) []float64 {
	factor := make([]float64, n)
	for i := range factor {
		factor[i] = 1
	}
	for range int(perDayCount * float64(n) / perDay) {
		at, height := r.Intn(n), between(r, low, high)
		for j := at; j < min(n, at+minSamples+r.Intn(maxSamples-minSamples+1)); j++ {
			factor[j] = height
		}
	}
	return factor
}

var scenarios = []scenario{
	{"daily wave", Seasonal, func(r *rand.Rand, _ int) func(int) float64 {
		amplitude, noise := between(r, 0.35, 0.8), between(r, 0.02, 0.15)
		return func(i int) float64 { return 1 + amplitude*sine(i) + noise*r.NormFloat64() }
	}},
	{"daily wave with growth", Seasonal, func(r *rand.Rand, n int) func(int) float64 {
		amplitude, growth := between(r, 0.4, 0.8), between(r, 0.1, 0.5)
		return func(i int) float64 {
			return (1 + growth*float64(i)/float64(n)) * (1 + amplitude*sine(i) + 0.08*r.NormFloat64())
		}
	}},
	{"two peaks a day", Seasonal, func(r *rand.Rand, _ int) func(int) float64 {
		morning, evening := between(r, 1, 3), between(r, 1, 3)
		return func(i int) float64 {
			bump := func(hour float64) float64 { return math.Exp(-math.Pow((hourOfDay(i)-hour)/1.5, 2)) }
			return 1 + morning*bump(9) + evening*bump(19) + 0.15*r.NormFloat64()
		}
	}},
	{"nightly batch job", Seasonal, func(r *rand.Rand, _ int) func(int) float64 {
		height, samples, noise := between(r, 3, 10), 6+r.Intn(18), between(r, 0.02, 0.1)
		return func(i int) float64 {
			v := 1 + noise*r.NormFloat64()
			if i%perDay < samples {
				v += height
			}
			return v
		}
	}},
	{"office hours", Seasonal, func(r *rand.Rand, _ int) func(int) float64 {
		height, noise := between(r, 1, 6), between(r, 0.02, 0.15)
		return func(i int) float64 {
			v := 1.0
			if hour := hourOfDay(i); isWeekday(i) && hour >= 9 && hour < 17 {
				v += height
			}
			return v * (1 + noise*r.NormFloat64())
		}
	}},
	{"quieter weekends", Seasonal, func(r *rand.Rand, _ int) func(int) float64 {
		amplitude, weekend := between(r, 0.4, 0.8), between(r, 0.5, 0.8)
		return func(i int) float64 {
			v := 1 + amplitude*sine(i) + 0.08*r.NormFloat64()
			if !isWeekday(i) {
				v *= weekend
			}
			return v
		}
	}},

	{"noisy daily wave", Seasonal, func(r *rand.Rand, _ int) func(int) float64 {
		amplitude, noise := between(r, 0.4, 0.8), between(r, 0.15, 0.35)
		return func(i int) float64 { return 1 + amplitude*sine(i) + noise*r.NormFloat64() }
	}},
	{"daily wave with drifting noise", Seasonal, func(r *rand.Rand, _ int) func(int) float64 {
		amplitude, level := between(r, 0.4, 0.8), 0.0
		return func(i int) float64 {
			level = 0.98*level + 0.04*r.NormFloat64()
			return 1.2 + amplitude*sine(i) + level
		}
	}},
	{"random bursts", Bursty, func(r *rand.Rand, n int) func(int) float64 {
		factor, noise := bursts(r, n, between(r, 6, 15), 1, 4, 4, 12), between(r, 0.02, 0.15)
		return func(i int) float64 { return factor[i] * (1 + noise*r.NormFloat64()) }
	}},
	{"heavy-tailed requests", Bursty, func(r *rand.Rand, _ int) func(int) float64 {
		sigma := between(r, 0.65, 1.2)
		return func(int) float64 { return math.Exp(sigma * r.NormFloat64()) }
	}},
	{"hourly job", Bursty, func(r *rand.Rand, _ int) func(int) float64 {
		height, noise := between(r, 4, 10), between(r, 0.02, 0.1)
		return func(i int) float64 {
			v := 1 + noise*r.NormFloat64()
			if i%perHour == 0 {
				v += height
			}
			return v
		}
	}},

	{"constant with noise", Steady, func(r *rand.Rand, _ int) func(int) float64 {
		noise := between(r, 0, 0.08)
		return func(int) float64 { return 1 + noise*r.NormFloat64() }
	}},
	{"small slow changes", Steady, func(r *rand.Rand, _ int) func(int) float64 {
		level, step := 0.0, between(r, 0.002, 0.006)
		return func(int) float64 {
			level = 0.99*level + step*r.NormFloat64()
			return 1 + level
		}
	}},
	{"small daily wave", Steady, func(r *rand.Rand, _ int) func(int) float64 {
		amplitude := between(r, 0.02, 0.12)
		return func(i int) float64 { return 1 + amplitude*sine(i) + 0.02*r.NormFloat64() }
	}},

	{"strong noise", Irregular, func(r *rand.Rand, _ int) func(int) float64 {
		noise := between(r, 0.2, 0.45)
		return func(int) float64 { return 1 + noise*r.NormFloat64() }
	}},
	{"large slow changes", Irregular, func(r *rand.Rand, _ int) func(int) float64 {
		level, step := 0.0, between(r, 0.035, 0.055)
		return func(int) float64 {
			level = 0.99*level + step*r.NormFloat64()
			return 1.5 + level
		}
	}},
	{"random walk", Irregular, func(r *rand.Rand, _ int) func(int) float64 {
		level := 5.0
		return func(int) float64 {
			level = math.Abs(level + 0.1*r.NormFloat64())
			return 1 + level
		}
	}},
	{"growth", Irregular, func(r *rand.Rand, n int) func(int) float64 {
		growth := between(r, 0.5, 3)
		return func(i int) float64 { return 1 + growth*float64(i)/float64(n) + 0.03*r.NormFloat64() }
	}},
	{"new level", Irregular, func(r *rand.Rand, n int) func(int) float64 {
		factor, at := between(r, 1.6, 5), int(between(r, 0.3, 0.8)*float64(n))
		return func(i int) float64 {
			v := 1 + 0.05*r.NormFloat64()
			if i >= at {
				v *= factor
			}
			return v
		}
	}},
	{"rare high peaks", Irregular, func(r *rand.Rand, n int) func(int) float64 {
		factor := bursts(r, n, 1, 1, 2, 4, 10)
		return func(i int) float64 { return factor[i] * (1 + 0.03*r.NormFloat64()) }
	}},
}

// random returns days of random usage of s. Usage with a weekly rhythm starts
// at a random time of the week, like an analysis window does.
func (s scenario) random(seed int64, days int) []prometheus.TimeSeriesPoint {
	r := rand.New(rand.NewSource(seed))
	usage, shift := s.usage(r, days*perDay), 0
	if s.want == Seasonal {
		shift = r.Intn(7 * perDay)
	}
	return history(float64(days), func(i int) float64 { return usage(i + shift) })
}

func TestCalibration(t *testing.T) {
	const runs = 10
	windows := []int{7, 28}
	confident, wrongAndConfident := 0, 0
	for _, s := range scenarios {
		patterns := map[Pattern]int{}
		for _, days := range windows {
			for seed := range int64(runs) {
				got := Classify(Input{Containers: []Container{healthy("app", s.random(seed, days), constant(days, 512<<20))}})
				patterns[got.Pattern]++
				if got.Confidence >= 80 {
					confident++
					if got.Pattern != s.want {
						wrongAndConfident++
						t.Logf("%s, %d days, seed %d: %s with confidence %d: %s", s.name, days, seed, got.Pattern, got.Confidence, got.Reason)
					}
				}
			}
		}
		if share := float64(patterns[s.want]) / float64(runs*len(windows)); share < 0.9 {
			t.Errorf("%s: %.0f%% are %s, want at least 90%%: %v", s.name, 100*share, s.want, patterns)
		}
	}
	// 80 is the default confidence from which a profile is applied without
	// asking: such results must be right, and must not be rare.
	total := len(scenarios) * len(windows) * runs
	if wrongAndConfident*100 > confident {
		t.Errorf("%d of %d results with a confidence of at least 80 are wrong, want at most 1%%", wrongAndConfident, confident)
	}
	if confident*10 < total*8 {
		t.Errorf("%d of %d results have a confidence of at least 80, want at least 80%%", confident, total)
	}
}

// TestProfiles_NextDay sizes a container from 7 days of usage with the profile
// of its pattern, and checks the values against the day after.
func TestProfiles_NextDay(t *testing.T) {
	const runs, days = 20, 7
	strategies := map[string]strategy.Strategy{
		strategy.StrategyNamePercentile: strategy.NewPercentileStrategy(),
		strategy.StrategyNameDSP:        strategy.NewDSPStrategy(0),
		strategy.StrategyNameARIMA:      strategy.NewARIMAStrategy(0),
	}
	// size returns the average request and limit, and the percentage of the
	// next day's samples above them.
	size := func(s scenario, p Profile) (request, limit, aboveRequest, aboveLimit float64) {
		for seed := range int64(runs) {
			usage := s.random(seed, days+1)
			past, next := usage[:days*perDay], usage[days*perDay:]
			values := make([]float64, len(past))
			for i := range past {
				values[i] = past[i].Value
			}
			slices.Sort(values)
			cores := func(q float64) *resource.Quantity {
				return resource.NewMilliQuantity(int64(1000*quantile(values, q)), resource.DecimalSI)
			}
			recs, err := strategies[p.Strategy].Calculate(t.Context(),
				[]prometheus.ContainerMetrics{{ContainerName: "app", P95CPU: cores(0.95), P99CPU: cores(0.99), CPUHistory: past}},
				nil, strategy.StrategyConfig{Parameters: p.Parameters})
			if err != nil {
				t.Fatal(err)
			}
			req, lim := recs[0].Requests.CPU.AsApproximateFloat64(), recs[0].Limits.CPU.AsApproximateFloat64()
			request, limit = request+req/runs, limit+lim/runs
			for _, point := range next {
				if point.Value > req {
					aboveRequest += 100.0 / float64(runs*len(next))
				}
				if point.Value > lim {
					aboveLimit += 100.0 / float64(runs*len(next))
				}
			}
		}
		return request, limit, aboveRequest, aboveLimit
	}
	arima := Profile{Strategy: strategy.StrategyNameARIMA}
	for _, s := range scenarios {
		request, limit, aboveRequest, aboveLimit := size(s, s.want.Profile())
		t.Logf("%-31s %-9s request %.2f (exceeded %.2f%%), limit %.2f (exceeded %.2f%%)", s.name, s.want, request, aboveRequest, limit, aboveLimit)
		// Usage that wanders off or rarely peaks cannot be foreseen from
		// percentiles.
		if s.want != Irregular && (aboveRequest > 5 || aboveLimit > 0.5) {
			t.Errorf("%s: the %s profile is exceeded too often: request %.2f%%, limit %.2f%%", s.name, s.want, aboveRequest, aboveLimit)
		}
		if s.want == Seasonal {
			arimaRequest, arimaLimit, _, arimaAboveLimit := size(s, arima)
			// Averages over this few runs differ by a few percent by chance.
			if request > 1.05*arimaRequest || limit > 1.05*arimaLimit || aboveLimit > arimaAboveLimit+0.05 {
				t.Errorf("%s: arima fits better: request %.2f, limit %.2f (exceeded %.2f%%)", s.name, arimaRequest, arimaLimit, arimaAboveLimit)
			}
		}
	}
}
