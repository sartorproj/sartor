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

package podlogs

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/redact"
)

const (
	// MaxWhole is the longest line that Clean always shows.
	MaxWhole = maxWhole
	// Before is how many lines before the wanted ones Clean should get. They can begin a
	// secret that ends in the wanted ones.
	Before = 20
)

// Record is a line of a container that a service for logs has.
type Record struct {
	At             time.Time
	Pod, Container string
	// Text is the whole line. If that is longer than MaxWhole, the end of it is enough, and
	// the line isn't shown then.
	Text string
	// Size is how long the whole line is.
	Size int
}

// maxApart is how many lines can be between two parts of a private key.
const maxApart = 10

const leftOutTogether = "[A line was left out, because it has the same time as a part of a secret]"

// together adds the lines of one time. A service may not know in which order they were
// written, so if a part of a secret is among them, any of them can be another part.
func (t *tail) together(records []Record, group, places []int) {
	const (
		ordinary = iota
		keyBegins
		keyEnds
		named
	)
	inKey := t.before.inKey
	secret := inKey || t.before.follows != redact.FollowsNothing
	kinds := map[int]int{}
	for _, i := range group {
		text, spaced := redact.WithoutControls(records[i].Text, ""), redact.WithoutControls(records[i].Text, " ")
		switch {
		case redact.InPrivateKey(text, false), redact.InPrivateKey(spaced, false):
			kinds[i] = keyBegins
			if inKey {
				kinds[i] = named // Another key ends before it.
			}
		case redact.EndsPrivateKey(text), redact.EndsPrivateKey(spaced):
			kinds[i] = keyEnds
		case redact.Next(text) != redact.FollowsNothing, redact.Next(spaced) != redact.FollowsNothing:
			kinds[i] = named
		}
		secret = secret || kinds[i] != ordinary
	}
	if len(group) > 1 && secret {
		// Last is what goes on after them.
		slices.SortStableFunc(group, func(a, b int) int { return kinds[a] - kinds[b] })
	}
	var begins, ends, part bool
	for _, i := range group {
		r := records[i]
		begins, ends = begins || kinds[i] == keyBegins, ends || kinds[i] == keyEnds
		inKey := t.before.inKey
		t.before.readKey([]byte(r.Text))
		l := line{at: r.At, text: r.Text}
		// A service can have messages of many lines, which are fine as long as they have no
		// control characters: cleaning those takes longer. None is cut before it is cleaned,
		// because the cut could go through a secret that isn't recognized then.
		if r.Size > maxWhole && (len(r.Text) < r.Size || len(r.Text) > maxCleanBytes || redact.Readings(r.Text) != 1) {
			l.note = leftOutLong(r.Size)
		}
		t.leaveOut(&l, inKey)
		if t.before.maybeKey > 0 && l.note == "" && hasKeyRun(redact.WithoutControls(r.Text, "")) {
			part = true
			l = line{at: r.At, note: leftOutKey, secret: true}
		}
		if len(group) > 1 && secret && l.note == "" {
			l = line{at: r.At, note: leftOutTogether, secret: true}
		}
		places[i] = len(t.lines)
		t.lines = append(t.lines, l)
	}
	switch {
	case begins && ends || part:
		t.before.maybeKey = maxApart
	case ends:
		t.before.maybeKey = 0
	case t.before.maybeKey > 0:
		t.before.maybeKey = max(0, t.before.maybeKey-len(group))
	}
}

// IsNote reports whether this is there instead of a line.
func IsNote(text string) bool {
	switch text {
	case leftOutUnfinished, leftOutKey, leftOutValue, leftOutRest, leftOutTogether:
		return true
	}
	return strings.HasPrefix(text, "[A line of ") && strings.HasSuffix(text, tooLong)
}

// InKey reports whether this is there instead of a line of a private key.
func InKey(text string) bool { return text == leftOutKey }

// Clean does for the lines of several containers what Reader does for those of one: it
// returns the last ones, without what may be secret or personal. The oldest record is
// first. more is true if there are others before them.
func Clean(ctx context.Context, records []Record, more bool, maxLines, maxBytes int) (integration.LogResult, error) {
	type source struct{ pod, container string }
	// What is part of a secret depends on the other lines of the same container.
	tails, in := map[source]*tail{}, make([]*tail, len(records))
	places := make([]int, len(records))
	for start, end := 0, 0; start < len(records); start = end {
		same := map[source][]int{}
		for ; end < len(records) && records[end].At.Equal(records[start].At); end++ {
			from := source{records[end].Pod, records[end].Container}
			if in[end] = tails[from]; in[end] == nil {
				in[end] = &tail{}
				tails[from] = in[end]
			}
			same[from] = append(same[from], end)
		}
		for from, group := range same {
			tails[from].together(records, group, places)
		}
	}
	all := tail{lines: make([]line, len(records)), more: more}
	for i, t := range in {
		all.lines[i] = t.lines[places[i]]
	}
	cleaned, err := all.clean(ctx, maxLines, maxBytes)
	if err != nil {
		return integration.LogResult{}, err
	}
	out := integration.LogResult{Truncated: cleaned.GetTruncated(), Redacted: int(cleaned.GetRedacted())}
	shown := records[len(records)-len(cleaned.GetLines()):]
	for i, l := range cleaned.GetLines() {
		r := shown[i]
		out.Lines = append(out.Lines, integration.LogLine{Time: r.At.UTC(), Pod: r.Pod, Container: r.Container, Text: l.GetText()})
	}
	return out, nil
}
