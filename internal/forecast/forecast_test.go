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
	"flag"
	"math"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
)

var update = flag.Bool("update", false, "write the golden file again")

var (
	oneCore = Target{CPUPerPod: 0.7, CPURequest: 1, Min: 2, Max: 100}
	tenMin  = Lead{Minutes: 10, Source: LeadDefault}
)

func input(l Load) Input {
	return Input{Load: l, Target: oneCore, Lead: tenMin, Limits: DefaultLimits}
}

func check(t *testing.T, in Input) Result {
	t.Helper()
	r, err := Check(context.Background(), in)
	require.NoError(t, err)
	return r
}

func codes(r Result) (out []Code) {
	for _, reason := range r.Reasons {
		out = append(out, reason.Code)
	}
	return out
}

func last(l Load, d time.Duration) Load { return l.Since(l.End().Add(-d)) }

// The golden file has the result of each made-up shape, so that a change of a method
// can be seen.
func TestShapes(t *testing.T) {
	type golden struct {
		State        State
		Codes        []Code `json:",omitempty"`
		Method       Method
		Error, Extra float64
		Before       int32
		After        int32
	}
	got := map[string]golden{}
	for _, s := range shapes {
		r := check(t, input(last(madeUp(s.name, 35, 0.05, 1, time.UTC), CheckHistory)))
		require.NotNil(t, r.Replay, s.name)
		got[s.name] = golden{r.State, codes(r), *r.Method, *r.ErrorPercent, r.Replay.ExtraPodHoursPercent, r.Replay.BadMinutesBefore, r.Replay.BadMinutesAfter}
	}
	const file = "testdata/shapes.golden.json"
	if *update {
		text, err := json.MarshalIndent(got, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll("testdata", 0o755))
		require.NoError(t, os.WriteFile(file, append(text, '\n'), 0o644))
	}
	text, err := os.ReadFile(file)
	require.NoError(t, err)
	want := map[string]golden{}
	require.NoError(t, json.Unmarshal(text, &want))
	require.Len(t, got, len(want))
	for name, w := range want {
		g := got[name]
		assert.Equal(t, w.State, g.State, name)
		assert.Equal(t, w.Codes, g.Codes, name)
		assert.Equal(t, w.Method, g.Method, name)
		// Processors round differently.
		assert.InDelta(t, w.Error, g.Error, 0.5, name)
		assert.InDelta(t, w.Extra, g.Extra, 0.5, name)
		assert.InDelta(t, w.Before, g.Before, 10, name)
		assert.InDelta(t, w.After, g.After, 10, name)
	}

	for _, name := range []string{"quiet weekend", "sharp start", "nightly job"} {
		assert.Equal(t, StateReady, got[name].State, name)
	}
	assert.Contains(t, got["flat"].Codes, NoRepeatingPattern)
	assert.Contains(t, got["bursts"].Codes, NoRepeatingPattern)
}

// Do the checks tell what the next week is like?
func TestChecksPredictTheNextWeek(t *testing.T) {
	if testing.Short() {
		t.Skip("takes long")
	}
	var passed, before, after, worst int
	for _, s := range shapes {
		for _, noise := range []float64{0.05, 0.2} {
			for seed := range uint64(2) {
				l := madeUp(s.name, 35, noise, seed+10, time.UTC)
				known := Load{Start: l.Start, Values: l.Values[:28*24*stepsPerHour]}
				r := check(t, input(last(known, 15*day)))
				if s.name == "bursts" || s.name == "flat" {
					assert.NotEqual(t, StateReady, r.State, "%s %v", s.name, noise)
				}
				if r.State != StateReady {
					continue
				}
				passed++
				next, err := test(context.Background(), *r.Method, l, oneCore, tenMin.steps())
				require.NoError(t, err)
				live := simulate(l.Values, len(l.Values)-stepsPerWeek, nil, oneCore, tenMin.steps())
				before, after = before+int(live.badMinutes), after+int(next.badMinutes)
				worst = max(worst, int(100*(next.podHours/live.podHours-1)))
			}
		}
	}
	t.Logf("%d of 36 passed: %d minutes with too few pods in the next week, %d with the forecast, at most %d%% more pod hours", passed, before, after, worst)
	assert.Greater(t, passed, 8)
	assert.Less(t, float64(after), 0.2*float64(before))
	assert.LessOrEqual(t, worst, 25)
}

func TestTooLittleHistory(t *testing.T) {
	full := madeUp("quiet weekend", 28, 0.05, 1, time.UTC)
	r := check(t, input(NewLoad(full.Start, full.End())))
	assert.Equal(t, []Code{NotEnoughHistory}, codes(r))
	assert.Equal(t, StateWaiting, r.State)

	// A new deployment.
	young := NewLoad(full.Start, full.End())
	copy(young.Values[len(young.Values)-9*24*stepsPerHour:], full.Values)
	r = check(t, input(young))
	assert.Equal(t, []Code{NotEnoughHistory}, codes(r))
	assert.Contains(t, r.Reasons[0].Message, "9 of the 14 days")

	// Exactly enough.
	assert.NotEqual(t, StateWaiting, check(t, input(last(full, MinHistory))).State)
}

func TestGaps(t *testing.T) {
	l := last(madeUp("quiet weekend", 35, 0.05, 1, time.UTC), CheckHistory)
	for i := range l.Values { // Each day misses two hours, and the last hour is missing.
		if h := l.Time(i).Hour(); h == 4 || h == 13 || i >= len(l.Values)-stepsPerHour {
			l.Values[i] = math.NaN()
		}
	}
	r := check(t, input(l))
	assert.Equal(t, StateReady, r.State, "%v", r.Reasons)
	for _, m := range []Method{MethodSameTime, MethodSARIMA} {
		next, err := Next(context.Background(), m, l, tenMin)
		points := oneCore.Points(next, tenMin)
		require.NoError(t, err)
		require.Len(t, points, 288)
		assert.Equal(t, l.End(), points[0].Time)
		for _, p := range points {
			assert.False(t, math.IsNaN(p.CPUCores))
			assert.GreaterOrEqual(t, p.PodsAhead, p.Pods)
		}
	}

	for i := range l.Values {
		if i%2 == 0 {
			l.Values[i] = math.NaN()
		}
	}
	assert.Equal(t, []Code{NotEnoughHistory}, codes(check(t, input(l))))
}

func TestChangedPattern(t *testing.T) {
	four := 4 * 24 * stepsPerHour
	l := madeUp("sharp start", 28, 0.05, 1, time.UTC)
	ready := check(t, input(last(l, CheckHistory)))
	require.Equal(t, StateReady, ready.State)

	// The high hours become the low ones. That still repeats every day.
	moved := Load{Start: l.Start, Values: append([]float64{}, l.Values...)}
	for i := len(l.Values) - four; i < len(l.Values); i++ {
		moved.Values[i] = 11.5 - min(l.Values[i], 10)
	}
	in := input(last(moved, CheckHistory))
	in.Before = &ready
	r := check(t, in)
	assert.Equal(t, MethodSARIMA, *r.Method, "last week is no longer like this one")
	assert.Greater(t, *r.ErrorPercent, 2**ready.ErrorPercent)

	// Now nothing repeats.
	copy(l.Values[len(l.Values)-four:], madeUp("bursts", 4, 0.05, 1, time.UTC).Values)
	in = input(last(l, CheckHistory))
	r = check(t, in)
	assert.Equal(t, StateNotGoodEnough, r.State)
	assert.Contains(t, codes(r), NotAccurate)
	in.Before = &ready
	assert.Equal(t, StatePaused, check(t, in).State)
}

// The history is in UTC, so load that follows local time comes an hour later or earlier
// after a clock change.
func TestClockChange(t *testing.T) {
	zone, err := time.LoadLocation("Europe/Stockholm")
	require.NoError(t, err)
	defer func(old time.Time) { monday = old }(monday)
	monday = time.Date(2026, 9, 28, 0, 0, 0, 0, time.UTC) // The clock changes on 25 October.
	errorAfter := func(days int) float64 {
		l := madeUp("sharp start", days, 0.05, 1, zone)
		r := check(t, input(last(l, CheckHistory)))
		require.NotNil(t, r.ErrorPercent)
		t.Logf("%d days after the change: %s, error %.0f%%, %v", days-27, r.State, *r.ErrorPercent, codes(r))
		return *r.ErrorPercent
	}
	usual, week1, recovered := errorAfter(27), errorAfter(34), errorAfter(49)
	assert.Greater(t, week1, usual)
	assert.InDelta(t, usual, recovered, 2, "two weeks later the old time is forgotten")
}

func TestLoadNearZero(t *testing.T) {
	l := last(madeUp("smooth day", 28, 0.05, 1, time.UTC), CheckHistory)
	for i := range l.Values {
		l.Values[i] /= 1e5
	}
	r := check(t, input(l))
	assert.Equal(t, StateNotGoodEnough, r.State)
	assert.Contains(t, codes(r), NoRepeatingPattern)
	for i := range l.Values {
		l.Values[i] = 0
	}
	r = check(t, input(l))
	assert.Equal(t, StateNotGoodEnough, r.State)
	_, err := json.Marshal(r) // No NaN.
	assert.NoError(t, err)
}

func TestNeverAboveTheMaximum(t *testing.T) {
	target := oneCore
	target.Max = 5
	next, err := Next(context.Background(), MethodSameTime, madeUp("quiet weekend", 21, 0.05, 1, time.UTC), tenMin)
	points := target.Points(next, tenMin)
	require.NoError(t, err)
	most := int32(0)
	for _, p := range points {
		most = max(most, p.PodsAhead)
	}
	assert.Equal(t, int32(5), most)
}

func TestConstrained(t *testing.T) {
	in := input(last(madeUp("quiet weekend", 28, 0.05, 1, time.UTC), CheckHistory))
	in.ThrottledPercent = new(40.0)
	assert.Equal(t, Result{State: StateNotCovered, Reasons: []Reason{{Constrained, "Containers were throttled or ran out of memory, so the usage doesn't show what the workload needs"}}}, check(t, in))
}

func TestSlowPolicies(t *testing.T) {
	// One pod every five minutes: starting two of them early changes little.
	in := input(last(madeUp("sharp start", 28, 0.05, 1, time.UTC), CheckHistory))
	free := check(t, in)
	in.Target.Behavior = &autoscalingv2.HorizontalPodAutoscalerBehavior{ScaleUp: &autoscalingv2.HPAScalingRules{
		Policies: []autoscalingv2.HPAScalingPolicy{{Type: autoscalingv2.PodsScalingPolicy, Value: 1, PeriodSeconds: 300}},
	}}
	slow := check(t, in)
	assert.Zero(t, free.Replay.BadMinutesAfter)
	assert.Greater(t, slow.Replay.BadMinutesBefore, free.Replay.BadMinutesBefore)
	assert.Greater(t, slow.Replay.BadMinutesAfter, free.Replay.BadMinutesAfter)
}

func TestStates(t *testing.T) {
	reason := []Reason{{NotAccurate, "x"}}
	for _, c := range []struct {
		name         string
		reasons      []Reason
		before       State
		error, extra float64
		want         State
	}{
		{"passes", nil, "", 5, 5, StateReady},
		{"passes again", nil, StatePaused, 5, 5, StateReady},
		{"fails at first", reason, "", 25, 5, StateNotGoodEnough},
		{"fails again", reason, StateNotGoodEnough, 25, 5, StateNotGoodEnough},
		{"stays ready at the limit", reason, StateReady, 30, 25, StateReady},
		{"error", reason, StateReady, 30.1, 5, StatePaused},
		{"extra pod hours", reason, StateReady, 5, 25.1, StatePaused},
		{"stays paused", reason, StatePaused, 21, 5, StatePaused},
	} {
		in := Input{Limits: DefaultLimits}
		if c.before != "" {
			in.Before = &Result{State: c.before}
		}
		r := Result{State: StateNotGoodEnough, Reasons: c.reasons}.after(in, c.error, c.extra)
		assert.Equal(t, c.want, r.State, c.name)
		assert.Equal(t, r.State == StateReady, len(r.Reasons) == 0, c.name)
	}
}

// The method only changes when the other one is clearly better.
func TestMethodStays(t *testing.T) {
	for _, c := range []struct {
		shape         string
		before, after Method
	}{
		{"sharp start", MethodSameTime, MethodSameTime}, // SARIMA is a little better.
		{"quiet weekend", MethodSARIMA, MethodSameTime}, // The other one is much better.
	} {
		in := input(last(madeUp(c.shape, 35, 0.05, 1, time.UTC), CheckHistory))
		alone, err := test(context.Background(), c.after, in.Load, in.Target, 2)
		require.NoError(t, err)
		in.Before = &Result{State: StateReady, Method: &c.before}
		r := check(t, in)
		assert.Equal(t, c.after, *r.Method, c.shape)
		assert.Equal(t, *rounded(alone.errorPercent), *r.ErrorPercent, "the head start isn't shown")
	}
}

func TestCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Check(ctx, input(last(madeUp("smooth day", 28, 0.05, 1, time.UTC), CheckHistory)))
	assert.ErrorIs(t, err, context.Canceled)
}

func TestLeadOf(t *testing.T) {
	starts := func(n int, took time.Duration, waited bool) (out []Start) {
		for range n {
			out = append(out, Start{took, waited})
		}
		return out
	}
	for _, c := range []struct {
		name   string
		starts []Start
		want   Lead
		ok     bool
	}{
		{"nothing measured", nil, Lead{15, LeadDefault, 0, 0}, true},
		{"too few", starts(4, time.Minute, false), Lead{15, LeadDefault, 4, 0}, true},
		{"enough", starts(5, time.Minute, false), Lead{5, LeadMeasured, 5, 0}, true},
		{"rounded up", starts(5, 4*time.Minute+time.Second, false), Lead{10, LeadMeasured, 5, 0}, true},
		{"nodes count alone", append(starts(20, time.Minute, false), starts(3, 7*time.Minute, true)...), Lead{10, LeadMeasured, 23, 3}, true},
		{"two waited", append(starts(38, time.Minute, false), starts(2, 30*time.Minute, true)...), Lead{5, LeadMeasured, 40, 2}, true},
		{"an hour", starts(5, 59*time.Minute, false), Lead{60, LeadMeasured, 5, 0}, true},
		{"too slow", starts(5, 60*time.Minute, false), Lead{65, LeadMeasured, 5, 0}, false},
	} {
		got, ok := LeadOf(c.starts)
		assert.Equal(t, c.want, got, c.name)
		assert.Equal(t, c.ok, ok, c.name)
	}
}

func BenchmarkCheck(b *testing.B) {
	in := input(last(madeUp("quiet weekend", 28, 0.05, 1, time.UTC), CheckHistory))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Check(context.Background(), in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNext(b *testing.B) {
	l := madeUp("quiet weekend", 28, 0.05, 1, time.UTC)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Next(context.Background(), MethodSARIMA, l, tenMin); err != nil {
			b.Fatal(err)
		}
	}
}

func TestCarryOver(t *testing.T) {
	start := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	flat := func(from time.Time, v float64) Load {
		l := NewLoad(from, from.Add(Horizon+10*time.Minute))
		for i := range l.Values {
			l.Values[i] = v
		}
		return l
	}
	first := CarryOver(Load{}, Load{}, Lead{}, start, tenMin)
	require.Equal(t, start.Add(-Horizon), first.Start)
	assert.Zero(t, first.known(), "nothing was forecast before")

	second := CarryOver(first, flat(start, 1), tenMin, start.Add(time.Hour), tenMin)
	assert.True(t, math.IsNaN(second.At(start.Add(5*time.Minute))), "too late for the first forecast")
	assert.InDelta(t, 1, second.At(start.Add(10*time.Minute)), 0)
	assert.InDelta(t, 1, second.At(start.Add(65*time.Minute)), 0, "until the lead of the next one")

	third := CarryOver(second, flat(start.Add(time.Hour), 2), tenMin, start.Add(2*time.Hour), tenMin)
	assert.InDelta(t, 1, third.At(start.Add(65*time.Minute)), 0)
	assert.InDelta(t, 2, third.At(start.Add(70*time.Minute)), 0)

	// After a pause of two days there is nothing for the time in between.
	late := CarryOver(third, flat(start.Add(2*time.Hour), 3), tenMin, start.Add(60*time.Hour), tenMin)
	assert.Zero(t, late.known())
}

// TestSimulation_limit has 20 pods now, and had 10 or 30 five minutes ago.
func TestSimulation_limit(t *testing.T) {
	policy := func(kind autoscalingv2.HPAScalingPolicyType, value, seconds int32) autoscalingv2.HPAScalingPolicy {
		return autoscalingv2.HPAScalingPolicy{Type: kind, Value: value, PeriodSeconds: seconds}
	}
	pods, percent := autoscalingv2.PodsScalingPolicy, autoscalingv2.PercentScalingPolicy
	type policies = []autoscalingv2.HPAScalingPolicy
	for name, tt := range map[string]struct {
		policies policies
		choose   *autoscalingv2.ScalingPolicySelect
		up, down int32
	}{
		"none":                  {up: 100, down: 0},
		"disabled":              {policies: policies{policy(pods, 4, 60)}, choose: new(autoscalingv2.DisabledPolicySelect), up: 20, down: 20},
		"pods in five periods":  {policies: policies{policy(pods, 1, 60)}, up: 25, down: 15},
		"percent in one period": {policies: policies{policy(percent, 10, 300)}, up: 22, down: 18},
		"percent in two":        {policies: policies{policy(percent, 50, 150)}, up: 45, down: 5},
		"the larger":            {policies: policies{policy(pods, 1, 300), policy(percent, 10, 300)}, up: 22, down: 18},
		"the smaller":           {policies: policies{policy(pods, 1, 300), policy(percent, 10, 300)}, choose: new(autoscalingv2.MinChangePolicySelect), up: 21, down: 19},
		"more than there are":   {policies: policies{policy(pods, 500, 300)}, up: 100, down: 0},
		"most of it is used":    {policies: policies{policy(pods, 12, 600)}, up: 22, down: 18},
	} {
		t.Run(name, func(t *testing.T) {
			rules := &autoscalingv2.HPAScalingRules{SelectPolicy: tt.choose, Policies: tt.policies}
			s := simulation{target: Target{Min: 1, Max: 100}, replicas: []int32{10, 20}}
			assert.Equal(t, tt.up, s.limit(rules, 20, 1), "up")
			s.replicas = []int32{30, 20}
			assert.Equal(t, tt.down, s.limit(rules, 20, -1), "down")
		})
	}
}
