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
	"slices"
	"strings"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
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
	Target        Target
	// Workload is the target as the Tailoring status records it.
	Workload autoscalingv1alpha1.TargetIdentity
	// Definition says where a resource other than a Deployment, StatefulSet or
	// DaemonSet has the values of its containers; nil for those.
	Definition *targetkind.Definition
	// InitContainers names the init containers and native sidecars among
	// Containers.
	InitContainers []string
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
	t := writer.TargetName{Kind: r.Target.Kind, Name: r.Target.Name, Namespace: r.Target.Namespace, Component: r.Workload.Component}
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
	case autoscalingv1alpha1.WriteBackTypeRaw, autoscalingv1alpha1.WriteBackTypeKustomize:
	case autoscalingv1alpha1.WriteBackTypeHelm:
		if r.HelmValuePath == "" {
			return fmt.Errorf("helmValuePath is required for helm write-back")
		}
	default:
		return fmt.Errorf("unsupported writeBack type %q", r.Type)
	}
	return nil
}

// CheckContainers refuses a Helm write-back unless the updated container is
// the only one of the workload: helmValuePath holds one container's values
// and does not say whose. The number of updates cannot decide this, because a
// container without usage samples has no update.
func (r Request) CheckContainers() error {
	if r.Type != autoscalingv1alpha1.WriteBackTypeHelm || len(r.Updates) == 0 {
		return nil
	}
	if len(r.Containers) == 0 {
		return fmt.Errorf("%s: helm write-back needs the names of the workload's containers", r.Path)
	}
	names := slices.Clone(r.Containers)
	for _, u := range r.Updates {
		names = append(names, u.ContainerName)
	}
	slices.Sort(names)
	if names = slices.Compact(names); len(names) > 1 {
		return fmt.Errorf("%s: helm write-back writes one container's values but the pods run %s; "+
			"list the other containers in spec.excludeContainers", r.Path, strings.Join(names, ", "))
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
	content, err := p.GetFileContent(ctx, req.Repository, req.Path, base)
	if errors.Is(err, provider.ErrNotFound) {
		return nil, fmt.Errorf("%s@%s: %w", req.Path, req.BaseBranch, provider.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	r, err := render(content, req, req.Updates)
	if err != nil {
		return nil, err
	}
	result := &Result{Outcome: OutcomeUnchanged, Autoscalers: r.autoscalers, Skipped: r.skipped}
	if len(r.changes) == 0 {
		return result, nil
	}

	sha, err := p.Commit(ctx, provider.CommitRequest{
		Repository: req.Repository,
		Branch:     req.Branch,
		Message:    req.CommitMessage,
		Changes:    r.changes,
		StartSHA:   base,
	})
	if err != nil {
		return nil, err
	}
	result.CommitSHA = sha

	pr, err := p.CreatePullRequest(ctx, provider.CreatePRRequest{
		Repository: req.Repository,
		Title:      req.Title,
		Body:       req.Body + autoscalingSection(req, r) + notesSection(r),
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
	want := writer.TargetText(req.TargetName())
	if got := writer.DescribedTarget(open.Body); got != "" && got != want {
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
	content, err := readOpen(ctx, p, req, open)
	if err != nil {
		return nil, err
	}
	short, err := inspect(content, req, open)
	if err != nil {
		return nil, err
	}
	r, err := render(content, req, slices.Concat(req.Updates, short.Corrections))
	if err != nil {
		return nil, err
	}
	result := &Result{Outcome: OutcomeUnchanged, PR: open, Autoscalers: r.autoscalers, Skipped: r.skipped, Shortfall: short}
	if len(r.changes) == 0 {
		result.PR, err = updateWarning(ctx, p, req, open)
		return result, err
	}
	sha, err := p.Commit(ctx, provider.CommitRequest{
		Repository: req.Repository,
		Branch:     req.Branch,
		Message:    req.CommitMessage,
		Changes:    r.changes,
		ParentSHA:  open.HeadSHA,
	})
	if err != nil {
		return nil, err
	}
	updated, err := updatePullRequest(ctx, p, req, open, req.Title, req.Body+autoscalingSection(req, r)+notesSection(r)+shortfallSection(short, req.wording()))
	if err != nil {
		return nil, err
	}
	result.Outcome, result.PR, result.CommitSHA = OutcomeUpdated, updated, sha
	return result, nil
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

// render writes updates into content and returns the file changes, omitting files whose content is unchanged.
func render(content []byte, req Request, updates []writer.ResourceUpdate) (*rendered, error) {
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
	}
	if req.Definition != nil && req.Type != autoscalingv1alpha1.WriteBackTypeHelm {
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
	switch req.Type {
	case autoscalingv1alpha1.WriteBackTypeRaw:
		res, err := writer.NewRawWriter().Update(content, target, updates, raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", req.Path, err)
		}
		updated, r.autoscalers, r.skipped = res.Content, res.Autoscalers, res.Skipped

	case autoscalingv1alpha1.WriteBackTypeHelm:
		if req.Definition != nil && req.Definition.HasOperatorContainers() && len(updates) == 1 {
			if updates, r.notes, err = req.keepLive(content, updates[0]); err != nil {
				return nil, fmt.Errorf("%s: %w", req.Path, err)
			}
		}
		updated, err = writer.NewHelmWriter().UpdateValues(content, updates, req.HelmValuePath)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", req.Path, err)
		}

	case autoscalingv1alpha1.WriteBackTypeKustomize:
		updated, r.skipped, err = writer.NewKustomizeWriter().UpdateExistingPatchFor(content, target, updates, req.LiveFromPods)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", req.Path, err)
		}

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

// keepLive adds the live values to the update of a values file that sets none,
// because a default of the operator only applies until the first value is set.
func (r Request) keepLive(content []byte, u writer.ResourceUpdate) ([]writer.ResourceUpdate, []string, error) {
	have, err := writer.ReadHelmValues(content, r.HelmValuePath)
	if err != nil || !have.Empty() {
		return []writer.ResourceUpdate{u}, nil, err
	}
	u, note := writer.KeepLive(u, r.live()[u.ContainerName], "The file sets no resources for it, and a default of the operator would no longer apply")
	if note == "" {
		return []writer.ResourceUpdate{u}, nil, nil
	}
	return []writer.ResourceUpdate{u}, []string{note}, nil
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
