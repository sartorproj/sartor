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
	"fmt"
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
	// LabelShard of a Promotion is the shard of its Stage.
	LabelShard = Group + "/shard"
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
	// promotions have all of them, as they were then.
	Tasks bool `json:"tasks,omitempty"`
	// Shard is true if a controller of Kargo for a part of the stages runs the steps. It
	// can be in another cluster and use another Argo CD, and nothing tells which.
	Shard bool `json:"shard,omitempty"`
	// MoreWrites and MoreApplications are true if some can be missing, because there are
	// too many or because only Kargo knows which ones they are.
	MoreWrites       bool `json:"moreWrites,omitempty"`
	MoreApplications bool `json:"moreApplications,omitempty"`
}

// Incomplete tells whether the steps can change more than what is in f.
func (f *Findings) Incomplete() bool {
	return f.Tasks || f.MoreWrites || f.MoreApplications || slices.ContainsFunc(f.Writes, func(w Write) bool { return w.Path == "" || w.BranchUnknown })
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
	// Key is the setting that is overwritten and can be one of resources, such as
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
	// output is the name of the branch that an earlier step has pushed to.
	output = regexp.MustCompile(`\$\{\{\s*(task\.)?outputs(?:\.(\w+)|\[\s*(?:'([^'\\]+)'|"([^"\\]+)")\s*\])\.branch\s*\}\}`)
	// always is a condition that is met unless the promotion fails before.
	always = regexp.MustCompile(`^\s*\$\{\{\s*(always|success)\(\)\s*\}\}\s*$`)
	// ofPromotion is in what is different for each promotion.
	ofPromotion = regexp.MustCompile(`\bctx(\.promotion\b|\[\s*['"]promotion['"])`)
	// ofVariable is in what can be different in another step.
	ofVariable = regexp.MustCompile(`\b(vars|task)\b`)
)

const expressionStart = "${{"

// taskSeparator is between the name of a task and that of a step in it.
const taskSeparator = "::"

// expand replaces the expressions in a text that can be evaluated. It returns false for
// what isn't text or is too long.
func expand(v any, vars map[string]string) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	s = expression.ReplaceAllStringFunc(s, func(e string) string {
		m := expression.FindStringSubmatch(e)
		return value(vars, m[1]+"."+m[2]+m[3]+m[4], e)
	})
	s = output.ReplaceAllStringFunc(s, func(e string) string {
		m := output.FindStringSubmatch(e)
		if m[1] != "" {
			m[1] = vars["task"]
		}
		return value(vars, "outputs."+m[1]+m[2]+m[3]+m[4], e)
	})
	return s, len(s) <= maxText
}

func value(vars map[string]string, name, otherwise string) string {
	if v, ok := vars[name]; ok {
		return v
	}
	return otherwise
}

// resolve is expand for a text that has to be known. It returns false if expressions are
// left, which is so for everything that depends on earlier steps, on freight or on a Secret.
func resolve(v any, vars map[string]string) (string, bool) {
	s, ok := expand(v, vars)
	return s, ok && !strings.Contains(s, expressionStart)
}

// define adds variables, which can use those before them.
func define(vars map[string]string, list any) {
	items, _ := list.([]any)
	for _, item := range items {
		item, _ := item.(map[string]any)
		name, _ := item["name"].(string)
		// One without a usable value must not leave another one behind.
		delete(vars, "vars."+name)
		if v, ok := expand(item["value"], vars); ok {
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
	for i, item := range steps {
		item, _ := item.(map[string]any)
		if item["task"] != nil {
			r.found.Tasks = true
			continue
		}
		uses, _ := item["uses"].(string)
		config, _ := item["config"].(map[string]any)
		condition, _ := item["if"].(string)
		r.maybe = item["if"] != nil && condition != "" && !always.MatchString(condition)
		r.name, _ = item["as"].(string)
		if r.name == "" {
			r.name = fmt.Sprintf("step-%d", i+1) // As Kargo does.
		}
		r.vars = maps.Clone(vars)
		if task, _, ok := strings.Cut(r.name, taskSeparator); ok {
			r.vars["task"] = task + taskSeparator
		}
		define(r.vars, item["vars"])
		if branch := r.step(uses, config); branch != "" {
			vars["outputs."+r.name] = branch
		}
	}
	for _, p := range r.pushed {
		if p.private {
			// Without a pull request in the steps, somebody else decides what happens to it.
			r.found.MoreWrites = r.found.MoreWrites || len(p.writes) > 0
			continue
		}
		r.found.add(p)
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
	// source is the name of the branch, which can have expressions in it.
	source string
	// private is true for a branch that only this promotion uses.
	private bool
}

type reader struct {
	found  Findings
	vars   map[string]string
	trees  map[string]*tree
	pushed []push
	// name is that of the step.
	name string
	// opened are the steps that open a pull request.
	opened []string
	// maybe is true for a step that only runs under a condition.
	maybe bool
}

// step notes what a step does. It returns the name of the branch that it pushes to.
func (r *reader) step(uses string, config map[string]any) string {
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
		return r.push(config)
	case "git-open-pr":
		r.pullRequest(config)
	case "git-merge-pr":
		r.merge(config)
	case "http":
		// Something behind an address can change anything.
		if method, ok := resolve(config["method"], r.vars); config["method"] != nil && (!ok || !slices.Contains([]string{"", "GET", "HEAD"}, strings.ToUpper(method))) {
			r.found.MoreWrites = true
		}
	case "gha-dispatch-workflow":
		r.found.MoreWrites = true // The same for a workflow.
	case "argocd-update", "argocd-wait":
		r.applications(config)
	case "compose-output", "fail", "get-user-input", "gh-create-issue", "gh-issue-add-comment", "gh-issue-delete-comment",
		"gh-issue-update-comment", "gh-search-issues", "gh-update-issue", "gh-wait-for-issue-state",
		"gha-wait-for-workflow", "git-commit", "git-tag", "git-wait-for-pr", "jfrog-evidence", "jira",
		"json-parse", "oci-push", "record-audit-event", "send-message", "set-freight-alias", "set-metadata", "snow-create",
		"snow-delete", "snow-query-records", "snow-update", "snow-wait-for-condition", "tar", "toml-parse", "wait-for-approval",
		"yaml-parse":
		// They change nothing in a file of a repository.
	default:
		r.unknown()
	}
	return ""
}

// unknown notes that anything can have changed, in what is checked out and elsewhere.
func (r *reader) unknown() {
	r.found.MoreWrites = true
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
		// Another one in the same folder takes the place of the first, if it runs.
		if t := r.trees[clean(folder)]; t != nil && r.maybe {
			r.found.add(push{tree: tree{repository: t.repository, branch: t.branch, branchUnknown: t.branchUnknown, writes: []Write{{Unknown: true}}}})
		}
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
	w.Maybe = w.Maybe || r.maybe
	p, ok := resolve(to, r.vars)
	if !ok {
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
		return
	}
	// In a folder above a checkout, it can change what is in there.
	above := strings.TrimSuffix(clean(p)+"/", "/") + "/"
	for folder, t := range r.trees {
		if above == "/" || strings.HasPrefix(folder, above) {
			t.writes = append(t.writes, Write{Unknown: true, Maybe: r.maybe})
		}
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

func (r *reader) push(config map[string]any) string {
	folder, ok := resolve(config["path"], r.vars)
	if !ok {
		r.unknown()
		return ""
	}
	t, _ := r.treeOf(folder)
	if t == nil || filled(config["tag"]) {
		// Sartor doesn't know the checkout, or who uses the tag.
		r.found.MoreWrites = r.found.MoreWrites || t == nil || len(t.writes) > 0
		return ""
	}
	p := push{tree: *t, source: t.branch}
	p.maybe = p.maybe || r.maybe
	if !r.maybe {
		t.writes = nil // Otherwise a later push can have them too.
	}
	if generate, _ := config["generateTargetBranch"].(bool); generate {
		p.private, p.source = true, expressionStart+" generated by "+r.name+" }}"
	} else if filled(config["targetBranch"]) {
		p.target(resolve(config["targetBranch"], r.vars))
		p.source, _ = expand(config["targetBranch"], r.vars)
		// A name that depends on the promotion is like a generated one.
		p.private = p.branchUnknown && ofPromotion.MatchString(p.source)
	}
	r.pushed = append(r.pushed, p)
	return p.source
}

// target sets the branch that gets the changes.
func (p *push) target(branch string, known bool) {
	if !known {
		branch = ""
	}
	p.branch, p.branchUnknown = branch, !known
}

// pullRequest finds the pushes that a pull request is for.
func (r *reader) pullRequest(config map[string]any) {
	address, ok := resolve(config["repoURL"], r.vars)
	repository := sameForm(redact.RepoURL(address))
	source, _ := expand(config["sourceBranch"], r.vars)
	found := false
	for i, p := range r.pushed {
		if ok && p.repository != "" && sameForm(p.repository) != repository || p.source == "" || p.source != source || ofVariable.MatchString(source) {
			continue
		}
		found = true
		p.target(resolve(config["targetBranch"], r.vars))
		p.private, p.maybe = false, p.maybe || r.maybe
		if r.pushed[i].private && !r.maybe {
			r.pushed[i] = p
		} else {
			// The branch itself also has the changes, or another pull request.
			r.pushed = append(r.pushed, p)
		}
	}
	r.opened = append(r.opened, strings.TrimPrefix(r.name, r.vars["task"]))
	if !found {
		r.elsewhere(config, config["targetBranch"])
	}
}

// merge is for a pull request, which is known if the steps have opened it.
func (r *reader) merge(config map[string]any) {
	number, _ := expand(config["prNumber"], r.vars)
	if !slices.ContainsFunc(r.opened, func(step string) bool { return ofOutput(number, step) }) {
		r.elsewhere(config, expressionStart)
	}
}

// ofOutput tells whether a text is an output of the step.
func ofOutput(s, step string) bool {
	_, rest, ok := strings.Cut(s, "outputs")
	return ok && strings.HasPrefix(s, expressionStart) && (strings.HasPrefix(rest, "."+step+".") || strings.HasPrefix(rest, "['"+step+"']") || strings.HasPrefix(rest, `["`+step+`"]`))
}

// elsewhere notes that a branch gets changes that aren't in the steps.
func (r *reader) elsewhere(config map[string]any, branch any) {
	p := push{tree: tree{writes: []Write{{Unknown: true}}, maybe: r.maybe}}
	if address, ok := resolve(config["repoURL"], r.vars); ok {
		p.repository = redact.RepoURL(address)
	}
	p.target(resolve(branch, r.vars))
	r.pushed = append(r.pushed, p)
}

// sameForm returns the same text for addresses of one repository that differ only in
// letter case and in how they end.
func sameForm(repository string) string {
	return strings.TrimSuffix(strings.TrimRight(strings.ToLower(repository), "/"), ".git")
}

func (r *reader) applications(config map[string]any) {
	apps, _ := config["apps"].([]any)
	r.found.MoreApplications = r.found.MoreApplications || len(apps) == 0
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

// Applied adds the Applications in the annotation of a Stage. They are those of its last
// promotion, so they only count where the steps of today don't tell all.
func (f *Findings) Applied(annotation string) {
	var list []Application
	if json.Unmarshal([]byte(annotation), &list) != nil {
		return
	}
	for _, a := range list {
		if a.Name == "" || len(a.Name)+len(a.Namespace) > maxText {
			continue
		}
		// The steps can leave out the namespace, which is known here.
		before := len(f.Applications)
		f.Applications = slices.DeleteFunc(f.Applications, func(b Application) bool { return b == Application{Name: a.Name} })
		if len(f.Applications) < before || f.MoreApplications || f.Tasks {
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
		return []Write{{Unknown: true, Maybe: true}}
	}
	out := []Write{{}}
	for _, u := range items {
		u, _ := u.(map[string]any)
		if key, ok := resolve(u["key"], r.vars); !ok {
			out = append(out, Write{Unknown: true})
		} else if slices.ContainsFunc(strings.Split(key, "."), func(part string) bool { return slices.Contains([]string{"resources", "limits", "requests"}, part) }) {
			out = append(out, Write{Overwrites: true, Key: key})
		}
	}
	if len(out) > 1 {
		out = out[1:]
	}
	return out
}
