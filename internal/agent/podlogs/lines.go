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
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/redact"
)

const (
	// maxWhole is the longest line that is cleaned. Where a longer one could be cut
	// without cutting a secret isn't known, so it is left out.
	maxWhole = 32 << 10
	// maxHeld is how much of a log is in memory, and maxRead how much of it is read.
	maxHeld = 2 << 20
	maxRead = 32 << 20
	// smallestPart is less than what any container runtime writes at once of a long line.
	smallestPart = 4 << 10
	// maxKeyLines is how many lines a private key can have.
	maxKeyLines = 100

	removed = "REDACTED"
	cutMark = "…"
)

// What is there instead of a line. It is in brackets, so that nobody takes it for the
// text of the container.
const (
	leftOutBinary     = "[A line with binary data was left out]"
	leftOutUnfinished = "[A line that wasn't finished was left out]"
	leftOutUnclear    = "[A line with control characters was left out, because it couldn't be cleaned]"
)

func leftOutLong(size int) string {
	return fmt.Sprintf("[A line of %d KiB was left out, because it is too long to be cleaned]", size>>10)
}

// line is one of the log. note is what is shown instead of its text.
type line struct {
	at   time.Time
	text string
	note string
	// key is true for a part of a private key.
	key bool
}

// errNoLog means that what the kubelet sent isn't a log. It says with the status 200
// that it has none.
var errNoLog = errors.New("not a log")

// tail are the last lines of a log up to a time.
type tail struct {
	lines []line
	held  int
	// parts is the most that the container runtime can have written these lines in.
	parts int
	// more is true when there were lines before them.
	more bool
}

func (t *tail) add(l line, size, most int) {
	t.parts += 1 + size/smallestPart
	t.lines, t.held = append(t.lines, l), t.held+len(l.text)
	for len(t.lines) > most || t.held > maxHeld {
		t.held -= len(t.lines[0].text)
		t.lines[0] = line{}
		t.lines, t.more = t.lines[1:], true
	}
}

// readTail reads lines that begin with their time. Those after until aren't wanted.
func readTail(ctx context.Context, r io.Reader, since, until time.Time, most int) (*tail, error) {
	t := &tail{}
	from := bufio.NewReaderSize(r, 64<<10)
	for total := 0; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, size, err := readLine(from)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if size == 0 {
			return t, nil
		}
		ended := err != nil
		total += size
		stamp, text, _ := bytes.Cut(raw, []byte(" "))
		at, err := time.Parse(time.RFC3339Nano, string(stamp))
		switch {
		case err != nil && total == size && ended:
			return nil, errNoLog
		case err != nil || at.Before(since):
			// The rest of a line that began before since.
			t.more = true
		case at.After(until):
			return t, nil
		default:
			l := line{at: at}
			switch {
			case size > maxWhole:
				l.note = leftOutLong(size)
			case ended:
				l.note = leftOutUnfinished
			default:
				l.text = strings.TrimRight(string(text), "\r\n")
			}
			t.add(l, size, most)
		}
		if ended {
			return t, nil
		}
		if total > maxRead {
			// These aren't the last ones, but there is no end to it.
			t.more = true
			return t, nil
		}
	}
}

// readLine returns the next line and its size. Of one that is too long it returns only
// the beginning.
func readLine(r *bufio.Reader) (text []byte, size int, err error) {
	for {
		part, err := r.ReadSlice('\n')
		size += len(part)
		if room := maxWhole + 1 - len(text); room > 0 {
			text = append(text, part[:min(room, len(part))]...)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return text, size, err
		}
	}
}

// clean returns the last lines that fit, without what may be secret or personal.
func (t *tail) clean(ctx context.Context, maxLines, maxBytes int) (*agentv1.PodLogs, error) {
	markKeys(t.lines)
	out := &agentv1.PodLogs{Truncated: t.more}
	left := maxBytes
	for _, l := range slices.Backward(t.lines) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text, n := l.note, 0
		if text == "" {
			text, n = cleanLine(l)
		}
		if text = shorten(text, maxLineSize); len(out.Lines) == maxLines || len(text) > left {
			out.Truncated = true
			break
		}
		left -= len(text)
		out.Redacted += int32(n)
		out.Lines = append(out.Lines, &agentv1.PodLogLine{Time: timestamppb.New(l.at), Text: text})
	}
	slices.Reverse(out.Lines)
	return out, nil
}

func cleanLine(l line) (text string, n int) {
	if isBinary(l.text) {
		return leftOutBinary, 0
	}
	text = strings.ToValidUTF8(l.text, "\uFFFD")
	plain := withoutControls(text, "")
	clean, n := redact.Log(plain)
	if plain != text {
		// Colours can be inside of a secret or right before it. Which of the two it is
		// decides whether the parts belong together.
		if _, spaced := redact.Log(withoutControls(text, " ")); spaced != n {
			return leftOutUnclear, 0
		}
	}
	if l.key {
		if words := keyWordRE.FindStringIndex(clean); words != nil && clean[words[0]:words[1]] != removed {
			return clean[:words[0]] + removed + clean[words[1]:], n + 1
		}
	}
	return clean, n
}

// isBinary tells whether a line isn't text.
func isBinary(s string) bool {
	strange := 0
	for i, r := range s {
		switch {
		case r == 0:
			return true
		case r == utf8.RuneError && !strings.HasPrefix(s[i:], "\uFFFD"), unicode.IsControl(r) && !strings.ContainsRune("\t\r\x1b\b", r):
			strange++
		}
	}
	return strange > 0 && strange*10 > len(s)
}

var (
	// escapeRE matches the sequences of terminals, such as those for colours.
	escapeRE = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)?|[PX^_][^\x1b]*(?:\x1b\\)?|[ -/]*[0-~])?` +
		`|\x{9b}[0-?]*[ -/]*[@-~]`)
	keyBeginRE = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	keyEndRE   = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	// keyWordRE is what a line of a key ends with.
	keyWordRE = regexp.MustCompile(`[A-Za-z0-9+/=]+\s*$`)
)

// withoutControls replaces what can't be seen, and what changes how the rest is shown.
func withoutControls(s, with string) string {
	s = escapeRE.ReplaceAllString(s, with)
	var out strings.Builder
	for _, r := range s {
		switch {
		case r == '\r':
			out.WriteByte(' ')
		case r != '\t' && unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp):
			out.WriteString(with)
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}

// markKeys marks the lines of private keys, whose first or last lines may be missing.
// redact.Log sees only one line, and doesn't recognise the short ones.
func markKeys(lines []line) {
	inside := 0
	for i := range lines {
		text := lines[i].text
		begins, ends := keyBeginRE.MatchString(text), keyEndRE.MatchString(text)
		switch {
		case ends && !begins && inside == 0:
			for j := i - 1; j >= max(0, i-maxKeyLines) && keyWordRE.MatchString(lines[j].text); j-- {
				lines[j].key = true
			}
		case ends:
			inside = 0
		case begins:
			inside = maxKeyLines
		case inside > 0:
			lines[i].key = true
			inside--
		}
	}
}

// shorten cuts a text that is longer than size.
func shorten(text string, size int) string {
	if len(text) <= size {
		return text
	}
	end := size - len(cutMark)
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + cutMark
}
