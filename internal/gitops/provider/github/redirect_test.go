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

package github

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/httptransport/redirecttest"
)

func setTransport(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	before := http.DefaultTransport
	http.DefaultTransport = rt
	t.Cleanup(func() { http.DefaultTransport = before })
}

func acceptTestCertificates(t *testing.T) {
	t.Helper()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	setTransport(t, transport)
}

func TestRedirects(t *testing.T) {
	acceptTestCertificates(t)
	app := testAppConfig(t)
	for name, config := range map[string]Config{"token": {Token: testToken}, "app": app} {
		for _, method := range []string{"GetPullRequest", "CreatePullRequest", "UpdatePullRequest", "CheckConnection"} {
			t.Run(name+"/"+method, func(t *testing.T) {
				call := func(t *testing.T, _ *httptest.Server, address string) error {
					t.Helper()
					config.BaseURL = address
					p, err := New(config)
					require.NoError(t, err)
					return providerCalls[method](t.Context(), p)
				}
				redirecttest.Refused(t, call)
				redirecttest.Followed(t, call)
			})
		}
	}
}

func TestRedirects_InstallationToken(t *testing.T) {
	var received []string
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { received = append(received, r.URL.String()) }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token": %q, "expires_at": %q}`, testToken, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
			return
		}
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	config := testAppConfig(t)
	config.BaseURL = server.URL
	p, err := New(config)
	require.NoError(t, err)
	for method, call := range providerCalls {
		require.ErrorContains(t, call(t.Context(), p), server.URL+" redirects to "+other.URL+", which is not followed", method)
	}
	assert.Empty(t, received)
}

func TestLoginPageOnTheSameServer(t *testing.T) {
	p := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/login" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html>Sign in</html>")
	})
	_, err := p.GetPullRequest(t.Context(), "acme/gitops", 7)
	require.ErrorContains(t, err, "failed to get pull request: invalid character")
	assert.NotErrorIs(t, err, provider.ErrNotFound)
}

// TestWritesAreNotLost: without the error, they would arrive as reads.
func TestWritesAreNotLost(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther} {
		for _, method := range []string{"Commit", "CreateBranch", "CreatePullRequest", "UpdatePullRequest"} {
			api := &authServer{t: t, failAt: 100}
			p := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
				if path, moved := strings.CutPrefix(r.URL.Path, "/moved"); moved {
					r.URL.Path = path
					api.ServeHTTP(w, r)
					return
				}
				w.Header().Set("Location", "/moved"+r.URL.RequestURI())
				w.WriteHeader(status)
			})
			require.ErrorContains(t, providerCalls[method](t.Context(), p), "which is not followed because the request would be lost", method)
		}
	}
}

// renamed is github.com with the repository acme/former, which is now number
// 42. GitHub keeps the method of writes.
type renamed struct {
	t         *testing.T
	redirects int
}

func (r *renamed) RoundTrip(req *http.Request) (*http.Response, error) {
	assert.Equal(r.t, "https://api.github.com", req.URL.Scheme+"://"+req.URL.Host)
	assert.Equal(r.t, "Bearer "+testToken, req.Header.Get("Authorization"))
	w := httptest.NewRecorder()
	if path, former := strings.CutPrefix(req.URL.Path, "/repos/acme/former/"); former {
		r.redirects++
		location := *req.URL
		location.Path = "/repositories/42/" + path
		w.Header().Set("Location", location.String())
		w.WriteHeader(http.StatusTemporaryRedirect)
		if req.Method == http.MethodGet {
			w = httptest.NewRecorder()
			w.Header().Set("Location", location.String())
			w.WriteHeader(http.StatusMovedPermanently)
		}
	} else {
		if req.Method != http.MethodGet {
			body, err := io.ReadAll(req.Body)
			require.NoError(r.t, err)
			assert.NotEmpty(r.t, body)
		}
		(&authServer{t: r.t, failAt: 2}).ServeHTTP(w, req)
	}
	resp := w.Result()
	resp.Request = req
	return resp, nil
}

func TestRenamedRepository(t *testing.T) {
	for method, call := range map[string]func(*Provider) error{
		"read": func(p *Provider) error {
			_, err := p.GetFileContent(t.Context(), "acme/former", "values.yaml", "main")
			return err
		},
		"commit": func(p *Provider) error {
			_, err := p.Commit(t.Context(), provider.CommitRequest{Repository: "acme/former", Branch: "sartor/api", Message: "m", StartSHA: "start",
				Changes: []provider.FileChange{{Path: "values.yaml", Content: []byte("a: 1")}}})
			return err
		},
		"create": func(p *Provider) error {
			_, err := p.CreatePullRequest(t.Context(), provider.CreatePRRequest{Repository: "acme/former", Title: "t", HeadBranch: "h", BaseBranch: "main"})
			return err
		},
		"update": func(p *Provider) error {
			_, err := p.UpdatePullRequest(t.Context(), "acme/former", 7, "t", "b")
			return err
		},
		"check": func(p *Provider) error { _, err := p.GetPullRequest(t.Context(), "acme/former", 7); return err },
	} {
		t.Run(method, func(t *testing.T) {
			github := &renamed{t: t}
			setTransport(t, github)
			p, err := New(Config{Token: testToken})
			require.NoError(t, err)
			require.NoError(t, call(p))
			assert.Positive(t, github.redirects)
		})
	}
}
