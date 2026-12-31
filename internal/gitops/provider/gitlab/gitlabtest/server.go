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

// Package gitlabtest is a fake GitLab for tests. It has the endpoints Sartor
// uses and those people need to merge, close and push. Answers follow GitLab's
// documentation and source.
package gitlabtest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sartorproj/sartor/internal/gitops/provider/providertest"
)

// The merge methods of a project.
const (
	MergeCommit = "merge"
	FastForward = "ff"
)

const (
	stateOpened = "opened"
	stateMerged = "merged"
	stateClosed = "closed"
)

// Server is a fake GitLab. Change its fields only before the first request or
// through Do.
type Server struct {
	*httptest.Server
	t  testing.TB
	mu sync.Mutex

	// Token is the only valid token.
	Token string
	// Scopes and ExpiresAt describe it.
	Scopes    []string
	ExpiresAt string
	// RedirectFormer makes a former path of a project redirect, as since
	// GitLab 16.11. Before, it is not found.
	RedirectFormer bool
	// Intercept, if set, can answer a request instead of the server; it
	// returns whether it did.
	Intercept func(w http.ResponseWriter, r *http.Request) bool

	prefix   string
	projects []*Project
	requests []string
}

// Project is a project with its merge requests.
type Project struct {
	*providertest.Repo
	ID     int
	Path   string
	Former []string
	// Archived makes the project read-only.
	Archived    bool
	MergeMethod string
	// Protected are the branches the token may not write to.
	Protected     []string
	MergeRequests []*MergeRequest
}

// MergeRequest is a merge request as the API returns it.
type MergeRequest struct {
	IID             int            `json:"iid"`
	ID              int            `json:"id"`
	ProjectID       int            `json:"project_id"`
	SourceProjectID int            `json:"source_project_id"`
	TargetProjectID int            `json:"target_project_id"`
	SourceBranch    string         `json:"source_branch"`
	TargetBranch    string         `json:"target_branch"`
	WebURL          string         `json:"web_url"`
	State           string         `json:"state"`
	Title           string         `json:"title"`
	Description     string         `json:"description"`
	Labels          []string       `json:"labels"`
	SHA             string         `json:"sha"`
	MergeCommitSHA  *string        `json:"merge_commit_sha"`
	SquashCommitSHA *string        `json:"squash_commit_sha"`
	CreatedAt       time.Time      `json:"created_at"`
	MergedAt        *time.Time     `json:"merged_at"`
	UpdatedAt       time.Time      `json:"updated_at"`
	MergeStatus     string         `json:"merge_status"`
	References      map[string]any `json:"references"`
	// Commands are the quick actions that were run from its description.
	Commands []string `json:"-"`
	Notes    []string `json:"-"`
}

// New starts a fake GitLab below a path prefix, such as "/gitlab" or "", with
// one project whose branch main holds files.
func New(t testing.TB, prefix, project string, files map[string]string) *Server {
	s := NewUnstarted(t, prefix, project, files)
	s.Start()
	return s
}

// NewUnstarted is New without starting the server.
func NewUnstarted(t testing.TB, prefix, project string, files map[string]string) *Server {
	s := &Server{t: t, prefix: prefix, Token: "example-token", Scopes: []string{"api"}}
	s.Server = httptest.NewUnstartedServer(s)
	t.Cleanup(s.Close)
	s.AddProject(project, files)
	return s
}

// BaseURL is what gitProvider.baseURL is set to.
func (s *Server) BaseURL() string { return s.URL + s.prefix }

// AddProject adds a project whose branch main holds files.
func (s *Server) AddProject(path string, files map[string]string) *Project {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &Project{Repo: providertest.NewRepo("main", files), ID: 40 + len(s.projects), Path: path, MergeMethod: MergeCommit}
	s.projects = append(s.projects, p)
	return p
}

// Do runs f while no request is handled, with the first project.
func (s *Server) Do(f func(p *Project)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s.projects[0])
}

// Rename moves the first project to another path.
func (s *Server) Rename(path string) {
	s.Do(func(p *Project) { p.Former, p.Path = append(p.Former, p.Path), path })
}

// Requests returns the requests so far, such as "GET /projects/40", with the
// path below the API root as it was sent.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, isAPI := strings.CutPrefix(r.URL.EscapedPath(), s.prefix+"/api/v4")
	s.requests = append(s.requests, r.Method+" "+path)
	if s.Intercept != nil && s.Intercept(w, r) {
		return
	}
	if !isAPI {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, "<html>The page could not be found</html>")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+s.Token {
		fail(w, http.StatusUnauthorized, "401 Unauthorized")
		return
	}
	if r.Method != http.MethodGet && !slices.Contains(s.Scopes, "api") && !slices.Contains(s.Scopes, "granular") {
		reply(w, http.StatusForbidden, map[string]string{"error": "insufficient_scope",
			"error_description": "The request requires higher privileges than provided by the access token.", "scope": "api"})
		return
	}
	var parts []string
	for part := range strings.SplitSeq(strings.Trim(path, "/"), "/") {
		part, err := url.PathUnescape(part)
		if err != nil {
			fail(w, http.StatusBadRequest, "400 Bad Request")
			return
		}
		parts = append(parts, part)
	}
	if r.Method == http.MethodGet && path == "/personal_access_tokens/self" {
		reply(w, http.StatusOK, map[string]any{"id": 1, "active": true, "revoked": false, "scopes": s.Scopes, "expires_at": nullable(s.ExpiresAt)})
		return
	}
	if len(parts) < 2 || parts[0] != "projects" {
		s.unexpected(w, r)
		return
	}
	project := s.find(w, r, parts[1])
	if project == nil {
		return
	}
	if project.Archived && r.Method != http.MethodGet {
		fail(w, http.StatusForbidden, "403 Forbidden")
		return
	}
	s.serveProject(w, r, project, parts[2:])
}

func (s *Server) unexpected(w http.ResponseWriter, r *http.Request) {
	s.t.Errorf("the fake GitLab does not know %s %s", r.Method, r.URL)
	fail(w, http.StatusNotFound, "404 Not Found")
}

// find looks a project up by its ID or path.
func (s *Server) find(w http.ResponseWriter, r *http.Request, key string) *Project {
	for _, p := range s.projects {
		if key == strconv.Itoa(p.ID) || strings.EqualFold(key, p.Path) {
			return p
		}
	}
	for _, p := range s.projects {
		if !s.RedirectFormer || !slices.Contains(p.Former, key) {
			continue
		}
		if r.Method != http.MethodGet {
			fail(w, http.StatusMethodNotAllowed, "Non GET methods are not allowed for moved projects")
			return nil
		}
		_, rest, _ := strings.Cut(r.URL.EscapedPath(), "/projects/")
		_, rest, below := strings.Cut(rest, "/")
		location := fmt.Sprintf("%s/api/v4/projects/%d", s.BaseURL(), p.ID)
		if below {
			location += "/" + rest
		}
		if r.URL.RawQuery != "" {
			location += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, location, http.StatusMovedPermanently)
		return nil
	}
	fail(w, http.StatusNotFound, "404 Project Not Found")
	return nil
}

func (s *Server) serveProject(w http.ResponseWriter, r *http.Request, p *Project, parts []string) {
	route := r.Method + " " + strings.Join(parts[:min(len(parts), 2)], "/")
	if len(parts) > 0 && parts[0] == "merge_requests" {
		route = r.Method + " merge_requests"
	}
	switch {
	case route == "GET " && len(parts) == 0:
		reply(w, http.StatusOK, map[string]any{"id": p.ID, "path_with_namespace": p.Path, "archived": p.Archived, "default_branch": "main"})
	case route == "GET repository/files" && len(parts) == 3:
		p.getFile(w, parts[2], r.URL.Query().Get("ref"))
	case route == "POST repository/commits" && len(parts) == 2:
		p.commit(w, r)
	case route == "POST repository/branches" && len(parts) == 2:
		p.createBranch(w, r)
	case route == "GET repository/branches" && len(parts) == 3:
		if sha := p.Head(parts[2]); sha != "" {
			reply(w, http.StatusOK, branch(parts[2], sha))
			return
		}
		fail(w, http.StatusNotFound, "404 Branch Not Found")
	case route == "DELETE repository/branches" && len(parts) == 3:
		p.DeleteBranch(parts[2])
		for _, mr := range p.MergeRequests {
			if mr.State == stateOpened && mr.SourceBranch == parts[2] {
				mr.State = stateClosed
			}
		}
		w.WriteHeader(http.StatusNoContent)
	case route == "GET merge_requests" && len(parts) == 1:
		p.list(w, r.URL.Query())
	case route == "POST merge_requests" && len(parts) == 1:
		p.create(w, r, s.BaseURL())
	case strings.HasSuffix(route, " merge_requests") && len(parts) >= 2:
		s.serveMergeRequest(w, r, p, parts[1:])
	default:
		s.unexpected(w, r)
	}
}

func branch(name, sha string) map[string]any {
	return map[string]any{"name": name, "commit": map[string]string{"id": sha}}
}

func (p *Project) getFile(w http.ResponseWriter, path, ref string) {
	commit := p.Commit(ref)
	if commit == nil {
		fail(w, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	content, ok := commit.Files[path]
	if !ok {
		fail(w, http.StatusNotFound, "404 File Not Found")
		return
	}
	reply(w, http.StatusOK, map[string]any{
		"file_path": path, "ref": ref, "size": len(content), "encoding": "base64", "content": base64.StdEncoding.EncodeToString(content),
	})
}

func (p *Project) createBranch(w http.ResponseWriter, r *http.Request) {
	var in struct{ Branch, Ref string }
	if !decode(w, r, &in) {
		return
	}
	from := p.Commit(in.Ref)
	switch {
	case p.Head(in.Branch) != "":
		fail(w, http.StatusBadRequest, "Branch already exists")
	case from == nil:
		fail(w, http.StatusBadRequest, "Invalid reference name: "+in.Ref)
	default:
		p.SetHead(in.Branch, from.SHA)
		reply(w, http.StatusCreated, branch(in.Branch, from.SHA))
	}
}

func (p *Project) commit(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Branch        string `json:"branch"`
		CommitMessage string `json:"commit_message"`
		StartSHA      string `json:"start_sha"`
		StartBranch   string `json:"start_branch"`
		Force         bool   `json:"force"`
		Actions       []struct {
			Action       string `json:"action"`
			FilePath     string `json:"file_path"`
			Content      string `json:"content"`
			Encoding     string `json:"encoding"`
			LastCommitID string `json:"last_commit_id"`
		} `json:"actions"`
	}
	if !decode(w, r, &in) {
		return
	}
	head := p.Head(in.Branch)
	start := in.StartSHA + p.Head(in.StartBranch)
	switch {
	case slices.Contains(p.Protected, in.Branch):
		fail(w, http.StatusForbidden, "403 Forbidden - You are not allowed to push into this branch")
		return
	case start != "" && head != "" && !in.Force:
		fail(w, http.StatusBadRequest, fmt.Sprintf("A branch called '%s' already exists. Switch to that branch in order to make changes", in.Branch))
		return
	case start == "" && head == "":
		fail(w, http.StatusBadRequest, "You can only create or edit files when you are on a branch")
		return
	case start == "":
		start = head
	}
	from := p.Commit(start)
	if from == nil {
		fail(w, http.StatusBadRequest, "Cannot find start_sha")
		return
	}
	files := map[string][]byte{}
	for _, a := range in.Actions {
		content := []byte(a.Content)
		if a.Encoding == "base64" {
			var err error
			if content, err = base64.StdEncoding.DecodeString(a.Content); err != nil {
				fail(w, http.StatusBadRequest, "invalid base64")
				return
			}
		}
		current, exists := from.Files[a.FilePath]
		switch a.Action {
		case "create":
			if exists {
				fail(w, http.StatusBadRequest, "A file with this name already exists")
				return
			}
		case "update":
			if !exists {
				fail(w, http.StatusBadRequest, "A file with this name doesn't exist")
				return
			}
		default:
			fail(w, http.StatusBadRequest, "actions[0][action] does not have a valid value")
			return
		}
		if known := p.Commit(a.LastCommitID); known != nil && string(known.Files[a.FilePath]) != string(current) {
			fail(w, http.StatusBadRequest, "The file has changed since you started editing it: "+a.FilePath)
			return
		}
		files[a.FilePath] = content
	}
	made := p.AddCommit(from.SHA, in.CommitMessage, files)
	p.SetHead(in.Branch, made.SHA)
	reply(w, http.StatusCreated, map[string]any{"id": made.SHA, "message": in.CommitMessage, "parent_ids": made.Parents})
}

func (p *Project) list(w http.ResponseWriter, query url.Values) {
	found := []*MergeRequest{}
	for _, mr := range slices.Backward(p.MergeRequests) {
		matches := func(name, value string) bool { return query.Get(name) == "" || query.Get(name) == value }
		if matches("source_branch", mr.SourceBranch) && matches("target_branch", mr.TargetBranch) &&
			(query.Get("state") == "all" || matches("state", mr.State)) {
			found = append(found, mr)
		}
	}
	reply(w, http.StatusOK, found)
}

func (p *Project) open(source, target string) *MergeRequest {
	for _, mr := range p.MergeRequests {
		if mr.State == stateOpened && mr.SourceProjectID == p.ID && mr.SourceBranch == source && mr.TargetBranch == target {
			return mr
		}
	}
	return nil
}

func (p *Project) create(w http.ResponseWriter, r *http.Request, base string) {
	var in struct {
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
		Title        string `json:"title"`
		Description  string `json:"description"`
		Labels       string `json:"labels"`
	}
	if !decode(w, r, &in) {
		return
	}
	switch other := p.open(in.SourceBranch, in.TargetBranch); {
	case other != nil:
		fail(w, http.StatusConflict, []string{
			fmt.Sprintf("Another open merge request already exists for this source branch: !%d", other.IID)})
		return
	case len([]rune(in.Title)) > 255:
		fail(w, http.StatusBadRequest, map[string][]string{"title": {"is too long (maximum is 255 characters)"}})
		return
	case p.Head(in.SourceBranch) == "" || p.Head(in.TargetBranch) == "":
		fail(w, http.StatusBadRequest, map[string][]string{"validate_branches": {"Source or target branch does not exist"}})
		return
	}
	mr := &MergeRequest{
		IID: len(p.MergeRequests) + 1, ID: 9000 + len(p.MergeRequests), ProjectID: p.ID, SourceProjectID: p.ID, TargetProjectID: p.ID,
		SourceBranch: in.SourceBranch, TargetBranch: in.TargetBranch, State: stateOpened, Title: in.Title, Labels: []string{},
		SHA: p.Head(in.SourceBranch), MergeStatus: "can_be_merged", CreatedAt: time.Now(),
	}
	p.MergeRequests = append(p.MergeRequests, mr)
	mr.addLabels(in.Labels)
	mr.describe(in.Description)
	p.refresh(mr, base)
	reply(w, http.StatusCreated, mr)
}

func (mr *MergeRequest) addLabels(labels string) {
	for l := range strings.SplitSeq(labels, ",") {
		if l = strings.TrimSpace(l); l != "" && !slices.Contains(mr.Labels, l) {
			mr.Labels = append(mr.Labels, l)
		}
	}
}

var command = regexp.MustCompile(`(?m)^/[a-z_]+( .*)?$\n?`)

// describe sets the description and, as GitLab does, runs the quick actions
// in it instead of showing them.
func (mr *MergeRequest) describe(text string) {
	mr.Commands = append(mr.Commands, command.FindAllString(text, -1)...)
	mr.Description = strings.TrimRight(command.ReplaceAllString(text, ""), " \t\r\n")
}

// refresh sets what depends on the current path of the project.
func (p *Project) refresh(mr *MergeRequest, base string) {
	mr.UpdatedAt = time.Now()
	mr.WebURL = fmt.Sprintf("%s/%s/-/merge_requests/%d", base, p.Path, mr.IID)
	mr.References = map[string]any{"full": fmt.Sprintf("%s!%d", p.Path, mr.IID)}
}

func (s *Server) serveMergeRequest(w http.ResponseWriter, r *http.Request, p *Project, parts []string) {
	number, err := strconv.Atoi(parts[0])
	if err != nil || number < 1 || number > len(p.MergeRequests) {
		fail(w, http.StatusNotFound, "404 Not found")
		return
	}
	mr := p.MergeRequests[number-1]
	switch {
	case r.Method == http.MethodGet && len(parts) == 1:
	case r.Method == http.MethodPut && len(parts) == 1:
		if !mr.edit(w, r) {
			return
		}
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "notes":
		notes := []map[string]any{}
		for _, n := range mr.Notes {
			notes = append(notes, map[string]any{"body": n, "system": false})
		}
		reply(w, http.StatusOK, notes)
		return
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "notes":
		var in struct {
			Body string `json:"body"`
		}
		if decode(w, r, &in) {
			mr.Commands = append(mr.Commands, command.FindAllString(in.Body, -1)...)
			mr.Notes = append(mr.Notes, in.Body)
			reply(w, http.StatusCreated, map[string]any{"id": len(mr.Notes), "body": in.Body})
		}
		return
	case r.Method == http.MethodPut && len(parts) == 2 && parts[1] == "merge":
		if !p.merge(w, r, mr) {
			return
		}
	default:
		s.unexpected(w, r)
		return
	}
	p.refresh(mr, s.BaseURL())
	reply(w, http.StatusOK, mr)
}

func (mr *MergeRequest) edit(w http.ResponseWriter, r *http.Request) bool {
	var in struct {
		Title       *string `json:"title"`
		Description *string `json:"description"`
		StateEvent  string  `json:"state_event"`
		AddLabels   string  `json:"add_labels"`
	}
	if !decode(w, r, &in) {
		return false
	}
	if in.Title != nil {
		mr.Title = *in.Title
	}
	if in.Description != nil {
		mr.describe(*in.Description)
	}
	if in.StateEvent == "close" {
		mr.State = stateClosed
	}
	mr.addLabels(in.AddLabels)
	return true
}

func (p *Project) merge(w http.ResponseWriter, r *http.Request, mr *MergeRequest) bool {
	var in struct {
		Squash bool `json:"squash"`
	}
	if !decode(w, r, &in) {
		return false
	}
	if mr.State != stateOpened {
		fail(w, http.StatusMethodNotAllowed, "405 Method Not Allowed")
		return false
	}
	now := time.Now()
	mr.State, mr.MergedAt, mr.SHA = stateMerged, &now, p.Head(mr.SourceBranch)
	switch {
	case p.MergeMethod == FastForward && in.Squash:
		sha := p.Merge(mr.TargetBranch, mr.SourceBranch)
		mr.SquashCommitSHA = &sha
	case p.MergeMethod == FastForward:
		p.SetHead(mr.TargetBranch, mr.SHA)
	default:
		if in.Squash {
			mr.SquashCommitSHA = new("5905a5ed0000000000000000000000000000aaaa")
		}
		sha := p.Merge(mr.TargetBranch, mr.SourceBranch, mr.SHA)
		mr.MergeCommitSHA = &sha
	}
	return true
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// decode reads a JSON body and refuses fields the fake does not know.
func decode(w http.ResponseWriter, r *http.Request, out any) bool {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil || r.Header.Get("Content-Type") != "application/json" {
		reply(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("bad body: %v", err)})
		return false
	}
	return true
}

func fail(w http.ResponseWriter, status int, message any) {
	reply(w, status, map[string]any{"message": message})
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
