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

package github

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/gitops/provider/providertest"
)

// fakeGitHub has the endpoints of the GitHub API the provider uses.
type fakeGitHub struct {
	*providertest.Repo
	pulls []*fakePull
	// trees and blobs of commits that are being made, by their SHA.
	trees    map[string]map[string][]byte
	base     map[string]string
	comments map[int][]string
}

type fakeRef struct {
	Ref   string `json:"ref,omitempty"`
	Label string `json:"label,omitempty"`
	SHA   string `json:"sha,omitempty"`
}

type fakePull struct {
	Number         int                 `json:"number"`
	State          string              `json:"state"`
	Title          string              `json:"title"`
	Body           string              `json:"body"`
	HTMLURL        string              `json:"html_url"`
	Labels         []map[string]string `json:"labels"`
	Head           fakeRef             `json:"head"`
	Base           fakeRef             `json:"base"`
	Merged         bool                `json:"merged"`
	CreatedAt      time.Time           `json:"created_at"`
	MergedAt       *time.Time          `json:"merged_at"`
	MergeCommitSHA string              `json:"merge_commit_sha"`
}

func send(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func notFound(w http.ResponseWriter) {
	send(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
}

func (f *fakeGitHub) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, h func(w http.ResponseWriter, r *http.Request)) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" /api/v3/repos/acme/gitops/"+path, h)
	}
	read := func(r *http.Request, out any) { require.NoError(t, json.NewDecoder(r.Body).Decode(out)) }
	ref := func(name, sha string) map[string]any {
		return map[string]any{"ref": "refs/heads/" + name, "object": map[string]string{"type": "commit", "sha": sha}}
	}

	handle("GET contents/{path...}", func(w http.ResponseWriter, r *http.Request) {
		c := f.Commit(r.URL.Query().Get("ref"))
		if c == nil || c.Files[r.PathValue("path")] == nil {
			notFound(w)
			return
		}
		send(w, http.StatusOK, map[string]string{
			"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString(c.Files[r.PathValue("path")]),
		})
	})
	handle("GET git/ref/heads/{name...}", func(w http.ResponseWriter, r *http.Request) {
		if sha := f.Head(r.PathValue("name")); sha != "" {
			send(w, http.StatusOK, ref(r.PathValue("name"), sha))
			return
		}
		notFound(w)
	})
	handle("POST git/refs", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Ref, SHA string }
		read(r, &in)
		name := strings.TrimPrefix(in.Ref, "refs/heads/")
		f.SetHead(name, in.SHA)
		send(w, http.StatusCreated, ref(name, in.SHA))
	})
	handle("PATCH git/refs/heads/{name...}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			SHA   string
			Force bool
		}
		read(r, &in)
		name := r.PathValue("name")
		if !in.Force && !f.Contains(in.SHA, f.Head(name)) {
			send(w, http.StatusUnprocessableEntity, map[string]string{"message": "Update is not a fast forward"})
			return
		}
		f.SetHead(name, in.SHA)
		send(w, http.StatusOK, ref(name, in.SHA))
	})
	handle("GET git/commits/{sha}", func(w http.ResponseWriter, r *http.Request) {
		send(w, http.StatusOK, map[string]any{"sha": r.PathValue("sha"), "tree": map[string]string{"sha": "tree-of-" + r.PathValue("sha")}})
	})
	handle("POST git/trees", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			BaseTree string `json:"base_tree"`
			Tree     []struct{ Path, Content string }
		}
		read(r, &in)
		sha, files := fmt.Sprintf("tree-%d", len(f.trees)), map[string][]byte{}
		for _, e := range in.Tree {
			files[e.Path] = []byte(e.Content)
		}
		f.trees[sha], f.base[sha] = files, strings.TrimPrefix(in.BaseTree, "tree-of-")
		send(w, http.StatusCreated, map[string]string{"sha": sha})
	})
	handle("POST git/commits", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Message, Tree string
			Parents       []string
		}
		read(r, &in)
		require.Equal(t, []string{f.base[in.Tree]}, in.Parents, "the files are those of the parent and the changes")
		send(w, http.StatusCreated, map[string]string{"sha": f.AddCommit(in.Parents[0], in.Message, f.trees[in.Tree]).SHA})
	})
	handle("GET pulls", func(w http.ResponseWriter, r *http.Request) {
		q, found := r.URL.Query(), []*fakePull{}
		for i := range f.pulls {
			pr := f.view(f.pulls[len(f.pulls)-1-i])
			if "acme:"+pr.Head.Ref == q.Get("head") && (q.Get("base") == "" || q.Get("base") == pr.Base.Ref) &&
				(q.Get("state") == "all" || pr.State == "open") {
				found = append(found, pr)
			}
		}
		send(w, http.StatusOK, found)
	})
	handle("POST pulls", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Title, Body, Head, Base string }
		read(r, &in)
		for _, pr := range f.pulls {
			if pr.State == "open" && pr.Head.Ref == in.Head && pr.Base.Ref == in.Base {
				send(w, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed", "errors": []map[string]string{
					{"resource": "PullRequest", "code": "custom", "message": "A pull request already exists for acme:" + in.Head + "."}}})
				return
			}
		}
		number := len(f.pulls) + 1
		pr := &fakePull{Number: number, State: "open", Title: in.Title, Body: in.Body, Labels: []map[string]string{},
			HTMLURL: fmt.Sprintf("https://github.example/acme/gitops/pull/%d", number), Head: fakeRef{Ref: in.Head}, Base: fakeRef{Ref: in.Base}}
		pr.CreatedAt = time.Now()
		f.pulls = append(f.pulls, pr)
		send(w, http.StatusCreated, f.view(pr))
	})
	handle("GET pulls/{number}", func(w http.ResponseWriter, r *http.Request) {
		if n, _ := strconv.Atoi(r.PathValue("number")); n > 0 && n <= len(f.pulls) {
			send(w, http.StatusOK, f.view(f.pulls[n-1]))
			return
		}
		notFound(w)
	})
	handle("PATCH pulls/{number}", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.PathValue("number"))
		read(r, f.pulls[n-1])
		send(w, http.StatusOK, f.view(f.pulls[n-1]))
	})
	handle("POST issues/{number}/comments", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.PathValue("number"))
		var in struct{ Body string }
		read(r, &in)
		f.comments[n] = append(f.comments[n], in.Body)
		send(w, http.StatusCreated, map[string]any{"id": 1, "body": in.Body})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the fake GitHub does not know %s %s", r.Method, r.URL)
		notFound(w)
	})
	return mux
}

func (f *fakeGitHub) view(pr *fakePull) *fakePull {
	pr.Head.SHA = f.Head(pr.Head.Ref)
	return pr
}

func (f *fakeGitHub) push(t *testing.T, branch string, files map[string]string) {
	t.Helper()
	content := map[string][]byte{}
	for path, text := range files {
		content[path] = []byte(text)
	}
	from := branch
	if f.Head(branch) == "" {
		from = "main"
	}
	f.SetHead(branch, f.AddCommit(from, "by somebody else", content).SHA)
}

func (f *fakeGitHub) close(_ *testing.T, number int, labels ...string) {
	pr := f.pulls[number-1]
	pr.State = "closed"
	for _, l := range labels {
		pr.Labels = append(pr.Labels, map[string]string{"name": l})
	}
}

func (f *fakeGitHub) merge(_ *testing.T, number int) string {
	pr, now := f.pulls[number-1], time.Now()
	pr.MergeCommitSHA = f.Merge(pr.Base.Ref, pr.Head.Ref, f.Head(pr.Head.Ref))
	pr.State, pr.Merged, pr.MergedAt = "closed", true, &now
	return pr.MergeCommitSHA
}

// TestSuite runs the tests all providers share. Every request comes from this
// test, one after the other.
func TestSuite(t *testing.T) {
	f := &fakeGitHub{Repo: providertest.NewRepo("main", providertest.Files()), trees: map[string]map[string][]byte{}, base: map[string]string{}, comments: map[int][]string{}}
	server := httptest.NewServer(f.handler(t))
	defer server.Close()
	p, err := New(Config{Token: "test-token", BaseURL: server.URL})
	require.NoError(t, err)
	providertest.Run(t, &providertest.Env{
		Provider: p, Repository: "acme/gitops", Base: "main", Label: "sartor-ignore",
		Branch: func(name string) string { return "sartor/" + name },
		Push:   f.push, Close: f.close, Merge: f.merge,
		DeleteBranch: func(_ *testing.T, branch string) { f.DeleteBranch(branch) },
		Comments:     func(_ *testing.T, number int) []string { return f.comments[number] },
	})
}
