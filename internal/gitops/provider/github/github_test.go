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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew(t *testing.T) {
	tests := []struct {
		name    string
		config  Config
		wantErr bool
	}{
		{
			name: "basic config",
			config: Config{
				Token: "test-token",
			},
			wantErr: false,
		},
		{
			name: "config with base URL",
			config: Config{
				Token:   "test-token",
				BaseURL: "https://github.company.com/api/v3",
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, err := New(tt.config)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.NotNil(t, provider)
		})
	}
}

func TestProvider_Name(t *testing.T) {
	p, err := New(Config{Token: "test-token"})
	require.NoError(t, err)
	assert.Equal(t, "github", p.Name())
}

func TestParseRepository(t *testing.T) {
	tests := []struct {
		name       string
		repository string
		wantOwner  string
		wantRepo   string
		wantErr    bool
	}{
		{
			name:       "valid repository",
			repository: "owner/repo",
			wantOwner:  "owner",
			wantRepo:   "repo",
			wantErr:    false,
		},
		{
			name:       "valid repository with org",
			repository: "my-org/my-repo",
			wantOwner:  "my-org",
			wantRepo:   "my-repo",
			wantErr:    false,
		},
		{
			name:       "invalid - no slash",
			repository: "invalid",
			wantErr:    true,
		},
		{
			name:       "invalid - nested group",
			repository: "group/subgroup/repo",
			wantErr:    true,
		},
		{
			name:       "invalid - empty",
			repository: "",
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			owner, repo, err := parseRepository(tt.repository)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantOwner, owner)
			assert.Equal(t, tt.wantRepo, repo)
		})
	}
}

func TestExtractLabels(t *testing.T) {
	tests := []struct {
		name   string
		labels []*struct{ Name *string }
		want   []string
	}{
		{
			name:   "empty labels",
			labels: nil,
			want:   []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractLabels(nil)
			assert.Equal(t, tt.want, result)
		})
	}
}

func TestConfig_Fields(t *testing.T) {
	cfg := Config{
		Token:   "my-token",
		BaseURL: "https://api.github.com",
	}

	assert.Equal(t, "my-token", cfg.Token)
	assert.Equal(t, "https://api.github.com", cfg.BaseURL)
}

// MockGitHubServer creates a mock GitHub API server for testing
func MockGitHubServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	return httptest.NewServer(handler)
}

func TestProvider_GetFileContent_InvalidRepo(t *testing.T) {
	p, err := New(Config{Token: "test-token"})
	require.NoError(t, err)

	_, err = p.GetFileContent(context.Background(), "invalid-repo", "path/to/file", "main")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid repository format")
}

func TestProvider_CreateBranch_InvalidRepo(t *testing.T) {
	p, err := New(Config{Token: "test-token"})
	require.NoError(t, err)

	err = p.CreateBranch(context.Background(), "invalid-repo", "new-branch", "main")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid repository format")
}

func TestProvider_BranchExists_InvalidRepo(t *testing.T) {
	p, err := New(Config{Token: "test-token"})
	require.NoError(t, err)

	_, err = p.BranchExists(context.Background(), "invalid-repo", "branch")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid repository format")
}

func TestProvider_CreatePullRequest_InvalidRepo(t *testing.T) {
	p, err := New(Config{Token: "test-token"})
	require.NoError(t, err)

	_, err = p.CreatePullRequest(context.Background(), provider.CreatePRRequest{
		Repository: "invalid-repo",
		Title:      "Test PR",
		Body:       "Test body",
		HeadBranch: "feature",
		BaseBranch: "main",
	})
	assert.Error(t, err)
}

func TestProvider_GetPullRequest_InvalidRepo(t *testing.T) {
	p, err := New(Config{Token: "test-token"})
	require.NoError(t, err)

	_, err = p.GetPullRequest(context.Background(), "invalid-repo", 1)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid repository format")
}

func TestProvider_GetPullRequestByBranch_InvalidRepo(t *testing.T) {
	p, err := New(Config{Token: "test-token"})
	require.NoError(t, err)

	_, err = p.GetPullRequestByBranch(context.Background(), "invalid-repo", "feature")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid repository format")
}

func TestProvider_ClosePullRequest_InvalidRepo(t *testing.T) {
	p := testProvider(t, func(http.ResponseWriter, *http.Request) { t.Error("nothing is sent") })
	_, err := p.ClosePullRequest(t.Context(), "invalid", 1, "too low")
	require.Error(t, err)
}

func TestProvider_HasLabel_InvalidRepo(t *testing.T) {
	p, err := New(Config{Token: "test-token"})
	require.NoError(t, err)

	_, err = p.HasLabel(context.Background(), "invalid-repo", 1, "label")
	assert.Error(t, err)
}

func TestProvider_Commit_InvalidRepo(t *testing.T) {
	p, err := New(Config{Token: "test-token"})
	require.NoError(t, err)

	_, err = p.Commit(context.Background(), provider.CommitRequest{
		Repository: "invalid-repo",
		Branch:     "main",
		Message:    "test commit",
		Changes:    nil,
	})
	assert.Error(t, err)
}

// Integration-style tests with mock server

func TestProvider_CreatePullRequest_Labels(t *testing.T) {
	tests := []struct {
		name        string
		labels      []string
		status      int
		wantLabels  []string
		wantCalls   int
		wantWarning string
	}{
		{name: "no labels, no request", wantLabels: []string{}},
		{name: "added", labels: []string{"automation", "sartor"}, status: http.StatusOK, wantLabels: []string{"automation", "sartor"}, wantCalls: 1},
		{name: "a failure is a warning", labels: []string{"automation", "sartor"}, status: http.StatusForbidden, wantLabels: []string{}, wantCalls: 1,
			wantWarning: "could not add the labels automation, sartor: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "POST /api/v3/repos/acme/gitops/pulls":
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"number": 7, "state": "open", "html_url": "https://github.example/acme/gitops/pull/7"}`))
				case "POST /api/v3/repos/acme/gitops/issues/7/labels":
					calls++
					var names []string
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&names))
					assert.Equal(t, tt.labels, names)
					w.WriteHeader(tt.status)
					if tt.status != http.StatusOK {
						_, _ = w.Write([]byte(`{"message": "Resource not accessible by personal access token"}`))
						return
					}
					out := make([]map[string]string, 0, len(names))
					for _, n := range names {
						out = append(out, map[string]string{"name": n})
					}
					_ = json.NewEncoder(w).Encode(out)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
			}))
			defer server.Close()

			p, err := New(Config{Token: "test-token", BaseURL: server.URL})
			require.NoError(t, err)
			pr, err := p.CreatePullRequest(context.Background(), provider.CreatePRRequest{
				Repository: "acme/gitops", Title: "t", HeadBranch: "sartor/a", BaseBranch: "main", Labels: tt.labels,
			})
			require.NoError(t, err)
			assert.Equal(t, 7, pr.Number)
			assert.Equal(t, tt.wantLabels, pr.Labels)
			assert.Equal(t, tt.wantCalls, calls)
			if tt.wantWarning == "" {
				assert.Empty(t, pr.Warning)
				return
			}
			assert.Contains(t, pr.Warning, tt.wantWarning)
			assert.Contains(t, pr.Warning, "Resource not accessible")
			assert.NotContains(t, pr.Warning, "test-token")
		})
	}
}

func TestProvider_CheckConnection(t *testing.T) {
	status := http.StatusOK
	p := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v3/user", r.URL.Path)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"login": "testuser"}`))
	})
	connection, err := p.CheckConnection(t.Context())
	require.NoError(t, err)
	assert.Nil(t, connection.TokenExpiresAt)

	status = http.StatusUnauthorized
	_, err = p.CheckConnection(t.Context())
	require.ErrorContains(t, err, "failed to connect to GitHub")
	assert.NotContains(t, err.Error(), "test-token")
}

// TestProvider_PullRequestState checks GitHub's responses against the
// provider-neutral states.
func TestProvider_PullRequestState(t *testing.T) {
	mergedAt := time.Date(2026, 3, 4, 10, 30, 0, 0, time.UTC)
	tests := []struct {
		name string
		body string
		want provider.PullRequest
	}{
		{
			name: "open, with GitHub's test merge commit",
			body: `{"number":7,"html_url":"https://github.com/o/r/pull/7","state":"open","merged":false,"merge_commit_sha":"testmerge"}`,
			want: provider.PullRequest{State: provider.StateOpen},
		},
		{
			name: "merged",
			body: `{"number":7,"html_url":"https://github.com/o/r/pull/7","state":"closed","merged":true,"merged_at":"2026-03-04T10:30:00Z","merge_commit_sha":"abc"}`,
			want: provider.PullRequest{State: provider.StateMerged, IsMerged: true, MergedAt: &mergedAt, MergeCommitSHA: "abc"},
		},
		{
			name: "merged, as list responses report it",
			body: `{"number":7,"html_url":"https://github.com/o/r/pull/7","state":"closed","merged_at":"2026-03-04T10:30:00Z","merge_commit_sha":"abc"}`,
			want: provider.PullRequest{State: provider.StateMerged, IsMerged: true, MergedAt: &mergedAt, MergeCommitSHA: "abc"},
		},
		{
			name: "closed with a label",
			body: `{"number":7,"html_url":"https://github.com/o/r/pull/7","state":"closed","merged":false,"merged_at":null,"merge_commit_sha":"testmerge","labels":[{"name":"sartor-ignore"}]}`,
			want: provider.PullRequest{State: provider.StateClosed, Labels: []string{"sartor-ignore"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v3/repos/o/r/pulls/7", r.URL.Path)
				_, _ = w.Write([]byte(tt.body))
			})
			got, err := p.GetPullRequest(context.Background(), "o/r", 7)
			require.NoError(t, err)
			tt.want.Number, tt.want.URL = 7, "https://github.com/o/r/pull/7"
			if tt.want.Labels == nil {
				tt.want.Labels = []string{}
			}
			assert.Equal(t, &tt.want, got)
		})
	}
}

func TestProvider_GetPullRequest_Errors(t *testing.T) {
	reset := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	limit := func(err error) *provider.RateLimitError {
		var limited *provider.RateLimitError
		require.ErrorAs(t, err, &limited)
		return limited
	}
	tests := []struct {
		name    string
		handler http.HandlerFunc
		check   func(t *testing.T, err error)
	}{
		{"missing", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) },
			func(t *testing.T, err error) { assert.ErrorIs(t, err, provider.ErrNotFound) }},
		{"primary rate limit", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		}, func(t *testing.T, err error) { assert.True(t, limit(err).ResetAt.Equal(reset)) }},
		{"secondary rate limit", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit",` +
				`"documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`))
		}, func(t *testing.T, err error) {
			assert.WithinDuration(t, time.Now().Add(2*time.Minute), limit(err).ResetAt, 10*time.Second)
		}},
		{"server error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
			func(t *testing.T, err error) {
				var limited *provider.RateLimitError
				assert.NotErrorAs(t, err, &limited)
				assert.NotErrorIs(t, err, provider.ErrNotFound)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := testProvider(t, tt.handler).GetPullRequest(context.Background(), "o/r", 7)
			require.Error(t, err)
			tt.check(t, err)
		})
	}
}

func testProvider(t *testing.T, handler http.HandlerFunc) *Provider {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	p, err := New(Config{Token: "test-token", BaseURL: server.URL})
	require.NoError(t, err)
	return p
}

// TestProvider_Commit_ParentSHA: the commit goes on top of the given one, and
// a branch that moved on since is not rewritten.
func TestProvider_Commit_ParentSHA(t *testing.T) {
	for name, tt := range map[string]struct {
		status  int
		message string
		moved   bool
	}{
		"unchanged branch": {status: http.StatusOK},
		"moved branch":     {status: http.StatusUnprocessableEntity, message: "Update is not a fast forward", moved: true},
		"protected branch": {status: http.StatusUnprocessableEntity, message: "Changes must be made through a pull request."},
	} {
		t.Run(name, func(t *testing.T) {
			p := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
				path := r.URL.Path[strings.Index(r.URL.Path, "/repos/"):]
				var body map[string]any
				if r.Method != http.MethodGet {
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				}
				switch r.Method + " " + path {
				case "GET /repos/acme/gitops/git/commits/head-1":
					_, _ = w.Write([]byte(`{"sha":"head-1","tree":{"sha":"tree-1"}}`))
				case "POST /repos/acme/gitops/git/blobs", "POST /repos/acme/gitops/git/trees":
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"sha":"new"}`))
				case "POST /repos/acme/gitops/git/commits":
					assert.Equal(t, []any{"head-1"}, body["parents"])
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"sha":"commit-2"}`))
				case "PATCH /repos/acme/gitops/git/refs/heads/sartor/apps/web":
					assert.NotEqual(t, true, body["force"])
					w.WriteHeader(tt.status)
					_ = json.NewEncoder(w).Encode(map[string]string{"message": tt.message})
				default:
					t.Errorf("unexpected request %s %s", r.Method, path)
				}
			})
			sha, err := p.Commit(context.Background(), provider.CommitRequest{
				Repository: "acme/gitops", Branch: "sartor/apps/web", ParentSHA: "head-1",
				Message: "example", Changes: []provider.FileChange{{Path: "values.yaml", Content: []byte("a: 1\n")}},
			})
			if tt.status == http.StatusOK {
				require.NoError(t, err)
				assert.Equal(t, "commit-2", sha)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tt.moved, errors.Is(err, provider.ErrBranchMoved))
		})
	}
}
