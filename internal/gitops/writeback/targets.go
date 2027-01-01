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

package writeback

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// ErrTargetEdited means that Git has another scaling target than the ones that
// Sartor knows, so somebody has changed it.
var ErrTargetEdited = errors.New("somebody has changed the scaling target")

// TargetEdit replaces a scaling target.
type TargetEdit struct {
	// From are the values that are replaced. Another one is left alone.
	From []writer.ScalingTarget
	To   writer.ScalingTarget
}

// AutoscalerEdit is what a request does to the scaling targets of an autoscaler,
// in the same commit as the requests.
type AutoscalerEdit struct {
	Kind  autoscalingv1alpha1.AutoscalerKind
	Name  string
	Edits []TargetEdit
	// Converted are the targets that the pull request converts with this edit;
	// nil when it leaves all of them as they are.
	Converted *autoscalingv1alpha1.ChangeAutoscaling
}

// TargetOf returns the target of t with the value v.
func TargetOf(t *autoscalingv1alpha1.ConversionTarget, v *autoscalingv1alpha1.TargetValue) writer.ScalingTarget {
	return writer.ScalingTarget{Resource: t.Resource, Container: t.Container, Utilization: ptr.Deref(v.AverageUtilization, 0), Value: v.AverageValue}
}

// AutoscalerPath returns the file with the scaling targets.
func (r Request) AutoscalerPath() string {
	if a := r.AutoscalerFile; a != nil && a.Path != "" {
		return a.Path
	}
	return r.Path
}

// converted returns the targets that the pull request converts, or nil.
func (r Request) converted() *autoscalingv1alpha1.ChangeAutoscaling {
	switch {
	case r.Autoscaler != nil:
		return r.Autoscaler.Converted
	case r.Change != nil && r.Change.State == provider.StateOpen:
		return r.Change.Autoscaling
	}
	return nil
}

func (r Request) convertedResources() (out []string) {
	if c := r.converted(); c != nil {
		for _, t := range c.Targets {
			out = append(out, t.Resource)
		}
	}
	return out
}

func (r Request) autoscalerPlace(kind autoscalingv1alpha1.AutoscalerKind, name string) writer.AutoscalerPlace {
	out := writer.AutoscalerPlace{Kind: string(kind), Name: name, Namespace: r.Target.Namespace, Workload: r.manifestTarget()}
	if a := r.AutoscalerFile; a != nil && r.helmValues() {
		out.ValuePath = a.HelmValuePath
	}
	switch {
	case out.ValuePath != "" && r.Type == autoscalingv1alpha1.WriteBackTypeFluxHelmRelease:
		out.Release = ptr.To(r.fluxRelease())
	case r.Type == autoscalingv1alpha1.WriteBackTypeFluxKustomization && r.AutoscalerPath() == r.Path:
		out.Kustomization = ptr.To(r.fluxKustomization())
	}
	return out
}

// ReadTargets returns the cpu and memory targets of an autoscaler on the base
// branch, and its name in the manifest if it has one. A *writer.TargetsError says
// why they can't be changed there.
func ReadTargets(
	ctx context.Context, p provider.Provider, req Request, kind autoscalingv1alpha1.AutoscalerKind, name string,
) ([]writer.ScalingTarget, string, error) {
	place, path := req.autoscalerPlace(kind, name), req.AutoscalerPath()
	content, err := p.GetFileContent(ctx, req.Repository, path, req.BaseBranch)
	if errors.Is(err, provider.ErrNotFound) {
		return nil, "", &writer.TargetsError{Reason: writer.ReasonAutoscalerNotInGit, Message: fmt.Sprintf("There is no file %s on the branch %s.", path, req.BaseBranch)}
	}
	if err != nil {
		return nil, "", err
	}
	if place.ValuePath == "" && req.helmValues() && path == req.Path {
		return nil, "", req.unknownPlace(content)
	}
	targets, err := writer.ReadScalingTargets(content, place)
	return targets, writer.AutoscalerName(content, place), err
}

// unknownPlace says what to do when it isn't known where Helm values have the
// targets.
func (r Request) unknownPlace(content []byte) error {
	var release *writer.FluxRelease
	if r.Type == autoscalingv1alpha1.WriteBackTypeFluxHelmRelease {
		release = ptr.To(r.fluxRelease())
	}
	const list = "set writeBack.autoscaler.helmValuePath to the path of a value with the whole list of metrics or triggers"
	if path := writer.PercentageValue(content, release); path != "" {
		return &writer.TargetsError{Reason: writer.ReasonPercentageOnly, Message: fmt.Sprintf(
			"The chart seems to take only a percentage, in %s. If it can take a list, or after you extend it, %s.", path, list)}
	}
	return &writer.TargetsError{Reason: writer.ReasonAutoscalerNotInGit, Message: fmt.Sprintf(
		"It isn't known where Git has the autoscaler. If the chart creates it, %s. If it has its own manifest, set writeBack.autoscaler.path.", list)}
}

// readFiles returns the files that a request changes, at ref of the branch name.
func readFiles(ctx context.Context, p provider.Provider, req Request, ref, name string) (map[string][]byte, error) {
	files := map[string][]byte{}
	paths := []string{req.Path}
	inOpen := req.KeepHigher && req.Change != nil && req.Change.State == provider.StateOpen && req.Change.Autoscaling != nil
	if req.Autoscaler != nil || inOpen {
		paths = append(paths, req.AutoscalerPath())
	}
	for _, path := range slices.Compact(paths) {
		content, err := p.GetFileContent(ctx, req.Repository, path, ref)
		if errors.Is(err, provider.ErrNotFound) {
			if path != req.Path && (req.Autoscaler == nil || req.Autoscaler.Converted == nil) {
				continue
			}
			return nil, fmt.Errorf("%s@%s: %w", path, name, provider.ErrNotFound)
		}
		if err != nil {
			return nil, err
		}
		files[path] = content
	}
	return files, nil
}

// render changes the scaling targets and then the requests and limits. It
// returns the files that are different then.
func render(files map[string][]byte, req Request, updates []writer.ResourceUpdate) (*rendered, error) {
	content, path := files[req.Path], req.AutoscalerPath()
	edited, notes, err := editTargets(files[path], req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if path == req.Path {
		content = edited
	}
	r := &rendered{}
	if len(updates) > 0 || req.Autoscaler == nil {
		if r, err = renderResources(content, req, updates); err != nil {
			return nil, err
		}
	}
	r.notes = append(notes, r.notes...)
	if len(r.changes) > 0 {
		content = r.changes[0].Content
	}
	r.changes = changed(req.Path, files[req.Path], content)
	if path != req.Path {
		r.changes = append(r.changes, changed(path, files[path], edited)...)
	}
	return r, nil
}

func editTargets(content []byte, req Request) ([]byte, []string, error) {
	a := req.Autoscaler
	if a == nil || len(a.Edits) == 0 {
		return content, nil, nil
	}
	place := req.autoscalerPlace(a.Kind, a.Name)
	have, err := writer.ReadScalingTargets(content, place)
	// Without the autoscaler or its list there is nothing to take back.
	if gone := new(writer.TargetsError); a.Converted == nil && errors.As(err, &gone) &&
		(gone.Reason == writer.ReasonAutoscalerNotInGit || gone.Reason == writer.ReasonListNotInFile) {
		return content, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	targets := make([]writer.ScalingTarget, 0, len(a.Edits))
	for _, e := range a.Edits {
		if a.Converted == nil && !slices.ContainsFunc(have, func(t writer.ScalingTarget) bool { return t.Resource == e.To.Resource && t.Container == e.To.Container }) {
			continue
		}
		for _, t := range have {
			if t.Resource == e.To.Resource && t.Container == e.To.Container && !slices.ContainsFunc(append(e.From, e.To), t.Equal) {
				return nil, nil, fmt.Errorf("%w: the %s target of %s %s is %s, and not %s", ErrTargetEdited, t.Resource, a.Kind, a.Name, t, joinTargets(e.From))
			}
		}
		targets = append(targets, e.To)
	}
	res, err := writer.SetScalingTargets(content, place, targets)
	if err != nil {
		return nil, nil, err
	}
	return res.Content, res.Notes, nil
}

// without returns a without what it does to a target.
func (a AutoscalerEdit) without(res, container string) AutoscalerEdit {
	a.Edits = slices.DeleteFunc(slices.Clone(a.Edits), func(e TargetEdit) bool { return e.To.Resource == res && e.To.Container == container })
	if a.Converted = a.Converted.DeepCopy(); a.Converted != nil {
		a.Converted.Targets = slices.DeleteFunc(a.Converted.Targets, func(t autoscalingv1alpha1.ConversionTarget) bool {
			return t.Resource == res && t.Container == container
		})
		if len(a.Converted.Targets) == 0 {
			a.Converted = nil
		}
	}
	return a
}

// withoutDeleted returns r without the targets that somebody has deleted in the open pull request,
// whose file with the targets is content.
func (r Request) withoutDeleted(content []byte) Request {
	if r.Autoscaler == nil || r.Autoscaler.Converted == nil {
		return r
	}
	have, err := writer.ReadScalingTargets(content, r.autoscalerPlace(r.Autoscaler.Kind, r.Autoscaler.Name))
	if err != nil {
		return r // Writing the targets says why.
	}
	edit := *r.Autoscaler
	for _, e := range r.Autoscaler.Edits {
		if !slices.ContainsFunc(have, func(t writer.ScalingTarget) bool { return t.Resource == e.To.Resource && t.Container == e.To.Container }) {
			edit = edit.without(e.To.Resource, e.To.Container)
		}
	}
	r.Autoscaler = &edit
	return r
}

func joinTargets(targets []writer.ScalingTarget) string {
	var out []string
	for _, t := range targets {
		if s := t.String(); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return strings.Join(out, " or ")
}

// conversionSection explains the converted targets to reviewers.
func conversionSection(req Request) string {
	c := req.converted()
	if c == nil {
		return ""
	}
	var b strings.Builder
	name := req.wording().Name
	b.WriteString("\n\n### Scaling targets\n\nThis " + name + " also replaces utilization targets with a fixed usage per pod:\n\n")
	b.WriteString("| Autoscaler | Target | Before | After | Calculated from |\n|---|---|---|---|---|\n")
	for i := range c.Targets {
		t := &c.Targets[i]
		what, of := t.Resource, "a running pod requests, with all its containers and sidecars"
		if t.Container != "" {
			what, of = t.Resource+" of container `"+t.Container+"`", "the container requests in a running pod"
		}
		before := TargetOf(t, &t.Before)
		from := ""
		if t.RequestBase != nil {
			from = fmt.Sprintf("%s of the %s that %s", before, t.RequestBase, of)
		}
		fmt.Fprintf(&b, "| %s `%s` | %s | %s | %s | %s |\n", t.Kind, t.Name, what, before, TargetOf(t, cmp.Or(t.After, &autoscalingv1alpha1.TargetValue{})), from)
	}
	b.WriteString("\n- Pods are added at the same usage as before. From now on, that usage doesn't change with the request any more.\n")
	b.WriteString("- A cpu request can be higher here than what Sartor recommends while the target stays a percentage. " +
		"Unless `cpuRequestFloor` is `usage`, it isn't below the usage at which pods are added.\n")
	if c.Path != req.Path {
		fmt.Fprintf(&b, "- The target is in `%s`, so it can be applied earlier or later than the requests. Pods aren't added later than now in the meantime, but there can be more of them for a short time.\n", c.Path)
	} else {
		b.WriteString("- If the requests are applied before the target, there can be more pods than usual for a short time.\n")
	}
	switch a := req.AutoscalerFile; {
	case a != nil && a.HelmValuePath != "":
		fmt.Fprintf(&b, "- Check that no other workload uses `%s` of these Helm values. It would get the same target.\n", a.HelmValuePath)
	case c.Path != req.Path:
		b.WriteString("- Check that no other workload, namespace or cluster uses this file with other requests. It would get the same target.\n")
	}
	fmt.Fprintf(&b, "- To keep the percentage, set `utilizationTargets` to `keep`, and Sartor takes the target out of this %s. After the merge, do that first and then revert it.\n", name)
	return b.String()
}
