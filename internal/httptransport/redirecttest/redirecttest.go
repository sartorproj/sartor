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

// Package redirecttest checks how a client that sends credentials treats
// redirects.
package redirecttest

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// queryValue is in the query of every redirect. Errors must not repeat it.
const queryValue = "example-query-value"

// Call sends a request with credentials to address, which is on server. It
// must accept the certificate of server.
type Call func(t *testing.T, server *httptest.Server, address string) error

// Request is one that arrived.
type Request struct{ Method, Path, Authorization, Body string }

type recorder struct {
	mu       sync.Mutex
	requests []Request
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.requests = append(r.requests, Request{req.Method, req.URL.Path, req.Header.Get("Authorization"), string(body)})
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, "{}")
}

// NotFollowed checks that nothing is sent to another server, whatever call
// does with the error. It returns the errors, each with the address of the
// other server.
func NotFollowed(t *testing.T, call Call) map[string]error {
	t.Helper()
	errs := map[string]error{}
	for _, status := range []int{
		http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
	} {
		for name, other := range map[string]struct {
			start func(http.Handler) *httptest.Server
			host  string
		}{
			"host":  {httptest.NewTLSServer, "localhost"},
			"port":  {httptest.NewTLSServer, "127.0.0.1"},
			"plain": {httptest.NewServer, "127.0.0.1"},
		} {
			func() {
				received := &recorder{}
				target := other.start(received)
				defer target.Close()
				address := strings.Replace(target.URL, "127.0.0.1", other.host, 1)
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Location", address+"/login?next="+queryValue)
					w.WriteHeader(status)
				}))
				defer server.Close()
				for _, path := range []string{"", "/", "/prefix", "/prefix/"} {
					err := call(t, server, server.URL+path)
					require.Error(t, err, "%d to another %s", status, name)
					assert.Empty(t, received.requests, "%d to another %s", status, name)
					assert.NotContains(t, err.Error(), queryValue)
					errs[fmt.Sprintf("%d %s %s", status, address, path)] = err
				}
			}()
		}
	}
	return errs
}

// Refused is NotFollowed for clients whose errors name both servers.
func Refused(t *testing.T, call Call) {
	t.Helper()
	for name, err := range NotFollowed(t, func(t *testing.T, server *httptest.Server, address string) error {
		err := call(t, server, address)
		if err != nil {
			assert.ErrorContains(t, err, server.URL+" redirects to ")
		}
		return err
	}) {
		assert.ErrorContains(t, err, " redirects to "+strings.Fields(name)[1]+", which is not followed")
	}
}

// Followed checks that a request arrives unchanged after redirects that keep
// the method, within the same server and from http to https.
func Followed(t *testing.T, call Call) {
	t.Helper()
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for name, start := range map[string]func(http.Handler) *httptest.Server{"same server": nil, "to https": httptest.NewTLSServer} {
			before, after := &recorder{}, &recorder{}
			target := ""
			if start != nil {
				server := start(after)
				defer server.Close()
				target = server.URL
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/moved/") {
					after.ServeHTTP(w, r)
					return
				}
				before.ServeHTTP(httptest.NewRecorder(), r)
				w.Header().Set("Location", target+"/moved"+r.URL.RequestURI())
				w.WriteHeader(status)
			}))
			defer server.Close()
			_ = call(t, server, server.URL)

			require.NotEmpty(t, before.requests)
			assert.NotEmpty(t, before.requests[0].Authorization)
			for i := range before.requests {
				before.requests[i].Path = "/moved" + before.requests[i].Path
			}
			// A client may renew its token between the two.
			assert.ElementsMatch(t, before.requests, after.requests, "%d, %s", status, name)
		}
	}
}
