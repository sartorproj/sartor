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

// Package fake provides an in-memory Git provider for tests.
package fake

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sartorproj/sartor/internal/gitops/provider"
)

type pullRequest struct {
	provider.PullRequest
	head, base string
	comments   []string
}

// Provider is an in-memory provider.Provider that records every call.
type Provider struct {
	mu       sync.Mutex
	branches map[string]map[string][]byte
	heads    map[string]string
	// snapshots holds the files of every commit.
	snapshots map[string]map[string][]byte
	pushes    int
	prs       []*pullRequest
	commits   int

	// Calls lists every method invoked, in order.
	Calls []string
	// CreatePRErr, if set, is returned by CreatePullRequest after the PR is
	// stored, simulating a lost response or a concurrent creator.
	CreatePRErr error
	// LabelErr, if set, makes CreatePullRequest open the PR without labels
	// and report this error in its Warning.
	LabelErr error

	// ReportCreatedAt makes new pull requests say when they were opened.
	ReportCreatedAt bool

	// Connection and ConnectionErr are returned by CheckConnection.
	Connection    provider.Connection
	ConnectionErr error

	// BeforeCommit, if set, runs once before the next commit, for example to
	// push to the branch in between.
	BeforeCommit func()

	getPRErr error
}

var _ provider.Provider = (*Provider)(nil)

// New returns a provider whose base branch holds files.
func New(baseBranch string, files map[string]string) *Provider {
	p := &Provider{branches: map[string]map[string][]byte{baseBranch: {}}, heads: map[string]string{baseBranch: "base"}}
	for k, v := range files {
		p.branches[baseBranch][k] = []byte(v)
	}
	p.snapshots = map[string]map[string][]byte{"base": maps.Clone(p.branches[baseBranch])}
	return p
}

func (p *Provider) record(call string) {
	p.Calls = append(p.Calls, call)
}

// File returns a file's content on a branch.
func (p *Provider) File(branch, path string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.branches[branch][path]
	return string(c), ok
}

// SetFile writes a file directly to a branch.
func (p *Provider) SetFile(branch, path, content string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.branches[branch] == nil {
		p.branches[branch] = map[string][]byte{}
	}
	p.branches[branch][path] = []byte(content)
	p.pushes++
	p.setHead(branch, fmt.Sprintf("push-%d", p.pushes))
}

func (p *Provider) setHead(branch, sha string) {
	p.heads[branch], p.snapshots[sha] = sha, maps.Clone(p.branches[branch])
}

// PullRequests returns all pull requests ever created.
func (p *Provider) PullRequests() []provider.PullRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]provider.PullRequest, 0, len(p.prs))
	for _, pr := range p.prs {
		out = append(out, pr.PullRequest)
	}
	return out
}

// Body returns the description of PR number, or "" if there is none.
func (p *Provider) Body(number int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pr := range p.prs {
		if pr.Number == number {
			return pr.Body
		}
	}
	return ""
}

// SetPRState changes a PR's state ("open", "closed") and merged flag, and adds
// labels. A merged PR is reported as merged now; use MergePR for a fixed time.
func (p *Provider) SetPRState(number int, state string, merged bool, labels ...string) {
	p.edit(number, func(pr *pullRequest) {
		pr.Labels = append(pr.Labels, labels...)
		if merged {
			pr.merge(time.Now(), fmt.Sprintf("merge-%d", number))
			return
		}
		pr.State, pr.IsMerged, pr.MergedAt, pr.MergeCommitSHA = state, false, nil, ""
	})
}

// MergePR merges a PR at the given time with the given merge commit.
func (p *Provider) MergePR(number int, at time.Time, sha string) {
	p.edit(number, func(pr *pullRequest) { pr.merge(at, sha) })
}

// SetLabels replaces a PR's labels.
func (p *Provider) SetLabels(number int, labels ...string) {
	p.edit(number, func(pr *pullRequest) { pr.Labels = append([]string(nil), labels...) })
}

func (pr *pullRequest) merge(at time.Time, sha string) {
	pr.State, pr.IsMerged, pr.MergedAt, pr.MergeCommitSHA = provider.StateMerged, true, &at, sha
}

func (p *Provider) edit(number int, f func(*pullRequest)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pr := range p.prs {
		if pr.Number == number {
			f(pr)
		}
	}
}

// FailGetPullRequest makes GetPullRequest return err; nil restores it.
func (p *Provider) FailGetPullRequest(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.getPRErr = err
}

// CallCount returns how many recorded calls start with prefix. Unlike Calls,
// it is safe while other goroutines use the provider.
func (p *Provider) CallCount(prefix string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, c := range p.Calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// Commits returns the number of commits created.
func (p *Provider) Commits() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.commits
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return "fake" }

// CheckConnection implements provider.Provider.
func (p *Provider) CheckConnection(context.Context) (provider.Connection, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record("CheckConnection")
	return p.Connection, p.ConnectionErr
}

// GetFileContent implements provider.Provider.
func (p *Provider) GetFileContent(_ context.Context, _, path, ref string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record("GetFileContent " + ref + ":" + path)
	files, ok := p.branches[ref]
	if !ok {
		files, ok = p.snapshots[ref]
	}
	if !ok {
		return nil, fmt.Errorf("branch %s: %w", ref, provider.ErrNotFound)
	}
	c, ok := files[path]
	if !ok {
		return nil, fmt.Errorf("%s: %w", path, provider.ErrNotFound)
	}
	return append([]byte(nil), c...), nil
}

// CreateBranch implements provider.Provider.
func (p *Provider) CreateBranch(_ context.Context, _, branch, base string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record("CreateBranch " + branch)
	if _, ok := p.branches[branch]; ok {
		return fmt.Errorf("branch %s already exists", branch)
	}
	return p.copyBranch(branch, base)
}

// GetBranchSHA implements provider.Provider.
func (p *Provider) GetBranchSHA(_ context.Context, _, branch string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record("GetBranchSHA " + branch)
	head, ok := p.heads[branch]
	if !ok {
		return "", fmt.Errorf("branch %s: %w", branch, provider.ErrNotFound)
	}
	return head, nil
}

func (p *Provider) copyBranch(branch, base string) error {
	src, ok := p.branches[base]
	if !ok {
		return fmt.Errorf("branch %s: %w", base, provider.ErrNotFound)
	}
	p.branches[branch], p.heads[branch] = maps.Clone(src), p.heads[base]
	return nil
}

// BranchExists implements provider.Provider.
func (p *Provider) BranchExists(_ context.Context, _, branch string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record("BranchExists " + branch)
	_, ok := p.branches[branch]
	return ok, nil
}

// Commit implements provider.Provider.
func (p *Provider) Commit(_ context.Context, req provider.CommitRequest) (string, error) {
	if hook := p.BeforeCommit; hook != nil {
		p.BeforeCommit = nil
		hook()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record("Commit " + req.Branch)
	if req.StartSHA != "" {
		start, ok := p.snapshots[req.StartSHA]
		if !ok {
			return "", fmt.Errorf("commit %s: %w", req.StartSHA, provider.ErrNotFound)
		}
		p.branches[req.Branch], p.heads[req.Branch] = maps.Clone(start), req.StartSHA
	}
	files, ok := p.branches[req.Branch]
	if !ok {
		return "", fmt.Errorf("branch %s: %w", req.Branch, provider.ErrNotFound)
	}
	if req.ParentSHA != "" && req.ParentSHA != p.heads[req.Branch] {
		return "", fmt.Errorf("branch %s: %w", req.Branch, provider.ErrBranchMoved)
	}
	for _, c := range req.Changes {
		files[c.Path] = append([]byte(nil), c.Content...)
	}
	p.commits++
	p.setHead(req.Branch, fmt.Sprintf("sha-%d", p.commits))
	return p.heads[req.Branch], nil
}

// CreatePullRequest implements provider.Provider. Like GitHub, it refuses a
// second open PR for the same head and base.
func (p *Provider) CreatePullRequest(_ context.Context, req provider.CreatePRRequest) (*provider.PullRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record("CreatePullRequest " + req.HeadBranch)
	for _, pr := range p.prs {
		if pr.State == provider.StateOpen && pr.head == req.HeadBranch && pr.base == req.BaseBranch {
			return nil, fmt.Errorf("pull request for %s: %w", req.HeadBranch, provider.ErrAlreadyExists)
		}
	}
	pr := &pullRequest{
		PullRequest: provider.PullRequest{
			Number: len(p.prs) + 1,
			URL:    fmt.Sprintf("https://github.example/%s/pull/%d", req.Repository, len(p.prs)+1),
			State:  provider.StateOpen,
			Title:  req.Title,
			Body:   req.Body,
			Labels: append([]string(nil), req.Labels...),
		},
		head: req.HeadBranch,
		base: req.BaseBranch,
	}
	if p.ReportCreatedAt {
		pr.CreatedAt = new(time.Now())
	}
	p.prs = append(p.prs, pr)
	if p.CreatePRErr != nil {
		return nil, p.CreatePRErr
	}
	c := p.view(pr)
	if p.LabelErr != nil && len(req.Labels) > 0 {
		pr.Labels, c.Labels = nil, nil
		c.Warning = p.LabelErr.Error()
	}
	return &c, nil
}

func (p *Provider) view(pr *pullRequest) provider.PullRequest {
	c := pr.PullRequest
	c.HeadSHA = p.heads[pr.head]
	return c
}

// UpdatePullRequest implements provider.Provider.
func (p *Provider) UpdatePullRequest(_ context.Context, _ string, number int, title, body string) (*provider.PullRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record(fmt.Sprintf("UpdatePullRequest %d", number))
	for _, pr := range p.prs {
		if pr.Number == number {
			pr.Title, pr.Body = title, body
			c := p.view(pr)
			return &c, nil
		}
	}
	return nil, fmt.Errorf("pull request %d: %w", number, provider.ErrNotFound)
}

// ClosePullRequest implements provider.Provider.
func (p *Provider) ClosePullRequest(_ context.Context, _ string, number int, comment string) (*provider.PullRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record(fmt.Sprintf("ClosePullRequest %d", number))
	for _, pr := range p.prs {
		if pr.Number == number && pr.State == provider.StateOpen {
			pr.State = provider.StateClosed
			pr.comments = append(pr.comments, comment)
			c := p.view(pr)
			return &c, nil
		}
	}
	return nil, fmt.Errorf("open pull request %d: %w", number, provider.ErrNotFound)
}

// Comments returns the comments on a pull request.
func (p *Provider) Comments(number int) (comments []string) {
	p.edit(number, func(pr *pullRequest) { comments = slices.Clone(pr.comments) })
	return comments
}

// FindOpenPullRequest implements provider.Provider.
func (p *Provider) FindOpenPullRequest(_ context.Context, _, head, base string) (*provider.PullRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record("FindOpenPullRequest " + head)
	for _, pr := range p.prs {
		if pr.State == provider.StateOpen && pr.head == head && pr.base == base {
			c := p.view(pr)
			return &c, nil
		}
	}
	return nil, nil
}

// GetPullRequest implements provider.Provider.
func (p *Provider) GetPullRequest(_ context.Context, _ string, number int) (*provider.PullRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record(fmt.Sprintf("GetPullRequest %d", number))
	if p.getPRErr != nil {
		return nil, p.getPRErr
	}
	for _, pr := range p.prs {
		if pr.Number == number {
			c := pr.PullRequest
			return &c, nil
		}
	}
	return nil, fmt.Errorf("pull request %d: %w", number, provider.ErrNotFound)
}

// GetPullRequestByBranch implements provider.Provider.
func (p *Provider) GetPullRequestByBranch(_ context.Context, _, head string) (*provider.PullRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.record("GetPullRequestByBranch " + head)
	for i := len(p.prs) - 1; i >= 0; i-- {
		if p.prs[i].head == head {
			c := p.prs[i].PullRequest
			return &c, nil
		}
	}
	return nil, nil
}

// HasLabel implements provider.Provider.
func (p *Provider) HasLabel(ctx context.Context, repo string, number int, label string) (bool, error) {
	pr, err := p.GetPullRequest(ctx, repo, number)
	if err != nil {
		return false, err
	}
	for _, l := range pr.Labels {
		if l == label {
			return true, nil
		}
	}
	return false, nil
}

// DeleteBranch deletes a branch.
func (p *Provider) DeleteBranch(branch string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.branches, branch)
	delete(p.heads, branch)
}
