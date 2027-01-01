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
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/podlogs"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/server/agents"
)

// maxReads is how many logs are read for an alert, so that each has room for some lines. It
// is also how many there can be after several tries.
const maxReads = 12

// worthwhile is how many more lines are worth asking again.
const worthwhile = 10

// maxNames is how many containers a message names.
const maxNames = 5

// reason is why a log could not be read, in words of the server. What an agent says could
// have anything in it.
type reason struct {
	status Status
	text   string
	// stops is true when the other logs of the alert can't be read either.
	stops bool
	// outside is true when a service for logs may be asked instead. It isn't for what the
	// agent can most likely read a moment later.
	outside bool
	// again is after how long it is tried again, and within how long after the start.
	again, within time.Duration
}

const soon, patient = time.Hour, latest

// often is how long after the start deleted pods are asked for every minute. Then it is how
// long it takes until the next time.
const often = 10 * time.Minute

var (
	reasonAway = &reason{status: Unavailable, text: "the agent of the cluster is not connected to the server that asked it", stops: true, again: time.Minute, within: soon}
	reasonOld  = &reason{status: AgentTooOld, text: "the agent of the cluster can't read logs", stops: true, outside: true}
	reasonOff  = &reason{status: Off, text: "reading logs is turned off in the agent, for all namespaces or for this one", stops: true, outside: true, again: 10 * time.Minute, within: patient}
	// reasonForbidden is about the Role in the cluster.
	reasonForbidden = &reason{status: NotAllowed, text: "the agent has no permission to read logs in this namespace", stops: true, outside: true, again: 10 * time.Minute, within: patient}
	reasonGone      = &reason{status: Gone, text: "the pod or the container isn't there any more", outside: true}
	reasonWaiting   = &reason{status: Partial, text: "the container hasn't started, so it has no log", again: 10 * time.Minute, within: patient}
	reasonSlow      = &reason{status: Unavailable, text: "Kubernetes didn't send the log in time", again: time.Minute, within: soon}
	reasonFailed    = &reason{status: Unavailable, text: "Kubernetes didn't send the log", again: time.Minute, within: soon}
	reasonOften     = &reason{status: Unavailable, text: "the agent was asked for too many logs in a short time", stops: true, again: time.Minute, within: soon}
	reasonStrange   = &reason{status: NotSupported, text: "the agent didn't answer with a log"}
	reasonNoTime    = &reason{status: Unavailable, text: "there was no time left", stops: true, again: time.Minute, within: soon}
	// reasonUnknown is for a workload whose pods or containers aren't known. Those of a new one
	// are a moment later. result.why has the text.
	reasonUnknown = &reason{status: NotSupported, again: time.Minute, within: soon}
	reasonNoRoom  = &reason{status: Partial, text: "that would be too much"}

	// These are for a cluster whose agent isn't asked at all.
	reasonNoAgent = &reason{status: NotSupported, text: "there is no agent in this cluster", stops: true, outside: true}
	reasonNever   = &reason{status: Unavailable, text: "the agent of the cluster hasn't connected yet", stops: true, outside: true, again: 10 * time.Minute, within: patient}
	reasonLost    = &reason{status: Unavailable, text: "the agent of the cluster is not connected", stops: true, outside: true, again: 10 * time.Minute, within: patient}
)

func reasonOf(ctx context.Context, err error) *reason {
	var refused *agents.QueryError
	switch {
	case ctx.Err() != nil:
		return reasonNoTime
	case errors.Is(err, agents.ErrNotConnected):
		return reasonAway
	case errors.Is(err, agents.ErrNoCapability):
		return reasonOld
	case !errors.As(err, &refused):
		return reasonStrange
	}
	switch refused.Reason {
	case agentv1.QueryError_QUERY_ERROR_DISABLED:
		return reasonOff
	case agentv1.QueryError_QUERY_ERROR_FORBIDDEN:
		return reasonForbidden
	case agentv1.QueryError_QUERY_ERROR_NOT_FOUND:
		if refused.Message == agentlink.PodLogsNotStarted {
			return reasonWaiting
		}
		return reasonGone
	case agentv1.QueryError_QUERY_ERROR_TIMEOUT:
		return reasonSlow
	case agentv1.QueryError_QUERY_ERROR_TOO_MANY:
		return reasonOften
	case agentv1.QueryError_QUERY_ERROR_UNREACHABLE:
		return reasonFailed
	}
	return reasonStrange
}

// problem is a log that is missing.
type problem struct {
	name

	reason *reason
}

// result is what was read for an alert.
type result struct {
	// why is set when there was nothing that could be asked for.
	why string
	// recorded is that of the target.
	recorded bool
	items    []Item
	problems []problem
	more     []string
	// waiting are containers that haven't been started again.
	waiting []string
	outside outside
	// later is after how long the services for logs are asked again, or 0.
	later time.Duration
}

// read asks the agent for the logs of an alert, except for those that are there already, and
// services for logs for what it can't read. An error is one of the database.
func (s *Store) read(ctx context.Context, a Alert, there []Item, last outside, background bool) (*result, error) {
	t, why, err := s.targetOf(ctx, a)
	sources := s.sources()
	var unread *reason
	if len(sources) > 0 {
		unread = s.unread(a)
	}
	if err != nil || why != "" && (unread == nil || len(t.pods) == 0) {
		return &result{why: why, items: there}, err
	}
	if why != "" {
		t.containers = []string{anyContainer}
	}
	r := &reading{
		Store: s, a: a, background: background, result: &result{items: slices.Clone(there), more: t.more, recorded: t.recorded},
		there: there, lines: integration.MaxLogLines, size: integration.MaxLogBytes, fresh: map[name]bool{},
	}
	for _, i := range there {
		r.lines, r.size = r.lines-len(i.Lines), r.size-i.size()
	}
	r.askAgent(ctx, r.plan(t, unread), t.recorded)
	r.extend(ctx)
	r.askOutside(ctx, sources, last)
	slices.SortStableFunc(r.items, func(a, b Item) int {
		order := cmp.Or(strings.Compare(a.Pod, b.Pod), strings.Compare(a.Container, b.Container))
		switch {
		case order != 0 || a.Previous == b.Previous:
			return order
		case a.Previous:
			return -1
		}
		return 1
	})
	return r.result, nil
}

// reading is the state of read.
type reading struct {
	*Store
	*result

	a          Alert
	background bool
	// there are the logs of earlier tries. No line of them is lost.
	there []Item
	// lines and size are what there is room for.
	lines, size int
	// fresh are the logs that were read now.
	fresh map[name]bool
}

// plan returns the logs that the agent is asked for. unread is why it can't be, or nil.
func (r *reading) plan(t target, unread *reason) (asks []name) {
	// Those that are there count, also when the alert is about other pods now.
	pods := map[string]bool{}
	for _, i := range r.there {
		pods[i.Pod] = true
	}
	for _, pod := range t.pods {
		if !pods[pod] && len(pods) >= maxPods {
			for _, container := range t.containers {
				r.problems = append(r.problems, problem{name{pod, container, false}, reasonNoRoom})
			}
			continue
		}
		pods[pod] = true
		for _, container := range t.containers {
			// The container before a restart says why it ended. It is read last, because the
			// log of one that restarts in between is then seen in both.
			current, previous := name{pod, container, false}, name{pod, container, true}
			switch {
			case slices.ContainsFunc(r.there, func(i Item) bool {
				return i.Source != sourceAgent && i.Pod == pod && (container == anyContainer || i.Container == container)
			}):
				// It has all runs of the container.
			case unread != nil:
				if r.find(current) < 0 {
					r.problems = append(r.problems, problem{current, unread})
				}
			case r.find(current) < 0:
				// If the previous one is there, it can be from before another restart.
				asks = append(asks, current, previous)
			case r.find(previous) < 0:
				asks = append(asks, previous)
			}
		}
	}
	if len(asks) > maxReads {
		for _, n := range asks[maxReads:] {
			r.problems = append(r.problems, problem{n, reasonNoRoom})
		}
		asks = asks[:maxReads]
	}
	return asks
}

// askAgent asks the agent for logs. recorded tells whether it reports pods as they come and go.
func (r *reading) askAgent(ctx context.Context, asks []name, recorded bool) {
	slow := map[string]*reason{}
	gone := map[name]bool{}
	for n, ask := range asks {
		if ask.previous && gone[name{ask.pod, ask.container, false}] {
			continue // Deleted pods are asked for again and again, so once has to do.
		}
		if reason := slow[ask.pod]; reason != nil {
			r.problems = append(r.problems, problem{ask, reason})
			continue
		}
		if len(r.items) >= maxReads && r.find(ask) < 0 {
			r.problems = append(r.problems, problem{ask, reasonNoRoom})
			continue
		}
		reason := r.ask(ctx, ask, len(asks)-n)
		if reason != nil && reason.stops {
			for _, n := range asks[n+1:] {
				r.problems = append(r.problems, problem{n, reason})
			}
			break
		}
		gone[ask] = recorded && reason == reasonGone
		if reason == reasonSlow || reason == reasonFailed {
			slow[ask.pod] = reason // Its node may be the reason.
		}
	}
}

func (r *reading) find(n name) int {
	return slices.IndexFunc(r.items, func(i Item) bool { return i.name() == n })
}

func (r *reading) logs(ctx context.Context, n name, lines, size int) (Item, error) {
	logs, err := r.Agents.PodLogs(ctx, r.a.Cluster, r.background, &agentv1.PodLogsQuery{
		Namespace: r.a.Namespace, Pod: n.pod, Container: n.container, Previous: n.previous,
		Since: timestamppb.New(r.a.started.Add(-before)), Until: timestamppb.New(r.a.started.Add(after)),
		Start:    timestamppb.New(r.a.started),
		MaxLines: int32(max(lines, 1)), MaxBytes: int32(max(size, 1)), //nolint:gosec // They are small.
	})
	if err != nil {
		return Item{}, err
	}
	return itemOf(n, logs, r.now()), nil
}

func (r *reading) keep(i Item) {
	if at := slices.IndexFunc(r.there, func(t Item) bool { return t.name() == i.name() }); at >= 0 {
		i = i.with(r.there[at])
	}
	r.drop(i.name())
	r.items = append(r.items, i)
	r.fresh[i.name()] = true
	r.lines, r.size = r.lines-len(i.Lines), r.size-i.size()
}

func (r *reading) drop(n name) {
	if at := r.find(n); at >= 0 {
		r.lines, r.size = r.lines+len(r.items[at].Lines), r.size+r.items[at].size()
		r.items = slices.Delete(r.items, at, at+1)
	}
}

// ask reads a log, with a part of the room, and returns why it couldn't. One that is there
// already stays then.
func (r *reading) ask(ctx context.Context, n name, parts int) *reason {
	fail := func(n name, reason *reason) *reason {
		r.problems = append(r.problems, problem{n, reason})
		return reason
	}
	if r.lines <= 0 || r.size <= 0 {
		return fail(n, reasonNoRoom)
	}
	i, err := r.logs(ctx, n, r.lines/parts, r.size/parts)
	if err != nil {
		reason := reasonOf(ctx, err)
		if reason == reasonGone && n.previous {
			return nil // It has never been restarted.
		}
		return fail(n, reason)
	}
	if !n.previous {
		r.keep(i)
		return nil
	}
	if len(i.Lines) == 0 && !i.BeforeStart {
		return nil // It ended before this time.
	}
	r.keep(i)

	current := name{n.pod, n.container, false}
	at := r.find(current)
	if at < 0 || !r.items[at].sameRun(i) {
		return nil
	}
	// It has been restarted since it was read, or waits for that. Then Kubernetes returns the
	// same log for both.
	waits := r.fresh[current] && r.items[at].last().Equal(i.last())
	if !r.fresh[current] {
		r.keep(i.with(r.items[at]))
		r.there = slices.DeleteFunc(slices.Clone(r.there), func(t Item) bool { return t.name() == current })
	}
	r.drop(current)
	if !waits {
		if r.lines <= 0 || r.size <= 0 {
			return fail(current, reasonNoRoom)
		}
		again, err := r.logs(ctx, current, r.lines/parts, r.size/parts)
		if err != nil {
			return fail(current, reasonOf(ctx, err))
		}
		if waits = again.sameRun(i); !waits {
			r.keep(again)
		}
	}
	if waits {
		r.waiting = append(r.waiting, current.String())
	}
	return nil
}

// extend reads more of logs that were cut. Many containers write little, which leaves room
// for those that wrote more.
func (r *reading) extend(ctx context.Context) {
	var cut []int
	for n, i := range r.items {
		if i.Truncated && !i.BeforeStart && r.fresh[i.name()] {
			cut = append(cut, n)
		}
	}
	for n, at := range cut {
		i := &r.items[at]
		moreLines, moreSize := r.lines/(len(cut)-n), r.size/(len(cut)-n)
		if moreLines < worthwhile || moreSize < worthwhile*integration.MaxLogLine/10 {
			break
		}
		longer, err := r.logs(ctx, i.name(), len(i.Lines)+moreLines, i.size()+moreSize)
		if err != nil {
			break // What is there is enough.
		}
		if len(longer.Lines) < len(i.Lines) || longer.first().After(i.first()) || longer.BeforeStart {
			continue // It has been restarted since, or couldn't be read as far.
		}
		r.lines, r.size = r.lines+len(i.Lines)-len(longer.Lines), r.size+i.size()-longer.size()
		*i = longer
	}
}

func itemOf(n name, logs *agentv1.PodLogs, now time.Time) Item {
	i := Item{
		Pod: n.pod, Container: n.container, Previous: n.previous, Source: sourceAgent, Lines: []Line{},
		Truncated: logs.GetTruncated(), Redacted: int(logs.GetRedacted()), BeforeStart: logs.GetBeforeStart(), ReadAt: now,
	}
	for _, l := range logs.GetLines() {
		line := Line{Text: l.GetText()}
		if l.GetTime().IsValid() {
			line.Time = new(l.GetTime().AsTime())
		}
		i.Lines = append(i.Lines, line)
	}
	return i
}

// with adds the lines of an earlier read that are from before or after those of i.
func (i Item) with(earlier Item) Item {
	if len(i.Lines) == 0 {
		earlier.Previous = i.Previous
		return earlier
	}
	var older, newer []Line
	for _, l := range earlier.Lines {
		switch {
		case l.Time == nil:
		case l.Time.Before(i.first()):
			older = append(older, l)
		case l.Time.After(i.last()):
			newer = append(newer, l)
		}
	}
	if len(older)+len(newer) > 0 {
		i.Lines = slices.Concat(older, i.Lines, newer)
		i.Truncated, i.BeforeStart = i.Truncated || earlier.Truncated, i.BeforeStart && earlier.BeforeStart
		i.Redacted = max(i.Redacted, earlier.Redacted)
	}
	return i
}

// after returns the lines of i and of an earlier read, in this room. Those of the earlier one
// come first, and then the newest. left is true if there was no room for others. What both
// have is as in i, which knows better what is part of a secret.
func (i Item) after(earlier Item, lines, size int) (out Item, left bool) {
	// wanted are the lines of i that were there already, whatever they look like now.
	wanted := make([]bool, len(i.Lines))
	find := func(l Line, is func(Line) bool) bool {
		at := slices.IndexFunc(i.Lines, func(n Line) bool { return n.at().Equal(l.at()) })
		for ; at >= 0 && at < len(i.Lines) && i.Lines[at].at().Equal(l.at()); at++ {
			if !wanted[at] && is(i.Lines[at]) {
				wanted[at] = true
				return true
			}
		}
		return false
	}
	gone := slices.DeleteFunc(slices.Clone(earlier.Lines), func(l Line) bool {
		return find(l, func(n Line) bool { return n.Text == l.Text })
	})
	gone = slices.DeleteFunc(gone, func(l Line) bool {
		return find(l, func(n Line) bool { return podlogs.IsNote(n.Text) || podlogs.IsNote(l.Text) })
	})
	if podlogs.InKey(i.Lines[0].Text) {
		// What was read before can be the beginning of that key.
		left, gone = len(gone) > 0, nil
	}
	out = i
	out.Lines = gone
	room, space := lines-len(gone), size-out.size()
	for n, l := range i.Lines {
		if wanted[n] {
			room, space = room-1, space-len(l.Text)
		}
	}
	for n, l := range slices.Backward(i.Lines) {
		if wanted[n] {
			continue
		}
		if room < 1 || space < len(l.Text) {
			left = true
			break
		}
		wanted[n] = true
		room, space = room-1, space-len(l.Text)
	}
	for n, l := range i.Lines {
		if wanted[n] {
			out.Lines = append(out.Lines, l)
		}
	}
	slices.SortStableFunc(out.Lines, func(a, b Line) int { return a.at().Compare(b.at()) })
	out.Redacted, out.Truncated = max(i.Redacted, earlier.Redacted), i.Truncated || left
	// What is there instead of a line can be longer than it was.
	return out.newest(lines, size), left
}

// at is the time of a line, or zero.
func (l Line) at() (at time.Time) {
	if l.Time != nil {
		at = *l.Time
	}
	return at
}

// newest returns i with only its last lines that fit.
func (i Item) newest(lines, size int) Item {
	first := len(i.Lines)
	for first > 0 && len(i.Lines)-first < lines && size >= len(i.Lines[first-1].Text) {
		first--
		size -= len(i.Lines[first].Text)
	}
	if first > 0 {
		i.Lines, i.Truncated = slices.Clone(i.Lines[first:]), true
	}
	return i
}

// sameRun reports whether i, which was read as the current log of a container, is of the
// same run as its previous one: it began before that ended.
func (i Item) sameRun(previous Item) bool {
	return len(i.Lines) > 0 && len(previous.Lines) > 0 && !i.first().After(previous.last())
}

// first and last are the times of the first and the last line, or zero.
func (i Item) first() time.Time { return i.timeOf(0) }
func (i Item) last() time.Time  { return i.timeOf(len(i.Lines) - 1) }

func (i Item) timeOf(line int) (at time.Time) {
	if line >= 0 && line < len(i.Lines) && i.Lines[line].Time != nil {
		at = *i.Lines[line].Time
	}
	return at
}

func (i Item) size() (n int) {
	for _, l := range i.Lines {
		n += len(l.Text)
	}
	return n
}

func (n name) String() string {
	if n.container == anyContainer {
		return n.pod
	}
	if n.previous {
		return n.pod + "/" + n.container + " before its last restart"
	}
	return n.pod + "/" + n.container
}

// outcome says in one status and message what is there and what isn't.
func (r *result) outcome() outcome {
	if r.why != "" && len(r.items) == 0 {
		return outcome{Status: reasonUnknown.status, Message: r.why}
	}
	var parts []string
	if r.why != "" {
		parts = append(parts, r.why)
	}
	var worst *reason
	incomplete := r.why != "" || len(r.more) > 0 || len(r.problems) > 0
	names := map[*reason][]string{}
	var order []*reason
	for _, p := range r.problems {
		if names[p.reason] == nil {
			order = append(order, p.reason)
		}
		names[p.reason] = append(names[p.reason], p.String())
		if worst == nil || rank(p.reason) > rank(worst) {
			worst = p.reason
		}
	}
	for _, reason := range order {
		if reason.stops && len(r.items) == 0 && len(order) == 1 {
			parts = append(parts, sentence(reason.text)) // It is the same for all.
			continue
		}
		parts = append(parts, fmt.Sprintf("Not read: %s. The reason: %s", list(names[reason]), reason.text))
	}
	var silent, early []string
	var beforeStart, items []storedName
	for _, i := range r.items {
		items = append(items, i.name().stored())
		switch {
		case i.BeforeStart:
			early, beforeStart = append(early, i.name().String()), append(beforeStart, i.name().stored())
		case len(i.Lines) == 0:
			silent = append(silent, i.name().String())
		}
	}
	parts = append(parts, r.outside.Notes...)
	if len(early) > 0 {
		incomplete = true
		parts = append(parts, "Too much in the log to read up to the start of the alert, so all lines are from before it: "+list(early))
	}
	if len(silent) > 0 {
		parts = append(parts, "Wrote nothing in this time: "+list(silent))
	}
	if len(r.waiting) > 0 {
		parts = append(parts, "Not started again after its last restart: "+list(r.waiting))
	}
	o := outcome{Status: Ready, Message: strings.Join(append(parts, r.more...), ". "), BeforeStart: beforeStart, Items: items, Outside: r.outside}
	switch {
	case len(r.items) == 0 && worst != nil:
		o.Status = worst.status
	case incomplete:
		o.Status = Partial
	}
	return o
}

// rank says which reason counts when nothing was read. One that somebody can do something
// about is more important than that a pod is gone.
func rank(r *reason) int {
	return slices.Index([]Status{Partial, Gone, NotSupported, Unavailable, AgentTooOld, NotAllowed, Off}, r.status)
}

func sentence(text string) string { return strings.ToUpper(text[:1]) + text[1:] }

func list(names []string) string {
	if n := len(names) - maxNames; n > 0 {
		return strings.Join(names[:maxNames], ", ") + fmt.Sprintf(" and %d more", n)
	}
	return strings.Join(names, ", ")
}

// again returns after how long it can make sense to try again, or 0.
func (r *result) again(sinceStart time.Duration) (next time.Duration) {
	problems := r.problems
	gone := func(p problem) bool { return p.reason == reasonGone }
	if r.why != "" || r.recorded && len(r.items) == 0 && slices.ContainsFunc(problems, gone) {
		// The agent can know a deleted pod, and a moment later the one that came after it.
		unknown := *reasonUnknown
		if r.why == "" && sinceStart > often {
			unknown.again = often // Each try asks the agent, which allows only so many reads.
		}
		problems = append(slices.Clone(problems), problem{reason: &unknown})
	}
	for _, p := range problems {
		if p.reason.again > 0 && sinceStart+p.reason.again < p.reason.within && (next == 0 || p.reason.again < next) {
			next = p.reason.again
		}
	}
	if r.later > 0 && (next == 0 || r.later < next) {
		next = r.later
	}
	return next
}
