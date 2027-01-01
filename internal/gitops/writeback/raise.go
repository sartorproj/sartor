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
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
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
		}
		if u.Requests != nil || u.Limits != nil {
			updates = append(updates, u)
		}
	}
	r.Updates = updates
	return r, higher, nil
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
	if r.Raise == nil && !r.onlyRaise {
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
	if describe == nil || r.Raise == nil && !r.onlyRaise {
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
