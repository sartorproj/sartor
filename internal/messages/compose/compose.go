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

// Package compose shortens messages to what a service accepts. It is for those that
// implement integration.Messenger.
package compose

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sartorproj/sartor/internal/integration"
)

// What a message can have at most, in characters. Every service has room for this much in
// each part, but not always for all parts together.
const (
	MaxTitle = 120
	maxText  = 2500
	maxLines = 30
	maxLabel = 60
	maxValue = 300
	maxURL   = 2048

	maxFacts   = 10
	maxChanges = 5
	maxLinks   = 3
)

// Encode returns v as JSON, without the escapes that are only useful in HTML.
func Encode(v any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, fmt.Errorf("%w: the message can't be encoded", integration.ErrRejected)
	}
	return bytes.TrimSpace(out.Bytes()), nil
}

// Fit returns what render makes of m, with at most limit bytes. The last changes and facts
// are left out if it is too long, and the title and the links never are. note says what is
// missing, and is empty if nothing is.
func Fit(m integration.Message, limit int, render func(m integration.Message, note string) any) ([]byte, error) {
	m, facts, changes, cut := clean(m)
	for {
		body, err := Encode(render(m, note(cut, facts-len(m.Facts), changes-len(m.Changes))))
		if err != nil || len(body) <= limit {
			return body, err
		}
		switch length := utf8.RuneCountInString(m.Text); {
		case length > 1000:
			m.Text, cut = Cut(m.Text, 1000), true
		case len(m.Changes) > 0:
			m.Changes = m.Changes[:len(m.Changes)-1]
		case len(m.Facts) > 0:
			m.Facts = m.Facts[:len(m.Facts)-1]
		case length > 100:
			m.Text, cut = Cut(m.Text, 100), true
		case len(m.Links) > 1:
			m.Links = m.Links[:len(m.Links)-1]
		default:
			return nil, fmt.Errorf("%w: the message is too long", integration.ErrRejected)
		}
	}
}

func note(cut bool, facts, changes int) string {
	var missing []string
	if cut {
		missing = append(missing, "a part of the text")
	}
	for _, m := range []struct {
		count     int
		one, more string
	}{{facts, "detail", "details"}, {changes, "change", "changes"}} {
		switch {
		case m.count == 1:
			missing = append(missing, "1 "+m.one)
		case m.count > 1:
			missing = append(missing, fmt.Sprintf("%d %s", m.count, m.more))
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return "Left out here: " + strings.Join(missing, ", ")
}

// clean limits every part of m. It returns how many facts and changes say something, and
// whether a part of the text is missing.
func clean(m integration.Message) (_ integration.Message, facts, changes int, cut bool) {
	m.Title = Cut(line(m.Title), MaxTitle)
	if m.Title == "" {
		m.Title = "Message from Sartor"
	}
	text := lines(m.Text)
	short := text
	if all := strings.Split(text, "\n"); len(all) > maxLines {
		short = strings.Join(all[:maxLines], "\n") + "…"
	}
	m.Text = Cut(short, maxText)

	// Services refuse a message with an empty part.
	var f []integration.Fact
	for _, fact := range m.Facts {
		fact = integration.Fact{Label: Cut(line(fact.Label), maxLabel), Value: Cut(line(fact.Value), maxValue)}
		if fact.Label != "" || fact.Value != "" {
			f = append(f, fact)
		}
	}
	var c []integration.ChangeLine
	for _, change := range m.Changes {
		if change.Text = Cut(line(change.Text), maxValue); change.Text != "" {
			c = append(c, change)
		}
	}
	m.Facts, m.Changes = f[:min(len(f), maxFacts)], c[:min(len(c), maxChanges)]
	var links []integration.Link
	for _, l := range m.Links {
		if u, err := url.Parse(l.URL); err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" || len(l.URL) > maxURL {
			continue
		}
		if l.Text = Cut(line(l.Text), maxLabel); l.Text == "" {
			l.Text = "Open"
		}
		if len(links) < maxLinks {
			links = append(links, l)
		}
	}
	m.Links = links
	return m, len(f), len(c), m.Text != text
}

// Cut returns the first characters of s, at most limit with the sign for the rest.
func Cut(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return strings.TrimRightFunc(string([]rune(s)[:limit-1]), unicode.IsSpace) + "…"
}

// lines removes what can't be seen, such as characters that change the direction of the
// text after them.
func lines(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\r\n", "\n")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r) && r != '\u200d':
			return -1
		}
		return r
	}, s))
}

func line(s string) string { return strings.ReplaceAll(lines(s), "\n", " ") }

// Heading returns the title with the state and the severity.
func Heading(m integration.Message) string {
	var parts []string
	switch m.State {
	case integration.Firing:
		parts = append(parts, "Firing")
	case integration.Resolved:
		parts = append(parts, "Resolved")
	case integration.UnknownState:
		parts = append(parts, "State unknown")
	}
	switch m.Severity {
	case integration.Critical:
		parts = append(parts, "critical")
	case integration.Warning:
		parts = append(parts, "warning")
	case integration.Info:
		parts = append(parts, "info")
	case "":
	default:
		parts = append(parts, "unknown severity")
	}
	if len(parts) == 0 {
		return m.Title
	}
	return "[" + strings.Join(parts, ", ") + "] " + m.Title
}

// Change returns the line for a change.
func Change(c integration.ChangeLine) string {
	if c.At.IsZero() {
		return c.Text
	}
	return c.At.UTC().Format("2006-01-02 15:04 UTC") + "  " + c.Text
}

// Plain returns all of m besides the links, for those who can't see the formatted one.
func Plain(m integration.Message, note string) string {
	parts := []string{Heading(m)}
	add := func(s string) {
		if s != "" {
			parts = append(parts, s)
		}
	}
	add(m.Text)
	for _, f := range m.Facts {
		add(f.Label + ": " + f.Value)
	}
	for _, c := range m.Changes {
		add(Change(c))
	}
	add(note)
	return strings.Join(parts, "\n")
}
