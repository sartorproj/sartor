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

package datadog

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
	"github.com/sartorproj/sartor/internal/redact"
	"github.com/sartorproj/sartor/internal/safehttp"
)

func logTags(pod string, more ...string) []string {
	return append([]string{"env:test", tagNamespace + ":apps", tagPod + ":" + pod, tagContainer + ":app"}, more...)
}

func logQuery() integration.LogQuery {
	return integration.LogQuery{
		Cluster: "one", Namespace: "apps", Pods: []string{"web-1", "web-2"}, Container: "app",
		From: integrationtest.Now.Add(-20 * time.Minute), To: integrationtest.Now, MaxLines: 50, MaxBytes: 8 << 10,
	}
}

func testSettings() map[string]string {
	return map[string]string{variableSite: testSite, variableAPIKey: testAPI, variableAppKey: testApp, variableClusterTag: tagCluster}
}

func TestProvider(t *testing.T) {
	f := newFakeDatadog(t)
	f.raw = pods("one")
	one := tagCluster + ":one"
	secret := "hunter2" + "hunter2"
	for i := range 130 {
		f.logs = append(f.logs, fakeLog{at: integrationtest.Now.Add(-time.Duration(i+1) * time.Second), message: fmt.Sprintf("GET /orders/%d took 12 ms", i), tags: logTags("web-1", one)})
	}
	f.logs[3].message = "connecting to postgres://shop:" + secret + "@db.example.com/shop"
	f.logs[4].message = "order of anna@example.com"
	f.logs[5].tags = logTags("web-2", one)
	integrationtest.Run(t, integrationtest.Case{
		Provider: Provider, Settings: testSettings(), Service: f,
		Logs: &integrationtest.Logs{Query: logQuery(), Secrets: []string{secret, "anna@example.com"}},
	})
}

func newLogs(t *testing.T, f *fakeDatadog, change func(map[string]string)) (*instance, *integrationtest.Fake) {
	t.Helper()
	server := integrationtest.NewFake(t, f)
	settings := testSettings()
	if change != nil {
		change(settings)
	}
	got := Provider.Configure(func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, server.Deps())
	require.NoError(t, got.Err)
	return got.Instance.(*instance), server
}

func TestCheck_Scope(t *testing.T) {
	f := newFakeDatadog(t)
	f.scopes = []string{logsScope}
	i, _ := newLogs(t, f, nil)
	require.NoError(t, i.Check(t.Context()), "logs don't need the right to read metrics")
	f.scopes = []string{metricsScope}
	err := i.Check(t.Context())
	require.ErrorIs(t, err, integration.ErrUnauthorized)
	require.ErrorContains(t, err, logsScope)
}

func TestLogs_Paging(t *testing.T) {
	f := newFakeDatadog(t)
	for i := range 450 {
		f.logs = append(f.logs, fakeLog{at: integrationtest.Now.Add(-time.Duration(i) * time.Second), message: fmt.Sprint("line ", i), tags: logTags("web-1", tagCluster+":one")})
	}
	i, server := newLogs(t, f, nil)
	q := logQuery()
	q.MaxLines, q.MaxBytes = 0, 0
	got, err := i.Logs(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, got.Lines, integration.MaxLogLines)
	assert.Equal(t, "line 199", got.Lines[0].Text)
	assert.Equal(t, "line 0", got.Lines[199].Text)
	assert.True(t, got.Truncated)
	sent := server.Requests()
	require.Len(t, sent, 3)
	assert.JSONEq(t, `{"filter": {"from": "2026-03-04T04:46:07Z", "to": "2026-03-04T05:06:07Z",
		"query": "kube_namespace:(\"apps\") AND pod_name:(\"web-1\" OR \"web-2\") AND kube_container_name:(\"app\") AND kube_cluster_name:(\"one\")"},
		"page": {"cursor": "100", "limit": 100}, "sort": "-timestamp"}`, string(sent[1].Body))

	f.logs = f.logs[:120]
	got, err = i.Logs(t.Context(), q)
	require.NoError(t, err)
	assert.Len(t, got.Lines, 120)
	assert.False(t, got.Truncated)

	// The first page is enough to show something.
	requests := 0
	f.before = func(w http.ResponseWriter, _ *http.Request) bool {
		if requests++; requests == 1 {
			return false
		}
		_, _ = w.Write(make([]byte, safehttp.MaxResponse+1))
		return true
	}
	got, err = i.Logs(t.Context(), q)
	require.NoError(t, err)
	assert.Len(t, got.Lines, 100)
	assert.True(t, got.Truncated)
}

func TestLogs_Partial(t *testing.T) {
	line := fakeLog{at: integrationtest.Now.Add(-time.Minute), message: "hello", tags: logTags("web-1", tagCluster+":one")}
	for name, change := range map[string]func(map[string]any){
		"timeout": func(meta map[string]any) { meta["status"] = "timeout" },
		"warning": func(meta map[string]any) {
			meta["warnings"] = []any{map[string]any{"code": "unknown_index", "title": "text-of-the-answer"}}
		},
	} {
		f := newFakeDatadog(t)
		f.logs = []fakeLog{line}
		f.change = func(_ string, answer map[string]any) { change(answer["meta"].(map[string]any)) }
		i, _ := newLogs(t, f, nil)
		got, err := i.Logs(t.Context(), logQuery())
		require.NoError(t, err, name)
		assert.Len(t, got.Lines, 1, name)
		assert.True(t, got.Truncated, name)

		f.logs = nil
		_, err = i.Logs(t.Context(), logQuery())
		require.ErrorIs(t, err, integration.ErrUnavailable, "%s: it can't be said that there are none", name)
		assert.NotContains(t, err.Error(), "text-of-the-answer")
	}

	f := newFakeDatadog(t)
	i, _ := newLogs(t, f, nil)
	got, err := i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	assert.Equal(t, integration.LogResult{}, got)
	f.change = func(_ string, answer map[string]any) { answer["data"] = nil }
	require.NoError(t, second(i.Logs(t.Context(), logQuery())))
	f.change = func(_ string, answer map[string]any) { clear(answer) }
	require.ErrorIs(t, second(i.Logs(t.Context(), logQuery())), integration.ErrUnavailable)
}

// Only what fits is returned, and it says that there was more.
func TestLogs_Bytes(t *testing.T) {
	f := newFakeDatadog(t)
	for i := range 3 {
		f.logs = append(f.logs, fakeLog{at: integrationtest.Now.Add(-time.Duration(i+1) * time.Minute), message: "0123456789", tags: logTags("web-1", tagCluster+":one")})
	}
	i, _ := newLogs(t, f, nil)
	q := logQuery()
	q.MaxBytes = 25
	got, err := i.Logs(t.Context(), q)
	require.NoError(t, err)
	assert.Len(t, got.Lines, 2)
	assert.True(t, got.Truncated)

	// Without lines, it is asked whether there are some without a cluster, and that can fail.
	f.logs = nil
	requests := 0
	f.before = func(w http.ResponseWriter, _ *http.Request) bool {
		if requests++; requests == 1 {
			return false
		}
		refuse(w, http.StatusForbidden)
		return true
	}
	require.ErrorIs(t, second(i.Logs(t.Context(), q)), integration.ErrUnauthorized)
}

func TestLogs_Clusters(t *testing.T) {
	at := integrationtest.Now.Add(-time.Minute)
	f := newFakeDatadog(t)
	i, _ := newLogs(t, f, nil)
	without := logQuery()
	without.Cluster = ""

	f.logs = []fakeLog{{at: at, message: "a", tags: logTags("web-1", tagCluster+":one")}, {at: at, message: "b", tags: logTags("web-1", tagCluster+":two")}}
	got, err := i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	require.Len(t, got.Lines, 1)
	assert.Equal(t, "a", got.Lines[0].Text)
	f.asked()
	err = second(i.Logs(t.Context(), without))
	require.ErrorIs(t, err, integration.ErrRejected)
	require.ErrorContains(t, err, "need the cluster")
	assert.Empty(t, f.asked())

	f.logs = f.logs[1:]
	got, err = i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	assert.Empty(t, got.Lines, "logs of another cluster are none")

	f.logs = []fakeLog{{at: at, message: "a", tags: logTags("web-1")}}
	err = second(i.Logs(t.Context(), logQuery()))
	require.ErrorIs(t, err, integration.ErrRejected)
	require.ErrorContains(t, err, "no tag "+tagCluster)

	i, _ = newLogs(t, f, func(s map[string]string) { s[variableClusterTag] = "cluster" })
	f.logs = []fakeLog{{at: at, message: "a", tags: logTags("web-1", "cluster:one")}}
	upper := logQuery()
	upper.Cluster = "One"
	got, err = i.Logs(t.Context(), upper)
	require.NoError(t, err)
	assert.Len(t, got.Lines, 1)
}

func TestLogs_Lines(t *testing.T) {
	at := integrationtest.Now.Add(-time.Minute)
	f := newFakeDatadog(t)
	i, _ := newLogs(t, f, nil)
	one := tagCluster + ":one"
	f.logs = []fakeLog{
		{at: at, attributes: map[string]any{"level": "error", "password": "hunter2"}, tags: logTags("web-1", one)},
		{at: at.Add(time.Second), message: strings.Repeat("é", 3000), tags: logTags("web-1", one)},
	}
	got, err := i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	require.Len(t, got.Lines, 2)
	assert.JSONEq(t, `{"level": "error", "password": "REDACTED"}`, got.Lines[0].Text)
	assertCut(t, strings.Repeat("é", 3000), got.Lines[1].Text)
	assert.Equal(t, 1, got.Redacted)
	assert.Equal(t, integration.LogLine{Time: at, Pod: "web-1", Container: "app", Text: got.Lines[0].Text}, got.Lines[0])

	q := logQuery()
	q.MaxBytes = 7
	got, err = i.Logs(t.Context(), q)
	require.NoError(t, err)
	assert.Empty(t, got.Lines)
	assert.True(t, got.Truncated, "there is one that doesn't fit")

	// A secret at the place where a line is cut is still found.
	f.logs = []fakeLog{{at: at, message: strings.Repeat("x", integration.MaxLogLine-10) + " token=" + "abcdefghijkl", tags: logTags("web-1", one)}}
	got, err = i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	assert.NotContains(t, got.Lines[0].Text, "abc")
}

// assertCut checks that a line shows the first 2 KiB of a longer one.
func assertCut(t *testing.T, whole, got string) {
	t.Helper()
	shown, cut := strings.CutSuffix(got, "…")
	assert.True(t, cut, "it says that there is more")
	assert.True(t, strings.HasPrefix(whole, shown))
	assert.InDelta(t, integration.MaxLogLine, len(got), 4)
	assert.LessOrEqual(t, len(got), integration.MaxLogLine)
}

func TestLogs_Invalid(t *testing.T) {
	f := newFakeDatadog(t)
	i, server := newLogs(t, f, nil)
	for name, change := range map[string]func(*integration.LogQuery){
		"namespace": func(q *integration.LogQuery) { q.Namespace = `apps") OR *:("` },
		"nothing":   func(q *integration.LogQuery) { q.Namespace = "" },
		"pod":       func(q *integration.LogQuery) { q.Pods = []string{"web-1", "*"} },
		"container": func(q *integration.LogQuery) { q.Container = "a b" },
		"cluster":   func(q *integration.LogQuery) { q.Cluster = `one"` },
	} {
		q := logQuery()
		change(&q)
		require.ErrorIs(t, second(i.Logs(t.Context(), q)), integration.ErrRejected, name)
	}
	assert.Empty(t, server.Requests())
}

func TestEnvironmentKeys(t *testing.T) {
	lookup := func(change func(map[string]string)) func(string) (string, bool) {
		settings := testSettings()
		change(settings)
		return func(name string) (string, bool) { v, ok := settings[name]; return v, ok }
	}
	same := lookup(func(map[string]string) {})
	keys, err := EnvironmentKeys(same, testSite)
	require.NoError(t, err)
	assert.Equal(t, testKeys, keys)

	_, err = EnvironmentKeys(same, "datadoghq.com")
	require.ErrorContains(t, err, "are for the site datadoghq.eu")
	assert.NotContains(t, err.Error(), "invented")
	_, err = EnvironmentKeys(lookup(func(s map[string]string) { clear(s) }), testSite)
	require.ErrorIs(t, err, ErrNoKeys)
	_, err = EnvironmentKeys(lookup(func(s map[string]string) { delete(s, variableAppKey) }), testSite)
	require.ErrorContains(t, err, variableAppKey)

	path := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(path, []byte(testApp+"\n"), 0o600))
	keys, err = EnvironmentKeys(lookup(func(s map[string]string) {
		delete(s, variableAppKey)
		s[variableAppKey+"_FILE"] = path
	}), testSite)
	require.NoError(t, err)
	assert.Equal(t, testKeys, keys)
}

func TestLogSearch_IsJSON(t *testing.T) {
	var s logSearch
	content, err := json.Marshal(s)
	require.NoError(t, err)
	assert.NotContains(t, string(content), "cursor", "an empty one is not valid")
}

// Colours are removed, and with them what they hide.
func TestLogs_Colours(t *testing.T) {
	at := integrationtest.Now.Add(-time.Minute)
	f := newFakeDatadog(t)
	i, _ := newLogs(t, f, nil)
	tags := logTags("web-1", tagCluster+":one")
	token := "ghp_" + "Zq8Lw3Xn5Vb7Kt2Mr9Pd4Hs6Jf1Gc0YaUeIo"
	f.logs = []fakeLog{
		{at: at, message: "\x1b[32mINFO\x1b[0m took [31ms]", tags: tags},
		{at: at.Add(time.Second), message: "\x1b[1mpassword\x1b[0m=hunter2", tags: tags},
		{at: at.Add(2 * time.Second), message: token[:8] + "\x1b[0m" + token[8:], tags: tags},
		{at: at.Add(3 * time.Second), message: "panic: x\n\tat main", tags: tags},
		{at: at.Add(4 * time.Second), attributes: map[string]any{"msg": "\x1b[32m" + token + "\x1b[0m"}, tags: tags},
	}
	got, err := i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	require.Len(t, got.Lines, 5)
	assert.Equal(t, "INFO took [31ms]", got.Lines[0].Text)
	assert.Equal(t, "password=REDACTED", got.Lines[1].Text)
	assert.NotContains(t, got.Lines[2].Text, token[8:])
	assert.Equal(t, "panic: x\n\tat main", got.Lines[3].Text)
	assert.NotContains(t, got.Lines[4].Text, token[8:])

	// A long line with many colours takes too long to be cleaned.
	long := strings.Repeat("a\x1b[0mb\x1b[0mc\x1b[0md\x1b[0me ", 2500)
	f.logs = nil
	for n := range 4 {
		f.logs = append(f.logs, fakeLog{at: at.Add(time.Duration(n) * time.Second), message: long, tags: tags})
	}
	got, err = i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	require.Len(t, got.Lines, 4)
	for _, line := range got.Lines {
		assert.Contains(t, line.Text, "too long to be cleaned")
	}
}

// slower is how many times longer tests can take, which is more with -race.
var slower time.Duration = 1

// A large message with control characters is replaced with a note quickly, while large
// ordinary JSON with non-ASCII letters, brackets or comparisons still shows its first 2 KiB.
func TestLogs_LongColoured(t *testing.T) {
	at := integrationtest.Now.Add(-time.Minute)
	f := newFakeDatadog(t)
	i, _ := newLogs(t, f, nil)
	tags := logTags("web-1", tagCluster+":one")
	big := "a\x1b[0mb\x1b[0mc\x1b[0md\x1b[0me " + strings.Repeat("x", 200<<10)
	bigInvisible := "a\u200bb\u200bc\u200bd\u200be " + strings.Repeat("token: a ", 35<<10)
	ordinary := `{"msg":"café 🎉 [5] a<1 took [31ms]","pad":"` + strings.Repeat("a", 70<<10) + `"}`
	f.logs = []fakeLog{
		{at: at, message: big, tags: tags},
		{at: at.Add(time.Second), message: bigInvisible, tags: tags},
		{at: at.Add(2 * time.Second), message: ordinary, tags: logTags("web-2", tagCluster+":one")},
		{at: at.Add(3 * time.Second), message: "after", tags: tags},
		{at: at.Add(4 * time.Second), message: "later", tags: tags},
	}
	began := time.Now()
	got, err := i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	assert.Less(t, time.Since(began), slower*500*time.Millisecond)
	require.Len(t, got.Lines, 5)
	assert.Contains(t, got.Lines[0].Text, "too long to be cleaned")
	assert.Contains(t, got.Lines[1].Text, "too long to be cleaned")
	assertCut(t, ordinary, got.Lines[2].Text)
	assert.Contains(t, got.Lines[3].Text, "may be the rest of the line before it", "agents and collectors split long lines")
	assert.Equal(t, "later", got.Lines[4].Text)
}

// If any line of a message can't be cleaned, the whole message is left out so a value on
// the next line doesn't stay readable.
func TestLogs_Multiline(t *testing.T) {
	at := integrationtest.Now.Add(-time.Minute)
	f := newFakeDatadog(t)
	i, _ := newLogs(t, f, nil)
	tags := logTags("web-1", tagCluster+":one")
	const secret = "Zq7unlikely9Kw3"
	f.logs = []fakeLog{
		{at: at, message: "p\x1b[0ma\x1b[0ms\x1b[0ms\x1b[0mw\x1b[0mord:\n  " + secret, tags: tags},
		{at: at.Add(time.Second), message: "\x1bpassword:\n  " + secret, tags: tags},
		{at: at.Add(2 * time.Second), message: "password:\x00\n  " + secret, tags: tags},
		{at: at.Add(3 * time.Second), message: "password:\x1b]0;unfinished title\n  " + secret, tags: tags},
		{at: at.Add(4 * time.Second), message: "before\n\x1b]0;unfinished title\nafter", tags: tags},
		{at: at.Add(5 * time.Second), message: "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("A", 64) + "\n" + secret + "\n-----END PRIVATE KEY-----", tags: tags},
		{at: at.Add(6 * time.Second), message: "password:\n  " + secret, tags: tags},
		{at: at.Add(7 * time.Second), message: "password\n= " + secret, tags: tags},
		{at: at.Add(8 * time.Second), message: "password: |\n  " + secret, tags: tags},
	}
	got, err := i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	require.Len(t, got.Lines, 9)
	assert.Equal(t, redact.LeftOutUnclear, got.Lines[0].Text)
	for _, line := range got.Lines[1:5] {
		assert.Regexp(t, `^\[A line .*was left out.*\]$`, line.Text)
	}
	for _, line := range got.Lines {
		assert.NotContains(t, line.Text, secret)
	}
}

// A message that is too long to be cleaned is a note, and doesn't hide the other lines.
func TestLogs_TooLong(t *testing.T) {
	const secret = "Zq7unlikely9Kw3"
	for _, size := range []int{255 << 10, 257 << 10, 900 << 10} {
		f := newFakeDatadog(t)
		long := "password=" + secret + " " + strings.Repeat("ordinary text ", size/14)
		for i, message := range []string{long, "before"} {
			f.logs = append(f.logs, fakeLog{at: integrationtest.Now.Add(-time.Duration(i+1) * time.Second), message: message, tags: logTags("web-1", tagCluster+":one")})
		}
		i, _ := newLogs(t, f, nil)
		got, err := i.Logs(t.Context(), logQuery())
		require.NoError(t, err)
		require.Len(t, got.Lines, 2)
		assert.Equal(t, "before", got.Lines[0].Text)
		assert.NotContains(t, got.Lines[1].Text, secret)
		if size > 256<<10 {
			assert.Equal(t, fmt.Sprintf("[A line of %d KiB was left out, because it is too long to be cleaned]", len(long)>>10), got.Lines[1].Text)
		} else {
			assert.Contains(t, got.Lines[1].Text, "ordinary text")
		}
	}
}
