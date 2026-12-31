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
// Package kargo is about the promotions of Kargo: what an agent sends of them, and
// which workloads they change. It never writes anything to Kargo.
package kargo

import (
	"encoding/json"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/sartorproj/sartor/internal/redact"
)

// What Kargo has in a cluster. A project is a namespace.
const (
	Group         = "kargo.akuity.io"
	KindStage     = "Stage"
	KindPromotion = "Promotion"

	// AnnotationArgoCD of a Stage has the Applications of its last promotion.
	AnnotationArgoCD = Group + "/argocd-context"
)

// RootPath is the path of a whole repository.
const RootPath = "."

// WaitsForPullRequest is what a promotion waits for until somebody merges.
const WaitsForPullRequest = "pullRequest"

const (
	// maxFindings limits the lists in Findings, and maxText their texts. Kargo limits
	// neither.
	maxFindings = 100
	maxText     = 500
)

// Findings are what an agent finds in the steps of a Stage or Promotion. The steps
// themselves stay in the cluster, because they can have anything in them.
type Findings struct {
	// Writes are the files and folders in Git that the steps change.
	Writes []Write `json:"writes,omitempty"`
	// Applications are those of Argo CD that the steps update.
	Applications []Application `json:"applications,omitempty"`
	// Tasks is true for a Stage whose steps are partly in a PromotionTask. Only its
	// promotions have all of them.
	Tasks bool `json:"tasks,omitempty"`
}

// Write is a file or folder in Git that Kargo changes.
type Write struct {
	// Repository has no credentials.
	Repository string `json:"repository"`
	// Branch is empty for the default one.
	Branch string `json:"branch,omitempty"`
	// Path is a file, a folder or RootPath, or empty when it isn't known.
	Path string `json:"path,omitempty"`
	// Overwrites is true if a change of resources there is lost: Kargo replaces the
	// files, or sets resources itself. Otherwise it changes other values of the newest
	// version, such as an image.
	Overwrites bool `json:"overwrites,omitempty"`
	// Unknown is true if Sartor can't tell what changes there, or whether anything does.
	Unknown bool `json:"unknown,omitempty"`
}

// Application is one of Argo CD.
type Application struct {
	// Namespace is empty for the one of Argo CD, or when it isn't known.
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// expression is one of those that can be evaluated without Kargo.
var expression = regexp.MustCompile(`\$\{\{\s*(vars|ctx)\.(\w+)\s*\}\}`)

const expressionStart = "${{"

// resolve replaces the expressions in a text. It returns false if some are left, which
// is so for everything that depends on earlier steps, on freight or on a Secret.
func resolve(v any, vars map[string]string) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	s = expression.ReplaceAllStringFunc(s, func(e string) string {
		m := expression.FindStringSubmatch(e)
		if v, ok := vars[m[1]+"."+m[2]]; ok {
			return v
		}
		return e
	})
	return s, !strings.Contains(s, expressionStart) && len(s) <= maxText
}

// define adds variables, which can use those before them.
func define(vars map[string]string, list any) {
	items, _ := list.([]any)
	for _, item := range items {
		item, _ := item.(map[string]any)
		name, _ := item["name"].(string)
		// One that can't be resolved must not leave another value behind.
		delete(vars, "vars."+name)
		if v, ok := resolve(item["value"], vars); ok {
			vars["vars."+name] = v
		}
	}
}

// Steps are those of a Stage or Promotion, as in its JSON.
type Steps struct {
	Project, Stage string
	// Vars are lists of variables. Later ones win.
	Vars []any
	// Steps are the steps.
	Steps any
}

// Read finds out what the steps do.
func (s Steps) Read() Findings {
	r := reader{trees: map[string]*tree{}}
	vars := map[string]string{"ctx.project": s.Project, "ctx.stage": s.Stage}
	for _, list := range s.Vars {
		define(vars, list)
	}
	steps, _ := s.Steps.([]any)
	for _, item := range steps {
		item, _ := item.(map[string]any)
		if item["task"] != nil {
			r.found.Tasks = true
			continue
		}
		uses, _ := item["uses"].(string)
		config, _ := item["config"].(map[string]any)
		r.vars = maps.Clone(vars)
		define(r.vars, item["vars"])
		r.step(uses, config)
	}
	for _, p := range r.pushed {
		if !p.private {
			r.found.add(p)
		}
	}
	// A step that Sartor doesn't know can also push. Sorted, for the same hash each time.
	for _, folder := range slices.Sorted(maps.Keys(r.trees)) {
		if t := r.trees[folder]; t.custom && len(t.writes) > 0 {
			r.found.add(push{tree: tree{repository: t.repository, branch: t.branch, writes: []Write{{Unknown: true}}}})
		}
	}
	r.found.Compact()
	return r.found
}

// tree is a branch that was checked out into a folder.
type tree struct {
	repository, branch string
	// writes are those that aren't pushed yet. They have only a path so far.
	writes []Write
	// custom is true if a step that Sartor doesn't know ran after the checkout.
	custom bool
}

// push is one to a branch, which a pull request can take to another one.
type push struct {
	tree
	// private is true for a branch that only this promotion uses.
	private bool
}

type reader struct {
	found  Findings
	vars   map[string]string
	trees  map[string]*tree
	pushed []push
}

func (r *reader) step(uses string, config map[string]any) {
	switch uses {
	case "git-clone":
		r.clone(config)
	case "kustomize-set-image", "helm-update-chart":
		r.write(config["path"], Write{})
	case "yaml-update", "json-update", "toml-update":
		r.write(config["path"], r.updates(config["updates"]))
	case "yaml-merge":
		// What the other files have wins, and only Kargo knows that.
		itself := contains(config["inFiles"], config["outFile"])
		r.write(config["outFile"], Write{Overwrites: !itself, Unknown: itself})
	case "copy", "helm-template", "kustomize-build", "http-download", "oci-download", "untar":
		r.write(config["outPath"], Write{Overwrites: true})
	case "file-write", "git-clear":
		r.write(config["path"], Write{Overwrites: true})
	case "delete":
		r.remove(config)
	case "git-push", "github-push":
		r.push(config)
	case "git-open-pr":
		r.pullRequest(config)
	case "argocd-update", "argocd-wait":
		r.applications(config)
	case "compose-output", "fail", "git-commit", "git-merge-pr", "git-tag", "git-wait-for-pr", "http", "json-parse",
		"oci-push", "set-freight-alias", "set-metadata", "tar", "toml-parse", "yaml-parse":
		// They change nothing in a file of a repository.
	default:
		for _, t := range r.trees {
			t.custom = true
			t.writes = append(t.writes, Write{Unknown: true})
		}
	}
}

func (r *reader) clone(config map[string]any) {
	address, ok := resolve(config["repoURL"], r.vars)
	repository := ""
	if ok {
		repository = redact.RepoURL(address)
	}
	checkouts, _ := config["checkout"].([]any)
	for _, c := range checkouts {
		c, _ := c.(map[string]any)
		folder, ok := resolve(c["path"], r.vars)
		if !ok {
			continue
		}
		branch, known := "", true
		if c["branch"] != nil {
			branch, known = resolve(c["branch"], r.vars)
		}
		// Another one in the same folder takes the place of the first.
		delete(r.trees, clean(folder))
		if repository != "" && known {
			r.trees[clean(folder)] = &tree{repository: repository, branch: branch}
		}
	}
}

// clean returns a path as it is in the folder that the steps work in.
func clean(p string) string { return strings.TrimPrefix(path.Clean("/"+p), "/") }

// treeOf returns the innermost tree with this path, and the path in it.
func (r *reader) treeOf(p string) (*tree, string) {
	for folder := clean(p); ; {
		if t := r.trees[folder]; t != nil {
			return t, path.Clean(strings.TrimPrefix(strings.TrimPrefix(clean(p), folder), "/"))
		}
		if folder == "" {
			return nil, ""
		}
		folder = folder[:max(strings.LastIndex(folder, "/"), 0)]
	}
}

// write adds what a step does with the file or folder.
func (r *reader) write(to any, w Write) {
	p, ok := resolve(to, r.vars)
	if !ok {
		// The tree can still be known, from what comes before the first expression.
		before, _, found := strings.Cut(p, expressionStart)
		if !found {
			return
		}
		if t, _ := r.treeOf(path.Dir(before + "x")); t != nil {
			t.writes = append(t.writes, Write{})
		}
		return
	}
	if t, in := r.treeOf(p); t != nil {
		w.Path = in
		t.writes = append(t.writes, w)
	}
}

func (r *reader) remove(config map[string]any) {
	list, _ := config["paths"].([]any)
	if config["path"] != nil {
		list = append(slices.Clone(list), config["path"])
	}
	for _, p := range list {
		if globs, _ := config["pathsAreGlobs"].(bool); globs {
			// Only Kargo knows what matches.
			s, _ := p.(string)
			if i := strings.IndexAny(s, `*?[{\`); i >= 0 {
				s = s[:i]
			}
			p = s + expressionStart
		}
		r.write(p, Write{Overwrites: true})
	}
}

func (r *reader) push(config map[string]any) {
	folder, ok := resolve(config["path"], r.vars)
	if !ok {
		return
	}
	t, _ := r.treeOf(folder)
	if t == nil || filled(config["tag"]) {
		return
	}
	p := push{tree: *t}
	t.writes = nil
	if generate, _ := config["generateTargetBranch"].(bool); generate {
		p.private = true
	} else if filled(config["targetBranch"]) {
		// A name that depends on the promotion is like a generated one.
		p.branch, ok = resolve(config["targetBranch"], r.vars)
		p.private = !ok
	}
	r.pushed = append(r.pushed, p)
}

// pullRequest finds the push that a pull request is for.
func (r *reader) pullRequest(config map[string]any) {
	address, ok := resolve(config["repoURL"], r.vars)
	target, known := resolve(config["targetBranch"], r.vars)
	if !ok || !known {
		return
	}
	repository := redact.RepoURL(address)
	source, named := resolve(config["sourceBranch"], r.vars)
	for i := len(r.pushed) - 1; i >= 0; i-- {
		// A source without a name is the output of a push, most likely the last.
		if p := &r.pushed[i]; p.repository == repository && (p.private || !named || p.branch == source) {
			p.branch, p.private = target, false
			return
		}
	}
}

func (r *reader) applications(config map[string]any) {
	apps, _ := config["apps"].([]any)
	for _, a := range apps {
		a, _ := a.(map[string]any)
		name, ok := resolve(a["name"], r.vars)
		if !ok || name == "" {
			continue // A selector of labels, or a name from an earlier step.
		}
		namespace, _ := resolve(a["namespace"], r.vars)
		if strings.Contains(namespace, expressionStart) {
			namespace = ""
		}
		r.found.Applications = append(r.found.Applications, Application{Namespace: namespace, Name: name})
	}
}

// add adds what was pushed.
func (f *Findings) add(p push) {
	for _, w := range p.writes {
		w.Repository, w.Branch = p.repository, p.branch
		f.Writes = append(f.Writes, w)
	}
	f.Writes = compact(f.Writes)
}

// Applied adds the Applications in the annotation of a Stage.
func (f *Findings) Applied(annotation string) {
	var list []Application
	if json.Unmarshal([]byte(annotation), &list) != nil {
		return
	}
	for _, a := range list {
		if a.Name != "" && len(a.Name)+len(a.Namespace) <= maxText {
			// The steps can leave out the namespace, which is known here.
			f.Applications = slices.DeleteFunc(f.Applications, func(b Application) bool { return b == Application{Name: a.Name} })
			f.Applications = append(f.Applications, a)
		}
	}
	f.Applications = compact(f.Applications)
}

// Compact removes what is there twice.
func (f *Findings) Compact() {
	f.Writes, f.Applications = compact(f.Writes), compact(f.Applications)
}

// compact removes what is there twice, and what is too much.
func compact[T comparable](list []T) []T {
	var out []T
	for _, v := range list {
		if len(out) < maxFindings && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func filled(v any) bool {
	s, ok := v.(string)
	return ok && s != ""
}

func contains(list, v any) bool {
	items, _ := list.([]any)
	s, ok := v.(string)
	return ok && slices.ContainsFunc(items, func(item any) bool { return item == s })
}

// updates tells whether one has a key such as "app.resources.limits.cpu".
func (r *reader) updates(list any) Write {
	items, ok := list.([]any)
	w := Write{Unknown: !ok}
	for _, u := range items {
		u, _ := u.(map[string]any)
		key, ok := resolve(u["key"], r.vars)
		if slices.Contains(strings.Split(key, "."), "resources") {
			return Write{Overwrites: true}
		}
		w.Unknown = w.Unknown || !ok
	}
	return w
}
