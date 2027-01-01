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

package gitlab

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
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

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/provider/gitlab/gitlabtest"
	"github.com/sartorproj/sartor/internal/gitops/provider/providertest"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/httptransport/redirecttest"
)

const testProject = "acme/platform/git.ops"

func init() { retryDelay = time.Millisecond }

func secret(server *gitlabtest.Server) map[string][]byte {
	return map[string][]byte{"token": []byte(server.Token + "\n")}
}

func connect(t *testing.T, server *gitlabtest.Server) *Provider {
	t.Helper()
	p, err := NewFromConfig(provider.Config{Type: provider.TypeGitLab, BaseURL: server.BaseURL(), Secret: secret(server)})
	require.NoError(t, err)
	return p.(*Provider)
}

func newPerson(server *gitlabtest.Server) *person {
	return &person{
		http: server.Client(), api: server.BaseURL() + apiPath, token: server.Token, project: testProject, base: "main", created: func(string) {},
	}
}

func TestFakeServer(t *testing.T) {
	for _, prefix := range []string{"", "/tools/gitlab"} {
		t.Run("prefix "+prefix, func(t *testing.T) {
			server := gitlabtest.New(t, prefix, testProject, providertest.Files())
			server.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
				if r.UserAgent() == "sartor" && r.Method != http.MethodGet {
					assert.Contains(t, r.URL.Path, prefix+"/api/v4/projects/40/", "writes use the ID of the project")
				}
				return false
			}
			runLive(t, newPerson(server), connect(t, server), "sartor/")
		})
	}
}

// runLive holds the tests that a fake and a real GitLab have to pass.
func runLive(t *testing.T, p *person, gitlab *Provider, prefix string) {
	env := p.env(gitlab, prefix)
	providertest.Run(t, env)

	t.Run("squashed", func(t *testing.T) {
		branch, base := env.Branch("squashed"), env.Branch("squashed-into")
		p.push(t, base, map[string]string{providertest.Other: "other: 2\n"})
		result := providertest.Apply(t, gitlab, env.Request(branch, base, "150m"))
		head := p.merge(t, result.PR.Number, true)
		pr, err := gitlab.GetPullRequest(t.Context(), p.project, result.PR.Number)
		require.NoError(t, err)
		assert.Equal(t, provider.StateMerged, pr.State)
		assert.Equal(t, head, pr.MergeCommitSHA)
	})

	t.Run("the source branch of an open merge request is gone", func(t *testing.T) {
		branch := env.Branch("deleted")
		providertest.Apply(t, gitlab, env.Request(branch, env.Base, "150m"))
		p.deleteBranch(t, branch)
		open, err := gitlab.FindOpenPullRequest(t.Context(), p.project, branch, env.Base)
		require.NoError(t, err)
		assert.Nil(t, open)
		// GitLab closes it some time later, so the same or a new one is used.
		second := providertest.Apply(t, gitlab, env.Request(branch, env.Base, "180m"))
		assert.Equal(t, provider.StateOpen, second.PR.State)
		assert.Contains(t, env.File(t, branch, providertest.Values), "cpu: 180m")
	})

	t.Run("a description never runs quick actions", func(t *testing.T) {
		req := env.Request(env.Branch("quick-actions"), env.Base, "150m")
		req.Body = "See:\n/title changed by a quick action\n  /title changed\n/usr/bin stays\n/merge\nend"
		result := providertest.Apply(t, gitlab, req)
		again, err := gitlab.UpdatePullRequest(t.Context(), p.project, result.PR.Number, req.Title, req.Body)
		require.NoError(t, err)
		assert.Equal(t, provider.StateOpen, again.State)
		for _, body := range []string{result.PR.Body, again.Body} {
			assert.Equal(t, "See:\n\\/title changed by a quick action\n  \\/title changed\n/usr/bin stays\n\\/merge\nend", body)
		}
		pr, err := gitlab.GetPullRequest(t.Context(), p.project, result.PR.Number)
		require.NoError(t, err)
		assert.Equal(t, req.Title, pr.Title)
	})

	t.Run("labels", func(t *testing.T) {
		req := env.Request(env.Branch("labels"), env.Base, "150m")
		one, two, byPerson := prefix+"one", prefix+"zwei größe", prefix+"person"
		req.Labels = []string{one, two, prefix + "a,b"}
		req.Title = strings.Repeat("ä", 300)
		result := providertest.Apply(t, gitlab, req)
		assert.ElementsMatch(t, []string{one, two}, result.PR.Labels)
		assert.Equal(t, fmt.Sprintf("could not add the labels [%q]: GitLab labels have no comma and at most 255 characters", prefix+"a,b"), result.PR.Warning)
		assert.Equal(t, strings.Repeat("ä", 252)+"...", result.PR.Title)

		p.must(t, http.MethodPut, mergeRequestPath(result.PR.Number), map[string]string{"add_labels": byPerson}, nil)
		req = env.Request(req.Branch, env.Base, "180m")
		req.Labels = []string{one}
		assert.ElementsMatch(t, []string{one, two, byPerson}, providertest.Apply(t, gitlab, req).PR.Labels, "labels of others stay")
	})
}

func TestMergeCommitSHA(t *testing.T) {
	for _, tt := range []struct {
		method string
		squash bool
	}{{gitlabtest.MergeCommit, false}, {gitlabtest.MergeCommit, true}, {gitlabtest.FastForward, false}, {gitlabtest.FastForward, true}} {
		t.Run(fmt.Sprintf("%s squash %t", tt.method, tt.squash), func(t *testing.T) {
			server := gitlabtest.New(t, "", testProject, providertest.Files())
			server.Do(func(p *gitlabtest.Project) { p.MergeMethod = tt.method })
			gitlab, someone := connect(t, server), newPerson(server)
			env := someone.env(gitlab, "sartor/")
			result := providertest.Apply(t, gitlab, env.Request("sartor/api", "main", "150m"))
			head := someone.merge(t, result.PR.Number, tt.squash)
			pr, err := gitlab.GetPullRequest(t.Context(), testProject, result.PR.Number)
			require.NoError(t, err)
			assert.Equal(t, head, pr.MergeCommitSHA, "the last commit of the target branch")
		})
	}
}

func TestStates(t *testing.T) {
	server := gitlabtest.New(t, "", testProject, providertest.Files())
	gitlab := connect(t, server)
	env := newPerson(server).env(gitlab, "sartor/")
	result := providertest.Apply(t, gitlab, env.Request("sartor/api", "main", "150m"))
	for state, want := range map[string]string{"opened": provider.StateOpen, "locked": provider.StateOpen, "closed": provider.StateClosed, "merged": provider.StateMerged} {
		server.Do(func(p *gitlabtest.Project) { p.MergeRequests[0].State = state })
		pr, err := gitlab.GetPullRequest(t.Context(), testProject, result.PR.Number)
		require.NoError(t, err)
		assert.Equal(t, want, pr.State, state)
		assert.Equal(t, state == "merged", pr.IsMerged)
		assert.Equal(t, state == "merged", pr.MergedAt != nil, "a merge without a time gets the time of the last change")
	}
}

// TestSourceBranchIsGone covers the time until GitLab closes the merge request
// of a deleted branch.
func TestSourceBranchIsGone(t *testing.T) {
	server := gitlabtest.New(t, "", testProject, providertest.Files())
	gitlab := connect(t, server)
	env := newPerson(server).env(gitlab, "sartor/")
	first := providertest.Apply(t, gitlab, env.Request("sartor/api", "main", "150m"))
	server.Do(func(p *gitlabtest.Project) { p.DeleteBranch("sartor/api") })
	second := providertest.Apply(t, gitlab, env.Request("sartor/api", "main", "180m"))
	assert.Equal(t, first.PR.Number, second.PR.Number, "the open one is used")
	assert.Contains(t, env.File(t, "sartor/api", providertest.Values), "cpu: 180m")
}

// TestClosePullRequest_Fails has a GitLab that refuses one of the requests that close a merge request.
func TestClosePullRequest_Fails(t *testing.T) {
	for name, tt := range map[string]struct {
		method, suffix string
		closed         bool
	}{
		"the project can't be read": {http.MethodGet, "/projects/" + strings.ReplaceAll(testProject, "/", "%2F"), false},
		"it can't be closed":        {http.MethodPut, "/merge_requests/1", false},
		"no comment is possible":    {http.MethodPost, "/merge_requests/1/notes", true},
	} {
		t.Run(name, func(t *testing.T) {
			server := gitlabtest.New(t, "", testProject, providertest.Files())
			env := newPerson(server).env(connect(t, server), "sartor/")
			providertest.Apply(t, env.Provider, env.Request("sartor/api", "main", "150m"))
			server.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				return r.Method == tt.method && strings.HasSuffix(r.URL.EscapedPath(), tt.suffix) && answer(w, http.StatusForbidden, `{"message": "403 Forbidden"}`)
			}
			pr, err := connect(t, server).ClosePullRequest(t.Context(), testProject, 1, "too low")
			var state string
			server.Do(func(p *gitlabtest.Project) { state = p.MergeRequests[0].State })
			if !tt.closed {
				require.ErrorContains(t, err, "403")
				assert.Equal(t, "opened", state)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, provider.StateClosed, pr.State)
			assert.Equal(t, "closed", state)
			assert.Contains(t, pr.Warning, "could not comment on it")
		})
	}
}

func TestForksAreIgnored(t *testing.T) {
	server := gitlabtest.New(t, "", testProject, providertest.Files())
	server.Do(func(p *gitlabtest.Project) {
		p.MergeRequests = []*gitlabtest.MergeRequest{{IID: 1, SourceProjectID: 77, TargetProjectID: p.ID, SourceBranch: "sartor/api", TargetBranch: "main", State: "opened"}}
	})
	gitlab := connect(t, server)
	env := newPerson(server).env(gitlab, "sartor/")
	assert.Equal(t, 2, providertest.Apply(t, gitlab, env.Request("sartor/api", "main", "150m")).PR.Number)
}

// TestTrackingIsOneRequest: every check of every open merge request counts
// against the rate limit.
func TestTrackingIsOneRequest(t *testing.T) {
	server := gitlabtest.New(t, "", testProject, providertest.Files())
	env := newPerson(server).env(connect(t, server), "sartor/")
	providertest.Apply(t, env.Provider, env.Request("sartor/api", "main", "150m"))
	before := len(server.Requests())
	_, err := connect(t, server).GetPullRequest(t.Context(), testProject, 1)
	require.NoError(t, err)
	assert.Equal(t, []string{"GET /projects/acme%2Fplatform%2Fgit.ops/merge_requests/1"}, server.Requests()[before:])
}

func TestProtectedBranch(t *testing.T) {
	server := gitlabtest.New(t, "", testProject, providertest.Files())
	server.Do(func(p *gitlabtest.Project) { p.Protected = []string{"sartor/api"} })
	gitlab := connect(t, server)
	env := newPerson(server).env(gitlab, "sartor/")
	_, err := writeback.Apply(t.Context(), gitlab, env.Request("sartor/api", "main", "150m"))
	require.ErrorContains(t, err, "the GitLab token may not write to branch sartor/api: its user needs at least the Developer role")
	exists, err := gitlab.BranchExists(t.Context(), testProject, "sartor/api")
	require.NoError(t, err)
	assert.False(t, exists)
	server.Do(func(p *gitlabtest.Project) { assert.Empty(t, p.MergeRequests) })

	head, err := gitlab.GetBranchSHA(t.Context(), testProject, "main")
	require.NoError(t, err)
	replyAlways(http.StatusBadRequest, `{"message": "13:GitLab: You are not allowed to force push code to a protected branch on this project."}`)(server)
	gitlab.projects[testProject] = &project{ID: 40}
	_, err = gitlab.Commit(t.Context(), provider.CommitRequest{Repository: testProject, Branch: "sartor/api", StartSHA: head})
	require.ErrorContains(t, err, "must allow the user to push and to force push: 13:GitLab: You are not allowed")
}

// TestBranchMovedInOneRequest covers a push between the check of the branch
// and the commit, which only GitLab can notice.
func TestBranchMovedInOneRequest(t *testing.T) {
	for _, message := range []string{
		"The file has changed since you started editing it: a.yaml",
		"Could not update refs/heads/sartor/api. Please refresh and try again.",
		"9:cannot lock ref: expected old object ID",
	} {
		server := gitlabtest.New(t, "", testProject, providertest.Files())
		gitlab := connect(t, server)
		head, err := gitlab.GetBranchSHA(t.Context(), testProject, "main")
		require.NoError(t, err)
		server.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			return r.Method == http.MethodPost && answer(w, http.StatusBadRequest, `{"message": `+strconv.Quote(message)+`}`)
		}
		req := provider.CommitRequest{Repository: testProject, Branch: "main", Message: "m", ParentSHA: head}
		_, err = gitlab.Commit(t.Context(), req)
		assert.ErrorIs(t, err, provider.ErrBranchMoved)
		req.ParentSHA = ""
		_, err = gitlab.Commit(t.Context(), req)
		assert.NotErrorIs(t, err, provider.ErrBranchMoved)
		assert.ErrorContains(t, err, message)
	}
}

func answer(w http.ResponseWriter, status int, body string) bool {
	if strings.HasPrefix(body, "{") {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	_, _ = fmt.Fprint(w, body)
	return true
}

func TestCheckConnection(t *testing.T) {
	day := time.Date(2030, 5, 6, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		mutate  func(*gitlabtest.Server)
		want    *time.Time
		wantErr string
	}{
		{name: "never expires"},
		{name: "expires on a day", mutate: func(s *gitlabtest.Server) { s.ExpiresAt = "2030-05-06" }, want: &day},
		{name: "expires at a time", mutate: func(s *gitlabtest.Server) { s.ExpiresAt = "2030-05-06T00:00:00.000Z" }, want: &day},
		{name: "fine-grained", mutate: func(s *gitlabtest.Server) { s.Scopes = []string{"granular"} }},
		{name: "fine-grained without the permission to read itself", mutate: replyAlways(http.StatusForbidden,
			`{"error": "insufficient_granular_scope", "error_description": "Access denied: requires the permission read_personal_access_token"}`)},
		{name: "token GitLab says nothing about", mutate: replyAlways(http.StatusNotFound, `{"message": "404 Not found"}`)},
		{name: "wrong scope", mutate: func(s *gitlabtest.Server) { s.Scopes = []string{"read_api", "read_repository"} },
			wantErr: "the GitLab token has the scope read_api, read_repository but needs the scope api"},
		{name: "expired", mutate: replyAlways(http.StatusUnauthorized, `{"error": "invalid_token", "error_description": "Token is expired. You can either do re-authorization or token refresh."}`),
			wantErr: "failed to connect to GitLab: the GitLab token is invalid, expired or revoked: Token is expired."},
		{name: "reported as inactive", mutate: replyAlways(http.StatusOK, `{"active": false, "scopes": ["api"]}`), wantErr: "the token is expired or revoked"},
		{name: "wrong address", mutate: replyAlways(http.StatusNotFound, "<html>nothing here</html>"), wantErr: "failed to connect to GitLab"},
		{name: "login page", mutate: replyAlways(http.StatusOK, "<html>please log in</html>"), wantErr: "is not the expected JSON"},
		{name: "down", mutate: replyAlways(http.StatusBadGateway, "<html>bad gateway</html>"), wantErr: "GitLab is not available (status 502)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := gitlabtest.New(t, "", testProject, nil)
			if tt.mutate != nil {
				tt.mutate(server)
			}
			got, err := connect(t, server).CheckConnection(t.Context())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.NotContains(t, err.Error(), server.Token)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.TokenExpiresAt)
		})
	}
}

func replyAlways(status int, body string) func(*gitlabtest.Server) {
	return func(s *gitlabtest.Server) {
		s.Intercept = func(w http.ResponseWriter, _ *http.Request) bool { return answer(w, status, body) }
	}
}

// calls is every operation of the provider, by name.
var calls = map[string]func(ctx context.Context, p *Provider) error{
	"GetFileContent": func(ctx context.Context, p *Provider) error {
		_, err := p.GetFileContent(ctx, testProject, "a.yaml", "main")
		return err
	},
	"GetBranchSHA": func(ctx context.Context, p *Provider) error {
		_, err := p.GetBranchSHA(ctx, testProject, "main")
		return err
	},
	"BranchExists": func(ctx context.Context, p *Provider) error {
		_, err := p.BranchExists(ctx, testProject, "main")
		return err
	},
	"CreateBranch": func(ctx context.Context, p *Provider) error { return p.CreateBranch(ctx, testProject, "a", "main") },
	"Commit": func(ctx context.Context, p *Provider) error {
		_, err := p.Commit(ctx, provider.CommitRequest{Repository: testProject, Branch: "main"})
		return err
	},
	"CreatePullRequest": func(ctx context.Context, p *Provider) error {
		_, err := p.CreatePullRequest(ctx, provider.CreatePRRequest{Repository: testProject})
		return err
	},
	"UpdatePullRequest": func(ctx context.Context, p *Provider) error {
		_, err := p.UpdatePullRequest(ctx, testProject, 1, "t", "b")
		return err
	},
	"FindOpenPullRequest": func(ctx context.Context, p *Provider) error {
		_, err := p.FindOpenPullRequest(ctx, testProject, "a", "main")
		return err
	},
	"GetPullRequest": func(ctx context.Context, p *Provider) error {
		_, err := p.GetPullRequest(ctx, testProject, 1)
		return err
	},
	"GetPullRequestByBranch": func(ctx context.Context, p *Provider) error {
		_, err := p.GetPullRequestByBranch(ctx, testProject, "a")
		return err
	},
	"HasLabel": func(ctx context.Context, p *Provider) error {
		_, err := p.HasLabel(ctx, testProject, 1, "a")
		return err
	},
}

// TestAnswers checks for every operation that a failure is explained and is
// never taken for a missing file, branch or merge request.
func TestAnswers(t *testing.T) {
	const page = "<html>an error page</html>"
	tests := []struct {
		name, body string
		status     int
		want       string
	}{
		{"revoked token", `{"message": "401 Unauthorized"}`, http.StatusUnauthorized, "the GitLab token is invalid, expired or revoked: 401 Unauthorized"},
		{"missing scope", `{"error": "insufficient_scope", "error_description": "The request requires higher privileges."}`, http.StatusForbidden,
			"the GitLab token does not have the api scope: The request requires higher privileges."},
		{"missing role", `{"message": "403 Forbidden"}`, http.StatusForbidden, "it needs at least the Developer role in the project: 403 Forbidden"},
		{"missing permission of a fine-grained token", `{"error": "insufficient_granular_scope", "error_description": "requires the permission create_commit"}`,
			http.StatusForbidden, "requires the permission create_commit"},
		{"down", page, http.StatusBadGateway, "GitLab is not available (status 502)"},
		{"maintenance", page, http.StatusServiceUnavailable, "GitLab is not available (status 503)"},
		{"error in GitLab", `{"message": "500 Internal Server Error"}`, http.StatusInternalServerError, "GitLab is not available (status 500): 500 Internal Server Error"},
		{"login page", page, http.StatusOK, "is not the expected JSON"},
		{"validation", `{"message": {"title": ["is too long"]}}`, http.StatusBadRequest, `GitLab answered with status 400: {"title": ["is too long"]}`},
		{"write at a former path", `{"error": "405 Method Not Allowed"}`, http.StatusMethodNotAllowed,
			"the GitLab project was renamed or moved; update spec.writeBack.repository"},
		{"cut off", "", 0, "GitLab's answer was cut off"},
	}
	for _, tt := range tests {
		for name, call := range calls {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				server := gitlabtest.New(t, "", testProject, nil)
				server.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
					if tt.status == 0 {
						w.Header().Set("Content-Length", "1000")
						return answer(w, http.StatusOK, `{"id"`)
					}
					return answer(w, tt.status, tt.body)
				}
				err := call(t.Context(), connect(t, server))
				require.ErrorContains(t, err, tt.want)
				assert.NotContains(t, err.Error(), server.Token)
				require.NotErrorIs(t, err, provider.ErrNotFound)
				assert.NotErrorIs(t, err, provider.ErrAlreadyExists)
				assert.NotErrorIs(t, err, provider.ErrBranchMoved)
				assert.LessOrEqual(t, len(server.Requests()), 2, "no retry storm")
			})
		}
	}
}

func TestReadsAreTriedAgain(t *testing.T) {
	server := gitlabtest.New(t, "", testProject, providertest.Files())
	failures := 1
	server.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		failures--
		return failures >= 0 && answer(w, http.StatusBadGateway, "")
	}
	gitlab := connect(t, server)
	_, err := gitlab.resolve(t.Context(), testProject)
	require.NoError(t, err)

	failures = 1
	require.Error(t, gitlab.CreateBranch(t.Context(), testProject, "a", "main"), "a write may have happened")
	assert.Equal(t, "POST /projects/40/repository/branches", server.Requests()[len(server.Requests())-1])
}

func TestRateLimit(t *testing.T) {
	now := time.Now()
	in := func(d time.Duration) time.Time { return now.Add(d) }
	tests := []struct {
		name   string
		header map[string]string
		want   time.Time
	}{
		{"seconds to wait", map[string]string{"Retry-After": "120", "RateLimit-Reset": strconv.FormatInt(in(time.Hour).Unix(), 10)}, in(2 * time.Minute)},
		{"time of the reset", map[string]string{"RateLimit-Reset": strconv.FormatInt(in(time.Hour).Unix(), 10)}, in(time.Hour)},
		{"nothing", nil, in(defaultRateLimitWait)},
		{"nonsense", map[string]string{"Retry-After": "soon", "RateLimit-Reset": "1"}, in(defaultRateLimitWait)},
	}
	for _, tt := range tests {
		for name, call := range calls {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				server := gitlabtest.New(t, "", testProject, nil)
				server.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
					for k, v := range tt.header {
						w.Header().Set(k, v)
					}
					return answer(w, http.StatusTooManyRequests, "Retry later\n")
				}
				err := call(t.Context(), connect(t, server))
				var limited *provider.RateLimitError
				require.ErrorAs(t, err, &limited)
				assert.WithinDuration(t, tt.want, limited.ResetAt, 5*time.Second)
				assert.Len(t, server.Requests(), 1)
			})
		}
	}
}

func TestTimeout(t *testing.T) {
	server := gitlabtest.New(t, "", testProject, nil)
	ctx, cancel := context.WithCancel(t.Context())
	server.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		cancel()
		<-r.Context().Done()
		return true
	}
	_, err := connect(t, server).GetPullRequest(ctx, testProject, 1)
	require.ErrorIs(t, err, context.Canceled)
}

func TestArchivedProject(t *testing.T) {
	server := gitlabtest.New(t, "", testProject, providertest.Files())
	server.Do(func(p *gitlabtest.Project) { p.Archived = true })
	gitlab := connect(t, server)
	env := newPerson(server).env(gitlab, "sartor/")
	_, err := writeback.Apply(t.Context(), gitlab, env.Request("sartor/api", "main", "150m"))
	require.EqualError(t, err, "the GitLab project "+testProject+" is archived and read-only")
	for _, r := range server.Requests() {
		assert.True(t, strings.HasPrefix(r, "GET "), r)
	}
}

func TestMissingProject(t *testing.T) {
	server := gitlabtest.New(t, "", "acme/other", providertest.Files())
	for name, call := range calls {
		if name == "BranchExists" {
			continue
		}
		err := call(t.Context(), connect(t, server))
		require.ErrorIs(t, err, provider.ErrNotFound, name)
		assert.ErrorContains(t, err, "GitLab project "+testProject+": not found: it does not exist, was renamed or moved, or the token has no access to it", name)
	}
}

// A web server without GitLab's API answers everything with its own page.
func TestNoAPI(t *testing.T) {
	server := gitlabtest.New(t, "", testProject, providertest.Files())
	server.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		return answer(w, http.StatusNotFound, "<html>no such page</html>")
	}
	_, err := connect(t, server).GetFileContent(t.Context(), testProject, providertest.Values, "main")
	require.ErrorIs(t, err, provider.ErrNotFound)
	assert.ErrorContains(t, err, "GitLab's API does not answer; check gitProvider.baseURL")
}

func TestRenamedProject(t *testing.T) {
	const renamed = "acme/new-home/gitops"
	for _, redirects := range []bool{true, false} {
		t.Run(fmt.Sprintf("redirects %t", redirects), func(t *testing.T) {
			server := gitlabtest.New(t, "/gitlab", testProject, providertest.Files())
			server.RedirectFormer = redirects
			env := newPerson(server).env(connect(t, server), "sartor/")
			first := providertest.Apply(t, env.Provider, env.Request("sartor/api", "main", "150m"))
			server.Rename(renamed)
			env.Provider = connect(t, server)

			pr, err := env.Provider.GetPullRequest(t.Context(), testProject, first.PR.Number)
			if !redirects {
				require.ErrorIs(t, err, provider.ErrNotFound)
				assert.ErrorContains(t, err, "was renamed or moved")
				_, err = writeback.Apply(t.Context(), env.Provider, env.Request("sartor/api", "main", "180m"))
				require.ErrorIs(t, err, provider.ErrNotFound)

				// The path in the Tailoring is corrected: without a redirect,
				// nothing shows that the recorded address is of this project.
				pr, err = env.Provider.GetPullRequest(t.Context(), renamed, first.PR.Number)
				require.NoError(t, err)
				assert.Empty(t, pr.Warning)
				same, err := provider.SamePullRequest(t.Context(), env.Provider, first.PR.URL, pr)
				require.NoError(t, err)
				assert.False(t, same)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, server.BaseURL()+"/"+renamed+"/-/merge_requests/1", pr.URL)
			assert.Equal(t, "found the project at "+renamed+": set spec.writeBack.repository to it", pr.Warning)
			same, err := provider.SamePullRequest(t.Context(), env.Provider, first.PR.URL, pr)
			require.NoError(t, err)
			assert.True(t, same)

			req := env.Request("sartor/api", "main", "180m")
			req.Change = recordOf(first.PR)
			second := providertest.Apply(t, env.Provider, req)
			assert.Equal(t, writeback.OutcomeUpdated, second.Outcome, "writes work at the former path")
			assert.Equal(t, first.PR.URL, second.PR.URL, "it stays the recorded one")
			assert.Contains(t, second.PR.Warning, renamed)

			// Somebody creates another project at the former path.
			server.AddProject(testProject, providertest.Files())
			same, err = provider.SamePullRequest(t.Context(), connect(t, server), first.PR.URL, pr)
			require.NoError(t, err)
			assert.False(t, same)
		})
	}
}

func TestSamePullRequest(t *testing.T) {
	server := gitlabtest.New(t, "/gitlab", testProject, nil)
	base := server.BaseURL()
	for _, tt := range []struct {
		url  string
		want bool
	}{
		{"", true},
		{base + "/" + testProject + "/-/merge_requests/3", true},
		{base + "/ACME/platform/git.ops/-/merge_requests/3", true},
		{base + "/" + testProject + "/-/merge_requests/4", false},
		{base + "/acme/gone/-/merge_requests/3", false},
		{"https://github.com/acme/gitops/pull/3", false},
		{"https://gitlab.example.org/gitlab/" + testProject + "/-/merge_requests/3", false},
		{"%zz", false},
	} {
		got, err := provider.SamePullRequest(t.Context(), connect(t, server), tt.url,
			&provider.PullRequest{Number: 3, URL: base + "/" + testProject + "/-/merge_requests/3"})
		require.NoError(t, err, tt.url)
		assert.Equal(t, tt.want, got, tt.url)
	}

	replyAlways(http.StatusUnauthorized, "{}")(server)
	_, err := provider.SamePullRequest(t.Context(), connect(t, server), base+"/acme/old/-/merge_requests/3",
		&provider.PullRequest{Number: 3, URL: base + "/" + testProject + "/-/merge_requests/3"})
	require.Error(t, err, "an unknown answer is not a no")
}

func TestRedirects(t *testing.T) {
	var leaked []string
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		leaked = append(leaked, r.Header.Get("Authorization"))
	}))
	defer other.Close()
	server := gitlabtest.New(t, "", testProject, nil)
	target := other.URL
	server.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, target+r.URL.Path, http.StatusFound)
		return true
	}
	for name, call := range calls {
		err := call(t.Context(), connect(t, server))
		require.ErrorContains(t, err, "redirects to "+other.URL+", which is not followed because the token would be sent there; check gitProvider.baseURL", name)
	}
	assert.Empty(t, leaked, "not even a request without the token")

	target = server.URL
	require.ErrorContains(t, calls["GetPullRequest"](t.Context(), connect(t, server)), "redirects too often")
	gitlab := connect(t, server)
	gitlab.projects[testProject] = &project{ID: 40}
	require.ErrorContains(t, gitlab.CreateBranch(t.Context(), testProject, "a", "main"), "redirects a POST request, which is not followed")
}

func TestRedirectsToAnotherServer(t *testing.T) {
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			redirecttest.Refused(t, func(t *testing.T, server *httptest.Server, address string) error {
				t.Helper()
				p, err := New(Config{Token: "example-token", BaseURL: address,
					CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})})
				require.NoError(t, err)
				return call(t.Context(), p)
			})
		})
	}
}

func recordOf(pr *provider.PullRequest) *autoscalingv1alpha1.ChangeRecord {
	return &autoscalingv1alpha1.ChangeRecord{Provider: provider.TypeGitLab, PRNumber: pr.Number, PRUrl: pr.URL}
}

func TestPrivateCA(t *testing.T) {
	server := gitlabtest.NewUnstarted(t, "", testProject, providertest.Files())
	server.Config.ErrorLog = nil
	server.StartTLS()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	foreign := httptest.NewUnstartedServer(nil)
	foreign.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	foreign.StartTLS()
	defer foreign.Close()

	tests := []struct {
		name, base string
		ca         []byte
		wantErr    string
	}{
		{name: "right", ca: ca},
		{name: "one of several", ca: slices.Concat([]byte("# our authorities\n"), ca, ca)},
		{name: "missing", wantErr: "put the certificate of its authority in the key ca.crt of the Git provider's Secret"},
		{name: "wrong host", ca: ca, base: strings.Replace(server.URL, "127.0.0.1", "localhost", 1), wantErr: "is for another host; check gitProvider.baseURL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := server.URL
			if tt.base != "" {
				base = tt.base
			}
			p, err := NewFromConfig(provider.Config{BaseURL: base, Secret: map[string][]byte{"token": []byte(server.Token), "ca.crt": tt.ca}})
			require.NoError(t, err)
			_, err = p.CheckConnection(t.Context())
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	_, err := NewFromConfig(provider.Config{BaseURL: server.URL, Secret: map[string][]byte{"token": []byte("x"), "ca.crt": []byte("no certificate")}})
	var secretErr *provider.SecretError
	require.ErrorAs(t, err, &secretErr)
	assert.ErrorContains(t, err, "ca.crt")
}

func TestNewFromConfig(t *testing.T) {
	token := map[string][]byte{"token": []byte("example-token")}
	for _, tt := range []struct {
		base, want, wantErr string
	}{
		{base: "", want: "https://gitlab.com"},
		{base: "https://gitlab.example.com/", want: "https://gitlab.example.com"},
		{base: "https://gitlab.example.com/api/v4/", want: "https://gitlab.example.com"},
		{base: "https://example.com/tools/gitlab", want: "https://example.com/tools/gitlab"},
		{base: "http://127.0.0.1:8080", want: "http://127.0.0.1:8080"},
		{base: "http://gitlab.example.com", wantErr: "the token is only sent over https"},
		{base: "gitlab.example.com", want: "https://gitlab.example.com"},
		{base: "https://user:secret@gitlab.example.com", wantErr: "expected a URL such as https://gitlab.example.com"},
	} {
		p, err := NewFromConfig(provider.Config{BaseURL: tt.base, Secret: token})
		if tt.wantErr != "" {
			require.ErrorContains(t, err, tt.wantErr, tt.base)
			continue
		}
		require.NoError(t, err, tt.base)
		assert.Equal(t, tt.want, p.(*Provider).client.base.String())
		assert.Equal(t, provider.TypeGitLab, p.Name())
	}

	for _, data := range []map[string][]byte{nil, {"token": []byte(" \n")}} {
		_, err := NewFromConfig(provider.Config{Secret: data})
		var secretErr *provider.SecretError
		require.ErrorAs(t, err, &secretErr)
	}
}

func TestEscapeQuickActions(t *testing.T) {
	for in, want := range map[string]string{
		"/merge":                "\\/merge",
		"a\r\n/assign @me\r\nb": "a\r\n\\/assign @me\r\nb",
		"\t/close now":          "\t\\/close now",
		"/apps/api/values.yaml": "/apps/api/values.yaml",
		"see /merge":            "see /merge",
		"- /merge":              "- /merge",
		"\\/merge":              "\\/merge",
	} {
		assert.Equal(t, want, escapeQuickActions(in))
		assert.Equal(t, want, escapeQuickActions(want), "a second time changes nothing")
	}
}

func TestUnexpectedStatusIsNamed(t *testing.T) {
	var failed *statusError
	server := gitlabtest.New(t, "", testProject, nil)
	replyAlways(http.StatusTeapot, "")(server)
	_, err := connect(t, server).GetPullRequest(t.Context(), testProject, 1)
	require.True(t, errors.As(err, &failed))
	assert.Equal(t, "GitLab answered with status 418", failed.Error())
}
