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
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// testToken has none of the prefixes of GitHub's tokens, so that it is only
// recognized because it was sent.
const testToken = "example/Token+0123456789"

// providerCalls calls every method that returns an error. A warning counts as
// an error.
var providerCalls = map[string]func(context.Context, *Provider) error{
	"CheckConnection": func(ctx context.Context, p *Provider) error {
		_, err := p.CheckConnection(ctx)
		return err
	},
	"GetFileContent": func(ctx context.Context, p *Provider) error {
		_, err := p.GetFileContent(ctx, "acme/gitops", "values.yaml", "main")
		return err
	},
	"CreateBranch": func(ctx context.Context, p *Provider) error {
		return p.CreateBranch(ctx, "acme/gitops", "sartor/api", "main")
	},
	"GetBranchSHA": func(ctx context.Context, p *Provider) error {
		_, err := p.GetBranchSHA(ctx, "acme/gitops", "main")
		return err
	},
	"BranchExists": func(ctx context.Context, p *Provider) error {
		_, err := p.BranchExists(ctx, "acme/gitops", "main")
		return err
	},
	"Commit": func(ctx context.Context, p *Provider) error {
		_, err := p.Commit(ctx, provider.CommitRequest{Repository: "acme/gitops", Branch: "sartor/api", Message: "m", StartSHA: "start",
			Changes: []provider.FileChange{{Path: "values.yaml", Content: []byte("a: 1")}}})
		return err
	},
	"CreatePullRequest": func(ctx context.Context, p *Provider) error {
		pr, err := p.CreatePullRequest(ctx, provider.CreatePRRequest{Repository: "acme/gitops", Title: "t", HeadBranch: "sartor/api",
			BaseBranch: "main", Labels: []string{"sartor"}})
		if err == nil && pr.Warning != "" {
			return fmt.Errorf("warning: %s", pr.Warning)
		}
		return err
	},
	"UpdatePullRequest": func(ctx context.Context, p *Provider) error {
		_, err := p.UpdatePullRequest(ctx, "acme/gitops", 7, "t", "b")
		return err
	},
	"FindOpenPullRequest": func(ctx context.Context, p *Provider) error {
		_, err := p.FindOpenPullRequest(ctx, "acme/gitops", "sartor/api", "main")
		return err
	},
	"ClosePullRequest": func(ctx context.Context, p *Provider) error {
		pr, err := p.ClosePullRequest(ctx, "acme/gitops", 7, "too low")
		if err == nil && pr.Warning != "" {
			return errors.New(pr.Warning) // It is closed, only without a comment.
		}
		return err
	},
	"GetPullRequest": func(ctx context.Context, p *Provider) error {
		_, err := p.GetPullRequest(ctx, "acme/gitops", 7)
		return err
	},
	"GetPullRequestByBranch": func(ctx context.Context, p *Provider) error {
		_, err := p.GetPullRequestByBranch(ctx, "acme/gitops", "sartor/api")
		return err
	},
	"HasLabel": func(ctx context.Context, p *Provider) error {
		_, err := p.HasLabel(ctx, "acme/gitops", 7, "sartor")
		return err
	},
}

// authServer is a GitHub API that answers the requests before failAt with
// success and the others with fail.
type authServer struct {
	t      *testing.T
	failAt int
	fail   func(w http.ResponseWriter, r *http.Request, sent string)
	// failAuth makes the request for an installation token fail too.
	failAuth bool

	requests int
	jwts     []string
	tokens   []string
}

func (s *authServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sent := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if strings.HasSuffix(r.URL.Path, "/access_tokens") {
		s.jwts = append(s.jwts, sent)
		if s.failAuth {
			s.fail(w, r, sent)
			return
		}
		// Every token has already expired, so that each request renews it.
		s.tokens = append(s.tokens, fmt.Sprintf("installation/Token+%d-0123456789", len(s.tokens)))
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"token": %q, "expires_at": %q}`, s.tokens[len(s.tokens)-1], time.Now().UTC().Format(time.RFC3339))
		return
	}
	s.requests++
	if len(s.tokens) > 0 {
		assert.Equal(s.t, s.tokens[len(s.tokens)-1], sent)
	}
	if s.requests >= s.failAt {
		s.fail(w, r, sent)
		return
	}
	if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/git/commits/") {
		_, _ = fmt.Fprint(w, `{"sha": "abc", "tree": {"sha": "abc"}}`)
		return
	}
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls") || strings.HasSuffix(r.URL.Path, "/labels") {
		_, _ = fmt.Fprint(w, `[]`)
		return
	}
	_, _ = fmt.Fprint(w, `{"sha": "abc", "number": 7, "state": "open", "object": {"sha": "abc"}, "type": "file", "content": ""}`)
}

func answer(status int, message func(sent string) string) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, _ *http.Request, sent string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": message(sent)})
	}
}

func testAppConfig(t *testing.T) Config {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return Config{AppID: 12, InstallationID: 34, PrivateKey: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})}
}

// assertClean checks that text has neither of the secrets nor most of its
// base64 form.
func assertClean(t *testing.T, text string, secrets ...string) {
	t.Helper()
	unescaped, err := url.QueryUnescape(text)
	if err != nil {
		unescaped = text
	}
	for _, secret := range secrets {
		for _, s := range []string{text, unescaped, strings.ReplaceAll(text, `\u002f`, "/")} {
			assert.NotContains(t, s, secret)
			for before := range 3 {
				encoded := base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("x", before) + secret))
				assert.NotContains(t, s, encoded[4:len(encoded)-4])
			}
		}
	}
}

func TestErrorsHaveNoCredentials(t *testing.T) {
	methods := reflect.TypeFor[provider.Provider]()
	for i := range methods.NumMethod() {
		if name := methods.Method(i).Name; name != "Name" {
			require.Contains(t, providerCalls, name, "every method that returns an error is tested")
		}
	}

	type failure struct {
		fail func(http.ResponseWriter, *http.Request, string)
		// want is what the error still says.
		want string
	}
	refused := func(form func(string) string) failure {
		return failure{answer(http.StatusForbidden, func(sent string) string { return "not allowed for " + form(sent) + " today" }), "403 not allowed for "}
	}
	failures := map[string]failure{
		"message": refused(func(s string) string { return "Bearer " + s }),
		"query":   refused(url.QueryEscape),
		"base64":  refused(func(s string) string { return base64.StdEncoding.EncodeToString([]byte("Bearer " + s)) }),
		"JSON": refused(func(s string) string {
			b, _ := json.Marshal(map[string]string{"Authorization": "Bearer " + s})
			return strings.ReplaceAll(string(b), "/", `\u002f`)
		}),
		"details": {func(w http.ResponseWriter, _ *http.Request, sent string) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Validation Failed", "errors": []map[string]string{{"resource": "Ref", "message": "bad " + sent}}})
		}, "422 Validation Failed [{Resource:Ref"},
		"redirect": {func(w http.ResponseWriter, _ *http.Request, sent string) {
			w.Header().Set("Location", "http://127.0.0.1:1/login?header="+url.QueryEscape(sent))
			w.WriteHeader(http.StatusTemporaryRedirect)
		}, " redirects to http://127.0.0.1:1, which is not followed"},
		"not HTTP": {func(w http.ResponseWriter, _ *http.Request, sent string) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_, _ = fmt.Fprintf(conn, "%s\r\n\r\n", sent)
				_ = conn.Close()
			}
		}, "malformed HTTP"},
	}
	app := testAppConfig(t)
	for authentication, config := range map[string]Config{"token": {Token: testToken}, "app": app} {
		for failureName, failure := range failures {
			for method, call := range providerCalls {
				t.Run(strings.Join([]string{authentication, failureName, method}, "/"), func(t *testing.T) {
					// Every request of the method fails once.
					for failAt := 1; ; failAt++ {
						s := &authServer{t: t, failAt: failAt, fail: failure.fail}
						server := httptest.NewServer(s)
						config.BaseURL = server.URL
						p, err := New(config)
						require.NoError(t, err)
						err = call(t.Context(), p)
						server.Close()
						if s.requests < failAt {
							require.NoError(t, err)
							require.Greater(t, failAt, 1)
							return
						}
						require.ErrorContains(t, err, failure.want)
						if method == "CheckConnection" {
							assert.ErrorContains(t, err, "failed to connect to GitHub: ")
						}
						assertClean(t, err.Error(), append(append([]string{testToken}, s.jwts...), s.tokens...)...)
					}
				})
			}
		}
	}

	for failureName, failure := range failures {
		t.Run("app without an installation token/"+failureName, func(t *testing.T) {
			for method, call := range providerCalls {
				s := &authServer{t: t, fail: failure.fail, failAuth: true}
				server := httptest.NewServer(s)
				config := app
				config.BaseURL = server.URL
				p, err := New(config)
				require.NoError(t, err)
				err = call(t.Context(), p)
				server.Close()
				require.ErrorContains(t, err, failure.want, method)
				require.ErrorContains(t, err, "failed to create GitHub App installation token", method)
				require.Len(t, s.jwts, 1)
				assertClean(t, err.Error(), s.jwts...)
			}
		})
	}
}

// TestErrorOfEarlierCredentials: tokens that were renewed since are removed
// too.
func TestErrorOfEarlierCredentials(t *testing.T) {
	s := &authServer{t: t, failAt: 3}
	s.fail = answer(http.StatusForbidden, func(sent string) string { return "not " + s.tokens[0] + " but " + sent })
	server := httptest.NewServer(s)
	defer server.Close()
	config := testAppConfig(t)
	config.BaseURL = server.URL
	p, err := New(config)
	require.NoError(t, err)
	for range 2 {
		_, err = p.GetPullRequest(t.Context(), "acme/gitops", 7)
		require.NoError(t, err)
	}
	_, err = p.GetPullRequest(t.Context(), "acme/gitops", 7)
	require.ErrorContains(t, err, "403 not REDACTED but REDACTED []")
	require.Len(t, s.tokens, 3)
}

func TestErrorOfAnUnreadableAnswer(t *testing.T) {
	p := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"number": 7, "merged_at": %q}`, r.Header.Get("Authorization"))
	})
	_, err := p.GetPullRequest(t.Context(), "acme/gitops", 7)
	require.ErrorContains(t, err, "failed to get pull request: parsing time")
	assertClean(t, err.Error(), "test-token")
}

// TestCleanedErrorsKeepTheirMeaning: callers tell errors apart as without the
// cleaning.
func TestCleanedErrorsKeepTheirMeaning(t *testing.T) {
	limited := func(header, value, documentation string) func(http.ResponseWriter, *http.Request, string) {
		return func(w http.ResponseWriter, _ *http.Request, sent string) {
			w.Header().Set(header, value)
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(time.Hour).Unix()))
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "too many requests of " + sent, "documentation_url": documentation})
		}
	}
	run := func(t *testing.T, method string, failAt int, fail func(http.ResponseWriter, *http.Request, string)) error {
		t.Helper()
		server := httptest.NewServer(&authServer{t: t, failAt: failAt, fail: fail})
		defer server.Close()
		p, err := New(Config{Token: testToken, BaseURL: server.URL})
		require.NoError(t, err)
		err = providerCalls[method](t.Context(), p)
		require.Error(t, err)
		assertClean(t, err.Error(), testToken)
		return err
	}
	says := func(text string) func(string) string { return func(sent string) string { return text + " " + sent } }

	for name, fail := range map[string]func(http.ResponseWriter, *http.Request, string){
		"primary":   limited("X-RateLimit-Remaining", "0", ""),
		"secondary": limited("X-RateLimit-Remaining", "1", "https://docs.github.com/rest/overview#about-secondary-rate-limits"),
	} {
		t.Run(name+" rate limit", func(t *testing.T) {
			err := run(t, "GetPullRequest", 1, fail)
			var limited *provider.RateLimitError
			require.ErrorAs(t, err, &limited)
			assert.WithinDuration(t, time.Now().Add(time.Hour), limited.ResetAt, 10*time.Second)
			assert.ErrorContains(t, limited, "too many requests of REDACTED")
			assert.ErrorContains(t, err, "too many requests of REDACTED")
		})
	}
	t.Run("not found", func(t *testing.T) {
		notFound := answer(http.StatusNotFound, says("Not Found"))
		for _, method := range []string{"GetFileContent", "GetBranchSHA", "GetPullRequest"} {
			assert.ErrorIs(t, run(t, method, 1, notFound), provider.ErrNotFound)
		}
	})
	t.Run("already exists", func(t *testing.T) {
		assert.ErrorIs(t, run(t, "CreatePullRequest", 1, answer(http.StatusUnprocessableEntity, says("already exists"))), provider.ErrAlreadyExists)
	})
	t.Run("branch moved", func(t *testing.T) {
		assert.ErrorIs(t, run(t, "Commit", 6, answer(http.StatusUnprocessableEntity, says("not a fast forward"))), provider.ErrBranchMoved)
	})
	t.Run("canceled", func(t *testing.T) {
		original := fmt.Errorf("%s: %w", testToken, context.Canceled)
		sent := &credentials{}
		sent.add(testToken)
		sent.clean(&original)
		assert.EqualError(t, original, "REDACTED: context canceled")
		assert.ErrorIs(t, original, context.Canceled)
	})
}

func TestCredentialsAreBounded(t *testing.T) {
	c := &credentials{}
	for i := range 3 * maxCredentials {
		c.add(fmt.Sprintf("example-token-%02d", i))
		c.add(fmt.Sprintf("example-token-%02d", i))
	}
	c.add("")
	require.Len(t, c.values, maxCredentials)
	assert.Equal(t, "REDACTED", c.removeFrom(fmt.Sprintf("example-token-%02d", 3*maxCredentials-1)))
	unrelated := fmt.Errorf("the server is not available")
	assert.Same(t, unrelated, c.cleaned(unrelated))
	assert.NoError(t, c.cleaned(nil))
}
