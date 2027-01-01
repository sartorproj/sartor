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
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

// The tables of a description compare with what is running. Git can have other values, and then
// they would hide what a merge does there, for example that it lowers a limit.

// inGit returns what now changes in base, the file in the base branch, where that has another value
// than what is running. A file that can't be read has none: only what is written has to be known.
func (r Request) inGit(base, now []byte) (all []writer.GitValue) {
	if len(base) == 0 {
		return nil
	}
	was, errWas := r.inFile(base)
	is, errIs := r.inFile(now)
	if errWas != nil || errIs != nil {
		return nil
	}
	names := slices.Clone(r.Containers)
	for _, u := range r.Updates {
		names = append(names, u.ContainerName)
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		old, errOld := was(name)
		u, err := is(name)
		if errOld != nil || err != nil {
			continue
		}
		live := r.Live[name]
		for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
			for _, v := range []struct {
				limit          bool
				from, to, runs *resource.Quantity
			}{
				{false, resourceOf(old.Requests, res), resourceOf(u.Requests, res), resourceOf(values(live.Requests), res)},
				{true, resourceOf(old.Limits, res), resourceOf(u.Limits, res), resourceOf(values(live.Limits), res)},
			} {
				lower := less(v.to, v.from)
				if v.from == nil || v.to == nil || v.from.Cmp(*v.to) == 0 || v.runs != nil && v.runs.Cmp(*v.from) == 0 || v.runs == nil && !lower {
					continue
				}
				what := lowValue{res: res, limit: v.limit}.what("`" + name + "`")
				all = append(all, writer.GitValue{Text: fmt.Sprintf("%s from %s to %s", what, v.from, v.to), Lower: lower})
			}
		}
	}
	return all
}

// describeGit adds to body what changes do to other values in Git than those that are running.
func (r Request) describeGit(body string, base []byte, files map[string][]byte, changes []provider.FileChange) string {
	now := files[r.Path]
	for _, c := range changes {
		if c.Path == r.Path {
			now = c.Content
		}
	}
	return writer.WithGitValues(body, r.inGit(base, now), r.Provider)
}

// Check tells what Apply would do now with req, which only raises values. It returns the values that
// the open pull request has below the base branch and that would be set back, if Git is ahead of what
// is running for any of them. Otherwise it only lowers what the workload has, which is what normal
// pull requests are for. It returns an error when nothing can be written. It is also right about files in which Preview can't show every change.
func Check(ctx context.Context, p provider.Provider, req Request) ([]Restored, error) {
	open, err := findOpen(ctx, p, req)
	if err != nil {
		return nil, err
	}
	if open != nil {
		files, err := readOpen(ctx, p, req, open)
		if err != nil {
			return nil, err
		}
		_, _, short, _, err := renderOpen(ctx, p, files, req, open, false)
		if short == nil {
			return nil, err
		}
		return req.belowGit(short.Restored), err
	}
	base, err := p.GetBranchSHA(ctx, req.Repository, req.BaseBranch)
	if err != nil {
		return nil, err
	}
	files, err := readFiles(ctx, p, req, base, req.BaseBranch)
	if err != nil {
		return nil, err
	}
	_, _, _, err = renderNew(files, req)
	return nil, err
}

// belowGit returns those of all that were below the base branch, if that is ahead of what is running
// for any of them.
func (r Request) belowGit(all []Restored) []Restored {
	low := slices.DeleteFunc(slices.Clone(all), func(v Restored) bool { return !less(v.low.git, v.base) })
	if !slices.ContainsFunc(low, r.ahead) {
		return nil
	}
	return low
}

// ahead tells whether the base branch has something else for v than what is running.
func (r Request) ahead(v Restored) bool {
	live := values(r.Live[v.Container].Requests)
	if v.low.limit {
		live = values(r.Live[v.Container].Limits)
	}
	runs := resourceOf(live, v.low.res)
	return runs == nil || runs.Cmp(*v.base) != 0
}

// Lowered describes a value of Check.
func (v Restored) Lowered() string {
	return fmt.Sprintf("%s from %s in Git to %s", v.low.what(v.Container), v.base, v.low.git)
}

// BackTo returns the values that all are set back to.
func BackTo(all []Restored) []writer.ResourceUpdate { return updatesOf(all) }

// together returns all with the values of more as well.
func together(all, more []writer.ResourceUpdate) []writer.ResourceUpdate {
	all = slices.Clone(all)
	for _, u := range more {
		i := slices.IndexFunc(all, func(has writer.ResourceUpdate) bool { return has.ContainerName == u.ContainerName })
		if i < 0 {
			all = append(all, u)
			continue
		}
		all[i].Requests, all[i].Limits = largest(copied(all[i].Requests), copied(u.Requests)), largest(copied(all[i].Limits), copied(u.Limits))
	}
	return all
}
