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

package provider

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrNotFound is returned (wrapped) when a file, branch or pull request does not exist.
	ErrNotFound = errors.New("not found")
	// ErrAlreadyExists is returned (wrapped) when an open pull request already exists for a branch.
	ErrAlreadyExists = errors.New("already exists")
	// ErrBranchMoved is returned (wrapped) when a commit was not added because
	// the branch is no longer at CommitRequest.ParentSHA.
	ErrBranchMoved = errors.New("the branch has new commits")
	// ErrTokenRefused is wrapped when the provider says that the credentials don't work
	// anymore without answering with the status 401.
	ErrTokenRefused = errors.New("the credentials are refused")
	// ErrTokenNotAllowed is wrapped when the credentials work, but can't open pull requests.
	ErrTokenNotAllowed = errors.New("the credentials lack a right")
)

// Pull request states. Providers map their own values to exactly these.
const (
	// StateOpen is a pull request that can still be merged.
	StateOpen = "open"
	// StateMerged is a merged pull request.
	StateMerged = "merged"
	// StateClosed is a pull request closed without being merged.
	StateClosed = "closed"
)

// PullRequest represents a Pull Request/Merge Request.
type PullRequest struct {
	// Number is the PR number.
	Number int
	// URL is the web URL of the PR.
	URL string
	// State is StateOpen, StateMerged or StateClosed.
	State string
	// Title is the PR title.
	Title string
	// Body is the PR description.
	Body string
	// Labels are the labels on the PR.
	Labels []string
	// IsMerged indicates if the PR has been merged; true exactly when State is StateMerged.
	IsMerged bool
	// HeadSHA is the last commit of the head branch; empty when the provider
	// does not report it.
	HeadSHA string
	// Warning describes a problem that did not stop the pull request from
	// being opened, such as labels that could not be added. It continues a
	// sentence that starts with "Sartor".
	Warning string
	// CreatedAt is when the PR was opened; nil when the provider does not report it.
	CreatedAt *time.Time `json:",omitzero"`
	// MergedAt is when the PR was merged; nil unless it is merged.
	MergedAt *time.Time
	// MergeCommitSHA is the commit the merge left on the base branch; empty unless the PR is merged.
	MergeCommitSHA string
}

// CreatePRRequest contains the parameters for creating a PR.
type CreatePRRequest struct {
	// Repository is the repository path (e.g., "owner/repo").
	Repository string
	// Title is the PR title.
	Title string
	// Body is the PR description.
	Body string
	// HeadBranch is the source branch.
	HeadBranch string
	// BaseBranch is the target branch.
	BaseBranch string
	// Labels are labels to add to the PR. Failing to add them is reported in
	// PullRequest.Warning, not as an error.
	Labels []string
}

// Connection is what a provider reports about working credentials.
type Connection struct {
	// TokenExpiresAt is when the token stops working; nil when the provider
	// does not say or the token does not expire.
	TokenExpiresAt *time.Time
	// RateLimitedUntil is when the next request can be sent if none is left, or nil.
	RateLimitedUntil *time.Time
}

// Prober is a provider that can check its credentials without using up its rate limit.
type Prober interface {
	Probe(ctx context.Context) (Connection, error)
}

// Probe checks the credentials of p with as little as p can.
func Probe(ctx context.Context, p Provider) (Connection, error) {
	if prober, ok := p.(Prober); ok {
		return prober.Probe(ctx)
	}
	return p.CheckConnection(ctx)
}

// RepositoryReader is a provider that can tell whether the credentials can read a
// repository at all. Otherwise the error wraps ErrNotFound.
type RepositoryReader interface {
	ReadRepository(ctx context.Context, repository string) error
}

// FileChange represents a change to an existing file to commit.
type FileChange struct {
	// Path is the file path within the repository.
	Path string
	// Content is the new file content.
	Content []byte
}

// CommitRequest contains the parameters for creating a commit.
type CommitRequest struct {
	// Repository is the repository path (e.g., "owner/repo").
	Repository string
	// Branch is the branch to commit to.
	Branch string
	// Message is the commit message.
	Message string
	// Changes are the file changes to commit.
	Changes []FileChange
	// ParentSHA, when set, is the commit the changes were made from. The
	// commit fails with ErrBranchMoved when the branch is not at it anymore,
	// so that it never undoes what somebody else pushed.
	ParentSHA string
	// StartSHA, when set, creates Branch or replaces it, so that it holds the
	// changes on top of this commit and nothing else. It excludes ParentSHA.
	StartSHA string
}

// Provider defines the interface for Git providers (GitHub, GitLab, etc.).
type Provider interface {
	// Name returns the provider name.
	Name() string

	// CheckConnection verifies the connection to the Git provider.
	CheckConnection(ctx context.Context) (Connection, error)

	// GetFileContent retrieves the content of a file from a repository.
	// Missing files return an error wrapping ErrNotFound.
	GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error)

	// CreateBranch creates a new branch from the given base.
	CreateBranch(ctx context.Context, repository, branchName, baseBranch string) error

	// GetBranchSHA returns the last commit of a branch. A missing branch
	// returns an error wrapping ErrNotFound.
	GetBranchSHA(ctx context.Context, repository, branchName string) (string, error)

	// BranchExists checks if a branch exists.
	BranchExists(ctx context.Context, repository, branchName string) (bool, error)

	// Commit creates a commit with the given changes.
	Commit(ctx context.Context, req CommitRequest) (sha string, err error)

	// CreatePullRequest creates a new pull request.
	// If one is already open for the head branch, the error wraps ErrAlreadyExists.
	CreatePullRequest(ctx context.Context, req CreatePRRequest) (*PullRequest, error)

	// UpdatePullRequest updates the title and body of an existing pull request.
	UpdatePullRequest(ctx context.Context, repository string, number int, title, body string) (*PullRequest, error)

	// ClosePullRequest closes an open pull request without merging it, and then says why in a
	// comment. PullRequest.Warning says so when only the comment failed.
	ClosePullRequest(ctx context.Context, repository string, number int, comment string) (*PullRequest, error)

	// FindOpenPullRequest returns the open pull request from headBranch into baseBranch, or nil.
	FindOpenPullRequest(ctx context.Context, repository, headBranch, baseBranch string) (*PullRequest, error)

	// GetPullRequest retrieves a pull request by number. Its State is
	// authoritative. A missing pull request returns an error wrapping
	// ErrNotFound, an exhausted rate limit one wrapping a *RateLimitError.
	GetPullRequest(ctx context.Context, repository string, number int) (*PullRequest, error)

	// GetPullRequestByBranch retrieves a pull request by head branch.
	GetPullRequestByBranch(ctx context.Context, repository, headBranch string) (*PullRequest, error)

	// HasLabel checks if a PR has a specific label.
	HasLabel(ctx context.Context, repository string, number int, label string) (bool, error)
}
