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
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/server/agents"
)

// maxReads is how many logs are read for an alert, so that each has room for some lines.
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
	// again is after how long it is tried again, and within how long after the start.
	again, within time.Duration
}

const soon, patient = time.Hour, latest

var (
	reasonAway = &reason{Unavailable, "the agent of the cluster is not connected to the server that asked it", true, time.Minute, soon}
	reasonOld  = &reason{AgentTooOld, "the agent of the cluster can't read logs", true, 0, 0}
	reasonOff  = &reason{Off, "reading logs is turned off in the agent, for all namespaces or for this one", true, 10 * time.Minute, patient}
	// reasonForbidden is about the Role in the cluster.
	reasonForbidden = &reason{NotAllowed, "the agent has no permission to read logs in this namespace", true, 10 * time.Minute, patient}
	reasonGone      = &reason{Gone, "the pod or the container isn't there any more", false, 0, 0}
	reasonWaiting   = &reason{Ready, "the container hasn't started, so it has no log", false, 10 * time.Minute, patient}
	reasonSlow      = &reason{Unavailable, "Kubernetes didn't send the log in time", false, time.Minute, soon}
	reasonFailed    = &reason{Unavailable, "Kubernetes didn't send the log", false, time.Minute, soon}
	reasonOften     = &reason{Unavailable, "the agent was asked for too many logs in a short time", true, time.Minute, soon}
	reasonStrange   = &reason{NotSupported, "the agent didn't answer with a log", false, 0, 0}
	reasonNoTime    = &reason{Unavailable, "there was no time left", true, time.Minute, soon}
	reasonNoRoom    = &reason{Partial, "that would be too much", false, 0, 0}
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
	// why is set when there was nothing that could be read.
	why      string
	items    []Item
	problems []problem
	more     []string
}

// read asks the agent for the logs of an alert, except for those that are there already.
// An error is one of the database.
func (s *Store) read(ctx context.Context, a Alert, there []Item, background bool) (*result, error) {
	t, why, err := s.targetOf(ctx, a)
	if err != nil || why != "" {
		return &result{why: why}, err
	}
	r := &result{items: slices.Clone(there), more: t.more}
	var asks []name
	for _, pod := range t.pods {
		for _, container := range t.containers {
			// The container before a restart says why it ended.
			asks = append(asks, name{pod, container, true}, name{pod, container, false})
		}
	}
	lines, size := integration.MaxLogLines, integration.MaxLogBytes
	for _, i := range there {
		asks = slices.DeleteFunc(asks, func(n name) bool { return n == i.name() })
		lines, size = lines-len(i.Lines), size-i.size()
	}
	if len(asks) > maxReads {
		for _, n := range asks[maxReads:] {
			r.problems = append(r.problems, problem{n, reasonNoRoom})
		}
		asks = asks[:maxReads]
	}
	query := func(n name, lines, size int) *agentv1.PodLogsQuery {
		return &agentv1.PodLogsQuery{
			Namespace: a.Namespace, Pod: n.pod, Container: n.container, Previous: n.previous,
			Since: timestamppb.New(a.started.Add(-before)), Until: timestamppb.New(a.started.Add(after)),
			MaxLines: int32(max(lines, 1)), MaxBytes: int32(max(size, 1)), //nolint:gosec // They are small.
		}
	}
	slow := ""
	for n, ask := range asks {
		if ask.pod == slow {
			r.problems = append(r.problems, problem{ask, reasonSlow})
			continue
		}
		left := len(asks) - n
		if lines <= 0 || size <= 0 {
			r.problems = append(r.problems, problem{ask, reasonNoRoom})
			continue
		}
		logs, err := s.Agents.PodLogs(ctx, a.Cluster, background, query(ask, lines/left, size/left))
		if err != nil {
			reason := reasonOf(ctx, err)
			if reason == reasonGone && ask.previous {
				continue // It has never been restarted.
			}
			r.problems = append(r.problems, problem{ask, reason})
			if reason.stops {
				for _, n := range asks[n+1:] {
					r.problems = append(r.problems, problem{n, reason})
				}
				break
			}
			if reason == reasonSlow || reason == reasonFailed {
				slow = ask.pod // Its node may be the reason.
			}
			continue
		}
		if ask.previous && len(logs.GetLines()) == 0 {
			continue // It ended before this time.
		}
		i := itemOf(ask, logs, s.now())
		lines, size = lines-len(i.Lines), size-i.size()
		r.items = append(r.items, i)
	}

	// Many containers write little, which leaves room for those that wrote more.
	var cut []int
	for n := len(there); n < len(r.items); n++ {
		if r.items[n].Truncated {
			cut = append(cut, n)
		}
	}
	for n, at := range cut {
		i := &r.items[at]
		moreLines, moreSize := lines/(len(cut)-n), size/(len(cut)-n)
		if moreLines < worthwhile || moreSize < worthwhile*integration.MaxLogLine/10 {
			break
		}
		logs, err := s.Agents.PodLogs(ctx, a.Cluster, background, query(i.name(), len(i.Lines)+moreLines, i.size()+moreSize))
		if err != nil {
			break // What is there is enough.
		}
		longer := itemOf(i.name(), logs, s.now())
		if len(longer.Lines) < len(i.Lines) {
			continue // It has been restarted since.
		}
		lines, size = lines+len(i.Lines)-len(longer.Lines), size+i.size()-longer.size()
		*i = longer
	}
	return r, nil
}

func itemOf(n name, logs *agentv1.PodLogs, now time.Time) Item {
	i := Item{
		Pod: n.pod, Container: n.container, Previous: n.previous, Source: sourceAgent, Lines: []Line{},
		Truncated: logs.GetTruncated(), Redacted: int(logs.GetRedacted()), ReadAt: now,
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

func (i Item) size() (n int) {
	for _, l := range i.Lines {
		n += len(l.Text)
	}
	return n
}

func (n name) String() string {
	if n.previous {
		return n.pod + "/" + n.container + " before its last restart"
	}
	return n.pod + "/" + n.container
}

// outcome says in one status and message what is there and what isn't.
func (r *result) outcome() outcome {
	if r.why != "" {
		return outcome{NotSupported, r.why}
	}
	var parts []string
	var worst *reason
	incomplete := len(r.more) > 0
	names := map[*reason][]string{}
	var order []*reason
	for _, p := range r.problems {
		if names[p.reason] == nil {
			order = append(order, p.reason)
		}
		names[p.reason] = append(names[p.reason], p.String())
		if p.reason != reasonWaiting {
			incomplete = true
		}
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
	var silent []string
	for _, i := range r.items {
		if len(i.Lines) == 0 {
			silent = append(silent, i.name().String())
		}
	}
	if len(silent) > 0 {
		parts = append(parts, "Wrote nothing in this time: "+list(silent))
	}
	o := outcome{Status: Ready, Message: strings.Join(append(parts, r.more...), ". ")}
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
	return slices.Index([]Status{Partial, Ready, Gone, NotSupported, Unavailable, AgentTooOld, NotAllowed, Off}, r.status)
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
	for _, p := range r.problems {
		if p.reason.again > 0 && sinceStart+p.reason.again < p.reason.within && (next == 0 || p.reason.again < next) {
			next = p.reason.again
		}
	}
	return next
}
