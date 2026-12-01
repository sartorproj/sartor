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

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender"
)

const reasonWriteBackFailed = "WriteBackFailed"

// reconcileGitOps writes the latest analysis back to Git and records the
// outcome in the Tailoring status and conditions. It never returns an error:
// Git failures are reported as conditions and retried on the next analysis.
//
// Git is only contacted when --enable-git-writeback is set and the Tailoring
// is not paused. It returns what was done to autoscalers in the Git file.
func (r *TailoringReconciler) reconcileGitOps(
	ctx context.Context,
	tailoring *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements,
	logger logr.Logger,
) []writer.AutoscalerNote {
	if tailoring.Spec.Paused {
		r.setCondition(tailoring, ConditionTypeReady, metav1.ConditionTrue, "Paused",
			"Tailoring is paused, recommendations calculated but nothing written to Git")
		return nil
	}
	if !r.EnableGitWriteBack || tailoring.Status.LastAnalysis == nil {
		r.setCondition(tailoring, ConditionTypeReady, metav1.ConditionTrue, "Ready", "Recommendations calculated")
		return nil
	}

	fail := func(err error) {
		logger.Error(err, "Git write-back failed")
		r.setCondition(tailoring, ConditionTypeReady, metav1.ConditionFalse, reasonWriteBackFailed, err.Error())
		r.setCondition(tailoring, ConditionTypePRCreated, metav1.ConditionFalse, reasonWriteBackFailed, err.Error())
	}

	wb := r.gitWriteBack()
	req, err := wb.Plan(ctx, tailoring, atelier, live, logger)
	if err != nil {
		fail(err)
		return nil
	}
	result, err := wb.Apply(ctx, atelier, req)
	if err != nil {
		fail(err)
		return nil
	}

	RecordWriteBack(tailoring, req.Branch, result)
	if result.PR != nil {
		logger.Info("Git write-back done", "outcome", result.Outcome, "pr", result.PR.URL)
	}
	r.setCondition(tailoring, ConditionTypeReady, metav1.ConditionTrue, "Ready", "Recommendations calculated")
	return result.Autoscalers
}

func (r *TailoringReconciler) gitWriteBack() GitWriteBack {
	return GitWriteBack{
		Reader:              r.Client,
		ControllerNamespace: r.ControllerNamespace,
		LiveFromPods:        r.metricsOnly(),
		NewGitProvider:      r.NewGitProvider,
	}
}

// GitWriteBack writes the last analysis of a Tailoring to Git. The controller
// runs it after every analysis of an active Tailoring; the API server's
// apply_recommendations MCP tool runs it on request.
type GitWriteBack struct {
	// Reader reads the Tailoring's FitProfile and the Atelier's Git Secret.
	// It should not be backed by a cluster-wide Secret informer.
	Reader client.Reader
	// ControllerNamespace is the only namespace the Git Secret is read from.
	ControllerNamespace string
	// LiveFromPods means the live values were not read from the workload
	// spec: containers missing from Git are skipped instead of failing, and
	// helm write-back needs a single container.
	LiveFromPods bool
	// NewGitProvider creates the Git provider; defaults to DefaultGitProviderFactory.
	NewGitProvider GitProviderFactory
}

// Plan builds the write-back request of the Tailoring's last analysis without
// reading Secrets or contacting Git: the target file and branches, and the
// values to write after the safety rails and maxChangePercent of the
// FitProfile. live holds the current values of the workload's containers.
func (w GitWriteBack) Plan(
	ctx context.Context,
	tailoring *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements,
	logger logr.Logger,
) (writeback.Request, error) {
	if tailoring.Status.LastAnalysis == nil {
		return writeback.Request{}, errors.New("the Tailoring has not been analyzed yet")
	}
	req, err := buildWriteBackRequest(tailoring, atelier)
	if err != nil {
		return writeback.Request{}, err
	}
	plan := writeback.BuildPlan(tailoring.Status.LastAnalysis.Containers, live, writeBackGuard(ctx, w.Reader, tailoring, atelier, logger))
	req.Updates = plan.Updates
	req.Current = plan.Current
	req.Autoscalers = tailoring.Status.Autoscalers
	req.LiveFromPods = w.LiveFromPods
	req.AlignedResources = alignedResources(tailoring)
	req.VPABounds = vpaWriteBackBounds(tailoring)
	req.Body = buildPRBody(tailoring, plan)
	return req, nil
}

// Apply writes a request built by Plan to Git with the credentials of the
// Atelier. Like writeback.Apply, it reuses the open pull request of the
// Tailoring's branch and writes nothing when Git already has the values.
func (w GitWriteBack) Apply(ctx context.Context, atelier *autoscalingv1alpha1.Atelier, req writeback.Request) (*writeback.Result, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	ghCfg, err := loadGitHubConfig(ctx, w.Reader, atelier, w.ControllerNamespace)
	if err != nil {
		return nil, err
	}
	newProvider := w.NewGitProvider
	if newProvider == nil {
		newProvider = DefaultGitProviderFactory
	}
	gitProvider, err := newProvider(ghCfg)
	if err != nil {
		return nil, err
	}
	return writeback.Apply(ctx, gitProvider, req)
}

// RecordWriteBack records a successful write-back to branch in the Tailoring
// status: the branch, the time of a new commit, and the open pull request
// with the PRCreated condition.
func RecordWriteBack(tailoring *autoscalingv1alpha1.Tailoring, branch string, result *writeback.Result) {
	tailoring.Status.BranchName = branch
	if result.CommitSHA != "" {
		tailoring.Status.LastPRUpdateTime = &metav1.Time{Time: time.Now()}
	}
	if result.PR == nil {
		return
	}
	tailoring.Status.PRNumber = result.PR.Number
	tailoring.Status.PRUrl = result.PR.URL
	tailoring.Status.PRState = autoscalingv1alpha1.PRStateOpen
	meta.SetStatusCondition(&tailoring.Status.Conditions, metav1.Condition{
		Type:               ConditionTypePRCreated,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             string(result.Outcome),
		Message:            fmt.Sprintf("Pull request #%d: %s", result.PR.Number, result.PR.URL),
	})
}

// ValidateWriteBack checks the Tailoring's writeBack spec against the
// Atelier without reading Secrets or contacting Git.
func ValidateWriteBack(tailoring *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier) error {
	_, err := buildWriteBackRequest(tailoring, atelier)
	return err
}

// buildWriteBackRequest validates the Tailoring's writeBack spec without contacting Git.
func buildWriteBackRequest(
	tailoring *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
) (writeback.Request, error) {
	wb := tailoring.Spec.WriteBack
	repo, err := writeback.NormalizeRepository(wb.Repository)
	if err != nil {
		return writeback.Request{}, err
	}

	base := wb.Branch
	var prefix string
	if ps := atelier.Spec.PRSettings; ps != nil {
		if base == "" {
			base = ps.BaseBranch
		}
		prefix = ps.BranchPrefix
	}

	target := tailoring.Spec.Target
	ns := tailoring.TargetNamespace()
	req := writeback.Request{
		Repository:    repo,
		BaseBranch:    base,
		Branch:        prefix + tailoring.Namespace + "/" + tailoring.Name,
		Path:          wb.Path,
		Type:          wb.Type,
		HelmValuePath: wb.HelmValuePath,
		Target:        writeback.Target{Kind: target.Kind, Name: target.Name, Namespace: ns},
		Title:         fmt.Sprintf("chore(sartor): right-size %s %s/%s", target.Kind, ns, target.Name),
		CommitMessage: fmt.Sprintf("chore(sartor): right-size %s %s/%s", target.Kind, ns, target.Name),
	}
	return req, req.Validate()
}

// writeBackGuard collects the limits applied to every value written to Git.
func writeBackGuard(
	ctx context.Context,
	reader client.Reader,
	tailoring *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
	logger logr.Logger,
) writeback.Guard {
	rails := atelierSafetyRails(atelier)
	profile := resolveFitProfileFrom(ctx, reader, tailoring, recommender.NewCalculator().GetRegistry(), logger)
	applySafetyRailsOverride(&rails, profile.safetyRails)
	params := profile.params

	guard := writeback.Guard{
		MinCPU:    rails.MinCPU,
		MaxCPU:    rails.MaxCPU,
		MinMemory: rails.MinMemory,
		MaxMemory: rails.MaxMemory,
	}
	if v, ok := params["maxChangePercent"].(float64); ok && v >= 0 {
		guard.MaxChangePercent = v
	}
	return guard
}

// buildPRBody renders the PR description.
func buildPRBody(tailoring *autoscalingv1alpha1.Tailoring, plan writeback.Plan) string {
	analysis := tailoring.Status.LastAnalysis
	metrics := make(map[string]*writer.MetricsInfo)
	for _, c := range analysis.Containers {
		metrics[c.Name] = &writer.MetricsInfo{
			P95CPU:    quantityString(c.P95CPU),
			P99CPU:    quantityString(c.P99CPU),
			P95Memory: quantityString(c.P95Memory),
			P99Memory: quantityString(c.P99Memory),
		}
	}

	return writer.GeneratePRDescriptionDetailed(plan.Updates, writer.PRDescriptionOptions{
		AnalysisWindow:   analysis.AnalysisWindow.Duration.String(),
		TargetName:       tailoring.Spec.Target.Name,
		TargetKind:       tailoring.Spec.Target.Kind,
		Namespace:        tailoring.TargetNamespace(),
		CurrentResources: plan.Current,
		Metrics:          metrics,
	})
}

func quantityString(q *resource.Quantity) string {
	if q == nil {
		return ""
	}
	return q.String()
}
