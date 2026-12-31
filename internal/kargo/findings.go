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
	// MoreWrites and MoreApplications are true if some are missing, because there are too
	// many or because only Kargo knows which ones they are.
	MoreWrites       bool `json:"moreWrites,omitempty"`
	MoreApplications bool `json:"moreApplications,omitempty"`
}

// Incomplete tells whether the steps can change more than what is in f.
func (f *Findings) Incomplete() bool {
	return f.MoreWrites || f.MoreApplications || slices.ContainsFunc(f.Writes, func(w Write) bool { return w.Path == "" || w.BranchUnknown })
}

// Write is a file or folder in Git that Kargo changes.
type Write struct {
	// Repository has no credentials.
	Repository string `json:"repository"`
	// Branch is empty for the default one, and when BranchUnknown is true.
	Branch        string `json:"branch,omitempty"`
	BranchUnknown bool   `json:"branchUnknown,omitempty"`
	// Path is a file, a folder or RootPath, or empty when it isn't known.
	Path string `json:"path,omitempty"`
	// Overwrites is true if a change of resources there is lost: Kargo replaces the
	// files, or sets resources itself. Otherwise it changes other values of the newest
	// version, such as an image.
	Overwrites bool `json:"overwrites,omitempty"`
	// Key is the setting of resources that is overwritten, such as
	// "app.resources.limits.cpu", or empty for all that is in the file.
	Key string `json:"key,omitempty"`
	// Merged is true if files stay in a folder at Path that the step doesn't bring.
	Merged bool `json:"merged,omitempty"`
	// Maybe is true if a condition decides whether the step runs.
	Maybe bool `json:"maybe,omitempty"`
	// Unknown is true if Sartor can't tell what changes there, or whether anything does.
	Unknown bool `json:"unknown,omitempty"`
}

// Application is one of Argo CD.
type Application struct {
	// Namespace is empty for the one of Argo CD, or when it isn't known.
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

var (
	// expression is one of those that can be evaluated without Kargo.
	expression = regexp.MustCompile(`\$\{\{\s*(vars|ctx)(?:\.(\w+)|\[\s*(?:'([^'\\]+)'|"([^"\\]+)")\s*\])\s*\}\}`)
	// always is a condition that is met unless the promotion fails before.
	always = regexp.MustCompile(`^\s*\$\{\{\s*(always|success)\(\)\s*\}\}\s*$`)
	// ofPromotion is in what is different for each promotion.
	ofPromotion = regexp.MustCompile(`\bctx(\.promotion\b|\[\s*['"]promotion['"])`)
)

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
		if v, ok := vars[m[1]+"."+m[2]+m[3]+m[4]]; ok {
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
		condition, _ := item["if"].(string)
		r.maybe = item["if"] != nil && condition != "" && !always.MatchString(condition)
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
			p := push{tree: *t}
			p.writes = []Write{{Unknown: true}}
			r.found.add(p)
		}
	}
	r.found.Compact()
	return r.found
}

// tree is a branch that was checked out into a folder.
type tree struct {
	// repository is empty if it isn't known.
	repository, branch string
	branchUnknown      bool
	// writes are those that aren't pushed yet. They have only a path so far.
	writes []Write
	// custom is true if a step that Sartor doesn't know ran after the checkout.
	custom bool
	// maybe is true if a condition decides whether this happens.
	maybe bool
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
	// maybe is true for a step that only runs under a condition.
	maybe bool
}

func (r *reader) step(uses string, config map[string]any) {
	switch uses {
	case "git-clone":
		r.clone(config)
	case "kustomize-set-image", "helm-update-chart":
		r.write(config["path"], Write{})
	case "yaml-update", "json-update", "toml-update", "hcl-update":
		for _, w := range r.updates(config["updates"]) {
			r.write(config["path"], w)
		}
	case "yaml-merge":
		// What the other files have wins, and only Kargo knows that.
		itself := r.contains(config["inFiles"], config["outFile"])
		r.write(config["outFile"], Write{Overwrites: !itself, Unknown: itself})
	case "copy", "helm-template", "kustomize-build", "http-download", "oci-download", "untar":
		r.write(config["outPath"], Write{Overwrites: true, Merged: true})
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
	case "compose-output", "fail", "get-user-input", "gh-create-issue", "gh-issue-add-comment", "gh-issue-delete-comment",
		"gh-issue-update-comment", "gh-search-issues", "gh-update-issue", "gh-wait-for-issue-state", "gha-dispatch-workflow",
		"gha-wait-for-workflow", "git-commit", "git-merge-pr", "git-tag", "git-wait-for-pr", "http", "jfrog-evidence", "jira",
		"json-parse", "oci-push", "record-audit-event", "send-message", "set-freight-alias", "set-metadata", "snow-create",
		"snow-delete", "snow-query-records", "snow-update", "snow-wait-for-condition", "tar", "toml-parse", "wait-for-approval",
		"yaml-parse":
		// They change nothing in a file of a repository.
	default:
		r.unknown()
	}
}

// unknown notes that anything can have changed in what is checked out.
func (r *reader) unknown() {
	for _, t := range r.trees {
		t.custom = true
		t.writes = append(t.writes, Write{Unknown: true})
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
			r.found.MoreWrites = true
			continue
		}
		// What is at a tag or commit isn't on a branch.
		branch, known := "", !filled(c["tag"]) && !filled(c["commit"])
		if c["branch"] != nil {
			branch, known = resolve(c["branch"], r.vars)
		}
		if !known {
			branch = ""
		}
		// Another one in the same folder takes the place of the first.
		r.trees[clean(folder)] = &tree{repository: repository, branch: branch, branchUnknown: !known, maybe: r.maybe}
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
	w.Maybe = r.maybe
	p, ok := resolve(to, r.vars)
	if !ok && p != "" {
		// The tree can still be known, from what comes before the first expression.
		before, _, _ := strings.Cut(p, expressionStart)
		if t, _ := r.treeOf(path.Dir(before + "x")); t != nil {
			t.writes = append(t.writes, Write{Maybe: r.maybe})
		} else {
			r.found.MoreWrites = r.found.MoreWrites || len(r.trees) > 0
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
	if filled(config["tag"]) {
		return
	}
	folder, ok := resolve(config["path"], r.vars)
	if !ok {
		r.unknown()
		return
	}
	t, _ := r.treeOf(folder)
	if t == nil {
		return
	}
	p := push{tree: *t}
	p.maybe = p.maybe || r.maybe
	if !r.maybe {
		t.writes = nil // Otherwise a later push can have them too.
	}
	if generate, _ := config["generateTargetBranch"].(bool); generate {
		p.private = true
	} else if filled(config["targetBranch"]) {
		p.target(resolve(config["targetBranch"], r.vars))
		// A name that depends on the promotion is like a generated one.
		p.private = p.branchUnknown && ofPromotion.MatchString(config["targetBranch"].(string))
	}
	r.pushed = append(r.pushed, p)
}

// target sets the branch that gets the changes.
func (p *push) target(branch string, known bool) {
	if !known {
		branch = ""
	}
	p.branch, p.branchUnknown = branch, !known
}

// pullRequest finds the push that a pull request is for.
func (r *reader) pullRequest(config map[string]any) {
	address, ok := resolve(config["repoURL"], r.vars)
	repository := sameForm(redact.RepoURL(address))
	source, named := resolve(config["sourceBranch"], r.vars)
	for i := len(r.pushed) - 1; i >= 0; i-- {
		p := r.pushed[i]
		// A source without a name is the output of a push, most likely the last.
		if ok && p.repository != "" && sameForm(p.repository) != repository || !p.private && !p.branchUnknown && named && p.branch != source {
			continue
		}
		p.target(resolve(config["targetBranch"], r.vars))
		p.private = false
		if r.maybe {
			p.maybe = true
			r.pushed = append(r.pushed, p)
		} else {
			r.pushed[i] = p
		}
		return
	}
}

// sameForm returns the same text for addresses of one repository that differ only in
// letter case and in how they end.
func sameForm(repository string) string {
	return strings.TrimSuffix(strings.TrimRight(strings.ToLower(repository), "/"), ".git")
}

func (r *reader) applications(config map[string]any) {
	apps, _ := config["apps"].([]any)
	for _, a := range apps {
		a, _ := a.(map[string]any)
		name, ok := resolve(a["name"], r.vars)
		namespace, known := resolve(a["namespace"], r.vars)
		// It can also be a selector of labels, or a name from an earlier step.
		if !ok || name == "" || !known && a["namespace"] != nil || r.maybe {
			r.found.MoreApplications = true
			continue
		}
		r.found.Applications = append(r.found.Applications, Application{Namespace: namespace, Name: name})
	}
}

// add adds what was pushed.
func (f *Findings) add(p push) {
	if p.repository == "" {
		f.MoreWrites = f.MoreWrites || len(p.writes) > 0
		return
	}
	for _, w := range p.writes {
		w.Repository, w.Branch, w.BranchUnknown, w.Maybe = p.repository, p.branch, p.branchUnknown, w.Maybe || p.maybe
		f.Writes = append(f.Writes, w)
	}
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
	f.Compact()
}

// Compact removes what is there twice, and what is too much.
func (f *Findings) Compact() {
	f.Applications = unique(f.Applications)
	if len(f.Applications) > maxFindings {
		f.Applications, f.MoreApplications = f.Applications[:maxFindings], true
	}
	f.Writes = unique(f.Writes)
	if len(f.Writes) <= maxFindings {
		return
	}
	f.MoreWrites = true
	// The branches that lose some get a place at the end, which says so.
	branch := func(w Write) Write {
		return Write{Repository: w.Repository, Branch: w.Branch, BranchUnknown: w.BranchUnknown, Unknown: true}
	}
	branches := map[Write]bool{}
	for _, w := range f.Writes {
		branches[branch(w)] = true
	}
	keep := maxFindings - min(len(branches), maxFindings)
	var lost []Write
	for _, w := range f.Writes[keep:] {
		lost = append(lost, branch(w))
	}
	lost = unique(lost)
	f.Writes = append(f.Writes[:keep:keep], lost[:min(len(lost), maxFindings)]...)
}

func unique[T comparable](list []T) []T {
	var out []T
	seen := make(map[T]bool, len(list))
	for _, v := range list {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func filled(v any) bool {
	s, ok := v.(string)
	return ok && s != ""
}

// contains tells whether the file can be one of the list.
func (r *reader) contains(list, file any) bool {
	items, _ := list.([]any)
	s, _ := resolve(file, r.vars)
	return slices.ContainsFunc(items, func(item any) bool {
		p, ok := resolve(item, r.vars)
		return !ok || clean(p) == clean(s)
	})
}

// updates returns what changes in a file when these settings do.
func (r *reader) updates(list any) []Write {
	items, ok := list.([]any)
	if !ok {
		return []Write{{Unknown: true}}
	}
	out := []Write{{}}
	for _, u := range items {
		u, _ := u.(map[string]any)
		if key, ok := resolve(u["key"], r.vars); !ok {
			out = append(out, Write{Unknown: true})
		} else if slices.Contains(strings.Split(key, "."), "resources") {
			out = append(out, Write{Overwrites: true, Key: key})
		}
	}
	if len(out) > 1 {
		out = out[1:]
	}
	return out
}
