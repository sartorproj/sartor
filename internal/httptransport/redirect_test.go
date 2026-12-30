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

package httptransport

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// redirects answers requests without a network: with a redirect for the
// addresses in it, given as status and Location, and with 200 for all others.
type redirects struct {
	to   map[string]redirect
	seen []string
}

type redirect struct {
	status   int
	location string
}

func (r *redirects) RoundTrip(req *http.Request) (*http.Response, error) {
	line := req.Method + " " + req.URL.String()
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if len(body) > 0 {
			line += " " + string(body)
		}
	}
	if req.Header.Get("Authorization") != "Bearer example" {
		line += " without credentials"
	}
	r.seen = append(r.seen, line)
	w := httptest.NewRecorder()
	if to, ok := r.to[req.URL.String()]; ok {
		if to.location != "" {
			w.Header().Set("Location", to.location)
		}
		w.WriteHeader(to.status)
	}
	resp := w.Result()
	resp.Request = req
	return resp, nil
}

func TestNewClient_Redirects(t *testing.T) {
	const start = "https://git.example.com/api"
	refused := func(from, to string) string {
		return from + " redirects to " + to + ", which is not followed because the credentials would be sent there; if the server moved, configure its new address"
	}
	for name, tt := range map[string]struct {
		from, to string
		err      string
	}{
		"other path":                    {start, "https://git.example.com/new?page=2", ""},
		"relative":                      {start, "/new", ""},
		"relative to the path":          {start + "/", "new", ""},
		"without a scheme":              {start, "//git.example.com/new", ""},
		"default port added":            {start, "https://git.example.com:443/api/", ""},
		"default port left out":         {"http://git.example.com:80/api", "http://git.example.com/api/", ""},
		"other case":                    {start, "HTTPS://Git.Example.com/new", ""},
		"IPv6":                          {"http://[::1]:9090/api", "https://[::1]:9443/api", ""},
		"to https":                      {"http://git.example.com/api", start, ""},
		"to https, custom ports":        {"http://git.example.com:8080/api", "https://git.example.com:8443/api", ""},
		"to https from a custom port":   {"http://git.example.com:8080/api", start, ""},
		"to https, same port":           {"http://git.example.com:8080/api", "https://git.example.com:8080/api", ""},
		"other host":                    {start, "https://git.example.org/api", refused("https://git.example.com", "https://git.example.org")},
		"other host to https":           {"http://git.example.com/api", "https://git.example.org/api", refused("http://git.example.com", "https://git.example.org")},
		"subdomain":                     {start, "https://www.git.example.com/api", refused("https://git.example.com", "https://www.git.example.com")},
		"parent domain":                 {start, "https://example.com/api", refused("https://git.example.com", "https://example.com")},
		"host as the start of another":  {start, "https://git.example.com.example.org/api", refused("https://git.example.com", "https://git.example.com.example.org")},
		"host as the user of another":   {start, "https://git.example.com@example.org/api", refused("https://git.example.com", "https://example.org")},
		"other port":                    {start, "https://git.example.com:8443/api", refused("https://git.example.com", "https://git.example.com:8443")},
		"other port without encryption": {"http://git.example.com:8080/api", "http://git.example.com/api", refused("http://git.example.com:8080", "http://git.example.com")},
		"to http":                       {start, "http://git.example.com/api", refused("https://git.example.com", "http://git.example.com")},
		"to http, same port":            {start + ":443", "http://git.example.com:443/api", refused("https://git.example.com", "http://git.example.com:443")},
		"login page":                    {start, "https://login.example.com/authorize?state=hidden#hidden", refused("https://git.example.com", "https://login.example.com")},
		"with a user":                   {start, "https://hidden:hidden@login.example.com/hidden", refused("https://git.example.com", "https://login.example.com")},
		"no address":                    {start, "", "https://git.example.com redirects without a valid address"},
		"broken escape":                 {start, "https://git.example.com/%zz?state=hidden", "https://git.example.com redirects without a valid address"},
		"broken port":                   {start, "https://git.example.com:hidden/", "https://git.example.com redirects without a valid address"},
		"no host":                       {start, "https:///hidden", "https://git.example.com redirects without a valid address"},
		"no web address":                {start, "mailto:hidden@example.com", "https://git.example.com redirects without a valid address"},
		"other protocol":                {start, "ftp://git.example.com/hidden", "https://git.example.com redirects without a valid address"},
	} {
		for _, status := range []int{301, 302, 303, 307, 308} {
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPatch} {
				rt := &redirects{to: map[string]redirect{tt.from: {status, tt.to}}}
				body := ""
				if method != http.MethodGet {
					body = "content"
				}
				req, err := http.NewRequestWithContext(t.Context(), method, tt.from, strings.NewReader(body))
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer example")
				resp, err := NewClient(rt, 0).Do(req)
				first := strings.TrimSpace(method + " " + tt.from + " " + body)
				require.Equal(t, first, rt.seen[0])
				want := tt.err
				if want == "" && method != http.MethodGet && status < 307 {
					want = fmt.Sprintf("%s redirects a %s request with status %d, which is not followed because the request would be lost; "+
						"configure the address after the redirect", strings.TrimSuffix(strings.TrimSuffix(tt.from, "/"), "/api"), method, status)
				}
				if want != "" {
					require.EqualError(t, err, method[:1]+strings.ToLower(method[1:])+` "`+tt.from+`": `+want, name)
					assert.Len(t, rt.seen, 1, name)
					continue
				}
				require.NoError(t, err, name)
				require.NoError(t, resp.Body.Close())
				assert.Equal(t, http.StatusOK, resp.StatusCode, name)
				require.Len(t, rt.seen, 2, name)
				assert.NotContains(t, rt.seen[1], "without credentials", name)
				assert.True(t, strings.HasPrefix(rt.seen[1], method+" "), name)
				assert.True(t, strings.HasSuffix(rt.seen[1], body), name)
			}
		}
	}
}

func TestNewClient_SeveralRedirects(t *testing.T) {
	get := func(t *testing.T, rt *redirects, address string) (*http.Response, error) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer example")
		resp, err := NewClient(rt, 0).Do(req)
		if err == nil {
			require.NoError(t, resp.Body.Close())
		}
		return resp, err
	}

	rt := &redirects{to: map[string]redirect{
		"http://git.example.com/a":  {301, "https://git.example.com/a"},
		"https://git.example.com/a": {308, "/b"},
		"https://git.example.com/b": {302, "https://git.example.com/c"},
	}}
	_, err := get(t, rt, "http://git.example.com/a")
	require.NoError(t, err)
	assert.Equal(t, []string{"GET http://git.example.com/a", "GET https://git.example.com/a", "GET https://git.example.com/b", "GET https://git.example.com/c"}, rt.seen)

	for name, last := range map[string]string{
		"other host": "https://login.example.com", "other port": "https://git.example.com:8443", "back to http": "http://git.example.com",
	} {
		t.Run(name, func(t *testing.T) {
			rt := &redirects{to: map[string]redirect{
				"http://git.example.com/a":               {301, "https://git.example.com/b?state=hidden"},
				"https://git.example.com/b?state=hidden": {302, last + "/c?state=hidden"},
			}}
			_, err := get(t, rt, "http://git.example.com/a")
			require.ErrorContains(t, err, `Get "http://git.example.com/a": https://git.example.com redirects to `+last+", which is not followed")
			assert.NotContains(t, err.Error(), "hidden")
			assert.Len(t, rt.seen, 2)
		})
	}

	rt = &redirects{to: map[string]redirect{"https://git.example.com/a": {302, "/b?state=hidden"}, "https://git.example.com/b?state=hidden": {302, "/a"}}}
	_, err = get(t, rt, "https://git.example.com/a")
	require.EqualError(t, err, `Get "https://git.example.com/a": stopped after 10 redirects`)
}

func TestNewClient_OtherAnswers(t *testing.T) {
	for _, status := range []int{200, 201, 300, 304, 401, 404, 500} {
		rt := &redirects{to: map[string]redirect{"https://git.example.com/a": {status, "https://other.example.com/"}}}
		resp, err := NewClient(rt, 0).Get("https://git.example.com/a")
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, status, resp.StatusCode)
	}
}

type blocking struct{}

func (blocking) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestNewClient_Timeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		_, err := NewClient(blocking{}, 5*time.Second).Get("https://git.example.com/a")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 5*time.Second, time.Since(started))

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://git.example.com/a", nil)
		require.NoError(t, err)
		_, err = NewClient(blocking{}, 0).Do(req)
		require.ErrorIs(t, err, context.Canceled)
	})
}
