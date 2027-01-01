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

package clickhouse

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
)

// The tests in test/integration-env ask a real ClickHouse. Here are its failures, and what
// is sent to it.

const testPassword = "invented-password"

func testSettings() map[string]string {
	settings := map[string]string{
		variableURL: "https://clickhouse.example.com:8443", variableUsername: "reader", variablePassword: testPassword,
		variableSeconds: "TimestampTime", variableCluster: "one",
	}
	for _, s := range Provider.Descriptor.Settings {
		if s.Default != "" {
			settings[s.Variable] = s.Default
		}
	}
	return settings
}

type entry struct {
	at             time.Time
	pod, container string
	text           string
}

// fakeClickHouse answers every query for logs with the same lines.
type fakeClickHouse struct {
	entries []entry
	counts  map[string]string
	// code is the error for queries with this text.
	code   int
	failed string
	// lines changes a row.
	change func(map[string]any)
}

func (f *fakeClickHouse) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	refuse := func(status, code int) {
		w.Header().Set("X-ClickHouse-Exception-Code", strconv.Itoa(code))
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "Code: %d. DB::Exception: text-of-the-answer %s", code, testPassword)
	}
	if user, password, _ := r.BasicAuth(); user != "reader" || password != testPassword {
		refuse(http.StatusForbidden, 516)
		return
	}
	query := r.FormValue("query")
	if f.code != 0 && (strings.Contains(query, f.failed) || strings.Contains(r.URL.RawQuery, f.failed)) {
		refuse(http.StatusInternalServerError, f.code)
		return
	}
	rows := []any{}
	if strings.Contains(query, "count()) AS all") {
		counts := map[string]any{"all": "0", "named": "0", "pods": "0", "no_cluster": "0", "no_container": "0"}
		for name, value := range f.counts {
			counts[name] = value
		}
		rows = append(rows, counts)
	} else if r.FormValue("param_namespace") == "apps" {
		rows = f.rows(r)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"meta": []any{}, "data": rows, "rows": len(rows)})
}

func (f *fakeClickHouse) rows(r *http.Request) []any {
	from, _ := strconv.ParseInt(r.FormValue("param_from"), 10, 64)
	to, _ := strconv.ParseInt(r.FormValue("param_to"), 10, 64)
	limit, _ := strconv.Atoi(r.FormValue("param_limit"))
	found := slices.DeleteFunc(slices.Clone(f.entries), func(e entry) bool { return e.at.UnixNano() < from || e.at.UnixNano() > to })
	slices.SortStableFunc(found, func(a, b entry) int { return b.at.Compare(a.at) })
	found = found[:min(limit, len(found))]
	rows := make([]any, 0, len(found))
	for _, e := range found {
		row := map[string]any{
			"time": strconv.FormatInt(e.at.UnixNano(), 10), "pod": e.pod, "container": e.container, "size": strconv.Itoa(len(e.text)),
			"text": base64.StdEncoding.EncodeToString([]byte(e.text)), "found": strconv.Itoa(len(found)),
		}
		if f.change != nil {
			f.change(row)
		}
		rows = append(rows, row)
	}
	return rows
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
	f := &fakeClickHouse{entries: numbered(130)}
	secret := "hunter2" + "hunter2"
	f.entries[3].text = "connecting to postgres://shop:" + secret + "@db.example.com/shop"
	f.entries[4].text = "order of anna@example.com"
	f.entries[5].pod = "web-2"
	integrationtest.Run(t, integrationtest.Case{
		Provider: Provider, Settings: testSettings(), Service: f,
		Logs: &integrationtest.Logs{Query: logQuery(), Secrets: []string{secret, "anna@example.com"}},
	})
}

func configure(settings map[string]string, deps integration.Deps) integration.Configured {
	return Provider.Configure(func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, deps)
}

func newLogs(t *testing.T, f http.Handler, change func(map[string]string)) (*reader, *integrationtest.Fake) {
	t.Helper()
	server := integrationtest.NewFake(t, f)
	settings := testSettings()
	if change != nil {
		change(settings)
	}
	got := configure(settings, server.Deps())
	require.NoError(t, got.Err)
	return got.Instance.(*reader), server
}

// sentForm returns the fields of a request.
func sentForm(t *testing.T, sent integrationtest.Request) map[string]string {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), sent.Method, sent.URL.String(), strings.NewReader(string(sent.Body)))
	r.Header = sent.Header
	require.NoError(t, r.ParseMultipartForm(1<<20))
	out := map[string]string{}
	for name, values := range r.MultipartForm.Value {
		out[name] = values[0]
	}
	return out
}

func second[T any](_ T, err error) error { return err }

// What is part of the query has only letters that can't end a name.
func TestSettings_Refused(t *testing.T) {
	for variable, values := range map[string][]string{
		variableDatabase:  {"a.b", "a`; DROP TABLE x", "1a", "a-b"},
		variableTable:     {"otel.otel_logs", "otel_logs FINAL", "a`b"},
		variableTime:      {"Timestamp)", "now()", "ResourceAttributes['time']"},
		variableSeconds:   {"a b"},
		variableBody:      {"concat(Body, x)", "Body`"},
		variableNamespace: {"a.b", "toString(a)", "a['b'", "a['b']['c']", `a['b\']`, "a['b' OR '1'='1']", "a[1]", "a['']", "a[\"b\"]", "a['b\nc']"},
		variablePod:       {"pod OR 1", "pod\n"},
		variableURL:       {"clickhouse:8123", "https://reader:" + testPassword + "@clickhouse.example.com"},
		variableCluster:   {"a\x00b"},
	} {
		for _, value := range values {
			settings := testSettings()
			settings[variable] = value
			got := configure(settings, integration.Deps{})
			if strings.TrimSpace(value) != value && got.Err == nil {
				continue // Spaces around a value are removed first.
			}
			require.ErrorContains(t, got.Err, variable, value)
			assert.NotContains(t, got.Err.Error(), testPassword)
		}
	}
}

func TestLogs_Request(t *testing.T) {
	f := &fakeClickHouse{entries: numbered(2)}
	r, server := newLogs(t, f, func(s map[string]string) {
		s[variablePod] = "pod"
		s[variableContainer] = "labels['app.name {x:String}']"
	})
	require.NoError(t, second(r.Logs(t.Context(), logQuery())))
	sent := server.Requests()
	require.Len(t, sent, 1)
	assert.Equal(t, "2", sent[0].URL.Query().Get("readonly"))
	assert.NotContains(t, sent[0].URL.String(), "web-1", "names are only in the body")
	form := sentForm(t, sent[0])
	query := form["query"]
	assert.Contains(t, query, "FROM `default`.`otel_logs` AS sartor_source")
	assert.Contains(t, query, "sartor_source.`ResourceAttributes`[{key_namespace:String}] = {namespace:String} AND sartor_source.`pod` IN {pods:Array(String)} "+
		"AND sartor_source.`labels`[{key_container:String}] = {container:String}", "a column with the name of a result is still the column")
	assert.Contains(t, query, "sartor_source.`TimestampTime` >= toDateTime({from_second:Int64})")
	assert.NotContains(t, query, "apps")
	assert.Equal(t, "['web-1','web-2']", form["param_pods"])
	assert.Equal(t, "app.name {x:String}", form["param_key_container"])
	assert.Equal(t, "['one','']", form["param_clusters"], "those without a cluster are of this one")

	q := logQuery()
	q.Cluster = `a'] OR 1 \`
	require.NoError(t, second(r.Logs(t.Context(), q)))
	form = sentForm(t, server.Requests()[0])
	assert.Equal(t, `['a\'] OR 1 \\']`, form["param_clusters"])
	assert.Equal(t, query, form["query"])
}

func TestLogs_Invalid(t *testing.T) {
	r, server := newLogs(t, &fakeClickHouse{}, nil)
	for name, change := range map[string]func(*integration.LogQuery){
		"namespace": func(q *integration.LogQuery) { q.Namespace = "apps' OR 1=1" },
		"pod":       func(q *integration.LogQuery) { q.Pods = []string{"web-1", "%"} },
		"container": func(q *integration.LogQuery) { q.Container = "a b" },
		"cluster":   func(q *integration.LogQuery) { q.Cluster = "a\nb" },
		"none":      func(q *integration.LogQuery) { q.Cluster = "" },
	} {
		q := logQuery()
		change(&q)
		require.ErrorIs(t, second(r.Logs(t.Context(), q)), integration.ErrRejected, name)
	}
	assert.Empty(t, server.Requests())
}

func TestLogs_Limits(t *testing.T) {
	q := logQuery()
	q.MaxLines, q.MaxBytes = 0, 0
	f := &fakeClickHouse{entries: numbered(450)}
	r, _ := newLogs(t, f, nil)
	got, err := r.Logs(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, got.Lines, integration.MaxLogLines)
	assert.Equal(t, "line 199", got.Lines[0].Text)
	assert.True(t, got.Truncated)

	f.entries = numbered(120)
	got, err = r.Logs(t.Context(), q)
	require.NoError(t, err)
	assert.Len(t, got.Lines, 120)
	assert.False(t, got.Truncated)
	f.change = func(row map[string]any) { row["found"] = "121" }
	got, err = r.Logs(t.Context(), q)
	require.NoError(t, err)
	assert.True(t, got.Truncated, "ClickHouse left some out, because they are too large together")
}

func TestLogs_StrangeAnswers(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"pod": func(row map[string]any) { row["pod"] = "db-1" }, "time": func(row map[string]any) { row["time"] = "1" },
		"no time": func(row map[string]any) { delete(row, "time") }, "text": func(row map[string]any) { row["text"] = "%" },
	} {
		r, _ := newLogs(t, &fakeClickHouse{entries: numbered(1), change: change}, nil)
		require.ErrorIs(t, second(r.Logs(t.Context(), logQuery())), integration.ErrUnavailable, name)
	}
}

// The code says more than the status, which is 500 here for all of them.
func TestErrors_SayWhatToSet(t *testing.T) {
	for code, want := range map[int]struct {
		code integration.Code
		text string
	}{
		516: {integration.CodeUnauthorized, variablePassword}, 497: {integration.CodeUnauthorized, "SELECT"}, 81: {integration.CodeRejected, variableDatabase},
		60: {integration.CodeRejected, variableTable}, 47: {integration.CodeRejected, "_COLUMN"}, 386: {integration.CodeRejected, "type"},
		159: {integration.CodeUnavailable, variableSeconds}, 241: {integration.CodeUnavailable, "overloaded"}, 201: {integration.CodeRateLimited, ""},
		452: {integration.CodeRejected, "max_execution_time"}, 999: {integration.CodeUnavailable, "500"},
	} {
		r, server := newLogs(t, &fakeClickHouse{code: code}, nil)
		err := r.Check(t.Context())
		assert.Equal(t, want.code, integration.CodeOf(err), code)
		require.ErrorContains(t, err, want.text)
		assert.NotContains(t, err.Error(), "text-of-the-answer")
		assert.NotContains(t, err.Error(), testPassword)
		assert.Len(t, server.Requests(), 1)
	}
}

// A user with readonly=1 can't even say that a query only reads.
func TestReadOnlyUser(t *testing.T) {
	r, server := newLogs(t, &fakeClickHouse{entries: numbered(3), code: codeReadOnly, failed: "max_execution_time"}, nil)
	got, err := r.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	assert.Len(t, got.Lines, 3)
	sent := server.Requests()
	require.Len(t, sent, 2)
	assert.Equal(t, "wait_end_of_query=1", sent[1].URL.RawQuery)
}

func TestExplain(t *testing.T) {
	for name, test := range map[string]struct {
		counts map[string]string
		want   string
	}{
		"nothing at all": {nil, ""},
		"others":         {map[string]string{"all": "9", "pods": "9"}, ""},
		"no cluster":     {map[string]string{"all": "9", "pods": "9", "no_cluster": "3"}, variableColumn},
		"no container":   {map[string]string{"all": "9", "pods": "9", "no_container": "3"}, variableContainer},
		"no pod":         {map[string]string{"all": "9"}, variablePod},
	} {
		r, _ := newLogs(t, &fakeClickHouse{counts: test.counts}, func(s map[string]string) { delete(s, variableCluster) })
		got, err := r.Logs(t.Context(), logQuery())
		assert.Empty(t, got.Lines)
		if test.want == "" {
			require.NoError(t, err, name)
			continue
		}
		require.ErrorIs(t, err, integration.ErrRejected, name)
		require.ErrorContains(t, err, test.want, name)
	}
}

func TestCheck_Columns(t *testing.T) {
	for want, counts := range map[string]map[string]string{
		variableNamespace: {"all": "9"},
		variablePod:       {"all": "9", "named": "8"},
		variableContainer: {"all": "9", "named": "8", "pods": "8", "no_container": "8"},
		variableColumn:    {"all": "9", "named": "8", "pods": "8", "no_cluster": "8"},
	} {
		f := &fakeClickHouse{counts: counts}
		r, _ := newLogs(t, f, func(s map[string]string) { delete(s, variableCluster) })
		require.ErrorContains(t, r.Check(t.Context()), want)
	}
	f := &fakeClickHouse{counts: map[string]string{"all": "9", "named": "8", "pods": "8", "no_cluster": "8"}}
	r, _ := newLogs(t, f, nil)
	require.NoError(t, r.Check(t.Context()), "the cluster is known")
}
