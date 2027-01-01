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
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

// A pull request with a fix says that it raises resources because of an alert. So nothing in
// it may be lower than what the base branch has, or than what is live.

// Restored is a value of such a pull request that Sartor had written lower before.
type Restored struct {
	Container string
	low       lowValue
	// base is what the base branch has, or nil. When it is set back to that, the pull request
	// doesn't change it any more.
	base *resource.Quantity
}

func (v Restored) inBase() bool { return v.base != nil && v.base.Cmp(*v.low.now) == 0 }

// floors returns the values of a container below which nothing is written.
type floors func(container string) (base, least writer.ResourceUpdate, err error)

// carriesFix tells whether open has a fix, or gets one with r.
func (r Request) carriesFix(open *provider.PullRequest) bool {
	return r.Raise != nil || r.hasFix() && r.Change.State == provider.StateOpen && r.Change.PRNumber == open.Number
}

// readBase returns the file as it is in the base branch. It is empty when it isn't there.
func readBase(ctx context.Context, p provider.Provider, req Request) ([]byte, error) {
	content, err := p.GetFileContent(ctx, req.Repository, req.Path, req.BaseBranch)
	if errors.Is(err, provider.ErrNotFound) {
		return nil, nil
	}
	return content, err
}

func (r Request) floors(base []byte) (floors, error) {
	inBase := func(string) (writer.ResourceUpdate, error) { return writer.ResourceUpdate{}, nil }
	if len(base) > 0 {
		var err error
		if inBase, err = r.inFile(base); err != nil {
			return nil, fmt.Errorf("%s@%s: %w", r.Path, r.BaseBranch, err)
		}
	}
	return func(container string) (writer.ResourceUpdate, writer.ResourceUpdate, error) {
		file, err := inBase(container)
		if err != nil {
			return file, file, fmt.Errorf("%s@%s: %w", r.Path, r.BaseBranch, err)
		}
		live := r.Live[container]
		return file, writer.ResourceUpdate{
			Unreadable: file.Unreadable,
			Requests:   largest(copied(file.Requests), values(live.Requests)), Limits: largest(copied(file.Limits), values(live.Limits)),
		}, nil
	}, nil
}

func largest(a, b *writer.ResourceValues) *writer.ResourceValues {
	return &writer.ResourceValues{CPU: larger(a.CPU, b.CPU), Memory: larger(a.Memory, b.Memory)}
}

// tooLowIn returns the values that Sartor wrote to open below least. content is its file.
func (r Request) tooLowIn(content []byte, least floors, open *provider.PullRequest) (all []Restored, err error) {
	if r.Change == nil || len(r.Change.Written) == 0 {
		return nil, nil
	}
	inFile, err := r.inFile(content)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.Path, err)
	}
	for i := range r.Change.Written {
		name := r.Change.Written[i].Name
		file, err := inFile(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Path, err)
		}
		base, floor, err := least(name)
		if err != nil {
			return nil, err
		}
		written := r.Change.Written[i]
		if err := unread(base, writer.ResourceUpdate{Requests: values(written.Requests), Limits: values(written.Limits)}); err != nil {
			return nil, fmt.Errorf("%s@%s: %w", r.Path, r.BaseBranch, err)
		}
		for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
			restored := func(limit bool, git, now, base *resource.Quantity) *resource.Quantity {
				v := lowValue{res: res, limit: limit, git: git, now: now}
				if !less(git, now) || !r.wrote(open, name, v) {
					return git
				}
				all = append(all, Restored{Container: name, low: v, base: base})
				return now
			}
			request := restored(false, resourceOf(file.Requests, res), resourceOf(floor.Requests, res), resourceOf(base.Requests, res))
			limit := restored(true, resourceOf(file.Limits, res), resourceOf(floor.Limits, res), resourceOf(base.Limits, res))
			if request != resourceOf(file.Requests, res) && less(limit, request) {
				// The live request can be higher than the limit in Git.
				all = slices.DeleteFunc(all, func(v Restored) bool { return v.Container == name && v.low.res == res && v.low.limit })
				now := larger(request, resourceOf(floor.Limits, res))
				all = append(all, Restored{
					Container: name, low: lowValue{res: res, limit: true, git: resourceOf(file.Limits, res), now: now}, base: resourceOf(base.Limits, res),
				})
			}
		}
	}
	return all, nil
}

func updatesOf(all []Restored) (updates []writer.ResourceUpdate) {
	for _, v := range all {
		i := slices.IndexFunc(updates, func(u writer.ResourceUpdate) bool { return u.ContainerName == v.Container })
		if i < 0 {
			i = len(updates)
			updates = append(updates, writer.ResourceUpdate{ContainerName: v.Container, Requests: &writer.ResourceValues{}, Limits: &writer.ResourceValues{}})
		}
		v.low.set(&updates[i])
	}
	return updates
}

// Restore changes what c says was written, after all were restored.
func Restore(c *autoscalingv1alpha1.ChangeRecord, all []Restored) {
	for _, v := range all {
		i := slices.IndexFunc(c.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool { return w.Name == v.Container })
		if i < 0 {
			continue
		}
		of := &c.Written[i].Requests
		if v.low.limit {
			of = &c.Written[i].Limits
		}
		changed := cmp.Or(*of, &autoscalingv1alpha1.ResourceValues{}).DeepCopy()
		now := v.low.now
		if v.inBase() {
			now = nil
		}
		if v.low.res == policy.ResourceCPU {
			changed.CPU = now
		} else {
			changed.Memory = now
		}
		if *of = changed; changed.CPU == nil && changed.Memory == nil {
			*of = nil
		}
	}
	nothing := func(name string) bool {
		return !slices.ContainsFunc(c.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool {
			return w.Name == name && (w.Requests != nil || w.Limits != nil)
		})
	}
	if len(all) > 0 {
		c.Before = slices.DeleteFunc(c.Before, func(b autoscalingv1alpha1.ContainerResourcesRecord) bool { return nothing(b.Name) })
		c.Written = slices.DeleteFunc(c.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool { return nothing(w.Name) })
	}
}

// renderRaising is renderOpen for a pull request with a fix. base is the file in the base branch.
func renderRaising(files map[string][]byte, base []byte, req Request, open *provider.PullRequest) (_ Request, r *rendered, short *Shortfall, higher bool, err error) {
	// The bounds and scaling targets can be lower than what Git has.
	req.onlyRaise, req.VPABounds, req.AlignedResources = true, nil, nil
	if req.Raise != nil {
		req.Autoscaler = nil
	}
	least, err := req.floors(base)
	if err != nil {
		return req, nil, nil, false, err
	}
	restored, err := req.tooLowIn(files[req.Path], least, open)
	if err != nil {
		return req, nil, nil, false, err
	}
	now := maps.Clone(files)
	r, short = &rendered{}, &Shortfall{}
	if len(restored) > 0 || req.Raise != nil && !req.hasFix() {
		if now[req.Path], r.notes, err = req.restore(files[req.Path], base, restored); err != nil {
			return req, nil, nil, false, err
		}
	}
	if len(restored) > 0 {
		req.Change = req.Change.DeepCopy()
		Restore(req.Change, restored)
	}
	if req, higher, err = req.above(now[req.Path], least); err != nil {
		return req, nil, nil, false, err
	}
	notes := r.notes
	if !req.nothingToRaise() {
		if short, err = inspect(now[req.Path], req, open); err != nil {
			return req, nil, nil, false, err
		}
		if r, err = render(now, req, slices.Concat(req.Updates, short.Corrections)); err != nil {
			return req, nil, nil, false, err
		}
	}
	r.notes = slices.Concat(notes, r.notes, req.limitNotes)
	for _, c := range r.changes {
		now[c.Path] = c.Content
	}
	if err := req.fits(files[req.Path], now[req.Path]); err != nil {
		return req, nil, nil, false, err
	}
	r.changes = nil
	for _, path := range slices.Sorted(maps.Keys(files)) {
		r.changes = append(r.changes, changed(path, files[path], now[path])...)
	}
	short.Restored = restored
	return req, r, short, higher, nil
}

// restore sets restored in content, and what follows the requests there. It also takes the caps
// out of VPAs that only an analysis before the fix can have added.
func (r Request) restore(content, base []byte, restored []Restored) ([]byte, []string, error) {
	if again := r.withoutRestored(content, base, restored); again != nil {
		content, restored = again, nil
	}
	r.AlignedResources = []string{policy.ResourceCPU, policy.ResourceMemory} // They get what the base branch has.
	updates := updatesOf(restored)
	if r.SharedValues() {
		updates = highest(updates)
	}
	out := &rendered{}
	var err error
	if len(updates) > 0 {
		if out, err = renderResources(content, r, updates); err != nil {
			return nil, nil, err
		}
	}
	for _, c := range out.changes {
		content = c.Content
	}
	if r.Type != autoscalingv1alpha1.WriteBackTypeRaw || len(base) == 0 {
		return content, out.notes, nil
	}
	requestOf := func(container, res string) bool {
		return slices.ContainsFunc(restored, func(v Restored) bool {
			return !v.low.limit && v.low.res == res && (container == "" || container == v.Container)
		})
	}
	content, err = writer.RestoreAutoscalers(content, base, r.manifestTarget(), requestOf, func(container, res string) bool {
		return requestOf(container, res) || r.Raise != nil && !r.hasFix() && slices.ContainsFunc(r.Updates, func(u writer.ResourceUpdate) bool {
			return u.ContainerName == container && (resourceOf(u.Requests, res) != nil || resourceOf(u.Limits, res) != nil)
		})
	})
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", r.Path, err)
	}
	return content, out.notes, nil
}

// withoutRestored returns base with only what the open pull request still changes, when nothing but
// the values that Sartor wrote there is different in content, and nil otherwise. Unlike a value that is
// set back, a YAML alias or merge key is the same as before then.
func (r Request) withoutRestored(content, base []byte, restored []Restored) []byte {
	if len(restored) == 0 || len(base) == 0 {
		return nil
	}
	r.Raise, r.onlyRaise = nil, false
	write := func(c *autoscalingv1alpha1.ChangeRecord) []byte {
		updates := make([]writer.ResourceUpdate, 0, len(c.Written))
		for _, w := range c.Written {
			updates = append(updates, writer.ResourceUpdate{ContainerName: w.Name, Requests: values(w.Requests), Limits: values(w.Limits)})
		}
		if len(updates) == 0 {
			return base
		}
		out, err := renderResources(base, r, updates)
		if err != nil || len(out.changes) != 1 {
			return nil
		}
		return out.changes[0].Content
	}
	if was := write(r.Change); was == nil || !bytes.Equal(was, content) {
		return nil
	}
	left := r.Change.DeepCopy()
	Restore(left, restored)
	return write(left)
}

// above returns r with only what is higher than in the file and than least.
func (r Request) above(content []byte, least floors) (Request, bool, error) {
	return r.raising(content, func(container string) (writer.ResourceUpdate, error) {
		_, floor, err := least(container)
		return floor, err
	})
}

// NoLonger describes the values in Restored that the pull request lowered.
func (s *Shortfall) NoLonger() (lines []string) {
	for _, v := range s.Restored {
		if less(v.low.now, v.low.git) {
			continue // It was higher than what is recommended by now.
		}
		lines = append(lines, v.low.text(v.Container))
	}
	slices.Sort(lines)
	return lines
}
