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
	"math"
	"time"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
)

// Target is how a workload is scaled.
type Target struct {
	// CPUPerPod is the usage in cores of a pod at which the autoscaler has as many
	// pods as it wants, and CPURequest what each pod requests.
	CPUPerPod, CPURequest float64
	Min, Max              int32
	// Behavior is that of the HorizontalPodAutoscaler, or nil for the default one.
	Behavior *autoscalingv2.HorizontalPodAutoscalerBehavior
}

// Pods returns how many pods a load needs.
func (t Target) Pods(load float64) int32 {
	return int32(min(max(need(load, t.CPUPerPod), float64(t.Min)), float64(t.Max)))
}

// need doesn't round up what is only more because of floating-point arithmetic.
func need(load, perPod float64) float64 { return math.Ceil(load/perPod - 1e-9) }

// enough returns the usage per ready pod above which there are too few: 90% of the
// request. Targets above 70% leave less room than that, or none, so there it is as far
// above the target as 90% is above 70%.
func (t Target) enough() float64 { return max(0.9*t.CPURequest, t.CPUPerPod*9/7) }

// The defaults of the HorizontalPodAutoscaler.
const (
	tolerance            = 0.1
	defaultStabilization = int32(300)
)

// simulation is an autoscaler and the pods it has, in steps of Step.
type simulation struct {
	target Target
	lead   int
	ready  int32
	// starting has the pods that become ready in the next steps, the next ones first.
	starting []int32
	// replicas and wanted are those of the steps so far.
	replicas, wanted []int32
}

func (s *simulation) total() int32 {
	n := s.ready
	for _, p := range s.starting {
		n += p
	}
	return n
}

// run moves on by one step. live is the load that the autoscaler sees now, and
// forecast the one it is told to expect, or 0.
func (s *simulation) run(live, forecast float64) {
	s.ready += s.starting[0]
	copy(s.starting, s.starting[1:])
	s.starting[s.lead-1] = 0

	now := s.total()
	want := int32(0)
	for _, load := range []float64{live, forecast} {
		pods := s.target.Pods(load)
		if math.Abs(load/(s.target.CPUPerPod*float64(now))-1) <= tolerance {
			pods = now
		}
		want = max(want, pods)
	}
	want = min(max(want, s.target.Min), s.target.Max)
	s.wanted = append(s.wanted, want)
	var up, down *autoscalingv2.HPAScalingRules
	if b := s.target.Behavior; b != nil {
		up, down = b.ScaleUp, b.ScaleDown
	}
	switch {
	case want > now:
		want = max(now, min(want, s.stabilized(up, 0), s.limit(up, now, 1)))
		s.starting[s.lead-1] += want - now
	case want < now:
		want = min(now, max(want, s.stabilized(down, defaultStabilization), s.limit(down, now, -1)))
		s.remove(now - want)
	}
	s.replicas = append(s.replicas, want)
}

// remove takes away the pods that need the longest to be ready first.
func (s *simulation) remove(n int32) {
	for i := len(s.starting) - 1; i >= 0 && n > 0; i-- {
		gone := min(n, s.starting[i])
		s.starting[i] -= gone
		n -= gone
	}
	s.ready -= n
}

func stepsOf(seconds int32) int { return int((time.Duration(seconds)*time.Second + Step - 1) / Step) }

// stabilized returns what the autoscaler wanted at least, or at most for scaling
// up, during the stabilization window.
func (s *simulation) stabilized(rules *autoscalingv2.HPAScalingRules, seconds int32) int32 {
	up := seconds == 0
	if rules != nil && rules.StabilizationWindowSeconds != nil {
		seconds = *rules.StabilizationWindowSeconds
	}
	n := len(s.wanted)
	out := s.wanted[n-1]
	for _, w := range s.wanted[max(0, n-1-stepsOf(seconds)):] {
		if up {
			out = min(out, w)
		} else {
			out = max(out, w)
		}
	}
	return out
}

// limit returns how far the policies of rules let the autoscaler go in this step.
// The default ones allow at least 20 times as many pods, or none, within a step.
func (s *simulation) limit(rules *autoscalingv2.HPAScalingRules, now int32, sign float64) int32 {
	open := s.target.Max
	if sign < 0 {
		open = 0
	}
	if rules == nil {
		return open
	}
	least := false
	if p := rules.SelectPolicy; p != nil {
		if *p == autoscalingv2.DisabledPolicySelect {
			return now
		}
		least = *p == autoscalingv2.MinChangePolicySelect
	}
	if len(rules.Policies) == 0 {
		return open
	}
	var change float64
	for i, p := range rules.Policies {
		// A policy limits the change since the start of its period.
		from := now
		if back := stepsOf(p.PeriodSeconds); back > 1 && len(s.replicas) > 0 {
			from = s.replicas[max(0, len(s.replicas)-back)]
		}
		periods := max(1, Step.Seconds()/float64(max(p.PeriodSeconds, 1)))
		c := float64(p.Value) * math.Floor(periods)
		if p.Type == autoscalingv2.PercentScalingPolicy {
			c = sign * float64(from) * (math.Pow(max(0, 1+sign*float64(p.Value)/100), math.Floor(periods)) - 1)
			c = math.Ceil(c - 1e-9)
		}
		c -= sign * float64(now-from)
		if i == 0 || least == (c < change) {
			change = c
		}
	}
	return int32(min(max(float64(now)+sign*max(change, 0), 0), float64(s.target.Max)))
}

// outcome is what replaying a load gave.
type outcome struct {
	badMinutes int32
	podHours   float64
}

// simulate scales the workload on load[from:], with the forecast for the highest load
// within the lead at each step, or without one if it is nil.
func simulate(load []float64, from int, forecast []float64, target Target, lead int) (o outcome) {
	seen := Load{Values: load[:from]}.last()
	s := simulation{target: target, lead: lead, ready: target.Pods(seen), starting: make([]int32, lead)}
	for i := from; i < len(load); i++ {
		expected := 0.0
		if forecast != nil && !math.IsNaN(forecast[i-from]) {
			expected = forecast[i-from]
		}
		// The autoscaler sees each value a step late.
		s.run(seen, expected)
		if v := load[i]; !math.IsNaN(v) {
			if v > target.enough()*float64(s.ready) {
				o.badMinutes += int32(Step / time.Minute)
			}
			seen = v
		}
		o.podHours += float64(s.total()) * Step.Hours()
	}
	return o
}

// highest returns the highest value of the lead that starts at i, or NaN.
func highest(values []float64, i, lead int) float64 {
	out := math.NaN()
	for _, v := range values[i:min(i+lead+1, len(values))] {
		if !math.IsNaN(v) && !(v <= out) {
			out = v
		}
	}
	return out
}

// tested is a method that was tested on a past week.
type tested struct {
	method Method
	// errorPercent is NaN when the method can't be used.
	errorPercent float64
	outcome
}

// test makes the forecasts of the last week of l again, each only from what was known
// then, and scales the workload with them.
func test(ctx context.Context, m Method, l Load, target Target, lead int) (tested, error) {
	n := len(l.Values)
	from := n - int(testPeriod/Step)
	expected := make([]float64, n-from)
	off, sum, missing := 0.0, 0.0, 0
	for i := from; i < n; i += stepsPerHour {
		if err := ctx.Err(); err != nil {
			return tested{}, err
		}
		values, err := predict(ctx, m, l.until(i), stepsPerHour+lead)
		for j := i; j < min(i+stepsPerHour, n); j++ {
			if err != nil {
				expected[j-from] = math.NaN()
				missing++
				continue
			}
			expected[j-from] = highest(values, j-i, lead)
			if real := highest(l.Values, j, lead); !math.IsNaN(real) {
				off += math.Abs(expected[j-from] - real)
				sum += real
			}
		}
	}
	t := tested{method: m, errorPercent: math.NaN()}
	if err := ctx.Err(); err != nil {
		return t, err
	}
	if float64(missing) <= maxMissing*float64(len(expected)) && sum > 0 {
		t.errorPercent = 100 * off / sum
		t.outcome = simulate(l.Values, from, expected, target, lead)
	}
	return t, nil
}
