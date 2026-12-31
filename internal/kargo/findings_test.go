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
	unknown := func(path string) []Write {
		return []Write{{Repository: "https://example.com/a/b.git", Branch: "main", Path: path, Unknown: true}}
	}
	many := strings.Repeat("x", maxText+1)
	for name, c := range map[string]struct {
		steps string
		want  []Write
	}{
		"image":                        {cloned + `{uses: kustomize-set-image, config: {path: "./src/${{ vars.env }}"}}` + pushed, to("main", "e/test", false)},
		"value":                        {cloned + `{uses: yaml-update, config: {path: src/values.yaml, updates: [{key: image.tag}]}}` + pushed, to("main", "values.yaml", false)},
		"resources":                    {cloned + `{uses: yaml-update, config: {path: src/values.yaml, updates: [{key: app.resources.limits.cpu}]}}` + pushed, to("main", "values.yaml", true)},
		"key from a step":              {cloned + `{uses: yaml-update, config: {path: src/values.yaml, updates: [{key: "${{ outputs.a.b }}"}]}}` + pushed, unknown("values.yaml")},
		"key of a variable":            {cloned + `{uses: yaml-update, vars: [{name: k, value: resources}], config: {path: src/values.yaml, updates: [{key: "a.${{ vars.k }}.limits"}]}}` + pushed, to("main", "values.yaml", true)},
		"custom step":                  {cloned + `{uses: something-new}` + pushed, unknown("")},
		"custom step that can push":    {cloned + `{uses: something-new, config: {path: ./src/a}}`, unknown("")},
		"custom step before the clone": {`{uses: something-new}` + "\n- " + cloned + `{uses: http, config: {}}` + pushed, nil},
		"merge into itself":            {cloned + `{uses: yaml-merge, config: {inFiles: [src/a.yaml, b.yaml], outFile: src/a.yaml}}` + pushed, unknown("a.yaml")},
		"merge into other":             {cloned + `{uses: yaml-merge, config: {inFiles: [src/a.yaml], outFile: src/b.yaml}}` + pushed, to("main", "b.yaml", true)},
		"rendered":                     {cloned + `{uses: helm-template, config: {path: chart, outPath: ./src/out/}}` + pushed, to("main", "out", true)},
		"whole repository":             {cloned + `{uses: git-clear, config: {path: ./src}}` + pushed, to("main", RootPath, true)},
		"deleted":                      {cloned + `{uses: delete, config: {path: src/a}}` + pushed, to("main", "a", true)},
		"globs":                        {cloned + `{uses: delete, config: {pathsAreGlobs: true, paths: ["src/a/*.yaml"]}}` + pushed, to("main", "", false)},
		"path from a step":             {cloned + `{uses: copy, config: {outPath: "./src/${{ outputs.a.b }}/c"}}` + pushed, to("main", "", false)},
		"variable of a step": {
			cloned + `{uses: copy, vars: [{name: env, value: other}], config: {outPath: "./src/${{ vars.env }}"}}` + pushed, to("main", "other", true),
		},
		"other branch": {
			cloned + `{uses: copy, config: {outPath: ./src/a}}` + "\n- {uses: git-push, config: {path: ./src, targetBranch: \"env/${{ ctx.stage }}\"}}", to("env/test", "a", true),
		},
		"pull request": {
			cloned + `{uses: copy, config: {outPath: ./src/a}}` + "\n- {uses: git-push, as: p, config: {path: ./src, generateTargetBranch: true}}" +
				"\n- " + `{uses: git-open-pr, config: {repoURL: "${{ vars.repo }}", sourceBranch: "${{ outputs.p.branch }}", targetBranch: main}}`, to("main", "a", true),
		},
		"generated branch without a pull request": {
			cloned + `{uses: copy, config: {outPath: ./src/a}}` + "\n- {uses: git-push, config: {path: ./src, generateTargetBranch: true}}", nil,
		},
		"default branch":      {`{uses: git-clone, config: {repoURL: "${{ vars.repo }}", checkout: [{path: src}]}}` + "\n- {uses: copy, config: {outPath: src/a}}" + pushed, to("", "a", true)},
		"not pushed":          {cloned + `{uses: copy, config: {outPath: ./src/a}}`, nil},
		"only a tag":          {cloned + `{uses: copy, config: {outPath: ./src/a}}` + "\n- {uses: git-push, config: {path: ./src, tag: v1}}", nil},
		"outside of the tree": {cloned + `{uses: copy, config: {outPath: ./srcs/a}}` + pushed, nil},
		"leaves the tree":     {cloned + `{uses: copy, config: {outPath: ./src/../a}}` + pushed, nil},
		"unknown repository":  {`{uses: git-clone, config: {repoURL: "${{ secret('a').url }}", checkout: [{path: src}]}}` + "\n- {uses: copy, config: {outPath: src/a}}" + pushed, nil},
		"wrong types":         {`{uses: git-clone, config: {repoURL: 1, checkout: {a: b}}}` + "\n- {uses: copy, config: {outPath: [1]}}\n- {uses: [a]}\n- text\n- {uses: git-push}", nil},
		"too long":            {cloned + `{uses: copy, config: {outPath: ./src/` + many + `}}` + pushed, nil},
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

	f.Applied(`[{"name": "a-test", "namespace": "argocd"}, {"name": "c", "namespace": "argocd"}, {"namespace": "argocd"}]`)
	assert.Equal(t, []Application{{Namespace: "apps", Name: "b"}, {Namespace: "argocd", Name: "a-test"}, {Namespace: "argocd", Name: "c"}}, f.Applications)
	f.Applied("no JSON")
	assert.Len(t, f.Applications, 3)
}

// What isn't text or has another shape is left out, and nothing is without a limit.
func TestRead_Limits(t *testing.T) {
	assert.Equal(t, Findings{}, Steps{Steps: map[string]any{"a": 1}, Vars: []any{nil, "x"}}.Read())
	steps := make([]any, 0, 3*maxFindings)
	for i := range 3 * maxFindings {
		steps = append(steps, map[string]any{"uses": "argocd-update", "config": map[string]any{"apps": []any{map[string]any{"name": strings.Repeat("a", i+1)}}}})
	}
	assert.Len(t, Steps{Steps: steps}.Read().Applications, maxFindings)
}
