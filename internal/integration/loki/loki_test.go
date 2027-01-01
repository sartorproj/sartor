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

package loki

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/agent/podlogs"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
)

// The tests in test/integration-env ask a real Loki. Here are its failures, and what is
// sent to it.

const (
	testPassword = "invented-password"
	testToken    = "invented-token"
)

func testSettings() map[string]string {
	return map[string]string{
		variableURL: "https://loki.example.com/prefix", variableUsername: "reader", variablePassword: testPassword, variableTenant: "team-a",
		variableNamespace: "namespace", variablePod: "pod", variableContainer: "container", variableLabel: "cluster", variableCluster: "one",
	}
}

type entry struct {
	at             time.Time
	pod, container string
	text           string
}

// fakeLoki answers every query with the same lines.
type fakeLoki struct {
	entries []entry
	labels  []string
	// answer is instead of the answer, unless it returns nil.
	answer func(query string) any
}

func (f *fakeLoki) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user, password, basic := r.BasicAuth()
	if (!basic || user != "reader" || password != testPassword) && r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "text-of-the-answer", http.StatusUnauthorized)
		return
	}
	if r.Header.Get("X-Scope-OrgID") != "team-a" {
		http.Error(w, "no org id", http.StatusUnauthorized)
		return
	}
	data := any(f.labels)
	if strings.HasSuffix(r.URL.Path, "/query_range") {
		data = f.query(r)
	}
	answer := map[string]any{"status": "success"}
	if whole, ok := data.(map[string]any); ok && whole["status"] != nil {
		answer = whole
	} else if data != nil {
		answer["data"] = data
	}
	_ = json.NewEncoder(w).Encode(answer)
}

func (f *fakeLoki) query(r *http.Request) any {
	if f.answer != nil {
		if answer := f.answer(r.FormValue("query")); answer != nil {
			return answer
		}
	}
	start, _ := strconv.ParseInt(r.FormValue("start"), 10, 64)
	end, _ := strconv.ParseInt(r.FormValue("end"), 10, 64)
	limit, _ := strconv.Atoi(r.FormValue("limit"))
	var found []entry
	for _, e := range f.entries {
		if at := e.at.UnixNano(); at >= start && at < end && !strings.Contains(r.FormValue("query"), "sartor-check") {
			found = append(found, e)
		}
	}
	slices.SortStableFunc(found, func(a, b entry) int { return b.at.Compare(a.at) })
	return streams(found[:min(limit, len(found))]...)
}

func streams(entries ...entry) map[string]any {
	result := make([]any, 0, len(entries))
	for _, e := range entries {
		text := e.text
		if len(text) > podlogs.MaxWhole {
			text = text[len(text)-endOfLong:]
		}
		line := fmt.Sprintf("%d %s", len(e.text), base64.StdEncoding.EncodeToString([]byte(text)))
		result = append(result, map[string]any{
			"stream": map[string]any{"pod": e.pod, "container": e.container}, "values": [][]string{{strconv.FormatInt(e.at.UnixNano(), 10), line}},
		})
	}
	return map[string]any{"resultType": "streams", "result": result}
}

func logQuery() integration.LogQuery {
	return integration.LogQuery{
		Cluster: "one", Namespace: "apps", Pods: []string{"web-1", "web-2"}, Container: "app",
		From: integrationtest.Now.Add(-20 * time.Minute), To: integrationtest.Now, MaxLines: 50, MaxBytes: 8 << 10,
	}
}

func numbered(count int) []entry {
	out := make([]entry, 0, count)
	for i := range count {
		out = append(out, entry{at: integrationtest.Now.Add(-time.Duration(i) * time.Second), pod: "web-1", container: "app", text: fmt.Sprint("line ", i)})
	}
	return out
}

func TestProvider(t *testing.T) {
	f := &fakeLoki{entries: numbered(130), labels: []string{"namespace", "pod"}}
	secret := "hunter2" + "hunter2"
	f.entries[3].text = "connecting to postgres://shop:" + secret + "@db.example.com/shop"
	f.entries[4].text = "order of anna@example.com"
	f.entries[5].pod = "web-2"
	logs := &integrationtest.Logs{Query: logQuery(), Secrets: []string{secret, "anna@example.com"}}

	login, token := testSettings(), testSettings()
	delete(token, variableUsername)
	delete(token, variablePassword)
	token[variableToken] = testToken
	t.Run("username", func(t *testing.T) {
		integrationtest.Run(t, integrationtest.Case{Provider: Provider, Settings: login, Instead: map[string]string{variableToken: testToken}, Service: f, Logs: logs})
	})
	t.Run("token", func(t *testing.T) {
		instead := map[string]string{variableUsername: "reader", variablePassword: testPassword}
		integrationtest.Run(t, integrationtest.Case{Provider: Provider, Settings: token, Instead: instead, Service: f, Logs: logs})
	})
}

func newLogs(t *testing.T, f http.Handler, change func(map[string]string)) (*reader, *integrationtest.Fake) {
	t.Helper()
	server := integrationtest.NewFake(t, f)
	settings := testSettings()
	if change != nil {
		change(settings)
	}
	got := Provider.Configure(func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, server.Deps())
	require.NoError(t, got.Err)
	return got.Instance.(*reader), server
}

func forms(t *testing.T, sent []integrationtest.Request) (out []map[string]string) {
	t.Helper()
	for _, s := range sent {
		r, err := http.NewRequestWithContext(t.Context(), s.Method, s.URL.String(), strings.NewReader(string(s.Body)))
		require.NoError(t, err)
		r.Header = s.Header
		require.NoError(t, r.ParseForm())
		form := map[string]string{}
		for name := range r.PostForm {
			form[name] = r.PostForm.Get(name)
		}
		out = append(out, form)
	}
	return out
}

func TestSettings_Refused(t *testing.T) {
	for name, change := range map[string]struct {
		variable, value string
	}{
		"label":    {variableNamespace, `namespace="x"} |= "`},
		"dots":     {variablePod, "k8s.pod.name"},
		"the same": {variableContainer, "pod"},
		"tenant":   {variableTenant, "a\r\nX-Other: b"},
		"token":    {variableToken, testToken},
		"cluster":  {variableCluster, "a\nb"},
		"address":  {variableURL, "https://reader:" + testPassword + "@loki.example.com"},
	} {
		settings := testSettings()
		settings[change.variable] = change.value
		got := Provider.Configure(func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, integration.Deps{})
		require.ErrorContains(t, got.Err, change.variable, name)
		assert.NotContains(t, got.Err.Error(), testPassword)
	}
}

func TestLogs_Request(t *testing.T) {
	f := &fakeLoki{entries: numbered(3)}
	r, server := newLogs(t, f, nil)
	q := logQuery()
	q.Pods = []string{"web.1", "web-2"}
	f.entries[0].pod, f.entries[1].pod, f.entries[2].pod = "web.1", "web.1", "web.1"
	_, err := r.Logs(t.Context(), q)
	require.NoError(t, err)
	sent := server.Requests()
	require.Len(t, sent, 1)
	assert.Equal(t, "https://loki.example.com/prefix/loki/api/v1/query_range", sent[0].URL.String(), "names are only in the body")
	assert.Equal(t, "team-a", sent[0].Header.Get("X-Scope-OrgID"))
	form := forms(t, sent)[0]
	assert.Equal(t, `{namespace="apps", cluster=~"one|", pod=~"web\\.1|web-2", container="app"} | keep pod, container | `+wrapped, form["query"])
	assert.Equal(t, "backward", form["direction"])
	assert.Equal(t, strconv.FormatInt(q.To.UnixNano()+1, 10), form["end"], "Loki leaves the end out")

	// No name of a cluster ends the text that it is in.
	r.cluster = ""
	for _, name := range []string{`a"} |= "b`, `a\`, "a`b", "é"} {
		q.Cluster = name
		_, err := r.Logs(t.Context(), q)
		require.NoError(t, err)
		assert.Contains(t, forms(t, server.Requests())[0]["query"], "cluster="+strconv.Quote(name)+", pod=~")
	}
}

// In a filter, Loki doesn't match a missing label with a pattern.
func TestLogs_Filter(t *testing.T) {
	r, server := newLogs(t, &fakeLoki{}, nil)
	_, err := r.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	sent := forms(t, server.Requests())
	require.Greater(t, len(sent), 1)
	assert.True(t, strings.HasPrefix(sent[1]["query"], `{namespace="apps"} | (cluster="one" or cluster="") | pod=~"web-1|web-2" | container="app" | keep`), sent[1]["query"])
}

func TestLogs_Invalid(t *testing.T) {
	r, server := newLogs(t, &fakeLoki{}, nil)
	for name, change := range map[string]func(*integration.LogQuery){
		"namespace": func(q *integration.LogQuery) { q.Namespace = `apps"} |= "` },
		"nothing":   func(q *integration.LogQuery) { q.Namespace = "" },
		"pod":       func(q *integration.LogQuery) { q.Pods = []string{"web-1", ".*"} },
		"container": func(q *integration.LogQuery) { q.Container = "a b" },
		"cluster":   func(q *integration.LogQuery) { q.Cluster = "a\nb" },
		"none":      func(q *integration.LogQuery) { q.Cluster = "" },
	} {
		q := logQuery()
		change(&q)
		_, err := r.Logs(t.Context(), q)
		require.ErrorIs(t, err, integration.ErrRejected, name)
	}
	assert.Empty(t, server.Requests())
}

func TestLogs_Paging(t *testing.T) {
	q := logQuery()
	q.MaxLines, q.MaxBytes = 0, 0
	f := &fakeLoki{entries: numbered(450)}
	r, server := newLogs(t, f, nil)
	got, err := r.Logs(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, got.Lines, integration.MaxLogLines)
	assert.Equal(t, "line 199", got.Lines[0].Text)
	assert.Equal(t, "line 0", got.Lines[199].Text)
	assert.True(t, got.Truncated)
	assert.Len(t, server.Requests(), 4)

	f.entries = numbered(120)
	got, err = r.Logs(t.Context(), q)
	require.NoError(t, err)
	assert.Len(t, got.Lines, 120)
	assert.False(t, got.Truncated)

	// Pages end between lines of the same time, also if those are equal.
	f.entries = numbered(150)
	for i := range f.entries {
		f.entries[i].at = integrationtest.Now.Add(-time.Duration(i/7) * time.Second)
		f.entries[i].text = fmt.Sprint("line ", i/2)
	}
	got, err = r.Logs(t.Context(), q)
	require.NoError(t, err)
	assert.Len(t, got.Lines, 150)
	assert.False(t, got.Truncated)

	// With more in one nanosecond than fit into a page, what is before them isn't known.
	for i := range f.entries {
		f.entries[i].at = integrationtest.Now
	}
	got, err = r.Logs(t.Context(), q)
	require.NoError(t, err)
	assert.Len(t, got.Lines, page)
	assert.True(t, got.Truncated)
}

func TestLogs_TooLarge(t *testing.T) {
	f := &fakeLoki{entries: numbered(220)}
	for i := smallPage; i < len(f.entries); i++ {
		f.entries[i].text = strings.Repeat("x y ", 7<<10)
	}
	r, server := newLogs(t, f, nil)
	q := logQuery()
	q.MaxLines, q.MaxBytes = 0, 0
	got, err := r.Logs(t.Context(), q)
	require.NoError(t, err)
	assert.Greater(t, len(got.Lines), smallPage)
	assert.True(t, got.Truncated)
	sent := forms(t, server.Requests())
	limits := make([]string, 0, len(sent))
	for _, form := range sent {
		limits = append(limits, form["limit"])
	}
	assert.Equal(t, []string{"20", "100", "20"}, limits[:3])

	// The first lines of the largest size fit too.
	f.entries = numbered(30)
	for i := range f.entries {
		f.entries[i].text = strings.Repeat("x", podlogs.MaxWhole)
	}
	require.NoError(t, second(r.Logs(t.Context(), q)))
}

func second[T any](_ T, err error) error { return err }

func TestLogs_Partial(t *testing.T) {
	warned := func(data any) any {
		return map[string]any{"status": "success", "data": data, "warnings": []string{"text-of-the-answer"}}
	}
	f := &fakeLoki{answer: func(string) any { return warned(streams(numbered(1)...)) }}
	r, _ := newLogs(t, f, nil)
	got, err := r.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	assert.Len(t, got.Lines, 1)
	assert.True(t, got.Truncated)

	f.answer = func(string) any { return warned(streams()) }
	err = second(r.Logs(t.Context(), logQuery()))
	require.ErrorIs(t, err, integration.ErrUnavailable, "it can't be said that there are none")
	assert.NotContains(t, err.Error(), "text-of-the-answer")
}

// Answers that Loki wouldn't send to this query are no logs of these pods.
func TestLogs_StrangeAnswers(t *testing.T) {
	line := numbered(1)[0]
	pod, container, early := line, line, line
	pod.pod, container.container, early.at = "db-1", "side", logQuery().From.Add(-1)
	for name, answer := range map[string]any{
		"metrics": map[string]any{"resultType": "matrix", "result": []any{}}, "pod": streams(pod), "container": streams(container), "time": streams(early),
		"line":   map[string]any{"resultType": "streams", "result": []any{map[string]any{"stream": map[string]any{"pod": "web-1", "container": "app"}, "values": [][]string{{"1", "plain"}}}}},
		"failed": map[string]any{"status": "error", "data": streams(line)},
	} {
		r, _ := newLogs(t, &fakeLoki{answer: func(string) any { return answer }}, nil)
		require.ErrorIs(t, second(r.Logs(t.Context(), logQuery())), integration.ErrUnavailable, name)
	}
}

func TestErrors_SayWhatToSet(t *testing.T) {
	r, _ := newLogs(t, &fakeLoki{}, func(s map[string]string) { delete(s, variableTenant) })
	err := r.Check(t.Context())
	require.ErrorIs(t, err, integration.ErrUnauthorized)
	require.ErrorContains(t, err, variableTenant)

	r, _ = newLogs(t, &fakeLoki{labels: []string{"k8s_namespace_name"}}, nil)
	require.ErrorContains(t, r.Check(t.Context()), variableNamespace)
	r, _ = newLogs(t, &fakeLoki{}, nil)
	require.NoError(t, r.Check(t.Context()), "an empty Loki works")

	// An old Loki has the labels, but doesn't know the query.
	r, _ = newLogs(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/query_range") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":["namespace"]}`))
	}), nil)
	require.ErrorIs(t, r.Check(t.Context()), integration.ErrRejected)

	gone := integrationtest.NewFake(t, http.NotFoundHandler())
	settings := testSettings()
	got := Provider.Configure(func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, gone.Deps())
	err = got.Instance.Check(t.Context())
	require.ErrorIs(t, err, integration.ErrGone)
	require.ErrorContains(t, err, variableURL)
}
