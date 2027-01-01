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
	"io"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/gitops/provider/providertest"
)

// person uses the API of a GitLab, fake or real, as people do who review
// merge requests.
type person struct {
	http    *http.Client
	api     string
	token   string
	project string
	// base is the branch new branches start from.
	base string
	// created is told about every branch.
	created func(branch string)
}

// request sends one request below the project and returns the status.
func (p *person) request(t *testing.T, method, path string, in, out any) (int, string) {
	t.Helper()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		require.NoError(t, err)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, p.api+"/projects/"+url.PathEscape(p.project)+path, body)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.http.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if out != nil && resp.StatusCode/100 == 2 {
		require.NoError(t, json.Unmarshal(data, out))
	}
	return resp.StatusCode, string(data)
}

// must is request for one that has to succeed.
func (p *person) must(t *testing.T, method, path string, in, out any) {
	t.Helper()
	status, body := p.request(t, method, path, in, out)
	require.Equal(t, 2, status/100, "%s %s: %d %s", method, path, status, body)
}

func (p *person) push(t *testing.T, branch string, files map[string]string) {
	t.Helper()
	in := map[string]any{"branch": branch, "commit_message": "by somebody else"}
	from := branch
	if status, _ := p.request(t, http.MethodGet, "/repository/branches/"+url.PathEscape(branch), nil, nil); status == http.StatusNotFound {
		in["start_branch"], from = p.base, p.base
		p.created(branch)
	}
	actions := make([]map[string]string, 0, len(files))
	for path, content := range files {
		action := "update"
		if status, _ := p.request(t, http.MethodGet, "/repository/files/"+url.PathEscape(path)+"?ref="+url.QueryEscape(from), nil, nil); status == http.StatusNotFound {
			action = "create"
		}
		actions = append(actions, map[string]string{"action": action, "file_path": path, "content": content})
	}
	in["actions"] = actions
	p.must(t, http.MethodPost, "/repository/commits", in, nil)
}

// comments returns what people and Sartor wrote, without the notes that GitLab adds itself.
func (p *person) comments(t *testing.T, number int) (comments []string) {
	t.Helper()
	var notes []struct {
		Body   string `json:"body"`
		System bool   `json:"system"`
	}
	p.must(t, http.MethodGet, "/merge_requests/"+strconv.Itoa(number)+"/notes", nil, &notes)
	for _, n := range notes {
		if !n.System {
			comments = append(comments, n.Body)
		}
	}
	return comments
}

func (p *person) close(t *testing.T, number int, labels ...string) {
	t.Helper()
	in := map[string]string{"state_event": "close"}
	for _, l := range labels {
		in["add_labels"] = l
	}
	p.must(t, http.MethodPut, "/merge_requests/"+strconv.Itoa(number), in, nil)
}

type mergedRequest struct {
	State           string `json:"state"`
	TargetBranch    string `json:"target_branch"`
	SHA             string `json:"sha"`
	MergeCommitSHA  string `json:"merge_commit_sha"`
	SquashCommitSHA string `json:"squash_commit_sha"`
}

func (p *person) merge(t *testing.T, number int, squash bool) string {
	t.Helper()
	path := "/merge_requests/" + strconv.Itoa(number)
	// GitLab first has to find out whether it can be merged.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		status, body := p.request(t, http.MethodPut, path+"/merge", map[string]bool{"squash": squash}, nil)
		assert.Equal(c, http.StatusOK, status, body)
	}, 2*time.Minute, 2*time.Second)
	var mr mergedRequest
	p.must(t, http.MethodGet, path, nil, &mr)
	require.Equal(t, stateMerged, mr.State)
	return p.head(t, mr.TargetBranch)
}

func (p *person) head(t *testing.T, branch string) string {
	t.Helper()
	var out struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	p.must(t, http.MethodGet, "/repository/branches/"+url.PathEscape(branch), nil, &out)
	return out.Commit.ID
}

func (p *person) deleteBranch(t *testing.T, branch string) {
	t.Helper()
	status, body := p.request(t, http.MethodDelete, "/repository/branches/"+url.PathEscape(branch), nil, nil)
	require.Contains(t, []int{http.StatusNoContent, http.StatusNotFound}, status, body)
}

// env returns the shared suite's view of the project. Names start with prefix.
func (p *person) env(gitlab *Provider, prefix string) *providertest.Env {
	return &providertest.Env{
		Provider: gitlab, Repository: p.project, Base: p.base, Label: cmp.Or(prefix, "sartor-") + "ignore",
		Branch: func(name string) string { p.created(prefix + name); return prefix + name },
		Push:   p.push, Close: p.close, DeleteBranch: p.deleteBranch, Comments: p.comments,
		Merge: func(t *testing.T, number int) string { return p.merge(t, number, false) },
	}
}
