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
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/workload"
)

// Run analyzes the Tailoring if it is due, writes the result to Git if it has
// to, and saves what it did in the status. It returns the time until the next
// call.
func (e *Engine) Run(ctx context.Context, t *autoscalingv1alpha1.Tailoring, logger logr.Logger) (time.Duration, error) {
	if dueIn := e.analysisDueIn(t); dueIn > 0 {
		logger.V(1).Info("Last analysis is fresh, skipping", "name", t.Name, "namespace", t.Namespace, "nextAnalysisIn", dueIn)
		e.recordTarget(ctx, t, logger)
		return dueIn, nil
	}

	logger.Info("Reconciling Tailoring", "name", t.Name, "namespace", t.Namespace)
	read := t.DeepCopy()
	if before := t.Status.ObservedTarget; observeTarget(t) && before != nil {
		logger.Info("The target changed, discarding the last analysis", "from", before.String(), "to", t.Status.ObservedTarget.String())
	}

	if err := e.checkStatusWritable(ctx, t); err != nil {
		logger.Error(err, "Tailoring can't be analyzed until its spec is corrected", "name", t.Name, "namespace", t.Namespace)
		return e.analysisInterval(), nil
	}

	c, failed := e.collect(ctx, t, logger)
	if failed != nil {
		return e.recordFailure(ctx, t, failed, logger), nil
	}
	a, failed := e.analyze(ctx, t, c, logger)
	if failed != nil {
		return e.recordFailure(ctx, t, failed, logger), nil
	}
	e.recordAnalysis(ctx, t, c, a, logger)

	d := e.decide(ctx, t, c, a, logger)
	if (d.git != gitUntouched || e.ForecastTrigger != nil) && e.EnableGitWriteBack {
		if same, err := e.Store.Unchanged(ctx, read); err != nil || !same {
			logger.Info("The Tailoring was changed during the analysis, starting over", "name", t.Name, "namespace", t.Namespace)
			return time.Second, err
		}
	}
	e.carryOut(ctx, t, c, a, d, logger)
	e.forecastTriggerStep(ctx, t, c, logger)

	if err := e.Store.SaveAnalysis(ctx, t, read); err != nil {
		logger.Error(err, "Failed to update status")
		return 0, err
	}
	return max(e.analysisDueIn(t), time.Second), nil
}

// failure is why there is no analysis. It becomes a condition that is False.
type failure struct {
	condition, reason, message string
}

// recordFailure saves why there is no analysis and returns the wait until the
// next attempt. It backs off exponentially, and the status has the number of
// attempts, so restarts and spec edits keep it.
func (e *Engine) recordFailure(ctx context.Context, t *autoscalingv1alpha1.Tailoring, f *failure, logger logr.Logger) time.Duration {
	e.setCondition(t, f.condition, metav1.ConditionFalse, f.reason, f.message)
	wait := e.scheduleRetry(t)
	if err := e.Store.SaveStatus(ctx, t); err != nil {
		logger.Error(err, "Failed to update status")
	}
	return wait
}

// collected is what an analysis works with.
type collected struct {
	atelier *autoscalingv1alpha1.Atelier
	metrics metricsapi.Source
	target  *workload.Target
	view    *analysis.WorkloadView
	// ownerTargeted is another Tailoring that targets the resource that
	// generated the target, or "".
	ownerTargeted string
}

// collect reads the configuration and the state of the target, and describes
// the target in the status.
func (e *Engine) collect(ctx context.Context, t *autoscalingv1alpha1.Tailoring, logger logr.Logger) (*collected, *failure) {
	atelier, err := GetAtelier(ctx, e.Store)
	if err != nil {
		logger.Error(err, "Failed to get Atelier")
		return nil, &failure{ConditionTypeReady, ReasonAtelierNotFound, err.Error()}
	}
	clearNotReady(t, ReasonAtelierNotFound)

	source, err := e.metricsSource(ctx, atelier)
	if err != nil {
		logger.Error(err, "Failed to create metrics client")
		reason, message := metricsSourceFailure(atelier, err)
		return nil, &failure{ConditionTypeAnalyzed, reason, message}
	}

	target, view, err := e.readWorkload(ctx, t, source, logger)
	if err != nil {
		logger.Error(err, "Failed to read target workload")
		return nil, e.targetFailure(ctx, t, err)
	}
	if e.Overlay != nil {
		if err := e.Overlay(ctx, t, view); err != nil {
			logger.Error(err, "Failed to read what the agent has applied")
			return nil, notRead(ctx, "AppliedUnreadable", "what the agent has applied can't be read", err)
		}
	}
	t.Status.TargetFound = true
	t.Status.PodSource = target.PodSource()
	e.setCondition(t, ConditionTypeTargetFound, metav1.ConditionTrue, "TargetFound", targetFoundMessage(target))
	for _, reason := range []string{ReasonTargetNotFound, ReasonTargetHasNoPods, ReasonTargetNotReported} {
		clearNotReady(t, reason)
	}
	clearUnusableTarget(t)
	if t.Spec.WriteBack.IncludeInitContainers {
		view.IncludeSidecars()
	}
	if e.Decide != nil {
		decided, err := e.Decide(ctx, t, atelier, view.Object)
		if err != nil {
			logger.Error(err, "Failed to read the policies")
			return nil, notRead(ctx, "PoliciesUnreadable", "the policies can't be read", err)
		}
		e.ApplyDecided(t, decided)
		atelier = decided.Atelier
	}
	ownerTargeted := e.checkOwner(ctx, t, logger)
	e.setWorkloadStatus(t, view)
	e.setGitOpsStatus(ctx, t, atelier, target, view)
	return &collected{atelier: atelier, metrics: source, target: target, view: view, ownerTargeted: ownerTargeted}, nil
}

// notRead is why something in the database can't be read, which is only a matter of time after a
// metrics backend that is too slow.
func notRead(ctx context.Context, reason, message string, err error) *failure {
	if ctx.Err() != nil {
		return &failure{ConditionTypeAnalyzed, ReasonMetricsQueryError, "the metrics backend took all the time there is for an analysis"}
	}
	return &failure{ConditionTypeAnalyzed, reason, fmt.Sprintf("%s: %v", message, err)}
}

// analyzed is an analysis with the settings it was made with.
type analyzed struct {
	settings resolvedFitProfile
	input    analysis.Input
	// windowFallback says which analysis window could not be read, if any.
	windowFallback string
	*analysis.Result
}

// analyze calculates the recommendation.
func (e *Engine) analyze(ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, logger logr.Logger) (*analyzed, *failure) {
	profile := e.resolveFitProfile(ctx, t, recommender.NewCalculator().GetRegistry(), logger)
	if c.target.LastRuns() > 0 {
		profile.sizeRuns(c.target.ID.Kind)
	}
	input, windowFallback := e.analysisInput(c.atelier, t, c.target, c.view, profile)
	input.Conversion = e.conversionOptions(t, c, logger)
	result, err := analysis.Analyze(ctx, c.metrics, input)
	var calcErr *analysis.CalculationError
	switch {
	case errors.Is(err, analysis.ErrNoMetrics):
		logger.Info("No metrics found for target workload")
		return nil, &failure{ConditionTypeAnalyzed, "NoMetrics", noMetricsMessage(c.target, err)}
	case errors.As(err, &calcErr):
		logger.Error(err, "Failed to calculate recommendations")
		e.setFitProfileCondition(t, profile)
		return nil, &failure{ConditionTypeAnalyzed, "CalculationError", err.Error()}
	case err != nil:
		logger.Error(err, "Failed to get container metrics", "answer", tooLargeAnswer(err))
		return nil, &failure{ConditionTypeAnalyzed, ReasonMetricsQueryError, brief(err.Error())}
	}
	return &analyzed{settings: profile, input: input, windowFallback: windowFallback, Result: result}, nil
}

// tooLargeAnswer returns what the backend said about a query that needs too much, or "".
func tooLargeAnswer(err error) string {
	if e := (*metricsapi.TooLargeError)(nil); errors.As(err, &e) {
		return e.Cause.Error()
	}
	return ""
}

// maxFailureLength is how much of an error the status has. Metrics backends can answer
// with the whole query, or with a page of HTML.
const maxFailureLength = 300

// brief returns the message in one line that is not too long.
func brief(message string) string {
	message = strings.Join(strings.Fields(message), " ")
	if runes := []rune(message); len(runes) > maxFailureLength {
		message = strings.TrimSpace(string(runes[:maxFailureLength-1])) + "…"
	}
	return message
}

// recordAnalysis describes the analysis in the status, and what became of the
// changes that were merged before.
func (e *Engine) recordAnalysis(ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, a *analyzed, logger logr.Logger) {
	e.setFitProfileCondition(t, a.settings)
	e.setProfileRecommendation(ctx, t, a.Profile, a.settings, logger)
	t.Status.Scaling = a.Scaling
	e.setRuntimeCapCondition(t, a.Policy)
	e.setProvisioning(t, a.Provisioning)
	e.setConfidence(t, a.Analysis.Confidence)
	e.setConflictCondition(t)
	e.setScalingPointCondition(t, a.Recommendations, c.view.Current, assumedKeptBy(t))
	identity := t.TargetIdentity()
	t.Status.ObservedTarget = &identity
	t.Status.LastAnalysis = a.Analysis
	// A server was in charge before, and its short form is out of date now.
	t.Status.Summary = nil
	meta.RemoveStatusCondition(&t.Status.Conditions, autoscalingv1alpha1.ConditionTypeAgentConnected)
	meta.RemoveStatusCondition(&t.Status.Conditions, autoscalingv1alpha1.ConditionTypeHistoryImported)
	t.Status.RecommendationHistory = appendRecommendation(t.Status.RecommendationHistory, a.Analysis, a.Analysis.Timestamp.Time)
	t.Status.ObservedGeneration = t.Generation
	t.Status.ConsecutiveFailures = 0
	e.verifyChanges(ctx, c.metrics, t, a.input, logger)
	t.Status.NextAnalysisTime = nil
	t.Status.NextAnalysisTime = &metav1.Time{Time: e.nextAnalysisAt(t)}
	switch {
	case a.settings.fallback != "":
		e.setCondition(t, ConditionTypeAnalyzed, metav1.ConditionTrue, ReasonFitProfileFallback,
			strings.TrimSpace("Resource analysis completed with a fallback: "+a.settings.fallback+" "+a.windowFallback))
	case a.windowFallback != "":
		e.setCondition(t, ConditionTypeAnalyzed, metav1.ConditionTrue, ReasonInvalidAnalysisWindow,
			"Resource analysis completed with a fallback: "+a.windowFallback)
	default:
		e.setCondition(t, ConditionTypeAnalyzed, metav1.ConditionTrue, "AnalysisComplete", "Resource analysis completed")
	}
}

// gitAction is what an analysis does in Git.
type gitAction int

const (
	// gitUntouched does nothing.
	gitUntouched gitAction = iota
	// gitCorrected only raises values of the open pull request that are too low by now.
	gitCorrected
	// gitWritten writes the recommendation.
	gitWritten
)

// decision is what to do with an analysis.
type decision struct {
	git gitAction
	// reason and message say why nothing is written, in the Ready condition.
	reason, message string
	// status is that of the condition when Git is untouched. Otherwise it
	// depends on what happens there.
	status metav1.ConditionStatus
	// log and details are logged when the decision is carried out.
	log     string
	details []any
}

// decide returns what to do with the analysis. It changes nothing.
func (e *Engine) decide(ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, a *analyzed, logger logr.Logger) decision {
	if t.Spec.Paused {
		return decision{
			status: metav1.ConditionTrue, reason: reasonPaused, message: "Tailoring is paused, recommendations calculated but no pull request opened",
			log: "Tailoring is paused, skipping the pull request",
		}
	}
	if b := e.blocked(); b != nil {
		return decision{
			status: metav1.ConditionTrue, reason: b.Reason, message: b.Message,
			log: "Nothing is written to Git", details: []any{"reason", b.Reason, "message", b.Message},
		}
	}
	if reason, message := withheld(c.target, c.ownerTargeted); reason != "" {
		return decision{
			status: metav1.ConditionFalse, reason: reason, message: message,
			log: "Nothing is written to Git", details: []any{"reason", reason, "message", message},
		}
	}
	if len(c.view.Disagreeing) > 0 {
		return decision{
			status: metav1.ConditionFalse, reason: ReasonPodsDisagree,
			message: fmt.Sprintf("Pods of the target report different requests/limits for %s (e.g. during a rollout); write-back skipped until the next analysis",
				strings.Join(c.view.Disagreeing, ", ")),
			log: "Pods disagree on requests/limits, skipping write-back until the next analysis", details: []any{"containers", c.view.Disagreeing},
		}
	}
	if KillsUnread(t) {
		what := "written to Git"
		if e.agent() != nil {
			what = "applied"
		}
		return decision{
			status: metav1.ConditionFalse, reason: ReasonSignalsUnavailable,
			message: "The OOM kills could not be read, so it is unknown how much memory is needed; nothing new is " + what + " until they can be read again",
			log:     "The OOM kills could not be read, skipping write-back until the next analysis",
		}
	}
	if goesBack(t, openChange(&t.Status)) {
		return decision{git: gitWritten}
	}
	if e.decided != nil && e.decided.NeedsApproval {
		// The open one is closed instead of corrected, so somebody should see the new values now.
		if _, _, low, err := e.openTooLow(ctx, t, c.atelier, c.view.Current, logger); err == nil && low {
			return decision{git: gitWritten}
		}
		if openChange(&t.Status) != nil {
			if behind := e.compareWithGit(ctx, t, c.atelier, c.view.Current, logger); behind != nil && behind.lowers {
				return decision{git: gitWritten}
			}
		}
	}
	if (e.agent() != nil || !AutomaticFailed(&t.Status)) && !e.checkCooldownPeriod(t, c.atelier) {
		return decision{
			git: gitCorrected, reason: "CooldownActive", message: "Cooldown period has not elapsed",
			log: "Cooldown period not elapsed, skipping PR creation",
		}
	}
	if !a.NeedsHigherLimit && !recommender.ShouldCreateCut(a.Recommendations, c.view.Current, MinChangePercent(c.atelier)) &&
		!e.continues(ctx, t, c, a, logger) {
		return decision{
			git: gitCorrected, reason: "BelowThreshold", message: "Resource changes below threshold",
			log: "Changes do not exceed threshold, skipping PR creation",
		}
	}
	return decision{git: gitWritten}
}

// continues reports whether the last change raised a memory request only to the
// default limit for changes, below a memory limit that has to come down further.
// Requests alone wouldn't start the next change then, and both would stay too high.
func (e *Engine) continues(ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, a *analyzed, logger logr.Logger) bool {
	at := slices.IndexFunc(t.Status.Changes, func(c autoscalingv1alpha1.ChangeRecord) bool { return !c.OnlyTrigger() })
	if at < 0 || t.Status.Changes[at].State != string(autoscalingv1alpha1.PRStateMerged) {
		return false
	}
	profile := e.resolveFitProfile(ctx, t, recommender.NewCalculator().GetRegistry(), logger)
	limit := analysis.LimitChange(profile.params, nil, c.atelier)
	if limit.Chosen() {
		return false
	}
	guard := writeback.Guard{MaxChangePercent: limit.Percent}
	last := &t.Status.Changes[at]
	for i := range a.Recommendations {
		rec := &a.Recommendations[i]
		before, written := recordOf(last.Before, rec.ContainerName), recordOf(last.Written, rec.ContainerName)
		live := c.view.Current[rec.ContainerName]
		if before == nil || written == nil || written.Limits == nil || live.Limits == nil ||
			!guard.StoppedRaise(before.Requests, written.Requests) || !below(written.Requests.Memory, written.Limits.Memory) {
			continue
		}
		if now, want := live.Limits.Memory, rec.Limits.Memory; now != nil && want != nil && !now.IsZero() &&
			100*(1-want.AsApproximateFloat64()/now.AsApproximateFloat64())+1e-9 >= float64(MinChangePercent(c.atelier)) {
			return true
		}
	}
	return false
}

func recordOf(records []autoscalingv1alpha1.ContainerResourcesRecord, name string) *autoscalingv1alpha1.ContainerResourcesRecord {
	if i := slices.IndexFunc(records, func(r autoscalingv1alpha1.ContainerResourcesRecord) bool { return r.Name == name }); i >= 0 {
		return &records[i]
	}
	return nil
}

func below(a, b *resource.Quantity) bool { return a != nil && b != nil && a.Cmp(*b) < 0 }

// carryOut does what was decided and says so in the status.
func (e *Engine) carryOut(ctx context.Context, t *autoscalingv1alpha1.Tailoring, c *collected, a *analyzed, d decision, logger logr.Logger) {
	if d.log != "" {
		logger.Info(d.log, d.details...)
	}
	if openChange(&t.Status) == nil {
		e.setNeedsCheck(t, "")
	}
	if !KeepHigherGitValues(c.atelier) || t.Spec.Paused || t.Status.Ignored || !e.EnableGitWriteBack || e.agent() != nil {
		e.setKept(t, nil) // Nothing compares them with Git any more.
	}
	if d.git != gitUntouched {
		if problem := e.withdrawWarning(ctx, t, c.atelier, c.view.Current, logger); problem != "" {
			// The next analysis tries it again.
			defer func() {
				if openChange(&t.Status) != nil && meta.FindStatusCondition(t.Status.Conditions, ConditionTypePRNeedsCheck) == nil {
					e.setNeedsCheck(t, problem)
				}
			}()
		}
	}
	switch d.git {
	case gitUntouched:
		e.setCondition(t, ConditionTypeReady, d.status, d.reason, d.message)
	case gitCorrected:
		e.withholdWriteBack(ctx, t, c.atelier, c.view.Current, d.reason, d.message, logger)
	case gitWritten:
		notes := e.WriteBack(ctx, t, c.atelier, c.view.Current, logger)
		if len(notes) == 0 {
			return
		}
		keptBy := map[string]bool{}
		for _, n := range notes {
			if n.Kind == writer.KindScaledObject && n.KeepsScalingPoint {
				keptBy[n.Name] = true
			}
		}
		e.setScalingPointCondition(t, a.Recommendations, c.view.Current, keptBy)
	}
}
