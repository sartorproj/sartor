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
package kargo

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const (
	cloned = `{uses: git-clone, config: {repoURL: "${{ vars.repo }}", checkout: [{branch: main, path: ./src}]}}` + "\n- "
	pushed = "\n- {uses: git-push, config: {path: ./src}}"
)

func read(t *testing.T, steps string) Findings {
	t.Helper()
	var list, vars any
	require.NoError(t, yaml.Unmarshal([]byte("- "+steps), &list), steps)
	require.NoError(t, yaml.Unmarshal([]byte(`[{name: repo, value: "https://me:secret@example.com/a/b.git"}, {name: env, value: "e/${{ ctx.stage }}"}]`), &vars))
	return Steps{Project: "shop", Stage: "test", Vars: []any{vars}, Steps: list}.Read()
}

func TestRead_Writes(t *testing.T) {
	to := func(branch, path string, overwrites bool) []Write {
		return []Write{{Repository: "https://example.com/a/b.git", Branch: branch, Path: path, Overwrites: overwrites}}
	}
	// merged is for a folder where other files stay, and key for a single setting.
	merged := func(branch, path string) []Write {
		w := to(branch, path, true)
		w[0].Merged = true
		return w
	}
	key := func(path, key string) []Write {
		w := to("main", path, true)
		w[0].Key = key
		return w
	}
	maybe := func(w []Write) []Write {
		w[0].Maybe = true
		return w
	}
	branchUnknown := func(w []Write) []Write {
		w[0].Branch, w[0].BranchUnknown = "", true
		return w
	}
	const copied = `{uses: copy, config: {outPath: ./src/a}}`
	pullRequest := func(more, repository, target string) string {
		return "\n- {uses: git-push, as: p, config: {path: ./src, generateTargetBranch: true}}\n- {uses: git-open-pr, " + more +
			`config: {repoURL: "` + repository + `", sourceBranch: "${{ outputs.p.branch }}", targetBranch: "` + target + `"}}`
	}
	unknown := func(path string) []Write {
		return []Write{{Repository: "https://example.com/a/b.git", Branch: "main", Path: path, Unknown: true}}
	}
	// elsewhere is for changes that come from outside of the steps.
	elsewhere := func(repository, branch string) []Write {
		return []Write{{Repository: repository, Branch: branch, BranchUnknown: branch == "", Unknown: true}}
	}
	const (
		again      = "\n- {uses: copy, config: {outPath: ./src/b}}"
		generated  = "\n- {uses: git-push, as: %s, config: {path: ./src, generateTargetBranch: true}}"
		opensOne   = "\n- " + `{uses: git-open-pr, as: open, config: {repoURL: "${{ vars.repo }}", sourceBranch: "%s", targetBranch: %s}}`
		inTask     = "\n- " + `{uses: git-open-pr, as: "t::open", vars: [{name: from, value: "${{ task.outputs.push.branch }}"}], config: {repoURL: "${{ vars.repo }}", sourceBranch: "${{ vars.from }}", targetBranch: main}}`
		mergesOne  = "\n- " + `{uses: git-merge-pr, config: {repoURL: "${{ vars.repo }}", prNumber: %s}}`
		ourAddress = "https://example.com/a/b.git"
	)
	two := cloned + copied + fmt.Sprintf(generated, "one") + again + fmt.Sprintf(generated, "step-two")
	many := strings.Repeat("x", maxText+1)
	for name, c := range map[string]struct {
		steps string
		want  []Write
	}{
		"image":                        {cloned + `{uses: kustomize-set-image, config: {path: "./src/${{ vars.env }}"}}` + pushed, to("main", "e/test", false)},
		"value":                        {cloned + `{uses: yaml-update, config: {path: src/values.yaml, updates: [{key: image.tag}]}}` + pushed, to("main", "values.yaml", false)},
		"resources":                    {cloned + `{uses: yaml-update, config: {path: src/values.yaml, updates: [{key: app.resources.limits.cpu}]}}` + pushed, key("values.yaml", "app.resources.limits.cpu")},
		"key from a step":              {cloned + `{uses: yaml-update, config: {path: src/values.yaml, updates: [{key: "${{ outputs.a.b }}"}]}}` + pushed, unknown("values.yaml")},
		"key of a variable":            {cloned + `{uses: yaml-update, vars: [{name: k, value: resources}], config: {path: src/values.yaml, updates: [{key: "a.${{ vars.k }}.limits"}]}}` + pushed, key("values.yaml", "a.resources.limits")},
		"custom step":                  {cloned + `{uses: something-new}` + pushed, unknown("")},
		"custom step that can push":    {cloned + `{uses: something-new, config: {path: ./src/a}}`, unknown("")},
		"custom step before the clone": {`{uses: something-new}` + "\n- " + cloned + `{uses: http, config: {}}` + pushed, nil},
		"merge into itself":            {cloned + `{uses: yaml-merge, config: {inFiles: [src/a.yaml, b.yaml], outFile: src/a.yaml}}` + pushed, unknown("a.yaml")},
		"merge into other":             {cloned + `{uses: yaml-merge, config: {inFiles: [src/a.yaml], outFile: src/b.yaml}}` + pushed, to("main", "b.yaml", true)},
		"rendered":                     {cloned + `{uses: helm-template, config: {path: chart, outPath: ./src/out/}}` + pushed, merged("main", "out")},
		"whole repository":             {cloned + `{uses: git-clear, config: {path: ./src}}` + pushed, to("main", RootPath, true)},
		"deleted":                      {cloned + `{uses: delete, config: {path: src/a}}` + pushed, to("main", "a", true)},
		"globs":                        {cloned + `{uses: delete, config: {pathsAreGlobs: true, paths: ["src/a/*.yaml"]}}` + pushed, to("main", "", false)},
		"path from a step":             {cloned + `{uses: copy, config: {outPath: "./src/${{ outputs.a.b }}/c"}}` + pushed, to("main", "", false)},
		"variable of a step": {
			cloned + `{uses: copy, vars: [{name: env, value: other}], config: {outPath: "./src/${{ vars.env }}"}}` + pushed, merged("main", "other"),
		},
		"other branch": {
			cloned + `{uses: copy, config: {outPath: ./src/a}}` + "\n- {uses: git-push, config: {path: ./src, targetBranch: \"env/${{ ctx.stage }}\"}}", merged("env/test", "a"),
		},
		"pull request": {
			cloned + `{uses: copy, config: {outPath: ./src/a}}` + "\n- {uses: git-push, as: p, config: {path: ./src, generateTargetBranch: true}}" +
				"\n- " + `{uses: git-open-pr, config: {repoURL: "${{ vars.repo }}", sourceBranch: "${{ outputs.p.branch }}", targetBranch: main}}`, merged("main", "a"),
		},
		"generated branch without a pull request": {
			cloned + `{uses: copy, config: {outPath: ./src/a}}` + "\n- {uses: git-push, config: {path: ./src, generateTargetBranch: true}}", nil,
		},
		"default branch":      {`{uses: git-clone, config: {repoURL: "${{ vars.repo }}", checkout: [{path: src}]}}` + "\n- {uses: copy, config: {outPath: src/a}}" + pushed, merged("", "a")},
		"not pushed":          {cloned + `{uses: copy, config: {outPath: ./src/a}}`, nil},
		"only a tag":          {cloned + `{uses: copy, config: {outPath: ./src/a}}` + "\n- {uses: git-push, config: {path: ./src, tag: v1}}", nil},
		"outside of the tree": {cloned + `{uses: copy, config: {outPath: ./srcs/a}}` + pushed, nil},
		"leaves the tree":     {cloned + `{uses: copy, config: {outPath: ./src/../a}}` + pushed, nil},
		"unknown repository":  {`{uses: git-clone, config: {repoURL: "${{ secret('a').url }}", checkout: [{path: src}]}}` + "\n- {uses: copy, config: {outPath: src/a}}" + pushed, nil},
		"wrong types":         {`{uses: git-clone, config: {repoURL: 1, checkout: {a: b}}}` + "\n- {uses: copy, config: {outPath: [1]}}\n- {uses: [a]}\n- text\n- {uses: git-push}", nil},
		"too long":            {cloned + `{uses: copy, config: {outPath: ./src/` + many + `}}` + pushed, to("main", "", false)},

		"several settings": {cloned + `{uses: yaml-update, config: {path: src/v.yaml, updates: [{key: image.tag}, {key: "${{ outputs.a }}"}, {key: a.resources.limits.cpu}]}}` + pushed,
			append(unknown("v.yaml"), key("v.yaml", "a.resources.limits.cpu")...)},
		"settings of another type":                       {cloned + `{uses: hcl-update, config: {path: src/a.tfvars, updates: x}}` + pushed, maybe(unknown("a.tfvars"))},
		"condition":                                      {cloned + `{uses: copy, if: "${{ false }}", config: {outPath: ./src/a}}` + pushed, maybe(merged("main", "a"))},
		"condition and unknown path":                     {cloned + `{uses: copy, if: "${{ false }}", config: {outPath: "./src/${{ outputs.a }}"}}` + pushed, maybe(to("main", "", false))},
		"no real condition":                              {cloned + `{uses: copy, if: "${{ success() }}", config: {outPath: ./src/a}}` + pushed, merged("main", "a")},
		"clone with a condition":                         {strings.Replace(cloned, "git-clone,", `git-clone, if: "${{ vars.x }}",`, 1) + copied + pushed, maybe(merged("main", "a"))},
		"push with a condition":                          {cloned + copied + "\n- {uses: git-push, if: \"${{ vars.x }}\", config: {path: src}}", maybe(merged("main", "a"))},
		"pushed again":                                   {cloned + copied + "\n- {uses: git-push, if: \"${{ vars.x }}\", config: {path: src}}" + pushed, append(maybe(merged("main", "a")), merged("main", "a")...)},
		"merge into itself with ./":                      {cloned + `{uses: yaml-merge, config: {inFiles: ["./src/${{ ctx.stage }}.yaml", b.yaml], outFile: src/test.yaml}}` + pushed, unknown("test.yaml")},
		"merge of what isn't known":                      {cloned + `{uses: yaml-merge, config: {inFiles: ["${{ outputs.a }}"], outFile: src/a.yaml}}` + pushed, unknown("a.yaml")},
		"pull request, other address":                    {cloned + copied + pullRequest("", "https://example.com/A/b/", "main"), merged("main", "a")},
		"pull request elsewhere":                         {cloned + copied + pullRequest("", "https://example.com/a/c", "main"), elsewhere("https://example.com/a/c", "main")},
		"pull request to a branch that isn't known":      {cloned + copied + pullRequest("", "${{ vars.repo }}", "${{ vars.missing ?? 'main' }}"), branchUnknown(merged("main", "a"))},
		"pull request for a repository that isn't known": {cloned + copied + pullRequest("", "${{ outputs.repo }}", "main"), merged("main", "a")},
		"pull request with a condition":                  {cloned + copied + pullRequest(`if: "${{ vars.x }}", `, "${{ vars.repo }}", "main"), maybe(merged("main", "a"))},
		"push to a branch that isn't known":              {cloned + copied + "\n- {uses: git-push, config: {path: src, targetBranch: \"${{ vars.missing ?? 'main' }}\"}}", branchUnknown(merged("main", "a"))},
		"push to a branch of the promotion":              {cloned + copied + "\n- {uses: git-push, config: {path: src, targetBranch: \"p/${{ ctx.promotion }}\"}}", nil},
		"push of a folder that isn't known":              {cloned + copied + "\n- {uses: git-push, config: {path: \"${{ outputs.a }}\"}}", unknown("")},
		"branch that isn't known":                        {`{uses: git-clone, config: {repoURL: "${{ vars[\"repo\"] }}", checkout: [{path: src, branch: "${{ outputs.a }}"}]}}` + "\n- " + copied + pushed, branchUnknown(merged("", "a"))},
		"commit":                                         {`{uses: git-clone, config: {repoURL: "${{ vars['repo'] }}", checkout: [{path: src, commit: abc}]}}` + "\n- " + copied + pushed, branchUnknown(merged("", "a"))},
		"two pull requests": {two + fmt.Sprintf(opensOne, "${{ outputs.one.branch }}", "main") + fmt.Sprintf(opensOne, "${{ outputs['step-two'].branch }}", "prod"),
			append(merged("main", "a"), merged("prod", "b")...)},
		"two pull requests for one push": {cloned + copied + fmt.Sprintf(generated, "one") + fmt.Sprintf(opensOne, "${{ outputs.one.branch }}", "main") + fmt.Sprintf(opensOne, "${{ outputs.one.branch }}", "prod"),
			append(merged("main", "a"), merged("prod", "a")...)},
		"push without a name":              {cloned + copied + "\n- {uses: git-push, config: {path: ./src, generateTargetBranch: true}}" + fmt.Sprintf(opensOne, "${{ outputs['step-3'].branch }}", "main"), merged("main", "a")},
		"pull request of a task":           {cloned + copied + fmt.Sprintf(generated, `"t::push"`) + inTask, merged("main", "a")},
		"push of another task":             {cloned + copied + fmt.Sprintf(generated, `"u::push"`) + inTask, elsewhere(ourAddress, "main")},
		"pull request from a named branch": {cloned + copied + "\n- {uses: git-push, config: {path: src, targetBranch: next}}" + fmt.Sprintf(opensOne, "next", "main"), append(merged("next", "a"), merged("main", "a")...)},
		"pull request of the promotion":    {cloned + copied + "\n- {uses: git-push, config: {path: src, targetBranch: \"p/${{ ctx.promotion }}\"}}" + fmt.Sprintf(opensOne, "p/${{ ctx.promotion }}", "main"), merged("main", "a")},
		"pull request from elsewhere":      {cloned + copied + fmt.Sprintf(generated, "one") + fmt.Sprintf(opensOne, "staging", "main"), elsewhere(ourAddress, "main")},
		"source that isn't known":          {cloned + copied + "\n- {uses: git-push, config: {path: src, targetBranch: \"${{ vars.a }}\"}}" + fmt.Sprintf(opensOne, "${{ vars.a }}", "main"), append(branchUnknown(merged("", "a")), elsewhere(ourAddress, "main")...)},
		"merge of its own pull request":    {cloned + copied + fmt.Sprintf(generated, "one") + fmt.Sprintf(opensOne, "${{ outputs.one.branch }}", "main") + fmt.Sprintf(mergesOne, `"${{ outputs.open.pr.id }}"`), merged("main", "a")},
		"merge of another pull request":    {strings.TrimPrefix(fmt.Sprintf(mergesOne, "7"), "\n- "), elsewhere(ourAddress, "")},
		"second clone with a condition": {cloned + strings.Replace(strings.Replace(cloned, "git-clone,", `git-clone, if: "${{ vars.x }}",`, 1), "main", "other", 1) + copied + pushed,
			append(unknown(""), maybe(merged("other", "a"))...)},
		"folder above the checkout": {cloned + `{uses: copy, config: {outPath: .}}` + pushed, unknown("")},
		"limits without resources":  {cloned + `{uses: yaml-update, config: {path: src/v.yaml, updates: [{key: web.compute.limits.cpu}]}}` + pushed, key("v.yaml", "web.compute.limits.cpu")},
		"steps that change no file": {cloned + `{uses: jira}` + "\n- {uses: kustomize-set-image, config: {path: src/a}}" + pushed + "\n- {uses: send-message}", to("main", "a", false)},
	} {
		assert.Equal(t, c.want, read(t, c.steps).Writes, name)
	}
}

func TestRead_Applications(t *testing.T) {
	f := read(t, `{uses: argocd-update, config: {apps: [{name: "a-${{ ctx.stage }}"}, {name: b, namespace: apps}, {name: "${{ outputs.x.y }}"}, {selector: {}}]}}
- {uses: argocd-wait, config: {apps: [{name: a-test}]}}
- {task: {name: more}}`)
	assert.Equal(t, []Application{{Name: "a-test"}, {Namespace: "apps", Name: "b"}}, f.Applications)
	assert.True(t, f.Tasks)
	assert.True(t, f.MoreApplications, "some have no known name")
	assert.True(t, f.Incomplete())
	for steps, more := range map[string]bool{
		`{uses: argocd-update, config: {apps: [{name: a}]}}`:                                      false,
		`{uses: argocd-update, config: {apps: [{name: a, namespace: "${{ outputs.a }}"}]}}`:       true,
		`{uses: argocd-update, if: "${{ ctx.stage == 'prod' }}", config: {apps: [{name: a}]}}`:    true,
		`{uses: argocd-update, if: "${{ always() }}", config: {apps: [{name: a, namespace: b}]}}`: false,
		`{uses: argocd-update, config: {apps: "${{ vars.apps }}"}}`:                               true,
	} {
		f := read(t, steps)
		assert.Equal(t, more, f.MoreApplications, steps)
		assert.Equal(t, !more, len(f.Applications) == 1, steps)
	}

	f.Applied(`[{"name": "a-test", "namespace": "argocd"}, {"name": "c", "namespace": "argocd"}, {"namespace": "argocd"}]`)
	assert.Equal(t, []Application{{Namespace: "apps", Name: "b"}, {Namespace: "argocd", Name: "a-test"}, {Namespace: "argocd", Name: "c"}}, f.Applications)
	f.Applied("no JSON")
	assert.Len(t, f.Applications, 3)

	// The last promotion can have had other steps than the stage has now.
	f = read(t, `{uses: argocd-update, config: {apps: [{name: a}]}}`)
	f.Applied(`[{"name": "a", "namespace": "argocd"}, {"name": "before", "namespace": "argocd"}]`)
	assert.Equal(t, []Application{{Namespace: "argocd", Name: "a"}}, f.Applications)
}

// Where something else can have changed, the findings say so.
func TestRead_Incomplete(t *testing.T) {
	const update = `{uses: argocd-update, config: {apps: [{name: web}]}}`
	for steps, want := range map[string]bool{
		update:                                 false,
		update + "\n- {uses: my-step}":         true,
		"{uses: my-step}\n- " + update:         true,
		update + "\n- {task: {name: a}}":       true,
		cloned + "{uses: git-commit}" + pushed: false,
		cloned + "{uses: copy, config: {outPath: src/a}}\n- {uses: git-push, config: {path: src, generateTargetBranch: true}}": true,
		cloned + "{uses: git-push, config: {path: src, generateTargetBranch: true}}":                                           false,
		cloned + "{uses: copy, config: {outPath: src/a}}\n- {uses: git-push, config: {path: src, tag: v1}}":                    true,
		"{uses: git-push, config: {path: src}}":              true,
		"{uses: http, config: {url: a}}":                     false,
		"{uses: http, config: {url: a, method: get}}":        false,
		"{uses: http, config: {url: a, method: POST}}":       true,
		`{uses: http, config: {url: a, method: "${{ x }}"}}`: true,
		"{uses: gha-dispatch-workflow}":                      true,
		"{uses: git-merge-pr, config: {prNumber: 1}}":        true,
		"{uses: git-wait-for-pr, config: {prNumber: 1}}":     false,
	} {
		f := read(t, steps)
		assert.Equal(t, want, f.Incomplete(), steps)
	}
}

// What isn't text or has another shape is left out, and nothing is without a limit.
func TestRead_Limits(t *testing.T) {
	assert.Equal(t, Findings{}, Steps{Steps: map[string]any{"a": 1}, Vars: []any{nil, "x"}}.Read())
	steps := make([]any, 0, 3*maxFindings)
	for i := range 3 * maxFindings {
		steps = append(steps, map[string]any{"uses": "argocd-update", "config": map[string]any{"apps": []any{map[string]any{"name": strings.Repeat("a", i+1)}}}})
	}
	f := Steps{Steps: steps}.Read()
	assert.Len(t, f.Applications, maxFindings)
	assert.True(t, f.MoreApplications)
}

// A branch that lost some writes says so, and the others don't.
func TestRead_ManyWrites(t *testing.T) {
	var b strings.Builder
	b.WriteString(cloned + `{uses: git-clone, config: {repoURL: "https://example.com/c", checkout: [{path: c}]}}` +
		"\n- {uses: copy, config: {outPath: c/a}}\n- {uses: git-push, config: {path: c}}\n- ")
	for i := range maxFindings {
		fmt.Fprintf(&b, "{uses: copy, config: {outPath: src/%d.yaml}}\n- ", i)
	}
	f := read(t, b.String()+strings.TrimPrefix(pushed, "\n- "))
	assert.True(t, f.MoreWrites)
	assert.LessOrEqual(t, len(f.Writes), maxFindings)
	assert.Equal(t, Write{Repository: "https://example.com/c", Path: "a", Overwrites: true, Merged: true}, f.Writes[0])
	assert.Equal(t, Write{Repository: "https://example.com/a/b.git", Branch: "main", Unknown: true}, f.Writes[len(f.Writes)-1])
	assert.NotContains(t, f.Writes, Write{Repository: "https://example.com/c", Unknown: true})
	before := f
	f.Compact()
	assert.Equal(t, before, f)

	f = Findings{}
	for i := range 2 * maxFindings {
		f.Writes = append(f.Writes, Write{Repository: "a", Branch: strings.Repeat("b", i+1), Path: "a"})
	}
	f.Compact()
	assert.Len(t, f.Writes, maxFindings)
}

func TestRead_MoreWrites(t *testing.T) {
	const clone = `{uses: git-clone, config: {repoURL: "%s", checkout: [{path: "%s"}]}}` + "\n- {uses: copy, config: {outPath: \"%s\"}}\n- {uses: git-push, config: {path: src}}"
	for _, c := range []struct {
		repository, folder, file string
		more                     bool
	}{
		{"https://example.com/a", "src", "src/a", false},
		{"https://example.com/a", "src", "elsewhere", false},
		{"${{ secret('a').url }}", "src", "src/a", true},
		{"${{ secret('a').url }}", "src", "elsewhere", false},
		{"https://example.com/a", "${{ outputs.a }}", "src/a", true},
		{"https://example.com/a", "src", "${{ outputs.a }}/a", true},
	} {
		f := read(t, fmt.Sprintf(clone, c.repository, c.folder, c.file))
		assert.Equal(t, c.more, f.MoreWrites, "%+v", c)
		assert.Equal(t, c.more, f.Incomplete(), "%+v", c)
	}
}
