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

package record

import (
	"slices"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

const (
	reasonOff         = "off"
	reasonForbidden   = "forbidden"
	reasonWatchFailed = "watchFailed"
	// reasonPending is no gap yet. The server makes it one when the agent stops now.
	reasonPending = "pending"

	// brokenFor is how long a watch can be away before the server is told. Most go on
	// where they ended, and then nothing is missing.
	brokenFor = time.Minute
	// maxGaps is how many are in a batch. There are far fewer kinds.
	maxGaps = 100
)

// gap is a time in which changes of some kinds weren't seen. The server knows it again by
// from, kinds and reason.
type gap struct {
	from   time.Time
	to     time.Time // zero while it goes on
	kinds  []agentv1.ChangeKind
	reason string
	// lost says that a kind had to be listed again, so that something can be missing.
	lost bool
	// told is whether it was in any batch, and sent the number of the message with its
	// end, or 0.
	told bool
	sent uint64
}

func (g *gap) is(kinds []agentv1.ChangeKind, reason string) bool {
	return g.reason == reason && slices.Equal(g.kinds, kinds)
}

// openGaps notes which kinds aren't being watched.
func (r *Recorder) openGaps() {
	if r.since.IsZero() {
		return
	}
	var due []*watched
	for _, w := range r.watches {
		if w.broken.IsZero() || w.gap != nil && w.collector.Status().State != agentv1.CollectorState_COLLECTOR_STATE_NOT_INSTALLED {
			continue
		}
		switch w.collector.Status().State {
		case agentv1.CollectorState_COLLECTOR_STATE_NOT_INSTALLED:
			w.back(true)
			w.listed = true
			continue
		case agentv1.CollectorState_COLLECTOR_STATE_FORBIDDEN:
		default:
			if w.listed && r.now().Sub(w.broken) < brokenFor {
				continue
			}
		}
		due = append(due, w)
	}
	slices.SortFunc(due, func(a, b *watched) int { return a.broken.Compare(b.broken) })
	for _, w := range due {
		reason := reasonWatchFailed
		if w.collector.Status().State == agentv1.CollectorState_COLLECTOR_STATE_FORBIDDEN {
			reason = reasonForbidden
		}
		i := slices.IndexFunc(r.gaps, func(g *gap) bool { return g.to.IsZero() && g.is(w.kinds, reason) && !w.broken.Before(g.from) })
		if i < 0 {
			i = len(r.gaps)
			r.gaps = append(r.gaps, &gap{from: w.broken, kinds: w.kinds, reason: reason})
		}
		w.gap = r.gaps[i]
	}
}

// back ends the gap of a watch that works again. lost says that it didn't go on where it
// ended.
func (w *watched) back(lost bool) {
	from, g := w.broken, w.gap
	w.broken, w.gap = time.Time{}, nil
	if from.IsZero() || w.r.since.IsZero() {
		return
	}
	now := w.r.now().Truncate(time.Millisecond).Add(time.Millisecond)
	if g == nil {
		if !lost {
			return
		}
		// Kinds of an API server that restarts all end at about the same time.
		for _, g := range w.r.gaps {
			if !g.told && !g.to.IsZero() && g.is(w.kinds, reasonWatchFailed) && !from.After(g.to) {
				if from.Before(g.from) {
					g.from = from
				}
				g.to = now
				return
			}
		}
		w.r.gaps = append(w.r.gaps, &gap{from: from, to: now, kinds: w.kinds, reason: reasonWatchFailed, lost: true})
		return
	}
	g.lost = g.lost || lost
	if slices.ContainsFunc(w.r.watches, func(o *watched) bool { return o.gap == g }) {
		return
	}
	// One that ends where it began takes back what the server was told.
	if g.to = g.from; g.lost {
		g.to = now
	} else if !g.told {
		w.r.gaps = slices.DeleteFunc(w.r.gaps, func(o *gap) bool { return o == g })
	}
}

// takeGaps returns those for the next message, and whether the server doesn't
// know one of them yet.
func (r *Recorder) takeGaps() (out []*agentv1.RecordingGap, news bool) {
	r.openGaps()
	for _, g := range r.gaps[:min(len(r.gaps), maxGaps)] {
		m := &agentv1.RecordingGap{From: timestamppb.New(g.from), Kinds: g.kinds, Reason: g.reason}
		news = news || !g.told
		if !g.to.IsZero() {
			m.To = timestamppb.New(g.to)
			news = news || g.sent == 0
		}
		out = append(out, m)
	}
	return out, news
}

// pending says since when the server doesn't have all changes that were recorded, or returns
// nil when it has them with this batch. Those that Backfill found are found again.
func (r *Recorder) pending() *agentv1.RecordingGap {
	var from time.Time
	var kinds []agentv1.ChangeKind
	note := func(c *agentv1.RecordedChange, at time.Time) {
		if from.IsZero() || at.Before(from) {
			from = at
		}
		if !slices.Contains(kinds, c.GetKind()) {
			kinds = append(kinds, c.GetKind())
		}
	}
	for _, w := range r.repeats {
		if w.change != nil {
			note(w.change, w.since)
		}
	}
	for _, e := range r.buffer.changes {
		if e.sent == 0 && !e.change.GetBackfilled() {
			note(e.change, e.change.GetAt().AsTime())
		}
	}
	if kinds == nil {
		return nil
	}
	slices.Sort(kinds)
	return &agentv1.RecordingGap{From: timestamppb.New(from), Kinds: kinds, Reason: reasonPending}
}

func (r *Recorder) sentGaps(number uint64) {
	for _, g := range r.gaps[:min(len(r.gaps), maxGaps)] {
		g.told = true
		if !g.to.IsZero() && g.sent == 0 {
			g.sent = number
		}
	}
}

// confirmGaps forgets those of which the server has the end.
func (r *Recorder) confirmGaps(number uint64) {
	r.gaps = slices.DeleteFunc(r.gaps, func(g *gap) bool { return g.sent != 0 && g.sent <= number })
}
