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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/owner"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	// SartorIgnoreLabel is the label that indicates the PR should be ignored.
	SartorIgnoreLabel = "sartor-ignore"

	ReasonWriteBackFailed = "WriteBackFailed"

	// ReasonWaitingForApproval, ReasonSignInRequired and ReasonRejected are the reasons of the
	// Ready condition when a policy requires an approval that there isn't.
	ReasonWaitingForApproval = "WaitingForApproval"
	ReasonSignInRequired     = "SignInRequired"
	ReasonRejected           = "Rejected"
	// ReasonRequesterUnknown is that of a change without Git when nobody knows who asked for it.
	ReasonRequesterUnknown = "RequesterUnknown"
	// ReasonPullRequestCurrent is that of one whose open pull request has about the same values.
	ReasonPullRequestCurrent = "PullRequestCurrent"

	// ReasonIgnored is the reason of the Ready and PRMerged conditions of a
	// Tailoring whose pull request was closed with the SartorIgnoreLabel.
	ReasonIgnored = "Ignored"
)

// WriteBack writes the latest analysis back to Git and records the
// outcome in the Tailoring status and conditions. It never returns an error:
// Git failures are reported as conditions and retried on the next analysis.
//
// Git is only contacted when --enable-git-writeback is set and the Tailoring
// is neither paused nor ignored. It returns what was done to autoscalers in the
// Git file.
func (e *Engine) WriteBack(
	ctx context.Context,
	tailoring *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements,
	logger logr.Logger,
) []writer.AutoscalerNote {
	if tailoring.Spec.Paused {
		e.setCondition(tailoring, ConditionTypeReady, metav1.ConditionTrue, reasonPaused,
			"Tailoring is paused, recommendations calculated but nothing written to Git")
		return nil
	}
	if b := e.blocked(); b != nil {
		e.setCondition(tailoring, ConditionTypeReady, metav1.ConditionTrue, b.Reason, b.Message)
		return nil
	}
	if tailoring.Status.Ignored {
		e.setCondition(tailoring, ConditionTypeReady, metav1.ConditionTrue, ReasonIgnored,
			fmt.Sprintf("The last %s was closed with the %s label: recommendations calculated but nothing written to Git",
				PullRequestWording(&tailoring.Status).Name, SartorIgnoreLabel))
		return nil
	}
	if !e.EnableGitWriteBack || tailoring.Status.LastAnalysis == nil {
		e.setCondition(tailoring, ConditionTypeReady, metav1.ConditionTrue, "Ready", "Recommendations calculated")
		return nil
	}

	fail := func(err error) {
		e.setCondition(tailoring, ConditionTypeReady, metav1.ConditionFalse, ReasonWriteBackFailed, err.Error())
		if e.agent() != nil {
			logger.Error(err, "Sending the change to the agent failed")
			return
		}
		logger.Error(err, "Git write-back failed")
		e.setCondition(tailoring, ConditionTypePRCreated, metav1.ConditionFalse, ReasonWriteBackFailed, err.Error())
	}

	req, plan, err := e.prepareWriteBack(ctx, tailoring, atelier, live, func(g *writeback.Guard) { g.Hold = lowConfidenceHold(tailoring, atelier) }, logger)
	if err != nil {
		fail(err)
		return nil
	}
	req.MinChangePercent = MinChangePercent(atelier)
	if len(plan.Updates) == 0 && len(plan.NotInPlace) > 0 {
		inGit, err := e.decideForGit(ctx, tailoring)
		if err != nil {
			fail(err)
			return nil
		}
		if inGit {
			logger.Info("The change goes to Git, because running pods can't get it", "why", plan.NotInPlace)
			return e.WriteBack(ctx, tailoring, e.decided.Atelier, live, logger)
		}
	}
	if len(plan.Skipped) > 0 {
		logger.Info("Not writing containers whose values must not be lowered", "skipped", plan.Skipped)
		if len(plan.Updates) == 0 && !goesBack(tailoring, openChange(&tailoring.Status)) {
			e.withholdWriteBack(ctx, tailoring, atelier, live, ReasonWriteBackSkipped, skippedMessage(plan), logger)
			return nil
		}
	}

	if len(plan.Updates) == 0 && req.Agent != nil {
		e.setCondition(tailoring, ConditionTypeReady, metav1.ConditionTrue, "Ready", "Recommendations calculated. New pods have about the same values, or the limits of the agent allow no others"+notInPlaceText(plan))
		return nil
	}
	if len(plan.Updates) == 0 && req.Autoscaler == nil {
		e.withholdWriteBack(ctx, tailoring, atelier, live, ReasonWriteBackSkipped,
			"Recommendations calculated, but nothing is written until the scaling targets are the same in Git and in the cluster", logger)
		return nil
	}

	result, err := e.ApplyToGit(ctx, tailoring, atelier, &req)
	if e.recordNotAllowed(tailoring, err) {
		return nil
	}
	if errors.Is(err, writeback.ErrOtherTarget) {
		e.setCondition(tailoring, ConditionTypeReady, metav1.ConditionFalse, ReasonOtherTargetPullRequest,
			"Recommendations calculated, but nothing written to Git: "+err.Error())
		return nil
	}
	if errors.Is(err, writeback.ErrTargetEdited) {
		e.withholdWriteBack(ctx, tailoring, atelier, live, ReasonScalingTargetEdited,
			"Recommendations calculated, but nothing written to Git: "+err.Error(), logger)
		return nil
	}
	if err != nil {
		fail(err)
		return nil
	}

	if req.Agent != nil {
		e.RecordWritten(tailoring, req, result)
		if ready := meta.FindStatusCondition(tailoring.Status.Conditions, ConditionTypeReady); ready != nil && len(plan.NotInPlace) > 0 {
			e.setCondition(tailoring, ConditionTypeReady, ready.Status, ready.Reason, ready.Message+notInPlaceText(plan))
		}
		return nil
	}
	e.RecordWriteBack(tailoring, req, result)
	RecordPRMessage(tailoring, req, result)
	if result.PR != nil {
		logger.Info("Git write-back done", "outcome", result.Outcome, "pr", result.PR.URL)
	}
	message := "Recommendations calculated"
	if len(plan.Skipped) > 0 {
		message = skippedMessage(plan)
	}
	e.setWritten(tailoring, message, result, req.Provider)
	return result.Autoscalers
}

// PrepareWriteBack builds the Git write-back of the Tailoring's last analysis
// for an explicit request, which also writes a recommendation with low
// confidence. Apart from that it is what the controller writes: the request
// from spec.writeBack and the Atelier's prSettings, and the plan guarded by
// the safety rails and the FitProfile's maxChangePercent against live, the
// live requests and limits per container. live must have an entry for every
// container of the workload, because a Helm write-back is refused when several
// are not excluded. It reads the FitProfile but neither Secrets nor Git.
func (e *Engine) PrepareWriteBack(
	ctx context.Context,
	tailoring *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements,
	logger logr.Logger,
) (writeback.Request, writeback.Plan, error) {
	return e.prepareWriteBack(ctx, tailoring, atelier, live, func(*writeback.Guard) {}, logger)
}

// PrepareLive is PrepareWriteBack for the values in live, which new pods have already although the
// workload itself has those in template. How far both are apart doesn't matter for that.
func (e *Engine) PrepareLive(
	ctx context.Context, tailoring *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier,
	template, live map[string]autoscalingv1alpha1.ResourceRequirements, logger logr.Logger,
) (writeback.Request, writeback.Plan, error) {
	if tailoring.Status.LastAnalysis == nil {
		return writeback.Request{}, writeback.Plan{}, errors.New("the workload has not been analyzed yet")
	}
	t := tailoring.DeepCopy()
	analyzed := t.Status.LastAnalysis.Containers
	t.Status.LastAnalysis.Containers = nil
	for _, name := range slices.Sorted(maps.Keys(live)) {
		c := autoscalingv1alpha1.ContainerRecommendation{Name: name}
		if i := slices.IndexFunc(analyzed, func(c autoscalingv1alpha1.ContainerRecommendation) bool { return c.Name == name }); i >= 0 {
			c = analyzed[i]
		}
		c.Current, c.Recommended = template[name], live[name]
		t.Status.LastAnalysis.Containers = append(t.Status.LastAnalysis.Containers, c)
	}
	req, plan, err := e.prepareWriteBack(ctx, t, atelier, template, func(g *writeback.Guard) { g.MaxChangePercent = 0 }, logger)
	req.Body = "Pods in the cluster have these values already. After the merge, they come from Git.\n\n" + req.Body
	return req, plan, err
}

func (e *Engine) prepareWriteBack(
	ctx context.Context,
	tailoring *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements,
	guarded func(*writeback.Guard),
	logger logr.Logger,
) (writeback.Request, writeback.Plan, error) {
	if tailoring.Status.LastAnalysis == nil {
		return writeback.Request{}, writeback.Plan{}, errors.New("the Tailoring has not been analyzed yet")
	}
	if tailoring.TargetChanged() {
		return writeback.Request{}, writeback.Plan{}, fmt.Errorf("the last analysis is of %s, not of %s",
			tailoring.Status.ObservedTarget, tailoring.TargetIdentity())
	}
	if target := e.agent(); target != nil {
		req, plan := e.prepareForAgent(ctx, tailoring, atelier, target, guarded, logger)
		return req, plan, nil
	}
	cluster, open := e.ClusterName, ""
	if e.ClusterName != "" {
		open = openBranch(tailoring, atelier)
	}
	if e.LikeController && (open == "" || open == controllerBranch(tailoring, atelier)) {
		cluster = ""
	}
	req, err := buildWriteBackRequest(tailoring, atelier, cluster)
	if err != nil {
		return writeback.Request{}, writeback.Plan{}, err
	}
	req.Branch = cmp.Or(open, req.Branch)

	if req.Definition, err = e.targetDefinition(tailoring.TargetIdentity()); err != nil {
		return writeback.Request{}, writeback.Plan{}, err
	}

	excluded := tailoring.Spec.ExcludeContainers
	roles := containerRoles(tailoring.Status.LastAnalysis)
	req.OnlyContainer = onlyContainer(live, roles)
	// The status also has the init containers that are only reported.
	live = maps.Clone(live)
	maps.DeleteFunc(live, func(name string, _ autoscalingv1alpha1.ResourceRequirements) bool {
		return !tailoring.WritesRole(roles[name])
	})
	for name := range live {
		if slices.Contains(excluded, name) {
			continue
		}
		req.Containers = append(req.Containers, name)
		if roles[name] != "" {
			req.InitContainers = append(req.InitContainers, name)
		}
	}
	// A container may have been excluded since the last analysis.
	recommendations := slices.DeleteFunc(slices.Clone(tailoring.Status.LastAnalysis.Containers),
		func(c autoscalingv1alpha1.ContainerRecommendation) bool { return slices.Contains(excluded, c.Name) })

	guard := e.WriteBackGuard(ctx, tailoring, atelier, logger)
	guarded(&guard)
	guard.Hold = holdForFix(tailoring, atelier, guard.Hold)
	plan := writeback.BuildPlan(recommendations, live, guard)
	if !KillsUnread(tailoring) {
		// Only what is approved is written until then, which this would take for too low.
		req.NoShrink = guard.NoShrink
	}
	req.Change = findChange(tailoring.Status.Changes, tailoring.Status.PRNumber, tailoring.Status.PRUrl)
	if c := req.Change; c != nil && c.Provider != "" && c.Provider != req.Provider {
		// Another provider can have an open one with the same number.
		req.Change = nil
	}
	leaveWaiting(tailoring, &plan)
	keepFix(tailoring, &plan, req.SharedValues())
	req.Updates = plan.Updates
	req.Autoscaler = autoscalerEdit(tailoring, req.AutoscalerPath(), plan)
	backInItsFile(tailoring, &req)
	if err := req.CheckContainers(); err != nil {
		return writeback.Request{}, writeback.Plan{}, err
	}
	req.Current = plan.Current
	req.Live = live
	req.Autoscalers = tailoring.Status.Autoscalers
	req.LiveFromPods = e.metricsOnly()
	req.AlignedResources = alignedResources(tailoring)
	req.VPABounds = withoutHeld(vpaWriteBackBounds(tailoring), plan.Held)
	req.Undetected = undetectedThrottling(tailoring, plan)
	req.KeepHigher = KeepHigherGitValues(atelier)
	if e.decided != nil {
		req.Template = e.decided.Template
	}
	fix := openFix(tailoring) != nil
	req.Body = fixReason(tailoring, plan) + buildPRBody(tailoring, plan, req.TargetName(), req.Provider, fix)
	target, git := req.TargetName(), req.Provider
	req.Describe = func(p writeback.Plan) string {
		p.Notes = plan.Notes
		if !fix {
			p.Notes, p.Skipped = notesOf(plan.Notes, p), plan.Skipped
		}
		return fixReason(tailoring, p) + buildPRBody(tailoring, p, target, git, true)
	}
	return req, plan, nil
}

// openBranch returns the branch of the open pull request of the Tailoring, or "". It
// isn't the one for new pull requests when a controller has opened it.
func openBranch(t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier) string {
	s := &t.Status
	if s.PRNumber == 0 || s.PRState != autoscalingv1alpha1.PRStateOpen {
		return ""
	}
	if c := findChange(s.Changes, s.PRNumber, s.PRUrl); c != nil {
		if c.Provider != "" && c.Provider != string(atelier.Spec.GitProvider.Type) || c.Target != nil && !SameTarget(c.Target, new(t.TargetIdentity())) {
			return ""
		}
	}
	return s.BranchName
}

// targetDefinition returns how to change the target's resource, nil for a
// Deployment, StatefulSet or DaemonSet without a definition.
func (e *Engine) targetDefinition(target autoscalingv1alpha1.TargetIdentity) (*targetkind.Definition, error) {
	if e.TargetKinds != nil {
		if d := e.TargetKinds.Lookup(schema.GroupKind{Group: target.Group, Kind: target.Kind}); d != nil {
			return d, nil
		}
	}
	if targetkind.Builtin(target.Kind) {
		return nil, nil
	}
	return nil, fmt.Errorf("there is no definition for kind %s of API group %q, so it is not known where its resources are set", target.Kind, target.Group)
}

// onlyContainer returns the container of a workload that has just one, not
// counting init containers, or "".
func onlyContainer(live map[string]autoscalingv1alpha1.ResourceRequirements, roles map[string]autoscalingv1alpha1.ContainerRole) string {
	only := ""
	for name := range live {
		switch {
		case roles[name] != "":
		case only != "":
			return ""
		default:
			only = name
		}
	}
	return only
}

// containerRoles returns the roles of the init containers of an analysis.
func containerRoles(a *autoscalingv1alpha1.AnalysisResult) map[string]autoscalingv1alpha1.ContainerRole {
	roles := map[string]autoscalingv1alpha1.ContainerRole{}
	for _, c := range a.Containers {
		roles[c.Name] = c.Role
	}
	if a.Explanation != nil {
		for _, c := range a.Explanation.Containers {
			roles[c.Name] = cmp.Or(roles[c.Name], c.Role)
		}
	}
	return roles
}

// GitProvider creates the Git provider from the credentials Secret that the
// Atelier references, read from the controller namespace only.
func (e *Engine) GitProvider(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (provider.Provider, error) {
	reader := e.Secrets
	if reader == nil {
		reader = e.Cluster
	}
	return NewGitProvider(ctx, reader, atelier, e.ControllerNamespace, e.NewGitProvider)
}

// RecordWritten is what the end of an analysis records after req was applied.
func (e *Engine) RecordWritten(t *autoscalingv1alpha1.Tailoring, req writeback.Request, result *writeback.Result) {
	if req.Agent != nil {
		e.recordSent(t, req, result)
		return
	}
	e.RecordWriteBack(t, req, result)
	RecordPRMessage(t, req, result)
	e.setWritten(t, "Recommendations calculated", result, req.Provider)
}

// setWritten sets the Ready condition after a write, with the values that stay as they are in Git.
func (e *Engine) setWritten(t *autoscalingv1alpha1.Tailoring, message string, result *writeback.Result, providerType string) {
	reason := "Ready"
	if result.PR == nil && (len(result.Kept) > 0 || result.Small) {
		reason = ReasonWriteBackSkipped
	}
	message += KeptText(result.Kept)
	if result.Small {
		message += SmallText
	}
	e.setReady(t, reason, message, result, providerType)
}

// RecordWriteBack records a successful write-back of req in the Tailoring
// status: the branch, the pull request, its change record and the PRCreated
// condition.
func (e *Engine) RecordWriteBack(tailoring *autoscalingv1alpha1.Tailoring, req writeback.Request, result *writeback.Result) {
	if req.Agent != nil {
		e.recordSent(tailoring, req, result)
		return
	}
	tailoring.Status.BranchName = req.Branch
	newPR := result.PR != nil &&
		(result.PR.Number != tailoring.Status.PRNumber || result.PR.URL != tailoring.Status.PRUrl)
	// A pull request the status does not know was opened by a run whose status
	// write was lost, so its cooldown has not started yet.
	if result.CommitSHA != "" || newPR {
		tailoring.Status.LastPRUpdateTime = &metav1.Time{Time: time.Now()}
	}
	if newPR {
		tailoring.Status.MergedAt = nil
		tailoring.Status.Ignored = false
		meta.RemoveStatusCondition(&tailoring.Status.Conditions, ConditionTypePRMerged)
	}
	if result.PR != nil {
		tailoring.Status.PRNumber = result.PR.Number
		tailoring.Status.PRUrl = result.PR.URL
		tailoring.Status.PRState = autoscalingv1alpha1.PRStateOpen
		e.setCondition(tailoring, ConditionTypePRCreated, metav1.ConditionTrue, string(result.Outcome),
			fmt.Sprintf("%s: %s", provider.Sentence(provider.WordingFor(req.Provider).Numbered(result.PR.Number)), result.PR.URL))
	}
	if req.KeepHigher && req.Raise == nil {
		e.setKept(tailoring, result.Kept)
	}
	recordWrittenChange(&tailoring.Status, req, result, e.Clock())
}

// PlaceOfObject returns where Git has the workload of a Tailoring, with a branch of its own for a change of
// another object, or of something else than the resources of that workload. what says what changes.
func PlaceOfObject(t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, cluster string, object writer.TargetName, what string) (writeback.Request, error) {
	req, err := buildWriteBackRequest(t, atelier, cluster)
	if err != nil {
		return req, err
	}
	prefix := ""
	if ps := atelier.Spec.PRSettings; ps != nil {
		prefix = ps.BranchPrefix
	}
	object.Component = what
	req.Branch = prefix + branchOf(cmp.Or(cluster, "cluster"), object)
	return req, nil
}

// buildWriteBackRequest validates the Tailoring's writeBack spec without contacting
// Git. cluster is Engine.ClusterName.
func buildWriteBackRequest(
	tailoring *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
	cluster string,
) (writeback.Request, error) {
	wb := tailoring.Spec.WriteBack
	gp := atelier.Spec.GitProvider
	repo, err := provider.NormalizeRepository(string(gp.Type), gp.BaseURL, wb.Repository)
	if err != nil {
		return writeback.Request{}, err
	}

	base := wb.Branch
	var prefix string
	var labels []string
	if ps := atelier.Spec.PRSettings; ps != nil {
		if base == "" {
			base = ps.BaseBranch
		}
		prefix = ps.BranchPrefix
		labels = ps.Labels
	}

	target := tailoring.Spec.Target
	ns := tailoring.TargetNamespace()
	title := fmt.Sprintf("chore(sartor): right-size %s %s/%s", target.Kind, ns, target.Name)
	if component := tailoring.TargetIdentity().Component; component != "" {
		title += " (" + component + ")"
	}
	branch := controllerBranch(tailoring, atelier)
	if cluster != "" {
		title += " in " + cluster
		branch = prefix + branchOf(cluster, writer.TargetName{
			Kind: target.Kind, Name: target.Name, Namespace: ns, Component: tailoring.TargetIdentity().Component,
		})
	}
	req := writeback.Request{
		Provider:       string(gp.Type),
		Repository:     repo,
		BaseBranch:     base,
		Branch:         branch,
		Cluster:        cluster,
		Path:           wb.Path,
		Type:           wb.Type,
		HelmValuePath:  wb.HelmValuePath,
		Flux:           wb.Flux,
		AutoscalerFile: wb.Autoscaler,
		Target:         writeback.Target{Kind: target.Kind, Name: target.Name, Namespace: ns},
		Workload:       tailoring.TargetIdentity(),
		Title:          title,
		CommitMessage:  title,
		Labels:         labels,
	}
	for _, c := range wb.Containers {
		if req.ContainerPaths == nil {
			req.ContainerPaths = map[string]string{}
		}
		req.ContainerPaths[c.Name] = c.ValuePath
	}
	return req, req.Validate()
}

// WriteBackGuard collects the limits applied to every value written to Git.
func (e *Engine) WriteBackGuard(
	ctx context.Context,
	tailoring *autoscalingv1alpha1.Tailoring,
	atelier *autoscalingv1alpha1.Atelier,
	logger logr.Logger,
) writeback.Guard {
	profile := e.resolveFitProfile(ctx, tailoring, recommender.NewCalculator().GetRegistry(), logger)
	rails := e.rails(atelier, profile)
	if d, err := e.targetDefinition(tailoring.TargetIdentity()); err == nil && d != nil {
		rails.RequireCPU()
	}

	guard := writeback.Guard{
		MinCPU:    rails.MinCPU,
		MaxCPU:    rails.MaxCPU,
		MinMemory: rails.MinMemory,
		MaxMemory: rails.MaxMemory,
	}
	limit := analysis.LimitChange(profile.params, nil, atelier)
	guard.MaxChangePercent, guard.DefaultLimit = limit.Percent, !limit.Chosen()
	if ex := tailoring.Status.LastAnalysis.Explanation; ex != nil {
		guard.LimitRange = ex.LimitRange
		guard.NoShrink = noShrink(ex)
		for _, c := range ex.Containers {
			for _, rc := range c.RuntimeMemoryCaps {
				if f := guard.MemoryLimitFloors[c.Name]; f == nil || rc.MinimumLimit.Cmp(*f) > 0 {
					if guard.MemoryLimitFloors == nil {
						guard.MemoryLimitFloors = map[string]*resource.Quantity{}
					}
					q := rc.MinimumLimit.DeepCopy()
					guard.MemoryLimitFloors[c.Name] = &q
				}
			}
		}
	}
	return guard
}

// buildPRBody renders the PR description. With onlyRaises, plan can have less than what is
// recommended, and the description leaves the rest out.
func buildPRBody(tailoring *autoscalingv1alpha1.Tailoring, plan writeback.Plan, target writer.TargetName, providerType string, onlyRaises bool) string {
	opts := prDescriptionOptions(tailoring, plan, target, providerType)
	if ex := tailoring.Status.LastAnalysis.Explanation; ex != nil {
		if rec := tailoring.Status.ProfileRecommendation; rec != nil && rec.Applied {
			// The warning about the throttling has its own place.
			why, _, _ := strings.Cut(rec.Reason, " "+pattern.ThrottlingNotDetected)
			instead := "that of the policies"
			if name := tailoring.Spec.FitProfileRef.Name; name != "" {
				instead = "FitProfile " + name
			}
			opts.Policy = append([]string{fmt.Sprintf("Sized with %s instead of %s: %s", appliedProfileText(rec), instead, why)}, opts.Policy...)
		}
		for _, c := range ex.Containers {
			var notes []string
			for _, g := range c.Guards {
				if onlyRaises && g.Clamped {
					request, limit := writtenTo(plan, c.Name, g.Resource)
					g.Message = policy.WrittenOnly(g, request, limit)
				}
				if g.Clamped && g.Message != "" {
					notes = append(notes, fmt.Sprintf("%s guard (%s): %s", g.Guard, g.Resource, g.Message))
				}
			}
			for _, w := range c.Warnings {
				request, limit := writtenTo(plan, c.Name, policy.ResourceMemory)
				if w != analysis.ThrottlingNotDetected && (!onlyRaises || policy.WarnsAboutWritten(w, request, limit)) {
					notes = append(notes, w)
				}
			}
			opts.Notes[c.Name] = notes
		}
	}
	opts.GitOps = owner.WriteBackWarnings(tailoring.Status.GitOps)
	for name, n := range plan.Notes {
		opts.Notes[name] = append(opts.Notes[name], n...)
	}
	return writer.GeneratePRDescriptionDetailed(plan.Updates, opts)
}

// writtenTo returns the request and limit that plan has for a container.
func writtenTo(plan writeback.Plan, container, res string) (request, limit *resource.Quantity) {
	for _, u := range plan.Updates {
		if u.ContainerName == container {
			request, limit = plannedValue(u.Requests, res), plannedValue(u.Limits, res)
		}
	}
	return request, limit
}

func plannedValue(v *writer.ResourceValues, res string) *resource.Quantity {
	if v == nil {
		return nil
	}
	return *writerValue(v, res)
}

// undetectedThrottling returns the containers in the pull request that have a cpu
// limit and whose throttling is unknown: those plan updates, and those an open
// pull request changes already.
func undetectedThrottling(tailoring *autoscalingv1alpha1.Tailoring, plan writeback.Plan) []string {
	s := &tailoring.Status
	if s.LastAnalysis.Explanation == nil {
		return nil
	}
	written := map[string]bool{}
	for _, u := range plan.Updates {
		written[u.ContainerName] = true
	}
	if change := findChange(s.Changes, s.PRNumber, s.PRUrl); change != nil && s.PRState == autoscalingv1alpha1.PRStateOpen {
		for _, w := range change.Written {
			written[w.Name] = true
		}
	}
	var out []string
	for _, c := range s.LastAnalysis.Explanation.Containers {
		if written[c.Name] && slices.Contains(c.Warnings, analysis.ThrottlingNotDetected) {
			out = append(out, c.Name)
		}
	}
	return out
}

// prDescriptionOptions describes the workload and its last analysis.
func prDescriptionOptions(tailoring *autoscalingv1alpha1.Tailoring, plan writeback.Plan, target writer.TargetName, providerType string) writer.PRDescriptionOptions {
	last := tailoring.Status.LastAnalysis
	metrics := make(map[string]*writer.MetricsInfo)
	for _, c := range last.Containers {
		metrics[c.Name] = &writer.MetricsInfo{
			P95CPU:    quantityString(c.P95CPU),
			P99CPU:    quantityString(c.P99CPU),
			P95Memory: quantityString(c.P95Memory),
			P99Memory: quantityString(c.P99Memory),
			Runs:      last.Runs != nil,
		}
	}
	opts := writer.PRDescriptionOptions{
		Provider:         providerType,
		Confidence:       confidenceText(last.Confidence),
		AnalysisWindow:   metricsapi.WindowText(last.AnalysisWindow.Duration),
		TargetName:       target.Name,
		TargetKind:       target.Kind,
		TargetGroup:      target.Group,
		Component:        target.Component,
		Cluster:          target.Cluster,
		Namespace:        target.Namespace,
		CurrentResources: plan.Current,
		CurrentLimits:    plan.CurrentLimits,
		Metrics:          metrics,
		Notes:            map[string][]string{},
		Skipped:          plan.Skipped,
		Undetected:       undetectedThrottling(tailoring, plan),
		Untried:          untriedWhy(&tailoring.Status, plan.Updates),
	}
	if ex := last.Explanation; ex != nil {
		opts.Policy = policyLines(ex.Policy, last.Runs != nil)
	}
	return opts
}

// policyLines describes the applied recommendation policy for the PR body.
func policyLines(p *autoscalingv1alpha1.AppliedPolicy, runs bool) []string {
	if p == nil {
		return nil
	}
	memLimit := string(p.MemoryLimit)
	if p.MemoryLimit == autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom && p.MemoryHeadroomPercent != nil {
		memLimit = fmt.Sprintf("%s (%d%%)", memLimit, *p.MemoryHeadroomPercent)
	}
	cpuLimit := string(p.CPULimit)
	if p.CPULimit == autoscalingv1alpha1.CPULimitRatio {
		cpuLimit = fmt.Sprintf("%s (%s x request)", cpuLimit, p.CPULimitRatio)
	}
	peak := fmt.Sprintf("P%d working set of the busiest pod", p.MemoryRequestPercentile)
	if runs {
		peak = "highest working set of a pod in the last runs"
	}
	return []string{
		"Memory requests cover the " + peak,
		"Memory limit policy: " + memLimit,
		"CPU limit policy: " + cpuLimit,
		"Runtime memory cap guard: " + p.RuntimeMemoryCap,
		"Policy source: " + p.Source,
	}
}

func quantityString(q *resource.Quantity) string {
	if q == nil {
		return ""
	}
	return q.String()
}
