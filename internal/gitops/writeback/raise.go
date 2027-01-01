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
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

// Raise makes a request leave every value alone that is as high in Git already,
// also when somebody else wrote it. Such a request has no VPABounds, Autoscaler or
// AlignedResources.
type Raise struct {
	// Describe renders the description from everything that the pull request changes. The
	// request has only a part of that when one is open already.
	Describe func(Plan) string
	// Why is the reason in that description, and Notes say what limits the values, by container.
	Why   string
	Notes map[string][]string
}

// onlyRaising returns r without the values that the file has as high or higher, and whether
// there are any.
func (r Request) onlyRaising(content []byte) (_ Request, higher bool, err error) {
	if r.Raise == nil || len(r.Updates) == 0 {
		return r, false, nil
	}
	return r.raising(content, func(string) (writer.ResourceUpdate, error) { return writer.ResourceUpdate{}, nil })
}

// raising returns r without the values that aren't higher than those in the file and those of
// least, and whether there are any.
func (r Request) raising(content []byte, least func(container string) (writer.ResourceUpdate, error)) (_ Request, higher bool, err error) {
	if len(r.Updates) == 0 {
		return r, false, nil
	}
	inFile, err := r.inFile(content)
	if err != nil {
		return r, false, fmt.Errorf("%s: %w", r.Path, err)
	}
	var updates []writer.ResourceUpdate
	for _, u := range r.Updates {
		file, err := inFile(u.ContainerName)
		if err != nil {
			return r, false, fmt.Errorf("%s: %w", r.Path, err)
		}
		floor, err := least(u.ContainerName)
		if err != nil {
			return r, false, err
		}
		if err := cmp.Or(unread(file, u), unread(floor, u)); err != nil {
			return r, false, fmt.Errorf("%s: %w", r.Path, err)
		}
		requests, limits := copied(u.Requests), copied(u.Limits)
		inGit := copied(file.Limits)
		have, haveLimits := largest(copied(file.Requests), copied(floor.Requests)), largest(inGit, copied(floor.Limits))
		wantRequests, wantLimits := *requests, *limits
		requests.CPU, limits.CPU = raise(requests.CPU, limits.CPU, have.CPU, haveLimits.CPU)
		requests.Memory, limits.Memory = raise(requests.Memory, limits.Memory, have.Memory, haveLimits.Memory)
		// The limit in the file can be too low for the request, when another one is higher.
		if limits.CPU == nil && less(inGit.CPU, requests.CPU) {
			limits.CPU = haveLimits.CPU
		}
		if limits.Memory == nil && less(inGit.Memory, requests.Memory) {
			limits.Memory = haveLimits.Memory
		}
		for _, v := range [][2]*resource.Quantity{
			{wantRequests.CPU, requests.CPU}, {wantRequests.Memory, requests.Memory}, {wantLimits.CPU, limits.CPU}, {wantLimits.Memory, limits.Memory},
		} {
			higher = higher || v[0] != nil && v[1] == nil
		}
		u.Requests, u.Limits = nil, nil
		if requests.CPU != nil || requests.Memory != nil {
			u.Requests = requests
		}
		if limits.CPU != nil || limits.Memory != nil {
			u.Limits = limits
			r.noteLimits(u, inGit)
		}
		if err := unread(file, u); err != nil {
			return r, false, fmt.Errorf("%s: %w", r.Path, err)
		}
		if u.Requests != nil || u.Limits != nil {
			updates = append(updates, u)
		}
	}
	r.Updates = updates
	return r, higher, nil
}

// noteLimits says which limits of a fix only the workload has until now.
func (r *Request) noteLimits(u writer.ResourceUpdate, inGit *writer.ResourceValues) {
	for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
		live := resourceOf(values(r.Live[u.ContainerName].Limits), res)
		if r.Raise != nil && live != nil && resourceOf(inGit, res) == nil && resourceOf(u.Limits, res) != nil {
			r.limitNotes = append(r.limitNotes, fmt.Sprintf("Git has no %s limit for container `%s`, but it runs with one of %s. This %s adds the limit to Git. "+
				"If somebody has just removed it there, take it out again.", res, u.ContainerName, live, r.wording().Name))
		}
	}
}

// fits makes sure that no request is above its limit in now that wasn't in before, for example
// because containers use the same YAML anchor. That can also be one of another workload in the file.
func (r Request) fits(before, now []byte) error {
	was, err := r.inFile(before)
	if err != nil {
		return fmt.Errorf("%s: %w", r.Path, err)
	}
	is, err := r.inFile(now)
	if err != nil {
		return fmt.Errorf("%s: %w", r.Path, err)
	}
	for _, name := range r.Containers {
		old, errOld := was(name)
		u, err := is(name)
		if err != nil || errOld != nil {
			continue // An injected sidecar isn't in the file.
		}
		for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
			request, limit := resourceOf(u.Requests, res), resourceOf(u.Limits, res)
			if less(limit, request) && !less(resourceOf(old.Limits, res), resourceOf(old.Requests, res)) {
				return fmt.Errorf("%s: the %s request of container %s would be %s and above its limit of %s, because it shares a value with another one. "+
					"Write the values of both containers out", r.Path, res, name, request, limit)
			}
		}
	}
	// Who reads this may not know what else is in the file. When that can't be compared, the containers have to do.
	if res, err := writer.OverLimit(before, now); err == nil && res != "" {
		return fmt.Errorf("%s: the %s request of something else in the file would be above its limit, because it shares a value with a container of the workload. "+
			"Write the values of both out", r.Path, res)
	}
	return nil
}

// fitsAfter is fits for what r changes in content, when the request only raises values.
func (r Request) fitsAfter(content []byte, changes *rendered) error {
	if r.Raise == nil {
		return nil
	}
	now := content
	for _, c := range changes.changes {
		if c.Path == r.Path {
			now = c.Content
		}
	}
	return r.fits(content, now)
}

// unread says why file can have a higher value than u, which can't be read, or nil.
func unread(file, u writer.ResourceUpdate) error {
	for _, v := range []struct {
		field string
		wants *resource.Quantity
	}{
		{"requests.cpu", resourceOf(u.Requests, policy.ResourceCPU)}, {"requests.memory", resourceOf(u.Requests, policy.ResourceMemory)},
		{"limits.cpu", resourceOf(u.Limits, policy.ResourceCPU)}, {"limits.memory", resourceOf(u.Limits, policy.ResourceMemory)},
	} {
		if err := file.Unreadable[v.field]; err != nil && v.wants != nil {
			return err
		}
	}
	return nil
}

func (r Request) nothingToRaise() bool { return r.Raise != nil && len(r.Updates) == 0 }

// raise returns the request and limit that are higher than those in the file. Together
// with what stays there, the request is never above the limit.
func raise(request, limit, fileRequest, fileLimit *resource.Quantity) (*resource.Quantity, *resource.Quantity) {
	higher := func(v, file *resource.Quantity) *resource.Quantity {
		if v == nil || file != nil && v.Cmp(*file) <= 0 {
			return nil
		}
		return v
	}
	request, limit = higher(request, fileRequest), higher(limit, fileLimit)
	switch {
	case request != nil && limit == nil && less(fileLimit, request):
		limit = request
	case limit != nil && request == nil && less(limit, fileRequest):
		limit = nil
	}
	return request, limit
}

func copied(v *writer.ResourceValues) *writer.ResourceValues {
	if v == nil {
		return &writer.ResourceValues{}
	}
	return &writer.ResourceValues{CPU: v.CPU, Memory: v.Memory}
}

func (r Request) raised() []writer.ResourceUpdate {
	if r.Raise == nil && !r.onlyRaise && !r.trimmed {
		return nil
	}
	return r.Updates
}

// describe describes only what is written, without the values that Git has already.
func (r Request) describe() Request {
	r.Change = nil
	return r.describeWhole(nil)
}

// describeWhole describes what was in the open pull request before as well.
func (r Request) describeWhole(corrections []writer.ResourceUpdate) Request {
	describe := r.Describe
	if r.Raise != nil {
		describe = r.Raise.Describe
	}
	if describe == nil || r.Raise == nil && !r.onlyRaise && !r.trimmed {
		return r
	}
	change := &autoscalingv1alpha1.ChangeRecord{}
	if c := r.Change; c != nil && c.State == provider.StateOpen {
		change = c.DeepCopy()
	}
	updates := slices.Concat(r.Updates, corrections)
	for i, u := range updates {
		updates[i].Requests, updates[i].Limits = copied(u.Requests), copied(u.Limits)
		if slices.ContainsFunc(change.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool { return w.Name == u.ContainerName }) {
			continue
		}
		change.Written = append(change.Written, autoscalingv1alpha1.ContainerResourcesRecord{Name: u.ContainerName})
		change.Before = append(change.Before, autoscalingv1alpha1.ContainerResourcesRecord{Name: u.ContainerName, ResourceRequirements: r.Live[u.ContainerName]})
	}
	plan, _, _ := pullRequestPlan(change, updates, 0)
	r.Body = describe(plan)
	return r
}

// HasFix tells whether the open pull request has a fix for an alert, so that it only raises values.
func (r Request) HasFix() bool { return r.hasFix() && r.Change.State == provider.StateOpen }

// hasFix tells whether somebody asked for values in the open pull request because of an alert.
func (r Request) hasFix() bool { return r.Change != nil && r.Change.Fix != nil }

// inFix tells whether v is a value of that fix.
func (r Request) inFix(container string, v lowValue) bool {
	return r.hasFix() && slices.ContainsFunc(r.Change.Fix.Values, func(f autoscalingv1alpha1.ContainerResourcesRecord) bool {
		of := f.Requests
		if v.limit {
			of = f.Limits
		}
		return (f.Name == container || r.SharedValues()) && resourceOf(values(of), v.res) != nil
	})
}
