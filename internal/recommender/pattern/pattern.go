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

// Package pattern classifies how a workload uses CPU and memory, and says
// which strategy settings suit that pattern. It is a pure function of the
// usage history, the autoscalers and the safety signals: it never queries
// metrics or Kubernetes.
//
// The thresholds and the profiles are calibrated on synthetic series; see
// TestCalibration and TestProfiles_NextDay.
package pattern

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
)

// Pattern is how a workload uses its resources.
type Pattern string

const (
	// Constrained workloads were OOM killed or throttled: their usage was cut
	// off, so it understates what they need.
	Constrained Pattern = "constrained"
	// HPADriven workloads have a horizontal autoscaler that keeps the usage
	// per pod at a CPU or memory utilization target.
	HPADriven Pattern = "hpaDriven"
	// Seasonal usage repeats every day or every week.
	Seasonal Pattern = "seasonal"
	// Bursty usage has short peaks far above its median.
	Bursty Pattern = "bursty"
	// Steady usage barely changes.
	Steady Pattern = "steady"
	// Irregular usage fits none of the other patterns.
	Irregular Pattern = "irregular"
	// Unknown means there is too little usable history to tell.
	Unknown Pattern = "unknown"
)

// Keys of the evidence.
const (
	EvidenceOOMKills            = "oomKills"
	EvidenceCPUThrottledPercent = "cpuThrottledPercent"
	EvidenceUtilizationTarget   = "utilizationTarget"
	EvidenceHistory             = "history"
	EvidenceMissingHistory      = "missingHistory"
	EvidenceAutocorrelation24h  = "autocorrelation24h"
	EvidenceAutocorrelation7d   = "autocorrelation7d"
	EvidenceDailySwingRatio     = "dailySwingRatio"
	EvidenceWeeklySwingRatio    = "weeklySwingRatio"
	EvidencePeakToMedianRatio   = "peakToMedianRatio"
	EvidenceMaxToMedianRatio    = "maxToMedianRatio"
	EvidenceLevelChangePercent  = "levelChangePercent"
)

const (
	// measuredConfidence is the confidence of patterns that follow from facts
	// rather than from the shape of the usage.
	measuredConfidence = 95
	// unknownPenalty is deducted from the confidence for each input that is
	// missing (OOM kills, throttling, part of the usage history), because it
	// could have led to another pattern.
	unknownPenalty = 15

	// minHistory is the shortest history whose shape is judged.
	minHistory = 24 * time.Hour
	// fullHistory is the history from which its length no longer lowers the
	// confidence: it has seen every day of a week.
	fullHistory = 7 * 24 * time.Hour
	// minHistoryConfidence is the highest confidence at minHistory.
	minHistoryConfidence = 60
)

// Input is what Classify works from.
type Input struct {
	Containers []Container
	// HPAs are the horizontal autoscalers of the workload.
	HPAs []scaling.HPA
}

// Container is the usage history and the safety signals of one container.
type Container struct {
	Name string
	// CPU is the usage in cores and Memory in bytes, over the same window.
	CPU, Memory []prometheus.TimeSeriesPoint
	// OOMKills is the number of OOM kills over that window; nil when unknown.
	OOMKills *int32
	// OOMKillsAtLeast is true when there can be more.
	OOMKillsAtLeast bool
	// ThrottledPercent is the share of CPU periods that were throttled, from
	// 0 to 100; nil when unknown. A container without a CPU limit is never
	// throttled, so callers should pass 0 for it.
	ThrottledPercent *float64
}

// Result is the pattern of a workload.
type Result struct {
	Pattern Pattern
	// Confidence is between 0 and 100.
	Confidence int32
	// Reason explains the pattern and the profile that suits it in one
	// sentence. When the throttling of containers is unknown, a second one
	// starts with ThrottlingNotDetected and names them.
	Reason   string
	Evidence []Evidence
}

// Evidence is a measured value the pattern is based on.
type Evidence struct {
	Key, Label, Value string
}

// Classify returns the pattern of a workload. The first that applies wins:
// constrained, HPA-driven, seasonal, bursty, steady, irregular.
func Classify(in Input) Result {
	r := classify(in)
	r.Reason += undetectedThrottling(in.Containers)
	return r
}

func classify(in Input) Result {
	if r, ok := constrained(in.Containers); ok {
		return r
	}
	signals, penalty := unknownSignals(in.Containers)
	r, ok := hpaDriven(in)
	if !ok {
		r = usagePattern(in.Containers)
	}
	r.Confidence = max(r.Confidence-penalty, 0)
	r.Evidence = append(r.Evidence, signals...)
	return r
}

// Times says how often something happened. More than that can have happened when
// atLeast is true.
func Times(n int32, atLeast bool) string {
	text := fmt.Sprintf("%d times", n)
	switch n {
	case 0:
		text = "not at all"
	case 1:
		text = "once"
	}
	if atLeast {
		text = "at least " + text
	}
	return text
}

// constrained reports whether a container was OOM killed or throttled.
func constrained(containers []Container) (Result, bool) {
	var facts []string
	var evidence []Evidence
	for _, c := range containers {
		var what []string
		if c.OOMKills != nil && *c.OOMKills > 0 {
			what = append(what, "OOM killed "+Times(*c.OOMKills, c.OOMKillsAtLeast))
			value := fmt.Sprint(*c.OOMKills)
			if c.OOMKillsAtLeast {
				value = "at least " + value
			}
			evidence = append(evidence, Evidence{EvidenceOOMKills, "OOM kills of container " + c.Name, value})
		}
		if c.ThrottledPercent != nil && *c.ThrottledPercent >= policy.ThrottledPercent {
			what = append(what, fmt.Sprintf("throttled in %.0f%% of its CPU periods", *c.ThrottledPercent))
			evidence = append(evidence, Evidence{EvidenceCPUThrottledPercent, "Throttled CPU periods of container " + c.Name,
				fmt.Sprintf("%.0f%%", *c.ThrottledPercent)})
		}
		if len(what) > 0 {
			facts = append(facts, fmt.Sprintf("container %s was %s", c.Name, strings.Join(what, " and ")))
		}
	}
	if len(facts) == 0 {
		return Result{}, false
	}
	return Result{
		Pattern:    Constrained,
		Confidence: measuredConfidence,
		Reason: sentence(strings.Join(facts, "; ") +
			", so measured usage understates the need: size with large buffers until the limits no longer hold it back"),
		Evidence: evidence,
	}, true
}

// ThrottlingNotDetected starts the last sentence of a reason, which names the
// containers whose throttling is unknown.
const ThrottlingNotDetected = "CPU throttling was not detected due to lack of signal"

// undetectedThrottling returns the sentence that throttling may have gone
// unnoticed; empty when it is known for every container.
func undetectedThrottling(containers []Container) string {
	var names []string
	for _, c := range containers {
		if c.ThrottledPercent == nil {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	noun := "container"
	if len(names) > 1 {
		noun = "containers"
	}
	return fmt.Sprintf(" %s for %s %s.", ThrottlingNotDetected, noun, strings.Join(names, ", "))
}

// unknownSignals returns the safety signals that are missing for at least one
// container, and how much that lowers the confidence.
func unknownSignals(containers []Container) (evidence []Evidence, penalty int32) {
	var oom, throttling bool
	for _, c := range containers {
		oom = oom || c.OOMKills == nil
		throttling = throttling || c.ThrottledPercent == nil
	}
	if oom {
		evidence = append(evidence, Evidence{EvidenceOOMKills, "OOM kills", "unknown"})
		penalty += unknownPenalty
	}
	if throttling {
		evidence = append(evidence, Evidence{EvidenceCPUThrottledPercent, "Throttled CPU periods", "unknown"})
		penalty += unknownPenalty
	}
	return evidence, penalty
}

// hpaDriven reports whether an autoscaler controls the usage per pod. Like the
// scaling package, it ignores autoscalers that compete with each other and
// ones that cannot change the replica count.
func hpaDriven(in Input) (Result, bool) {
	if len(in.HPAs) != 1 {
		return Result{}, false
	}
	h := in.HPAs[0]
	if h.MinReplicas != nil && h.MaxReplicas != nil && *h.MinReplicas == *h.MaxReplicas {
		return Result{}, false
	}
	var targets []string
	for _, t := range h.Targets {
		if t.AverageUtilization <= 0 || !hasContainer(in.Containers, t.Container) {
			continue
		}
		targets = append(targets, fmt.Sprintf("%d%% %s", t.AverageUtilization, resourceName(t.Resource)))
	}
	if len(targets) == 0 {
		return Result{}, false
	}
	target := strings.Join(targets, " and ")
	return Result{
		Pattern:    HPADriven,
		Confidence: measuredConfidence,
		Reason: fmt.Sprintf("%s %s adds and removes pods to keep them at %s utilization, so a percentile profile is enough: "+
			"requests are sized to that target.", h.Kind, h.Name, target),
		Evidence: []Evidence{{EvidenceUtilizationTarget, fmt.Sprintf("Utilization target of %s %s", h.Kind, h.Name), target}},
	}, true
}

// hasContainer reports whether name is one of containers. A target without a
// container covers the whole pod.
func hasContainer(containers []Container, name string) bool {
	if name == "" {
		return true
	}
	for _, c := range containers {
		if c.Name == name {
			return true
		}
	}
	return false
}

// usagePattern classifies the shape of the usage. A workload is seasonal or
// bursty when any of its series is, and steady only when all of them are.
func usagePattern(containers []Container) Result {
	series, problems := significantSeries(containers)
	if len(series) == 0 {
		return Result{
			Pattern: Unknown,
			Reason:  sentence("the usage pattern is not known yet: " + problems[0]),
		}
	}
	r := shape(series)
	if len(problems) > 0 {
		r.Confidence = max(r.Confidence-unknownPenalty, 0)
		r.Evidence = append(r.Evidence, Evidence{EvidenceMissingHistory, "Missing usage history", strings.Join(problems, "; ")})
	}
	return r
}

// shape classifies series, which must not be empty.
func shape(series []*usageSeries) Result {
	seasonal, bursty, steady := series[0], series[0], series[0]
	for _, s := range series[1:] {
		if s.seasonalMargin() > seasonal.seasonalMargin() {
			seasonal = s
		}
		if s.burstyMargin() > bursty.burstyMargin() {
			bursty = s
		}
		if s.steadyMargin() < steady.steadyMargin() {
			steady = s
		}
	}

	// A pattern is as certain as it holds clearly and as the ones before it
	// clearly do not, whichever is less.
	seasonalMargin, burstyMargin, steadyMargin := seasonal.seasonalMargin(), bursty.burstyMargin(), steady.steadyMargin()
	switch {
	case seasonalMargin >= 0:
		return seasonal.result(Seasonal, seasonalMargin)
	case burstyMargin >= 0:
		return bursty.result(Bursty, min(-seasonalMargin, burstyMargin))
	case steadyMargin >= 0:
		return steady.result(Steady, min(-seasonalMargin, -burstyMargin, steadyMargin))
	default:
		return steady.result(Irregular, min(-seasonalMargin, -burstyMargin, -steadyMargin))
	}
}

// result describes the series that decided the pattern. A certainty of 0 means
// the series is exactly at a threshold, which gives a confidence of 50.
func (s *usageSeries) result(p Pattern, certainty float64) Result {
	confidence := 50 + 50*math.Min(certainty, 1)
	covered := float64(s.span()-minHistory) / float64(fullHistory-minHistory)
	confidence = math.Min(confidence, minHistoryConfidence+(100-minHistoryConfidence)*covered)
	return Result{
		Pattern:    p,
		Confidence: int32(math.Round(math.Max(0, math.Min(confidence, 100)))),
		Reason:     sentence(s.reason(p)),
		Evidence:   s.evidence(),
	}
}

func (s *usageSeries) reason(p Pattern) string {
	switch p {
	case Seasonal:
		cycle := "daily"
		if s.period == week {
			cycle = "weekly"
		}
		return fmt.Sprintf("%s repeats %s (%s autocorrelation %.2f) and peaks at %.1fx its %s low, so a seasonal profile fits better than a flat percentile",
			s.name(), cycle, periodName(s.period), s.autocorrelation, s.swing, cycle)
	case Bursty:
		return fmt.Sprintf("%s is bursty: its P99 is %.1fx its median, so limits need more headroom than requests", s.name(), s.peakRatio())
	case Steady:
		return fmt.Sprintf("usage is steady: %s varies the most, and its P99 is only %.1fx its median, so small buffers are enough", s.name(), s.peakRatio())
	}
	switch what := s.name(); {
	case math.Abs(s.levelChange()) > maxSteadyLevelChange:
		direction := "rose"
		if s.levelChange() < 0 {
			direction = "fell"
		}
		return fmt.Sprintf("%s %s by %.0f%% of its median over the history and does not repeat, so balanced buffers fit best",
			what, direction, 100*math.Abs(s.levelChange()))
	case s.peakRatio() <= maxSteadyPeakRatio:
		return fmt.Sprintf("%s is mostly steady but has rare peaks of up to %.1fx its median, so balanced buffers fit best", what, s.maxRatio())
	default:
		return fmt.Sprintf("%s varies without repeating (P99 is %.1fx its median), so balanced buffers fit best", what, s.peakRatio())
	}
}

func (s *usageSeries) evidence() []Evidence {
	of := " of " + s.name()
	out := []Evidence{{EvidenceHistory, "Usage history", fmt.Sprintf("%.1f days", s.span().Hours()/24)}}
	switch s.period {
	case week:
		out = append(out,
			Evidence{EvidenceAutocorrelation7d, "7d autocorrelation" + of, fmt.Sprintf("%.2f", s.autocorrelation)},
			Evidence{EvidenceWeeklySwingRatio, "Weekly high to low ratio" + of, fmt.Sprintf("%.1f", s.swing)})
	case day:
		out = append(out,
			Evidence{EvidenceAutocorrelation24h, "24h autocorrelation" + of, fmt.Sprintf("%.2f", s.autocorrelation)},
			Evidence{EvidenceDailySwingRatio, "Daily high to low ratio" + of, fmt.Sprintf("%.1f", s.swing)})
	}
	return append(out,
		Evidence{EvidencePeakToMedianRatio, "P99 to median ratio" + of, fmt.Sprintf("%.1f", s.peakRatio())},
		Evidence{EvidenceMaxToMedianRatio, "Maximum to median ratio" + of, fmt.Sprintf("%.1f", s.maxRatio())},
		Evidence{EvidenceLevelChangePercent, "Change of the median from the first to the last quarter" + of, fmt.Sprintf("%+.0f%%", 100*s.levelChange())})
}

func periodName(d time.Duration) string {
	if d == week {
		return "7d"
	}
	return "24h"
}

func sentence(s string) string {
	return strings.ToUpper(s[:1]) + s[1:] + "."
}
