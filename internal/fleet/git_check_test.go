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

package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

const gitToken = "ghp-hunter2hunter2hunter2"

// gitHost answers like GitHub or GitLab, and repeats the token, as a proxy may.
type gitHost struct {
	*testing.T
	*httptest.Server
	fleet   *Fleet
	kube    client.Client
	atelier *autoscalingv1alpha1.Atelier
	// answers are the status and the body by the end of the path, and other paths are 200 {}.
	answers map[string]answer
	header  http.Header
	asked   []string
}

type answer struct {
	status int
	body   string
}

func newGitHost(t *testing.T, typ autoscalingv1alpha1.GitProviderType) *gitHost {
	t.Helper()
	h := &gitHost{T: t, answers: map[string]answer{}, header: http.Header{}}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.asked = append(h.asked, r.Method+" "+r.URL.Path)
		for name, values := range h.header {
			w.Header()[name] = values
		}
		w.Header().Set("Content-Type", "application/json")
		for path, a := range h.answers {
			if strings.HasSuffix(r.URL.Path, path) {
				w.WriteHeader(a.status)
				_, _ = fmt.Fprint(w, a.body)
				return
			}
		}
		_, _ = fmt.Fprint(w, "{}")
	}))
	t.Cleanup(h.Close)
	h.atelier = &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	h.atelier.Spec.GitProvider = autoscalingv1alpha1.GitProviderConfig{Type: typ, BaseURL: h.URL, SecretRef: corev1.SecretReference{Name: "git"}}
	// From the time when a controller was there.
	h.atelier.Status.GitProviderConnected = true
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "sartor", Name: "git"}, Data: map[string][]byte{"token": []byte(gitToken)}}
	h.kube = fake.NewClientBuilder().WithScheme(fleettest.Scheme(t)).WithObjects(h.atelier, secret).Build()
	db := databasetest.New(t)
	h.fleet = New(Options{
		WriteToGit: true, DB: db, Clusters: clusters.NewStore(db), Agents: fleettest.NewAgents(), Kubernetes: h.kube, Namespace: "sartor",
		Own: store.Kubernetes{Client: h.kube}, Cluster: "server", Log: logr.Discard(),
	})
	return h
}

func (h *gitHost) exec(sql string) {
	h.Helper()
	_, err := h.fleet.DB.Exec(h.Context(), sql)
	require.NoError(h, err)
}

func (h *gitHost) shown(scope access.Scope) service.GitConnection {
	h.Helper()
	c, err := h.fleet.GitConnection(h.Context(), h.atelier, scope)
	require.NoError(h, err)
	assert.NotContains(h, c.Message, "hunter2")
	return c
}

// probed is what is known after the next check, which is due.
func (h *gitHost) probed() service.GitConnection {
	h.Helper()
	h.exec("UPDATE git_checks SET checked_at = checked_at - interval '1 hour' WHERE repository = ''")
	require.NoError(h, h.fleet.checkGit(h.Context()))
	return h.shown(access.Everything())
}

func (h *gitHost) expect(c service.GitConnection, connected bool, reason string) {
	h.Helper()
	require.NotNil(h, c.Connected)
	assert.Equal(h, connected, *c.Connected)
	assert.Equal(h, reason, c.Reason, c.Message)
	assert.Equal(h, reason == "", c.Message == "")
	assert.WithinDuration(h, time.Now(), *c.CheckedAt, time.Minute)
}

// provider returns what an analysis uses.
func (h *gitHost) provider() provider.Provider {
	h.Helper()
	h.fleet.gitNotes = gitNotes{}
	p, err := engine.NewGitProvider(h.Context(), h.kube, h.atelier, "sartor", h.fleet.watchedGit(func() string { return gitCheckOf(h.atelier) }))
	require.NoError(h, err)
	return p
}

func (h *gitHost) newToken(value string) {
	h.Helper()
	secret := &corev1.Secret{}
	require.NoError(h, h.kube.Get(h.Context(), client.ObjectKey{Namespace: "sartor", Name: "git"}, secret))
	secret.Data["token"] = []byte(value)
	require.NoError(h, h.kube.Update(h.Context(), secret))
}

func TestCheckGit_GitHub(t *testing.T) {
	h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
	c := h.shown(access.Everything())
	assert.Nil(t, c.Connected, "nobody checked it yet")
	assert.Empty(t, c.Reason)
	assert.Nil(t, c.CheckedAt)

	h.expect(h.probed(), true, "")
	assert.Equal(t, []string{"GET /api/v3/rate_limit"}, h.asked, "GitHub doesn't count this one")
	require.NoError(t, h.fleet.checkGit(t.Context()))
	assert.Len(t, h.asked, 1, "it isn't due")

	const refused = `{"message": "Bad credentials ` + gitToken + `"}`
	h.answers["/rate_limit"] = answer{401, refused}
	h.expect(h.probed(), false, engine.ReasonTokenRefused)
	h.exec("UPDATE git_checks SET checked_at = now() - interval '2 minutes'")
	delete(h.answers, "/rate_limit")
	require.NoError(t, h.fleet.checkGit(t.Context()))
	h.expect(h.shown(access.Everything()), true, "")

	h.answers["/rate_limit"] = answer{403, `{"message": "Your address isn't allowed ` + gitToken + `"}`}
	c = h.probed()
	h.expect(c, false, engine.ReasonTokenNotAllowed)
	assert.Contains(t, c.Message, "Your address isn't allowed")
	h.answers["/rate_limit"] = answer{502, gitToken}
	h.expect(h.probed(), false, engine.ReasonUnreachable)
	h.answers["/rate_limit"] = answer{418, gitToken}
	h.expect(h.probed(), false, engine.ReasonConnectionFailed)

	// GitHub Enterprise Server without rate limits.
	h.answers["/rate_limit"] = answer{404, `{"message": "Rate limiting is not enabled."}`}
	h.expect(h.probed(), true, "")
	assert.Equal(t, "GET /api/v3/user", h.asked[len(h.asked)-1])
	h.answers["/user"] = answer{401, refused}
	h.expect(h.probed(), false, engine.ReasonTokenRefused)
}

func TestCheckGit_Expiry(t *testing.T) {
	h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
	in := func(d time.Duration) {
		h.header.Set("Github-Authentication-Token-Expiration", time.Now().Add(d).UTC().Format("2006-01-02 15:04:05 MST"))
	}
	in(30 * 24 * time.Hour)
	h.expect(h.probed(), true, "")
	in(5 * 24 * time.Hour)
	c := h.probed()
	h.expect(c, true, engine.ReasonTokenExpiresSoon)
	assert.Contains(t, c.Message, time.Now().Add(5*24*time.Hour).UTC().Format(time.DateOnly))

	// It expires right after a check, so the next one is due at once.
	h.exec("UPDATE git_checks SET checked_at = now() - interval '2 seconds', token_expires_at = now() - interval '1 second'")
	h.header = http.Header{}
	h.answers["/rate_limit"] = answer{401, `{}`}
	require.NoError(t, h.fleet.checkGit(t.Context()))
	c = h.shown(access.Everything())
	h.expect(c, false, engine.ReasonTokenExpired)
	assert.Contains(t, c.Message, "expired on "+time.Now().UTC().Format(time.DateOnly))
	h.expect(h.probed(), false, engine.ReasonTokenExpired)

	// The new one is wrong, which has nothing to do with the last one.
	h.newToken("another-hunter2")
	require.NoError(t, h.fleet.checkGit(t.Context()))
	h.expect(h.shown(access.Everything()), false, engine.ReasonTokenRefused)
	h.answers = map[string]answer{}
	h.newToken(gitToken)
	require.NoError(t, h.fleet.checkGit(t.Context()))
	h.expect(h.shown(access.Everything()), true, "")
}

func TestCheckGit_GitLab(t *testing.T) {
	h := newGitHost(t, autoscalingv1alpha1.GitProviderGitLab)
	const self = "/personal_access_tokens/self"
	h.answers[self] = answer{200, `{"active": true, "scopes": ["api"]}`}
	h.expect(h.probed(), true, "")
	h.answers[self] = answer{200, `{"active": false, "scopes": ["api"]}`}
	h.expect(h.probed(), false, engine.ReasonTokenRefused)
	h.answers[self] = answer{200, `{"active": true, "scopes": ["read_api"]}`}
	c := h.probed()
	h.expect(c, false, engine.ReasonTokenNotAllowed)
	assert.Contains(t, c.Message, "needs the scope api")

	// Such a token can read, and that isn't enough.
	h.answers["/merge_requests"] = answer{200, `[]`}
	_, err := h.provider().FindOpenPullRequest(t.Context(), "acme/apps", "a", "main")
	require.NoError(t, err)
	h.expect(h.shown(access.Everything()), false, engine.ReasonTokenNotAllowed)
}

// TestCheckGit_GitLabRepository has a project that GitLab hides.
func TestCheckGit_GitLabRepository(t *testing.T) {
	h := newGitHost(t, autoscalingv1alpha1.GitProviderGitLab)
	h.answers["/merge_requests/1"] = answer{404, `{"message": "404 Not found"}`}
	get := func() {
		_, err := h.provider().GetPullRequest(t.Context(), "acme/apps", 1)
		require.Error(t, err)
	}
	get()
	h.expect(h.shown(access.Everything()), true, "")
	h.answers["/projects/acme/apps"] = answer{404, `{"message": "404 Project Not Found"}`}
	get()
	h.expect(h.shown(access.Everything()), true, engine.ReasonRepositoryNotAllowed)
}

func TestCheckGit_NotSetUp(t *testing.T) {
	h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
	h.newToken("")
	h.expect(h.probed(), false, engine.ReasonConnectionFailed)
	h.atelier.Spec.GitProvider.SecretRef.Name = "none"
	require.NoError(t, h.kube.Update(t.Context(), h.atelier))
	assert.Nil(t, h.shown(access.Everything()).Connected, "the result was about another Secret")
	h.expect(h.probed(), false, engine.ReasonConnectionFailed)
	h.atelier.Spec.GitProvider.SecretRef.Namespace = "elsewhere"
	require.NoError(t, h.kube.Update(t.Context(), h.atelier))
	h.expect(h.probed(), false, engine.ReasonSecretNamespaceNotAllowed)
	h.Close()
	h.atelier.Spec.GitProvider.SecretRef = corev1.SecretReference{Name: "git"}
	require.NoError(t, h.kube.Update(t.Context(), h.atelier))
	h.newToken(gitToken)
	h.expect(h.probed(), false, engine.ReasonUnreachable)

	// One that opens no pull requests doesn't ask.
	h.fleet.WriteToGit = false
	c := h.probed()
	assert.Nil(t, c.Connected)
	assert.Equal(t, engine.ReasonWriteBackDisabled, c.Reason)
}

// TestCheckGit_RateLimit makes sure that a rate limit isn't taken for a broken connection.
func TestCheckGit_RateLimit(t *testing.T) {
	reset := time.Now().Add(20 * time.Minute)
	limited := func(h *gitHost) {
		h.header.Set("X-RateLimit-Limit", "5000")
		h.header.Set("X-RateLimit-Remaining", "0")
		h.header.Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
	}
	t.Run("before the first result", func(t *testing.T) {
		h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
		limited(h)
		h.answers["/rate_limit"] = answer{403, `{"message": "API rate limit exceeded"}`}
		c := h.probed()
		assert.Nil(t, c.Connected)
		assert.Equal(t, engine.ReasonRateLimited, c.Reason)
		h.probed()
		assert.Len(t, h.asked, 1, "it isn't asked while it wants no requests")
	})
	t.Run("none left", func(t *testing.T) {
		h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
		body, err := json.Marshal(map[string]any{"resources": map[string]any{"core": map[string]any{"limit": 5000, "remaining": 0, "reset": reset.Unix()}}})
		require.NoError(t, err)
		h.answers["/rate_limit"] = answer{200, string(body)}
		c := h.probed()
		h.expect(c, true, engine.ReasonRateLimited)
		assert.Contains(t, c.Message, reset.UTC().Format(time.RFC3339))
	})
	t.Run("a pull request ran into it", func(t *testing.T) {
		h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
		h.expect(h.probed(), true, "")
		limited(h)
		h.answers["/contents/a.yaml"] = answer{403, `{"message": "API rate limit exceeded"}`}
		_, err := h.provider().GetFileContent(t.Context(), "acme/apps", "a.yaml", "main")
		require.Error(t, err)
		h.expect(h.shown(access.Everything()), true, "")
	})
	t.Run("the credentials don't work either", func(t *testing.T) {
		h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
		h.answers["/rate_limit"] = answer{401, `{}`}
		h.probed()
		require.NoError(t, h.fleet.pauseOf(h.atelier).Pause(t.Context(), reset, errors.New("wait")))
		h.expect(h.shown(access.Everything()), false, engine.ReasonTokenRefused)
	})
}

// TestCheckGit_PullRequests learns from requests that analyses send.
func TestCheckGit_PullRequests(t *testing.T) {
	const repository, missing = "acme/apps", `{"message": "Not Found"}`
	read := func(ctx context.Context, p provider.Provider) error {
		_, err := p.GetFileContent(ctx, repository, "a.yaml", "main")
		return err
	}
	open := func(ctx context.Context, p provider.Provider) error {
		_, err := p.CreatePullRequest(ctx, provider.CreatePRRequest{Repository: repository, HeadBranch: "a", BaseBranch: "main"})
		return err
	}
	closing := func(ctx context.Context, p provider.Provider) error {
		_, err := p.ClosePullRequest(ctx, repository, 7, "too low")
		return err
	}
	const file, repo, pulls = "/contents/a.yaml", "/repos/acme/apps", "/repos/acme/apps/pulls"
	for name, tt := range map[string]struct {
		answers   map[string]answer
		do        func(context.Context, provider.Provider) error
		connected bool
		reason    string
		message   string
	}{
		"works":              {do: open, connected: true},
		"refused":            {map[string]answer{file: {401, gitToken}}, read, false, engine.ReasonTokenRefused, "Replace them"},
		"away":               {map[string]answer{file: {503, gitToken}}, read, false, engine.ReasonUnreachable, "reached"},
		"no such file":       {map[string]answer{file: {404, missing}}, read, true, "", ""},
		"no such repository": {map[string]answer{file: {404, missing}, repo: {404, missing}}, read, true, engine.ReasonRepositoryNotAllowed, "can't read acme/apps"},
		"may not read":       {map[string]answer{file: {403, gitToken}}, read, true, engine.ReasonRepositoryNotAllowed, "can't read acme/apps"},
		"may not write":      {map[string]answer{pulls: {403, gitToken}}, open, true, engine.ReasonRepositoryNotAllowed, "may not write to acme/apps"},
		"hides that":         {map[string]answer{pulls: {404, missing}}, open, true, engine.ReasonRepositoryNotAllowed, "may not write to acme/apps"},
		"may not close":      {map[string]answer{"/pulls/7": {403, gitToken}}, closing, true, engine.ReasonRepositoryNotAllowed, "may not write to acme/apps"},
		"another problem":    {map[string]answer{pulls: {422, `{"message": "no commits"}`}}, open, true, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
			h.answers = tt.answers
			_ = tt.do(t.Context(), h.provider())
			c := h.shown(access.Everything())
			h.expect(c, tt.connected, tt.reason)
			assert.Contains(t, c.Message, tt.message)
			if tt.reason == engine.ReasonRepositoryNotAllowed {
				some := h.shown(access.In(access.Place{Clusters: []string{"east"}}))
				h.expect(some, true, "")
			}

			// It works again, and the first request says so.
			h.answers = nil
			_ = tt.do(t.Context(), h.provider())
			h.expect(h.shown(access.Everything()), true, "")
		})
	}

	t.Run("reading doesn't allow writing", func(t *testing.T) {
		h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
		h.answers = map[string]answer{pulls: {403, `{}`}}
		require.Error(t, open(t.Context(), h.provider()))
		require.NoError(t, readBranch(t.Context(), h.provider(), repository))
		h.expect(h.shown(access.Everything()), true, engine.ReasonRepositoryNotAllowed)
		h.exec("UPDATE git_checks SET checked_at = now() - interval '8 days' WHERE repository <> ''")
		h.expect(h.shown(access.Everything()), true, "")
	})
	t.Run("a new token can have other rights", func(t *testing.T) {
		h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
		h.answers = map[string]answer{pulls: {403, `{}`}}
		require.Error(t, open(t.Context(), h.provider()))
		require.NoError(t, h.fleet.checkGit(t.Context()))
		h.expect(h.shown(access.Everything()), true, engine.ReasonRepositoryNotAllowed)
		h.newToken("another-hunter2")
		require.NoError(t, h.fleet.checkGit(t.Context()))
		h.expect(h.shown(access.Everything()), true, "")
	})
	t.Run("nothing is saved again and again", func(t *testing.T) {
		h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
		h.answers = map[string]answer{file: {404, missing}, repo: {404, missing}}
		p := h.provider()
		_ = read(t.Context(), p)
		h.exec("DELETE FROM git_checks")
		_ = read(t.Context(), p)
		assert.Nil(t, h.shown(access.Everything()).Connected)
		assert.Len(t, h.asked, 3, "whether the repository is there is asked once")
	})
	t.Run("stopped", func(t *testing.T) {
		h := newGitHost(t, autoscalingv1alpha1.GitProviderGitHub)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.Error(t, read(ctx, h.provider()))
		assert.Nil(t, h.shown(access.Everything()).Connected)
	})
}

func readBranch(ctx context.Context, p provider.Provider, repository string) error {
	_, err := p.GetBranchSHA(ctx, repository, "main")
	return err
}

func TestRepositoriesMessage(t *testing.T) {
	many := make([][2]string, 0, 8)
	for i := range 7 {
		many = append(many, [2]string{fmt.Sprint("r", i), repositoryNotWritable})
	}
	assert.Equal(t, "The credentials can't read a/b, or it doesn't exist. The credentials may not write to r0, r1, r2, r3, r4, 2 more",
		repositoriesMessage(append(many, [2]string{"a/b", repositoryNotReadable})))
}

// TestGit_TellsAboutTheConnection has a whole analysis that opens a pull request, without
// any check.
func TestGit_TellsAboutTheConnection(t *testing.T) {
	f := newFixture(t)
	f.git()
	east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
	server := f.server(f.db)
	f.syncAlways(server)
	f.analyze(server)
	f.waitForPR(east)
	c, err := server.GitConnection(t.Context(), f.atelier, access.Everything())
	require.NoError(t, err)
	assert.True(t, *c.Connected)
	assert.Empty(t, c.Reason)
}
