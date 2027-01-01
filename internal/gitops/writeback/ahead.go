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

// A recommendation is for what is running. When the base branch has a higher value, somebody has
// just raised it and it isn't live yet, so with Request.KeepHigher it isn't lowered. That is decided
// for each value, and the others of the workload still change.

// keeps tells whether higher values of the base branch stay. A request with Raise and a pull request
// with a fix lower nothing anyway.
func (r Request) keeps(open *provider.PullRequest) bool {
	return r.KeepHigher && r.Raise == nil && (open == nil || !r.carriesFix(open))
}

// place is a value of a container.
type place struct {
	container, res string
	limit          bool
}

func (p place) String() string {
	return strings.TrimPrefix(lowValue{res: p.res, limit: p.limit}.what(p.container), "the ")
}

func (p place) in(u writer.ResourceUpdate) *resource.Quantity {
	if p.limit {
		return resourceOf(u.Limits, p.res)
	}
	return resourceOf(u.Requests, p.res)
}

// placesOf returns the places of the request and of the limit of res.
func placesOf(container, res string) (request, limit place) {
	return place{container: container, res: res}, place{container: container, res: res, limit: true}
}

// baseValues are those of the base branch.
type baseValues struct {
	r    Request
	read func(container string) (writer.ResourceUpdate, error)
	err  error
}

func (r Request) baseValues(base []byte) baseValues {
	b := baseValues{r: r, read: func(string) (writer.ResourceUpdate, error) { return writer.ResourceUpdate{}, nil }}
	if len(base) > 0 {
		b.read, b.err = r.inFile(base)
	}
	return b
}

// at returns the value at p, or why it can't be read.
func (b baseValues) at(p place) (*resource.Quantity, error) {
	if b.err != nil {
		return nil, b.err
	}
	file, err := b.read(p.container)
	if err != nil {
		return nil, err
	}
	field := "requests." + p.res
	if p.limit {
		field = "limits." + p.res
	}
	return p.in(file), file.Unreadable[field]
}

// runs returns what is running at p, and whether that is known. When an agent gives the pods other
// values, it is what the workload itself has: Git's value was running before that.
func (r Request) runs(p place) (*resource.Quantity, bool) {
	live, ok := r.Live[p.container]
	if own, replaced := r.Template[p.container]; replaced {
		live, ok = own, true
	}
	return p.in(writer.ResourceUpdate{Requests: values(live.Requests), Limits: values(live.Limits)}), ok
}

// running names the value that runs returns.
func (r Request) running(container string, live *resource.Quantity) string {
	if _, replaced := r.Template[container]; replaced {
		return fmt.Sprintf("the %s that the workload itself has", live)
	}
	return fmt.Sprintf("the %s that is running", live)
}

// ahead returns the value at p if it is higher than the running one, or nil.
func (b baseValues) ahead(p place) *resource.Quantity {
	has, err := b.at(p)
	live, known := b.r.runs(p)
	if err != nil || has == nil || !known || live != nil && !less(live, has) {
		return nil
	}
	return has
}

// stays returns why wanted isn't written at p, or "". It is silent when the base branch has that
// value already.
func (b baseValues) stays(p place, wanted *resource.Quantity) (why string, silent bool) {
	live, _ := b.r.runs(p)
	if _, err := b.at(p); err != nil {
		if live != nil && !less(wanted, live) {
			return "", false
		}
		return fmt.Sprintf("The %s stays as it is in Git and isn't lowered to %s, because its value in Git can't be read: %v", p, wanted, err), false
	}
	has := b.ahead(p)
	switch {
	case has == nil || less(has, wanted):
		return "", false
	case live == nil:
		why = "none is running"
	default:
		why = "Git is ahead of " + b.r.running(p.container, live)
	}
	return keptText(p, has, wanted, why), !less(wanted, has)
}

func keptText(p place, has, wanted *resource.Quantity, why string) string {
	return fmt.Sprintf("The %s stays at %s in Git and isn't lowered to %s, because %s", p, has, wanted, why)
}

// keeping returns r without the values that stay, and the places of these. now is the file that
// is changed. others are more places that stay, with the reason.
func (r Request) keeping(b baseValues, now []byte, others map[place]string) (Request, map[place]bool, error) {
	held := map[place]bool{}
	inNow, err := r.inFile(now)
	if err != nil {
		return r, held, fmt.Errorf("%s: %w", r.Path, err)
	}
	var updates []writer.ResourceUpdate
	r.kept = nil
	for _, u := range r.Updates {
		file, err := inNow(u.ContainerName)
		if err != nil {
			return r, held, fmt.Errorf("%s: %w", r.Path, err)
		}
		asked := u
		u.Requests, u.Limits = copied(u.Requests), copied(u.Limits)
		for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
			atRequest, atLimit := placesOf(u.ContainerName, res)
			request, limit := atRequest.in(u), atLimit.in(u)
			for p, wanted := range map[place]**resource.Quantity{atRequest: &request, atLimit: &limit} {
				if *wanted == nil {
					continue
				}
				why, silent := b.stays(p, *wanted)
				if other := others[p]; why == "" && other != "" {
					has, _ := b.at(p)
					why = keptText(p, has, *wanted, other)
				}
				if why == "" {
					continue
				}
				if !silent {
					r.kept = append(r.kept, why)
				}
				held[p], *wanted = true, nil
			}
			if limit != nil && held[atRequest] {
				var why string
				if limit, why = b.fitting(atRequest, atLimit, limit); limit == nil {
					held[atLimit] = true
				}
				if why != "" {
					r.kept = append(r.kept, why)
				}
			}
			if limit == nil && request != nil {
				stays := b.ahead(atLimit)
				if stays == nil {
					stays = atLimit.in(file)
				}
				if less(stays, request) {
					limit = request
				}
			}
			lowValue{res: res, now: request}.set(&u)
			lowValue{res: res, limit: true, now: limit}.set(&u)
			r.trimmed = r.trimmed || !same(request, atRequest.in(asked)) || !same(limit, atLimit.in(asked))
		}
		if !empty(u.Requests) || !empty(u.Limits) {
			updates = append(updates, withoutEmpty(u))
		}
	}
	if r.trimmed {
		slices.Sort(r.kept)
		r.kept = slices.Compact(r.kept)
		r = r.withoutFollowing(updates)
		r.Updates = updates
	}
	return r, held, nil
}

// fitting returns the limit to write when the request stays as the base branch has it, or nil and
// why the limit stays too.
func (b baseValues) fitting(atRequest, atLimit place, limit *resource.Quantity) (*resource.Quantity, string) {
	request, err := b.at(atRequest)
	if err != nil {
		if live, _ := b.r.runs(atLimit); live != nil && !less(limit, live) {
			return limit, ""
		}
		return nil, fmt.Sprintf("The %s stays as it is in Git and isn't lowered to %s, because the request in Git can't be read", atLimit, limit)
	}
	if !less(limit, request) {
		return limit, ""
	}
	switch has, err := b.at(atLimit); {
	case err != nil || has == nil:
		return nil, ""
	case less(has, request):
		return request, ""
	default:
		return nil, keptText(atLimit, has, limit, fmt.Sprintf("the request stays at %s", request))
	}
}

func same(a, b *resource.Quantity) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Cmp(*b) == 0
}

func empty(v *writer.ResourceValues) bool { return v == nil || v.CPU == nil && v.Memory == nil }

func withoutEmpty(u writer.ResourceUpdate) writer.ResourceUpdate {
	if empty(u.Requests) {
		u.Requests = nil
	}
	if empty(u.Limits) {
		u.Limits = nil
	}
	return u
}

// withoutFollowing returns r without what only follows from the requests that aren't among updates.
func (r Request) withoutFollowing(updates []writer.ResourceUpdate) Request {
	sets := func(all []writer.ResourceUpdate, container, res string) bool {
		return slices.ContainsFunc(all, func(u writer.ResourceUpdate) bool {
			return (container == "" || u.ContainerName == container) && resourceOf(u.Requests, res) != nil
		})
	}
	gone := func(container, res string) bool {
		return sets(r.Updates, container, res) && !sets(updates, container, res)
	}

	bounds := map[string]map[string]writer.VPABounds{}
	for vpa, containers := range r.VPABounds {
		bounds[vpa] = map[string]writer.VPABounds{}
		for name, b := range containers {
			least, most := copied(b.MinAllowed), copied(b.MaxAllowed)
			for _, v := range []*writer.ResourceValues{least, most} {
				if gone(name, policy.ResourceCPU) {
					v.CPU = nil
				}
				if gone(name, policy.ResourceMemory) {
					v.Memory = nil
				}
			}
			if !empty(least) || !empty(most) {
				bounds[vpa][name] = writer.VPABounds{MinAllowed: least, MaxAllowed: most}
			}
		}
		if len(bounds[vpa]) == 0 {
			delete(bounds, vpa)
		}
	}
	r.VPABounds = bounds
	r.AlignedResources = slices.DeleteFunc(slices.Clone(r.AlignedResources), func(res string) bool { return gone("", res) })

	if r.Autoscaler == nil || r.Autoscaler.Converted == nil {
		return r
	}
	// What the open pull request converts already is up to targetsBack.
	inOpen := func(res, container string) bool {
		c := r.Change
		return c != nil && c.State == provider.StateOpen && c.Autoscaling != nil &&
			slices.ContainsFunc(c.Autoscaling.Targets, func(t autoscalingv1alpha1.ConversionTarget) bool {
				return t.Resource == res && t.Container == container
			})
	}
	edit := *r.Autoscaler
	edit.Edits = slices.DeleteFunc(slices.Clone(edit.Edits), func(e TargetEdit) bool {
		return gone("", e.To.Resource) && !inOpen(e.To.Resource, e.To.Container)
	})
	edit.Converted = edit.Converted.DeepCopy()
	edit.Converted.Targets = slices.DeleteFunc(edit.Converted.Targets, func(t autoscalingv1alpha1.ConversionTarget) bool {
		return gone("", t.Resource) && !inOpen(t.Resource, t.Container)
	})
	if len(edit.Converted.Targets) == 0 {
		edit.Converted = nil
	}
	if r.Autoscaler = &edit; len(edit.Edits) == 0 && edit.Converted == nil {
		r.Autoscaler = nil
	}
	return r
}

// targetsBack returns r with an edit that takes those scaling targets out of the open pull request
// whose requests stay as they are in Git. A fixed target next to such a request adds far more pods.
// files have the pull request, and r.Change what Sartor still writes there.
func (r Request) targetsBack(b baseValues, files map[string][]byte) (Request, error) {
	c := r.Change
	if c == nil || c.State != provider.StateOpen || c.Autoscaling == nil || c.Autoscaling.Path != r.AutoscalerPath() {
		return r, nil
	}
	stays := func(t *autoscalingv1alpha1.ConversionTarget) bool {
		of := func(name string) bool { return t.Container == "" || t.Container == name }
		return slices.ContainsFunc(r.Containers, func(name string) bool {
			request, _ := placesOf(name, t.Resource)
			return of(name) && b.ahead(request) != nil
		}) && !slices.ContainsFunc(r.Updates, func(u writer.ResourceUpdate) bool {
			return of(u.ContainerName) && resourceOf(u.Requests, t.Resource) != nil
		}) && !slices.ContainsFunc(c.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool {
			return of(w.Name) && resourceOf(values(w.Requests), t.Resource) != nil
		})
	}
	for i := range c.Autoscaling.Targets {
		t := &c.Autoscaling.Targets[i]
		if t.After == nil || !stays(t) {
			continue
		}
		edit := AutoscalerEdit{Kind: t.Kind, Name: t.Name, Converted: c.Autoscaling}
		if r.Autoscaler != nil {
			edit = *r.Autoscaler
		}
		back := TargetEdit{From: []writer.ScalingTarget{TargetOf(t, t.After)}, To: TargetOf(t, &t.Before)}
		edit.Edits = append(slices.DeleteFunc(slices.Clone(edit.Edits), func(e TargetEdit) bool {
			return e.To.Resource == t.Resource && e.To.Container == t.Container
		}), back)
		if edit.Converted = edit.Converted.DeepCopy(); edit.Converted != nil {
			edit.Converted.Targets = slices.DeleteFunc(edit.Converted.Targets, func(o autoscalingv1alpha1.ConversionTarget) bool {
				return o.Resource == t.Resource && o.Container == t.Container
			})
			if len(edit.Converted.Targets) == 0 {
				edit.Converted = nil
			}
		}
		next := r
		next.Autoscaler = &edit
		switch _, _, err := editTargets(files[r.AutoscalerPath()], next); {
		case errors.Is(err, ErrTargetEdited): // Somebody decided about it in the pull request.
		case err != nil:
			return r, fmt.Errorf("%s: %w", r.AutoscalerPath(), err)
		default:
			r = next
		}
	}
	return r, nil
}

// toSetBack returns the values that Sartor has written to the open pull request in place of higher
// ones of the base branch, and those that are neither these nor recommended any more. held are the
// places that stay, and inOpen reads the file of the pull request.
func (r Request) toSetBack(b baseValues, held map[place]bool, inOpen func(container string) (writer.ResourceUpdate, error), wrote func(container string, v lowValue) bool) (all []Restored, err error) {
	if r.Change == nil {
		return nil, nil
	}
	written := func(p place) *resource.Quantity {
		for _, u := range r.Updates {
			if q := p.in(u); u.ContainerName == p.container && q != nil {
				return q
			}
		}
		return nil
	}
	for i := range r.Change.Written {
		name := r.Change.Written[i].Name
		file, err := inOpen(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Path, err)
		}
		for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
			atRequest, atLimit := placesOf(name, res)
			back := func(p place) *Restored {
				base, has := b.ahead(p), p.in(file)
				v := lowValue{res: res, limit: p.limit, git: has, now: base}
				if base == nil || has == nil || has.Cmp(*base) == 0 || written(p) != nil || !less(has, base) && !held[p] || !wrote(name, v) {
					return nil
				}
				return &Restored{Container: name, low: v, base: base}
			}
			request, limit := back(atRequest), back(atLimit)
			if limit != nil && request == nil && written(atRequest) == nil && less(limit.base, atRequest.in(file)) {
				limit = nil // The request in the pull request needs it.
			}
			if request != nil && limit == nil && written(atLimit) == nil && less(atLimit.in(file), request.base) {
				base, _ := b.at(atLimit)
				limit = &Restored{Container: name, base: base, low: lowValue{res: res, limit: true, git: atLimit.in(file), now: larger(request.base, base)}}
			}
			for _, v := range []*Restored{request, limit} {
				if v != nil {
					all = append(all, *v)
				}
			}
		}
	}
	return all, nil
}

// small tells whether what is left next to values that stay, as out has it, isn't worth a pull request.
func (r Request) small(out *rendered) bool {
	if !r.trimmed || r.MinChangePercent == 0 || r.Autoscaler != nil || len(out.changes) == 0 {
		return false
	}
	return !slices.ContainsFunc(r.Updates, func(u writer.ResourceUpdate) bool {
		live := r.Live[u.ContainerName]
		return !within(u.Requests, values(live.Requests), r.MinChangePercent) || !within(u.Limits, values(live.Limits), r.MinChangePercent)
	})
}

// renderKeeping renders r for files, those of open or, without one, of the base branch. base is the
// file in the base branch. The request that it returns has what is written.
func (r Request) renderKeeping(files map[string][]byte, base []byte, open *provider.PullRequest, correct bool) (Request, *rendered, *Shortfall, error) {
	b := r.baseValues(base)
	if open == nil && b.err != nil {
		return r, nil, nil, fmt.Errorf("%s: %w", r.Path, b.err)
	}
	others := map[place]string{}
	for { // Each time, more places stay.
		req, out, short, before, err := r.renderKept(b, files, base, open, correct, others)
		if err != nil {
			return r, nil, nil, err
		}
		now := maps.Clone(files)
		for _, c := range out.changes {
			now[c.Path] = c.Content
		}
		more, err := req.sharing(b, before, now[r.Path])
		if err != nil {
			return r, nil, nil, err
		}
		known := len(others)
		if maps.Copy(others, more); len(others) == known {
			if req.trimmed || len(short.Restored) > 0 {
				err = req.fits(files[r.Path], now[r.Path])
			}
			return req, out, short, err
		}
	}
}

func (r Request) renderKept(
	b baseValues, files map[string][]byte, base []byte, open *provider.PullRequest, correct bool, others map[place]string,
) (_ Request, out *rendered, short *Shortfall, before []byte, err error) {
	now, short := maps.Clone(files), &Shortfall{}
	req, held, err := r.keeping(b, files[r.Path], others)
	if err != nil {
		return r, nil, nil, nil, err
	}
	var notes []string
	if open != nil {
		inOpen, err := req.inFile(files[r.Path])
		if err != nil {
			return r, nil, nil, nil, fmt.Errorf("%s: %w", r.Path, err)
		}
		restored, err := req.toSetBack(b, held, inOpen, func(container string, v lowValue) bool { return req.wrote(open, container, v) })
		if err != nil {
			return r, nil, nil, nil, err
		}
		if len(restored) > 0 {
			bare := req
			bare.VPABounds = nil
			if now[r.Path], notes, err = bare.restore(files[r.Path], base, restored); err != nil {
				return r, nil, nil, nil, err
			}
			req.Change = req.Change.DeepCopy()
			Restore(req.Change, restored)
		}
		if short, err = inspect(now[r.Path], req, open); err != nil {
			return r, nil, nil, nil, err
		}
		short.Restored, short.notLive = restored, true
		if req, err = req.targetsBack(b, now); err != nil {
			return r, nil, nil, nil, err
		}
	}
	if correct {
		req.VPABounds = boundsOf(req.VPABounds, short.Corrections)
	}
	before, out = now[r.Path], &rendered{}
	if updates := slices.Concat(req.Updates, short.Corrections); len(updates) > 0 || req.Autoscaler != nil || !req.trimmed && !correct {
		if out, err = render(now, req, updates); err != nil {
			return r, nil, nil, nil, err
		}
	}
	for _, c := range out.changes {
		now[c.Path] = c.Content
	}
	out.notes, out.changes = slices.Concat(notes, out.notes), nil
	for _, path := range slices.Sorted(maps.Keys(files)) {
		out.changes = append(out.changes, changed(path, files[path], now[path])...)
	}
	return req, out, short, before, nil
}

// sharing returns the updates that also lower a value of another container that stays, for example
// because both use the same YAML anchor.
func (r Request) sharing(b baseValues, before, after []byte) (map[place]string, error) {
	was, err := r.inFile(before)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.Path, err)
	}
	is, err := r.inFile(after)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.Path, err)
	}
	out := map[place]string{}
	if r.SharedValues() {
		return out, nil
	}
	for _, name := range r.Containers {
		old, errOld := was(name)
		file, err := is(name)
		if errOld != nil || err != nil {
			continue
		}
		for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
			request, limit := placesOf(name, res)
			for _, p := range []place{request, limit} {
				has, now := b.ahead(p), p.in(file)
				if has == nil || !less(now, has) || !less(now, p.in(old)) {
					continue
				}
				live, _ := r.runs(p)
				why := fmt.Sprintf("container %s has the same value in Git, and none is running there", name)
				if live != nil {
					why = fmt.Sprintf("container %s has the same value in Git, which is ahead of %s there", name, r.running(name, live))
				}
				for _, u := range r.Updates {
					at := place{container: u.ContainerName, res: res, limit: p.limit}
					if q := at.in(u); u.ContainerName != name && q != nil && q.Cmp(*now) == 0 {
						out[at] = why
					}
				}
			}
		}
	}
	return out, nil
}

// keptSection tells reviewers which values stay, and why.
func keptSection(r Request) string {
	if len(r.kept) == 0 {
		return ""
	}
	return "\n\n### Values that stay in Git\n\n- " + strings.Join(r.kept, ".\n- ") + ".\n\n" +
		"Sartor can lower them once they are running. If they never will be, set `keepHigherGitValues` to `false`.\n"
}

// emptied says when nothing is left of a pull request, after values were set back.
func (r Request) emptied(short *Shortfall, body string) string {
	if len(short.Restored) == 0 || !short.notLive || r.converted() != nil || forecastSection(body) != "" {
		return ""
	}
	change := r.Change.DeepCopy()
	for _, u := range r.Updates {
		if !slices.ContainsFunc(change.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool { return w.Name == u.ContainerName }) {
			change.Written = append(change.Written, autoscalingv1alpha1.ContainerResourcesRecord{Name: u.ContainerName})
		}
	}
	if _, noop, _ := pullRequestPlan(change, slices.Concat(r.Updates, short.Corrections), 0); !noop {
		return ""
	}
	short.Empty = true
	return "This " + r.wording().Name + " no longer changes any request or limit and can be closed.\n"
}

// Kept compares req with the base branch and writes nothing. It returns what Apply would leave alone
// there, and whether the open pull request has a lower value for any of it that CorrectOpen sets back.
func Kept(ctx context.Context, p provider.Provider, req Request) (kept []string, lowers bool, err error) {
	if !req.KeepHigher || req.Raise != nil || req.HasFix() {
		return nil, false, nil
	}
	if err := errors.Join(req.Validate(), req.CheckContainers()); err != nil {
		return nil, false, err
	}
	base, err := readBase(ctx, p, req)
	if err != nil || len(base) == 0 {
		return nil, false, err
	}
	b := req.baseValues(base)
	if b.err != nil {
		return nil, false, fmt.Errorf("%s@%s: %w", req.Path, req.BaseBranch, b.err)
	}
	keeping, _, err := req.keeping(b, base, nil)
	if err != nil || req.Change == nil || req.Change.State != provider.StateOpen {
		return keeping.kept, false, err
	}
	req.Updates = nil
	back, err := req.toSetBack(b, nil, req.recorded, func(string, lowValue) bool { return true })
	return keeping.kept, len(back) > 0, err
}

// recorded returns what the record of the open pull request has for a container.
func (r Request) recorded(container string) (writer.ResourceUpdate, error) {
	for _, w := range r.Change.Written {
		if w.Name == container {
			return writer.ResourceUpdate{Requests: values(w.Requests), Limits: values(w.Limits)}, nil
		}
	}
	return writer.ResourceUpdate{}, nil
}
