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
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
)

func records(container string, lines ...string) []Record {
	at := time.Date(2026, 3, 4, 5, 0, 0, 0, time.UTC)
	out := make([]Record, 0, len(lines))
	for i, text := range lines {
		out = append(out, Record{At: at.Add(time.Duration(i) * time.Second), Pod: "web-1", Container: container, Text: text, Size: len(text)})
	}
	return out
}

func textsOf(lines []integration.LogLine) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, line.Text)
	}
	return out
}

func TestClean_SecretsOverLines(t *testing.T) {
	const secret = "Zq7unlikely9Kw3"
	key := strings.Repeat("aB3", 21) + "a"
	app := records("app", "starting", "-----BEGIN PRIVATE KEY-----", key, key, "-----END PRIVATE KEY-----", "password:", secret, "done")
	// The lines of another container are between them, and don't end the secret.
	side := records("side", "a", "b", "c", "d", "e", "f", "g", "h")
	all := make([]Record, 0, 2*len(app))
	for i := range app {
		all = append(all, app[i], side[i])
	}
	got, err := Clean(t.Context(), all, false, 200, 64<<10)
	require.NoError(t, err)
	require.Len(t, got.Lines, 16)
	assert.False(t, got.Truncated)
	assert.Equal(t, 5, got.Redacted)
	for i, line := range got.Lines {
		assert.NotContains(t, line.Text, secret)
		assert.NotContains(t, line.Text, key)
		assert.Equal(t, all[i].Container, line.Container)
		assert.Equal(t, all[i].At, line.Time)
	}
	assert.Equal(t, "done", got.Lines[14].Text)

	// The beginning of the key isn't there.
	got, err = Clean(t.Context(), app[3:], true, 200, 64<<10)
	require.NoError(t, err)
	assert.Equal(t, []string{leftOutKey, leftOutKey, "password:", leftOutValue, "done"}, textsOf(got.Lines))
	assert.True(t, got.Truncated)
}

// A table can have whole seconds, and then gives the lines of one in any order.
func TestClean_SameTime(t *testing.T) {
	const value = "Zq7unlikely9Kw3"
	body := func(i int) string { return strings.Repeat("aB3", 20) + string(rune('a'+i)) }
	at := time.Date(2026, 3, 4, 5, 0, 0, 0, time.UTC)
	for name, seconds := range map[string][][]string{
		"in one":            {{"before"}, {"-----BEGIN PRIVATE KEY-----", body(1), body(2), "-----END PRIVATE KEY-----", "x"}, {"after"}},
		"over several":      {{"before"}, {"x", "-----BEGIN PRIVATE KEY-----", body(1)}, {body(2), body(3)}, {body(4), "-----END PRIVATE KEY-----", "x"}, {"after"}},
		"without an end":    {{"before"}, {body(1), "-----END PRIVATE KEY-----", "x"}, {"after"}},
		"one after another": {{"before"}, {"-----BEGIN PRIVATE KEY-----", body(1)}, {"-----END PRIVATE KEY-----", "-----BEGIN PRIVATE KEY-----", body(2)}, {body(3), "-----END PRIVATE KEY-----"}, {"after"}},
		"value":             {{"before"}, {"password:", value, "x"}, {"what comes after it is the value"}, {"after"}},
		"value in the next": {{"before"}, {"x", "password:", "y"}, {"z", value}, {"after"}},
	} {
		for turn := range 5 {
			var all []Record
			for i, lines := range seconds {
				for j := range lines {
					text := lines[(j+turn)%len(lines)]
					all = append(all, Record{At: at.Add(time.Duration(i) * time.Second), Pod: "web-1", Container: "app", Text: text, Size: len(text)})
				}
			}
			got, err := Clean(t.Context(), all, false, 200, 64<<10)
			require.NoError(t, err)
			require.Len(t, got.Lines, len(all))
			shown := textsOf(got.Lines)
			for _, text := range shown {
				assert.NotContains(t, text, body(0)[:20], "%s, turn %d", name, turn)
				assert.NotContains(t, text, value, "%s, turn %d", name, turn)
			}
			assert.Equal(t, "before", shown[0])
			assert.Equal(t, "after", shown[len(shown)-1], name)
		}
	}

	// A key may have ended there, and another one begun that has no end yet.
	for turn := range 2 {
		edges := []string{"-----END PRIVATE KEY-----", "-----BEGIN PRIVATE KEY-----"}
		all := records("app", edges[turn], edges[1-turn], body(1), "", body(2), "after", "the end")
		all[1].At = all[0].At
		got, err := Clean(t.Context(), all, false, 200, 64<<10)
		require.NoError(t, err)
		shown := textsOf(got.Lines)
		assert.Equal(t, []string{leftOutKey, "", leftOutKey, "after", "the end"}, shown[2:], "turn %d", turn)
	}

	// Without a secret, they stay as they are.
	all := records("app", "a", "b", "c")
	all[1].At, all[2].At = all[0].At, all[0].At
	got, err := Clean(t.Context(), all, false, 200, 64<<10)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c"}, textsOf(got.Lines))
}

func TestClean_Limits(t *testing.T) {
	all := records("app", "a", "b", "c", strings.Repeat("x", integration.MaxLogLine+1), "e")
	got, err := Clean(t.Context(), all, false, 2, 64<<10)
	require.NoError(t, err)
	require.Len(t, got.Lines, 2)
	assert.True(t, got.Truncated)
	assert.Equal(t, all[3].At, got.Lines[0].Time)
	assert.Len(t, got.Lines[0].Text, integration.MaxLogLine)

	got, err = Clean(t.Context(), all, false, 200, 3)
	require.NoError(t, err)
	assert.Equal(t, []string{"e"}, textsOf(got.Lines))
	assert.True(t, got.Truncated)

	// A line that is too long to be cleaned is left out. Its end still counts.
	long := Record{At: all[0].At.Add(-time.Second), Pod: "web-1", Container: "app", Text: "x password:", Size: MaxWhole + 1}
	got, err = Clean(t.Context(), append([]Record{long}, records("app", "Zq7unlikely9Kw3")...), false, 200, 64<<10)
	require.NoError(t, err)
	assert.Equal(t, []string{leftOutLong(MaxWhole + 1), leftOutValue}, textsOf(got.Lines))

	// The database and JSON only take text.
	got, err = Clean(t.Context(), records("app", "a\xff\x00b\x1b[31mc"), false, 200, 64<<10)
	require.NoError(t, err)
	assert.True(t, utf8.ValidString(got.Lines[0].Text))
	assert.NotContains(t, got.Lines[0].Text, "\x00")
	assert.NotContains(t, got.Lines[0].Text, "\x1b")

	got, err = Clean(t.Context(), nil, false, 200, 64<<10)
	require.NoError(t, err)
	assert.Equal(t, integration.LogResult{}, got)
}

// A line that is too long to be cleaned doesn't hide the others, and nothing of it is shown:
// a secret at the edge of a part of it wouldn't be recognized.
func TestClean_LongerThanIsCleaned(t *testing.T) {
	const secret = "Zq7unlikely9Kw3"
	fill := strings.Repeat("ordinary text ", maxCleanBytes/14+1)
	for _, size := range []int{maxWhole + 1, maxCleanBytes, maxCleanBytes + 1, 2 << 20} {
		text := (fill + strings.Repeat(fill, size/len(fill)))[:size]
		got, err := Clean(t.Context(), records("app", "before", text, "may be the rest", "after"), false, 200, 64<<10)
		require.NoError(t, err)
		require.NotEmpty(t, got.Lines)
		assert.Equal(t, "after", got.Lines[len(got.Lines)-1].Text)
		if size > maxCleanBytes {
			assert.Equal(t, []string{"before", leftOutLong(size), leftOutRest, "after"}, textsOf(got.Lines))
			assert.False(t, got.Truncated, "a note says it")
		}
		got, err = Clean(t.Context(), records("app", text), false, 200, 64<<10)
		require.NoError(t, err)
		require.Len(t, got.Lines, 1)
	}

	// Wherever the secret is in it, also where its name ends the line.
	pair := "password=" + secret
	for _, edge := range []int{maxLineSize, maxWhole, maxCleanBytes} {
		for shift := 0; shift <= len(pair); shift += 3 {
			text := fill[:edge-shift] + pair + fill
			got, err := Clean(t.Context(), records("app", text, "after"), false, 200, 64<<10)
			require.NoError(t, err)
			require.Len(t, got.Lines, 2)
			for _, part := range []string{secret, secret[:5], secret[len(secret)-5:]} {
				assert.NotContains(t, strings.Join(textsOf(got.Lines), "\n"), part)
			}
		}
	}
	got, err := Clean(t.Context(), records("app", fill+"\npassword:", secret, "done"), false, 200, 64<<10)
	require.NoError(t, err)
	assert.NotContains(t, strings.Join(textsOf(got.Lines), "\n"), secret)
	assert.Equal(t, "done", got.Lines[2].Text)
	key := strings.Repeat("aB3", 21) + "a"
	got, err = Clean(t.Context(), records("app", fill+"\n-----BEGIN PRIVATE KEY-----", key, "-----END PRIVATE KEY-----", "done"), false, 200, 64<<10)
	require.NoError(t, err)
	assert.Equal(t, []string{leftOutLong(len(fill) + 28), leftOutKey, leftOutKey, "done"}, textsOf(got.Lines))
	for _, line := range got.Lines[:3] {
		assert.True(t, IsNote(line.Text), line.Text)
	}
	assert.False(t, IsNote("done"))
}
