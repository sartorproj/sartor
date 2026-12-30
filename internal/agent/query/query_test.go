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

package query

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
)

func instant() *agentv1.Query {
	return &agentv1.Query{Id: 7, Query: &agentv1.Query_Promql{Promql: &agentv1.PromQLQuery{
		Kind: agentv1.QueryKind_QUERY_KIND_INSTANT, Query: "up", Time: "12.5",
	}}}
}

// run returns the parts of the answer.
func run(ctx context.Context, p *Proxy, q *agentv1.Query) []*agentv1.QueryResult {
	var out []*agentv1.QueryResult
	p.Run(ctx, q, func(r *agentv1.QueryResult) error { out = append(out, r); return nil })
	return out
}

func newProxy(t *testing.T, handler http.HandlerFunc, credentials map[string]string) *Proxy {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	dir := ""
	if credentials != nil {
		dir = t.TempDir()
		for name, value := range credentials {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600))
		}
	}
	p, err := New(s.URL+"/prom?extra_label=cluster=a", dir, false, logr.Discard())
	require.NoError(t, err)
	return p
}

func TestProxy_Queries(t *testing.T) {
	var got []string
	p := newProxy(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		user, password, _ := r.BasicAuth()
		got = append(got, strings.Join([]string{r.Method, r.URL.Path, r.URL.RawQuery, r.PostForm.Encode(), user, password}, " "))
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, "answer")
	}, map[string]string{"username": "u", "password": " p "})
	parts := run(t.Context(), p, instant())
	require.Len(t, parts, 1)
	assert.Equal(t, uint64(7), parts[0].GetId())
	assert.Equal(t, int32(422), parts[0].GetStatus())
	assert.Equal(t, "answer", string(parts[0].GetData()))
	assert.True(t, parts[0].GetLast())

	ranged := instant()
	ranged.GetPromql().Kind, ranged.GetPromql().Start, ranged.GetPromql().End, ranged.GetPromql().Step =
		agentv1.QueryKind_QUERY_KIND_RANGE, "1", "2", "3"
	run(t.Context(), p, ranged)
	assert.Equal(t, []string{
		"POST /prom/api/v1/query extra_label=cluster%3Da query=up&time=12.5 u  p ",
		"POST /prom/api/v1/query_range extra_label=cluster%3Da end=2&query=up&start=1&step=3 u  p ",
	}, got)
}

func TestProxy_CredentialsAreReplaced(t *testing.T) {
	var got string
	p := newProxy(t, func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }, map[string]string{"token": "one"})
	run(t.Context(), p, instant())
	assert.Equal(t, "Bearer one", got)
	require.NoError(t, os.WriteFile(filepath.Join(p.CredentialsDir, "token"), []byte("two"), 0o600))
	run(t.Context(), p, instant())
	assert.Equal(t, "Bearer two", got)
	require.NoError(t, os.Remove(filepath.Join(p.CredentialsDir, "token")))
	parts := run(t.Context(), p, instant())
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_UNREACHABLE, parts[0].GetError())
	assert.Contains(t, parts[0].GetMessage(), "no credentials")
}

func TestProxy_GETWhenPOSTIsRefused(t *testing.T) {
	p := newProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_, _ = io.WriteString(w, r.URL.Query().Get("query")+r.URL.Query().Get("extra_label"))
	}, nil)
	assert.Equal(t, "upcluster=a", string(run(t.Context(), p, instant())[0].GetData()))
}

func TestProxy_Limits(t *testing.T) {
	size := 0
	stopped := make(chan struct{}, 1)
	wait := func() {
		t.Helper()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Fatal("the query was not cancelled")
		}
	}
	p := newProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if size < 0 {
			w.(http.Flusher).Flush()
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			stopped <- struct{}{}
			return
		}
		_, _ = io.WriteString(w, strings.Repeat("x", size))
	}, nil)
	p.maxResult = 3 * agentlink.QueryChunk
	for _, s := range []int{0, 1, agentlink.QueryChunk, agentlink.QueryChunk + 1, 3 * agentlink.QueryChunk} {
		size = s
		parts, total := run(t.Context(), p, instant()), 0
		for i, part := range parts {
			assert.LessOrEqual(t, len(part.GetData()), agentlink.QueryChunk)
			assert.Equal(t, i == len(parts)-1, part.GetLast())
			assert.Equal(t, i == 0, part.GetStatus() == http.StatusOK)
			total += len(part.GetData())
		}
		assert.Equal(t, s, total)
	}
	size = 3*agentlink.QueryChunk + 1
	parts := run(t.Context(), p, instant())
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_TOO_LARGE, parts[len(parts)-1].GetError())

	size = -1
	slow := instant()
	slow.Timeout = durationpb.New(500 * time.Millisecond)
	parts = run(t.Context(), p, slow)
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_TIMEOUT, parts[len(parts)-1].GetError())
	wait()

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	assert.Empty(t, run(ctx, p, instant()), "nobody waits any more")
	wait()
}

func TestProxy_Errors(t *testing.T) {
	p, err := New("http://user:secret@127.0.0.1:1/x", "", false, logr.Discard())
	require.NoError(t, err)
	parts := run(t.Context(), p, instant())
	require.Len(t, parts, 1)
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_UNREACHABLE, parts[0].GetError())
	assert.NotContains(t, parts[0].GetMessage(), "secret")
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_UNSUPPORTED, run(t.Context(), p, &agentv1.Query{Id: 1})[0].GetError())

	for _, address := range []string{"", "prometheus:9090", "ftp://x", "http://"} {
		_, err := New(address, "", false, logr.Discard())
		require.Error(t, err, address)
	}
	_, err = New("http://user:secret@host:port", "", false, logr.Discard())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret")
}
