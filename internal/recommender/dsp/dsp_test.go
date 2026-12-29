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

package dsp

import (
	"math"
	"math/rand"
	"testing"
	"time"
)

const (
	step   = 5 * time.Minute
	perDay = 288
	day    = 24 * time.Hour
	week   = 7 * day
)

func series(n int, seed int64, f func(i int, r *rand.Rand) float64) []float64 {
	r := rand.New(rand.NewSource(seed))
	values := make([]float64, n)
	for i := range values {
		values[i] = f(i, r)
	}
	return values
}

func dailySine(i int) float64 { return math.Sin(2 * math.Pi * float64(i) / perDay) }

func isWeekday(i int) bool { return (i/perDay)%7 < 5 }

func officeHours(i int, r *rand.Rand) float64 {
	v := 0.1 + 0.02*r.NormFloat64()
	if hour := i % perDay / 12; isWeekday(i) && hour >= 9 && hour < 17 {
		v += 0.8
	}
	return v
}

func TestDetectPeriod(t *testing.T) {
	cleanDaily := func(i int, _ *rand.Rand) float64 { return 1 + dailySine(i) }
	tests := []struct {
		name          string
		values        []float64
		interval      time.Duration
		want          time.Duration
		minConfidence float64
	}{
		{name: "clean daily sine", values: series(7*perDay, 1, cleanDaily), want: day, minConfidence: 0.99},
		{name: "daily sine far above zero", values: series(7*perDay, 1, func(i int, _ *rand.Rand) float64 {
			return 1e6 + dailySine(i)
		}), want: day, minConfidence: 0.99},
		{name: "noisy daily sine", values: series(7*perDay, 2, func(i int, r *rand.Rand) float64 {
			return 1 + 0.5*dailySine(i) + 0.3*r.NormFloat64()
		}), want: day, minConfidence: 0.5},
		{name: "noisy daily sine over four weeks", values: series(28*perDay, 3, func(i int, r *rand.Rand) float64 {
			return 1 + 0.5*dailySine(i) + 0.3*r.NormFloat64()
		}), want: day, minConfidence: 0.5},
		{name: "daily sine on growing usage", values: series(7*perDay, 4, func(i int, r *rand.Rand) float64 {
			return 1 + float64(i)/perDay + 0.4*dailySine(i) + 0.05*r.NormFloat64()
		}), want: day, minConfidence: 0.8},
		{name: "daily batch job of 30 minutes", values: series(7*perDay, 5, func(i int, r *rand.Rand) float64 {
			if i%perDay < 6 {
				return 2
			}
			return 0.1 + 0.02*r.NormFloat64()
		}), want: day, minConfidence: 0.8},
		{name: "period that is not a natural cycle", values: series(7*perDay, 6, func(i int, _ *rand.Rand) float64 {
			return 1 + math.Sin(2*math.Pi*float64(i)/90)
		}), want: 90 * step, minConfidence: 0.99},
		{name: "hourly samples", values: series(14*24, 7, func(i int, r *rand.Rand) float64 {
			return 1 + math.Sin(2*math.Pi*float64(i)/24) + 0.1*r.NormFloat64()
		}), interval: time.Hour, want: day, minConfidence: 0.8},
		{name: "office hours over four weeks", values: series(28*perDay, 8, officeHours), want: week, minConfidence: 0.8},
		{name: "office hours over one week", values: series(7*perDay, 8, officeHours), want: day, minConfidence: MinConfidence},

		{name: "exactly three cycles", values: series(3*perDay, 1, cleanDaily), want: day, minConfidence: 0.9},
		{name: "two cycles are too few", values: series(2*perDay, 1, cleanDaily)},
		{name: "flat", values: series(7*perDay, 0, func(int, *rand.Rand) float64 { return 0.1 })},
		{name: "zero", values: make([]float64, 7*perDay)},
		{name: "trend", values: series(7*perDay, 0, func(i int, _ *rand.Rand) float64 { return float64(i) })},
		{name: "noisy trend", values: series(7*perDay, 9, func(i int, r *rand.Rand) float64 {
			return float64(i)/perDay + 0.1*r.NormFloat64()
		})},
		{name: "one level change", values: series(7*perDay, 0, func(i int, _ *rand.Rand) float64 {
			if i > 3*perDay {
				return 2
			}
			return 1
		})},
		{name: "white noise", values: series(7*perDay, 10, func(_ int, r *rand.Rand) float64 { return r.NormFloat64() })},
		{name: "not finite", values: []float64{1, 2, math.NaN(), 4, 1, 2, 3, 4, 1, 2, 3, 4, math.Inf(1)}},
		{name: "empty"},
		{name: "no interval", values: series(7*perDay, 1, cleanDaily), interval: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			interval := tt.interval
			if interval == 0 {
				interval = step
			}
			period, confidence := DetectPeriod(tt.values, interval)
			if period != tt.want {
				t.Fatalf("period = %s (confidence %.2f), want %s", period, confidence, tt.want)
			}
			if confidence < tt.minConfidence || confidence > 1 || (period == 0 && confidence != 0) {
				t.Errorf("confidence = %v, want at least %v", confidence, tt.minConfidence)
			}
		})
	}
}

// Slow changes on top of a repeating shape make some multiples of its period
// look stronger by chance. They must not hide the period, and a pattern that
// really takes several days must still be found.
func TestDetectPeriod_Multiples(t *testing.T) {
	const runs = 50
	always := func(share float64) map[int]float64 { return map[int]float64{7: share, 14: share, 28: share} }
	for _, tt := range []struct {
		name string
		want time.Duration
		// minShare is the share of the series to get right, by days of history.
		minShare map[int]float64
		usage    func(r *rand.Rand) func(i int) float64
	}{
		{"daily wave with drifting noise", day, always(1), func(r *rand.Rand) func(int) float64 {
			amplitude, level := 0.4+0.4*r.Float64(), 0.0
			return func(i int) float64 {
				level = 0.98*level + 0.04*r.NormFloat64()
				return 1.2 + amplitude*dailySine(i) + level
			}
		}},
		{"daily wave of changing height", day, always(1), func(r *rand.Rand) func(int) float64 {
			height := 0.0
			return func(i int) float64 {
				if i%perDay == 0 {
					height = 0.5 + r.Float64()
				}
				return 2 + height*dailySine(i) + 0.05*r.NormFloat64()
			}
		}},
		{"job every two days on a daily wave", 2 * day, always(1), func(r *rand.Rand) func(int) float64 {
			height := 1 + 2*r.Float64()
			return func(i int) float64 {
				v := 1 + 0.4*dailySine(i) + 0.1*r.NormFloat64()
				if i%(2*perDay) < perDay/4 {
					v += height
				}
				return v
			}
		}},
		{"office hours", week, map[int]float64{21: 1, 28: 1}, func(r *rand.Rand) func(int) float64 {
			shift := r.Intn(7 * perDay)
			return func(i int) float64 { return officeHours(i+shift, r) }
		}},
		{"weekly job on a daily wave", week, map[int]float64{21: 1, 28: 1}, func(r *rand.Rand) func(int) float64 {
			height, shift := 1+2*r.Float64(), r.Intn(7*perDay)
			return func(i int) float64 {
				v := 1 + 0.4*dailySine(i) + 0.1*r.NormFloat64()
				if (i+shift)%(7*perDay) < perDay/4 {
					v += height
				}
				return v
			}
		}},
		{"daily wave at 65% on weekends", week, map[int]float64{21: 0.9, 28: 0.9}, func(r *rand.Rand) func(int) float64 {
			amplitude, shift := 0.4+0.4*r.Float64(), r.Intn(7*perDay)
			return func(i int) float64 {
				v := 1 + amplitude*dailySine(i+shift) + 0.08*r.NormFloat64()
				if !isWeekday(i + shift) {
					v *= 0.65
				}
				return v
			}
		}},
	} {
		for days, share := range tt.minShare {
			found := map[time.Duration]int{}
			for seed := range int64(runs) {
				usage := tt.usage(rand.New(rand.NewSource(seed)))
				values := series(days*perDay, seed, func(i int, _ *rand.Rand) float64 { return usage(i) })
				period, _ := DetectPeriod(values, step)
				found[period]++
			}
			if float64(found[tt.want]) < share*runs {
				t.Errorf("%s, %d days: want %s in %.0f%% of %d series, got %v", tt.name, days, tt.want, 100*share, runs, found)
			}
		}
	}
}

func TestDetectPeriod_FalseAlarms(t *testing.T) {
	const runs = 200
	for _, tt := range []struct {
		name string
		phi  float64
		max  int
	}{
		{"white noise", 0, 2},
		{"slowly changing noise", 0.99, 30},
		{"random walk", 1, 30},
	} {
		found := 0
		for seed := int64(0); seed < runs; seed++ {
			level := 0.0
			values := series(7*perDay, seed, func(_ int, r *rand.Rand) float64 {
				level = tt.phi*level + r.NormFloat64()
				return level
			})
			if period, _ := DetectPeriod(values, step); period > 0 {
				found++
			}
		}
		if found > tt.max {
			t.Errorf("%s: period found in %d of %d series, want at most %d", tt.name, found, runs, tt.max)
		}
	}
}

func TestAutocorrelation(t *testing.T) {
	daily := series(7*perDay, 0, func(i int, _ *rand.Rand) float64 { return 5 + dailySine(i) })
	near := func(name string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 0.05 {
			t.Errorf("%s = %.3f, want %.3f", name, got, want)
		}
	}
	near("lag 0", Autocorrelation(daily, 0), 1)
	near("one cycle", Autocorrelation(daily, perDay), 1)
	near("half a cycle", Autocorrelation(daily, perDay/2), -1)
	near("quarter of a cycle", Autocorrelation(daily, perDay/4), 0)
	near("trend", Autocorrelation(series(1000, 0, func(i int, _ *rand.Rand) float64 { return float64(i) }), 10), 0)
	near("constant", Autocorrelation(make([]float64, 100), 10), 0)
	near("negative lag", Autocorrelation(daily, -1), 0)
	near("lag outside the series", Autocorrelation(daily, len(daily)), 0)
	near("empty", Autocorrelation(nil, 0), 0)

	noisy := series(7*perDay, 11, officeHours)
	_, acf := spectrumAndAutocorrelation(func() ([]float64, float64) {
		residual, _ := detrend(noisy)
		return residual, meanSquare(residual)
	}())
	for _, lag := range []int{0, 1, perDay, 5 * perDay} {
		if direct := Autocorrelation(noisy, lag); math.Abs(direct-acf[lag]) > 1e-9 {
			t.Errorf("lag %d: direct %v, from the spectrum %v", lag, direct, acf[lag])
		}
	}
}

func TestPredictMaxValue(t *testing.T) {
	assertValues := func(name string, got []float64, want ...float64) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s = %v, want %v", name, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s = %v, want %v", name, got, want)
			}
		}
	}
	assertValues("two cycles", PredictMaxValue([]float64{1, 9, 3, 4, 2, 5}, 3), 4, 9, 5)
	assertValues("partial first cycle", PredictMaxValue([]float64{7, 1, 2, 3, 3, 2, 1}, 3), 3, 2, 7)
	assertValues("one cycle", PredictMaxValue([]float64{1, 2, 3}, 3), 1, 2, 3)
	assertValues("fractional cycle", PredictMaxValue([]float64{8, 0, 9, 0, 7}, 2.5), 9, 0, 9)
	assertValues("less than one cycle", PredictMaxValue([]float64{1, 2}, 3))
	assertValues("no cycle", PredictMaxValue([]float64{1, 2}, 0))

	input := []float64{1, 9, 3, 4}
	PredictMaxValue(input, 2)
	assertValues("input is not modified", input, 1, 9, 3, 4)
}

func TestPredictFFT(t *testing.T) {
	filter := SpectrumFilter{MinAmplitude: 1, MaxFrequency: 0.05, MinItems: 10, MaxItems: 20}
	highest := func(values []float64) float64 {
		peak := math.Inf(-1)
		for _, v := range values {
			peak = math.Max(peak, v)
		}
		return peak
	}

	daily := series(7*perDay+17, 12, func(i int, r *rand.Rand) float64 { return 2 + dailySine(i) + 0.1*r.NormFloat64() })
	cycle := PredictFFT(daily, step, perDay, filter)
	if len(cycle) < perDay {
		t.Fatalf("%d values, want at least %d", len(cycle), perDay)
	}
	for i, v := range cycle {
		position := len(daily) - perDay + i*perDay/len(cycle)
		if want := 2 + dailySine(position); math.Abs(v-want) > 0.25 {
			t.Fatalf("value %d = %.2f, want %.2f", i, v, want)
		}
	}

	slow := filter
	slow.MaxFrequency = 1.5 / day.Seconds()
	twoWaves := series(7*perDay, 0, func(i int, _ *rand.Rand) float64 {
		return 5 + dailySine(i) + math.Sin(2*math.Pi*float64(i)/12)
	})
	if got := highest(PredictFFT(twoWaves, step, perDay, slow)); math.Abs(got-6) > 0.05 {
		t.Errorf("highest value %.2f, want 6: the hourly wave is above MaxFrequency", got)
	}
	if got := highest(PredictFFT(twoWaves, step, perDay, filter)); got < 6.8 {
		t.Errorf("highest value %.2f, want about 7 with both waves", got)
	}

	few := SpectrumFilter{MaxFrequency: 1, MaxItems: 1}
	if got := highest(PredictFFT(twoWaves, step, perDay, few)); got > 6.2 {
		t.Errorf("highest value %.2f, want about 6 with one component", got)
	}
	quiet := SpectrumFilter{MaxFrequency: 1, MaxItems: 20, MinAmplitude: 1e9}
	if got := highest(PredictFFT(twoWaves, step, perDay, quiet)); math.Abs(got-5) > 0.5 {
		t.Errorf("highest value %.2f, want the mean 5 when no component is strong enough", got)
	}

	spiky := series(7*perDay, 0, func(i int, _ *rand.Rand) float64 {
		if i%perDay < 3 {
			return 1
		}
		return 0
	})
	for i, v := range PredictFFT(spiky, step, perDay, filter) {
		if v < 0 {
			t.Fatalf("value %d = %v is negative", i, v)
		}
	}

	for _, n := range []int{48, 100, 255, 256, 257, 1000} {
		if got := PredictFFT(daily[:n], step, float64(n), filter); len(got) < n {
			t.Errorf("exactly one cycle of %d samples predicts %d values", n, len(got))
		}
	}
	if PredictFFT(daily[:10], step, perDay, filter) != nil || PredictFFT(daily, 0, perDay, filter) != nil || PredictFFT(daily, step, 0, filter) != nil {
		t.Error("want nil for less than one cycle or an invalid interval or cycle")
	}
}

func BenchmarkDetectPeriod_10000Samples(b *testing.B) {
	values := series(10000, 1, officeHours)
	for i := 0; i < b.N; i++ {
		DetectPeriod(values, step)
	}
}
