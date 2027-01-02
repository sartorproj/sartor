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
	"math"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

// raisedValue is a value of the open pull request that should be higher.
type raisedValue struct {
	container string
	lowValue
}

// lowInOpen returns what the open pull request sets too low, as far as its record tells: values
// below the live ones of a container in NoShrink, and those that req raises by at least percent.
// The values of a fix that somebody asked for are only compared with the live ones: an analysis
// can want still more, but they raise what the workload has, unless it has more by now.
func (r Request) lowInOpen(percent int32) (low []raisedValue) {
	if r.Change == nil || r.Change.State != provider.StateOpen {
		return nil
	}
	add := func(container string, values ...lowValue) {
		for _, v := range values {
			same := func(o raisedValue) bool { return o.container == container && o.res == v.res && o.limit == v.limit }
			if !slices.ContainsFunc(low, same) {
				low = append(low, raisedValue{container, v})
			}
		}
	}
	for i := range r.Change.Written {
		w := &r.Change.Written[i]
		written := writer.ResourceUpdate{Requests: values(w.Requests), Limits: values(w.Limits)}
		for name, keep := range r.NoShrink {
			if w.Name == name || r.SharedValues() {
				add(name, slices.Concat(lowered(written, r.Live[name], policy.ResourceCPU, keep.CPU),
					lowered(written, r.Live[name], policy.ResourceMemory, keep.Memory))...)
			}
		}
		for _, u := range r.Updates {
			if w.Name != u.ContainerName && !r.SharedValues() {
				continue
			}
			for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
				for _, v := range []lowValue{
					{res: res, git: resourceOf(written.Requests, res), now: resourceOf(u.Requests, res)},
					{res: res, limit: true, git: resourceOf(written.Limits, res), now: resourceOf(u.Limits, res)},
				} {
					if raises(v.git, v.now, percent) && !r.inFix(u.ContainerName, v) {
						add(u.ContainerName, v)
					}
				}
			}
		}
	}
	return low
}

func raises(from, to *resource.Quantity, percent int32) bool {
	if from == nil || to == nil || from.Cmp(*to) >= 0 {
		return false
	}
	return from.IsZero() || 100*(to.AsApproximateFloat64()/from.AsApproximateFloat64()-1)+1e-9 >= float64(percent)
}

// OpenTooLow tells whether merging the open pull request would leave the workload with too
// little, as far as its record tells. That can also be one with a fix.
func OpenTooLow(req Request, percent int32) bool {
	return len(req.lowInOpen(percent)) > 0
}

// InOpen tells whether the open pull request has the values of r already, or some that differ by
// less than percent, as far as its record tells.
func (r Request) InOpen(percent int32) bool {
	if r.Change == nil || r.Change.State != provider.StateOpen {
		return false
	}
	if a := r.Autoscaler; a != nil && !equality.Semantic.DeepEqual(a.Converted, r.Change.Autoscaling) {
		return false
	}
	near := func(is, to *resource.Quantity) bool {
		return to == nil || is != nil && (is.Cmp(*to) == 0 ||
			!is.IsZero() && 100*math.Abs(to.AsApproximateFloat64()/is.AsApproximateFloat64()-1)+1e-9 < float64(percent))
	}
	for _, u := range r.Updates {
		i := slices.IndexFunc(r.Change.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool { return w.Name == u.ContainerName })
		if i < 0 {
			return false
		}
		requests, limits := values(r.Change.Written[i].Requests), values(r.Change.Written[i].Limits)
		for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
			if !near(resourceOf(requests, res), resourceOf(u.Requests, res)) || !near(resourceOf(limits, res), resourceOf(u.Limits, res)) {
				return false
			}
		}
	}
	return true
}

const (
	notClosedStart = "<!-- sartor:not-closed -->"
	notClosedEnd   = "<!-- /sartor:not-closed -->"
)

// CloseLow closes the open pull request of req if it still sets values too low that Sartor wrote,
// and says why in a comment. It writes no values. The result is nil when there is nothing to close.
// When it can't be closed, its description gets a warning, and both the pull request and an error
// are returned.
func CloseLow(ctx context.Context, p provider.Provider, req Request, percent int32) (*provider.PullRequest, error) {
	low := req.lowInOpen(percent)
	if len(low) == 0 {
		return nil, nil
	}
	open, err := findOpen(ctx, p, req)
	if err != nil || open == nil {
		return nil, err
	}
	files, err := readOpen(ctx, p, req, open)
	if err != nil {
		return nil, err
	}
	inFile, err := req.inFile(files[req.Path])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", req.Path, err)
	}
	var lines []string
	for _, v := range low {
		file, err := inFile(v.container)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", req.Path, err)
		}
		from := file.Requests
		what := "request"
		if v.limit {
			from, what = file.Limits, "limit"
		}
		// Somebody can have changed it since.
		if now := resourceOf(from, v.res); now != nil && now.Cmp(*v.git) == 0 && req.wrote(open, v.container, v.lowValue) {
			lines = append(lines, fmt.Sprintf("- the %s %s of container %s is %s and should be %s", v.res, what, v.container, v.git.String(), v.now.String()))
		}
	}
	if len(lines) == 0 {
		return nil, nil
	}
	name := req.wording().Name
	why := "Values in this " + name + " are too low by now:\n\n" + strings.Join(lines, "\n") + "\n\n" +
		"Higher values need an approval in Sartor before they are written to Git."
	closed, err := p.ClosePullRequest(ctx, req.Repository, open.Number, "Sartor closed this "+name+" so that nobody merges it. "+why+
		" Sartor opens a new "+name+" once somebody has approved them.")
	if err != nil {
		if strings.Contains(open.Body, notClosedStart) {
			return open, err
		}
		body := notClosedStart + "\n**Don't merge this " + name + ".** Sartor could not close it. " + why + "\n" + notClosedEnd + "\n\n" + open.Body
		warned, failed := updatePullRequest(ctx, p, req, open, open.Title, body)
		if failed != nil {
			return open, errors.Join(err, failed)
		}
		return warned, err
	}
	closed.URL = open.URL
	if closed.Warning != "" {
		// The reason has to be somewhere.
		if updated, err := updatePullRequest(ctx, p, req, closed, open.Title, "**Sartor closed this "+name+".** "+why+"\n\n"+open.Body); err == nil {
			updated.State, updated.Warning = closed.State, closed.Warning
			return updated, nil
		}
	}
	return closed, nil
}

// Edited tells whether the file in the open pull request has another value by now for what Sartor
// wrote there, so that somebody has changed it.
func Edited(ctx context.Context, p provider.Provider, req Request, open *provider.PullRequest, written []autoscalingv1alpha1.ContainerResourcesRecord) (bool, error) {
	files, err := readOpen(ctx, p, req, open)
	if errors.Is(err, provider.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	inFile, err := req.inFile(files[req.Path])
	if err != nil {
		return false, fmt.Errorf("%s: %w", req.Path, err)
	}
	for _, w := range written {
		file, err := inFile(w.Name)
		if err != nil {
			return false, fmt.Errorf("%s: %w", req.Path, err)
		}
		for _, limit := range []bool{false, true} {
			has, wrote := file.Requests, w.Requests
			if limit {
				has, wrote = file.Limits, w.Limits
			}
			for _, res := range []string{policy.ResourceCPU, policy.ResourceMemory} {
				if resourceOf(values(wrote), res) == nil {
					continue
				}
				// Containers can share one place, which has the value of one of them.
				now := resourceOf(has, res)
				if now == nil || !slices.ContainsFunc(written, func(o autoscalingv1alpha1.ContainerResourcesRecord) bool {
					wrote := o.Requests
					if limit {
						wrote = o.Limits
					}
					q := resourceOf(values(wrote), res)
					return (o.Name == w.Name || req.SharedValues()) && q != nil && q.Cmp(*now) == 0
				}) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// WithdrawWarning removes the warning of CloseLow from the description of the open pull request
// of req, if there is one.
func WithdrawWarning(ctx context.Context, p provider.Provider, req Request) error {
	open, err := findOpen(ctx, p, req)
	if err != nil || open == nil {
		return err
	}
	before, rest, found := strings.Cut(open.Body, notClosedStart)
	if !found {
		return nil
	}
	_, after, found := strings.Cut(rest, notClosedEnd)
	if !found {
		return nil // Somebody has edited it.
	}
	_, err = updatePullRequest(ctx, p, req, open, open.Title, before+strings.TrimLeft(after, "\r\n"))
	return err
}
