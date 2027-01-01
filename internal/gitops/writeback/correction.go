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
	"math"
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

// clearlyBelowPercent is from which difference a value in an open pull request is too
// low: when the workload needs that much more. Usage moves by a few percent all the
// time, and each correction is a commit, so smaller differences wait for the next update.
const clearlyBelowPercent = 10

// Shortfall is what an open pull request has too little of, because containers ran
// short of cpu or memory or use more since it was opened.
type Shortfall struct {
	// Corrections set the values to the live ones, or to Request.Needed.
	Corrections []writer.ResourceUpdate
	// Raised describes the values that are raised to Request.Needed, for example "the
	// memory request of container app from 128Mi to 234Mi".
	Raised []string
	// Found are needed values that the pull request already has, but its record doesn't:
	// the status wasn't saved after the commit.
	Found []writer.ResourceUpdate
	// CanClose is set when values were raised, and what the pull request still changes
	// is less than Request.MinChangePercent.
	CanClose bool
	// Edited describes the values below Request.Needed that stay, because somebody
	// else changed them.
	Edited []string
	// Corrected describes them, for example "the cpu request of container app
	// from 250m to 100m".
	Corrected []string
	// Kept describes the values that stay too low, because Sartor cannot tell
	// that it wrote them.
	Kept []string
	// Restored are the values that were raised to what the base branch has or what is live,
	// because the pull request has a fix, or with notLive because what the base branch has isn't
	// running yet.
	Restored []Restored
	notLive  bool
	// Empty is set when the pull request changes nothing any more after that.
	Empty bool
}

// OpenLowers reports whether the recorded values of an open pull request are
// below the live ones of a protected container, or clearly below req.Needed. Without
// a record it can't be told, so it reports true for a protected container.
func OpenLowers(req Request) bool {
	for name := range req.Needed {
		if req.Change != nil && (len(req.tooLow(name, nil, policy.ResourceCPU)) > 0 || len(req.tooLow(name, nil, policy.ResourceMemory)) > 0) {
			return true
		}
	}
	if req.Change == nil {
		return len(req.NoShrink) > 0
	}
	for name, keep := range req.NoShrink {
		for i := range req.Change.Written {
			w := &req.Change.Written[i]
			if w.Name != name && !req.SharedValues() {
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
// container back to the live ones, raises those that are clearly below req.Needed, and
// changes nothing else: req.Updates is not written. It only touches values Sartor wrote. body renders the
// description from everything the pull request changes. Without an open pull
// request, or when it lowers nothing, the result has no PR.
//
// When the commit was made but the description could not be updated, both the
// result and an error are returned.
func CorrectOpen(ctx context.Context, p provider.Provider, req Request, body func(Plan) string) (*Result, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	req.Updates, req.Autoscaler = nil, nil
	return retryMoved(func() (*Result, error) { return correctOpen(ctx, p, req, body) })
}

func correctOpen(ctx context.Context, p provider.Provider, req Request, body func(Plan) string) (*Result, error) {
	open, err := findOpen(ctx, p, req)
	if err != nil || open == nil {
		return &Result{Outcome: OutcomeUnchanged}, err
	}
	files, err := readOpen(ctx, p, req, open)
	if err != nil {
		return nil, err
	}
	var r *rendered
	var short *Shortfall
	if req.carriesFix(open) || req.KeepHigher {
		req, r, short, _, err = renderOpen(ctx, p, files, req, open, true)
	} else {
		short, err = inspect(files[req.Path], req, open)
	}
	if err != nil {
		return nil, err
	}
	result := &Result{Outcome: OutcomeUnchanged, Shortfall: short}
	if len(short.Corrections)+len(short.Restored) == 0 {
		if len(short.Kept)+len(short.Edited)+len(short.Found) > 0 {
			result.PR = open
		}
		return result, nil
	}

	if r == nil {
		req.VPABounds = boundsOf(req.VPABounds, short.Corrections)
		if r, err = render(files, req, short.Corrections); err != nil {
			return nil, err
		}
	}
	base, err := readBase(ctx, p, req)
	if err != nil {
		return nil, err
	}
	sha, err := commit(ctx, p, req, files, r.changes, provider.CommitRequest{ParentSHA: open.HeadSHA})
	if err != nil {
		return nil, err
	}
	result.Outcome, result.PR, result.CommitSHA, result.Autoscalers = OutcomeUpdated, open, sha, r.autoscalers
	result.Autoscaler = req.Autoscaler

	plan, noop, small := pullRequestPlan(req.Change, short.Corrections, req.MinChangePercent)
	short.CanClose = small && len(short.Raised) > 0 && req.converted() == nil && !req.hasFix()
	req.Updates, req.Current = plan.Updates, plan.Current
	text := req.describeGit(body(plan), base, files, r.changes) + conversionSection(req) + autoscalingSection(req, r) + notesSection(r) + shortfallSection(short, req.wording())
	if section := forecastSection(open.Body); section != "" {
		// While the trigger is in it, this pull request can do more than change
		// requests, so the texts below must not say it can be closed.
		text = withForecastSection(text, section)
	} else if noop && req.converted() == nil && !req.hasFix() {
		short.Empty = short.notLive && len(short.Restored) > 0
		text += "This " + req.wording().Name + " no longer changes any request or limit and can be closed.\n"
	} else if short.CanClose {
		text += fmt.Sprintf("What this %s still changes is less than %d%%, so it can be closed.\n", req.wording().Name, req.MinChangePercent)
	}
	updated, err := updatePullRequest(ctx, p, req, open, req.Title, text)
	if err != nil {
		return result, fmt.Errorf("%s was corrected, but its description was not updated: %w", req.wording().Numbered(open.Number), err)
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

// readOpen reads the files at the commit the pull request is at, so that the
// commit made from it fails when somebody pushes in between.
func readOpen(ctx context.Context, p provider.Provider, req Request, open *provider.PullRequest) (map[string][]byte, error) {
	ref := open.HeadSHA
	if ref == "" {
		ref = req.Branch
	}
	return readFiles(ctx, p, req, ref, req.Branch)
}

// inspect compares the file of the open pull request with the live values of
// the protected containers that req does not update anyway.
func inspect(content []byte, req Request, open *provider.PullRequest) (*Shortfall, error) {
	out := &Shortfall{}
	shared := req.SharedValues()
	if len(req.NoShrink)+len(req.Needed) == 0 || (shared && len(req.Updates) > 0) {
		return out, nil
	}
	inFile, err := req.inFile(content)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", req.Path, err)
	}

	names := slices.AppendSeq(slices.Collect(maps.Keys(req.NoShrink)), maps.Keys(req.Needed))
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if slices.ContainsFunc(req.Updates, func(u writer.ResourceUpdate) bool { return u.ContainerName == name }) {
			continue
		}
		file, err := inFile(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", req.Path, err)
		}
		update := writer.ResourceUpdate{ContainerName: name, Requests: &writer.ResourceValues{}, Limits: &writer.ResourceValues{}}
		found := writer.ResourceUpdate{ContainerName: name, Requests: &writer.ResourceValues{}, Limits: &writer.ResourceValues{}}
		corrected, unrecorded := false, false
		for res, why := range map[string]string{policy.ResourceCPU: req.NoShrink[name].CPU, policy.ResourceMemory: req.NoShrink[name].Memory} {
			for _, v := range req.tooLow(name, nil, res) {
				values := file.Requests
				if v.limit {
					values = file.Limits
				}
				if q := resourceOf(values, res); q != nil && q.Cmp(*v.now) == 0 {
					v.set(&found)
					unrecorded = true
				}
			}
			low := lowered(file, req.Live[name], res, why)
			need := req.tooLow(name, &file, res)
			if len(need) > 0 && !sameValues(need, low) {
				ours := !slices.ContainsFunc(need, func(v lowValue) bool { return !req.wrote(open, name, v) })
				because := ""
				if why != "" {
					because = ", because " + why
				}
				for _, v := range need {
					if !ours {
						out.Edited = append(out.Edited, fmt.Sprintf("%s to %s, but %s is recommended%s", v.what(name), v.git, v.now, because))
						continue
					}
					out.Raised = append(out.Raised, fmt.Sprintf("%s from %s to %s%s", v.what(name), v.git, v.now, because))
					v.set(&update)
					corrected = true
				}
				low = slices.DeleteFunc(low, func(v lowValue) bool {
					return slices.ContainsFunc(need, func(n lowValue) bool { return n.limit == v.limit })
				})
			}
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
		if unrecorded {
			out.Found = append(out.Found, found)
		}
	}
	slices.Sort(out.Corrected)
	slices.Sort(out.Kept)
	slices.Sort(out.Raised)
	slices.Sort(out.Edited)
	if shared {
		out.Corrections = highest(out.Corrections)
	}
	return out, nil
}

// tooLow returns the values of res that are below req.Needed when one of them clearly
// is. All of them are raised then, so that the request still fits the limit. file has
// the values of the open pull request, or nil for the recorded ones. Only values that
// Sartor wrote there count.
func (r Request) tooLow(container string, file *writer.ResourceUpdate, res string) (low []lowValue) {
	needed, ok := r.Needed[container]
	if !ok || r.Change == nil {
		return nil
	}
	i := slices.IndexFunc(r.Change.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool {
		return w.Name == container || r.SharedValues()
	})
	if i < 0 {
		return nil
	}
	written := writer.ResourceUpdate{Requests: values(r.Change.Written[i].Requests), Limits: values(r.Change.Written[i].Limits)}
	if file == nil {
		file = &written
	}
	clearly := false
	for _, v := range []struct {
		limit                bool
		written, git, needed *resource.Quantity
	}{
		{false, resourceOf(written.Requests, res), resourceOf(file.Requests, res), resourceOf(needed.Requests, res)},
		{true, resourceOf(written.Limits, res), resourceOf(file.Limits, res), resourceOf(needed.Limits, res)},
	} {
		if v.written == nil || v.git == nil || v.needed == nil || v.git.Cmp(*v.needed) >= 0 {
			continue
		}
		low = append(low, lowValue{res: res, limit: v.limit, git: v.git, now: v.needed})
		clearly = clearly || v.needed.AsApproximateFloat64()+1e-9 >= v.git.AsApproximateFloat64()*(1+clearlyBelowPercent/100.0)
	}
	if !clearly {
		return nil
	}
	return low
}

// lowValue is a value in Git below the live or the needed one.
type lowValue struct {
	res      string
	limit    bool
	git, now *resource.Quantity
}

// sameValues reports whether a and b lead to the same correction.
func sameValues(a, b []lowValue) bool {
	return slices.EqualFunc(a, b, func(a, b lowValue) bool { return a.limit == b.limit && a.now.Cmp(*b.now) == 0 })
}

func (v lowValue) what(container string) string {
	what := "request"
	if v.limit {
		what = "limit"
	}
	return fmt.Sprintf("the %s %s of container %s", v.res, what, container)
}

func (v lowValue) text(container string) string {
	return fmt.Sprintf("%s from %s to %s", v.what(container), v.now, v.git)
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
		if w.Name != container && !r.SharedValues() {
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
// applied to its record, and whether that is nothing, or small: less than minChange
// percent of each value.
func pullRequestPlan(
	change *autoscalingv1alpha1.ChangeRecord, corrections []writer.ResourceUpdate, minChange int32,
) (plan Plan, noop, small bool) {
	plan, noop, small = Plan{Current: map[string]*writer.ResourceValues{}, CurrentLimits: map[string]*writer.ResourceValues{}}, true, true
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
		noop = noop && within(u.Requests, values(before.Requests), 0) && within(u.Limits, values(before.Limits), 0)
		small = small && within(u.Requests, values(before.Requests), minChange) && within(u.Limits, values(before.Limits), minChange)
	}
	return plan, noop, small
}

// within reports whether every value set in update equals the one before, or is less
// than percent away from it.
func within(update, before *writer.ResourceValues, percent int32) bool {
	for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
		u, b := resourceOf(update, res), resourceOf(before, res)
		if u == nil || b != nil && u.Cmp(*b) == 0 {
			continue
		}
		if b == nil || b.IsZero() {
			return false
		}
		old := b.AsApproximateFloat64()
		if 100*math.Abs(u.AsApproximateFloat64()-old)/old+1e-9 >= float64(percent) {
			return false
		}
	}
	return true
}

func overlay(base, over *writer.ResourceValues) *writer.ResourceValues {
	out := *base
	if over == nil {
		return &out
	}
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
func shortfallSection(short *Shortfall, wording provider.Wording) string {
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
	list("Set back to the running values. This "+wording.Name+" no longer lowers:", short.Corrected)
	why := "Set back to what Git has or what is running, because a fix for an alert doesn't lower anything."
	if short.notLive {
		why = "Set back to what Git has, because that isn't running yet."
	}
	list(why+" This "+wording.Name+" no longer lowers:", short.NoLonger())
	list("Raised, because the workload needs more now than when this "+wording.Name+" was last updated:", short.Raised)
	list("Check before merging. Somebody else changed these values, so Sartor left them. This "+wording.Name+" sets:", short.Edited)
	list("Check before merging. This "+wording.Name+" still lowers these values of containers that ran short, and Sartor cannot tell that it wrote them:", short.Kept)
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
