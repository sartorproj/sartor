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

// Package gitlab implements the Git provider for gitlab.com and self-hosted
// GitLab. It uses few endpoints of the REST API, all of them older than
// GitLab 16.0.
package gitlab

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sartorproj/sartor/internal/gitops/provider"
)

const (
	// maxTitle and maxLabel are GitLab's limits in characters.
	maxTitle = 255
	maxLabel = 255

	// fieldSource is the branch a merge request is of.
	fieldSource = "source_branch"

	stateOpened = "opened"
	stateMerged = "merged"
	stateClosed = "closed"
)

// Provider implements the provider.Provider interface for GitLab. Create one
// per operation: it remembers the ID of the projects it wrote to.
type Provider struct {
	client   *client
	projects map[string]*project
}

func newProvider(base *url.URL, token string, transport http.RoundTripper) *Provider {
	return &Provider{client: newClient(base, token, transport), projects: map[string]*project{}}
}

// project is a GitLab project.
type project struct {
	ID       int64  `json:"id"`
	Path     string `json:"path_with_namespace"`
	Archived bool   `json:"archived"`
}

// mergeRequest is a GitLab merge request.
type mergeRequest struct {
	// IID is the number people see; the ID is another, global number.
	IID             int        `json:"iid"`
	WebURL          string     `json:"web_url"`
	State           string     `json:"state"`
	Title           string     `json:"title"`
	Description     string     `json:"description"`
	Labels          []string   `json:"labels"`
	SHA             string     `json:"sha"`
	MergeCommitSHA  string     `json:"merge_commit_sha"`
	SquashCommitSHA string     `json:"squash_commit_sha"`
	CreatedAt       *time.Time `json:"created_at"`
	MergedAt        *time.Time `json:"merged_at"`
	UpdatedAt       *time.Time `json:"updated_at"`
	SourceProjectID int64      `json:"source_project_id"`
	TargetProjectID int64      `json:"target_project_id"`
	References      struct {
		// Full is for example "group/project!12".
		Full string `json:"full"`
	} `json:"references"`
}

// Name returns the provider name.
func (p *Provider) Name() string {
	return provider.TypeGitLab
}

// CheckConnection asks GitLab about the token itself, which every scope may.
func (p *Provider) CheckConnection(ctx context.Context) (provider.Connection, error) {
	var token struct {
		Active    *bool    `json:"active"`
		Scopes    []string `json:"scopes"`
		ExpiresAt string   `json:"expires_at"`
	}
	err := p.client.get(ctx, "/personal_access_tokens/self", nil, &token)
	var failed *statusError
	if errors.As(err, &failed) && (failed.status == http.StatusForbidden || failed.status == http.StatusNotFound) && failed.message != "" {
		// GitLab accepts the token, but does not say anything about it: a
		// fine-grained token may lack the permission. An answer without a
		// message is not from GitLab's API.
		return provider.Connection{}, nil
	}
	if err != nil {
		return provider.Connection{}, fmt.Errorf("failed to connect to GitLab: %w", err)
	}
	if token.Active != nil && !*token.Active {
		return provider.Connection{}, &explainedError{
			text: "failed to connect to GitLab: the token is expired or revoked", errs: []error{provider.ErrTokenRefused},
		}
	}
	// Fine-grained tokens have the scope "granular" and permissions instead.
	if len(token.Scopes) > 0 && !slices.Contains(token.Scopes, "api") && !slices.Contains(token.Scopes, "granular") {
		return provider.Connection{}, &explainedError{
			text: fmt.Sprintf("the GitLab token has the scope %s but needs the scope api", strings.Join(token.Scopes, ", ")),
			errs: []error{provider.ErrTokenNotAllowed},
		}
	}
	return provider.Connection{TokenExpiresAt: parseExpiry(token.ExpiresAt)}, nil
}

// parseExpiry reads the expiry date: the token stops working at the start of
// that day in UTC. Newer versions can send a time after it.
func parseExpiry(s string) *time.Time {
	t, err := time.Parse(time.DateOnly, s[:min(len(s), len(time.DateOnly))])
	if err != nil {
		return nil
	}
	return &t
}

// projectPath returns the API path of a repository by its name. It takes no
// request, and GitLab redirects it after a rename. Only GET follows redirects.
func (p *Provider) projectPath(repository string) string {
	if known := p.projects[repository]; known != nil {
		return known.apiPath()
	}
	return "/projects/" + url.PathEscape(repository)
}

func (p *project) apiPath() string { return "/projects/" + strconv.FormatInt(p.ID, 10) }

// resolve looks the repository up, for writes, which need its ID because
// GitLab refuses them at a former path.
func (p *Provider) resolve(ctx context.Context, repository string) (*project, error) {
	if known := p.projects[repository]; known != nil {
		return known, nil
	}
	found := &project{}
	if err := p.client.get(ctx, p.projectPath(repository), nil, found); err != nil {
		return nil, projectError(repository, err)
	}
	p.projects[repository] = found
	return found, nil
}

// ReadRepository implements provider.RepositoryReader.
func (p *Provider) ReadRepository(ctx context.Context, repository string) error {
	if err := p.client.get(ctx, p.projectPath(repository), nil, &project{}); err != nil {
		return projectError(repository, err)
	}
	return nil
}

// writable returns the API path for writes to the repository.
func (p *Provider) writable(ctx context.Context, repository string) (string, error) {
	found, err := p.resolve(ctx, repository)
	if err != nil {
		return "", err
	}
	if found.Archived {
		return "", fmt.Errorf("the GitLab project %s is archived and read-only", found.Path)
	}
	return found.apiPath(), nil
}

// projectError explains that a project is missing. GitLab gives the same
// answer for one the token has no access to.
func projectError(repository string, err error) error {
	if errors.Is(err, provider.ErrNotFound) {
		return fmt.Errorf("GitLab project %s: %w: it does not exist, was renamed or moved, or the token has no access to it", repository, provider.ErrNotFound)
	}
	return fmt.Errorf("GitLab project %s: %w", repository, err)
}

// lookupError names what was looked up, unless the project itself is missing.
func lookupError(repository, what string, err error) error {
	var failed *statusError
	switch {
	case !errors.Is(err, provider.ErrNotFound) || !errors.As(err, &failed):
		return fmt.Errorf("failed to read %s: %w", what, err)
	case strings.Contains(failed.message, "Project"):
		return projectError(repository, err)
	case failed.message == "":
		// Such as the page of a web server at a wrong base URL.
		return fmt.Errorf("%s: %w: GitLab's API does not answer; check gitProvider.baseURL", what, provider.ErrNotFound)
	}
	return fmt.Errorf("%s: %w", what, provider.ErrNotFound)
}

// GetFileContent retrieves the content of a file from a repository.
// It returns an error wrapping provider.ErrNotFound if the file does not exist.
func (p *Provider) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	// The raw endpoint would not tell a login page from a file.
	var file struct {
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	err := p.client.get(ctx, p.projectPath(repository)+"/repository/files/"+url.PathEscape(path), url.Values{"ref": {ref}}, &file)
	if err != nil {
		return nil, lookupError(repository, path+"@"+ref, err)
	}
	if file.Encoding != "base64" {
		return nil, fmt.Errorf("failed to read %s: GitLab sent it with the unknown encoding %q", path, file.Encoding)
	}
	content, err := base64.StdEncoding.DecodeString(file.Content)
	if err != nil {
		return nil, fmt.Errorf("failed to decode %s: %w", path, err)
	}
	return content, nil
}

// GetBranchSHA returns the commit SHA the branch points to.
func (p *Provider) GetBranchSHA(ctx context.Context, repository, branchName string) (string, error) {
	var branch struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	err := p.client.get(ctx, p.projectPath(repository)+"/repository/branches/"+url.PathEscape(branchName), nil, &branch)
	if err != nil {
		return "", lookupError(repository, "branch "+branchName, err)
	}
	return branch.Commit.ID, nil
}

// CreateBranch creates a new branch from the given base.
func (p *Provider) CreateBranch(ctx context.Context, repository, branchName, baseBranch string) error {
	path, err := p.writable(ctx, repository)
	if err != nil {
		return err
	}
	in := map[string]string{"branch": branchName, "ref": baseBranch}
	if err := p.client.send(ctx, http.MethodPost, path+"/repository/branches", in, nil); err != nil {
		return fmt.Errorf("failed to create branch %s: %w", branchName, err)
	}
	return nil
}

// BranchExists checks if a branch exists.
func (p *Provider) BranchExists(ctx context.Context, repository, branchName string) (bool, error) {
	_, err := p.GetBranchSHA(ctx, repository, branchName)
	if errors.Is(err, provider.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

type commitAction struct {
	Action   string `json:"action"`
	FilePath string `json:"file_path"`
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
	// LastCommitID makes GitLab refuse the action when the file changed on
	// the branch after this commit.
	LastCommitID string `json:"last_commit_id,omitempty"`
}

type commitRequest struct {
	Branch   string         `json:"branch"`
	Message  string         `json:"commit_message"`
	Actions  []commitAction `json:"actions"`
	StartSHA string         `json:"start_sha,omitempty"`
	Force    bool           `json:"force,omitempty"`
}

// Commit creates a commit with the given changes. With StartSHA it replaces
// the branch in the same request. Otherwise the commit goes on top of the
// branch, so it can't remove commits of others.
func (p *Provider) Commit(ctx context.Context, req provider.CommitRequest) (string, error) {
	path, err := p.writable(ctx, req.Repository)
	if err != nil {
		return "", err
	}
	if req.ParentSHA != "" {
		head, err := p.GetBranchSHA(ctx, req.Repository, req.Branch)
		if err != nil {
			return "", err
		}
		if head != req.ParentSHA {
			return "", fmt.Errorf("branch %s: %w", req.Branch, provider.ErrBranchMoved)
		}
	}
	in := commitRequest{Branch: req.Branch, Message: req.Message, StartSHA: req.StartSHA, Force: req.StartSHA != ""}
	for _, change := range req.Changes {
		in.Actions = append(in.Actions, commitAction{
			Action: "update", FilePath: change.Path, Encoding: "base64",
			Content: base64.StdEncoding.EncodeToString(change.Content), LastCommitID: req.ParentSHA,
		})
	}
	var commit struct {
		ID string `json:"id"`
	}
	if err := p.client.send(ctx, http.MethodPost, path+"/repository/commits", in, &commit); err != nil {
		return "", commitError(req, err)
	}
	return commit.ID, nil
}

// commitError explains why a commit was refused. GitLab gives all these
// reasons with status 400 and only differs in the text.
func commitError(req provider.CommitRequest, err error) error {
	var failed *statusError
	if !errors.As(err, &failed) {
		return fmt.Errorf("failed to commit to %s: %w", req.Branch, err)
	}
	contains := func(texts ...string) bool {
		return slices.ContainsFunc(texts, func(s string) bool { return strings.Contains(failed.message, s) })
	}
	switch {
	case req.ParentSHA != "" && contains("has changed since you started editing", "refresh and try again", "expected old object ID"):
		return fmt.Errorf("failed to commit to %s: %w", req.Branch, provider.ErrBranchMoved)
	case contains("not allowed to push", "not allowed to force push", "not allowed to create protected", "protected branch"):
		text := fmt.Sprintf("the GitLab token may not write to branch %s: its user needs at least the Developer role, and a rule "+
			"that protects this branch must allow the user to push and to force push: %s", req.Branch, failed.message)
		return &explainedError{text: text, errs: []error{failed}}
	}
	return fmt.Errorf("failed to commit to %s: %w", req.Branch, err)
}

// CreatePullRequest creates a new merge request. Squashing and deleting the
// source branch are left to the settings of the project.
func (p *Provider) CreatePullRequest(ctx context.Context, req provider.CreatePRRequest) (*provider.PullRequest, error) {
	path, err := p.writable(ctx, req.Repository)
	if err != nil {
		return nil, err
	}
	labels, refused := splitLabels(req.Labels)
	in := map[string]string{
		fieldSource:     req.HeadBranch,
		"target_branch": req.BaseBranch,
		"title":         truncate(req.Title, maxTitle),
		"description":   escapeQuickActions(req.Body),
	}
	if len(labels) > 0 {
		in["labels"] = strings.Join(labels, ",")
	}
	mr := &mergeRequest{}
	if err := p.client.send(ctx, http.MethodPost, path+"/merge_requests", in, mr); err != nil {
		var failed *statusError
		if errors.As(err, &failed) && strings.Contains(failed.message, "already exists") {
			return nil, fmt.Errorf("failed to create merge request: %w", provider.ErrAlreadyExists)
		}
		return nil, fmt.Errorf("failed to create merge request: %w", err)
	}
	out := mr.convert(req.Repository)
	if len(refused) > 0 {
		warning := fmt.Sprintf("could not add the labels %q: GitLab labels have no comma and at most %d characters", refused, maxLabel)
		out.Warning = strings.TrimPrefix(out.Warning+"; "+warning, "; ")
	}
	return out, nil
}

// splitLabels separates the labels GitLab can't have. A comma would silently
// make two labels of one.
func splitLabels(labels []string) (valid, refused []string) {
	for _, l := range labels {
		if strings.Contains(l, ",") || utf8.RuneCountInString(l) > maxLabel {
			refused = append(refused, l)
		} else {
			valid = append(valid, l)
		}
	}
	return valid, refused
}

// UpdatePullRequest updates the title and body of an existing merge request.
func (p *Provider) UpdatePullRequest(ctx context.Context, repository string, number int, title, body string) (*provider.PullRequest, error) {
	path, err := p.writable(ctx, repository)
	if err != nil {
		return nil, err
	}
	mr := &mergeRequest{}
	in := map[string]string{"title": truncate(title, maxTitle), "description": escapeQuickActions(body)}
	if err := p.client.send(ctx, http.MethodPut, path+mergeRequestPath(number), in, mr); err != nil {
		return nil, fmt.Errorf("failed to update merge request !%d: %w", number, err)
	}
	return mr.convert(repository), nil
}

// ClosePullRequest closes a merge request and then comments on it.
func (p *Provider) ClosePullRequest(ctx context.Context, repository string, number int, comment string) (*provider.PullRequest, error) {
	path, err := p.writable(ctx, repository)
	if err != nil {
		return nil, err
	}
	mr := &mergeRequest{}
	if err := p.client.send(ctx, http.MethodPut, path+mergeRequestPath(number), map[string]string{"state_event": "close"}, mr); err != nil {
		return nil, fmt.Errorf("failed to close merge request !%d: %w", number, err)
	}
	closed := mr.convert(repository)
	in := map[string]string{"body": escapeQuickActions(comment)}
	if err := p.client.send(ctx, http.MethodPost, path+mergeRequestPath(number)+"/notes", in, &struct{}{}); err != nil {
		closed.Warning = fmt.Sprintf("could not comment on it: %v", err)
	}
	return closed, nil
}

func mergeRequestPath(number int) string { return "/merge_requests/" + strconv.Itoa(number) }

// GetPullRequest retrieves a merge request by number.
func (p *Provider) GetPullRequest(ctx context.Context, repository string, number int) (*provider.PullRequest, error) {
	mr := &mergeRequest{}
	if err := p.client.get(ctx, p.projectPath(repository)+mergeRequestPath(number), nil, mr); err != nil {
		return nil, lookupError(repository, fmt.Sprintf("merge request !%d in %s", number, repository), err)
	}
	return mr.convert(repository), nil
}

// GetPullRequestByBranch retrieves the newest merge request by head branch.
func (p *Provider) GetPullRequestByBranch(ctx context.Context, repository, headBranch string) (*provider.PullRequest, error) {
	mr, err := p.findMergeRequest(ctx, repository, url.Values{fieldSource: {headBranch}, "state": {"all"}})
	if err != nil || mr == nil {
		return nil, err
	}
	return mr.convert(repository), nil
}

// FindOpenPullRequest returns the open merge request from headBranch into
// baseBranch, or nil. An open merge request whose branch was deleted counts as
// none: there is nothing to add a commit to, and GitLab closes it soon.
func (p *Provider) FindOpenPullRequest(ctx context.Context, repository, headBranch, baseBranch string) (*provider.PullRequest, error) {
	mr, err := p.findMergeRequest(ctx, repository, url.Values{
		fieldSource: {headBranch}, "target_branch": {baseBranch}, "state": {stateOpened},
	})
	if err != nil || mr == nil {
		return nil, err
	}
	// GitLab updates the merge request some time after a push, so the last
	// commit comes from the branch.
	head, err := p.GetBranchSHA(ctx, repository, headBranch)
	if errors.Is(err, provider.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := mr.convert(repository)
	out.HeadSHA = head
	return out, nil
}

func (p *Provider) findMergeRequest(ctx context.Context, repository string, query url.Values) (*mergeRequest, error) {
	query.Set("per_page", "100")
	var found []*mergeRequest
	if err := p.client.get(ctx, p.projectPath(repository)+"/merge_requests", query, &found); err != nil {
		return nil, lookupError(repository, "the merge requests of "+repository, err)
	}
	for _, mr := range found {
		// A fork can have a branch with the same name.
		if mr.SourceProjectID == mr.TargetProjectID {
			return mr, nil
		}
	}
	return nil, nil
}

// HasLabel checks if a merge request has a specific label.
func (p *Provider) HasLabel(ctx context.Context, repository string, number int, label string) (bool, error) {
	pr, err := p.GetPullRequest(ctx, repository, number)
	if err != nil {
		return false, err
	}
	return slices.Contains(pr.Labels, label), nil
}

// IsFormerURL reports whether url is an address pr had before its project was
// renamed or moved: GitLab then finds the same project at both paths.
func (p *Provider) IsFormerURL(ctx context.Context, former string, pr *provider.PullRequest) (bool, error) {
	before, ok := p.projectOf(former, pr.Number)
	if !ok {
		return false, nil
	}
	now, ok := p.projectOf(pr.URL, pr.Number)
	if !ok || !sameHost(former, pr.URL) {
		return false, nil
	}
	old, err := p.resolve(ctx, before)
	if errors.Is(err, provider.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	current, err := p.resolve(ctx, now)
	if err != nil {
		return false, err
	}
	return old.ID == current.ID, nil
}

// projectOf returns the project path in the web URL of merge request number.
func (p *Provider) projectOf(webURL string, number int) (string, bool) {
	u, err := url.Parse(webURL)
	if err != nil {
		return "", false
	}
	path := strings.TrimPrefix(strings.TrimPrefix(u.Path, p.client.base.Path), "/")
	path, ok := strings.CutSuffix(path, "/-"+mergeRequestPath(number))
	return path, ok && path != ""
}

func sameHost(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	return errA == nil && errB == nil && strings.EqualFold(ua.Host, ub.Host)
}

// convert converts a merge request of the project that was asked for as
// repository.
func (mr *mergeRequest) convert(repository string) *provider.PullRequest {
	out := &provider.PullRequest{
		Number: mr.IID, URL: mr.WebURL, Title: mr.Title, Body: mr.Description, Labels: mr.Labels, HeadSHA: mr.SHA,
		CreatedAt: mr.CreatedAt,
	}
	switch mr.State {
	case stateMerged:
		out.State, out.IsMerged = provider.StateMerged, true
		out.MergedAt = cmp.Or(mr.MergedAt, mr.UpdatedAt)
		// A fast-forward merge has neither a merge nor, often, a squash commit.
		out.MergeCommitSHA = cmp.Or(mr.MergeCommitSHA, mr.SquashCommitSHA, mr.SHA)
	case stateClosed:
		out.State = provider.StateClosed
	default:
		// "locked" is the short time while GitLab merges.
		out.State = provider.StateOpen
	}
	if path, _, ok := strings.Cut(mr.References.Full, "!"); ok && !strings.EqualFold(path, repository) {
		out.Warning = fmt.Sprintf("found the project at %s: set spec.writeBack.repository to it", path)
	}
	return out
}

// quickAction matches a line that GitLab would run as a command when the
// description is saved, such as "/merge".
var quickAction = regexp.MustCompile(`(?m)^([ \t]*)/([A-Za-z_]+)([ \t\r]|$)`)

// escapeQuickActions keeps GitLab from running commands in a description,
// which would act with the rights of the token. The text looks the same.
func escapeQuickActions(s string) string {
	return quickAction.ReplaceAllString(s, `$1\/$2$3`)
}

// truncate shortens s to at most n characters.
func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-3]) + "..."
	}
	return s
}
