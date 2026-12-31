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

package compose

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
)

// show is what a very simple service would get.
func show(m integration.Message, note string) any {
	for _, l := range m.Links {
		note += " " + l.URL
	}
	return Plain(m, "") + "\n" + note
}

func large() integration.Message {
	m := integration.Message{Title: "t", Text: strings.Repeat("z", 2000), Links: []integration.Link{{URL: "https://a.example.com"}, {URL: "https://b.example.com"}}}
	for range 3 {
		m.Facts = append(m.Facts, integration.Fact{Label: "fact", Value: strings.Repeat("f", 200)})
		m.Changes = append(m.Changes, integration.ChangeLine{Text: strings.Repeat("c", 200)})
	}
	return m
}

func TestFit(t *testing.T) {
	for limit, want := range map[int]struct {
		note                 string
		facts, changes, text int
		links                []string
	}{
		10_000: {"", 3, 3, 2000, []string{"a", "b"}},
		2500:   {"Left out here: a part of the text", 3, 3, 999, []string{"a", "b"}},
		2300:   {"Left out here: a part of the text, 1 change", 3, 2, 999, []string{"a", "b"}},
		1600:   {"Left out here: a part of the text, 1 detail, 3 changes", 2, 0, 999, []string{"a", "b"}},
		400:    {"Left out here: a part of the text, 3 details, 3 changes", 0, 0, 99, []string{"a", "b"}},
		220:    {"Left out here: a part of the text, 3 details, 3 changes", 0, 0, 99, []string{"a"}},
	} {
		got, err := Fit(large(), limit, show)
		require.NoError(t, err, limit)
		assert.LessOrEqual(t, len(got), limit)
		text := string(got)
		assert.Equal(t, want.facts, strings.Count(text, "fact:"), limit)
		assert.Equal(t, want.changes, strings.Count(text, strings.Repeat("c", 200)), limit)
		assert.Equal(t, want.text, strings.Count(text, "z"), limit)
		for _, l := range want.links {
			assert.Contains(t, text, "https://"+l+".example.com", limit)
		}
		if want.note == "" {
			assert.NotContains(t, text, "Left out", limit)
		} else {
			assert.Contains(t, text, want.note+" ", limit)
		}
	}
	_, err := Fit(large(), 50, show)
	require.ErrorIs(t, err, integration.ErrRejected)
}

func TestFit_DoesNotChangeTheMessage(t *testing.T) {
	m := large()
	m.Facts[0].Label = "a\nb"
	_, err := Fit(m, 1000, show)
	require.NoError(t, err)
	assert.Equal(t, "a\nb", m.Facts[0].Label)
	assert.Len(t, m.Changes, 3)
}

func TestClean(t *testing.T) {
	m, _, _, cut := clean(integration.Message{
		Title: " two\r\nlines\x00\u202e \xff", Text: strings.Repeat("line\n", 40),
		Links: []integration.Link{
			{Text: "no", URL: "javascript:alert(1)"}, {Text: "no", URL: "/alerts"}, {Text: "no", URL: "https://" + strings.Repeat("a", maxURL)},
			{URL: "http://a.example.com"}, {Text: "b", URL: "https://b.example.com"}, {Text: "c", URL: "https://c.example.com"}, {Text: "d", URL: "https://d.example.com"},
		},
	})
	assert.True(t, cut)
	assert.Equal(t, "two lines \uFFFD", m.Title)
	assert.Equal(t, maxLines, strings.Count(m.Text, "line"))
	assert.Equal(t, []integration.Link{{Text: "Open", URL: "http://a.example.com"}, {Text: "b", URL: "https://b.example.com"}, {Text: "c", URL: "https://c.example.com"}}, m.Links)

	m, _, _, cut = clean(integration.Message{Text: "short\n"})
	assert.False(t, cut)
	assert.NotEmpty(t, m.Title)
}

// Services refuse a message with an empty part.
func TestFit_LeavesOutWhatSaysNothing(t *testing.T) {
	facts := make([]integration.Fact, maxFacts, maxFacts+1)
	changes := []integration.ChangeLine{{Text: "\u200b"}, {At: time.Now()}, {}, {}, {}, {Text: "scaled"}}
	m := integration.Message{Title: "x", Facts: append(facts, integration.Fact{Value: "v"}), Changes: changes}
	_, err := Fit(m, 1000, func(m integration.Message, note string) any {
		assert.Equal(t, []integration.Fact{{Value: "v"}}, m.Facts)
		assert.Equal(t, []integration.ChangeLine{{Text: "scaled"}}, m.Changes)
		assert.Empty(t, note, "nothing is missing")
		return note
	})
	require.NoError(t, err)
}

func TestCut(t *testing.T) {
	assert.Equal(t, "日本", Cut("日本", 2))
	assert.Equal(t, "日…", Cut("日本語", 2))
	assert.Equal(t, "a…", Cut("a  bcd", 4))
	assert.True(t, utf8.ValidString(Cut(strings.Repeat("ü", 10), 5)))
}

func TestHeading(t *testing.T) {
	assert.Equal(t, "[Firing, critical] t", Heading(integration.Message{Title: "t", State: integration.Firing, Severity: integration.Critical}))
	assert.Equal(t, "[Resolved, unknown severity] t", Heading(integration.Message{Title: "t", State: integration.Resolved, Severity: integration.UnknownSeverity}))
	assert.Equal(t, "[State unknown] t", Heading(integration.Message{Title: "t", State: integration.UnknownState}))
	assert.Equal(t, "t", Heading(integration.Message{Title: "t"}))
}

func TestChange(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.FixedZone("", 3600))
	assert.Equal(t, "2026-03-04 04:06 UTC  x", Change(integration.ChangeLine{At: at, Text: "x"}))
	assert.Equal(t, "x", Change(integration.ChangeLine{Text: "x"}))
}
