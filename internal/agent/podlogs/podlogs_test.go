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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	mrand "math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/redact"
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
	assert.Equal(t, []string{"app", "true", "true", "302"},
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
	assert.Equal(t, "302", k.asked[0].Get("tailLines"), "it asks for a few more than it may return")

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
	lines := append(make([]string, 0, 13), "S3cretS3cret")
	for range 12 {
		lines = append(lines, strings.Repeat("b ", maxWhole))
	}
	k.says(logOf(lines...))
	logs := k.read(func(q *agentv1.PodLogsQuery) { q.MaxLines = 40 })
	assert.Len(t, logs.GetLines(), 12)
	assert.True(t, logs.GetTruncated())

	// A line that began before the time has no timestamp for its rest.
	k.says("S3cret\n" + logOf("ok"))
	logs = k.read()
	assert.Equal(t, []string{"ok"}, texts(logs))
	assert.True(t, logs.GetTruncated())

	k.says(logOf(strings.Repeat("x", maxWhole)+" password=S3cret", "S3cret", "ok") + strings.TrimSuffix(logOf("token gh"), "\n"))
	assert.Equal(t, []string{"[A line of 32 KiB was left out, because it is too long to be cleaned]", leftOutRest, "ok", leftOutUnfinished}, texts(k.read()))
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
		"colours before a secret": {[]string{"user\x1b[0mghp_" + strings.Repeat("a1", 18)}, []string{redact.LeftOutUnclear}, 0},
		"colours before a key":    {[]string{"user\x1b[0m" + aws}, []string{"userREDACTED"}, 1},
		"invisible characters":    {[]string{"pass\u200bword=hunter2!x"}, []string{redact.LeftOutUnclear}, 0},
		"title of the window":     {[]string{"a\x1b]0;title\x07b\rc"}, []string{"ab c"}, 0},
		"binary":                  {[]string{"a\x00b", "\x01\x02\x03\xff\xfe\xfd", "ok"}, []string{redact.LeftOutBinary, redact.LeftOutBinary, "ok"}, 0},
		"one wrong byte":          {[]string{"a long line with one wrong byte \xff here"}, []string{"a long line with one wrong byte \uFFFD here"}, 0},
		"a key":                   {append(key, "after it"), []string{"REDACTED", leftOutKey, leftOutKey, leftOutKey, "after it"}, 4},
		"the end of a key":        {key[1:], []string{leftOutKey, leftOutKey, leftOutKey}, 3},
		"the beginning of a key":  {append(key[:3:3], "after it"), []string{"REDACTED", leftOutKey, leftOutKey, leftOutKey}, 4},
	} {
		k.says(logOf(c.lines...))
		logs := k.read()
		assert.Equal(t, c.want, texts(logs), name)
		assert.Equal(t, c.redacted, logs.GetRedacted(), name)
	}
}

// Whatever is around the lines of a private key, nothing of it gets out, also when its
// beginning or its end is missing.
func TestReader_PrivateKeys(t *testing.T) {
	k := newKube(t)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecBytes, err := x509.MarshalPKCS8PrivateKey(ecKey)
	require.NoError(t, err)
	asJSON := func(fields map[string]string) string {
		b, err := json.Marshal(fields)
		require.NoError(t, err)
		return string(b)
	}
	wrappings := map[string]func(string) string{
		"nothing":    func(s string) string { return s },
		"JSON":       func(s string) string { return asJSON(map[string]string{"level": "info", "msg": s, "z": "end"}) },
		"JSON alone": func(s string) string { return asJSON(map[string]string{"msg": s}) },
		"JSON twice": func(s string) string {
			return asJSON(map[string]string{"log": asJSON(map[string]string{"msg": s + "\n"})})
		},
		"logfmt":      func(s string) string { return `level=info msg="` + s + `"` },
		"quotes":      func(s string) string { return "'" + s + `\n' +` },
		"a list":      func(s string) string { return `  "` + s + `",` },
		"colours":     func(s string) string { return "\x1b[32m" + s + "\x1b[0m" },
		"a container": func(s string) string { return s + " | app-1" },
		"a time":      func(s string) string { return "2026-12-31 12:00:00 INFO [main] " + s + " (Dump.java:42)" },
	}
	for kind, block := range map[string]*pem.Block{
		"RSA": {Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}, "EC": {Type: "PRIVATE KEY", Bytes: ecBytes},
	} {
		key := strings.Split(strings.TrimSpace(string(pem.EncodeToMemory(block))), "\n")
		body := key[1 : len(key)-1]
		for name, wrap := range wrappings {
			for part, lines := range map[string][]string{
				"all": append(slices.Clone(key), "after"), "without its beginning": append(slices.Clone(key[1:]), "after"), "without its end": key[:len(key)-1],
			} {
				wrapped := []string{"before"}
				for i, l := range lines {
					wrapped = append(wrapped, wrap(l))
					if i%5 == 3 {
						wrapped = append(wrapped, "GET /healthz 200")
					}
				}
				k.says(logOf(wrapped...))
				got := texts(k.read())
				assert.Len(t, got, len(wrapped))
				assert.Equal(t, "before", got[0])
				for _, l := range body {
					assert.NotContains(t, strings.Join(got, "\n"), l[:min(len(l), 12)], "%s key %s in %s", kind, part, name)
				}
				if part != "without its end" {
					assert.Contains(t, got[len(got)-1], "after", "%s key %s in %s", kind, part, name)
				}
			}
		}
	}

	// It began before the lines that are wanted.
	k.says(logOf(append([]string{"-----BEGIN PRIVATE KEY-----"}, slices.Repeat([]string{"c2hvcnQ="}, 300)...)...))
	logs := k.read()
	assert.Equal(t, slices.Repeat([]string{leftOutKey}, 200), texts(logs))

	// What only looks like it is a sentence about one.
	k.says(logOf("starting", "listening on 8080", "tls: failed to find -----END CERTIFICATE-----", "exit 1"))
	assert.Equal(t, []string{"starting", "listening on 8080", "tls: failed to find -----END CERTIFICATE-----", "exit 1"}, texts(k.read()))
}

// A block can begin before the lines that are returned.
func TestReader_BlockBefore(t *testing.T) {
	k := newKube(t)
	for name, c := range map[string]struct {
		begin         string
		maxLines, has int
	}{
		"a block": {"token: |", 200, 6}, "a list": {"passwords: [", 200, 6}, "few lines": {"token: |", 20, 6}, "a long block": {"token: |", 200, 95},
	} {
		lines := append(make([]string, 0, c.maxLines+c.has), "started", c.begin)
		for n := range c.has {
			lines = append(lines, fmt.Sprintf("  invented%d,", n))
		}
		for n := range c.maxLines - 2 {
			lines = append(lines, fmt.Sprintf("request %d done", n))
		}
		all := strings.SplitAfter(strings.TrimSuffix(logOf(lines...), "\n"), "\n")
		k.answer = func(w http.ResponseWriter, r *http.Request) {
			n, err := strconv.Atoi(r.URL.Query().Get("tailLines"))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(strings.Join(all[max(0, len(all)-n):], "") + "\n"))
		}
		got := texts(k.read(func(q *agentv1.PodLogsQuery) { q.MaxLines = int32(c.maxLines) }))
		assert.Len(t, got, c.maxLines, name)
		assert.NotContains(t, strings.Join(got, "\n"), "invented", name)
	}
}

// The name of a secret can be on another line than the secret.
func TestReader_NextLine(t *testing.T) {
	k := newKube(t)
	const secret = "Zq7unlikely9"
	for name, c := range map[string]struct{ lines, want []string }{
		"a block": {[]string{"  password: |", "    " + secret, "", "    " + secret, "  user: x"},
			[]string{"  password: |", leftOutValue, leftOutValue, leftOutValue, "  user: x"}},
		"JSON":           {[]string{`"password":`, `  "` + secret + `"`, "}"}, []string{`"password":`, leftOutValue, "}"}},
		"a list":         {[]string{`"tokens": [`, `  "` + secret + `",`, `  "` + secret + `"`, `]`, "ok"}, []string{`"tokens": [`, leftOutValue, leftOutValue, leftOutValue, "ok"}},
		"a header":       {[]string{"Authorization:", "  Bearer " + secret, "Host: x"}, []string{"Authorization:", leftOutValue, "Host: x"}},
		"after a blank":  {[]string{"token =", "", secret, "ok"}, []string{"token =", "", leftOutValue, "ok"}},
		"a variable":     {[]string{"- name: DB_PASSWORD", "  value: " + secret, "- name: PORT", "  value: x"}, []string{"- name: DB_PASSWORD", leftOutValue, "- name: PORT", "  value: x"}},
		"one in JSON":    {[]string{`"name": "DB_PASSWORD",`, `"value": "` + secret + `"`}, []string{`"name": "DB_PASSWORD",`, leftOutValue}},
		"colours":        {[]string{"\x1b[36mpassword:\x1b[0m", secret}, []string{"password:", leftOutValue}},
		"a reference":    {[]string{"- name: DB_PASSWORD", "  valueFrom:", "    secretKeyRef:"}, []string{"- name: DB_PASSWORD", "  valueFrom:", "    secretKeyRef:"}},
		"an object":      {[]string{"secret:", "  name: db"}, []string{"secret:", "  name: db"}},
		"a stack trace":  {[]string{"Error: invalid token:", "    at verify (/app/token.js:12:9)", "x"}, []string{"Error: invalid token:", "    at verify (/app/token.js:12:9)", "x"}},
		"a sentence":     {[]string{"can't refresh the token:", "the server closed the connection"}, []string{"can't refresh the token:", "the server closed the connection"}},
		"no name at all": {[]string{"the flag needs a token", "ok"}, []string{"the flag needs a token", "ok"}},
	} {
		k.says(logOf(c.lines...))
		assert.Equal(t, c.want, texts(k.read()), name)
	}
}

// kubelet writes the parts of lines as cri-client/pkg/logs of Kubernetes 1.34 does: one
// has a time of its own when the part before it ended with a line end.
func kubelet(parts ...string) string {
	var out strings.Builder
	begins := true
	for i, p := range parts {
		if begins {
			out.WriteString(time.Now().UTC().Add(time.Duration(i-1000)*time.Millisecond).Format(time.RFC3339Nano) + " ")
		}
		out.WriteString(p)
		begins = strings.HasSuffix(p, "\n")
	}
	return out.String()
}

// The runtime cuts a long line, and another stream writes in between.
func TestReader_CutLines(t *testing.T) {
	k := newKube(t)
	for _, size := range []int{8 << 10, 16 << 10} {
		line := `{"body":"` + strings.Repeat("x ", size/2-100) + `","pad":"`
		line += strings.Repeat("y", size-len(line)-len(`","password":"S3cretBegin-`)) + `","password":"S3cretBegin-S3cretEnd"}` + "\n"
		k.says(kubelet(line[:size], line[size:], "next\n"))
		got := texts(k.read())
		assert.Len(t, got, 2, "it is one line")
		assert.NotContains(t, strings.Join(got, ""), "S3c")

		k.says(kubelet(line[:size], "warning: slow\n", line[size:], `{"body":"next"}`+"\n"))
		got = texts(k.read())
		require.Len(t, got, 3)
		assert.Equal(t, []string{leftOutRest, `{"body":"next"}`}, got[1:])
		assert.NotContains(t, strings.Join(got, ""), "S3c")
	}
}

// What people look for in a log is still there.
func TestReader_Useful(t *testing.T) {
	k := newKube(t)
	for _, text := range []string{`panic: runtime error: invalid memory address or nil pointer dereference
[signal SIGSEGV: segmentation violation code=0x1 addr=0x0 pc=0x4a5b6c]

goroutine 1 [running]:
main.(*Server).handleToken(0xc000012345, {0x7f1234, 0x10})
	/go/src/app/token.go:42 +0x1d`, `Exception in thread "main" java.lang.IllegalStateException: Failed to load ApplicationContext
	at com.example.TokenService.refresh(TokenService.java:42)
	at java.base/java.lang.Thread.run(Thread.java:1583)
Caused by: org.postgresql.util.PSQLException: FATAL: password authentication failed for user "app"
	... 12 more
java.lang.OutOfMemoryError: Java heap space`, `Traceback (most recent call last):
  File "/app/main.py", line 12, in <module>
    client = connect(token)
KeyError: 'DB_PASSWORD'`, `Error: connect ECONNREFUSED 127.0.0.1:6379
    at TCPConnectWrap.afterConnect [as oncomplete] (node:net:1555:16) {
  errno: -111,
  code: 'ECONNREFUSED',
}`} {
		lines := strings.Split(text, "\n")
		k.says(logOf(lines...))
		logs := k.read()
		assert.Equal(t, lines, texts(logs))
		assert.Zero(t, logs.GetRedacted())
	}
}

// Nothing between the beginning and the end of a key gets out, whatever is around it.
func FuzzTail(f *testing.F) {
	f.Add("before", `{"msg":"`, `"}`)
	f.Add("password:", "\x1b[1m", " | app-1")
	f.Fuzz(func(t *testing.T, first, before, after string) {
		const secret = "unlikely-Zq7"
		if strings.ContainsAny(first+before+after, "\r\n\x1b") || strings.Contains(first+before+after, "PRIV") || strings.Contains(first+before+after, "MAC") {
			t.Skip()
		}
		text := logOf(first, before+"-----BEGIN PRIVATE KEY-----"+after, before+secret+after, before+"-----END PRIVATE KEY-----"+after)
		tail, err := readTail(t.Context(), strings.NewReader(text), time.Now().Add(-time.Minute), time.Now().Add(time.Minute), 10)
		if err != nil {
			t.Fatal(err)
		}
		logs, err := tail.clean(t.Context(), 10, 64<<10)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.Join(texts(logs), "\n"), secret) {
			t.Errorf("a key stays in %q", texts(logs))
		}
	})
}

// Invented, and each is recognised by another rule.
var inventedTokens = []string{
	"AKIA" + "QX7ZPL3MWN8RVT2K", "ghp_" + "Zq8Lw3Xn5Vb7Kt2Mr9Pd4Hs6Jf1Gc0YaUeIo", "sk-" + "qWz7xLm3vNk9pRt5sYb2hJd8", "xoxb-" + "73190-Zk4Wm9Xq2Ln7",
	"npm_" + "Hq3Zt8Lw5Xn2Vb7Kr9Mp4Ds6Jf1Gc0YaUeIo", "AIza" + "Rk7Wq2Zx9Lm4Vn8Bt3Hp6Jd1Fs5Gy0CeUaIo",
}

// What both ways to read a control character leave is compared, not how much they remove.
func TestCleanLine_Readings(t *testing.T) {
	const reset = "\x1b[0m"
	aws, github, openAI := inventedTokens[0], inventedTokens[1], inventedTokens[2]
	for name, text := range map[string]string{
		"another secret in each":         "x" + reset + aws + " sk-" + reset + openAI[3:],
		"another one of other kinds":     "x" + reset + github + " sk-" + reset + openAI[3:],
		"the other way round":            "sk-" + reset + openAI[3:] + " x" + reset + github,
		"both before and inside":         "x" + reset + github[:12] + reset + github[12:],
		"before, inside and after":       "x" + reset + github[:12] + reset + github[12:20] + reset + github[20:] + reset + "y",
		"more than can be tried":         "x" + reset + github[:9] + reset + github[9:14] + reset + github[14:20] + reset + github[20:30] + reset + github[30:],
		"a character of no width":        "x\u200b" + github[:12] + "\u2060" + github[12:],
		"a variation selector":           github[:3] + "\ufe0f" + github[3:],
		"colours in JSON":                `{"msg":"\u001b[32m` + github + `\u001b[0m"}`,
		"colours in JSON inside":         `{"msg":"` + github[:3] + `\u001b[0m` + github[3:] + `"}`,
		"colours in JSON in JSON":        `{"msg":"{\"msg\":\"\\u001b[1;32m` + github + `\\u001b[0m\"}"}`,
		"colours in a URL":               "q=%1B%5B1%3B32m" + github,
		"colours in octal":               `\033[32m` + github,
		"a line end in JSON":             `{"msg":"keys:\n` + github + `\t` + openAI + `"}`,
		"one right after another":        aws + aws + openAI,
		"right after the mask":           "REDACTED" + github,
		"colours after the mask":         "REDACTED" + reset + github,
		"a value that begins like one":   "password=REDACTED-" + github[4:],
		"a path that begins like one":    "password: REDACTED/" + github[4:],
		"a second word after the mask":   "password=REDACTED " + github[4:],
		"one in a password":              "password=" + reset + aws + openAI,
		"one in quotes with an escape":   `password="a\"b` + github[4:] + `"`,
		"a cookie with colours":          "Cookie: a=" + reset + github[4:] + "; b=" + reset + openAI[3:],
		"a name that is allowed, or not": "com" + reset + "pass: " + github[4:],
	} {
		clean, _, times := redact.Line(text)
		assert.Empty(t, leaked(clean, github, openAI, aws), "%s: %q", name, clean)
		assert.LessOrEqual(t, times, 16)
	}
	// Ordinary colours cost nothing.
	for text, want := range map[string]string{
		"\x1b[36mINFO\x1b[0m[0000] ready  \x1b[36mport\x1b[0m=8080 \x1b[36mhost\x1b[0m=web": "INFO[0000] ready  port=8080 host=web",
		`{"msg":"\u001b[32mready\u001b[0m"}`:                                                `{"msg":"ready"}`,
		"caf\u00e9 \U0001F469\u200d\U0001F4BB \u2764\ufe0f":                                 "caf\u00e9 \U0001F469\U0001F4BB \u2764",
	} {
		clean, n, _ := redact.Line(text)
		assert.Equal(t, want, clean)
		assert.Zero(t, n)
	}
}

// A name or the edge of a key can be on another line than the secret, and have colours in it.
func TestReader_ColoursAcrossLines(t *testing.T) {
	const secret, colour = "Zq7unlikely9Kw3", "\x1b[0m"
	k := newKube(t)
	for name, lines := range map[string][]string{
		"a name":                 {"com" + colour + "pass:", secret},
		"colours in the value":   {"password" + colour + ":", secret[:5] + colour + secret[5:]},
		"the beginning of a key": {"-----BEGIN RSA PRIVATE" + colour + "KEY-----", secret, "-----END RSA PRIVATE KEY-----"},
		"the end of a key":       {strings.Repeat("aB3x", 16), secret, "-----END RSA PRIVATE" + colour + "KEY-----"},
	} {
		k.says(logOf(append(lines, "after it")...))
		got := texts(k.read())
		assert.Empty(t, leaked(strings.Join(got, "\n"), secret), "%s: %q", name, got)
		assert.Equal(t, "after it", got[len(got)-1], name)
	}
}

func withoutSpaces(s string) string { return strings.Join(strings.Fields(s), "") }

// leaked returns a part of a secret that is in text, also with something invisible in it.
func leaked(text string, secrets ...string) string {
	const part = 10
	for _, s := range slices.Concat(written, invisible) {
		text = strings.ReplaceAll(text, s, "")
	}
	text = withoutSpaces(redact.WithoutControls(text, ""))
	for _, s := range secrets {
		for i := 0; i+part <= len(s); i++ {
			if strings.Contains(text, s[i:i+part]) {
				return s[i : i+part]
			}
		}
	}
	return ""
}

var invisible = []string{
	"\x1b[0m", "\x1b[1;31m", "\u009b32m", "\x1b]0;title\x07", "\u200b", "\u00ad", "\ufeff", "\x7f", "\x01", "\ufe0f", `\u001b[0m`, `\\u001b[31m`, `\x1b[0m`, `\033[1m`, "%1B%5B0m", `\u200b`,
}

// written are colours without an ESC, or with one as other programs write it or with
// another character in its place.
var written = []string{
	"[36m", "[0m", "[1;36m", "[01;31m", "[38;5;208m", "[97m", "[36m[K", "[m[K", "(B[m", "(B[0m",
	"^[[36m", "^[[0m", "^[(B", "#033[36m", `\33[36m`, `\033[36m`, `\e[36m`, `\E[1;36m`, `\u{1b}[36m`, `\u{001B}[36m`, `\x{1b}[36m`, `\U0000001b[36m`, `\\\u001b[36m`,
	`\u001b\u005b36m`, `\x1b\x5b1;36m`, `\x1b(B`, `\u001b(B`, `\33[K`, "%1B(B", "%1B%5B1%3B36m", "␛[36m", "<ESC>[36m", "<1b>[36m", "&#27;[36m", "&#x1B;[1;36m",
	"\uFFFD[36m", "←[36m", "\uFFFD[m", "←[0m", "\x1b(B", "\x1b(B\x1b[m",
}

// Whatever is between, in and around secrets, and however many there are: none gets out.
func TestCleanLine_NoSecretSurvives(t *testing.T) {
	r := mrand.New(mrand.NewSource(3))
	pick := func(from []string) string { return from[r.Intn(len(from))] }
	const letters = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	random := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = letters[r.Intn(len(letters))]
		}
		return string(b) + "7kQ"
	}
	named := []string{"password=%s", `"password":"%s"`, "api_key: '%s'", `{\"client_secret\":\"%s\"}`, "--token %s", "Authorization: Bearer %s", "password%%3D%s", "https://user:%s@db.example/x", "&quot;secret&quot;:&quot;%s&quot;"}
	words := []string{"INFO", "user", "é", "日本", "level=info", "REDACTED", "x", "{}", "[0000]", "a:b", "took 12ms", "-", "\"ok\"", "\\"}
	between := []string{" ", " ", " ", ", ", "\t", " | ", "\r"}
	all := slices.Concat(invisible, written)
	hide := func(s string, most int) string {
		end, out := len(s), ""
		for range r.Intn(most + 1) {
			at := r.Intn(end + 1)
			for !utf8.ValidString(s[:at]) {
				at--
			}
			// One in another one would leave some of it in the text.
			out, end = pick(all)+s[at:end]+out, at
		}
		return s[:end] + out
	}
	shown, total := 0, 20_000
	if testing.Short() {
		total = 2000
	}
	for i := range total {
		var b strings.Builder
		var secrets []string
		for range 1 + r.Intn(4) {
			var part string
			switch r.Intn(3) {
			case 0:
				part = pick(words)
			case 1:
				part = pick(inventedTokens)
				secrets = append(secrets, part)
			default:
				s := random(12 + r.Intn(20))
				part, secrets = fmt.Sprintf(pick(named), s), append(secrets, s)
			}
			b.WriteString(hide(part, 2))
			if r.Intn(4) == 0 {
				b.WriteString(pick(all))
			} else {
				b.WriteString(pick(between))
			}
		}
		clean, n, _ := redact.Line(b.String())
		if n > 0 {
			shown++
		}
		require.Empty(t, leaked(clean, secrets...), "line %d: %q became %q", i, b.String(), clean)
	}
	assert.Greater(t, shown, total/4, "most lines must not only be left out")
}

// Each spelling in every place of a secret, and around it and its name.
func TestCleanLine_Written(t *testing.T) {
	const secret = "Zq7unlikely9Kw3"
	github := inventedTokens[1]
	for _, colour := range written {
		for _, token := range inventedTokens {
			for at := range len(token) + 1 {
				text := token[:at] + colour + token[at:]
				clean, _, _ := redact.Line(text)
				require.Empty(t, leaked(clean, token), "%q became %q", text, clean)
			}
		}
		for _, text := range []string{
			"user" + colour + github, "x" + colour + github[:12] + colour + github[12:], colour + "password" + colour + "=" + colour + secret + colour,
			"pass" + colour + "word=" + secret, "password=" + secret[:6] + colour + secret[6:], colour + "token" + colour + ": " + colour + secret,
			"Authorization: Bearer " + colour + secret + secret, `{"msg":"` + colour + "api_key" + colour + "=" + secret + `"}`,
		} {
			clean, _, _ := redact.Line(text)
			assert.Empty(t, leaked(clean, secret, github), "%q became %q", text, clean)
		}
		clean, n, _ := redact.Line(colour + "ready " + colour + "on port 8080" + colour)
		assert.Equal(t, "ready on port 8080", clean, "%q", colour)
		assert.Zero(t, n)
	}
}

// What only looks like a colour stays.
func TestCleanLine_NoColours(t *testing.T) {
	for _, text := range []string{
		"[main] INFO", "[Main] INFO", "[m-1] ok", "arr[m]", "rate(x[31m])", "rate(x[5m])", "max_over_time(up[30m])", "[5m] ok", "[30m] ok", "x[30m:1m]", "x[1m30s]",
		`{"expr":"rate(x[5m])"}`, "[mysqld] ready", "[Kafka consumer] ready", "[0000] ok", "[2026-01-01 12:00:00] ok", "[1/3] ok", "^[a-z]+$", "&#39;x&#39;", "a=100%",
	} {
		clean, n, _ := redact.Line(text)
		assert.Equal(t, text, clean)
		assert.Zero(t, n, text)
		clean, n, _ = redact.Line(text + " password=Zq7unlikely9")
		assert.Equal(t, text+" password=REDACTED", clean)
		assert.Equal(t, 1, n)
	}
	clean, _, _ := redact.Line("[[32mINFO[0m] ready")
	assert.Equal(t, "[INFO] ready", clean)
}

// Times in brackets begin like colours.
func TestCleanLine_Times(t *testing.T) {
	numbers := []int{0, 5, 30, 38, 40, 90, 98}
	for n := range 7 {
		numbers = append(numbers, 31+n, 91+n)
	}
	for _, n := range numbers {
		for _, format := range []string{
			"[%dm]", "[%dms]", "[%dm3s]", "[%dm30s]", "[%dm1.5s]", "[%dm3s20ms]", "[%dms total]", "[%dm3s total]", "[%dm ago]", "[%dms, 2 rows]", "[%dm, 5m]",
			"took [%dms]", "took [%dms] for it", "[%dms] GET /", "a[%dms]", "rate(x[%dm])", "rate(x[%dm30s])", "x[%dm:1m]", "x[%dm:]", "(x[%dm]) > 1", "[1/3] [%dms] [main]",
		} {
			text := fmt.Sprintf(format, n)
			clean, removed, _ := redact.Line(text)
			assert.Equal(t, text, clean)
			assert.Zero(t, removed)
			clean, _, _ = redact.Line("\x1b[36mINFO\x1b[0m " + text + " password=Zq7unlikely9")
			assert.Equal(t, "INFO "+text+" password=REDACTED", clean)
		}
	}
	for text, want := range map[string]string{
		"←[main] ready": "←[main] ready", "\uFFFD[m-1] ok": "\uFFFD[m-1] ok", "←[mINFO←[0m ok": "INFO ok",
		"[[32mINFO[0m] [31ms]": "[INFO] [31ms]", "[31mERROR[0m [92ms total]": "ERROR [92ms total]", "[[31m12ms[0m]": "[12ms]", "[32mstarted[0m in [3ms]": "started in [3ms]",
	} {
		clean, _, _ := redact.Line(text)
		assert.Equal(t, want, clean, "%q", text)
	}
	// It hides nothing.
	const secret = "Zq7unlikely9Kw3"
	for _, text := range []string{
		"password[31m =" + secret + "]", "password[92ms =" + secret + "]", "password [31m= " + secret + "]", "user[31m" + inventedTokens[1] + "]",
		"←[m" + inventedTokens[1] + "]", "←[msk-" + inventedTokens[2][3:] + "]", inventedTokens[1][:12] + "[31m" + inventedTokens[1][12:] + "]", "[31m " + inventedTokens[1] + "]", "x [0m]" + inventedTokens[1],
	} {
		clean, _, _ := redact.Line(text)
		assert.Empty(t, leaked(clean, secret, inventedTokens[1], inventedTokens[2]), "%q became %q", text, clean)
	}
}

// An ESC takes the letter after it with it, and the rest isn't recognised.
func TestCleanLine_LetterAfterESC(t *testing.T) {
	const secret = "Zq7unlikely9Kw3"
	for _, begin := range []string{"\x1b", "x \x1b", "\x1b(", "user=a \x1b"} {
		for _, token := range append(slices.Clone(inventedTokens), "password="+secret, "token: "+secret, "credential="+secret) {
			if begin == "\x1b(" && token[0] == 'A' {
				continue // ESC ( A is a character set.
			}
			clean, _, _ := redact.Line(begin + token)
			assert.Empty(t, leaked(clean, token, secret), "%q became %q", begin+token, clean)
		}
	}
	for text, want := range map[string]string{"\x1bcready": "ready", "\x1b(Bready": "ready", "\x1b7ready\x1b8": "ready", "\x1b=ready\x1b>": "ready", "ready\x1bM": "ready"} {
		clean, _, _ := redact.Line(text)
		assert.Equal(t, want, clean, "%q", text)
	}
}

// Nothing of a private key gets out with these colours around each of its lines or in them.
func TestReader_PrivateKeysWithWrittenColours(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))), "\n")
	k := newKube(t)
	k.reader.limiter.SetLimit(rate.Inf)
	for _, colour := range slices.Concat(written, invisible[:4]) {
		for name, wrap := range map[string]func(string) string{
			"around": func(s string) string { return colour + s + colour },
			"in it":  func(s string) string { return s[:len(s)/2] + colour + s[len(s)/2:] },
		} {
			for part, from := range map[string][]string{"all": lines, "without its beginning": lines[1:], "without its end": lines[:len(lines)-1]} {
				wrapped := []string{"before"}
				for _, l := range from {
					wrapped = append(wrapped, wrap(l))
				}
				k.says(logOf(append(wrapped, "after it")...))
				got := strings.Join(texts(k.read()), "\n")
				assert.Empty(t, leaked(got, lines[1:len(lines)-1]...), "%q %s, %s: %q", colour, name, part, got)
			}
		}
	}
}

func FuzzCleanLine(f *testing.F) {
	f.Add("x", "y", uint8(0), uint8(9), uint8(20), uint8(0))
	f.Add(`{"msg":"`, `"}`, uint8(3), uint8(3), uint8(40), uint8(1))
	f.Add("REDACTED", "REDACTED", uint8(0), uint8(0), uint8(0), uint8(2))
	f.Fuzz(func(t *testing.T, before, after string, first, second, third, which uint8) {
		secret := inventedTokens[int(which)%len(inventedTokens)]
		places := []int{int(first) % 64, int(second) % 64, int(third) % 64}
		slices.Sort(places)
		hidden, all := secret, slices.Concat(invisible, written)
		for n, at := range slices.Backward(places) {
			if at <= len(secret) {
				hidden = hidden[:at] + all[(int(which)+n)%len(all)] + hidden[at:]
			}
		}
		if leaked(before, secret) != "" || leaked(after, secret) != "" {
			t.Skip()
		}
		for _, edge := range []string{" ", "\x1b[0m", "[36m", `\33[0m`} {
			text := before + edge + hidden + edge + after
			if redact.WithoutControls(before+edge+secret, "") != redact.WithoutControls(before, "")+redact.WithoutControls(edge, "")+secret {
				continue // The secret is then the rest of a control character, and a part of it is gone.
			}
			if clean, _, _ := redact.Line(text); leaked(clean, secret) != "" {
				t.Errorf("%q became %q", text, clean)
			}
		}
	})
}

func TestWithoutControls(t *testing.T) {
	for in, want := range map[string]string{
		"plain text":         "plain text",
		"\x1b[31mred\x1b[0m": "red",
		"\x1b[31;1mX":        "X",
		"\x1b[31":            "31", // No end: the ESC and the [ go, the rest stays.
		"\x1b]0;title\x07b":  "b",
		"\x1b]0;title":       "",
		"\x1b]t\x1b\\b":      "b",
		"\x1bPdata\x1b\\b":   "b",
		"\x1bPa\x1bXb":       "", // ESC X in it is not its end, and starts one of its own.
		"\x1b":               "",
		"\x1bm":              "",
		"\u009b31mX":         "X",
		"\u009b31":           "31",
		"a\tb\rc":            "a\tb c",
		"a\x7fb":             "ab",
		"a\u200bb":           "ab",
		"a\x00b":             "ab",
		"\x1b[31m\x1b[0mab":  "ab",
	} {
		assert.Equal(t, want, redact.WithoutControls(in, ""), "%q", in)
	}
	assert.Equal(t, " red ", redact.WithoutControls("\x1b[31mred\x1b[0m", " "))
	assert.Equal(t, " b", redact.WithoutControls("\x1b]0;t\x07b", " "))
}

// Lines are cleaned newest first, and only so much of them. What is left is shortened,
// not missing altogether.
func TestReader_CleanBudget(t *testing.T) {
	long := strings.Repeat("password=x ", 2900)
	lines := make([]line, 0, 17)
	at := time.Now()
	for i := range 16 {
		lines = append(lines, line{at: at.Add(time.Duration(i) * time.Second), text: long})
	}
	lines = append(lines, line{at: at.Add(16 * time.Second), text: "newest"})
	out, err := (&tail{lines: lines}).clean(t.Context(), 200, 1<<30)
	require.NoError(t, err)
	assert.True(t, out.GetTruncated())
	assert.Len(t, out.Lines, 1+(maxCleanBytes-len("newest"))/len(long))
	assert.Equal(t, "newest", texts(out)[len(texts(out))-1], "the newest lines are there")
	assert.NotContains(t, texts(out)[0], "password=x")
}

// When the time runs out, the newest lines are returned instead of nothing.
func TestReader_CleanTime(t *testing.T) {
	long := strings.Repeat("password=x ", 2900)
	lines := slices.Repeat([]line{{at: time.Now(), text: long}}, 8)
	lines = append(lines, line{at: time.Now(), text: "newest"})
	// It has passed for the time to stop, but not for the context itself.
	ctx := deadline{t.Context(), time.Now().Add(-time.Second)}
	out, err := (&tail{lines: lines}).clean(ctx, 200, 1<<30)
	require.NoError(t, err)
	assert.Equal(t, []string{"newest"}, texts(out))
	assert.True(t, out.GetTruncated())
}

// deadline is a context that has a deadline and doesn't end.
type deadline struct {
	context.Context
	at time.Time
}

func (d deadline) Deadline() (time.Time, bool) { return d.at, true }

// A log that goes on and on is not read to its end.
func TestReader_ReadCap(t *testing.T) {
	var b strings.Builder
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	for i := 0; b.Len() <= maxRead; i++ {
		fmt.Fprintf(&b, "%s x%d\n", stamp, i)
	}
	tail, err := readTail(t.Context(), strings.NewReader(b.String()), time.Now().Add(-time.Hour), time.Now().Add(time.Hour), 202)
	require.NoError(t, err)
	assert.True(t, tail.more)
	assert.Len(t, tail.lines, 202)
}

// counted says how much was read of something without an end.
type counted struct {
	begin string
	read  int
	after func()
}

func (c *counted) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	if c.read < len(c.begin) {
		copy(p, c.begin[c.read:])
	}
	c.read += len(p)
	if c.after != nil {
		c.after()
	}
	return len(p), nil
}

// The cap also holds within a line.
func TestReader_ReadCapInLine(t *testing.T) {
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	since, until := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	for name, test := range map[string]struct {
		begin string
		want  []string
	}{
		"the first line": {stamp + " ", nil},
		"a later line":   {stamp + " one\n" + stamp + " two\n" + stamp + " ", []string{"one", "two"}},
	} {
		log := &counted{begin: test.begin}
		got, err := readTail(t.Context(), log, since, until, 202)
		require.NoError(t, err)
		assert.Equal(t, maxRead, log.read, name)
		assert.True(t, got.more && got.full, name)
		var lines []string
		for _, l := range got.lines {
			lines = append(lines, l.text)
		}
		assert.Equal(t, test.want, lines, "%s: the one that wasn't finished is left out", name)
		assert.Equal(t, len(test.want) == 0, got.last.IsZero(), name)
	}

	ctx, cancel := context.WithCancel(t.Context())
	log := &counted{begin: stamp + " ", after: cancel}
	_, err := readTail(ctx, log, since, until, 202)
	require.ErrorIs(t, err, context.Canceled)
	assert.LessOrEqual(t, log.read, 64<<10, "it stops within a line")
}

// A short, fixed run of the fuzz test, so that it is part of every test run.
func TestReader_ShortFuzz(t *testing.T) {
	r := mrand.New(mrand.NewSource(1))
	wraps := []string{"", " ", `{"msg":"`, `"}`, "level=info msg=\"", "\"", "'", "\x1b[31m", "\x1b[0m", " | app-1", "password=", "%3D", "&quot;", "aB3x", "Zq7"}
	for i := range 500 {
		secret := fmt.Sprintf("unlikely-%d", i)
		before, after := wraps[r.Intn(len(wraps))], wraps[r.Intn(len(wraps))]
		lines := []string{
			before + "-----BEGIN PRIVATE KEY-----" + after,
			before + secret + after,
			before + "-----END PRIVATE KEY-----" + after,
		}
		tail, err := readTail(t.Context(), strings.NewReader(logOf(lines...)), time.Now().Add(-time.Minute), time.Now().Add(time.Minute), 10)
		require.NoError(t, err)
		logs, err := tail.clean(t.Context(), 10, 64<<10)
		require.NoError(t, err)
		assert.NotContains(t, strings.Join(texts(logs), "\n"), secret, "iteration %d: %q", i, lines)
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

// A log with too much in it to read up to the start is read again from shortly before it.
func TestReader_Busy(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	start := now.Add(-time.Hour)
	since, until := start.Add(-20*time.Minute), start.Add(10*time.Minute)
	pad := strings.Repeat("x", 1000)
	// busy writes this many lines of 1 KB in each second, from one time to another.
	busy := func(from, to time.Time, perSecond int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			asked, err := time.Parse(time.RFC3339, r.URL.Query().Get("sinceTime"))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if asked.After(from) {
				from = asked
			}
			for at := from; at.Before(to); at = at.Add(time.Second) {
				for range perSecond {
					if _, err := fmt.Fprintf(w, "%s %s\n", at.Format(time.RFC3339Nano), pad); err != nil {
						return // The agent has read enough.
					}
				}
			}
		}
	}
	for name, c := range map[string]struct {
		answer      http.HandlerFunc
		change      func(*kube, *agentv1.PodLogsQuery)
		reads       int
		beforeStart bool
		from, to    time.Time // where the last line is
	}{
		"little":   {answer: busy(since, until, 2), reads: 1, from: until.Add(-time.Second), to: until},
		"much":     {answer: busy(since, until, 18), reads: 2, from: start, to: until},
		"too much": {answer: busy(since, until, 200), reads: 2, beforeStart: true, from: start.Add(-shortlyBefore), to: start},
		"a log that ended before the start": {
			answer: busy(since, start.Add(-10*time.Minute), 10), reads: 1, from: start.Add(-11 * time.Minute), to: start.Add(-10 * time.Minute),
		},
		"a log that ended before the second read": {
			answer: busy(since, start.Add(-5*time.Minute), 18), reads: 2, beforeStart: true, from: since, to: start.Add(-5 * time.Minute),
		},
		"no start": {
			answer: busy(since, until, 18), reads: 1, from: since, to: start,
			change: func(_ *kube, q *agentv1.PodLogsQuery) { q.Start = nil },
		},
		"no reads left": {
			answer: busy(since, until, 18), reads: 1, beforeStart: true, from: since, to: start,
			change: func(k *kube, _ *agentv1.PodLogsQuery) { k.reader.limiter = rate.NewLimiter(0, 1) },
		},
		"no earlier time to begin": {
			answer: busy(since, until, 200), reads: 1, beforeStart: true, from: start.Add(-time.Minute), to: start,
			change: func(_ *kube, q *agentv1.PodLogsQuery) { q.Since = timestamppb.New(start.Add(-time.Minute)) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			k := newKube(t)
			k.answer = c.answer
			logs := k.read(func(q *agentv1.PodLogsQuery) {
				q.Since, q.Until, q.Start = timestamppb.New(since), timestamppb.New(until), timestamppb.New(start)
				if c.change != nil {
					c.change(k, q)
				}
			})
			assert.Len(t, k.asked, c.reads)
			assert.Equal(t, c.beforeStart, logs.GetBeforeStart())
			assert.True(t, logs.GetTruncated())
			require.NotEmpty(t, logs.GetLines())
			last := logs.GetLines()[len(logs.GetLines())-1].GetTime().AsTime()
			assert.False(t, last.Before(c.from) || last.After(c.to), "the last line is from %s after the start", last.Sub(start))
		})
	}

	// What was read first is still there when the second read fails or takes too long.
	for name, second := range map[string]http.HandlerFunc{
		"fails": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"hangs": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			k := newKube(t)
			k.reader.timeout = 6 * time.Second
			k.answer = func(w http.ResponseWriter, r *http.Request) {
				if len(k.asked) == 1 {
					busy(since, until, 18)(w, r)
					return
				}
				second(w, r)
			}
			logs := k.read(func(q *agentv1.PodLogsQuery) {
				q.Since, q.Until, q.Start = timestamppb.New(since), timestamppb.New(until), timestamppb.New(start)
			})
			assert.Len(t, k.asked, 2)
			assert.True(t, logs.GetBeforeStart())
			assert.NotEmpty(t, logs.GetLines())
		})
	}
}

func TestReader_ClockSkew(t *testing.T) {
	for name, skew := range map[string]time.Duration{
		"behind": -5 * time.Second,
		"ahead":  5 * time.Second,
	} {
		t.Run(name, func(t *testing.T) {
			k := newKube(t)
			k.says(logOf("one"))
			serverNow := time.Now().Add(-skew)
			logs, last := k.ask(t.Context(), question(func(q *agentv1.PodLogsQuery) {
				q.Since = timestamppb.New(serverNow.Add(-20 * time.Minute))
				q.Until = timestamppb.New(serverNow.Add(10 * time.Minute))
				q.Start = timestamppb.New(serverNow)
			}))
			assert.Equal(t, agentv1.QueryError_QUERY_ERROR_UNSPECIFIED, last.GetError())
			assert.Len(t, logs.GetLines(), 1)
		})
	}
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

	// The server can wait for a shorter time than the agent would.
	k.reader.timeout = time.Minute
	began := time.Now()
	k.reader.Run(t.Context(), &agentv1.Query{Timeout: durationpb.New(100 * time.Millisecond), Query: &agentv1.Query_PodLogs{PodLogs: question()}},
		func(r *agentv1.QueryResult) error {
			assert.Equal(t, agentv1.QueryError_QUERY_ERROR_TIMEOUT, r.GetError())
			return nil
		})
	assert.Less(t, time.Since(began), 30*time.Second)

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
		"the wrong order":         func(q *agentv1.PodLogsQuery) { q.Until = timestamppb.New(time.Now().Add(-time.Hour)) },
		"a start before the time": func(q *agentv1.PodLogsQuery) { q.Start = timestamppb.New(time.Now().Add(-time.Hour)) },
		"a start after the time":  func(q *agentv1.PodLogsQuery) { q.Start = timestamppb.New(time.Now().Add(time.Hour)) },
		"no lines":                func(q *agentv1.PodLogsQuery) { q.MaxLines = 0 },
		"less than nothing":       func(q *agentv1.PodLogsQuery) { q.MaxBytes = -1 },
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
	for name, part := range hostile {
		text := strings.Repeat(part, (maxWhole-60)/len(part))
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			for b.Loop() {
				redact.Line(text)
			}
		})
	}
}

// hostile are parts of lines for which some rule has much to do.
var hostile = map[string]string{
	"words": "lorem ipsum 12 ", "digits": "4111 1111 ", "names": "password=x ", "base64": "aB3", "colours": "\x1b[1mtoken ", "capitals": "DE12 ",
	"dots": "a.", "colons": "a:", "at": "a@", "slashes": "http://", "lists": "password=[", "no values": "password:", "open quotes": "password='",
	"escaped quotes": `token\"`, "headers": "Authorization: a ", "denied": "authorization: denied ", "expired": "token: expired ", "cookies": "cookie: a ",
	"objects": "password:{", "values": "password value:", "objects with values": `password:{value:{`, "addresses": "x://a:b ", "addresses with users": "x://a:'b@",
	"escaped": "password%3D", "entities": "&quot;token&quot;", "keys": "-----BEGIN PRIVATE KEY-----", "ends of keys": "-----END PRIVATE KEY-----",
	"mail": "a@b.", "quotes": `"'`, "deeper quotes": `\\"\"'`, "phrases": "passphrase: a b c ", "strange words": "password=x aB3456789 ", "one name": "secret",
	"JWT": "eyJa.b.", "Oracle": "a/b@", "wrong characters": "é\xff", "umlauts": "ä@ö.",
	"tokens of one length": inventedTokens[5], "tokens of two lengths": inventedTokens[4] + inventedTokens[5], "written colours": "[36mtoken[0m ",
	"attributes": `password a="`, "attributes in single quotes": "token x = '",
}

// Slow lines must not keep the agent busy for longer than a read may take.
func BenchmarkTail(b *testing.B) {
	for name, part := range hostile {
		line := strings.Repeat(part, (maxWhole-60)/len(part))
		lines := slices.Repeat([]string{line}, maxHeld/len(line))
		text := logOf(lines...)
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			for b.Loop() {
				tail, err := readTail(b.Context(), strings.NewReader(text), time.Now().Add(-time.Hour), time.Now().Add(time.Hour), 1000)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := tail.clean(b.Context(), 1000, 1<<30); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
