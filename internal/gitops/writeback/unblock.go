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

package writeback

import (
	"context"
	"errors"
	"fmt"

	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// UnblockRequest is a change of what keeps pods on their node.
type UnblockRequest struct {
	// Provider, Repository, BaseBranch, Branch and Path are where it goes. Branch is only for this change.
	Provider, Repository, BaseBranch, Branch, Path string
	Labels                                         []string
	Change                                         writer.Unblock
	// Title is that of the pull request and the commit.
	Title, Body string
}

// ErrDoneInGit means that the file is like that already.
var ErrDoneInGit = errors.New("this is in Git already, and the cluster doesn't have it yet")

// RenderError is why the file can't be changed.
type RenderError struct {
	Path string
	error
}

func (e *RenderError) Error() string { return e.Path + ": " + e.error.Error() }

func (e *RenderError) Unwrap() error { return e.error }

// Unblock opens a pull request. When there is one already, it stays as it is and is returned.
func Unblock(ctx context.Context, p provider.Provider, req UnblockRequest) (pr *provider.PullRequest, created bool, err error) {
	if pr, err = p.FindOpenPullRequest(ctx, req.Repository, req.Branch, req.BaseBranch); err != nil || pr != nil {
		return pr, false, err
	}
	base, err := p.GetBranchSHA(ctx, req.Repository, req.BaseBranch)
	if err != nil {
		return nil, false, err
	}
	content, err := p.GetFileContent(ctx, req.Repository, req.Path, base)
	if errors.Is(err, provider.ErrNotFound) {
		return nil, false, &RenderError{req.Path, fmt.Errorf("there is no such file in %s", req.BaseBranch)}
	}
	if err != nil {
		return nil, false, err
	}
	changed, err := writer.SetUnblock(content, req.Change)
	if err != nil {
		return nil, false, &RenderError{req.Path, err}
	}
	if string(changed) == string(content) {
		return nil, false, ErrDoneInGit
	}
	_, err = p.Commit(ctx, provider.CommitRequest{
		Repository: req.Repository, Branch: req.Branch, Message: req.Title, StartSHA: base,
		Changes: []provider.FileChange{{Path: req.Path, Content: changed}},
	})
	if err != nil {
		return nil, false, err
	}
	pr, err = p.CreatePullRequest(ctx, provider.CreatePRRequest{
		Repository: req.Repository, Title: req.Title, Body: req.Body, HeadBranch: req.Branch, BaseBranch: req.BaseBranch, Labels: req.Labels,
	})
	if errors.Is(err, provider.ErrAlreadyExists) {
		existing, found := p.FindOpenPullRequest(ctx, req.Repository, req.Branch, req.BaseBranch)
		if existing != nil || found != nil {
			return existing, false, found
		}
	}
	return pr, err == nil, err
}
