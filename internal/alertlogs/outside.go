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

package alertlogs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/service"
)

const (
	// settled is how long after the start of an alert services have the lines from before it,
	// most likely. What was read earlier is read once more.
	settled = 2 * time.Minute
	// seldom is how long it takes until services are asked again for what they didn't have.
	// Some only allow so many questions in an hour.
	seldom = 10 * time.Minute

	// anyContainer is the name for all containers of a pod, when none is known.
	anyContainer = ""
	// unnamed is the container of lines that don't say it.
	unnamed = "(unknown)"
)

// outside is what services for logs said the last time, so that a try for something else
// doesn't ask them all again.
type outside struct {
	// Next is when they can be asked again. It is zero if that won't help.
	Next time.Time `json:"next,omitzero"`
	// Asked are the logs that none of them had.
	Asked []storedName `json:"asked,omitempty"`
	Notes []string     `json:"notes,omitempty"`
}

// source is a service for logs.
type source struct {
	integration.LogReader

	id, name string
}

// sources returns the services for logs, in the order in which they are asked.
func (s *Store) sources() (out []source) {
	for _, c := range s.Integrations.All() {
		if r, ok := c.Instance.(integration.LogReader); ok {
			out = append(out, source{r, c.Descriptor.ID, c.Descriptor.Name})
		}
	}
	return out
}

// unread returns why the agent of the cluster can't be asked for any log, or nil. One that
// is only away for a moment can.
func (s *Store) unread(a Alert) *reason {
	switch {
	case !a.agent || s.Agents == nil:
		return reasonNoAgent
	case !a.seen:
		return reasonNever
	case !a.capable:
		return reasonOld
	case a.lost:
		return reasonLost
	}
	return nil
}

// askOutside asks the services for the logs that the agent can't read. The first one with
// lines counts.
func (r *reading) askOutside(ctx context.Context, sources []source, last outside) {
	if len(sources) == 0 {
		return
	}
	now := r.now()
	since := now.Sub(r.a.started)
	o := &outsiders{reading: r, sources: sources, down: map[string]bool{}, lacks: map[string][]string{}}
	// What was read too early also waits until the services can be asked again. Without a time
	// for that, it was tried already, and trying again won't help.
	early := slices.ContainsFunc(r.there, r.early)
	due := !last.Next.IsZero() && !now.Before(last.Next)
	if early && due {
		o.again(ctx)
	}

	var open, known []name
	for _, p := range r.problems {
		switch {
		case !p.reason.outside || p.previous && slices.ContainsFunc(r.problems, func(other problem) bool {
			return other.name == name{p.pod, p.container, false}
		}):
			// The log before a restart comes with the current one.
		case r.find(name{p.pod, p.container, false}) >= 0:
			// Only an agent knows where the log before a restart ended.
		case slices.Contains(last.Asked, p.stored()) && (last.Next.IsZero() || now.Before(last.Next)):
			known = append(known, p.name)
		default:
			open = append(open, p.name)
		}
	}
	found := map[name]bool{}
	for i, n := range open {
		if found[n] = o.ask(ctx, n, len(open)-i); !found[n] {
			r.outside.Asked = append(r.outside.Asked, n.stored())
		}
	}
	r.problems = slices.DeleteFunc(r.problems, func(p problem) bool { return found[name{p.pod, p.container, false}] })

	if len(known) > 0 || early && !due {
		r.outside = outside{Next: last.Next, Asked: append(last.Asked, r.outside.Asked...), Notes: last.Notes}
		if !last.Next.IsZero() {
			r.sooner(last.Next.Sub(now))
		}
	}
	for _, note := range o.said() {
		if !slices.Contains(r.outside.Notes, note) {
			r.outside.Notes = append(r.outside.Notes, note)
		}
	}
	if len(o.lacks) > 0 && since+seldom < soon {
		r.sooner(seldom)
	}
	if since < settled && (len(o.lacks) > 0 || slices.ContainsFunc(r.items, r.early)) {
		r.sooner(settled - since)
	}
	if r.later > 0 {
		r.outside.Next = now.Add(r.later)
	}
}

// early reports whether a service may have had only a part of a log when it was read.
func (r *reading) early(i Item) bool {
	return i.Source != sourceAgent && i.ReadAt.Before(r.a.started.Add(settled))
}

func (r *result) sooner(after time.Duration) {
	if r.later == 0 || after < r.later {
		r.later = after
	}
}

// outsiders is the state of askOutside.
type outsiders struct {
	*reading

	sources []source
	// down are the services that aren't asked for anything else.
	down map[string]bool
	// lacks are the logs that a service doesn't have, and no other one either, by its name.
	lacks map[string][]string
	notes []string
}

func (o *outsiders) note(text string) {
	if !slices.Contains(o.notes, text) {
		o.notes = append(o.notes, text)
	}
}

// said returns what people should know of the services.
func (o *outsiders) said() []string {
	notes := o.notes
	for _, n := range slices.Sorted(maps.Keys(o.lacks)) {
		notes = append(notes, n+" has no lines of "+list(o.lacks[n]))
	}
	return notes
}

// again reads the logs once more that were read too early. No line of them is lost.
func (o *outsiders) again(ctx context.Context) {
	if o.now().Sub(o.a.started) < settled {
		return
	}
	var early []Item
	for _, i := range o.there {
		if o.early(i) {
			early = append(early, i)
		}
	}
	for n, i := range early {
		at := slices.IndexFunc(o.sources, func(s source) bool { return s.id == i.Source })
		container := i.Container
		if container == unnamed {
			container = anyContainer
		}
		if at < 0 || o.down[i.Source] {
			continue
		}
		lines, size := o.lines/(len(early)-n)+len(i.Lines), o.size/(len(early)-n)+i.size()
		items, err := o.read(ctx, o.sources[at], name{i.Pod, container, false}, lines, size)
		if err != nil {
			o.failed(ctx, o.sources[at], err)
			continue
		}
		for _, newer := range items {
			if newer.name() != i.name() || len(newer.Lines) == 0 {
				continue
			}
			merged, left := newer.after(i, lines, size)
			if left {
				o.note("There was no room for all lines of " + i.name().String() + " that came later")
			}
			o.drop(i.name())
			o.add(merged)
		}
	}
}

// ask asks one service after the other for a log, with a part of the room, and reports
// whether one has it.
func (o *outsiders) ask(ctx context.Context, n name, parts int) (has bool) {
	n.previous = false
	var lack []string
	defer func() {
		if has {
			return
		}
		for _, s := range lack {
			o.lacks[s] = append(o.lacks[s], n.String())
		}
	}()
	for at, s := range o.sources {
		if o.down[s.id] {
			continue
		}
		if o.lines <= 0 || o.size <= 0 || len(o.items) >= maxReads {
			return false
		}
		limited, cancel := ctx, context.CancelFunc(func() {})
		if end, ok := ctx.Deadline(); ok {
			limited, cancel = context.WithTimeout(ctx, time.Until(end)/time.Duration(len(o.sources)-at))
		}
		lines, size := o.lines/parts, o.size/parts
		if o.background && o.now().Sub(o.a.started) < settled {
			// The rest is for the lines that come later.
			lines, size = lines*3/4, size*3/4
		}
		items, err := o.read(limited, s, n, lines, size)
		cancel()
		switch {
		case err != nil:
			o.failed(ctx, s, err)
			continue
		case len(items) == 0:
			lack = append(lack, s.name)
			continue
		}
		for _, i := range items {
			o.add(i)
		}
		return true
	}
	return false
}

// failed remembers an error, and when trying again can help. Providers don't quote anything
// in their errors that is secret or from a log.
func (o *outsiders) failed(ctx context.Context, s source, err error) {
	after, within := seldom, patient
	switch integration.CodeOf(err) {
	case integration.CodeUnavailable:
		after, within = time.Minute, soon
		o.down[s.id] = true
	case integration.CodeUnauthorized, integration.CodeRateLimited:
		o.down[s.id] = true
	}
	if ctx.Err() != nil {
		err = errors.New("there was no time left")
	}
	o.note(s.name + " could not be asked: " + service.WithoutCredentials(err.Error()))
	if since := o.now().Sub(o.a.started); since+after < within {
		o.sooner(after)
	}
}

func (o *outsiders) add(i Item) {
	if o.find(i.name()) >= 0 || len(o.items) >= maxReads {
		return
	}
	o.items = append(o.items, i)
	o.lines, o.size = o.lines-len(i.Lines), o.size-i.size()
}

// read asks a service for the log of a container, or those of all in the pod, which
// together have no more than these lines and bytes.
func (o *outsiders) read(ctx context.Context, s source, n name, lines, size int) ([]Item, error) {
	got, err := o.logs(ctx, s, n, lines, size)
	if err != nil {
		return nil, err
	}
	items := o.itemsOf(got, n, s)
	if n.container == anyContainer && got.Truncated {
		o.note(fmt.Sprintf("The containers of %s aren't known, and %s has more lines than were read, so one that writes little can be missing", n.pod, s.name))
	}
	if len(items) < 2 {
		return items, nil
	}
	// One that writes a lot would leave no room for the others, and how many values were
	// removed is only known for all of them together.
	left, room, space := got.Redacted, max(lines, 1), max(size, 1)
	share, part := max(room/len(items), 1), max(space/len(items), 1)
	for at := range items {
		if items[at].Container == unnamed {
			continue
		}
		one := name{n.pod, items[at].Container, false}
		if got, err = o.logs(ctx, s, one, share, part); err != nil {
			return nil, err
		}
		if again := o.itemsOf(got, one, s); len(again) > 0 {
			items[at] = again[0]
		}
		items[at] = items[at].newest(min(share, room), min(part, space))
		left, room, space = left-items[at].Redacted, room-len(items[at].Lines), space-items[at].size()
	}
	if at := slices.IndexFunc(items, func(i Item) bool { return i.Container == unnamed }); at >= 0 {
		items[at].Redacted = max(left, 0)
		items[at] = items[at].newest(room, space)
	}
	all := len(items)
	if items = slices.DeleteFunc(items, func(i Item) bool { return len(i.Lines) == 0 }); len(items) < all {
		o.note("There was no room for all containers of " + n.pod)
	}
	return items, nil
}

func (o *outsiders) logs(ctx context.Context, s source, n name, lines, size int) (integration.LogResult, error) {
	got, err := s.Logs(ctx, integration.LogQuery{
		Cluster: o.a.Cluster, Namespace: o.a.Namespace, Pods: []string{n.pod}, Container: n.container,
		From: o.a.started.Add(-before), To: o.a.started.Add(after), MaxLines: max(lines, 1), MaxBytes: max(size, 1),
	})
	if err == nil && len(got.Lines) == 0 && got.Truncated {
		err = fmt.Errorf("%w: there is no room for its lines", integration.ErrRejected)
	}
	return got, err
}

// itemsOf returns the lines of each container.
func (o *outsiders) itemsOf(got integration.LogResult, n name, s source) (items []Item) {
	for _, l := range got.Lines {
		container := cmp.Or(n.container, l.Container, unnamed)
		at := slices.IndexFunc(items, func(i Item) bool { return i.Container == container })
		if at < 0 {
			if at = len(items); at == maxContainers {
				o.note(fmt.Sprintf("%s has lines of more than %d containers of %s", s.name, maxContainers, n.pod))
				continue
			}
			items = append(items, Item{Pod: n.pod, Container: container, Source: s.id, Truncated: got.Truncated, Redacted: got.Redacted, ReadAt: o.now()})
		}
		line := Line{Text: l.Text}
		if !l.Time.IsZero() {
			line.Time = new(l.Time.UTC())
		}
		items[at].Lines = append(items[at].Lines, line)
	}
	return items
}
