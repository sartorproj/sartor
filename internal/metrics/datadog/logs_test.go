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

func TestCheck_Scopes(t *testing.T) {
	for missing, has := range map[string]string{logsScope: metricsScope, metricsScope: logsScope} {
		f := newFakeDatadog(t)
		f.scopes = []string{has}
		i, _ := newLogs(t, f, nil)
		err := i.Check(t.Context())
		require.ErrorIs(t, err, integration.ErrUnauthorized)
		require.ErrorContains(t, err, missing)
		assert.NotContains(t, err.Error(), has)
	}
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
	require.ErrorContains(t, second(i.Logs(t.Context(), without)), "several clusters")

	f.logs = f.logs[1:]
	got, err = i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	assert.Empty(t, got.Lines, "logs of another cluster are none")
	require.NoError(t, second(i.Logs(t.Context(), without)))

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
	assert.Equal(t, strings.Repeat("é", 1024), got.Lines[1].Text)
	assert.True(t, got.Truncated)
	assert.Equal(t, 1, got.Redacted)
	assert.Equal(t, integration.LogLine{Time: at, Pod: "web-1", Container: "app", Text: got.Lines[0].Text}, got.Lines[0])

	q := logQuery()
	q.MaxBytes = 7
	got, err = i.Logs(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, got.Lines, 1)
	assert.Equal(t, "ééé", got.Lines[0].Text)

	// A secret at the place where a line is cut is still found.
	f.logs = []fakeLog{{at: at, message: strings.Repeat("x", integration.MaxLogLine-10) + " token=" + "abcdefghijkl", tags: logTags("web-1", one)}}
	got, err = i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	assert.NotContains(t, got.Lines[0].Text, "abc")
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

func TestRedact(t *testing.T) {
	const r = redacted
	jwt := "eyJ" + "hbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.c2lnbmF0dXJl"
	key := "-----BEGIN " + "RSA PRIVATE KEY-----\nMIIabc\n-----END RSA PRIVATE KEY-----"
	for in, want := range map[string]string{
		"nothing to hide, 12345 orders at 10:00:00.123":  "nothing to hide, 12345 orders at 10:00:00.123",
		"GET /tokens/list 200":                           "GET /tokens/list 200",
		"Authorization: Bearer abcdefgh.ijk":             "Authorization: " + r,
		`{"authorization":"Basic YWJjZGVmZ2g=","n":1}`:   `{"authorization":"` + r + `","n":1}`,
		"with bearer abcdefghijkl.mnop":                  "with bearer " + r,
		"dsn=postgres://u:p@ss@db.example.com:5432/x":    "dsn=postgres://" + r + "@db.example.com:5432/x",
		"token " + jwt + " is bad":                       "token " + r + " is bad",
		"key: " + key + " end":                           "key: " + r + " end",
		"half: -----BEGIN " + "PRIVATE KEY-----\nMIIabc": "half: " + r,
		strings.Repeat("Ab1+", 16):                       r,
		"AKIA" + "ABCDEFGHIJKLMNOP":                      r,
		"xoxb" + "-1234567890-abc":                       r,
		"DB_PASSWORD=hunter2 PORT=1":                     "DB_PASSWORD=" + r + " PORT=1",
		`{"apiKey": "a b\"c", "n": 1}`:                   `{"apiKey": "` + r + `", "n": 1}`,
		`{\"client_secret\":\"abc\",\"n\":1}`:            `{\"client_secret\":\"` + r + `\",\"n\":1}`,
		"GET /x?access_token=abc&n=1":                    "GET /x?access_token=" + r + "&n=1",
		"mail to anna.b+c@mail.example.com now":          "mail to " + r + " now",
		"iban DE89 3704 0044 0532 0130 00 paid":          "iban " + r + " paid",
		"iban DE89370400440532013000":                    "iban " + r,
		"iban DE00370400440532013000":                    "iban DE00370400440532013000",
		"card 4111 1111 1111 1111 ok":                    "card " + r + " ok",
		"card 4111-1111-1111-1112":                       "card 4111-1111-1111-1112",
	} {
		got, count := redact(in)
		assert.Equal(t, want, got, in)
		assert.Equal(t, strings.Count(want, r), count, in)
	}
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
