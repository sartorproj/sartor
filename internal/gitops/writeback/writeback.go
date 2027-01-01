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
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/podvalues"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// Target identifies the workload being written back.
type Target struct {
	Kind      string
	Name      string
	Namespace string
}

// Request describes one write-back for one Tailoring.
type Request struct {
	// Provider is the Git provider type of the Atelier. It is recorded and
	// decides whether texts say pull request or merge request.
	Provider string
	// Repository is the path returned by provider.NormalizeRepository, such
	// as "owner/repo".
	Repository string
	// BaseBranch is the branch PRs target.
	BaseBranch string
	// Branch is the Sartor-owned head branch; one per Tailoring.
	Branch        string
	Path          string
	Type          autoscalingv1alpha1.WriteBackType
	HelmValuePath string
	// ContainerPaths has the value path of each container instead of
	// HelmValuePath.
	ContainerPaths map[string]string
	// Flux selects the resource of Flux in the file; nil for its only one.
	Flux *autoscalingv1alpha1.FluxWriteBack
	// AutoscalerFile says where Git has the scaling targets; nil for a manifest
	// in the same file.
	AutoscalerFile *autoscalingv1alpha1.AutoscalerWriteBack
	// Autoscaler changes scaling targets too; nil leaves them alone.
	Autoscaler *AutoscalerEdit
	Target     Target
	// Cluster is that of the target when several clusters can be in the
	// repository, or empty.
	Cluster string
	// Workload is the target as the Tailoring status records it.
	Workload autoscalingv1alpha1.TargetIdentity
	// Definition says where a resource other than a Deployment, StatefulSet or
	// DaemonSet has the values of its containers; nil for those.
	Definition *targetkind.Definition
	// InitContainers names the init containers and native sidecars among
	// Containers.
	InitContainers []string
	// OnlyContainer is the container of a workload that has just one, not
	// counting init containers but counting excluded ones; empty otherwise.
	OnlyContainer string
	// Containers names every container of the workload except the excluded
	// ones, including containers without an update. Helm write-back needs it
	// to know whose values helmValuePath holds.
	Containers    []string
	Updates       []writer.ResourceUpdate
	Title         string
	Body          string
	CommitMessage string
	// Labels are added to a newly opened pull request.
	Labels []string

	// Current holds the live requests of the updated containers; it decides
	// which resources' requests change (for HPA scaling-point notes).
	Current map[string]*writer.ResourceValues
	// Live holds the live requests and limits per container; only recorded,
	// as the state before the change.
	Live map[string]autoscalingv1alpha1.ResourceRequirements
	// NoShrink holds the containers that ran short of cpu or memory. Values an
	// open pull request lowers for them are set back to Live, when Change says
	// that Sartor wrote them.
	NoShrink map[string]NoShrink
	// Needed has by container what should be written now. CorrectOpen raises values of an
	// open pull request that are clearly below it. Apply doesn't use it.
	Needed map[string]writer.ResourceUpdate
	// MinChangePercent is from which change on a pull request is worth it. CorrectOpen uses it to
	// say when an open one no longer is, and Apply opens none for less next to values that stay.
	// Zero is for a change that somebody asked for.
	MinChangePercent int32
	// Change is the record of the pull request the Tailoring has open; nil
	// when there is none.
	Change *autoscalingv1alpha1.ChangeRecord
	// Autoscalers are the autoscalers detected for the workload.
	Autoscalers []autoscalingv1alpha1.DetectedAutoscaler
	// LiveFromPods means the live values were read from running pods
	// (metrics-only mode): containers missing from Git are skipped instead of
	// added or failing, since pods can carry injected sidecars.
	LiveFromPods bool
	// AlignedResources are the resources whose requests were sized for an
	// HPA Utilization target; ScaledObject triggers on them are not rescaled.
	AlignedResources []string
	// Undetected holds the containers of the pull request that have a cpu limit
	// and whose throttling is unknown. The description names them.
	Undetected []string
	// VPABounds are the recommended VPA bounds by VPA name and container,
	// applied by raw write-back.
	VPABounds map[string]map[string]writer.VPABounds
	// Raise is set when values may only be raised in Git; nil writes Updates as they are.
	Raise *Raise
	// Describe renders the description from everything that the pull request changes. Without Raise,
	// it is used while that has a fix, and when less is written than Updates has.
	Describe func(Plan) string
	// KeepHigher leaves values alone that are higher in the base branch than what is running.
	KeepHigher bool
	// Template is what the workload itself has, for containers whose pods have other values from an
	// agent. Git is ahead when it is higher than that, not when the agent has lowered the pods.
	Template map[string]autoscalingv1alpha1.ResourceRequirements
	// kept says which ones stay and why, and trimmed that Updates has less than was asked for.
	kept    []string
	trimmed bool
	// onlyRaise is set when nothing may get lower: with Raise, and while the pull request has a fix.
	onlyRaise bool
	// limitNotes say which limits are added that only the workload had.
	limitNotes []string
	// Trigger is what ApplyTrigger does besides the requests; Apply leaves
	// it alone, because the engine writes it in its own step.
	Trigger *TriggerEdit
	// Approved are the only values that may change in Git, or nil when nobody has to approve them.
	Approved []FileEdit

	// Agent is set when the agent of the cluster gives the values to the pods. Nothing is
	// written to Git then, and everything about Git is empty.
	Agent *AgentTarget
}

// AgentTarget is a workload whose pods an agent changes.
type AgentTarget struct {
	UID string
	// Template has what the pod template sets for each container, and Live what new pods get.
	// They are the same until the agent has changed something.
	Template, Live map[string]autoscalingv1alpha1.ResourceRequirements
	// Changed are the containers that an earlier change is about.
	Changed []string
	// Limits are what the agent allows, or nil if it hasn't said. It checks them itself too.
	Limits *podvalues.Limits
	// Pod is what the pod template says, with what a LimitRange adds.
	Pod *corev1.PodSpec
	// RunningOnly is true when new pods come with Template, until the agent changes them too.
	RunningOnly bool
	// Automatic is true when nobody has to approve what Sartor recommends.
	Automatic bool
}

// ErrOtherTarget means that the open pull request of the Tailoring's branch was
// opened for another workload. Its changes must not be mixed with new ones.
var ErrOtherTarget = errors.New("it was opened for another workload; merge or close it first")

// Outcome describes what Apply did.
type Outcome string

const (
	// OutcomeCreated means a new pull request was opened.
	OutcomeCreated Outcome = "Created"
	// OutcomeUpdated means the existing open pull request received a new commit.
	OutcomeUpdated Outcome = "Updated"
	// OutcomeUnchanged means Git already contains the recommended values; nothing was written.
	OutcomeUnchanged Outcome = "Unchanged"
	// OutcomeSent means that the agent has the change, and OutcomeRefused that it doesn't want it.
	OutcomeSent    Outcome = "Sent"
	OutcomeRefused Outcome = "Refused"
)

// Result is the result of Apply.
type Result struct {
	Outcome Outcome
	// PR is the open pull request, if any.
	PR        *provider.PullRequest
	CommitSHA string
	// Autoscalers reports the autoscalers edited (or left alone) in Git.
	Autoscalers []writer.AutoscalerNote
	// Skipped lists containers not written because they are not in Git.
	Skipped []string
	// Shortfall is what the open pull request took from containers in
	// Request.NoShrink; nil without an open pull request.
	Shortfall *Shortfall
	// Raised are the updates that were written when OnlyRaised or Partial is set.
	Raised []writer.ResourceUpdate
	// Partial is set when values stay that are higher in the base branch than what is running.
	// Autoscaler is what was written of that in the request then, and Kept says which values stay and why.
	Partial    bool
	Autoscaler *AutoscalerEdit
	Kept       []string
	// Small is set when nothing was written because too little is left next to these values.
	Small bool
	// OnlyRaised is set for a request with Raise, and when the open pull request has a fix.
	OnlyRaised bool
	// Higher is set when Git has some of the values of such a request already, or higher ones.
	Higher bool
	// ChangeID is the id for the record of the change if it is new, or "".
	ChangeID string
	// Message says why the outcome is OutcomeRefused.
	Message string
	// Automatic is true when nobody had to approve what an agent was asked for.
	Automatic bool
	// Proposed is the record from before an agent was asked, or nil.
	Proposed *autoscalingv1alpha1.ChangeRecord
}

// rendered is the outcome of rendering the request at one ref.
type rendered struct {
	changes     []provider.FileChange
	autoscalers []writer.AutoscalerNote
	skipped     []string
	notes       []string
}

// TargetName returns the target as pull requests name it.
func (r Request) TargetName() writer.TargetName {
	t := writer.TargetName{Kind: r.Target.Kind, Name: r.Target.Name, Namespace: r.Target.Namespace, Component: r.Workload.Component, Cluster: r.Cluster}
	if r.Definition != nil {
		t.Group = r.Definition.Group
	}
	return t
}

func (r Request) wording() provider.Wording { return provider.WordingFor(r.Provider) }

// Validate checks a request without contacting Git.
func (r Request) Validate() error {
	if err := checkRepository(r.Repository); err != nil {
		return err
	}
	if r.BaseBranch == "" || r.Branch == "" {
		return fmt.Errorf("base and head branches are required")
	}
	if r.BaseBranch == r.Branch {
		return fmt.Errorf("head branch %q must differ from base branch", r.Branch)
	}
	if r.Path == "" {
		return fmt.Errorf("writeBack.path is required")
	}
	switch r.Type {
	case autoscalingv1alpha1.WriteBackTypeRaw, autoscalingv1alpha1.WriteBackTypeKustomize, autoscalingv1alpha1.WriteBackTypeFluxKustomization:
	case autoscalingv1alpha1.WriteBackTypeHelm, autoscalingv1alpha1.WriteBackTypeFluxHelmRelease:
		return r.checkValuePaths()
	default:
		return fmt.Errorf("unsupported writeBack type %q", r.Type)
	}
	return nil
}

// helmValues reports whether the file has Helm values.
func (r Request) helmValues() bool {
	return r.Type == autoscalingv1alpha1.WriteBackTypeHelm || r.Type == autoscalingv1alpha1.WriteBackTypeFluxHelmRelease
}

// SharedValues reports whether the file has one resources section that doesn't
// say which container it is for.
func (r Request) SharedValues() bool { return r.helmValues() && len(r.ContainerPaths) == 0 }

func (r Request) checkValuePaths() error {
	switch {
	case r.HelmValuePath == "" && len(r.ContainerPaths) == 0:
		return fmt.Errorf("helmValuePath is required for %s write-back, or containers with a path for each container", r.Type)
	case r.HelmValuePath != "" && len(r.ContainerPaths) > 0:
		return errors.New("set either helmValuePath or containers, not both")
	}
	owner := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(r.ContainerPaths)) {
		path := r.ContainerPaths[name]
		if other, ok := owner[path]; ok {
			return fmt.Errorf("the containers %s and %s have the same path %s in spec.writeBack.containers", other, name, path)
		}
		owner[path] = name
	}
	return nil
}

// CheckContainers refuses a Helm write-back when it is not known where the file
// has the values of an updated container. With helmValuePath, it must be the
// only one of the workload: the path holds one container's values and does not
// say whose. The number of updates cannot decide this, because a
// container without usage samples has no update.
func (r Request) CheckContainers() error {
	if !r.helmValues() || len(r.Updates) == 0 {
		return nil
	}
	if !r.SharedValues() {
		var missing []string
		for _, u := range r.Updates {
			if _, ok := r.ContainerPaths[u.ContainerName]; !ok {
				missing = append(missing, u.ContainerName)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("%s: spec.writeBack.containers has no path for %s; add one, or list the container in spec.excludeContainers",
				r.Path, strings.Join(missing, ", "))
		}
		return nil
	}
	if len(r.Containers) == 0 {
		return fmt.Errorf("%s: %s write-back needs the names of the workload's containers", r.Path, r.Type)
	}
	names := slices.Clone(r.Containers)
	for _, u := range r.Updates {
		names = append(names, u.ContainerName)
	}
	slices.Sort(names)
	if names = slices.Compact(names); len(names) > 1 {
		return fmt.Errorf("%s: %s write-back writes one container's values but the pods run %s; "+
			"list the other containers in spec.excludeContainers, or set spec.writeBack.containers with a path for each",
			r.Path, r.Type, strings.Join(names, ", "))
	}
	return nil
}

// Apply writes the request to Git idempotently:
//   - if an open PR exists for the Tailoring's branch, the file is re-rendered
//     from that branch and a commit is added only if the content changed;
//   - otherwise, if the base branch already has the values, nothing is written;
//   - otherwise the branch is replaced by one commit on top of the base branch
//     and one PR is opened. If one already exists, it is reused.
//
// A commit is only added to the version of the branch the file was read from,
// so commits others push to an open PR or to the base branch are never undone.
func Apply(ctx context.Context, p provider.Provider, req Request) (*Result, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := req.CheckContainers(); err != nil {
		return nil, err
	}
	if req.Raise != nil {
		// What they hold can be lower than what Git has.
		req.VPABounds, req.Autoscaler, req.AlignedResources = nil, nil, nil
	}
	return retryMoved(func() (*Result, error) { return apply(ctx, p, req) })
}

func apply(ctx context.Context, p provider.Provider, req Request) (*Result, error) {
	open, err := findOpen(ctx, p, req)
	if err != nil {
		return nil, err
	}

	if open != nil {
		return updateOpen(ctx, p, req, open)
	}

	base, err := p.GetBranchSHA(ctx, req.Repository, req.BaseBranch)
	if err != nil {
		return nil, err
	}
	files, err := readFiles(ctx, p, req, base, req.BaseBranch)
	if err != nil {
		return nil, err
	}
	req, higher, err := req.onlyRaising(files[req.Path])
	if err != nil {
		return nil, err
	}
	if req.nothingToRaise() {
		return &Result{Outcome: OutcomeUnchanged, Higher: higher}, nil
	}
	var r *rendered
	if req.keeps(nil) {
		req, r, _, err = req.renderKeeping(files, files[req.Path], nil, false)
	} else {
		r, err = render(files, req, req.Updates)
	}
	if err != nil {
		return nil, err
	}
	if err := req.fitsAfter(files[req.Path], r); err != nil {
		return nil, err
	}
	result := req.partial(&Result{Outcome: OutcomeUnchanged, Autoscalers: r.autoscalers, Skipped: r.skipped, Raised: req.raised(), Higher: higher})
	if result.Small = req.small(r); result.Small || len(r.changes) == 0 {
		return result, nil
	}

	r.notes = append(r.notes, req.limitNotes...)
	if higher {
		r.notes = append(r.notes, "Git has some of these values already, or higher ones. This "+req.wording().Name+" doesn't change those.")
	}

	sha, err := commit(ctx, p, req, files, r.changes, provider.CommitRequest{StartSHA: base})
	if err != nil {
		return nil, err
	}
	result.CommitSHA = sha

	pr, err := p.CreatePullRequest(ctx, provider.CreatePRRequest{
		Repository: req.Repository,
		Title:      req.Title,
		Body:       req.describeGit(req.describe().Body, files[req.Path], files, r.changes) + keptSection(req) + conversionSection(req) + autoscalingSection(req, r) + notesSection(r),
		HeadBranch: req.Branch,
		BaseBranch: req.BaseBranch,
		Labels:     req.Labels,
	})
	if errors.Is(err, provider.ErrAlreadyExists) {
		existing, findErr := findOpen(ctx, p, req)
		if findErr != nil {
			return nil, findErr
		}
		if existing == nil {
			return nil, err
		}
		result.Outcome = OutcomeUpdated
		result.PR, err = updateWarning(ctx, p, req, existing)
		return result, err
	}
	if err != nil {
		return nil, err
	}
	result.Outcome, result.PR = OutcomeCreated, pr
	return result, nil
}

// partial adds to result which values of r stay as they are in Git.
func (r Request) partial(result *Result) *Result {
	if r.trimmed {
		result.Partial, result.Autoscaler, result.Kept = true, r.Autoscaler, r.kept
	}
	return result
}

// findOpen returns the open pull request of the Tailoring's branch, or nil. It
// refuses one of another workload, which there is after spec.target changed.
// The description names the workload too, which also holds when there is no
// record of it, for example because the Tailoring was deleted and created again.
func findOpen(ctx context.Context, p provider.Provider, req Request) (*provider.PullRequest, error) {
	open, err := p.FindOpenPullRequest(ctx, req.Repository, req.Branch, req.BaseBranch)
	if err != nil || open == nil {
		return nil, err
	}
	if c := req.Change; c != nil && c.PRNumber == open.Number {
		same, err := provider.SamePullRequest(ctx, p, c.PRUrl, open)
		if err != nil {
			return nil, err
		}
		if same && c.PRUrl != "" {
			// Its record would not be found under the address after a rename.
			open.URL = c.PRUrl
		}
		if c.Target != nil && *c.Target != req.Workload {
			return nil, fmt.Errorf("%s changes %s: %w", req.wording().Numbered(open.Number), c.Target, ErrOtherTarget)
		}
	}
	if got := writer.DescribedTarget(open.Body); !writer.SameTarget(got, req.TargetName()) {
		return nil, fmt.Errorf("%s changes %s: %w", req.wording().Numbered(open.Number), got, ErrOtherTarget)
	}
	return open, nil
}

// updatePullRequest changes the title and description of open.
func updatePullRequest(
	ctx context.Context, p provider.Provider, req Request, open *provider.PullRequest, title, body string,
) (*provider.PullRequest, error) {
	updated, err := p.UpdatePullRequest(ctx, req.Repository, open.Number, title, body)
	if err != nil {
		return nil, err
	}
	updated.URL = open.URL
	return updated, nil
}

func updateOpen(ctx context.Context, p provider.Provider, req Request, open *provider.PullRequest) (*Result, error) {
	files, err := readOpen(ctx, p, req, open)
	if err != nil {
		return nil, err
	}
	req, r, short, higher, err := renderOpen(ctx, p, files, req, open, false)
	if err != nil {
		return nil, err
	}
	if req.nothingToRaise() && len(r.changes) == 0 {
		return &Result{Outcome: OutcomeUnchanged, PR: open, Higher: higher, OnlyRaised: true}, nil
	}
	result := req.partial(&Result{Outcome: OutcomeUnchanged, PR: open, OnlyRaised: req.onlyRaise, Autoscalers: r.autoscalers, Skipped: r.skipped, Shortfall: short, Raised: req.raised(), Higher: higher})
	result.Autoscaler = req.Autoscaler
	if len(r.changes) == 0 {
		result.PR, err = updateWarning(ctx, p, req, open)
		return result, err
	}
	base, err := readBase(ctx, p, req)
	if err != nil {
		return nil, err
	}
	sha, err := commit(ctx, p, req, files, r.changes, provider.CommitRequest{ParentSHA: open.HeadSHA})
	if err != nil {
		return nil, err
	}
	req = req.describeWhole(short.Corrections)
	text := req.describeGit(req.Body, base, files, r.changes) + keptSection(req) + conversionSection(req) + autoscalingSection(req, r) + notesSection(r) + shortfallSection(short, req.wording()) +
		req.emptied(short, open.Body)
	// The trigger step wrote its section here; a new description must keep it.
	text = withForecastSection(text, forecastSection(open.Body))
	updated, err := updatePullRequest(ctx, p, req, open, req.Title, text)
	if err != nil {
		return nil, err
	}
	result.Outcome, result.PR, result.CommitSHA = OutcomeUpdated, updated, sha
	return result, nil
}

// renderOpen renders req for the files of open, with the corrections that it needs. The request
// that it returns has only what is written. correct is set for CorrectOpen.
func renderOpen(
	ctx context.Context, p provider.Provider, files map[string][]byte, req Request, open *provider.PullRequest, correct bool,
) (_ Request, r *rendered, short *Shortfall, higher bool, err error) {
	if req.carriesFix(open) {
		base, err := readBase(ctx, p, req)
		if err != nil {
			return req, nil, nil, false, err
		}
		return renderRaising(files, base, req, open)
	}
	req = req.withoutDeleted(files[req.AutoscalerPath()])
	if req.KeepHigher {
		base, err := readBase(ctx, p, req)
		if err != nil {
			return req, nil, nil, false, err
		}
		req, r, short, err = req.renderKeeping(files, base, open, correct)
		return req, r, short, false, err
	}
	if short, err = inspect(files[req.Path], req, open); err != nil {
		return req, nil, nil, false, err
	}
	r, err = render(files, req, slices.Concat(req.Updates, short.Corrections))
	return req, r, short, false, err
}

// updateWarning adds or removes the warning about unknown throttling in the
// description of an open pull request, and leaves the rest as it is.
func updateWarning(ctx context.Context, p provider.Provider, req Request, open *provider.PullRequest) (*provider.PullRequest, error) {
	body := writer.WithThrottlingWarning(open.Body, req.Undetected, req.Provider)
	if body == open.Body {
		return open, nil
	}
	return updatePullRequest(ctx, p, req, open, open.Title, body)
}

// renderResources writes updates into content and returns the file changes, omitting files whose content is unchanged.
func renderResources(content []byte, req Request, updates []writer.ResourceUpdate) (*rendered, error) {
	target := req.manifestTarget()
	r := &rendered{}
	var updated []byte
	var err error
	updates = slices.Clone(updates)
	for i := range updates {
		updates[i].Init = slices.Contains(req.InitContainers, updates[i].ContainerName)
	}
	raw := writer.RawOptions{
		SkipMissingContainers:  req.LiveFromPods,
		KeepUtilizationTargets: req.AlignedResources,
		VPABounds:              req.VPABounds,
		OnlyRaise:              req.Raise != nil || req.onlyRaise,
	}
	if req.Definition != nil && (req.Type == autoscalingv1alpha1.WriteBackTypeRaw || req.Type == autoscalingv1alpha1.WriteBackTypeKustomize) {
		res, err := writer.UpdateDefined(content, target, updates, writer.DefinedOptions{
			RawOptions: raw, Patch: req.Type == autoscalingv1alpha1.WriteBackTypeKustomize, Live: req.live(),
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", req.Path, err)
		}
		r.autoscalers, r.skipped, r.notes = res.Autoscalers, res.Skipped, res.Notes
		r.changes = changed(req.Path, content, res.Content)
		return r, nil
	}
	if req.helmValues() && req.Definition != nil && req.Definition.HasOperatorContainers() {
		if updates, r.notes, err = req.keepLive(content, updates); err != nil {
			return nil, fmt.Errorf("%s: %w", req.Path, err)
		}
	}
	switch req.Type {
	case autoscalingv1alpha1.WriteBackTypeRaw:
		res, err := writer.NewRawWriter().Update(content, target, updates, raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", req.Path, err)
		}
		updated, r.autoscalers, r.skipped = res.Content, res.Autoscalers, res.Skipped

	case autoscalingv1alpha1.WriteBackTypeHelm:
		if req.SharedValues() {
			updated, err = writer.NewHelmWriter().UpdateValues(content, updates, req.HelmValuePath)
		} else {
			updated, err = writer.NewHelmWriter().UpdateValuesMultiContainer(content, updates, req.ContainerPaths)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", req.Path, err)
		}

	case autoscalingv1alpha1.WriteBackTypeKustomize:
		updated, r.skipped, err = writer.NewKustomizeWriter().UpdateExistingPatchFor(content, target, updates, req.LiveFromPods)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", req.Path, err)
		}

	case autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, autoscalingv1alpha1.WriteBackTypeFluxKustomization:
		var res *writer.FluxResult
		if req.Type == autoscalingv1alpha1.WriteBackTypeFluxHelmRelease {
			res, err = writer.UpdateHelmRelease(content, req.fluxRelease(), updates)
		} else {
			res, err = writer.UpdateFluxKustomization(content, req.fluxKustomization(), target, updates)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", req.Path, err)
		}
		updated, r.skipped, r.notes = res.Content, res.Skipped, append(r.notes, res.Notes...)
	default:
		return nil, fmt.Errorf("unsupported writeBack type %q", req.Type)
	}
	r.changes = changed(req.Path, content, updated)
	return r, nil
}

func (r Request) manifestTarget() writer.ManifestTarget {
	return writer.ManifestTarget{
		Kind: r.Target.Kind, Name: r.Target.Name, Namespace: r.Target.Namespace,
		Definition: r.Definition, Component: r.Workload.Component,
	}
}

// live returns the values the containers run with.
func (r Request) live() map[string]writer.ResourceUpdate {
	out := make(map[string]writer.ResourceUpdate, len(r.Live))
	for name, l := range r.Live {
		out[name] = writer.ResourceUpdate{ContainerName: name, Requests: values(l.Requests), Limits: values(l.Limits)}
	}
	return out
}

// keepLive adds the live values to the updates of values files that set none,
// because a default of the operator only applies until the first value is set.
func (r Request) keepLive(content []byte, updates []writer.ResourceUpdate) (out []writer.ResourceUpdate, notes []string, err error) {
	have, err := r.inFile(content)
	if err != nil {
		return nil, nil, err
	}
	for _, u := range updates {
		file, err := have(u.ContainerName)
		if err != nil {
			return nil, nil, err
		}
		if file.Empty() {
			var note string
			u, note = writer.KeepLive(u, r.live()[u.ContainerName], "The file sets no resources for it, and a default of the operator would no longer apply")
			if note != "" {
				notes = append(notes, note)
			}
		}
		out = append(out, u)
	}
	return out, notes, nil
}

// inFile reads the requests and limits the file sets, for any type of
// write-back. The result returns those of a container, which are empty when the
// file has none.
func (r Request) inFile(content []byte) (func(container string) (writer.ResourceUpdate, error), error) {
	var (
		all map[string]writer.ResourceUpdate
		err error
	)
	switch r.Type {
	case autoscalingv1alpha1.WriteBackTypeHelm, autoscalingv1alpha1.WriteBackTypeFluxHelmRelease:
		return func(container string) (writer.ResourceUpdate, error) {
			path := r.HelmValuePath
			if !r.SharedValues() {
				var ok bool
				if path, ok = r.ContainerPaths[container]; !ok {
					return writer.ResourceUpdate{ContainerName: container}, nil
				}
			}
			if r.Type == autoscalingv1alpha1.WriteBackTypeHelm {
				return writer.ReadHelmValues(content, path)
			}
			return writer.ReadHelmRelease(content, r.fluxRelease(), container)
		}, nil
	case autoscalingv1alpha1.WriteBackTypeFluxKustomization:
		all, err = writer.ReadFluxKustomization(content, r.fluxKustomization(), r.manifestTarget())
	default:
		all, err = writer.ReadContainers(content, r.manifestTarget())
	}
	return func(container string) (writer.ResourceUpdate, error) { return all[container], nil }, err
}

func (r Request) fluxRelease() writer.FluxRelease {
	out := writer.FluxRelease{Values: writer.ValuePaths{Path: r.HelmValuePath, Containers: r.ContainerPaths}}
	if f := r.Flux; f != nil {
		out.Name, out.Namespace = f.Name, f.Namespace
		if cm := f.ValuesConfigMap; cm != nil {
			out.ConfigMap, out.ConfigMapKey = cm.Name, cm.Key
		}
	}
	return out
}

func (r Request) fluxKustomization() writer.FluxKustomization {
	out := writer.FluxKustomization{OnlyContainer: r.OnlyContainer, SkipMissingContainers: r.LiveFromPods, Live: r.live()}
	if f := r.Flux; f != nil {
		out.Name, out.Namespace = f.Name, f.Namespace
	}
	return out
}

// notesSection tells reviewers what was written besides the recommendation.
func notesSection(r *rendered) string {
	if len(r.notes) == 0 {
		return ""
	}
	return "\n\n### About this file\n\n- " + strings.Join(r.notes, "\n- ") + "\n"
}

func changed(p string, before, after []byte) []provider.FileChange {
	if string(before) == string(after) {
		return nil
	}
	return []provider.FileChange{{Path: p, Content: after}}
}

func checkRepository(repo string) error {
	parts := strings.Split(repo, "/")
	if len(parts) < 2 || slices.Contains(parts, "") {
		return fmt.Errorf("invalid repository %q (expected owner/repo)", repo)
	}
	return nil
}
