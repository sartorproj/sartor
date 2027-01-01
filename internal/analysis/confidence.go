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
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// DefaultComparisonWindow is the longer window the usage is compared with.
const DefaultComparisonWindow = 30 * 24 * time.Hour

// The scores from which confidence is high and medium.
const (
	HighConfidence   = 80
	MediumConfidence = 50
)

const (
	// minComparisonRatio is how much longer than the analysis window the
	// comparison window must be to add anything.
	minComparisonRatio = 1.5
	// minOlderHistory is how far usage must go back, in analysis windows, to
	// have something to compare with.
	minOlderHistory = 1.25
	// fullCoverage is the share of the window from which it counts as covered,
	// by usage or by the running version.
	fullCoverage = 0.9
	// quietExcess and busyExcess are the relative differences from which the
	// windows count as different.
	quietExcess, busyExcess = 0.25, 0.5
	// Smaller absolute differences are noise.
	minCPUDifference, minMemoryDifference = 0.02, 32 << 20
)

// confidenceInput is what the score is based on.
type confidenceInput struct {
	window, longer time.Duration
	now            time.Time
	metrics        []metricsapi.ContainerMetrics
	// recs are the recommendations the score is about, and all adds those of
	// containers that are not in the workload's spec and never written, such
	// as injected sidecars.
	recs, all []strategy.Recommendation
	safety    map[string]metricsapi.SafetySignals
	// signals has only nil fields when nothing could be read.
	signals metricsapi.WindowSignals
	// failed is true when a query for them failed, which can hide any reason for a low score.
	failed bool
}

// readConfidence reads how well the window represents the workload and scores
// it. What the source doesn't have, or not for so long a period, lowers the score. After a query
// that failed otherwise, the confidence is low, so that nothing is lowered until it can be read.
func readConfidence(ctx context.Context, src metricsapi.Source, in *Input, metrics []metricsapi.ContainerMetrics,
	recs []strategy.Recommendation, safety *safetyState, logger logr.Logger) *autoscalingv1alpha1.AnalysisConfidence {
	longer := in.ComparisonWindow
	if longer <= 0 {
		longer = DefaultComparisonWindow
	}
	if float64(longer) < minComparisonRatio*float64(in.Window) {
		longer = 0
	}
	ci := confidenceInput{window: in.Window, longer: longer, now: in.Now(), metrics: metrics, all: recs, safety: safety.signals}
	for i := range recs {
		if _, ok := in.View.Current[recs[i].ContainerName]; ok {
			ci.recs = append(ci.recs, recs[i])
		}
	}
	if len(ci.recs) == 0 {
		ci.recs = recs
	}
	if r, ok := src.(metricsapi.WindowSignalReader); ok {
		signals, err := r.GetWindowSignals(ctx, in.Namespace, in.Workload, in.Window, longer)
		if err != nil && !errors.Is(err, metricsapi.ErrNotSupported) {
			logger.Error(err, "Failed to compare the analysis window with a longer one, lowering the confidence")
			ci.failed = !onlyTooLarge(err)
		}
		if signals != nil {
			ci.signals = *signals
		}
	}
	return ci.score()
}

func (ci *confidenceInput) score() *autoscalingv1alpha1.AnalysisConfidence {
	return scored([]*autoscalingv1alpha1.ConfidenceReason{
		ci.history(), ci.rollout(), ci.shortLivedPods(), ci.quietWindow(), ci.windowsDisagree(), ci.missingSignals(),
	}, ci.windows())
}

// Score returns the confidence that is left after the reasons. Some can be nil.
func Score(reasons []*autoscalingv1alpha1.ConfidenceReason) *autoscalingv1alpha1.AnalysisConfidence {
	return scored(reasons, nil)
}

// scored takes the impact of all reasons off the score. Some can be nil.
func scored(all []*autoscalingv1alpha1.ConfidenceReason, windows []autoscalingv1alpha1.WindowUsage) *autoscalingv1alpha1.AnalysisConfidence {
	var reasons []autoscalingv1alpha1.ConfidenceReason
	for _, r := range all {
		if r != nil && r.Impact > 0 {
			reasons = append(reasons, *r)
		}
	}
	sort.SliceStable(reasons, func(i, j int) bool { return reasons[i].Impact > reasons[j].Impact })
	out := &autoscalingv1alpha1.AnalysisConfidence{Score: 100, Reasons: reasons, Windows: windows}
	for _, r := range reasons {
		out.Score -= r.Impact
	}
	out.Score = max(out.Score, 0)
	switch {
	case out.Score >= HighConfidence:
		out.Level = autoscalingv1alpha1.ConfidenceHigh
	case out.Score >= MediumConfidence:
		out.Level = autoscalingv1alpha1.ConfidenceMedium
	default:
		out.Level = autoscalingv1alpha1.ConfidenceLow
	}
	return out
}

// onlyTooLarge tells whether the source refused each query in err for its size, which it does
// every time.
func onlyTooLarge(err error) bool {
	if all, ok := err.(interface{ Unwrap() []error }); ok {
		return !slices.ContainsFunc(all.Unwrap(), func(e error) bool { return !onlyTooLarge(e) })
	}
	var e *metricsapi.TooLargeError
	return errors.As(err, &e)
}

func reason(code string, impact float64, format string, args ...any) *autoscalingv1alpha1.ConfidenceReason {
	return &autoscalingv1alpha1.ConfidenceReason{Code: code, Message: fmt.Sprintf(format, args...), Impact: int32(math.Round(impact))}
}

// dataFrom returns the first sample within the analysis window of the
// container whose usage starts last; nil when that is not known for all.
func (ci *confidenceInput) dataFrom() (string, *time.Time) {
	start := ci.now.Add(-ci.window)
	return ci.latest(func(name string) *time.Time {
		if t := ci.safety[name].OldestSample; t != nil {
			return t
		}
		t := ci.signals.Longer[name].OldestSample
		if t != nil && t.Before(start) {
			t = &start
		}
		return t
	})
}

func (ci *confidenceInput) longerDataFrom() (string, *time.Time) {
	return ci.latest(func(name string) *time.Time { return ci.signals.Longer[name].OldestSample })
}

func (ci *confidenceInput) latest(oldest func(string) *time.Time) (string, *time.Time) {
	var name string
	var out *time.Time
	for i := range ci.recs {
		t := oldest(ci.recs[i].ContainerName)
		if t == nil {
			return "", nil
		}
		if out == nil || t.After(*out) {
			name, out = ci.recs[i].ContainerName, t
		}
	}
	return name, out
}

func (ci *confidenceInput) covered(since time.Time) float64 {
	return min(max(ci.now.Sub(since).Seconds()/ci.window.Seconds(), 0), 1)
}

func (ci *confidenceInput) history() *autoscalingv1alpha1.ConfidenceReason {
	const day = 24 * time.Hour
	name, from := ci.dataFrom()
	if from == nil {
		return nil
	}
	if share := ci.covered(*from); share < fullCoverage {
		impact := 60 * (1 - share)
		if ci.now.Sub(*from) < day {
			impact = max(impact, 60)
		}
		return reason(autoscalingv1alpha1.ConfidenceShortHistory, impact, "Container %s has usage data for only %s of the last %s.",
			name, spanText(ci.now.Sub(*from)), spanText(ci.window))
	}
	if name, from = ci.longerDataFrom(); from != nil && ci.now.Sub(*from).Seconds() < minOlderHistory*ci.window.Seconds() {
		return reason(autoscalingv1alpha1.ConfidenceShortHistory, 10,
			"The usage of container %s goes back only %s, so there is nothing before the analysis window to compare it with.",
			name, spanText(ci.now.Sub(*from)))
	}
	return nil
}

func (ci *confidenceInput) rollout() *autoscalingv1alpha1.ConfidenceReason {
	at, what := ci.signals.LastRollout, "The newest version was rolled out"
	if at == nil {
		at, what = ci.signals.OldestPod, "The oldest running pod was created"
	}
	if at == nil {
		return nil
	}
	// Without usage from before the rollout there is nothing outdated in it;
	// history covers what is missing.
	if _, from := ci.dataFrom(); from != nil && !from.Before(at.Add(-time.Hour)) {
		return nil
	}
	share := ci.covered(*at)
	if share >= fullCoverage {
		return nil
	}
	return reason(autoscalingv1alpha1.ConfidenceRecentRollout, 25*(1-share),
		"%s %s ago, so part of the usage in the last %s can be from an earlier version.", what, spanText(ci.now.Sub(*at)), spanText(ci.window))
}

func (ci *confidenceInput) shortLivedPods() *autoscalingv1alpha1.ConfidenceReason {
	pods, short := ci.signals.Pods, ci.signals.ShortLivedPods
	if pods == nil || short == nil || *short == 0 || 2**short < *pods {
		return nil
	}
	return reason(autoscalingv1alpha1.ConfidenceShortLivedPods, 15,
		"%d of the %d pods in the last %s lived for less than an hour, so startup usage weighs heavily.", *short, *pods, spanText(ci.window))
}

// difference is how far one usage value exceeds the same one in the other
// window.
type difference struct {
	excess    float64
	container string
	what      string
	from, to  *resource.Quantity
}

// largest returns the largest relative excess of to over from that is
// relevant; nil without any.
func (ci *confidenceInput) largest(minExcess float64, pick func(rec *strategy.Recommendation, window, longer *resource.Quantity, limit strategy.Value) (from, to *resource.Quantity)) *difference {
	var out *difference
	for i := range ci.recs {
		rec := &ci.recs[i]
		longer, ok := ci.signals.Longer[rec.ContainerName]
		j := slices.IndexFunc(ci.metrics, func(m metricsapi.ContainerMetrics) bool { return m.ContainerName == rec.ContainerName })
		if !ok || j < 0 {
			continue
		}
		window := ci.metrics[j]
		for _, v := range []struct {
			what           string
			window, longer *resource.Quantity
			covers         strategy.Value
			noise          float64
		}{
			{"P95 cpu usage", window.P95CPU, longer.P95CPU, strategy.CPURequest, minCPUDifference},
			{"P99 cpu usage", window.P99CPU, longer.P99CPU, strategy.CPULimit, minCPUDifference},
			{"P95 memory usage", window.P95Memory, longer.P95Memory, strategy.MemoryRequest, minMemoryDifference},
			{"P99 memory usage", window.P99Memory, longer.P99Memory, strategy.MemoryLimit, minMemoryDifference},
		} {
			from, to := pick(rec, v.window, v.longer, v.covers)
			if from == nil || to == nil {
				continue
			}
			a, b := from.AsApproximateFloat64(), to.AsApproximateFloat64()
			if b-a < v.noise || b < a*(1+minExcess) {
				continue
			}
			// Idle containers have a usage of zero.
			excess := min(b/max(a, 1e-3)-1, 100)
			if out == nil || excess > out.excess {
				out = &difference{excess: excess, container: rec.ContainerName, what: v.what, from: from, to: to}
			}
		}
	}
	return out
}

func (ci *confidenceInput) quietWindow() *autoscalingv1alpha1.ConfidenceReason {
	d := ci.largest(quietExcess, func(rec *strategy.Recommendation, window, longer *resource.Quantity, covers strategy.Value) (*resource.Quantity, *resource.Quantity) {
		recommended := covers.Get(rec)
		switch {
		case recommended != nil:
		case covers == strategy.CPULimit:
			recommended = strategy.CPURequest.Get(rec)
		case covers == strategy.MemoryLimit:
			recommended = strategy.MemoryRequest.Get(rec)
		}
		if recommended != nil && longer != nil && recommended.Cmp(*longer) >= 0 {
			return nil, nil
		}
		return window, longer
	})
	if d == nil {
		return nil
	}
	return reason(autoscalingv1alpha1.ConfidenceQuietWindow, min(max(50*d.excess, 15), 55),
		"Usage was lower than usual in the last %s: the %s of container %s was %s, but %s over the last %s, which is more than the recommendation covers.",
		spanText(ci.window), d.what, d.container, policy.FormatQuantity(d.from), policy.FormatQuantity(d.to), spanText(ci.longer))
}

func (ci *confidenceInput) windowsDisagree() *autoscalingv1alpha1.ConfidenceReason {
	d := ci.largest(busyExcess, func(_ *strategy.Recommendation, window, longer *resource.Quantity, _ strategy.Value) (*resource.Quantity, *resource.Quantity) {
		return longer, window
	})
	if d == nil {
		return nil
	}
	return reason(autoscalingv1alpha1.ConfidenceWindowsDisagree, min(max(20*d.excess, 10), 25),
		"Usage was higher than usual in the last %s: the %s of container %s was %s, but %s over the last %s.",
		spanText(ci.window), d.what, d.container, policy.FormatQuantity(d.to), policy.FormatQuantity(d.from), spanText(ci.longer))
}

func (ci *confidenceInput) missingSignals() *autoscalingv1alpha1.ConfidenceReason {
	var throttling, ooms, usage bool
	for i := range ci.recs {
		s := ci.safety[ci.recs[i].ContainerName]
		throttling = throttling || s.ThrottledPercent == nil
		ooms = ooms || s.OOMKills == nil
		_, ok := ci.signals.Longer[ci.recs[i].ContainerName]
		usage = usage || (ci.longer > 0 && !ok)
	}
	if ci.failed {
		return reason(autoscalingv1alpha1.ConfidenceMissingSignals, 100-MediumConfidence+1,
			"A query failed, so it isn't known now how the usage compares with earlier weeks, or how long the pods have run.")
	}
	_, from := ci.dataFrom()
	return missingSignalsReason([]missingSignal{
		{throttling, "cpu throttling"},
		{ooms, "OOM kills"},
		{usage, "how the usage compares with earlier weeks"},
		{from == nil && !usage, "how far back the usage goes"},
	})
}

type missingSignal struct {
	missing bool
	text    string
}

func missingSignalsReason(signals []missingSignal) *autoscalingv1alpha1.ConfidenceReason {
	var missing []string
	for _, m := range signals {
		if m.missing {
			missing = append(missing, m.text)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return reason(autoscalingv1alpha1.ConfidenceMissingSignals, float64(10*len(missing)), "The metrics backend does not tell: %s.", strings.Join(missing, ", "))
}

func (ci *confidenceInput) windows() []autoscalingv1alpha1.WindowUsage {
	window := autoscalingv1alpha1.WindowUsage{Window: metav1.Duration{Duration: ci.window}}
	longer := autoscalingv1alpha1.WindowUsage{Window: metav1.Duration{Duration: ci.longer}}
	for i := range ci.all {
		name := ci.all[i].ContainerName
		for _, m := range ci.metrics {
			if m.ContainerName == name {
				window.Containers = append(window.Containers, windowUsage(name, m))
			}
		}
		if u, ok := ci.signals.Longer[name]; ok {
			longer.Containers = append(longer.Containers, windowUsage(name, u.ContainerMetrics))
		}
	}
	if _, from := ci.dataFrom(); from != nil {
		window.DataFrom = &metav1.Time{Time: *from}
	}
	if _, from := ci.longerDataFrom(); from != nil {
		longer.DataFrom = &metav1.Time{Time: *from}
	}
	out := []autoscalingv1alpha1.WindowUsage{window}
	if len(longer.Containers) > 0 {
		out = append(out, longer)
	}
	return out
}

func windowUsage(name string, m metricsapi.ContainerMetrics) autoscalingv1alpha1.ContainerWindowUsage {
	return autoscalingv1alpha1.ContainerWindowUsage{Name: name, P95CPU: m.P95CPU, P99CPU: m.P99CPU, P95Memory: m.P95Memory, P99Memory: m.P99Memory}
}

// spanText renders a duration in the unit that fits, rounded down.
func spanText(d time.Duration) string {
	const day = 24 * time.Hour
	count := func(n time.Duration, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return fmt.Sprintf("%d %ss", n, unit)
	}
	switch {
	case d >= 2*day:
		return count(d/day, "day")
	case d >= time.Hour:
		return count(d/time.Hour, "hour")
	}
	return count(max(d, 0)/time.Minute, "minute")
}
