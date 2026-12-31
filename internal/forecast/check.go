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
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
)

// What a forecast has to reach, besides the Limits.
const (
	// MinHistory is how much load there has to be.
	MinHistory = 2 * week
	// minBadMinutes is how many minutes with too few pods there have to be in the
	// tested week, and minGain how many of them the forecast has to prevent.
	minBadMinutes = 30
	minGain       = 0.25
	// better is how many percentage points the other method has to be more accurate,
	// so that the method doesn't change every day.
	better = 2
	// pauseAbove is how many percentage points above a limit a forecast that was
	// ready pauses.
	pauseAbove = 10
)

// DefaultLimits apply when no policy has any.
var DefaultLimits = Limits{MaxErrorPercent: 20, MaxExtraPodHoursPercent: 15}

// Input is what Check works from.
type Input struct {
	// Load ends now and has at most CheckHistory.
	Load   Load
	Target Target
	Lead   Lead
	Limits Limits
	// OOMKills and ThrottledPercent are those of the worst container, or nil when
	// they are unknown.
	OOMKills         *int32
	ThrottledPercent *float64
	// Before is the result of the last check, or nil.
	Before *Result
}

// Result is what a check found.
type Result struct {
	State        State    `json:"state"`
	Reasons      []Reason `json:"reasons,omitempty"`
	Method       *Method  `json:"method,omitempty"`
	ErrorPercent *float64 `json:"errorPercent,omitempty"`
	Replay       *Replay  `json:"replay,omitempty"`
}

func (r *Result) add(code Code, format string, args ...any) {
	r.Reasons = append(r.Reasons, Reason{Code: code, Message: fmt.Sprintf(format, args...)})
}

// Not returns the result for a workload that can't have a forecast for one reason.
func Not(state State, code Code, format string, args ...any) Result {
	r := Result{State: state}
	r.add(code, format, args...)
	return r
}

// Check tests on the last week whether a forecast would have started pods early
// enough. An error means that ctx is done.
func Check(ctx context.Context, in Input) (Result, error) {
	first := slices.IndexFunc(in.Load.Values, func(v float64) bool { return !math.IsNaN(v) })
	if first < 0 {
		return Not(StateWaiting, NotEnoughHistory, "There is no cpu usage of the workload yet"), nil
	}
	recent := in.Load.Since(in.Load.End().Add(-MinHistory))
	switch had := in.Load.End().Sub(in.Load.Time(first)); {
	case had < MinHistory:
		return Not(StateWaiting, NotEnoughHistory, "There are %.0f of the %.0f days of cpu usage that are needed",
			math.Floor(had.Hours()/24), MinHistory.Hours()/24), nil
	case float64(recent.known()) < (1-maxMissing)*float64(len(recent.Values)):
		return Not(StateWaiting, NotEnoughHistory, "%.0f%% of the cpu usage of the last %.0f days is missing",
			100*(1-float64(recent.known())/float64(len(recent.Values))), MinHistory.Hours()/24), nil
	}

	found := pattern.Classify(pattern.Input{Containers: []pattern.Container{{
		Name: "all", CPU: in.Load.points(), OOMKills: in.OOMKills, ThrottledPercent: in.ThrottledPercent,
	}}})
	if found.Pattern == pattern.Constrained {
		return Not(StateNotCovered, Constrained,
			"Containers were throttled or ran out of memory, so the usage doesn't show what the workload needs"), nil
	}

	lead := in.Lead.steps()
	best, err := pick(ctx, in, lead)
	if err != nil {
		return Result{}, err
	}
	r := Result{State: StateNotGoodEnough}
	if found.Pattern != pattern.Seasonal {
		r.add(NoRepeatingPattern, "The load doesn't repeat every day or every week")
	}
	if best == nil {
		r.add(NotAccurate, "Neither method can forecast the load")
		return r.after(in, math.Inf(1), 0), nil
	}

	n := len(in.Load.Values)
	from := n - int(testPeriod/Step)
	live := simulate(in.Load.Values, from, nil, in.Target, lead)
	extra := 0.0
	if live.podHours > 0 {
		extra = 100 * (best.podHours/live.podHours - 1)
	}
	r.Method, r.ErrorPercent = &best.method, rounded(best.errorPercent)
	r.Replay = &Replay{
		From: in.Load.Time(from), To: in.Load.End(), BadMinutesBefore: live.badMinutes, BadMinutesAfter: best.badMinutes,
		PodHoursBefore: *rounded(live.podHours), PodHoursAfter: *rounded(best.podHours), ExtraPodHoursPercent: *rounded(extra),
	}
	if best.errorPercent > float64(in.Limits.MaxErrorPercent) {
		r.add(NotAccurate, "The forecast was off by %.0f%% on average. At most %d%% is allowed", best.errorPercent, in.Limits.MaxErrorPercent)
	}
	switch {
	case live.badMinutes < minBadMinutes:
		r.add(NoGain, "Live load alone was enough: there were too few pods for only %d minutes in the last week", live.badMinutes)
	case float64(best.badMinutes) > (1-minGain)*float64(live.badMinutes):
		r.add(NoGain, "The forecast would hardly have helped: there were too few pods for %d minutes, and %d with it",
			live.badMinutes, best.badMinutes)
	}
	if extra > float64(in.Limits.MaxExtraPodHoursPercent) {
		r.add(TooManyExtraPods, "The forecast needed %.0f%% more pod hours. At most %d%% is allowed", extra, in.Limits.MaxExtraPodHoursPercent)
	}
	return r.after(in, best.errorPercent, extra), nil
}

// after decides the state. A forecast that was ready stays so until it is far over a
// limit, and one that is paused until it passes everything again.
func (r Result) after(in Input, errorPercent, extra float64) Result {
	if len(r.Reasons) == 0 {
		r.State = StateReady
		return r
	}
	if in.Before == nil {
		return r
	}
	switch in.Before.State {
	case StatePaused:
		r.State = StatePaused
	case StateReady:
		r.State = StatePaused
		if errorPercent <= float64(in.Limits.MaxErrorPercent+pauseAbove) && extra <= float64(in.Limits.MaxExtraPodHoursPercent+pauseAbove) {
			r.State, r.Reasons = StateReady, nil
		}
	}
	return r
}

// pick returns the more accurate method, or nil if none can be used.
func pick(ctx context.Context, in Input, lead int) (*tested, error) {
	var usable []tested
	for _, m := range []Method{MethodSameTime, MethodSARIMA} {
		t, err := test(ctx, m, in.Load, in.Target, lead)
		if err != nil {
			return nil, err
		}
		if !math.IsNaN(t.errorPercent) {
			if b := in.Before; b != nil && b.Method != nil && *b.Method != m {
				// The other one has to be clearly better.
				t.errorPercent += better
			}
			usable = append(usable, t)
		}
	}
	if len(usable) == 0 {
		return nil, nil
	}
	best := slices.MinFunc(usable, func(a, b tested) int { return compare(a.errorPercent, b.errorPercent) })
	if b := in.Before; b != nil && b.Method != nil && *b.Method != best.method {
		best.errorPercent -= better
	}
	return &best, nil
}

func compare(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func rounded(v float64) *float64 { return new(math.Round(v*10) / 10) }

func (l Load) points() []prometheus.TimeSeriesPoint {
	out := make([]prometheus.TimeSeriesPoint, 0, len(l.Values))
	for i, v := range l.Values {
		if !math.IsNaN(v) {
			out = append(out, prometheus.TimeSeriesPoint{Timestamp: l.Time(i).Unix(), Value: v})
		}
	}
	return out
}

// Next forecasts the load after l for the Horizon, and for the lead after that.
func Next(ctx context.Context, m Method, l Load, lead Lead) (Load, error) {
	if len(l.Values) == 0 {
		return Load{}, errors.New("there is no history")
	}
	values, err := predict(ctx, m, l.Since(l.End().Add(-History)), int(Horizon/Step)+lead.steps())
	return Load{Start: l.End(), Values: values}, err
}

// Points returns the pods that a forecast by Next needs.
func (t Target) Points(next Load, lead Lead) []Point {
	out := make([]Point, max(0, len(next.Values)-lead.steps()))
	for i := range out {
		out[i] = Point{
			LoadPoint: LoadPoint{Time: next.Time(i), CPUCores: next.Values[i], Pods: t.Pods(next.Values[i])},
			PodsAhead: t.Pods(highest(next.Values, i, lead.steps())),
		}
	}
	return out
}

// PodsWithin returns the pods that a forecast by Next needs within the lead from now, or
// nil when it says nothing about that.
func (t Target) PodsWithin(next Load, lead Lead, now time.Time) *int32 {
	if math.IsNaN(next.At(now)) || math.IsNaN(next.At(now.Add(time.Duration(lead.Minutes)*time.Minute))) {
		return nil
	}
	return new(t.Pods(highest(next.Values, int(now.Sub(next.Start)/Step), lead.steps())))
}

// CarryOver returns what was forecast early enough for each step from a day before the
// end of the load until a lead after it. next is the last forecast, which counts from its
// own lead on, and before what CarryOver returned for it.
func CarryOver(before, next Load, nextLead Lead, end time.Time, lead Lead) Load {
	out := NewLoad(end.Add(-Horizon), end.Add(time.Duration(lead.steps())*Step))
	from := next.Start.Add(time.Duration(nextLead.steps()) * Step)
	for i := range out.Values {
		t := out.Time(i)
		if t.Before(from) {
			out.Values[i] = before.At(t)
		} else {
			out.Values[i] = next.At(t)
		}
	}
	return out
}

// Measured returns the load since a time and the pods it needs.
func (l Load) Measured(since time.Time, target Target) []MeasuredPoint {
	l = l.Since(since)
	out := make([]MeasuredPoint, 0, len(l.Values))
	for i, v := range l.Values {
		if !math.IsNaN(v) {
			out = append(out, MeasuredPoint{LoadPoint: LoadPoint{Time: l.Time(i), CPUCores: v, Pods: target.Pods(v)}})
		}
	}
	return out
}
