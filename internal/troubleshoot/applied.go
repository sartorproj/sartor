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

package troubleshoot

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/history"
)

// appliedStep is the kind of a step of a change that the agent applies without Git. Agents don't
// record those, because Sartor knows them. The ChangeID of a step is the id of the change of Sartor.
const appliedStep clusterchanges.Kind = "applied"

// The reasons of steps.
const (
	stepStarted = "Started"
	stepActive  = "Active"
	stepReached = "Reached"
	stepUndone  = "Undone"
)

const (
	cpuRequest    = "resources.requests.cpu"
	cpuLimit      = "resources.limits.cpu"
	memoryRequest = "resources.requests.memory"
	memoryLimit   = "resources.limits.memory"
)

const (
	agentAway     = "The agent isn't connected, so the last steps of changes without Git can be missing"
	appliedUnread = "The last steps of changes without Git couldn't be read"
)

// appliedNow returns what the agent says about the last change of the workload, or nil. The
// history only has it after the next analysis. missing says what can't be known.
func (t *Troubleshooter) appliedNow(ctx context.Context, a *subject) (now *autoscalingv1alpha1.AppliedWorkload, missing string, err error) {
	if t.Clusters == nil || a.group != "apps" {
		return nil, "", nil
	}
	places, err := t.Clusters.Places(ctx)
	if err != nil {
		return nil, "", err
	}
	place := fleet.PlaceNamed(places, a.cluster)
	if place == nil {
		return nil, "", nil
	}
	applied, err := fleet.AppliedIn(ctx, t.DB, []clusters.Place{*place})
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, database.ErrUnavailable) {
			return nil, "", err
		}
		t.Log.Error(err, "Could not read what the agent applied", "alert", a.id)
		return nil, appliedUnread, nil
	}
	if r := applied[a.cluster][a.namespace]; r != nil {
		if w, ok := r.Workloads[fleet.AppliedKey(a.kind, a.name)]; ok {
			now = &w
		}
	}
	if !place.Connected && (place.CanApply || now != nil) {
		missing = agentAway
	}
	return now, missing, nil
}

// stepsOf returns when pods got the values of a change that was applied without Git, and when it
// was undone, the last first. record is nil when only the agent knows the change, and now when
// only the history does.
func stepsOf(a *subject, record *history.Change, now *autoscalingv1alpha1.AppliedWorkload) (out []clusterchanges.Change) {
	var id string
	var started, active, reached, undone time.Time
	var running, all, back []clusterchanges.Field
	if record != nil {
		r := &record.Record
		id, active, reached = record.ID, timeOf(r.MergedAt), timeOf(r.RolledOutAt)
		if r.Applied.Phase == autoscalingv1alpha1.AppliedUndone || r.Applied.Phase == autoscalingv1alpha1.AppliedUndoing {
			undone = timeOf(r.Applied.Since)
		}
		from, to := recordedValues(r.Before), recordedValues(r.Written)
		running, all, back = changed(from, to, true), changed(from, to, false), changed(to, from, false)
	}
	if now != nil {
		started, active, reached = timeOf(now.StartedAt), timeOf(now.ActiveAt), timeOf(now.RolledOutAt)
		if started.IsZero() {
			return nil
		}
		if now.Phase == autoscalingv1alpha1.AppliedUndone || now.Phase == autoscalingv1alpha1.AppliedUndoing {
			undone = now.Since.Time
		}
		from, to := map[string]autoscalingv1alpha1.AppliedValues{}, map[string]autoscalingv1alpha1.AppliedValues{}
		for name, c := range now.Containers {
			from[name], to[name] = c.From, c.To
		}
		running, all, back = changed(from, to, true), changed(from, to, false), changed(to, from, false)
	}
	if !active.IsZero() && (started.IsZero() || active.Sub(started) < time.Minute) {
		if !started.IsZero() {
			active = started
		}
		started = time.Time{}
	}
	// When it's only for new pods, it matters that they came.
	if reached.Sub(active) < time.Minute && !onlyForNewPods(all) {
		reached = time.Time{}
	}
	w := a.workload()
	object := agentlink.Key{Group: w.Group, Kind: w.Kind, Namespace: w.Namespace, Name: w.Name}
	for _, s := range []struct {
		at     time.Time
		reason string
		fields []clusterchanges.Field
	}{{undone, stepUndone, back}, {reached, stepReached, all}, {active, stepActive, all}, {started, stepStarted, running}} {
		if s.at.IsZero() || s.at.After(a.started.Add(after)) || s.at.Before(a.started.Add(-deployed)) {
			continue
		}
		out = append(out, clusterchanges.Change{
			Position: clusterchanges.Position{At: s.at}, ChangeID: id, Cluster: a.cluster, Kind: appliedStep,
			Object: object, Workload: object, Fields: s.fields, Reason: s.reason,
		})
	}
	return out
}

// endOf returns when the workload itself got other values than those of the change, or zero.
func endOf(record *history.Change, now *autoscalingv1alpha1.AppliedWorkload) time.Time {
	if now != nil {
		if now.Phase == autoscalingv1alpha1.AppliedSuperseded {
			return now.Since.Time
		}
		return time.Time{}
	}
	// After the next change of Sartor, Since isn't about that, and new pods can still have a
	// part of the values.
	if a := record.Record.Applied; a.Phase == autoscalingv1alpha1.AppliedSuperseded && a.Reason != engine.AppliedReplaced {
		return timeOf(a.Since)
	}
	return time.Time{}
}

func recordedValues(list []autoscalingv1alpha1.ContainerResourcesRecord) map[string]autoscalingv1alpha1.AppliedValues {
	out := make(map[string]autoscalingv1alpha1.AppliedValues, len(list))
	for _, c := range list {
		var v autoscalingv1alpha1.AppliedValues
		if r := c.Requests; r != nil {
			v.CPURequest, v.MemoryRequest = r.CPU, r.Memory
		}
		if l := c.Limits; l != nil {
			v.CPULimit, v.MemoryLimit = l.CPU, l.Memory
		}
		out[c.Name] = v
	}
	return out
}

// changed returns what is different. Pods that run never get less memory, so that is left out
// when it is about them.
func changed(from, to map[string]autoscalingv1alpha1.AppliedValues, running bool) (out []clusterchanges.Field) {
	for _, name := range slices.Sorted(maps.Keys(to)) {
		b, a := from[name], to[name]
		for _, v := range []struct {
			field         string
			before, after *resource.Quantity
		}{
			{cpuRequest, b.CPURequest, a.CPURequest}, {cpuLimit, b.CPULimit, a.CPULimit},
			{memoryRequest, b.MemoryRequest, a.MemoryRequest}, {memoryLimit, b.MemoryLimit, a.MemoryLimit},
		} {
			if v.before == nil && v.after == nil || v.before != nil && v.after != nil && v.before.Cmp(*v.after) == 0 {
				continue
			}
			f := clusterchanges.Field{Path: "spec.template.spec.containers[name=" + name + "]." + v.field, Before: textOf(v.before), After: textOf(v.after)}
			if running && strings.HasSuffix(v.field, ".memory") && (lessOf(&f) || v.after == nil) {
				continue
			}
			out = append(out, f)
		}
	}
	return out
}

func textOf(q *resource.Quantity) *string {
	if q == nil {
		return nil
	}
	return new(q.String())
}

// lessOf tells whether a container has less of something after the change of f.
func lessOf(f *clusterchanges.Field) bool {
	_, field := fieldOf(f.Path)
	limit := strings.HasPrefix(field, "resources.limits.")
	if !limit && !strings.HasPrefix(field, "resources.requests.") {
		return false
	}
	// Without a limit there is the most, and without a request the least.
	if f.Before == nil || f.After == nil {
		return limit && f.Before == nil && f.After != nil || !limit && f.Before != nil && f.After == nil
	}
	before, err := resource.ParseQuantity(*f.Before)
	after, err2 := resource.ParseQuantity(*f.After)
	return err == nil && err2 == nil && after.Cmp(before) < 0
}

func givesLess(c *clusterchanges.Change) bool {
	return slices.ContainsFunc(c.Fields, func(f clusterchanges.Field) bool { return lessOf(&f) })
}

// onlyForNewPods tells whether pods that run keep what they have, because the change takes
// nothing but memory.
func onlyForNewPods(fields []clusterchanges.Field) bool {
	less := false
	for i := range fields {
		if f := &fields[i]; lessOf(f) {
			if !strings.HasSuffix(f.Path, ".memory") {
				return false
			}
			less = true
		}
	}
	return less
}

// asksForMore tells whether pods need more room on a node.
func asksForMore(c *clusterchanges.Change) bool {
	return slices.ContainsFunc(c.Fields, func(f clusterchanges.Field) bool {
		_, field := fieldOf(f.Path)
		return strings.HasPrefix(field, "resources.requests.") && f.After != nil && !lessOf(&f)
	})
}

// everything returns the recorded changes and the steps of those of Sartor, the nearest to the
// start first.
func everything(a *subject, e *Evidence) []*clusterchanges.Change {
	out := make([]*clusterchanges.Change, 0, len(e.Changes.Items)+len(e.Sartor.Applied))
	for i := range e.Changes.Items {
		out = append(out, &e.Changes.Items[i])
	}
	for i := range e.Sartor.Applied {
		out = append(out, &e.Sartor.Applied[i])
	}
	slices.SortStableFunc(out, func(x, y *clusterchanges.Change) int {
		return cmp.Compare(x.At.Sub(a.started).Abs(), y.At.Sub(a.started).Abs())
	})
	return out
}

// appliedCan tells whether a step can be behind what went wrong first. Other resources don't
// explain an image that is missing, and more of them hardly anything but pods without a node.
func (r *rules) appliedCan(c *clusterchanges.Change) bool {
	if len(r.failing) == 0 {
		return givesLess(c)
	}
	switch r.failing[0].Reason {
	case failedScheduling:
		return asksForMore(c)
	case backOff, crashLoop, "Failed", "Unhealthy", "ProbeError", "FailedPostStartHook", "Evicted", "ProgressDeadlineExceeded":
		return givesLess(c)
	}
	return false
}

// byItself tells whether a step that can be behind what went wrong also began it. Less memory
// only comes with new pods, and something else can have started those.
func (r *rules) byItself(c *clusterchanges.Change) bool {
	if c.Reason == stepReached {
		x := r.broughtBy(c)
		return x == nil || x.At.Sub(r.a.started) < -near
	}
	return !onlyForNewPods(c.Fields) || len(r.failing) > 0 && r.failing[0].Reason == failedScheduling
}

// broughtBy returns the last change that can be the cause itself and that came before all pods
// had the values of a change of Sartor, or nil. Its new pods can be why they had them.
func (r *rules) broughtBy(reached *clusterchanges.Change) (found *clusterchanges.Change) {
	var since time.Time
	for i := range r.e.Sartor.Applied {
		if s := &r.e.Sartor.Applied[i]; s.ChangeID == reached.ChangeID && s.Reason == stepActive {
			since = s.At
		}
	}
	if onlyForNewPods(reached.Fields) {
		since = since.Add(-near) // A rollout that had begun goes on.
	}
	for i := range r.e.Changes.Items {
		c := &r.e.Changes.Items[i]
		if r.triggers(c) && !onlyScales(c) && c.At.After(since) && !c.At.After(reached.At) && (found == nil || better(c, found)) {
			found = c
		}
	}
	return found
}

// undone returns the step that undid the change of c, or nil.
func (r *rules) undone(c *clusterchanges.Change) *clusterchanges.Change {
	for i := range r.e.Sartor.Applied {
		if s := &r.e.Sartor.Applied[i]; s.Reason == stepUndone && s.ChangeID == c.ChangeID {
			return s
		}
	}
	return nil
}

// endedBefore tells whether the change of a step was undone by then, unless the step is the undo
// itself, or the workload had other values.
func (r *rules) endedBefore(c *clusterchanges.Change, at time.Time) bool {
	if end, ok := r.e.Sartor.Ended[c.ChangeID]; ok && !end.After(at) {
		return true
	}
	u := r.undone(c)
	return u != nil && u != c && !u.At.After(at)
}

// besides returns what can be the cause just as well as t, when one of both is a change without
// Git. Less memory only comes with new pods, so that can also be a while before.
func (r *rules) besides(t *clusterchanges.Change) *clusterchanges.Change {
	if t.Kind == appliedStep {
		if t.Reason == stepReached {
			return r.broughtBy(t)
		}
		return nil
	}
	until := r.a.started.Add(late)
	if len(r.failing) > 0 {
		until = r.failing[0].At
	}
	for _, c := range r.all {
		if c.Kind != appliedStep || c.Reason == stepUndone || c.At.After(until) || !r.appliedCan(c) || r.endedBefore(c, t.At) {
			continue
		}
		if c.At.Sub(r.a.started) >= -near || slices.ContainsFunc(c.Fields, func(f clusterchanges.Field) bool {
			return strings.HasSuffix(f.Path, ".memory") && lessOf(&f) && !r.gaveBack(c, &f, t.At)
		}) {
			return c
		}
	}
	return nil
}

// gaveBack tells whether a later change without Git that still counted then gave at least as much of
// something as there was before f, which is from c.
func (r *rules) gaveBack(c *clusterchanges.Change, f *clusterchanges.Field, at time.Time) bool {
	return slices.ContainsFunc(r.all, func(x *clusterchanges.Change) bool {
		if x.Kind != appliedStep || x.Reason == stepUndone || x.ChangeID == c.ChangeID || !x.At.After(c.At) || x.At.After(at) || r.endedBefore(x, at) {
			return false
		}
		return slices.ContainsFunc(x.Fields, func(g clusterchanges.Field) bool {
			return g.Path == f.Path && !lessOf(&clusterchanges.Field{Path: f.Path, Before: f.Before, After: g.After})
		})
	})
}

// refer says which change a cause is about.
func (c *Cause) refer(to *clusterchanges.Change) {
	if to.Kind == appliedStep {
		c.SartorChange = to.ChangeID
	} else {
		c.Change = to.ChangeID
	}
}

func describeStep(c *clusterchanges.Change) string {
	name := c.Object.Kind + " " + c.Object.Name
	switch c.Reason {
	case stepStarted:
		return "Sartor changed the resources of a first pod of " + name + " without Git" + details(c)
	case stepReached:
		return "All pods of " + name + " had the resources that Sartor changed without Git" + details(c)
	case stepUndone:
		return "The change of Sartor to the resources of " + name + " without Git was undone" + details(c)
	}
	return "Sartor changed the resources of " + name + " without Git" + details(c)
}

func timeOf(t *metav1.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.Time
}
