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

package gpu

import (
	"fmt"
	"math"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
)

// ConfidenceLimited means that a kind of recommendation is never more certain
// than this, whatever the metrics say.
const ConfidenceLimited = "Limited"

// enoughRuns is the number of finished runs from which more don't matter.
const enoughRuns = 5

// limits are the levels a kind can't go above, and why.
var limits = map[Kind]struct {
	level  autoscalingv1alpha1.ConfidenceLevel
	reason string
}{
	KindMostlyIdle:  {autoscalingv1alpha1.ConfidenceMedium, "The GPU was in use at times, so check when it is needed."},
	KindFewerGPUs:   {autoscalingv1alpha1.ConfidenceMedium, "Metrics can't show whether the application works with fewer GPUs."},
	KindSmallerGPU:  {autoscalingv1alpha1.ConfidenceMedium, "Metrics can't show how much longer requests take on a slower GPU."},
	KindMIG:         {autoscalingv1alpha1.ConfidenceMedium, "Metrics can't show how much longer requests take on a part of a GPU."},
	KindTimeSlicing: {autoscalingv1alpha1.ConfidenceLow, "Pods that share a GPU by time-slicing are not isolated from each other."},
}

func because(code string, impact float64, format string, args ...any) *autoscalingv1alpha1.ConfidenceReason {
	return &autoscalingv1alpha1.ConfidenceReason{Code: code, Message: fmt.Sprintf(format, args...), Impact: int32(math.Round(impact))}
}

func percent(share float64) string { return fmt.Sprintf("%.3g%%", 100*share) }

// confidence scores the evidence for a recommendation of the kind.
func (e *evaluation) confidence(kind Kind) *autoscalingv1alpha1.AnalysisConfidence {
	reasons := []*autoscalingv1alpha1.ConfidenceReason{
		e.history(), e.runs(), e.rollout(), e.coverage(), e.engineMetric(), e.longerWindow(kind),
	}
	limit, ok := limits[kind]
	if !ok {
		return analysis.Score(reasons)
	}
	highest := int32(analysis.HighConfidence - 1)
	if limit.level == autoscalingv1alpha1.ConfidenceLow {
		highest = analysis.MediumConfidence - 1
	}
	if over := analysis.Score(reasons).Score - highest; over > 0 {
		reasons = append(reasons, because(ConfidenceLimited, float64(over), "%s", limit.reason))
	}
	return analysis.Score(reasons)
}

// windowShare is the part of the window since t.
func (e *evaluation) windowShare(t time.Time) float64 {
	return min(max(e.in.Now.Sub(t).Seconds()/e.in.Window.Seconds(), 0), 1)
}

func (e *evaluation) history() *autoscalingv1alpha1.ConfidenceReason {
	if e.w.Completes {
		return nil
	}
	share := e.windowShare(e.usage.First)
	if share >= minCoverage {
		return nil
	}
	return because(autoscalingv1alpha1.ConfidenceShortHistory, 60*(1-share), "GPU metrics cover %s of the analysis window.", percent(share))
}

func (e *evaluation) runs() *autoscalingv1alpha1.ConfidenceReason {
	if !e.w.Completes || e.w.Finished >= enoughRuns {
		return nil
	}
	return because(autoscalingv1alpha1.ConfidenceFewRuns, 30, "Only %d runs finished in the analysis window.", e.w.Finished)
}

func (e *evaluation) rollout() *autoscalingv1alpha1.ConfidenceReason {
	if e.w.Completes || e.w.Changed == nil {
		return nil
	}
	share := e.windowShare(*e.w.Changed)
	if share >= minCoverage {
		return nil
	}
	return because(autoscalingv1alpha1.ConfidenceRecentRollout, 25*(1-share),
		"The oldest running pod is from the last %s of the analysis window, so part of the usage is from earlier pods.", percent(share))
}

func (e *evaluation) coverage() *autoscalingv1alpha1.ConfidenceReason {
	missing := 1 - e.usage.Coverage
	if missing <= 0 {
		return nil
	}
	return because(autoscalingv1alpha1.ConfidenceMissingSignals, 100*missing, "%s of the time the pods ran has no GPU metrics.", percent(missing))
}

func (e *evaluation) engineMetric() *autoscalingv1alpha1.ConfidenceReason {
	if e.usage.EngineMetric {
		return nil
	}
	return because(autoscalingv1alpha1.ConfidenceMissingSignals, 15,
		"The graphics engine activity is not collected, so the coarser GPU utilization is used.")
}

// longerWindow compares the usage with that of a longer window.
func (e *evaluation) longerWindow(kind Kind) *autoscalingv1alpha1.ConfidenceReason {
	longer := e.usage.LongerBusyShare
	if longer == nil || !(*longer >= 0 && *longer <= 1.01) {
		return because(autoscalingv1alpha1.ConfidenceMissingSignals, 10, "The usage could not be compared with a longer window.")
	}
	more := *longer - e.usage.BusyShare
	if more <= 0 {
		return nil
	}
	impact := min(200*more, 55)
	// Over the longer window the rule would not have applied.
	if kind == KindIdle && *longer > idleShare || kind == KindMostlyIdle && *longer > mostlyIdleShare {
		impact = max(impact, 25)
	}
	return because(autoscalingv1alpha1.ConfidenceQuietWindow, impact,
		"The GPUs were busy %s of the time in the longer window, and %s in the analysis window.", percent(*longer), percent(e.usage.BusyShare))
}
