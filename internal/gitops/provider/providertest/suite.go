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

package providertest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

const (
	// Values is the file in which the suite changes values.
	Values = "apps/api v1.0/größe+values.prod.yaml"
	// Other is a file the suite never writes to through the provider.
	Other = "apps/other.yaml"

	container = "api"
)

// Files returns the files a repository needs for the suite.
func Files() map[string]string {
	return map[string]string{
		Values: "# kept\napi:\n  resources:\n    requests:\n      cpu: 100m # keep me\n      memory: 128Mi\nreplicas: 1\n",
		Other:  "other: 1\n",
	}
}

// Env is one repository, and what people do in it.
type Env struct {
	Provider   provider.Provider
	Repository string
	// Base is a branch that holds Files.
	Base string
	// Branch returns the name of a branch the test may create.
	Branch func(name string) string
	// Label is the label the suite closes a pull request with.
	Label string
	// Push commits files to a branch, which it creates from Base if needed.
	Push func(t *testing.T, branch string, files map[string]string)
	// Close closes a pull request and adds labels to it.
	Close func(t *testing.T, number int, labels ...string)
	// Merge merges a pull request and returns the commit it left on its base
	// branch.
	Merge func(t *testing.T, number int) string
	// Comments returns the comments on a pull request.
	Comments func(t *testing.T, number int) []string
	// DeleteBranch deletes a branch.
	DeleteBranch func(t *testing.T, branch string)
}

// File returns the content of a file on a branch.
func (e *Env) File(t *testing.T, branch, path string) string {
	t.Helper()
	content, err := e.Provider.GetFileContent(t.Context(), e.Repository, path, branch)
	require.NoError(t, err)
	return string(content)
}

// Request asks for a cpu request in Values, from a branch into base.
func (e *Env) Request(branch, base, cpu string) writeback.Request {
	return writeback.Request{
		Provider: e.Provider.Name(), Repository: e.Repository, BaseBranch: base, Branch: branch,
		Path: Values, Type: autoscalingv1alpha1.WriteBackTypeHelm, HelmValuePath: "api.resources",
		Target:     writeback.Target{Kind: "Deployment", Name: container, Namespace: "apps"},
		Containers: []string{container},
		Updates:    []writer.ResourceUpdate{{ContainerName: container, Requests: &writer.ResourceValues{CPU: new(resource.MustParse(cpu))}}},
		Title:      "right-size api", Body: "cpu " + cpu + "\n", CommitMessage: "right-size api to " + cpu,
	}
}

// Apply writes req and fails the test on an error.
func Apply(t *testing.T, p provider.Provider, req writeback.Request) *writeback.Result {
	t.Helper()
	result, err := writeback.Apply(t.Context(), p, req)
	require.NoError(t, err)
	require.NotNil(t, result.PR)
	return result
}

// Before runs something once, right before the provider commits.
type Before struct {
	provider.Provider
	Hook func()
}

// Commit implements provider.Provider.
func (b *Before) Commit(ctx context.Context, req provider.CommitRequest) (string, error) {
	if run := b.Hook; run != nil {
		b.Hook = nil
		run()
	}
	return b.Provider.Commit(ctx, req)
}

// Run tests that a provider behaves as the write-back and the tracking expect.
func Run(t *testing.T, env *Env) {
	t.Run("one pull request follows the values", env.follows)
	t.Run("commits of others stay", env.commitsOfOthersStay)
	t.Run("a value that is too low is raised", env.raises)
	t.Run("the base branch moves before the first commit", env.baseMoves)
	t.Run("a branch left over is replaced", env.replaces)
	t.Run("closed", env.closed)
	t.Run("closed by Sartor", env.closedBySartor)
	t.Run("merged", env.merged)
	t.Run("a second pull request is refused", env.duplicate)
	t.Run("missing", env.missing)
}

func (e *Env) raises(t *testing.T) {
	const others = "other: raised\n"
	branch := e.Branch("raises")
	first := Apply(t, e.Provider, e.Request(branch, e.Base, "50m"))
	e.Push(t, branch, map[string]string{Other: others})
	record := func(cpu string) []autoscalingv1alpha1.ContainerResourcesRecord {
		return []autoscalingv1alpha1.ContainerResourcesRecord{{Name: container, ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{
			Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse(cpu))},
		}}}
	}
	req := e.Request(branch, e.Base, "50m")
	req.Change = &autoscalingv1alpha1.ChangeRecord{PRNumber: first.PR.Number, PRUrl: first.PR.URL, Before: record("100m"), Written: record("50m")}
	req.Needed = map[string]writer.ResourceUpdate{container: {ContainerName: container, Requests: &writer.ResourceValues{CPU: new(resource.MustParse("90m"))}}}
	req.CommitMessage, req.MinChangePercent = "raise api", 20
	correct := func() *writeback.Result {
		result, err := writeback.CorrectOpen(t.Context(), e.Provider, req, func(writeback.Plan) string { return "cpu 90m\n" })
		require.NoError(t, err)
		return result
	}
	raised := correct()
	assert.Equal(t, writeback.OutcomeUpdated, raised.Outcome)
	assert.Equal(t, first.PR.Number, raised.PR.Number)
	assert.Equal(t, strings.Replace(Files()[Values], "100m", "90m", 1), e.File(t, branch, Values))
	assert.Equal(t, others, e.File(t, branch, Other))
	pr, err := e.Provider.GetPullRequest(t.Context(), e.Repository, first.PR.Number)
	require.NoError(t, err)
	assert.Equal(t, provider.StateOpen, pr.State)
	assert.Contains(t, pr.Body, "the cpu request of container api from 50m to 90m")
	assert.Contains(t, pr.Body, "so it can be closed")

	again := correct()
	assert.Empty(t, again.CommitSHA, "the status wasn't saved")
	assert.Len(t, again.Shortfall.Found, 1)
	req.Change.Written = record("90m")
	assert.Equal(t, writeback.OutcomeUnchanged, correct().Outcome)
}

func (e *Env) follows(t *testing.T) {
	branch := e.Branch("follows")
	first := Apply(t, e.Provider, e.Request(branch, e.Base, "150m"))
	assert.Equal(t, writeback.OutcomeCreated, first.Outcome)
	assert.Equal(t, provider.StateOpen, first.PR.State)
	assert.Contains(t, first.PR.URL, "://")
	assert.Equal(t, strings.Replace(Files()[Values], "100m", "150m", 1), e.File(t, branch, Values))
	assert.Equal(t, Files()[Other], e.File(t, branch, Other))
	assert.Equal(t, Files()[Values], e.File(t, e.Base, Values), "the base branch is never written")

	again := Apply(t, e.Provider, e.Request(branch, e.Base, "150m"))
	assert.Equal(t, writeback.OutcomeUnchanged, again.Outcome)
	assert.Equal(t, first.PR.Number, again.PR.Number)
	assert.Equal(t, first.CommitSHA, again.PR.HeadSHA, "nothing is committed twice")

	updated := Apply(t, e.Provider, e.Request(branch, e.Base, "180m"))
	assert.Equal(t, writeback.OutcomeUpdated, updated.Outcome)
	assert.Equal(t, first.PR.URL, updated.PR.URL)
	assert.Contains(t, e.File(t, branch, Values), "cpu: 180m # keep me")

	pr, err := e.Provider.GetPullRequest(t.Context(), e.Repository, first.PR.Number)
	require.NoError(t, err)
	assert.Equal(t, first.PR.URL, pr.URL)
	assert.Equal(t, provider.StateOpen, pr.State)
	assert.False(t, pr.IsMerged)
	assert.Nil(t, pr.MergedAt)
	require.NotNil(t, pr.CreatedAt)
	assert.WithinDuration(t, time.Now(), *pr.CreatedAt, 10*time.Minute)
	assert.Empty(t, pr.MergeCommitSHA)
	assert.Equal(t, "right-size api", pr.Title)
	assert.Equal(t, "cpu 180m", strings.TrimSpace(pr.Body))

	byBranch, err := e.Provider.GetPullRequestByBranch(t.Context(), e.Repository, branch)
	require.NoError(t, err)
	require.NotNil(t, byBranch)
	assert.Equal(t, first.PR.Number, byBranch.Number)
}

func (e *Env) commitsOfOthersStay(t *testing.T) {
	branch := e.Branch("others")
	Apply(t, e.Provider, e.Request(branch, e.Base, "150m"))

	p := &Before{Provider: e.Provider, Hook: func() {
		e.Push(t, branch, map[string]string{Values: strings.Replace(e.File(t, branch, Values), "replicas: 1", "replicas: 3", 1)})
	}}
	Apply(t, p, e.Request(branch, e.Base, "180m"))
	got := e.File(t, branch, Values)
	assert.Contains(t, got, "replicas: 3", "their change to the same file stays")
	assert.Contains(t, got, "cpu: 180m")

	p.Hook = func() { e.Push(t, branch, map[string]string{Other: "other: 2\n"}) }
	Apply(t, p, e.Request(branch, e.Base, "190m"))
	assert.Equal(t, "other: 2\n", e.File(t, branch, Other), "their change to another file stays")
	assert.Contains(t, e.File(t, branch, Values), "cpu: 190m")

	_, err := e.Provider.Commit(t.Context(), provider.CommitRequest{
		Repository: e.Repository, Branch: branch, Message: "late", ParentSHA: e.head(t, e.Base),
		Changes: []provider.FileChange{{Path: Values, Content: []byte("late: true\n")}},
	})
	require.ErrorIs(t, err, provider.ErrBranchMoved)
	assert.Contains(t, e.File(t, branch, Values), "cpu: 190m")
}

func (e *Env) head(t *testing.T, branch string) string {
	t.Helper()
	sha, err := e.Provider.GetBranchSHA(t.Context(), e.Repository, branch)
	require.NoError(t, err)
	return sha
}

// baseMoves: the commit must be on top of the version that was read, or it
// would undo what was pushed to the same file since.
func (e *Env) baseMoves(t *testing.T) {
	branch, base := e.Branch("base-moves"), e.Branch("base-moves-into")
	e.Push(t, base, map[string]string{Other: "other: 5\n"})
	p := &Before{Provider: e.Provider, Hook: func() {
		e.Push(t, base, map[string]string{Other: "other: 6\n", Values: strings.Replace(Files()[Values], "128Mi", "256Mi", 1)})
	}}
	result := Apply(t, p, e.Request(branch, base, "150m"))
	assert.Equal(t, writeback.OutcomeCreated, result.Outcome)
	assert.Equal(t, "other: 5\n", e.File(t, branch, Other), "the branch starts at the commit that was read")
	assert.Contains(t, e.File(t, branch, Values), "memory: 128Mi")
	assert.Contains(t, e.File(t, base, Values), "memory: 256Mi")
}

func (e *Env) replaces(t *testing.T) {
	branch := e.Branch("replaced")
	e.Push(t, branch, map[string]string{Values: "old: true\n", Other: "old: true\n"})
	result := Apply(t, e.Provider, e.Request(branch, e.Base, "150m"))
	assert.Equal(t, writeback.OutcomeCreated, result.Outcome)
	assert.Equal(t, Files()[Other], e.File(t, branch, Other))
	assert.Equal(t, strings.Replace(Files()[Values], "100m", "150m", 1), e.File(t, branch, Values))
}

func (e *Env) closed(t *testing.T) {
	branch := e.Branch("closed")
	first := Apply(t, e.Provider, e.Request(branch, e.Base, "150m"))
	e.Close(t, first.PR.Number)
	pr, err := e.Provider.GetPullRequest(t.Context(), e.Repository, first.PR.Number)
	require.NoError(t, err)
	assert.Equal(t, provider.StateClosed, pr.State)
	assert.False(t, pr.IsMerged)
	assert.Empty(t, pr.MergeCommitSHA)
	open, err := e.Provider.FindOpenPullRequest(t.Context(), e.Repository, branch, e.Base)
	require.NoError(t, err)
	assert.Nil(t, open)

	second := Apply(t, e.Provider, e.Request(branch, e.Base, "180m"))
	assert.Equal(t, writeback.OutcomeCreated, second.Outcome)
	assert.NotEqual(t, first.PR.Number, second.PR.Number)
	e.Close(t, second.PR.Number, e.Label)
	ignored, err := e.Provider.HasLabel(t.Context(), e.Repository, second.PR.Number, e.Label)
	require.NoError(t, err)
	assert.True(t, ignored)
	pr, err = e.Provider.GetPullRequest(t.Context(), e.Repository, second.PR.Number)
	require.NoError(t, err)
	assert.Equal(t, provider.StateClosed, pr.State)
	assert.Contains(t, pr.Labels, e.Label)
}

func (e *Env) closedBySartor(t *testing.T) {
	branch := e.Branch("too-low")
	first := Apply(t, e.Provider, e.Request(branch, e.Base, "150m"))
	req := e.Request(branch, e.Base, "300m")
	req.Change = &autoscalingv1alpha1.ChangeRecord{
		PRNumber: first.PR.Number, PRUrl: first.PR.URL, State: provider.StateOpen,
		Written: []autoscalingv1alpha1.ContainerResourcesRecord{{Name: container, ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{
			Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse("150m"))},
		}}},
	}
	closed, err := writeback.CloseLow(t.Context(), e.Provider, req, 10)
	require.NoError(t, err)
	require.NotNil(t, closed)
	assert.Equal(t, provider.StateClosed, closed.State)
	assert.Empty(t, closed.Warning)
	pr, err := e.Provider.GetPullRequest(t.Context(), e.Repository, first.PR.Number)
	require.NoError(t, err)
	assert.Equal(t, provider.StateClosed, pr.State)
	comments := e.Comments(t, first.PR.Number)
	require.Len(t, comments, 1)
	assert.Contains(t, comments[0], "the cpu request of container api is 150m and should be 300m")
	assert.Contains(t, e.File(t, branch, Values), "cpu: 150m", "closing writes no values")

	second := Apply(t, e.Provider, e.Request(branch, e.Base, "300m"))
	assert.Equal(t, writeback.OutcomeCreated, second.Outcome)
}

func (e *Env) merged(t *testing.T) {
	branch, base := e.Branch("merged"), e.Branch("merged-into")
	e.Push(t, base, map[string]string{Other: "other: 2\n"})
	first := Apply(t, e.Provider, e.Request(branch, base, "150m"))
	sha := e.Merge(t, first.PR.Number)
	require.NotEmpty(t, sha)
	e.DeleteBranch(t, branch)

	pr, err := e.Provider.GetPullRequest(t.Context(), e.Repository, first.PR.Number)
	require.NoError(t, err)
	assert.Equal(t, provider.StateMerged, pr.State)
	assert.True(t, pr.IsMerged)
	assert.Equal(t, sha, pr.MergeCommitSHA)
	require.NotNil(t, pr.MergedAt)
	assert.WithinDuration(t, time.Now(), *pr.MergedAt, 10*time.Minute)

	exists, err := e.Provider.BranchExists(t.Context(), e.Repository, branch)
	require.NoError(t, err)
	assert.False(t, exists)
	second := Apply(t, e.Provider, e.Request(branch, base, "180m"))
	assert.Equal(t, writeback.OutcomeCreated, second.Outcome)
	assert.NotEqual(t, first.PR.Number, second.PR.Number)
	assert.Contains(t, e.File(t, branch, Values), "cpu: 180m")
}

func (e *Env) duplicate(t *testing.T) {
	branch := e.Branch("duplicate")
	first := Apply(t, e.Provider, e.Request(branch, e.Base, "150m"))
	_, err := e.Provider.CreatePullRequest(t.Context(), provider.CreatePRRequest{
		Repository: e.Repository, Title: "second", HeadBranch: branch, BaseBranch: e.Base,
	})
	require.ErrorIs(t, err, provider.ErrAlreadyExists)

	// Somebody else opens one at the same time.
	p := &hidden{Provider: e.Provider}
	result := Apply(t, p, e.Request(branch, e.Base, "180m"))
	assert.Equal(t, first.PR.Number, result.PR.Number, "the one that is open is used")
	assert.Contains(t, e.File(t, branch, Values), "cpu: 180m")
}

// hidden does not find an open pull request the first time.
type hidden struct {
	provider.Provider
	asked bool
}

func (h *hidden) FindOpenPullRequest(ctx context.Context, repository, head, base string) (*provider.PullRequest, error) {
	if !h.asked {
		h.asked = true
		return nil, nil
	}
	return h.Provider.FindOpenPullRequest(ctx, repository, head, base)
}

func (e *Env) missing(t *testing.T) {
	ctx, branch := t.Context(), e.Branch("missing")
	_, err := e.Provider.GetFileContent(ctx, e.Repository, "no/such file.yaml", e.Base)
	assert.ErrorIs(t, err, provider.ErrNotFound)
	_, err = e.Provider.GetFileContent(ctx, e.Repository, Values, branch)
	assert.ErrorIs(t, err, provider.ErrNotFound)
	_, err = e.Provider.GetBranchSHA(ctx, e.Repository, branch)
	assert.ErrorIs(t, err, provider.ErrNotFound)
	_, err = e.Provider.GetPullRequest(ctx, e.Repository, 999999)
	assert.ErrorIs(t, err, provider.ErrNotFound)
	open, err := e.Provider.FindOpenPullRequest(ctx, e.Repository, branch, e.Base)
	require.NoError(t, err)
	assert.Nil(t, open)
	last, err := e.Provider.GetPullRequestByBranch(ctx, e.Repository, branch)
	require.NoError(t, err)
	assert.Nil(t, last)
	exists, err := e.Provider.BranchExists(ctx, e.Repository, branch)
	require.NoError(t, err)
	assert.False(t, exists)

	req := e.Request(branch, e.Base, "150m")
	req.Path = "no/such.yaml"
	_, err = writeback.Apply(ctx, e.Provider, req)
	require.ErrorIs(t, err, provider.ErrNotFound)
	assert.ErrorContains(t, err, "no/such.yaml@"+e.Base)
	noBase := e.Branch("missing-base")
	req = e.Request(branch, noBase, "150m")
	_, err = writeback.Apply(ctx, e.Provider, req)
	require.Error(t, err)
	assert.True(t, errors.Is(err, provider.ErrNotFound) && strings.Contains(err.Error(), noBase), err)
	exists, err = e.Provider.BranchExists(ctx, e.Repository, branch)
	require.NoError(t, err)
	assert.False(t, exists, "nothing is created for a write-back that fails")
}
