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

package integrationenv

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/clickhouse"
	"github.com/sartorproj/sartor/internal/integration/loki"
	"github.com/sartorproj/sartor/internal/safehttp"
)

// logLine is a line that a collector reads from a container.
type logLine struct {
	at                                 time.Time
	cluster, namespace, pod, container string
	text                               string
}

// logStore is a place that logs are in, with the settings to read them.
type logStore struct {
	provider integration.Provider
	settings map[string]string
	write    func(t *testing.T, lines []logLine)
	// columns are the settings for the namespace, pod, container and cluster.
	columns [4]string
	// absent is the name of a column that no log has.
	absent string
	// wrong has settings that the service refuses.
	wrong map[string]string
}

func (s logStore) with(changes map[string]string) map[string]string {
	settings := maps.Clone(s.settings)
	maps.Copy(settings, changes)
	return settings
}

func (s logStore) reader(t *testing.T, changes map[string]string) logSource {
	t.Helper()
	return logReader(t, s.provider, s.with(changes))
}

// logSource is what every provider with logs is.
type logSource interface {
	integration.Instance
	integration.LogReader
}

// logReader is set up as the server does it, with a network that an operator allows.
func logReader(t *testing.T, p integration.Provider, settings map[string]string) logSource {
	t.Helper()
	networks := safehttp.Networks{Allowed: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}}
	got := p.Configure(func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, integration.Deps{
		HTTP: safehttp.NewClient(networks, nil, "sartor/test"), Clock: time.Now, Log: logr.Discard(),
	})
	require.NoError(t, got.Err)
	return got.Instance.(logSource)
}

// post sends a request that has to succeed.
func post(t *testing.T, address string, header map[string]string, body []byte) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, address, bytes.NewReader(body))
	require.NoError(t, err)
	for name, value := range header {
		r.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(r)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Less(t, response.StatusCode, 300, "%s: %s", address, answer)
}

func postJSON(t *testing.T, address string, header map[string]string, body any) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	all := map[string]string{"Content-Type": "application/json"}
	maps.Copy(all, header)
	post(t, address, all, raw)
}

// toCollector sends lines with the attributes that the collector adds in Kubernetes.
func toCollector(address string) func(*testing.T, []logLine) {
	return func(t *testing.T, lines []logLine) {
		t.Helper()
		for some := range slices.Chunk(lines, 50) {
			resources := make([]any, 0, len(some))
			for _, l := range some {
				var attributes []any
				for name, value := range map[string]string{"k8s.cluster.name": l.cluster, "k8s.namespace.name": l.namespace, "k8s.pod.name": l.pod, "k8s.container.name": l.container} {
					if value != "" {
						attributes = append(attributes, map[string]any{"key": name, "value": map[string]any{"stringValue": value}})
					}
				}
				record := map[string]any{"timeUnixNano": strconv.FormatInt(l.at.UnixNano(), 10), "body": map[string]any{"stringValue": l.text}}
				resources = append(resources, map[string]any{"resource": map[string]any{"attributes": attributes}, "scopeLogs": []any{map[string]any{"logRecords": []any{record}}}})
			}
			postJSON(t, address+"/v1/logs", nil, map[string]any{"resourceLogs": resources})
		}
	}
}

// toLoki sends lines as Promtail and Alloy do. Only what is in labels becomes a label of
// the stream, and the rest structured metadata.
func toLoki(address, tenant string, labels ...string) func(*testing.T, []logLine) {
	return func(t *testing.T, lines []logLine) {
		t.Helper()
		streams := make([]any, 0, len(lines))
		for _, l := range lines {
			stream, metadata := map[string]string{"job": "test"}, map[string]string{}
			for name, value := range map[string]string{"cluster": l.cluster, "namespace": l.namespace, "pod": l.pod, "container": l.container} {
				switch {
				case value == "":
				case slices.Contains(labels, name):
					stream[name] = value
				default:
					metadata[name] = value
				}
			}
			streams = append(streams, map[string]any{"stream": stream, "values": []any{[]any{strconv.FormatInt(l.at.UnixNano(), 10), l.text, metadata}}})
		}
		for some := range slices.Chunk(streams, 50) {
			postJSON(t, address+"/loki/api/v1/push", map[string]string{"X-Scope-OrgID": tenant}, map[string]any{"streams": some})
		}
	}
}

// clickhouseAdmin runs a statement as the user that owns everything.
func clickhouseAdmin(t *testing.T, c client.Client, statement string) {
	t.Helper()
	post(t, nodePort(t, c, 30123), map[string]string{
		"X-ClickHouse-User": "sartor", "X-ClickHouse-Key": credential(t, c, "clickhouse-password"),
	}, []byte(statement))
}

// toOwnTable writes into a table with other columns than those of the collector.
func toOwnTable(c client.Client) func(*testing.T, []logLine) {
	return func(t *testing.T, lines []logLine) {
		t.Helper()
		rows := make([]string, 0, len(lines))
		for _, l := range lines {
			encoded := func(s string) string { return "base64Decode('" + base64.StdEncoding.EncodeToString([]byte(s)) + "')" }
			rows = append(rows, fmt.Sprintf("(fromUnixTimestamp64Nano(%d), fromUnixTimestamp(%d), %s, %s, %s, map('container', %s), %s)",
				l.at.UnixNano(), l.at.Unix(), encoded(l.cluster), encoded(l.namespace), encoded(l.pod), encoded(l.container), encoded(l.text)))
		}
		for some := range slices.Chunk(rows, 20) {
			clickhouseAdmin(t, c, "INSERT INTO example_logs.`select` VALUES "+strings.Join(some, ","))
		}
	}
}

// logStores returns every way in which logs get into Loki and ClickHouse.
func logStores(t *testing.T, c client.Client) map[string]logStore {
	t.Helper()
	lokiURL, clickURL, collector := nodePort(t, c, 30310), nodePort(t, c, 30123), nodePort(t, c, 30318)
	password := credential(t, c, "clickhouse-password")
	clickhouseAdmin(t, c, "CREATE DATABASE IF NOT EXISTS example_logs")
	// The names of the columns are words of SQL, and some are those of results in the query.
	clickhouseAdmin(t, c, "CREATE TABLE IF NOT EXISTS example_logs.`select` (`time` DateTime64(9), `from` DateTime, `cluster` LowCardinality(Nullable(String)), "+
		"`where` LowCardinality(String), `sartor_pod` String, `labels` Map(String, String), `sartor_size` Nullable(String)) ENGINE = MergeTree PARTITION BY toDate(`from`) ORDER BY (`where`, `from`)")

	columns := [4]string{"SARTOR_LOKI_NAMESPACE_LABEL", "SARTOR_LOKI_POD_LABEL", "SARTOR_LOKI_CONTAINER_LABEL", "SARTOR_LOKI_CLUSTER_LABEL"}
	wrongTenant := map[string]string{"SARTOR_LOKI_TENANT": ""}
	clickColumns := [4]string{"SARTOR_CLICKHOUSE_NAMESPACE_COLUMN", "SARTOR_CLICKHOUSE_POD_COLUMN", "SARTOR_CLICKHOUSE_CONTAINER_COLUMN", "SARTOR_CLICKHOUSE_CLUSTER_COLUMN"}
	wrongPassword := map[string]string{"SARTOR_CLICKHOUSE_PASSWORD": "a-wrong-password"}
	return map[string]logStore{
		"Loki with labels": {
			provider: loki.Provider, write: toLoki(lokiURL, "labels", "cluster", "namespace", "pod", "container"), columns: columns, absent: "nothing", wrong: wrongTenant,
			settings: map[string]string{"SARTOR_LOKI_URL": lokiURL, "SARTOR_LOKI_TENANT": "labels"},
		},
		"Loki with structured metadata": {
			provider: loki.Provider, write: toLoki(lokiURL, "metadata", "namespace"), columns: columns, absent: "nothing", wrong: wrongTenant,
			settings: map[string]string{"SARTOR_LOKI_URL": lokiURL, "SARTOR_LOKI_TENANT": "metadata"},
		},
		"Loki with the collector": {
			provider: loki.Provider, write: toCollector(collector), columns: columns, absent: "nothing", wrong: wrongTenant,
			settings: map[string]string{
				"SARTOR_LOKI_URL": lokiURL, "SARTOR_LOKI_TENANT": "collector", "SARTOR_LOKI_NAMESPACE_LABEL": "k8s_namespace_name", "SARTOR_LOKI_POD_LABEL": "k8s_pod_name",
				"SARTOR_LOKI_CONTAINER_LABEL": "k8s_container_name", "SARTOR_LOKI_CLUSTER_LABEL": "k8s_cluster_name",
			},
		},
		"ClickHouse with the collector": {
			provider: clickhouse.Provider, write: toCollector(collector), columns: clickColumns, absent: "ResourceAttributes['nothing']", wrong: wrongPassword,
			settings: map[string]string{"SARTOR_CLICKHOUSE_URL": clickURL, "SARTOR_CLICKHOUSE_USERNAME": "sartor", "SARTOR_CLICKHOUSE_PASSWORD": password},
		},
		"ClickHouse with an own table": {
			provider: clickhouse.Provider, write: toOwnTable(c), columns: clickColumns, absent: "labels['nothing']", wrong: wrongPassword,
			settings: map[string]string{
				"SARTOR_CLICKHOUSE_URL": clickURL, "SARTOR_CLICKHOUSE_USERNAME": "sartor", "SARTOR_CLICKHOUSE_PASSWORD": password, "SARTOR_CLICKHOUSE_DATABASE": "example_logs",
				"SARTOR_CLICKHOUSE_TABLE": "select", "SARTOR_CLICKHOUSE_TIME_COLUMN": "time", "SARTOR_CLICKHOUSE_SECONDS_COLUMN": "from", "SARTOR_CLICKHOUSE_BODY_COLUMN": "sartor_size",
				"SARTOR_CLICKHOUSE_NAMESPACE_COLUMN": "where", "SARTOR_CLICKHOUSE_POD_COLUMN": "sartor_pod", "SARTOR_CLICKHOUSE_CONTAINER_COLUMN": "labels['container']", "SARTOR_CLICKHOUSE_CLUSTER_COLUMN": "cluster",
			},
		},
	}
}

// TestLogSources reads logs from the real Loki and ClickHouse, as they get there in
// different ways.
func TestLogSources(t *testing.T) {
	c := cluster(t)
	for name, store := range logStores(t, c) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testLogStore(t, store)
		})
	}
	t.Run("rights in ClickHouse", func(t *testing.T) { testClickHouseRights(t, c) })
	t.Run("login of Loki", func(t *testing.T) { testLokiLogin(t, c) })
}

// logStory has lines in a namespace of its own, so that the tests don't see those of
// others or of a run before.
type logStory struct {
	store logStore
	name  string
	start time.Time
	lines []logLine
}

func newLogStory(store logStore) *logStory {
	now := time.Now().UTC()
	return &logStory{store: store, name: fmt.Sprintf("story-%d", now.UnixNano()), start: now.Add(-10 * time.Minute).Truncate(time.Second)}
}

func (s *logStory) line(after time.Duration, text string) *logLine {
	s.lines = append(s.lines, logLine{at: s.start.Add(after), cluster: "one", namespace: s.name, pod: "web-1", container: "app", text: text})
	return &s.lines[len(s.lines)-1]
}

func (s *logStory) query() integration.LogQuery {
	return integration.LogQuery{Cluster: "one", Namespace: s.name, Pods: []string{"web-1"}, Container: "app", From: s.start, To: s.start.Add(9 * time.Minute)}
}

// written writes the lines, and waits until all can be read. The collector sends up to 50
// at once, in any order, so each of these has a line that is looked for.
func (s *logStory) written(t *testing.T) {
	t.Helper()
	all := s.lines
	s.lines = nil
	marks := 0
	for some := range slices.Chunk(all, 25) {
		s.lines = append(s.lines, some...)
		s.line(time.Duration(marks)*time.Second-time.Hour/12, "one that is looked for").pod = "mark-1"
		marks++
	}
	s.store.write(t, s.lines)
	q := s.query()
	q.Pods, q.From, q.To = []string{"mark-1"}, s.start.Add(-6*time.Minute), s.start
	reader := s.store.reader(t, nil)
	eventually(t, "the logs are there", time.Minute, func(ctx context.Context) error {
		got, err := reader.Logs(ctx, q)
		if err == nil && len(got.Lines) != marks {
			err = fmt.Errorf("there are %d of %d lines", len(got.Lines), marks)
		}
		return err
	})
}

func readLogs(t *testing.T, r logSource, q integration.LogQuery) integration.LogResult {
	t.Helper()
	got, err := r.Logs(t.Context(), q)
	require.NoError(t, err)
	return got
}

func logTexts(got integration.LogResult) []string {
	out := make([]string, 0, len(got.Lines))
	for _, l := range got.Lines {
		out = append(out, l.Text)
	}
	return out
}

func testLogStore(t *testing.T, store logStore) {
	r := store.reader(t, nil)

	t.Run("the time includes both ends", func(t *testing.T) {
		s := newLogStory(store)
		q := s.query()
		q.From, q.To = s.start.Add(time.Minute+123456789), s.start.Add(2*time.Minute+987654321)
		for name, at := range map[string]time.Time{"before": q.From.Add(-1), "first": q.From, "last": q.To, "after": q.To.Add(1)} {
			s.line(at.Sub(s.start), name)
		}
		s.written(t)
		got := readLogs(t, r, q)
		require.Equal(t, []string{"first", "last"}, logTexts(got))
		assert.True(t, got.Lines[0].Time.Equal(q.From))
		assert.True(t, got.Lines[1].Time.Equal(q.To))
		assert.False(t, got.Truncated)
	})

	t.Run("limits", func(t *testing.T) {
		s := newLogStory(store)
		for i := range 450 {
			s.line(time.Duration(i)*time.Second/2, fmt.Sprint("line ", i))
		}
		for i := range 90 {
			s.line(5*time.Minute, fmt.Sprint("together ", i)).pod = "together-1"
		}
		for i := range 30 {
			s.line(time.Duration(i)*time.Second, fmt.Sprint("few ", i)).pod = "few-1"
		}
		s.written(t)
		got := readLogs(t, r, s.query())
		want := make([]string, 0, integration.MaxLogLines)
		for i := range integration.MaxLogLines {
			want = append(want, fmt.Sprint("line ", 450-integration.MaxLogLines+i))
		}
		assert.Equal(t, want, logTexts(got))
		assert.True(t, got.Truncated)

		q := s.query()
		q.MaxLines = 7
		assert.Equal(t, want[len(want)-7:], logTexts(readLogs(t, r, q)))
		q.Pods = []string{"few-1"}
		q.MaxLines = 30
		got = readLogs(t, r, q)
		assert.Len(t, got.Lines, 30)
		assert.False(t, got.Truncated, "these are all")
		q.MaxLines = 29
		got = readLogs(t, r, q)
		assert.Equal(t, "few 1", got.Lines[0].Text)
		assert.True(t, got.Truncated)
		q.MaxLines, q.MaxBytes = 0, 20
		got = readLogs(t, r, q)
		assert.Less(t, len(got.Lines), 5)
		assert.True(t, got.Truncated)

		q = s.query()
		q.Pods = []string{"together-1"}
		got = readLogs(t, r, q)
		assert.Len(t, got.Lines, 90, "all of the same time")
		assert.ElementsMatch(t, slices.Compact(slices.Sorted(slices.Values(logTexts(got)))), logTexts(got), "none is there twice")
	})

	t.Run("long lines", func(t *testing.T) {
		s := newLogStory(store)
		long := "begin " + strings.Repeat("word ", 1000)
		s.line(0, long)
		s.line(time.Second, strings.Repeat("longer ", 6000))
		s.line(2*time.Second, strings.Repeat("longest ", 25000))
		s.line(3*time.Second, "short")
		for i := range 250 {
			s.line(time.Duration(i)*time.Second, fmt.Sprint(i, strings.Repeat(" 30 KB", 5000))).pod = "many-1"
		}
		s.written(t)
		got := readLogs(t, r, s.query())
		require.Len(t, got.Lines, 4)
		assert.True(t, strings.HasPrefix(got.Lines[0].Text, "begin word"))
		for _, l := range got.Lines {
			assert.LessOrEqual(t, len(l.Text), integration.MaxLogLine)
		}
		assert.NotContains(t, got.Lines[1].Text, "longer")
		assert.NotContains(t, got.Lines[2].Text, "longest")
		assert.Equal(t, "short", got.Lines[3].Text)

		q := s.query()
		q.Pods = []string{"many-1"}
		got = readLogs(t, r, q)
		require.NotEmpty(t, got.Lines)
		assert.True(t, strings.HasPrefix(got.Lines[len(got.Lines)-1].Text, "249 "), "the last ones are there")
		assert.True(t, got.Truncated)
		t.Logf("%d of 250 long lines", len(got.Lines))
		size := 0
		for _, l := range got.Lines {
			size += len(l.Text)
		}
		assert.LessOrEqual(t, size, integration.MaxLogBytes)
	})

	t.Run("containers and pods", func(t *testing.T) {
		s := newLogStory(store)
		s.line(0, "app")
		s.line(1, "proxy").container = "proxy"
		s.line(2, "second pod").pod = "web-2"
		s.line(3, "longer name").pod = "web-10"
		s.line(4, "other container").container = "app-2"
		s.line(5, "third pod").pod = "web-3.example"
		s.line(6, "like the third").pod = "web-3-example"
		s.written(t)
		q := s.query()
		assert.Equal(t, []string{"app"}, logTexts(readLogs(t, r, q)))
		q.Previous = true
		assert.Equal(t, []string{"app"}, logTexts(readLogs(t, r, q)), "the source can't tell which those are")
		q.Previous = false
		q.Pods = []string{"web-1", "web-2"}
		assert.Equal(t, []string{"app", "second pod"}, logTexts(readLogs(t, r, q)))
		q.Pods = []string{"web-3.example"}
		assert.Equal(t, []string{"third pod"}, logTexts(readLogs(t, r, q)), "a dot is only a dot")
		q.Pods, q.Container = []string{"web-1"}, ""
		got := readLogs(t, r, q)
		require.Equal(t, []string{"app", "proxy", "other container"}, logTexts(got))
		assert.Equal(t, "proxy", got.Lines[1].Container)
		assert.Equal(t, "web-1", got.Lines[1].Pod)
	})

	t.Run("secrets", func(t *testing.T) {
		s := newLogStory(store)
		password := "hunter" + "2hunter2"
		key := func(i int) string { return strings.Repeat(string(rune('a'+i)), 60) }
		s.line(0, "connecting to postgres://shop:"+password+"@db.example.com/shop")
		s.line(1, `{"user":"anna@example.com","password":"`+password+`"}`)
		s.line(2, "-----BEGIN "+"PRIVATE KEY-----")
		for i := range 12 {
			s.line(time.Duration(10+2*i), key(i))
			s.line(time.Duration(11+2*i), fmt.Sprint("proxied ", i)).container = "proxy"
		}
		s.line(100, "-----END "+"PRIVATE KEY-----")
		s.line(101, "\x1b[31mred\x1b[0m and ünïcode ✓ \"quoted\" `backtick` {{ .pod }} \\n")
		s.written(t)
		q := s.query()
		q.Container = ""
		all := readLogs(t, r, q)
		assert.Positive(t, all.Redacted)
		q.MaxLines = 9 // The key begins before these.
		for _, got := range []integration.LogResult{all, readLogs(t, r, q)} {
			text := strings.Join(logTexts(got), "\n")
			assert.NotContains(t, text, password)
			assert.NotContains(t, text, "anna@example.com")
			for i := range 12 {
				assert.NotContains(t, text, key(i))
			}
			assert.Contains(t, text, "proxied 11")
			assert.Contains(t, text, "red and ünïcode ✓ \"quoted\" `backtick` {{ .pod }} \\n")
		}
	})

	t.Run("clusters", func(t *testing.T) {
		s := newLogStory(store)
		strange := []string{`a"} or {x="`, "a' OR '1'='1", "a|one", ".*", `back\slash`, "`", "東京", "{{.pod}} {cluster:String}", "%", "a b"}
		s.line(0, "of one")
		s.line(1, "of two").cluster = "two"
		s.line(2, "of none").cluster = ""
		for i, name := range strange {
			s.line(time.Duration(10+i), name).cluster = name
		}
		s.written(t)
		q := s.query()
		assert.Equal(t, []string{"of one"}, logTexts(readLogs(t, r, q)))
		for _, name := range strange {
			q.Cluster = name
			got, err := r.Logs(t.Context(), q)
			require.NoError(t, err, name)
			assert.Equal(t, []string{name}, logTexts(got))
		}
		q.Cluster = "on."
		got, err := r.Logs(t.Context(), q)
		require.ErrorIs(t, err, integration.ErrRejected, "one line has no cluster, and could be of this one")
		require.ErrorContains(t, err, store.columns[3])
		assert.Empty(t, got.Lines)
		only := strings.TrimSuffix(strings.TrimSuffix(store.columns[3], "_LABEL"), "_COLUMN")
		q.Cluster = "three"
		assert.Equal(t, []string{"of none"}, logTexts(readLogs(t, store.reader(t, map[string]string{only: "three"}), q)))
		q.Cluster = "one"
		assert.Equal(t, []string{"of one"}, logTexts(readLogs(t, store.reader(t, map[string]string{only: "three"}), q)))
	})

	t.Run("nothing there", func(t *testing.T) {
		s := newLogStory(store)
		s.line(0, "here")
		s.written(t)
		for name, change := range map[string]func(*integration.LogQuery){
			"pod":       func(q *integration.LogQuery) { q.Pods = []string{"gone-1"} },
			"container": func(q *integration.LogQuery) { q.Container = "gone" },
			"namespace": func(q *integration.LogQuery) { q.Namespace = "gone" },
			"cluster":   func(q *integration.LogQuery) { q.Cluster = "gone" },
			"time":      func(q *integration.LogQuery) { q.From = q.From.Add(time.Minute) },
			"long ago":  func(q *integration.LogQuery) { q.From, q.To = q.From.AddDate(0, 0, -3), q.To.AddDate(0, 0, -3) },
		} {
			q := s.query()
			change(&q)
			got, err := r.Logs(t.Context(), q)
			require.NoError(t, err, name)
			assert.Empty(t, got.Lines, name)
			assert.False(t, got.Truncated, name)
		}
	})

	t.Run("names of columns", func(t *testing.T) {
		s := newLogStory(store)
		s.line(0, "here")
		s.written(t)
		require.NoError(t, r.Check(t.Context()))
		for _, variable := range store.columns {
			_, err := store.reader(t, map[string]string{variable: store.absent}).Logs(t.Context(), s.query())
			require.ErrorIs(t, err, integration.ErrRejected, variable)
			require.ErrorContains(t, err, variable)
		}
	})

	t.Run("failures", func(t *testing.T) { testLogFailures(t, store) })
}

func testLogFailures(t *testing.T, store logStore) {
	q := newLogStory(store).query()
	fails := func(t *testing.T, changes map[string]string, code integration.Code) {
		t.Helper()
		r := store.reader(t, changes)
		_, err := r.Logs(t.Context(), q)
		for _, err := range []error{err, r.Check(t.Context())} {
			require.Error(t, err)
			assert.Equal(t, code, integration.CodeOf(err), err)
			for name, value := range store.with(changes) {
				if strings.HasSuffix(name, "_PASSWORD") {
					assert.NotContains(t, err.Error(), value)
				}
			}
			t.Log(err)
		}
	}
	t.Run("wrong login", func(t *testing.T) { fails(t, store.wrong, integration.CodeUnauthorized) })

	address := strings.TrimSuffix(store.columns[0][:strings.Index(store.columns[0], "_NAMESPACE")], "_") + "_URL"
	t.Run("unreachable", func(t *testing.T) {
		closed := httptest.NewServer(http.NotFoundHandler())
		closed.Close()
		fails(t, map[string]string{address: closed.URL}, integration.CodeUnavailable)
	})
	t.Run("another service", func(t *testing.T) {
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>hello</html>") }))
		defer other.Close()
		fails(t, map[string]string{address: other.URL}, integration.CodeUnavailable)
	})
	t.Run("no answer", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = listener.Close() }()
		start := time.Now()
		fails(t, map[string]string{address: "http://" + listener.Addr().String()}, integration.CodeUnavailable)
		assert.Less(t, time.Since(start), 25*time.Second)
	})
}

// testClickHouseRights reads as users that may do less.
func testClickHouseRights(t *testing.T, c client.Client) {
	s := newLogStory(logStores(t, c)["ClickHouse with the collector"])
	s.line(0, "here")
	s.written(t)
	const password = "password-for-tests"
	for user, settings := range map[string]string{"example_reader": "", "example_readonly": "SETTINGS readonly = 1, max_execution_time = 8, cancel_http_readonly_queries_on_client_close = 1", "example_settings": "SETTINGS readonly = 2", "example_nothing": ""} {
		clickhouseAdmin(t, c, "CREATE USER OR REPLACE "+user+" IDENTIFIED BY '"+password+"' "+settings)
		if user != "example_nothing" {
			clickhouseAdmin(t, c, "GRANT SELECT ON default.otel_logs TO "+user)
		}
		r := s.store.reader(t, map[string]string{"SARTOR_CLICKHOUSE_USERNAME": user, "SARTOR_CLICKHOUSE_PASSWORD": password})
		got, err := r.Logs(t.Context(), s.query())
		if user == "example_nothing" {
			require.ErrorIs(t, err, integration.ErrUnauthorized)
			require.ErrorIs(t, r.Check(t.Context()), integration.ErrUnauthorized)
			assert.NotContains(t, err.Error(), password)
			continue
		}
		require.NoError(t, err, user)
		assert.Equal(t, []string{"here"}, logTexts(got), user)
		require.NoError(t, r.Check(t.Context()), user)
	}
	for variable, value := range map[string]string{
		"SARTOR_CLICKHOUSE_DATABASE": "nothing", "SARTOR_CLICKHOUSE_TABLE": "nothing", "SARTOR_CLICKHOUSE_BODY_COLUMN": "Nothing",
		"SARTOR_CLICKHOUSE_POD_COLUMN": "Body['pod']", "SARTOR_CLICKHOUSE_TIME_COLUMN": "Body",
	} {
		err := s.store.reader(t, map[string]string{variable: value}).Check(t.Context())
		require.ErrorIs(t, err, integration.ErrRejected, variable)
		t.Log(err)
	}
}

// testLokiLogin reads through a proxy that wants a login, because Loki itself has none.
func testLokiLogin(t *testing.T, c client.Client) {
	s := newLogStory(logStores(t, c)["Loki with labels"])
	s.line(0, "here")
	s.written(t)
	target, err := url.Parse(nodePort(t, c, 30310))
	require.NoError(t, err)
	const password, token = "password-for-tests", "token-for-tests"
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, given, _ := r.BasicAuth(); (user != "sartor" || given != password) && r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "no: "+r.Header.Get("Authorization"), http.StatusUnauthorized)
			return
		}
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/logs")
		httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
	}))
	defer proxy.Close()
	for name, login := range map[string]map[string]string{
		"basic":          {"SARTOR_LOKI_USERNAME": "sartor", "SARTOR_LOKI_PASSWORD": password},
		"token":          {"SARTOR_LOKI_TOKEN": token},
		"wrong password": {"SARTOR_LOKI_USERNAME": "sartor", "SARTOR_LOKI_PASSWORD": "a-wrong-password"},
		"wrong token":    {"SARTOR_LOKI_TOKEN": "a-wrong-token"},
	} {
		login["SARTOR_LOKI_URL"] = proxy.URL + "/logs/"
		r := s.store.reader(t, login)
		got, err := r.Logs(t.Context(), s.query())
		if strings.HasPrefix(name, "wrong") {
			require.ErrorIs(t, err, integration.ErrUnauthorized, name)
			assert.NotContains(t, err.Error(), "a-wrong")
			require.ErrorIs(t, r.Check(t.Context()), integration.ErrUnauthorized, name)
			continue
		}
		require.NoError(t, err, name)
		assert.Equal(t, []string{"here"}, logTexts(got), name)
		require.NoError(t, r.Check(t.Context()), name)
	}
}
