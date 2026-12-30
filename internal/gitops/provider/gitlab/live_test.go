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
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/gitops/provider/providertest"
)

const (
	envToken   = "GITLAB_TEST_TOKEN"
	envProject = "GITLAB_TEST_PROJECT"
	envBaseURL = "GITLAB_TEST_BASE_URL"

	// aliasProject stands for the real project in the tests and their output.
	aliasProject = "example/project"
)

// TestLive runs against one project of a real GitLab, by hand; see TESTING.md.
// It only touches that project, only branches with a name of its own, and
// removes what it created except for closed merge requests.
func TestLive(t *testing.T) {
	for _, name := range []string{envToken, envProject} {
		if os.Getenv(name) == "" {
			t.Skipf("%s is not set", name)
		}
	}
	prefix := fmt.Sprintf("sartor-e2e/%s/", strconv.FormatInt(time.Now().UnixNano(), 36))
	t.Logf("branches and labels of this run start with %s", prefix)

	base, err := parseBaseURL(os.Getenv(envBaseURL))
	require.NoError(t, err)
	guard := &guard{apiRoot: base.Path + apiPath, project: os.Getenv(envProject), prefix: prefix}
	p := &person{
		http: &http.Client{Transport: guard}, api: base.String() + apiPath, token: os.Getenv(envToken),
		project: aliasProject, created: func(string) {},
	}
	var found struct {
		ID            int64  `json:"id"`
		DefaultBranch string `json:"default_branch"`
	}
	p.must(t, http.MethodGet, "", nil, &found)
	guard.id = strconv.FormatInt(found.ID, 10)
	t.Cleanup(func() { guard.cleanUp(t, p) })
	before := p.head(t, found.DefaultBranch)

	p.base = found.DefaultBranch
	p.push(t, prefix+"base", providertest.Files())
	p.base = prefix + "base"
	runLive(t, p, newProvider(base, p.token, guard), prefix)

	assert.Equal(t, before, p.head(t, found.DefaultBranch), "the default branch never changes")
}

// guard is the only way of the live tests to GitLab. It refuses everything
// outside the project and every write to a branch the run did not name, and
// it records what the run creates. The tests know the project by an alias, so
// that no message contains its name.
type guard struct {
	apiRoot, project, prefix string
	// id is empty until the first answer.
	id string

	mu            sync.Mutex
	branches      []string
	labels        []string
	mergeRequests []int
}

func (g *guard) RoundTrip(req *http.Request) (*http.Response, error) {
	rest, ok := strings.CutPrefix(req.URL.EscapedPath(), g.apiRoot+"/projects/")
	project, below, _ := strings.Cut(rest, "/")
	alias := project == url.PathEscape(aliasProject)
	if !ok || (!alias && (g.id == "" || project != g.id)) {
		return nil, errors.New("refused: the live tests use one project only")
	}
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
		_ = req.Body.Close()
	}
	var in struct {
		Branch       string `json:"branch"`
		TargetBranch string `json:"target_branch"`
		Labels       string `json:"labels"`
		AddLabels    string `json:"add_labels"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, err
		}
	}
	if err := g.checkWrite(req.Method, below, in.Branch, in.TargetBranch); err != nil {
		return nil, err
	}

	out := req.Clone(req.Context())
	out.Body, out.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	if alias {
		tail := strings.TrimPrefix(rest, project)
		out.URL.RawPath = g.apiRoot + "/projects/" + url.PathEscape(g.project) + tail
		out.URL.Path, _ = url.PathUnescape(out.URL.RawPath)
	}
	resp, err := http.DefaultTransport.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 == 2 && req.Method != http.MethodGet {
		g.record(below, answer, in.Branch, in.Labels, in.AddLabels)
	}
	owner, _, _ := strings.Cut(g.project, "/")
	answer = bytes.ReplaceAll(answer, []byte(g.project), []byte(aliasProject))
	answer = bytes.ReplaceAll(answer, []byte(owner), []byte("example"))
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(answer)), int64(len(answer))
	resp.Request = req
	return resp, nil
}

func (g *guard) checkWrite(method, path, branch, target string) error {
	if method == http.MethodGet {
		return nil
	}
	name := cmp.Or(target, branch)
	if deleted, ok := strings.CutPrefix(path, "repository/branches/"); ok && method == http.MethodDelete {
		name, _ = url.PathUnescape(deleted)
	}
	if label, ok := strings.CutPrefix(path, "labels/"); ok && method == http.MethodDelete {
		name, _ = url.PathUnescape(label)
	}
	// Changes to a merge request name its number, which has to be of this run.
	if number, ok := strings.CutPrefix(path, "merge_requests/"); ok {
		number, _, _ = strings.Cut(number, "/")
		n, _ := strconv.Atoi(number)
		g.mu.Lock()
		defer g.mu.Unlock()
		if slices.Contains(g.mergeRequests, n) {
			return nil
		}
		return errors.New("refused: the merge request is not of this run")
	}
	if !strings.HasPrefix(name, g.prefix) {
		return fmt.Errorf("refused: %s %s does not name something of this run", method, path)
	}
	return nil
}

func (g *guard) record(path string, answer []byte, branch string, labels ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if branch != "" && !slices.Contains(g.branches, branch) {
		g.branches = append(g.branches, branch)
	}
	for _, list := range labels {
		for l := range strings.SplitSeq(list, ",") {
			if strings.HasPrefix(l, g.prefix) && !slices.Contains(g.labels, l) {
				g.labels = append(g.labels, l)
			}
		}
	}
	if path == "merge_requests" {
		var mr mergeRequest
		if json.Unmarshal(answer, &mr) == nil {
			g.mergeRequests = append(g.mergeRequests, mr.IID)
		}
	}
}

// cleanUp removes what the run created, also after a failure.
func (g *guard) cleanUp(t *testing.T, p *person) {
	g.mu.Lock()
	branches, labels, numbers := slices.Clone(g.branches), slices.Clone(g.labels), slices.Clone(g.mergeRequests)
	g.mu.Unlock()
	for _, n := range numbers {
		var mr mergeRequest
		path := mergeRequestPath(n)
		if status, _ := p.request(t, http.MethodGet, path, nil, &mr); status == http.StatusOK && mr.State == stateOpened {
			status, body := p.request(t, http.MethodPut, path, map[string]string{"state_event": "close"}, nil)
			assert.Equal(t, http.StatusOK, status, body)
		}
	}
	for _, b := range branches {
		status, body := p.request(t, http.MethodDelete, "/repository/branches/"+url.PathEscape(b), nil, nil)
		assert.Contains(t, []int{http.StatusNoContent, http.StatusNotFound}, status, body)
	}
	for _, l := range labels {
		status, body := p.request(t, http.MethodDelete, "/labels/"+url.PathEscape(l), nil, nil)
		assert.Contains(t, []int{http.StatusNoContent, http.StatusNotFound}, status, body)
	}
	t.Logf("removed %d branches and %d labels; %d merge requests stay merged or closed", len(branches), len(labels), len(numbers))
}
