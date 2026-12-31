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

package engine

import (
	"hash/fnv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

const (
	// DefaultRequeueInterval is the retry interval after a failed reconciliation.
	DefaultRequeueInterval = 5 * time.Minute
	// DefaultAnalysisInterval is the default minimum time between analyses of
	// an unchanged Tailoring (--analysis-interval).
	DefaultAnalysisInterval = 6 * time.Hour

	// maxStartupSpread bounds the window over which first analyses (new
	// Tailorings, or overdue ones after a controller start) are spread.
	maxStartupSpread = 10 * time.Minute
)

// spreadOffset returns the Tailoring's stable offset in [0, 1), used to spread
// analyses of many Tailorings over time instead of querying all at once.
func (e *Engine) spreadOffset(t *autoscalingv1alpha1.Tailoring) float64 {
	if e.Jitter != nil {
		return e.Jitter(t)
	}
	return SpreadOffset(t)
}

// SpreadOffset is the offset of t without an Engine.Jitter.
func SpreadOffset(t *autoscalingv1alpha1.Tailoring) float64 {
	key := string(t.UID)
	if key == "" {
		key = t.Namespace + "/" + t.Name
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return float64(h.Sum64()%10000) / 10000
}

func scale(d time.Duration, f float64) time.Duration {
	return time.Duration(float64(d) * f)
}

// startupSpread is the window for first analyses: a tenth of the interval, at
// most maxStartupSpread.
func (e *Engine) startupSpread() time.Duration {
	return min(e.analysisInterval()/10, maxStartupSpread)
}

// failureBackoff is the wait after the n-th consecutive failure:
// DefaultRequeueInterval doubled per failure, capped at the analysis interval.
func (e *Engine) failureBackoff(failures int32) time.Duration {
	interval := e.analysisInterval()
	if failures < 1 {
		failures = 1
	}
	if failures > 20 {
		return interval
	}
	return min(DefaultRequeueInterval<<(failures-1), interval)
}

// nextAnalysisAt returns when the Tailoring is due for its next analysis.
// Spec changes do not make it due earlier: they are picked up by the next
// scheduled analysis, so edits never cause extra queries. Only a change of the
// target does, once, because nothing in the status applies to the new one.
func (e *Engine) nextAnalysisAt(t *autoscalingv1alpha1.Tailoring) time.Time {
	// The status is about another workload, and so is its schedule.
	if t.TargetChanged() {
		return e.Clock()
	}
	o := e.spreadOffset(t)
	var due time.Time
	switch last := t.Status.LastAnalysis; {
	case t.Status.ConsecutiveFailures > 0 && t.Status.NextAnalysisTime != nil:
		due = t.Status.NextAnalysisTime.Time
	case last != nil && !last.Timestamp.IsZero():
		due = last.Timestamp.Add(e.analysisInterval() + scale(e.analysisInterval()/10, o))
		// Git can have asked to try again sooner.
		if next := t.Status.NextAnalysisTime; e.GitLog != nil && next != nil && next.Time.Before(due) {
			due = next.Time
		}
	default:
		due = t.CreationTimestamp.Add(scale(e.startupSpread(), o))
	}
	// Analyses that fell due while the controller was down are spread after
	// its start instead of all running at once.
	if !e.StartedAt.IsZero() && due.Before(e.StartedAt) {
		due = e.StartedAt.Add(scale(e.startupSpread(), o))
	}
	return due
}

// analysisDueIn returns how long until the Tailoring needs a new analysis;
// zero means now.
func (e *Engine) analysisDueIn(t *autoscalingv1alpha1.Tailoring) time.Duration {
	remaining := e.nextAnalysisAt(t).Sub(e.Clock())
	if remaining <= 0 {
		return 0
	}
	if limit := e.analysisInterval() + e.analysisInterval()/10; remaining > limit {
		// Timestamp in the future (clock skew): wait at most one interval.
		return e.analysisInterval()
	}
	return remaining
}

// scheduleRetry records a failed analysis and returns the backoff until the
// next attempt.
func (e *Engine) scheduleRetry(t *autoscalingv1alpha1.Tailoring) time.Duration {
	t.Status.ConsecutiveFailures++
	backoff := e.failureBackoff(t.Status.ConsecutiveFailures)
	wait := backoff + scale(backoff/10, e.spreadOffset(t))
	next := e.Clock().Add(wait)
	t.Status.NextAnalysisTime = &metav1.Time{Time: next}
	return wait
}
