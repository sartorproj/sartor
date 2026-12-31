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

package analysis

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
)

// ThrottlingRegression is by how many percentage points the throttled share of
// a container has to grow for a change to count as a regression.
const ThrottlingRegression = 10

// ReadSignals returns the safety signals of the last in.Window for the limits
// in in.View. Containers nothing is known about are left out, which is all of
// them when src can't provide signals. A failed query is an error.
func ReadSignals(ctx context.Context, src metricsapi.Source, in Input) ([]autoscalingv1alpha1.ContainerSignals, error) {
	var read map[string]metricsapi.SafetySignals
	var err error
	if runs, ok := src.(metricsapi.RunReader); ok && in.LastRuns > 0 {
		read, err = runs.GetRunSignals(ctx, in.Namespace, in.Workload, in.Window)
	} else if r, ok := src.(metricsapi.SafetySignalReader); ok {
		read, err = r.GetSafetySignals(ctx, in.Namespace, in.Workload, in.Window)
	} else {
		return nil, nil
	}
	switch {
	case errors.Is(err, metricsapi.ErrNotSupported):
		return nil, nil
	case err != nil:
		return nil, err
	}
	st := settleSafety(read, &in, nil, false)
	return st.containerSignals(), nil
}

// SignalPeriod is the signals of a workload's containers over a period.
type SignalPeriod struct {
	Signals []autoscalingv1alpha1.ContainerSignals
	Length  time.Duration
	// Runs is true for pods that run to completion.
	Runs bool
}

// mostKills returns how many OOM kills s can stand for, given its restarts. A kill that
// ends a pod of a run is no restart, so both count there.
func (p SignalPeriod) mostKills(s *autoscalingv1alpha1.ContainerSignals) float64 {
	switch {
	case s.Restarts == nil:
		return math.Inf(1)
	case p.Runs:
		return float64(*s.Restarts) + float64(*s.OOMKills)
	}
	return float64(max(*s.Restarts, *s.OOMKills))
}

func (p SignalPeriod) container(name string) autoscalingv1alpha1.ContainerSignals {
	for _, s := range p.Signals {
		if s.Name == name {
			return s
		}
	}
	return autoscalingv1alpha1.ContainerSignals{Name: name}
}

// SignalComparison is what changed for a workload between two periods.
type SignalComparison struct {
	// MoreOOMKills and MoreThrottling describe the containers that were
	// OOM-killed more often, or throttled more.
	MoreOOMKills, MoreThrottling []string
	// Unknown describes the signals that can't be compared.
	Unknown []string
	// OOMKills is the number of OOM kills after the change, and OOMKillsAtLeast
	// whether there can be more.
	OOMKills        int32
	OOMKillsAtLeast bool
}

// CompareSignals compares the periods before and after a change of the named
// containers. OOM kills are compared with as many as a period of the same
// length had before, rounded up; none before means none are expected. When only
// the least number is known, the restarts tell how many there can have been. It is
// unknown whether there were more when that decides it.
func CompareSignals(containers []string, before, after SignalPeriod) SignalComparison {
	var out SignalComparison
	for _, name := range containers {
		b, a := before.container(name), after.container(name)
		switch {
		case b.OOMKills == nil || a.OOMKills == nil:
			out.Unknown = append(out.Unknown, fmt.Sprintf("OOM kills of container %s %s the change", name, unknownSide(b.OOMKills, a.OOMKills)))
		default:
			out.OOMKills += *a.OOMKills
			expected, possible := 0.0, math.Inf(1)
			if before.Length > 0 {
				share := float64(after.Length) / float64(before.Length)
				expected = math.Ceil(float64(*b.OOMKills) * share)
				possible = math.Ceil(before.mostKills(&b) * share)
			}
			out.OOMKillsAtLeast = out.OOMKillsAtLeast || a.OOMKillsAtLeast
			switch more := float64(*a.OOMKills) > expected; {
			case more && (!b.OOMKillsAtLeast || float64(*a.OOMKills) > possible):
				out.MoreOOMKills = append(out.MoreOOMKills, fmt.Sprintf("Container %s was OOM-killed %s in the %s after the rollout and %s in the %s before the change.",
					name, pattern.Times(*a.OOMKills, a.OOMKillsAtLeast), spanText(after.Length), pattern.Times(*b.OOMKills, b.OOMKillsAtLeast), spanText(before.Length)))
			case more:
				out.Unknown = append(out.Unknown, fmt.Sprintf("exact number of OOM kills of container %s before the change", name))
			case a.OOMKillsAtLeast && after.mostKills(&a) > expected:
				out.Unknown = append(out.Unknown, fmt.Sprintf("exact number of OOM kills of container %s after the change", name))
			}
		}
		switch {
		case b.CPUThrottledPercent == nil || a.CPUThrottledPercent == nil:
			out.Unknown = append(out.Unknown, fmt.Sprintf("cpu throttling of container %s %s the change", name, unknownSide(b.CPUThrottledPercent, a.CPUThrottledPercent)))
		case *a.CPUThrottledPercent-*b.CPUThrottledPercent >= ThrottlingRegression:
			out.MoreThrottling = append(out.MoreThrottling, fmt.Sprintf("Container %s was throttled in %d%% of its cpu periods after the rollout and in %d%% before the change.",
				name, *a.CPUThrottledPercent, *b.CPUThrottledPercent))
		}
	}
	return out
}

// Result returns the phase of a change whose observation is over, and why.
func (c SignalComparison) Result(observed time.Duration) (autoscalingv1alpha1.VerificationPhase, string) {
	if worse := append(append([]string{}, c.MoreOOMKills...), c.MoreThrottling...); len(worse) > 0 {
		return autoscalingv1alpha1.VerificationRegressed, strings.Join(worse, " ")
	}
	if len(c.Unknown) > 0 {
		return autoscalingv1alpha1.VerificationInconclusive, "The metrics don't report the " + strings.Join(c.Unknown, ", the ") + "."
	}
	if c.OOMKills > 0 {
		return autoscalingv1alpha1.VerificationVerified, fmt.Sprintf(
			"OOM-killed %s in the %s after the rollout, not more often than before the change, and no added cpu throttling.",
			pattern.Times(c.OOMKills, c.OOMKillsAtLeast), spanText(observed))
	}
	return autoscalingv1alpha1.VerificationVerified, fmt.Sprintf("No OOM kills and no added cpu throttling in the %s after the rollout.", spanText(observed))
}

func unknownSide(before, after *int32) string {
	switch {
	case before == nil && after == nil:
		return "before and after"
	case before == nil:
		return "before"
	}
	return "after"
}
