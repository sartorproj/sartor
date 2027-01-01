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
	"maps"
	"slices"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	// ConditionTypeAutoscalerNotUpdated is True when the requests of a merged pull
	// request are live but the scaling targets of the same commit aren't.
	ConditionTypeAutoscalerNotUpdated = "AutoscalerNotUpdated"

	// ReasonScalingTargetEdited is the reason of the Ready condition when somebody
	// changed a scaling target in Git that Sartor would replace.
	ReasonScalingTargetEdited = "ScalingTargetEdited"

	// targetsTimeout is how long after the merge the targets may take when the
	// requests are live already.
	targetsTimeout = 30 * time.Minute
)

// conversionOptions returns the settings of the conversion of scaling targets,
// what the last analysis found out about them, and how to ask Git.
func (e *Engine) conversionOptions(t *autoscalingv1alpha1.Tailoring, c *collected, logger logr.Logger) *analysis.ConversionOptions {
	o := &analysis.ConversionOptions{OnlyShown: e.onlyShown(t, c)}
	if p := t.Spec.Autoscaling; p != nil {
		o.UtilizationTargets, o.CPURequestFloor = p.UtilizationTargets, p.CPURequestFloor
	}
	if s := t.Status.Scaling; s != nil {
		o.Previous = s.Conversion
	}
	o.Check = func(ctx context.Context, targets []autoscalingv1alpha1.ConversionTarget) analysis.TargetCheck {
		check := e.checkTargets(ctx, t, c.atelier, targets)
		if check.State != "" {
			logger.Info("The scaling targets are not converted", "state", check.State, "reason", check.Reason, "message", check.Message)
		}
		return check
	}
	return o
}

// onlyShown says why nothing is written to Git for t, or "".
func (e *Engine) onlyShown(t *autoscalingv1alpha1.Tailoring, c *collected) string {
	why := ""
	switch _, message := withheld(c.target, c.ownerTargeted); {
	case t.Spec.Paused:
		why = "the Tailoring is paused"
	case e.blocked() != nil:
		return "Only shown. " + e.blocked().Message
	case message != "":
		return "Only shown. " + message
	case t.Status.Ignored:
		why = fmt.Sprintf("the last %s was closed with the %s label", PullRequestWording(&t.Status).Name, SartorIgnoreLabel)
	case !e.EnableGitWriteBack:
		why = "write-back to Git is turned off"
	default:
		return ""
	}
	return "Only shown, because " + why + "."
}

// checkTargets compares the targets of the autoscaler with those in Git.
func (e *Engine) checkTargets(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, live []autoscalingv1alpha1.ConversionTarget,
) analysis.TargetCheck {
	refused := func(reason, message string) analysis.TargetCheck {
		return analysis.TargetCheck{State: autoscalingv1alpha1.TargetNotConvertible, Reason: reason, Message: message}
	}
	waiting := func(reason, message string) analysis.TargetCheck {
		return analysis.TargetCheck{State: autoscalingv1alpha1.TargetWaiting, Reason: reason, Message: message}
	}
	req, err := buildWriteBackRequest(t, atelier, e.ClusterName)
	if err == nil {
		req.Definition, err = e.targetDefinition(t.TargetIdentity())
	}
	if err != nil {
		return refused(writer.ReasonNotEditable, err.Error())
	}
	var inGit []writer.ScalingTarget
	var nameInGit string
	readWith := func(fn func(provider.Provider) error) error {
		run := func() error {
			p, err := e.GitProvider(ctx, atelier)
			if err != nil {
				return err
			}
			return fn(p)
		}
		if e.GitLog != nil {
			return e.GitLog.Read(ctx, run)
		}
		return run()
	}
	err = readWith(func(p provider.Provider) error {
		var rerr error
		inGit, nameInGit, rerr = writeback.ReadTargets(ctx, p, req, live[0].Kind, live[0].Name)
		return rerr
	})
	var why *writer.TargetsError
	switch {
	case errors.As(err, &why):
		return refused(why.Reason, fmt.Sprintf("%s: %s", req.AutoscalerPath(), why.Message))
	case err != nil:
		return waiting(analysis.ReasonGitUnavailable, fmt.Sprintf("The targets in Git can't be compared now: %v", err))
	}
	if message := differs(inGit, live); message != "" {
		return waiting(analysis.ReasonGitDiffersFromCluster, fmt.Sprintf(
			"%s, so a change isn't applied yet or somebody has edited the autoscaler in the cluster.", message))
	}
	if branch := openBranch(t, atelier); branch != "" {
		openReq, name := req, ""
		openReq.BaseBranch = branch
		err = readWith(func(p provider.Provider) (rerr error) {
			_, name, rerr = writeback.ReadTargets(ctx, p, openReq, live[0].Kind, live[0].Name)
			return rerr
		})
		w := PullRequestWording(&t.Status)
		number := w.Numbered(t.Status.PRNumber)
		problem := ""
		switch {
		case errors.As(err, &why):
			problem = why.Message
		case err != nil:
			return waiting(analysis.ReasonGitUnavailable, fmt.Sprintf("The targets on the branch of %s can't be read now: %v", number, err))
		case name != nameInGit:
			why, problem = &writer.TargetsError{Reason: writer.ReasonAutoscalerNotInGit}, fmt.Sprintf(
				"The %s is called %s there and %s on %s.", live[0].Kind, name, nameInGit, req.BaseBranch)
		}
		if problem != "" {
			return refused(why.Reason, fmt.Sprintf(
				"The scaling target can't be written to the open %s. %s: %s Update its branch %s from %s, or merge or close it. Until then, requests are sized for the percentage.",
				number, openReq.AutoscalerPath(), problem, branch, req.BaseBranch))
		}
	}
	other, err := e.sharesTargets(ctx, t, atelier, req, live[0].Name)
	switch {
	case err != nil:
		return waiting(analysis.ReasonGitUnavailable, fmt.Sprintf("It can't be checked whether other workloads use the same file: %v", err))
	case other != "":
		return refused(writer.ReasonSharedFile, fmt.Sprintf("%s has the targets of %s too, which can have other requests.", req.AutoscalerPath(), other))
	}
	return analysis.TargetCheck{}
}

// differs describes the first target that isn't the same in Git and in the
// cluster.
func differs(inGit []writer.ScalingTarget, live []autoscalingv1alpha1.ConversionTarget) string {
	name := func(t writer.ScalingTarget) string {
		if t.Container != "" {
			return t.Resource + " target for container " + t.Container
		}
		return t.Resource + " target"
	}
	left := slices.Clone(inGit)
	for i := range live {
		want := writeback.TargetOf(&live[i], &live[i].Before)
		j := slices.IndexFunc(left, func(g writer.ScalingTarget) bool { return g.Resource == want.Resource && g.Container == want.Container })
		switch {
		case j < 0:
			return fmt.Sprintf("The autoscaler has a %s of %s, and Git has none", name(want), want)
		case !left[j].Equal(want):
			return fmt.Sprintf("The %s is %s in Git and %s in the cluster", name(want), left[j], want)
		}
		left = slices.Delete(left, j, j+1)
	}
	if len(left) > 0 {
		return fmt.Sprintf("Git has a %s of %s, and the autoscaler has none", name(left[0]), left[0])
	}
	return ""
}

// sharesTargets returns another workload that gets its targets from the same place
// in Git but its requests from another one, or "". A fixed target fits only one
// request.
func (e *Engine) sharesTargets(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, req writeback.Request, autoscaler string,
) (string, error) {
	others, err := e.others(ctx, t)
	if err != nil {
		return "", err
	}
	for i := range others {
		o := &others[i]
		other, err := buildWriteBackRequest(o, atelier, "")
		if err != nil || other.Repository != req.Repository || other.BaseBranch != req.BaseBranch || other.AutoscalerPath() != req.AutoscalerPath() {
			continue
		}
		sameName := o.TargetIdentity().Kind == t.TargetIdentity().Kind && other.Target.Name == req.Target.Name
		if sameName && samePlace(&other, &req) {
			continue
		}
		shared := sameName || slices.ContainsFunc(o.Status.Autoscalers, func(a autoscalingv1alpha1.DetectedAutoscaler) bool {
			return a.Name == autoscaler || a.ManagedBy == autoscaler
		})
		if path := valuePath(&req); path != "" || valuePath(&other) != "" {
			shared = path == valuePath(&other) && equality.Semantic.DeepEqual(other.Flux, req.Flux)
		}
		if shared {
			name := o.TargetIdentity().String()
			if cluster := store.ClusterOf(o); cluster != "" {
				name += " in cluster " + cluster
			}
			return name, nil
		}
	}
	return "", nil
}

// others returns the Tailorings except t.
func (e *Engine) others(ctx context.Context, t *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
	if e.Others != nil {
		return e.Others(ctx, t)
	}
	all, err := e.Store.Tailorings(ctx, store.Filter{})
	return slices.DeleteFunc(all, func(o autoscalingv1alpha1.Tailoring) bool { return o.Namespace == t.Namespace && o.Name == t.Name }), err
}

func valuePath(r *writeback.Request) string {
	if r.AutoscalerFile == nil {
		return ""
	}
	return r.AutoscalerFile.HelmValuePath
}

// samePlace reports whether both have their requests in the same place too.
func samePlace(a, b *writeback.Request) bool {
	return a.Path == b.Path && a.Type == b.Type && a.HelmValuePath == b.HelmValuePath &&
		maps.Equal(a.ContainerPaths, b.ContainerPaths) && equality.Semantic.DeepEqual(a.Flux, b.Flux)
}

func conversionOf(t *autoscalingv1alpha1.Tailoring) []autoscalingv1alpha1.ConversionTarget {
	if s := t.Status.Scaling; s != nil && s.Conversion != nil && s.Conversion.UtilizationTargets == autoscalingv1alpha1.UtilizationTargetsConvert {
		return s.Conversion.Targets
	}
	return nil
}

func sameTargetOf(a, b *autoscalingv1alpha1.ConversionTarget) bool {
	return a.Kind == b.Kind && a.Name == b.Name && a.Resource == b.Resource && a.Container == b.Container
}

func findTarget(targets []autoscalingv1alpha1.ConversionTarget, t *autoscalingv1alpha1.ConversionTarget) *autoscalingv1alpha1.ConversionTarget {
	if i := slices.IndexFunc(targets, func(o autoscalingv1alpha1.ConversionTarget) bool { return sameTargetOf(&o, t) }); i >= 0 {
		return &targets[i]
	}
	return nil
}

// convertedResources returns the resources whose targets the recommendation
// converts.
func convertedResources(t *autoscalingv1alpha1.Tailoring) (out []string) {
	for _, target := range conversionOf(t) {
		if target.State == autoscalingv1alpha1.TargetConverted {
			out = append(out, target.Resource)
		}
	}
	return out
}

// goesBack reports whether the open pull request converts a target that must
// stay a percentage now. c is its record.
func goesBack(t *autoscalingv1alpha1.Tailoring, c *autoscalingv1alpha1.ChangeRecord) bool {
	return c != nil && c.Autoscaling != nil && slices.ContainsFunc(c.Autoscaling.Targets, func(old autoscalingv1alpha1.ConversionTarget) bool {
		return mustGoBack(conversionOf(t), &old)
	})
}

func mustGoBack(now []autoscalingv1alpha1.ConversionTarget, old *autoscalingv1alpha1.ConversionTarget) bool {
	target := findTarget(now, old)
	return target == nil || target.State != autoscalingv1alpha1.TargetConverted && target.State != autoscalingv1alpha1.TargetWaiting
}

// openChange returns the record of the open pull request, or nil.
func openChange(s *autoscalingv1alpha1.TailoringStatus) *autoscalingv1alpha1.ChangeRecord {
	if s.PRNumber == 0 || s.PRState != autoscalingv1alpha1.PRStateOpen {
		return nil
	}
	return findChange(s.Changes, s.PRNumber, s.PRUrl)
}

// leaveWaiting takes the values out of plan whose scaling target can't be compared
// with Git, or that an open pull request writes together with a target that has to
// wait. They are the current ones, and Git may have newer ones that aren't live
// yet. A value that is raised stays, with its request or limit.
func leaveWaiting(t *autoscalingv1alpha1.Tailoring, plan *writeback.Plan) {
	open := openChange(&t.Status)
	for _, target := range conversionOf(t) {
		if target.State != autoscalingv1alpha1.TargetWaiting {
			continue
		}
		inOpen := open != nil && open.Autoscaling != nil && findTarget(open.Autoscaling.Targets, &target) != nil
		if !inOpen && target.Reason != analysis.ReasonGitDiffersFromCluster && target.Reason != analysis.ReasonGitUnavailable {
			continue
		}
		for i := range plan.Updates {
			u := &plan.Updates[i]
			if target.Container != "" && target.Container != u.ContainerName {
				continue
			}
			requests, limits := writerValue(u.Requests, target.Resource), writerValue(u.Limits, target.Resource)
			raises := func(new **resource.Quantity, live *writer.ResourceValues) bool {
				if new == nil || *new == nil {
					return false
				}
				old := writerValue(live, target.Resource)
				return old == nil || *old == nil || (*new).Cmp(**old) > 0
			}
			if raises(requests, plan.Current[u.ContainerName]) || raises(limits, plan.CurrentLimits[u.ContainerName]) {
				continue
			}
			for _, v := range []**resource.Quantity{requests, limits} {
				if v != nil {
					*v = nil
				}
			}
		}
	}
	plan.Updates = slices.DeleteFunc(plan.Updates, func(u writer.ResourceUpdate) bool { return u.Empty() })
}

func writerValue(v *writer.ResourceValues, res string) **resource.Quantity {
	switch {
	case v == nil:
		return nil
	case res == scaling.ResourceCPU:
		return &v.CPU
	}
	return &v.Memory
}

// autoscalerEdit returns what the pull request does to the scaling targets, or
// nil. A target is converted when the request that it is about changes, and it
// stays converted in an open pull request until it can't be any more.
func autoscalerEdit(t *autoscalingv1alpha1.Tailoring, path string, plan writeback.Plan) *writeback.AutoscalerEdit {
	var open []autoscalingv1alpha1.ConversionTarget
	if c := openChange(&t.Status); c != nil && c.Autoscaling != nil {
		open = c.Autoscaling.Targets
	}
	out := &writeback.AutoscalerEdit{}
	var converted []autoscalingv1alpha1.ConversionTarget
	now, changed := conversionOf(t), writeback.ChangedRequests(plan.Updates, plan.Current)
	for i := range now {
		target := &now[i]
		old := findTarget(open, target)
		if target.State != autoscalingv1alpha1.TargetConverted || old == nil && !slices.Contains(changed, target.Resource) {
			continue
		}
		if openFix(t) != nil {
			// A new target can be lower. It waits until the pull request is merged or closed.
			if old != nil {
				converted = append(converted, *old.DeepCopy())
			}
			continue
		}
		edit := writeback.TargetEdit{From: []writer.ScalingTarget{writeback.TargetOf(target, &target.Before)}, To: writeback.TargetOf(target, target.After)}
		if old != nil {
			edit.From = append(edit.From, writeback.TargetOf(old, old.After), writeback.TargetOf(old, &old.Before))
		}
		out.Kind, out.Name = target.Kind, target.Name
		out.Edits = append(out.Edits, edit)
		record := *target.DeepCopy()
		record.ConfirmedRange = nil
		converted = append(converted, record)
	}
	for i := range open {
		old := &open[i]
		target := findTarget(now, old)
		switch {
		case mustGoBack(now, old):
			out.Kind, out.Name = old.Kind, old.Name
			out.Edits = append(out.Edits, writeback.TargetEdit{
				From: []writer.ScalingTarget{writeback.TargetOf(old, old.After)}, To: writeback.TargetOf(old, &old.Before),
			})
		case target.State == autoscalingv1alpha1.TargetWaiting:
			converted = append(converted, *old.DeepCopy())
		}
	}
	if len(out.Edits) == 0 && len(converted) == 0 {
		return nil
	}
	if len(converted) > 0 {
		out.Converted = &autoscalingv1alpha1.ChangeAutoscaling{Path: path, Targets: converted}
	}
	return out
}

// backInItsFile lets a request that only takes targets back do it in the file where
// the open pull request changed them. The settings can name another one by now.
func backInItsFile(t *autoscalingv1alpha1.Tailoring, req *writeback.Request) {
	c := openChange(&t.Status)
	if req.Autoscaler == nil || req.Autoscaler.Converted != nil || c == nil || c.Autoscaling == nil || c.Autoscaling.Path == req.AutoscalerPath() {
		return
	}
	file := autoscalingv1alpha1.AutoscalerWriteBack{}
	if req.AutoscalerFile != nil {
		file = *req.AutoscalerFile
	}
	file.Path = c.Autoscaling.Path
	req.AutoscalerFile = &file
}

// targetsNotLive describes the first scaling target of a change that the
// autoscaler doesn't have; empty when it has all of them.
func targetsNotLive(c *autoscalingv1alpha1.ChangeRecord, view *analysis.WorkloadView) string {
	if c.Autoscaling == nil {
		return ""
	}
	for i := range c.Autoscaling.Targets {
		t := &c.Autoscaling.Targets[i]
		if t.After == nil {
			continue
		}
		want := writeback.TargetOf(t, t.After)
		objects := []autoscalingv1alpha1.DetectedAutoscaler{{Kind: t.Kind, Name: t.Name}}
		for _, a := range view.Autoscalers {
			if t.Kind == autoscalingv1alpha1.AutoscalerKindScaledObject && a.Kind == autoscalingv1alpha1.AutoscalerKindHPA && a.ManagedBy == t.Name {
				objects = append(objects, a)
			}
		}
		for _, o := range objects {
			d, ok := view.AutoscalerDetails[scaling.DetailsKey(o.Kind, o.Name)]
			if !ok {
				return fmt.Sprintf("%s %s isn't there or can't be read", o.Kind, o.Name)
			}
			j := slices.IndexFunc(d.Metrics, func(m scaling.Metric) bool { return m.Resource == t.Resource && m.Container == t.Container })
			if j < 0 {
				return fmt.Sprintf("%s %s has no %s target, and %s was written", o.Kind, o.Name, t.Resource, want)
			}
			live := writer.ScalingTarget{Resource: t.Resource, Container: t.Container, Utilization: d.Metrics[j].Utilization, Value: d.Metrics[j].Value}
			if !live.Equal(want) {
				return fmt.Sprintf("%s %s has a %s target of %s, not the %s that was written", o.Kind, o.Name, t.Resource, live, want)
			}
		}
	}
	return ""
}

// setAutoscalerNotUpdated warns when only half of c, the last merged change, is
// live.
func (e *Engine) setAutoscalerNotUpdated(t *autoscalingv1alpha1.Tailoring, c *autoscalingv1alpha1.ChangeRecord, view *analysis.WorkloadView) {
	targets := ""
	if c != nil && c.Autoscaling != nil && c.MergedAt != nil && c.Autoscaling.LiveAt == nil && c.Verification.Phase == autoscalingv1alpha1.VerificationAwaitingRollout {
		targets = targetsNotLive(c, view)
	}
	if targets == "" || notLive(c.Written, view) != "" || e.Clock().Sub(c.MergedAt.Time) < targetsTimeout {
		meta.RemoveStatusCondition(&t.Status.Conditions, ConditionTypeAutoscalerNotUpdated)
		return
	}
	e.setCondition(t, ConditionTypeAutoscalerNotUpdated, metav1.ConditionTrue, "RequestsOnly", fmt.Sprintf(
		"The requests of %s are live, but not the scaling target: %s. Until it is, pods are added earlier than before. "+
			"Check whether %s is applied: it can belong to another application of Flux or Argo CD, or differences in the autoscaler are ignored there.",
		provider.WordingFor(c.Provider).Numbered(c.PRNumber), targets, c.Autoscaling.Path))
}
