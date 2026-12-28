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

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

// maxCommitAttempts is how often a commit is tried while others push to the
// branch at the same time.
const maxCommitAttempts = 3

// Shortfall is what an open pull request takes from containers that ran short
// of cpu or memory after it was opened.
type Shortfall struct {
	// Corrections set the values back to the live ones.
	Corrections []writer.ResourceUpdate
	// Corrected describes them, for example "the cpu request of container app
	// from 250m to 100m".
	Corrected []string
	// Kept describes the values that stay too low, because Sartor cannot tell
	// that it wrote them.
	Kept []string
}

// OpenLowers reports whether the recorded values of an open pull request are
// below the live ones of a protected container. Without a record it can't be
// told, so it reports true.
func OpenLowers(req Request) bool {
	if req.Change == nil {
		return len(req.NoShrink) > 0
	}
	for name, keep := range req.NoShrink {
		for i := range req.Change.Written {
			w := &req.Change.Written[i]
			if w.Name != name && req.Type != autoscalingv1alpha1.WriteBackTypeHelm {
				continue
			}
			written := writer.ResourceUpdate{Requests: values(w.Requests), Limits: values(w.Limits)}
			if len(lowered(written, req.Live[name], policy.ResourceCPU, keep.CPU))+
				len(lowered(written, req.Live[name], policy.ResourceMemory, keep.Memory)) > 0 {
				return true
			}
		}
	}
	return false
}

// CorrectOpen sets the values an open pull request lowers for a protected
// container back to the live ones, and changes nothing else: req.Updates is
// not written. It only touches values Sartor wrote. body renders the
// description from everything the pull request changes. Without an open pull
// request, or when it lowers nothing, the result has no PR.
//
// When the commit was made but the description could not be updated, both the
// result and an error are returned.
func CorrectOpen(ctx context.Context, p provider.Provider, req Request, body func(Plan) string) (*Result, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	req.Updates = nil
	return retryMoved(func() (*Result, error) { return correctOpen(ctx, p, req, body) })
}

func correctOpen(ctx context.Context, p provider.Provider, req Request, body func(Plan) string) (*Result, error) {
	open, err := p.FindOpenPullRequest(ctx, req.Repository, req.Branch, req.BaseBranch)
	if err != nil || open == nil {
		return &Result{Outcome: OutcomeUnchanged}, err
	}
	content, err := readOpen(ctx, p, req, open)
	if err != nil {
		return nil, err
	}
	short, err := inspect(content, req, open)
	if err != nil {
		return nil, err
	}
	result := &Result{Outcome: OutcomeUnchanged, Shortfall: short}
	if len(short.Corrections) == 0 {
		if len(short.Kept) > 0 {
			result.PR = open
		}
		return result, nil
	}

	req.VPABounds = boundsOf(req.VPABounds, short.Corrections)
	r, err := render(content, req, short.Corrections)
	if err != nil {
		return nil, err
	}
	sha, err := p.Commit(ctx, provider.CommitRequest{
		Repository: req.Repository, Branch: req.Branch, Message: req.CommitMessage, Changes: r.changes, ParentSHA: open.HeadSHA,
	})
	if err != nil {
		return nil, err
	}
	result.Outcome, result.PR, result.CommitSHA, result.Autoscalers = OutcomeUpdated, open, sha, r.autoscalers

	plan, noop := pullRequestPlan(req.Change, short.Corrections)
	req.Updates, req.Current = plan.Updates, plan.Current
	text := body(plan) + autoscalingSection(req, r) + shortfallSection(short)
	if noop {
		text += "This pull request no longer changes any request or limit and can be closed.\n"
	}
	updated, err := p.UpdatePullRequest(ctx, req.Repository, open.Number, req.Title, text)
	if err != nil {
		return result, fmt.Errorf("pull request #%d was corrected, but its description was not updated: %w", open.Number, err)
	}
	result.PR = updated
	return result, nil
}

// retryMoved runs f again when somebody pushed to the branch meanwhile.
func retryMoved(f func() (*Result, error)) (*Result, error) {
	for attempt := 1; ; attempt++ {
		result, err := f()
		if attempt == maxCommitAttempts || !errors.Is(err, provider.ErrBranchMoved) {
			return result, err
		}
	}
}

// readOpen reads the file at the commit the pull request is at, so that the
// commit made from it fails when somebody pushes in between.
func readOpen(ctx context.Context, p provider.Provider, req Request, open *provider.PullRequest) ([]byte, error) {
	ref := open.HeadSHA
	if ref == "" {
		ref = req.Branch
	}
	return p.GetFileContent(ctx, req.Repository, req.Path, ref)
}

// inspect compares the file of the open pull request with the live values of
// the protected containers that req does not update anyway.
func inspect(content []byte, req Request, open *provider.PullRequest) (*Shortfall, error) {
	out := &Shortfall{}
	helm := req.Type == autoscalingv1alpha1.WriteBackTypeHelm
	if len(req.NoShrink) == 0 || (helm && len(req.Updates) > 0) {
		return out, nil
	}
	var (
		inFile map[string]writer.ResourceUpdate
		shared writer.ResourceUpdate
		err    error
	)
	if helm {
		shared, err = writer.ReadHelmValues(content, req.HelmValuePath)
	} else {
		inFile, err = writer.ReadContainers(content, writer.ManifestTarget{Kind: req.Target.Kind, Name: req.Target.Name})
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", req.Path, err)
	}

	for _, name := range slices.Sorted(maps.Keys(req.NoShrink)) {
		if slices.ContainsFunc(req.Updates, func(u writer.ResourceUpdate) bool { return u.ContainerName == name }) {
			continue
		}
		file := shared
		if !helm {
			file = inFile[name]
		}
		update := writer.ResourceUpdate{ContainerName: name, Requests: &writer.ResourceValues{}, Limits: &writer.ResourceValues{}}
		corrected := false
		for res, why := range map[string]string{policy.ResourceCPU: req.NoShrink[name].CPU, policy.ResourceMemory: req.NoShrink[name].Memory} {
			low := lowered(file, req.Live[name], res, why)
			ours := !slices.ContainsFunc(low, func(v lowValue) bool { return !req.wrote(open, name, v) })
			for _, v := range low {
				if !ours {
					out.Kept = append(out.Kept, v.text(name))
					continue
				}
				out.Corrected = append(out.Corrected, v.text(name)+", because "+why)
				v.set(&update)
				corrected = true
			}
		}
		if corrected {
			out.Corrections = append(out.Corrections, update)
		}
	}
	slices.Sort(out.Corrected)
	slices.Sort(out.Kept)
	if helm {
		out.Corrections = highest(out.Corrections)
	}
	return out, nil
}

// lowValue is a value in Git below the live one.
type lowValue struct {
	res      string
	limit    bool
	git, now *resource.Quantity
}

func (v lowValue) text(container string) string {
	what := "request"
	if v.limit {
		what = "limit"
	}
	return fmt.Sprintf("the %s %s of container %s from %s to %s", v.res, what, container, v.now.String(), v.git.String())
}

func (v lowValue) set(u *writer.ResourceUpdate) {
	values := u.Requests
	if v.limit {
		values = u.Limits
	}
	if v.res == policy.ResourceCPU {
		values.CPU = v.now
	} else {
		values.Memory = v.now
	}
}

// lowered returns the request and limit of res that are below the live ones.
// A limit of a container that runs without one must not be below its request.
func lowered(git writer.ResourceUpdate, live autoscalingv1alpha1.ResourceRequirements, res, why string) []lowValue {
	if why == "" {
		return nil
	}
	request, limit := resourceOf(values(live.Requests), res), resourceOf(values(live.Limits), res)
	if limit == nil {
		limit = request
	}
	var out []lowValue
	for _, v := range []lowValue{
		{res: res, git: resourceOf(git.Requests, res), now: request},
		{res: res, limit: true, git: resourceOf(git.Limits, res), now: limit},
	} {
		if v.git != nil && v.now != nil && v.git.Cmp(*v.now) < 0 {
			out = append(out, v)
		}
	}
	return out
}

// wrote reports whether Sartor wrote v to the open pull request.
func (r Request) wrote(open *provider.PullRequest, container string, v lowValue) bool {
	c := r.Change
	if c == nil || c.PRNumber != open.Number || (c.PRUrl != "" && open.URL != "" && !strings.EqualFold(c.PRUrl, open.URL)) {
		return false
	}
	return slices.ContainsFunc(c.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool {
		if w.Name != container && r.Type != autoscalingv1alpha1.WriteBackTypeHelm {
			return false
		}
		written := w.Requests
		if v.limit {
			written = w.Limits
		}
		q := resourceOf(values(written), v.res)
		return q != nil && q.Cmp(*v.git) == 0
	})
}

// highest combines the corrections of containers that share one resources
// block, as in a Helm values file.
func highest(updates []writer.ResourceUpdate) []writer.ResourceUpdate {
	if len(updates) < 2 {
		return updates
	}
	out := updates[0]
	for _, u := range updates[1:] {
		out.Requests = &writer.ResourceValues{CPU: larger(out.Requests.CPU, u.Requests.CPU), Memory: larger(out.Requests.Memory, u.Requests.Memory)}
		out.Limits = &writer.ResourceValues{CPU: larger(out.Limits.CPU, u.Limits.CPU), Memory: larger(out.Limits.Memory, u.Limits.Memory)}
	}
	return []writer.ResourceUpdate{out}
}

func larger(a, b *resource.Quantity) *resource.Quantity {
	if a == nil || (b != nil && b.Cmp(*a) > 0) {
		return b
	}
	return a
}

// pullRequestPlan returns what a pull request changes once corrections are
// applied to its record, and whether that is nothing.
func pullRequestPlan(change *autoscalingv1alpha1.ChangeRecord, corrections []writer.ResourceUpdate) (Plan, bool) {
	plan, noop := Plan{Current: map[string]*writer.ResourceValues{}, CurrentLimits: map[string]*writer.ResourceValues{}}, true
	for i := range change.Written {
		w := &change.Written[i]
		u := writer.ResourceUpdate{ContainerName: w.Name, Requests: values(w.Requests), Limits: values(w.Limits)}
		for _, c := range corrections {
			if c.ContainerName == w.Name {
				u.Requests, u.Limits = overlay(u.Requests, c.Requests), overlay(u.Limits, c.Limits)
			}
		}
		plan.Updates = append(plan.Updates, u)
		before := &autoscalingv1alpha1.ContainerResourcesRecord{}
		for j := range change.Before {
			if change.Before[j].Name == w.Name {
				before = &change.Before[j]
				plan.Current[w.Name], plan.CurrentLimits[w.Name] = values(before.Requests), values(before.Limits)
			}
		}
		noop = noop && within(u.Requests, values(before.Requests)) && within(u.Limits, values(before.Limits))
	}
	return plan, noop
}

// within reports whether every value set in update equals the one before.
func within(update, before *writer.ResourceValues) bool {
	for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
		u, b := resourceOf(update, res), resourceOf(before, res)
		if u != nil && (b == nil || u.Cmp(*b) != 0) {
			return false
		}
	}
	return true
}

func overlay(base, over *writer.ResourceValues) *writer.ResourceValues {
	out := *base
	if over.CPU != nil {
		out.CPU = over.CPU
	}
	if over.Memory != nil {
		out.Memory = over.Memory
	}
	return &out
}

// boundsOf keeps the VPA bounds of the updated containers.
func boundsOf(bounds map[string]map[string]writer.VPABounds, updates []writer.ResourceUpdate) map[string]map[string]writer.VPABounds {
	out := map[string]map[string]writer.VPABounds{}
	for vpa, containers := range bounds {
		for _, u := range updates {
			if b, ok := containers[u.ContainerName]; ok {
				if out[vpa] == nil {
					out[vpa] = map[string]writer.VPABounds{}
				}
				out[vpa][u.ContainerName] = b
			}
		}
	}
	return out
}

// shortfallSection tells reviewers which values were set back, and which ones
// they have to look at.
func shortfallSection(short *Shortfall) string {
	var b strings.Builder
	list := func(title string, lines []string) {
		if len(lines) == 0 {
			return
		}
		b.WriteString("\n**" + title + "**\n\n")
		for _, l := range lines {
			b.WriteString("- " + l + "\n")
		}
	}
	list("Set back to the running values. This pull request no longer lowers:", short.Corrected)
	list("Check before merging. This pull request still lowers these values of containers that ran short, and Sartor cannot tell that it wrote them:", short.Kept)
	return b.String()
}

func values(v *autoscalingv1alpha1.ResourceValues) *writer.ResourceValues {
	return &writer.ResourceValues{CPU: reqCPU(v), Memory: reqMemory(v)}
}

func resourceOf(v *writer.ResourceValues, res string) *resource.Quantity {
	switch {
	case v == nil:
		return nil
	case res == policy.ResourceCPU:
		return v.CPU
	}
	return v.Memory
}
