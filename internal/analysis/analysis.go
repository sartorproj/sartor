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

// Package analysis turns the usage metrics and the state of a workload into a
// recommendation. It only reads from the metrics source: it never writes to
// Kubernetes or Git.
package analysis

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// DefaultWindow is the usage window callers analyze when none is configured.
const DefaultWindow = 7 * 24 * time.Hour

// ErrNoMetrics means the source has no usage samples for the workload.
var ErrNoMetrics = errors.New("no metrics found for target workload")

// CalculationError means the strategy could not calculate a recommendation,
// for example because its parameters are invalid.
type CalculationError struct{ Err error }

func (e *CalculationError) Error() string { return e.Err.Error() }

func (e *CalculationError) Unwrap() error { return e.Err }

// Input is everything an analysis needs besides the metrics.
type Input struct {
	Namespace         string
	Workload          metricsapi.Workload
	View              WorkloadView
	Window            time.Duration
	ExcludeContainers []string
	// Containers limits the analysis to these containers; nil means all.
	Containers []string
	// LastRuns is set for pods that run to completion. They are sized from the
	// highest usage in that many of the last runs in Window.
	LastRuns int
	// WriteBackType decides whether recommended VPA bounds can be written.
	WriteBackType autoscalingv1alpha1.WriteBackType

	Strategy            string
	Parameters          map[string]interface{}
	EnablePeakDetection bool
	EnableNormalization bool
	Policy              policy.Config
	// SafetyRails already include the override of the FitProfile.
	SafetyRails recommender.SafetyRails
	// MinChangePercent is the change from which a workload counts as over- or
	// under-provisioned; DefaultMinChangePercent when zero.
	MinChangePercent int32
	// Profile asks for a recommendation of strategy settings, which costs up
	// to two range queries; nil skips it.
	Profile *ProfileOptions
	// ComparisonWindow is the longer window the usage is compared with;
	// DefaultComparisonWindow when zero.
	ComparisonWindow time.Duration
	// Conversion asks what replacing Utilization targets with fixed values
	// would allow, which costs up to two instant queries; nil skips it.
	Conversion *ConversionOptions

	// Now returns the current time; time.Now when nil.
	Now func() time.Time
}

// WorkloadView is the workload state an analysis works from.
type WorkloadView struct {
	Current     map[string]autoscalingv1alpha1.ResourceRequirements
	Quota       *recommender.ResourceQuota
	Autoscalers []autoscalingv1alpha1.DetectedAutoscaler
	// Object is the metadata of the target; nil in metrics-only mode.
	Object metav1.Object
	// Replicas is the desired replica count from kube-state-metrics, nil
	// when it is not reported.
	Replicas *int32
	// Disagreeing and OOMKilled are only known in metrics-only mode.
	Disagreeing []string
	OOMKilled   []string
	// NoNewRuns is true for pods that run to completion when no other run is
	// expected, so there is nothing a change could save.
	NoNewRuns bool
	// RollingOut is true while pods of an earlier version are not replaced
	// yet. In metrics-only mode it is not known, but Disagreeing is.
	RollingOut bool
	// VPAPolicies holds the container policies of each detected VPA by name.
	VPAPolicies map[string][]scaling.VPAPolicy
	// AutoscalerDetails holds what a conversion of the targets needs to know
	// about each HPA and ScaledObject, by scaling.DetailsKey; nil in
	// metrics-only mode.
	AutoscalerDetails map[string]scaling.Details
	// PodResources are the requests and limits the pod template sets for the
	// pod as a whole.
	PodResources autoscalingv1alpha1.ResourceRequirements
	// Containers is the pod template's containers, read for runtime memory
	// caps; nil in metrics-only mode, where the pod spec is not available.
	Containers []corev1.Container
	// InitContainers are the init containers of the pod template, including
	// native sidecars. They are reported, but only those in Current are sized
	// for a write to Git. Nil in metrics-only mode.
	InitContainers []corev1.Container
	// MemorySettings are caps by container that are not set in its spec.
	MemorySettings map[string]runtimecap.Result
	// LimitRanges holds the Container constraints of the namespace.
	LimitRanges []policy.LimitRangeItem
}

// Result is the outcome of an analysis.
type Result struct {
	Analysis *autoscalingv1alpha1.AnalysisResult
	Scaling  *autoscalingv1alpha1.ScalingSummary
	// Recommendations are the final values with their calculation steps.
	Recommendations []strategy.Recommendation
	// Policy holds the guards and warnings of the policy by container name.
	Policy map[string]*policy.Result
	// Signals are the safety signals by container, settled against the limits
	// the workload has now: a container without a cpu limit has a
	// ThrottledPercent of 0 and NoCPULimit, not nil.
	Signals map[string]metricsapi.SafetySignals
	// Provisioning tells whether the workload has too much or too little.
	Provisioning Provisioning
	// NeedsHigherLimit is true when a container that was throttled or
	// OOM-killed needs a limit at least MinChangePercent above its current one.
	NeedsHigherLimit bool
	// Profile is the recommendation of strategy settings; nil unless
	// Input.Profile asks for it.
	Profile *autoscalingv1alpha1.ProfileRecommendation
}

// Analyze reads the usage of the workload from src and calculates its
// recommendation. Errors are ErrNoMetrics, a *CalculationError, or the
// failure of a query without which a value could be too low. Other failed queries
// only degrade the result and are logged to the logger of ctx.
func Analyze(ctx context.Context, src metricsapi.Source, in Input) (*Result, error) {
	logger := logr.FromContextOrDiscard(ctx)
	if in.Now == nil {
		in.Now = time.Now
	}
	if in.MinChangePercent <= 0 {
		in.MinChangePercent = DefaultMinChangePercent
	}

	var metrics []metricsapi.ContainerMetrics
	var runs *runState
	var err error
	if in.LastRuns > 0 {
		in.sizeFromRuns()
		runs, metrics, err = readRuns(ctx, src, &in)
	} else {
		metrics, err = src.GetContainerMetrics(ctx, in.Namespace, in.Workload, in.Window)
	}
	if err != nil {
		return nil, err
	}
	metrics = filterExcludedContainers(metrics, in.ExcludeContainers)
	if in.Containers != nil {
		metrics = slices.DeleteFunc(metrics, func(m metricsapi.ContainerMetrics) bool { return !slices.Contains(in.Containers, m.ContainerName) })
	}
	if len(metrics) == 0 {
		if runs != nil {
			return nil, runs.noRunMetrics(&in)
		}
		return nil, ErrNoMetrics
	}

	var peakNotes map[string][]string
	var safety safetyState
	var scalingSignals scalingSignalsReader
	if runs != nil {
		safety = readRunSafety(ctx, src, &in, metrics, logger)
	} else {
		if peakNotes, err = setPeakPodMemory(ctx, src, &in, metrics, logger); err != nil {
			return nil, err
		}
		addPartNotes(metrics, peakNotes)
		safety = readSafety(ctx, src, &in, metrics, logger)
		scalingSignals = src
	}
	history := &historyReader{src: src, in: &in}
	profile := recommendProfile(ctx, &in, metrics, &safety, history, logger)

	calculator := recommender.NewCalculator()
	if s, ok := calculator.GetRegistry().Get(in.Strategy); ok {
		if hs, ok := s.(strategy.HistoryStrategy); ok {
			addUsageHistory(metrics, history.read(ctx, in.Window, hs.HistoryStep(in.Window), logger))
		}
	}
	recommendations, err := calculator.Calculate(
		ctx,
		metrics,
		in.View.Current,
		autoscalingv1alpha1.IntentBalanced, // Default, FitProfile overrides this
		in.SafetyRails,
		in.View.Quota,
		in.Window,
		in.Strategy,
		in.Parameters,
		in.EnablePeakDetection,
		in.EnableNormalization,
	)
	if err != nil {
		return nil, &CalculationError{Err: err}
	}

	applySafetyFloors(recommendations, in.View.Current, &safety)
	perPod := cloneRecommendations(recommendations)
	summary, scalingIn, err := applyScaling(ctx, scalingSignals, &in, metrics, recommendations, &safety, logger)
	if err != nil {
		return nil, err
	}
	conv := newConversion(ctx, src, &in, scalingIn, summary, recommendations, logger)
	conv.begin(ctx)
	outcome, err := newPolicyOutcome(ctx, src, &in, metrics, summary, &safety, peakNotes, conv.fixedLimitFloors(), logger)
	if err != nil {
		return nil, err
	}
	sized := conv.size(perPod, &sizing{recs: recommendations, scaling: scalingIn, summary: summary}, outcome.input)
	recommendations, summary, outcome.results = sized.recs, sized.summary, sized.results
	limitVPA(summary, in.WriteBackType)
	summary.Conversion = conv.out
	fit := finishScaling(recommendations, sized.scaling, scalingIn, summary)

	// Convert strategy recommendations to old format for compatibility
	legacyRecommendations := convertStrategyRecommendations(recommendations)

	result := buildAnalysisResult(metrics, legacyRecommendations, in.View.Current, in.Window, in.Now())
	result.Replicas = in.View.Replicas
	result.Explanation = buildExplanation(in.Strategy, recommendations, in.View.Current, in.ExcludeContainers, summary, fit)
	addPolicyExplanation(result.Explanation, outcome, summary, recommendations)
	safety.explainUnread(result.Explanation)
	reportInitContainers(&result, in.View.InitContainers, in.ExcludeContainers)
	result.Signals = safety.containerSignals()
	if runs != nil {
		result.Runs, result.PodSecondsPerDay = &runs.summary, runs.averagePodSeconds(in.View.NoNewRuns)
		result.Confidence = runs.confidence(&in, recommendations, metrics, &safety)
	} else {
		result.Confidence = readConfidence(ctx, src, &in, metrics, recommendations, &safety, logger)
	}
	return &Result{
		Analysis: &result, Scaling: summary, Recommendations: recommendations, Policy: outcome.results,
		Signals:          safety.signals,
		Provisioning:     safety.provisioning(recommendations, in.View.Current, in.MinChangePercent, in.Window),
		NeedsHigherLimit: safety.needsHigherLimit(recommendations, in.View.Current, in.MinChangePercent),
		Profile:          profile,
	}, nil
}

// sizeFromRuns turns off what needs usage over time. The peaks of the runs only
// fit the strategy that adds a buffer to them.
func (in *Input) sizeFromRuns() {
	if in.Strategy != "" && in.Strategy != strategy.StrategyNamePercentile {
		in.Strategy, in.Parameters = strategy.StrategyNamePercentile, nil
	}
	in.Profile = nil
}

// filterExcludedContainers removes excluded containers from the metrics.
func filterExcludedContainers(metrics []metricsapi.ContainerMetrics, excluded []string) []metricsapi.ContainerMetrics {
	if len(excluded) == 0 {
		return metrics
	}

	excludeSet := make(map[string]bool)
	for _, name := range excluded {
		excludeSet[name] = true
	}

	filtered := make([]metricsapi.ContainerMetrics, 0, len(metrics))
	for _, m := range metrics {
		if !excludeSet[m.ContainerName] {
			filtered = append(filtered, m)
		}
	}

	return filtered
}

// addUsageHistory fills the usage history of metrics for strategies that
// forecast from it. Without history they fall back to the percentiles.
func addUsageHistory(metrics []metricsapi.ContainerMetrics, history map[string]metricsapi.ContainerHistory) {
	for i := range metrics {
		h := history[metrics[i].ContainerName]
		metrics[i].CPUHistory = h.CPU
		metrics[i].MemoryHistory = h.Memory
	}
}

// convertStrategyRecommendations converts strategy.Recommendation to the old format for compatibility.
func convertStrategyRecommendations(strategyRecs []strategy.Recommendation) []recommender.Recommendation {
	recs := make([]recommender.Recommendation, 0, len(strategyRecs))
	for _, sr := range strategyRecs {
		recs = append(recs, recommender.Recommendation{
			ContainerName: sr.ContainerName,
			Requests: recommender.ResourceValues{
				CPU:    sr.Requests.CPU,
				Memory: sr.Requests.Memory,
			},
			Limits: recommender.ResourceValues{
				CPU:    sr.Limits.CPU,
				Memory: sr.Limits.Memory,
			},
			Capped:       sr.Capped,
			CappedReason: sr.CappedReason,
		})
	}
	return recs
}

// buildAnalysisResult creates an AnalysisResult from metrics and recommendations.
func buildAnalysisResult(metrics []metricsapi.ContainerMetrics, recommendations []recommender.Recommendation, currentResources map[string]autoscalingv1alpha1.ResourceRequirements, window time.Duration, now time.Time) autoscalingv1alpha1.AnalysisResult {
	result := autoscalingv1alpha1.AnalysisResult{
		Timestamp:      metav1.NewTime(now),
		AnalysisWindow: metav1.Duration{Duration: window},
		Containers:     make([]autoscalingv1alpha1.ContainerRecommendation, 0, len(recommendations)),
	}

	metricsMap := make(map[string]metricsapi.ContainerMetrics)
	for _, m := range metrics {
		metricsMap[m.ContainerName] = m
	}

	for _, rec := range recommendations {
		m := metricsMap[rec.ContainerName]
		current := currentResources[rec.ContainerName]

		containerRec := autoscalingv1alpha1.ContainerRecommendation{
			Name:    rec.ContainerName,
			Current: current, // Include current resources for UI comparison
			Recommended: autoscalingv1alpha1.ResourceRequirements{
				Requests: &autoscalingv1alpha1.ResourceValues{
					CPU:    rec.Requests.CPU,
					Memory: rec.Requests.Memory,
				},
				Limits: &autoscalingv1alpha1.ResourceValues{
					CPU:    rec.Limits.CPU,
					Memory: rec.Limits.Memory,
				},
			},
			P95CPU:    m.P95CPU,
			P99CPU:    m.P99CPU,
			P95Memory: m.P95Memory,
			P99Memory: m.P99Memory,
		}
		result.Containers = append(result.Containers, containerRec)
	}

	return result
}
