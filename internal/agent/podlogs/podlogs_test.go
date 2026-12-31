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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/integration"
)

// kube answers like the API server for the logs of pods.
type kube struct {
	*testing.T
	answer http.HandlerFunc
	asked  []url.Values
	paths  []string
	logs   strings.Builder
	reader *Reader
}

func newKube(t *testing.T, namespaces ...string) *kube {
	t.Helper()
	k := &kube{T: t}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k.asked, k.paths = append(k.asked, r.URL.Query()), append(k.paths, r.URL.Path)
		k.answer(w, r)
	}))
	t.Cleanup(s.Close)
	client, err := kubernetes.NewForConfig(&rest.Config{Host: s.URL, QPS: -1})
	require.NoError(t, err)
	log := funcr.New(func(prefix, args string) { k.logs.WriteString(prefix + args + "\n") }, funcr.Options{Verbosity: 10})
	k.reader = newReader(client, namespaces, log)
	return k
}

func (k *kube) says(text string) {
	k.answer = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(text)) }
}

func (k *kube) refuses(status int, reason metav1.StatusReason, message string) {
	k.answer = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(metav1.Status{
			TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
			Status:   metav1.StatusFailure, Code: int32(status), Reason: reason, Message: message,
		})
	}
}

func question(change ...func(*agentv1.PodLogsQuery)) *agentv1.PodLogsQuery {
	q := &agentv1.PodLogsQuery{
		Namespace: "shop", Pod: "web-1", Container: "app", MaxLines: 200, MaxBytes: 64 << 10,
		Since: timestamppb.New(time.Now().Add(-20 * time.Minute)), Until: timestamppb.Now(),
	}
	for _, fn := range change {
		fn(q)
	}
	return q
}

func (k *kube) ask(ctx context.Context, q *agentv1.PodLogsQuery) (*agentv1.PodLogs, *agentv1.QueryResult) {
	k.Helper()
	var data []byte
	var last *agentv1.QueryResult
	k.reader.Run(ctx, &agentv1.Query{Id: 7, Query: &agentv1.Query_PodLogs{PodLogs: q}}, func(r *agentv1.QueryResult) error {
		assert.Nil(k, last, "nothing comes after the last part")
		assert.Equal(k, uint64(7), r.GetId())
		assert.LessOrEqual(k, len(r.GetData()), agentlink.QueryChunk)
		data = append(data, r.GetData()...)
		if r.GetLast() {
			last = r
		}
		return nil
	})
	require.NotNil(k, last)
	if last.GetError() != agentv1.QueryError_QUERY_ERROR_UNSPECIFIED {
		assert.Empty(k, data)
		return nil, last
	}
	var logs agentv1.PodLogs
	require.NoError(k, proto.Unmarshal(data, &logs))
	return &logs, last
}

func (k *kube) read(change ...func(*agentv1.PodLogsQuery)) *agentv1.PodLogs {
	k.Helper()
	logs, last := k.ask(k.Context(), question(change...))
	require.NotNil(k, logs, "%s", last.GetMessage())
	return logs
}

func texts(l *agentv1.PodLogs) (out []string) {
	for _, line := range l.GetLines() {
		out = append(out, line.GetText())
	}
	return out
}

// logOf gives each line a time, the last one now.
func logOf(lines ...string) string {
	var out strings.Builder
	start := time.Now().UTC().Add(-time.Duration(len(lines)) * time.Millisecond)
	for i, l := range lines {
		out.WriteString(start.Add(time.Duration(i)*time.Millisecond).Format(time.RFC3339Nano) + " " + l + "\n")
	}
	return out.String()
}

func TestReader(t *testing.T) {
	k := newKube(t)
	k.says(logOf("starting", "", "\tpassword=hunter2-secret for anna@example.com", "out of memory"))
	logs := k.read(func(q *agentv1.PodLogsQuery) { q.Previous = true })
	assert.Equal(t, []string{"starting", "", "\tpassword=REDACTED for REDACTED", "out of memory"}, texts(logs))
	assert.Equal(t, int32(2), logs.GetRedacted())
	assert.False(t, logs.GetTruncated())
	assert.WithinDuration(t, time.Now(), logs.GetLines()[3].GetTime().AsTime(), time.Minute)
	assert.Equal(t, "/api/v1/namespaces/shop/pods/web-1/log", k.paths[0])
	asked := k.asked[0]
	assert.Equal(t, []string{"app", "true", "true", "202"},
		[]string{asked.Get("container"), asked.Get("previous"), asked.Get("timestamps"), asked.Get("tailLines")})
	assert.NotEmpty(t, asked.Get("sinceTime"))
	assert.Contains(t, k.logs.String(), `"lines"=4`)
	assert.NotContains(t, k.logs.String(), "memory", "the agent's own log has nothing of it")

	k.says("")
	assert.Empty(t, k.read().GetLines(), "it wrote nothing")
}

func TestReader_Limits(t *testing.T) {
	k := newKube(t)
	lines := make([]string, 0, 202)
	for i := range 202 {
		lines = append(lines, fmt.Sprint("line ", i))
	}
	k.says(logOf(lines...))
	logs := k.read(func(q *agentv1.PodLogsQuery) { q.MaxLines, q.MaxBytes = 1<<30, 1<<30 })
	assert.Len(t, logs.GetLines(), integration.MaxLogLines)
	assert.True(t, logs.GetTruncated())
	assert.Equal(t, "line 201", texts(logs)[199])
	assert.Equal(t, "202", k.asked[0].Get("tailLines"), "it asks for no more than it may return")

	logs = k.read(func(q *agentv1.PodLogsQuery) { q.MaxLines = 2 })
	assert.Equal(t, []string{"line 200", "line 201"}, texts(logs))

	k.says(logOf(strings.Repeat("é ", 3000), "end"))
	logs = k.read()
	assert.LessOrEqual(t, len(texts(logs)[0]), integration.MaxLogLine)
	assert.True(t, strings.HasSuffix(texts(logs)[0], "é…"))

	k.says(logOf(strings.Fields(strings.Repeat(strings.Repeat("x-", 1000)+" ", 100))...))
	logs = k.read(func(q *agentv1.PodLogsQuery) { q.MaxBytes = 1 << 30 })
	size := 0
	for _, text := range texts(logs) {
		size += len(text)
	}
	assert.LessOrEqual(t, size, integration.MaxLogBytes)
	assert.Greater(t, size, integration.MaxLogBytes-integration.MaxLogLine)
	assert.True(t, logs.GetTruncated())
}

// The end of a secret must not get through because its beginning was cut.
func TestReader_WholeLines(t *testing.T) {
	k := newKube(t)
	secret := "password=" + strings.Repeat("S3cret", 200)
	k.says(logOf(strings.Repeat("a ", 700) + secret + " end"))
	assert.NotContains(t, texts(k.read())[0], "S3c", "it is cleaned before it is cut")

	// The runtime writes long lines in parts, and Kubernetes counts those. The first line
	// is only the end of one.
	lines := append(make([]string, 0, 14), "S3cretS3cret")
	for range 13 {
		lines = append(lines, strings.Repeat("b ", 8<<10))
	}
	k.says(logOf(lines...))
	logs := k.read(func(q *agentv1.PodLogsQuery) { q.MaxLines = 40 })
	assert.Len(t, logs.GetLines(), 13)
	assert.True(t, logs.GetTruncated())

	// A line that began before the time has no timestamp for its rest.
	k.says("S3cret\n" + logOf("ok"))
	logs = k.read()
	assert.Equal(t, []string{"ok"}, texts(logs))
	assert.True(t, logs.GetTruncated())

	k.says(logOf(strings.Repeat("x", maxWhole)+" password=S3cret", "ok") + strings.TrimSuffix(logOf("token gh"), "\n"))
	assert.Equal(t, []string{"[A line of 32 KiB was left out, because it is too long to be cleaned]", "ok", leftOutUnfinished}, texts(k.read()))
}

func TestReader_Cleans(t *testing.T) {
	k := newKube(t)
	key := []string{"-----BEGIN PRIVATE KEY-----", strings.Repeat("Ab3+", 16), "c2hvcnQ=", "-----END PRIVATE KEY-----"}
	aws := "AKIA" + strings.Repeat("A1", 8)
	for name, c := range map[string]struct {
		lines, want []string
		redacted    int32
	}{
		"colours":                 {[]string{"\x1b[32mINFO\x1b[0m ready"}, []string{"INFO ready"}, 0},
		"colours in a secret":     {[]string{"\x1b[1mpassword\x1b[0m=\x1b[33mhunter2!x\x1b[0m"}, []string{"password=REDACTED"}, 1},
		"colours before a secret": {[]string{"user\x1b[0m" + aws}, []string{leftOutUnclear}, 0},
		"invisible characters":    {[]string{"pass\u200bword=hunter2!x"}, []string{leftOutUnclear}, 0},
		"title of the window":     {[]string{"a\x1b]0;title\x07b\rc"}, []string{"ab c"}, 0},
		"binary":                  {[]string{"a\x00b", "\x01\x02\x03\xff\xfe\xfd", "ok"}, []string{leftOutBinary, leftOutBinary, "ok"}, 0},
		"one wrong byte":          {[]string{"a long line with one wrong byte \xff here"}, []string{"a long line with one wrong byte \uFFFD here"}, 0},
		"a key":                   {append(key, "after it"), []string{"REDACTED", "REDACTED", "REDACTED", "-----END PRIVATE KEY-----", "after it"}, 3},
		"the end of a key":        {key[1:], []string{"REDACTED", "REDACTED", "-----END PRIVATE KEY-----"}, 2},
		"the beginning of a key":  {key[:3], []string{"REDACTED", "REDACTED", "REDACTED"}, 3},
	} {
		k.says(logOf(c.lines...))
		logs := k.read()
		assert.Equal(t, c.want, texts(logs), name)
		assert.Equal(t, c.redacted, logs.GetRedacted(), name)
	}
}

// For a time that is over, what came later is read too, but isn't sent.
func TestReader_Earlier(t *testing.T) {
	k := newKube(t)
	now := time.Now().UTC()
	at := func(ago time.Duration, text string) string {
		return now.Add(-ago).Format(time.RFC3339Nano) + " " + text + "\n"
	}
	k.says(at(3*time.Hour, "too early") + at(2*time.Hour, "in it") + at(time.Hour, "too late"))
	logs := k.read(func(q *agentv1.PodLogsQuery) {
		q.Since, q.Until = timestamppb.New(now.Add(-125*time.Minute)), timestamppb.New(now.Add(-100*time.Minute))
	})
	assert.Equal(t, []string{"in it"}, texts(logs))
	assert.Empty(t, k.asked[0].Get("tailLines"))
}

func TestReader_Failures(t *testing.T) {
	k := newKube(t)
	const secret = "password=S3cret-text"
	for name, c := range map[string]struct {
		status  int
		reason  metav1.StatusReason
		message string
		want    agentv1.QueryError
	}{
		"no permission": {http.StatusForbidden, metav1.StatusReasonForbidden, secret, agentv1.QueryError_QUERY_ERROR_FORBIDDEN},
		"no pod":        {http.StatusNotFound, metav1.StatusReasonNotFound, secret, agentv1.QueryError_QUERY_ERROR_NOT_FOUND},
		"no earlier run": {http.StatusBadRequest, metav1.StatusReasonBadRequest, "previous terminated container \"app\" in pod \"web-1\" not found " + secret,
			agentv1.QueryError_QUERY_ERROR_NOT_FOUND},
		"broken":   {http.StatusInternalServerError, metav1.StatusReasonInternalError, secret, agentv1.QueryError_QUERY_ERROR_UNREACHABLE},
		"too many": {http.StatusTooManyRequests, metav1.StatusReasonTooManyRequests, secret, agentv1.QueryError_QUERY_ERROR_TOO_MANY},
	} {
		k.refuses(c.status, c.reason, c.message)
		_, last := k.ask(t.Context(), question())
		assert.Equal(t, c.want, last.GetError(), name)
		assert.NotEmpty(t, last.GetMessage(), name)
		assert.NotContains(t, last.GetMessage(), "S3cret", name)
	}
	k.refuses(http.StatusBadRequest, metav1.StatusReasonBadRequest, `container "app" in pod "web-1" is waiting to start: ContainerCreating`)
	_, last := k.ask(t.Context(), question())
	assert.Equal(t, agentlink.PodLogsNotStarted, last.GetMessage())

	k.says("unable to retrieve container logs for containerd://abc")
	_, last = k.ask(t.Context(), question())
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_NOT_FOUND, last.GetError(), "Kubernetes says that with the status 200")
	assert.NotContains(t, k.logs.String(), "S3cret")
}

func TestReader_Slow(t *testing.T) {
	k := newKube(t)
	k.reader.timeout = 100 * time.Millisecond
	k.answer = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(logOf("a line")))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}
	_, last := k.ask(t.Context(), question())
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_TIMEOUT, last.GetError())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	k.reader.Run(ctx, &agentv1.Query{Query: &agentv1.Query_PodLogs{PodLogs: question()}}, func(*agentv1.QueryResult) error {
		assert.Fail(t, "nobody waits for it any more")
		return nil
	})
}

// A server that asks for more than it should gets nothing, and Kubernetes isn't asked.
func TestReader_Refuses(t *testing.T) {
	k := newKube(t, "shop")
	k.says("")
	for name, change := range map[string]func(*agentv1.PodLogsQuery){
		"no namespace": func(q *agentv1.PodLogsQuery) { q.Namespace = "" },
		"a path":       func(q *agentv1.PodLogsQuery) { q.Pod = "../../secrets/x" },
		"no container": func(q *agentv1.PodLogsQuery) { q.Container = "" },
		"no time":      func(q *agentv1.PodLogsQuery) { q.Since = nil },
		"a long time":  func(q *agentv1.PodLogsQuery) { q.Since = timestamppb.New(time.Now().Add(-time.Hour)) },
		"a time long ago": func(q *agentv1.PodLogsQuery) {
			q.Since, q.Until = timestamppb.New(time.Unix(0, 0)), timestamppb.New(time.Unix(60, 0))
		},
		"the wrong order":   func(q *agentv1.PodLogsQuery) { q.Until = timestamppb.New(time.Now().Add(-time.Hour)) },
		"no lines":          func(q *agentv1.PodLogsQuery) { q.MaxLines = 0 },
		"less than nothing": func(q *agentv1.PodLogsQuery) { q.MaxBytes = -1 },
	} {
		_, last := k.ask(t.Context(), question(change))
		assert.Equal(t, agentv1.QueryError_QUERY_ERROR_UNSUPPORTED, last.GetError(), name)
	}
	_, last := k.ask(t.Context(), question(func(q *agentv1.PodLogsQuery) { q.Namespace = "bank" }))
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_DISABLED, last.GetError())
	assert.Empty(t, k.asked)
	assert.NotContains(t, k.logs.String(), "secrets")
}

func TestReader_TooOften(t *testing.T) {
	k := newKube(t)
	k.says("")
	for range maxBurst {
		k.read()
	}
	_, last := k.ask(t.Context(), question())
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_TOO_MANY, last.GetError())
	assert.Len(t, k.asked, maxBurst)
}

func TestReader_AtOnce(t *testing.T) {
	k := newKube(t)
	var now, most atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		if n := now.Add(1); n > most.Load() {
			most.Store(n)
		}
		time.Sleep(20 * time.Millisecond)
		now.Add(-1)
	}))
	defer server.Close()
	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL, QPS: -1})
	require.NoError(t, err)
	k.reader.client = client
	done := make(chan struct{})
	for range 6 {
		go func() {
			_, _ = k.reader.read(t.Context(), question(), time.Now())
			done <- struct{}{}
		}()
	}
	for range 6 {
		<-done
	}
	assert.Equal(t, int32(maxAtOnce), most.Load())
}

func TestParseNamespaces(t *testing.T) {
	got, err := ParseNamespaces(" shop, bank,")
	require.NoError(t, err)
	assert.Equal(t, []string{"shop", "bank"}, got)
	got, err = ParseNamespaces("")
	require.NoError(t, err)
	assert.Empty(t, got)
	for _, wrong := range []string{" ", ",", "a/b", "*"} {
		_, err = ParseNamespaces(wrong)
		assert.Error(t, err, wrong)
	}
}

// The most that a container can make the agent clean at once.
func BenchmarkClean(b *testing.B) {
	for name, text := range map[string]string{
		"words": strings.Repeat("lorem ipsum 12 ", 2<<10), "digits": strings.Repeat("4111 1111 ", 3<<10), "names": strings.Repeat("password=x ", 2<<10),
		"base64": strings.Repeat("aB3", 10<<10), "colours": strings.Repeat("\x1b[1mtoken ", 3<<10), "capitals": strings.Repeat("DE12 ", 6<<10),
		"dots": strings.Repeat("a.", 15<<10), "colons": strings.Repeat("a:", 15<<10), "at": strings.Repeat("a@", 15<<10), "slashes": strings.Repeat("http://", 4<<10),
	} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				cleanLine(line{text: text})
			}
		})
	}
}
