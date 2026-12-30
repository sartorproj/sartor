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

// Package providertest holds what the tests of Git providers share: a small
// Git repository for fake servers, and one suite for the behaviour every
// provider must have.
package providertest

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"maps"
	"slices"
	"sync"
)

// Commit is a commit of a Repo with the files it holds.
type Commit struct {
	SHA     string
	Message string
	Parents []string
	Files   map[string][]byte
}

// Repo is a Git repository in memory. It is safe for concurrent use.
type Repo struct {
	mu       sync.Mutex
	commits  map[string]*Commit
	branches map[string]string
}

// NewRepo returns a repository whose branch holds files.
func NewRepo(branch string, files map[string]string) *Repo {
	r := &Repo{commits: map[string]*Commit{}, branches: map[string]string{}}
	content := map[string][]byte{}
	for path, text := range files {
		content[path] = []byte(text)
	}
	r.branches[branch] = r.add("initial", content)
	return r
}

func (r *Repo) add(message string, files map[string][]byte, parents ...string) string {
	sha := fmt.Sprintf("%x", sha1.Sum(fmt.Appendf(nil, "%d %s", len(r.commits), message)))
	r.commits[sha] = &Commit{SHA: sha, Message: message, Parents: parents, Files: files}
	return sha
}

// Head returns the last commit of a branch, or "" without the branch.
func (r *Repo) Head(branch string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.branches[branch]
}

// Commit returns the commit a branch or SHA points to, or nil.
func (r *Repo) Commit(ref string) *Commit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.commit(ref)
}

func (r *Repo) commit(ref string) *Commit {
	if sha, ok := r.branches[ref]; ok {
		ref = sha
	}
	return r.commits[ref]
}

// AddCommit adds a commit with files changed on top of parent. No branch
// points to it yet. It returns nil without the parent.
func (r *Repo) AddCommit(parent, message string, files map[string][]byte) *Commit {
	r.mu.Lock()
	defer r.mu.Unlock()
	from := r.commit(parent)
	if from == nil {
		return nil
	}
	all := maps.Clone(from.Files)
	maps.Copy(all, files)
	return r.commits[r.add(message, all, from.SHA)]
}

// SetHead creates or moves a branch.
func (r *Repo) SetHead(branch, sha string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.branches[branch] = sha
}

// DeleteBranch removes a branch.
func (r *Repo) DeleteBranch(branch string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.branches, branch)
}

// Contains reports whether ancestor is sha or one of the commits before it.
func (r *Repo) Contains(sha, ancestor string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.history(sha), ancestor)
}

// history lists sha and all commits before it, nearest first.
func (r *Repo) history(sha string) []string {
	out := []string{sha}
	for i := 0; i < len(out); i++ {
		c := r.commits[out[i]]
		if c == nil {
			continue
		}
		for _, p := range c.Parents {
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// Merge adds the changes head has since it left base to base, as one commit
// with the given parents besides the head of base, and returns its SHA.
func (r *Repo) Merge(base, head string, parents ...string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	to, from := r.commit(base), r.commit(head)
	before := map[string][]byte{}
	ours := r.history(to.SHA)
	for _, sha := range r.history(from.SHA) {
		if slices.Contains(ours, sha) {
			before = r.commits[sha].Files
			break
		}
	}
	files := maps.Clone(to.Files)
	for path, content := range from.Files {
		if old, ok := before[path]; !ok || !bytes.Equal(old, content) {
			files[path] = content
		}
	}
	r.branches[base] = r.add("merge", files, append([]string{to.SHA}, parents...)...)
	return r.branches[base]
}
