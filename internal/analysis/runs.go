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
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

const (
	// minRuns is how many complete runs a recommendation needs before it may
	// lower anything, and enoughRuns how many it needs to be sure.
	minRuns, enoughRuns = 3, 5
)

// runState is what is known about the runs of a workload whose pods run to
// completion.
type runState struct {
	history *metricsapi.RunHistory
	summary autoscalingv1alpha1.RunSummary
	// complete is the number of runs measured from the start to a successful end.
	complete int
}

// readRuns reads the last runs and returns the highest usage in them as the
// usage of the containers.
func readRuns(ctx context.Context, src metricsapi.Source, in *Input) (*runState, []metricsapi.ContainerMetrics, error) {
	r, ok := src.(metricsapi.RunReader)
	if !ok {
		return nil, nil, metricsapi.ErrNotSupported
	}
	history, err := r.GetRuns(ctx, in.Namespace, in.Workload, in.Window, in.LastRuns)
	if err != nil {
		return nil, nil, err
	}
	out := &runState{history: history}
	windowStart := in.Now().Add(-in.Window)
	usage := map[string]metricsapi.RunUsage{}
	for i := range history.Runs {
		run := &history.Runs[i]
		out.summary.Considered++
		if out.summary.From == nil || run.Start.Before(out.summary.From.Time) {
			out.summary.From = &metav1.Time{Time: run.Start}
		}
		if len(run.Containers) == 0 {
			out.summary.WithoutSamples++
		}
		switch run.State {
		case metricsapi.RunFailed:
			out.summary.Failed++
		case metricsapi.RunUnfinished:
			out.summary.Unfinished++
		default:
			if run.Sampled() && !run.Start.Before(windowStart) {
				out.complete++
			}
		}
		for name, u := range run.Containers {
			highest := usage[name]
			highest.Add(u)
			usage[name] = highest
		}
	}
	out.summary.Complete = int32(out.complete)
	var metrics []metricsapi.ContainerMetrics
	for name, u := range usage {
		m := u.Metrics(name)
		m.Runs = int(out.summary.Considered - out.summary.WithoutSamples)
		if m.P99Memory != nil {
			m.PeakPodMemory, m.MemoryRequestPercentile = m.P99Memory, in.Policy.MemoryRequestPercentile
		}
		metrics = append(metrics, m)
	}
	slices.SortFunc(metrics, func(a, b metricsapi.ContainerMetrics) int { return strings.Compare(a.ContainerName, b.ContainerName) })
	return out, metrics, nil
}

// noRunMetrics explains why there is no usage of runs.
func (r *runState) noRunMetrics(in *Input) error {
	if r.summary.Considered == 0 {
		return fmt.Errorf("%w: no run was seen in the last %s", ErrNoMetrics, spanText(in.Window))
	}
	if r.summary.WithoutSamples < r.summary.Considered {
		return ErrNoMetrics
	}
	return fmt.Errorf("%w: none of the last %d runs has usage samples. They probably ended before the metrics backend measured them; a shorter scrape interval helps",
		ErrNoMetrics, r.summary.Considered)
}

// confidence scores how well the runs represent the workload. A run counts,
// however long the others were ago, so the reasons for other workloads, such as
// a short history or pods that live shortly, don't apply.
func (r *runState) confidence(in *Input, recs []strategy.Recommendation, metrics []metricsapi.ContainerMetrics, safety *safetyState) *autoscalingv1alpha1.AnalysisConfidence {
	written := slices.DeleteFunc(slices.Clone(recs), func(rec strategy.Recommendation) bool {
		_, ok := in.View.Current[rec.ContainerName]
		return !ok
	})
	if len(written) == 0 {
		written = recs
	}
	window := autoscalingv1alpha1.WindowUsage{Window: metav1.Duration{Duration: in.Window}, DataFrom: r.summary.From}
	for _, m := range metrics {
		window.Containers = append(window.Containers, windowUsage(m.ContainerName, m))
	}
	return scored([]*autoscalingv1alpha1.ConfidenceReason{
		r.fewRuns(in), r.withoutSamples(), r.failedRuns(), r.higherBefore(in, written, metrics), r.missingSignals(written, safety),
	}, []autoscalingv1alpha1.WindowUsage{window})
}

func (r *runState) fewRuns(in *Input) *autoscalingv1alpha1.ConfidenceReason {
	if r.complete >= enoughRuns {
		return nil
	}
	impact := 30.0
	if r.complete < minRuns {
		impact = 60
	}
	message := fmt.Sprintf("Only %s in the last %s could be measured until they succeeded.", countRuns(r.complete), spanText(in.Window))
	switch r.complete {
	case 0:
		message = fmt.Sprintf("No run in the last %s could be measured until it succeeded.", spanText(in.Window))
	case 1:
		message = strings.Replace(message, "they succeeded", "it succeeded", 1)
	}
	if in.LastRuns > int(r.summary.Considered) {
		message += " A longer analysis window has more runs."
	}
	return reason(autoscalingv1alpha1.ConfidenceFewRuns, impact, "%s", message)
}

func (r *runState) withoutSamples() *autoscalingv1alpha1.ConfidenceReason {
	n, all := r.summary.WithoutSamples, r.summary.Considered
	if n == 0 {
		return nil
	}
	return reason(autoscalingv1alpha1.ConfidenceRunsWithoutSamples, max(60*float64(n)/float64(all), 5),
		"%d of the last %s have no usage samples, so what they used is unknown. They probably ended before the metrics backend measured them.",
		n, countRuns(int(all)))
}

func (r *runState) failedRuns() *autoscalingv1alpha1.ConfidenceReason {
	n, all := r.summary.Failed, r.summary.Considered
	if n == 0 {
		return nil
	}
	return reason(autoscalingv1alpha1.ConfidenceFailedRuns, max(40*float64(n)/float64(all), 5),
		"%d of the last %s failed, and could have used more if they had not.", n, countRuns(int(all)))
}

// higherBefore finds usage of any run in the window that is far above both that
// of the last ones and what the recommendation covers.
func (r *runState) higherBefore(in *Input, recs []strategy.Recommendation, metrics []metricsapi.ContainerMetrics) *autoscalingv1alpha1.ConfidenceReason {
	var worst *difference
	for i := range recs {
		rec := &recs[i]
		at := slices.IndexFunc(metrics, func(m metricsapi.ContainerMetrics) bool { return m.ContainerName == rec.ContainerName })
		if at < 0 {
			continue
		}
		highest := r.history.Highest[rec.ContainerName].Metrics(rec.ContainerName)
		for _, v := range []struct {
			what          string
			last, highest *resource.Quantity
			covered       *resource.Quantity
			noise         float64
		}{
			{"cpu usage", metrics[at].P99CPU, highest.P99CPU, rec.Requests.CPU, minCPUDifference},
			{"memory usage", metrics[at].P99Memory, highest.P99Memory, rec.Requests.Memory, minMemoryDifference},
		} {
			if v.last == nil || v.highest == nil || v.covered != nil && v.covered.Cmp(*v.highest) >= 0 {
				continue
			}
			a, b := v.last.AsApproximateFloat64(), v.highest.AsApproximateFloat64()
			if b-a < v.noise || b < a*(1+quietExcess) {
				continue
			}
			if excess := min(b/max(a, 1e-3)-1, 100); worst == nil || excess > worst.excess {
				worst = &difference{excess: excess, container: rec.ContainerName, what: v.what, from: v.last, to: v.highest}
			}
		}
	}
	if worst == nil {
		return nil
	}
	return reason(autoscalingv1alpha1.ConfidenceEarlierRuns, 55,
		"An earlier run in the last %s used more than the recommendation covers: the %s of container %s was up to %s, but %s in the last %s.",
		spanText(in.Window), worst.what, worst.container, policy.FormatQuantity(worst.to), policy.FormatQuantity(worst.from), countRuns(int(r.summary.Considered)))
}

func (r *runState) missingSignals(recs []strategy.Recommendation, safety *safetyState) *autoscalingv1alpha1.ConfidenceReason {
	var throttling, ooms bool
	for i := range recs {
		s := safety.signals[recs[i].ContainerName]
		throttling = throttling || s.ThrottledPercent == nil
		ooms = ooms || s.OOMKills == nil
	}
	return missingSignalsReason([]missingSignal{
		{throttling, "cpu throttling"},
		{ooms, "OOM kills"},
		{r.history.PodNamesOnly, "which runs failed or were not measured"},
	})
}

func countRuns(n int) string {
	if n == 1 {
		return "1 run"
	}
	return fmt.Sprintf("%d runs", n)
}

// readRunSafety is readSafety for the runs.
func readRunSafety(ctx context.Context, src metricsapi.Source, in *Input, metrics []metricsapi.ContainerMetrics, logger logr.Logger) safetyState {
	read, err := src.(metricsapi.RunReader).GetRunSignals(ctx, in.Namespace, in.Workload, in.Window)
	failed := err != nil && !errors.Is(err, metricsapi.ErrNotSupported)
	if failed {
		logger.Error(err, "Failed to get all throttling and OOM signals of the runs, not lowering the memory of containers whose OOM kills are unknown")
	}
	return settleSafety(read, in, metrics, failed)
}

// averagePodSeconds returns how long pods of the workload run per day.
func (r *runState) averagePodSeconds(noNewRuns bool) *int64 {
	if noNewRuns {
		return new(int64)
	}
	if v := r.history.PodSecondsPerDay; v != nil && *v >= 0 && *v < math.MaxInt64 {
		return ptr.To(*v)
	}
	return nil
}

// MeasuredRuns returns how many runs that started in in.Window have ended and
// were measured.
func MeasuredRuns(ctx context.Context, src metricsapi.Source, in Input) (int, error) {
	if in.Now == nil {
		in.Now = time.Now
	}
	runs, _, err := readRuns(ctx, src, &in)
	if err != nil {
		return 0, err
	}
	start, n := in.Now().Add(-in.Window), 0
	for i := range runs.history.Runs {
		if run := &runs.history.Runs[i]; run.State != metricsapi.RunUnfinished && run.Sampled() && !run.Start.Before(start) {
			n++
		}
	}
	return n, nil
}
