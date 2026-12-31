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
	// smallestPart is less than what any container runtime writes at once of a long line,
	// and cutFrom the least that one does: CRI-O 8 KiB, and the others 16 KiB.
	smallestPart = 4 << 10
	cutFrom      = 8 << 10

	cutMark = "…"
)

// What is there instead of a line. It is in brackets, so that nobody takes it for the
// text of the container.
const (
	leftOutBinary     = "[A line with binary data was left out]"
	leftOutUnfinished = "[A line that wasn't finished was left out]"
	leftOutUnclear    = "[A line with control characters was left out, because it couldn't be cleaned]"
	leftOutKey        = "[A line was left out, because it is in a private key]"
	leftOutValue      = "[A line was left out, because the line before it ends with the name of a secret]"
	leftOutRest       = "[A line was left out, because it may be the rest of the line before it]"
)

func leftOutLong(size int) string {
	return fmt.Sprintf("[A line of %d KiB was left out, because it is too long to be cleaned]", size>>10)
}

// line is one of the log. note is what is shown instead of its text.
type line struct {
	at   time.Time
	text string
	note string
	// secret is true if the note is there instead of a secret.
	secret bool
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
	// before is what is known of the lines so far, also of those that aren't in lines.
	before earlier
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
		inKey := t.before.inKey
		raw, size, err := readLine(from, t.before.readKey)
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
			l := line{at: at, text: strings.TrimRight(string(text), "\r\n")}
			switch {
			case size > maxWhole:
				l.note = leftOutLong(size)
			case ended:
				l.note = leftOutUnfinished
			}
			t.leaveOut(&l, inKey)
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
// the beginning, but see gets all of it.
func readLine(r *bufio.Reader, see func([]byte)) (text []byte, size int, err error) {
	for {
		part, err := r.ReadSlice('\n')
		size += len(part)
		see(part)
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
	out := &agentv1.PodLogs{Truncated: t.more}
	left := maxBytes
	for _, l := range slices.Backward(t.lines) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text, n := l.note, 0
		switch {
		case l.secret:
			n = 1
		case text == "":
			text, n = cleanLine(l.text)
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

func cleanLine(raw string) (text string, n int) {
	if isBinary(raw) {
		return leftOutBinary, 0
	}
	text = strings.ToValidUTF8(raw, "\uFFFD")
	plain := withoutControls(text, "")
	clean, n := redact.Log(plain)
	if plain != text {
		// Colours can be inside of a secret or right before it. Which of the two it is
		// decides whether the parts belong together.
		if _, spaced := redact.Log(withoutControls(text, " ")); spaced != n {
			return leftOutUnclear, 0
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
	// keyRunRE is a part of a private key, also with escaped line ends around it.
	keyRunRE = regexp.MustCompile(`[A-Za-z0-9+/=]{16,}`)
	digitRE  = regexp.MustCompile(`[0-9]`)
	// noValueRE is a line of YAML or JSON with a name of its own, or one of a stack trace.
	noValueRE   = regexp.MustCompile(`^\s*(?:(?:-\s+)?\\*["']?[A-Za-z][\w.-]*\\*["']?\s*:(?:\s|$)|at |File ")`)
	pairValueRE = regexp.MustCompile(`(?i)\bvalue\\*["']?\s*[:=]`)
)

// withoutControls replaces what can't be seen, and what changes how the rest is shown.
func withoutControls(s, with string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return r != '\t' && (r < ' ' || r > '~') }) {
		return s
	}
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

// earlier is what is known of a log up to a line, because redact.Log sees only one.
type earlier struct {
	// inKey is true after the beginning of a private key, until it ends.
	inKey bool
	// follows says what of a secret can come next, after a line with this indentation.
	follows redact.Follows
	indent  int
	// items is how many lines a list or block can still have.
	items int
	// long is how the last line began, if it was so long that the runtime may have cut it.
	long string
}

// maxItems is how many lines a list or block with a secret can have.
const maxItems = 100

func (e *earlier) readKey(part []byte) {
	if redact.MayBeKeyEdge(part) {
		e.inKey = redact.InPrivateKey(withoutControls(string(part), ""), e.inKey)
	}
}

// leaveOut gives the line a note instead of its text if it belongs to a secret of which
// another part is on a line before or after it.
func (t *tail) leaveOut(l *line, inKey bool) {
	e := &t.before
	text := withoutControls(l.text, "")
	rest := e.long != "" && l.note == "" && shape(text)+" " != e.long
	e.long = ""
	if len(l.text) >= cutFrom {
		e.long = shape(text) + " " // It isn't empty then.
	}
	value := e.isValue(text)
	leave := func(note string) { l.note, l.secret = note, true }
	switch {
	case inKey:
		leave(leftOutKey)
	case redact.EndsPrivateKey(text):
		t.leaveOutKey()
		leave(leftOutKey)
	case l.note != "":
	case value:
		leave(leftOutValue)
	case rest:
		leave(leftOutRest)
		l.secret = false
	}
	if l.note != "" {
		l.text = ""
	}
}

// isValue reports whether a line has the value of a secret whose name is on a line
// before it.
func (e *earlier) isValue(text string) (yes bool) {
	indent := len(text) - len(strings.TrimLeft(text, " \t-"))
	ends := false
	blank := strings.TrimSpace(text) == ""
	switch e.follows {
	case redact.FollowsValue:
		// A sentence and what noValueRE matches are no value.
		const sentence = 4
		yes, ends = !blank && !noValueRE.MatchString(text) && len(strings.Fields(text)) < sentence, !blank
	case redact.FollowsPair:
		yes, ends = pairValueRE.MatchString(text), true
	case redact.FollowsList:
		yes, ends = true, strings.Contains(text, "]")
	case redact.FollowsBlock:
		yes = blank || indent > e.indent
		ends = !yes
	}
	if e.items--; e.items <= 0 {
		ends = true
	}
	if e.follows != redact.FollowsNothing && !ends {
		return yes
	}
	e.follows, e.indent, e.items = redact.Next(text), indent, maxItems
	return yes
}

// leaveOutKey leaves out the lines of a private key that ends after them, and whose
// beginning isn't known. Other programs can write between them.
func (t *tail) leaveOutKey() {
	const between = 10
	first, others := len(t.lines), 0
	for i := len(t.lines) - 1; i >= 0 && others <= between; i-- {
		if t.lines[i].note == leftOutKey {
			break
		}
		// The last one of a key can be short.
		if i == len(t.lines)-1 && !strings.Contains(strings.TrimSpace(t.lines[i].text), " ") || hasKeyRun(t.lines[i].text) {
			first, others = i, 0
		} else {
			others++
		}
	}
	for i := first; i < len(t.lines); i++ {
		t.held -= len(t.lines[i].text)
		t.lines[i].text, t.lines[i].note, t.lines[i].secret = "", leftOutKey, true
	}
}

func hasKeyRun(text string) bool {
	for _, run := range keyRunRE.FindAllString(text, -1) {
		if digitRE.MatchString(run) && strings.ToLower(run) != run && strings.ToUpper(run) != run {
			return true
		}
	}
	return false
}

// shape is how a line begins, without its digits. A program begins its lines alike, and
// the rest of one that was cut begins with something else.
func shape(text string) string {
	const enough = 8
	return digitRE.ReplaceAllString(text[:min(len(text), enough)], "0")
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
