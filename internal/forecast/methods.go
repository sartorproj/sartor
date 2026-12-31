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

package forecast

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

const (
	// Step is the time between two values of a Load.
	Step = 5 * time.Minute
	// Horizon is how far ahead a forecast goes.
	Horizon = 24 * time.Hour
	// Every is how often a forecast is made.
	Every = time.Hour
	// History is how much load a forecast is made from. Prometheus keeps 15 days
	// by default.
	History = 2 * week
	// CheckHistory is how much load a check uses at most: a week to test, and
	// before each forecast of that week as much as a forecast is made from.
	CheckHistory = History + testPeriod

	day        = 24 * time.Hour
	week       = 7 * day
	testPeriod = week

	stepsPerHour = int(time.Hour / Step)
	stepsPerWeek = int(week / Step)

	// Around the same time in an earlier week, this many values count.
	sameTimeAround = 1 // on each side, so 15 minutes
	// The level is compared over this time, and followed at most this far.
	levelSteps         = 6 * stepsPerHour
	minLevel, maxLevel = 0.5, 2

	// SARIMA works on the highest load of each bucket.
	bucketSteps = 6
	bucket      = bucketSteps * Step

	// maxMissing is the share of a series that can be missing.
	maxMissing = 0.2
)

// Load is the cpu usage in cores of all pods of a workload together, a value every
// Step. What isn't known is NaN.
type Load struct {
	Start  time.Time
	Values []float64
}

// NewLoad returns a Load without values that covers the whole steps from start to end.
func NewLoad(start, end time.Time) Load {
	start = start.Truncate(Step)
	values := make([]float64, max(0, int(end.Truncate(Step).Sub(start)/Step)))
	for i := range values {
		values[i] = math.NaN()
	}
	return Load{Start: start.UTC(), Values: values}
}

// Set writes the value for the step that t is in. Values outside l, and those that are
// no usage, are left out.
func (l Load) Set(t time.Time, v float64) {
	i := int(math.Floor(float64(t.Sub(l.Start)) / float64(Step)))
	if i >= 0 && i < len(l.Values) && v >= 0 && !math.IsInf(v, 0) {
		l.Values[i] = v
	}
}

// Time returns the start of a step.
func (l Load) Time(i int) time.Time { return l.Start.Add(time.Duration(i) * Step) }

// MarshalJSON writes steps without a value as null, and rounds to a tenth of a millicore.
func (l Load) MarshalJSON() ([]byte, error) {
	values := make([]*float64, len(l.Values))
	for i, v := range l.Values {
		if !math.IsNaN(v) {
			values[i] = new(math.Round(v*1e4) / 1e4)
		}
	}
	return json.Marshal(storedLoad{l.Start, values})
}

// UnmarshalJSON implements json.Unmarshaler.
func (l *Load) UnmarshalJSON(data []byte) error {
	var stored storedLoad
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	*l = Load{Start: stored.Start, Values: make([]float64, len(stored.Values))}
	for i, v := range stored.Values {
		l.Values[i] = math.NaN()
		if v != nil {
			l.Values[i] = *v
		}
	}
	return nil
}

type storedLoad struct {
	Start  time.Time  `json:"start"`
	Values []*float64 `json:"values"`
}

// At returns the value of the step that t is in, or NaN.
func (l Load) At(t time.Time) float64 {
	i := int(math.Floor(float64(t.Sub(l.Start)) / float64(Step)))
	if i < 0 || i >= len(l.Values) {
		return math.NaN()
	}
	return l.Values[i]
}

// End returns the time after the last step.
func (l Load) End() time.Time { return l.Time(len(l.Values)) }

// Since returns the part of l from t on.
func (l Load) Since(t time.Time) Load {
	i := min(max(int(t.Sub(l.Start)/Step), 0), len(l.Values))
	return Load{Start: l.Time(i), Values: l.Values[i:]}
}

// until returns the part of l before step i, at most as long as History.
func (l Load) until(i int) Load {
	from := max(0, i-int(History/Step))
	return Load{Start: l.Time(from), Values: l.Values[from:i]}
}

// Empty reports whether no step has a value.
func (l Load) Empty() bool { return l.known() == 0 }

func (l Load) known() (n int) {
	for _, v := range l.Values {
		if !math.IsNaN(v) {
			n++
		}
	}
	return n
}

// predict forecasts the load for the steps after l.
func predict(ctx context.Context, m Method, l Load, steps int) ([]float64, error) {
	if m == MethodSARIMA {
		return sarima(ctx, l, steps)
	}
	return sameTime(l, steps)
}

// mean returns the average of what is known of values[from:to], or NaN.
func mean(values []float64, from, to int) float64 {
	sum, n := 0.0, 0
	for i := max(from, 0); i < min(to, len(values)); i++ {
		if v := values[i]; !math.IsNaN(v) {
			sum += v
			n++
		}
	}
	return sum / float64(n) // NaN without any.
}

// average returns the mean of a and b, or the one that is known.
func average(a, b float64) float64 {
	switch {
	case math.IsNaN(a):
		return b
	case math.IsNaN(b):
		return a
	}
	return (a + b) / 2
}

// sameTime expects the load of the same time in the last two weeks, or in the last
// one when there is no more, at the level of the last hours.
func sameTime(l Load, steps int) ([]float64, error) {
	n := len(l.Values)
	if n < stepsPerWeek || steps > stepsPerWeek {
		return nil, errors.New("less than a week of history")
	}
	before := func(i int) float64 {
		at := func(weeks int) float64 {
			at := i - weeks*stepsPerWeek
			return mean(l.Values, at-sameTimeAround, min(at+sameTimeAround+1, n))
		}
		return average(at(1), at(2))
	}

	level, now, then := 1.0, 0.0, 0.0
	for i := max(n-levelSteps, 0); i < n; i++ {
		if a, b := l.Values[i], before(i); !math.IsNaN(a) && !math.IsNaN(b) {
			now += a
			then += b
		}
	}
	if then > 0 {
		level = min(max(now/then, minLevel), maxLevel)
	}

	out := make([]float64, steps)
	missing := 0
	last := l.last()
	for i := range out {
		v := before(n + i)
		if math.IsNaN(v) {
			missing++
			out[i] = last
			continue
		}
		out[i] = v * level
		last = out[i]
	}
	if float64(missing) > maxMissing*float64(steps) {
		return nil, fmt.Errorf("the load of the same time in the last two weeks is missing for %d of %d steps", missing, steps)
	}
	return out, nil
}

// last returns the last value that is known.
func (l Load) last() float64 {
	for i := len(l.Values) - 1; i >= 0; i-- {
		if v := l.Values[i]; !math.IsNaN(v) {
			return v
		}
	}
	return 0
}

var arima = strategy.NewARIMAStrategy(bucket)

// sarima fits a model to the highest load of each half hour. It takes the most
// likely load, not the upper bound, because the highest load of a bucket is already
// more than the usual one.
func sarima(ctx context.Context, l Load, steps int) ([]float64, error) {
	buckets := (steps + bucketSteps - 1) / bucketSteps
	config, err := strategy.NewForecastConfig(time.Duration(buckets)*bucket, 0.95, nil)
	if err != nil {
		return nil, err
	}
	// The last bucket ends where the forecast starts.
	var history []prometheus.TimeSeriesPoint
	for from := len(l.Values) % bucketSteps; from < len(l.Values); from += bucketSteps {
		highest := math.NaN()
		for _, v := range l.Values[from : from+bucketSteps] {
			if !math.IsNaN(v) && !(v <= highest) {
				highest = v
			}
		}
		if !math.IsNaN(highest) {
			history = append(history, prometheus.TimeSeriesPoint{Timestamp: l.Time(from).Unix(), Value: highest})
		}
	}
	forecast, err := arima.Forecast(ctx, history, config)
	if err != nil {
		return nil, err
	}
	out := make([]float64, steps)
	for i := range out {
		// Without the last samples the forecast starts earlier.
		at := int((l.End().Unix() + int64(i)*int64(Step/time.Second) - forecast.Points[0].Timestamp) / int64(forecast.SampleInterval/time.Second))
		out[i] = forecast.Points[min(at, len(forecast.Points)-1)].Value
	}
	return out, nil
}
