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

package writer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sartorproj/sartor/internal/gitops/provider"
)

func TestGeneratePRDescription_ThrottlingWarning(t *testing.T) {
	assert.NotContains(t, GeneratePRDescriptionDetailed(nil, PRDescriptionOptions{}), "throttling")

	body := GeneratePRDescriptionDetailed(nil, PRDescriptionOptions{Undetected: []string{"api", "proxy"}})
	assert.Contains(t, body, "> [!WARNING]\n> **CPU throttling was not detected due to lack of signal** for containers `api`, `proxy`: ")
	assert.Equal(t, GeneratePRDescriptionDetailed(nil, PRDescriptionOptions{}), WithThrottlingWarning(body, nil, ""))
}

func TestWithThrottlingWarning(t *testing.T) {
	const top, bottom = "### Summary\n\nReviewed by a person\n\n", "### Changes\n\nmore\n"
	github := provider.WordingFor(provider.TypeGitHub)
	api, both := throttlingWarning([]string{"api"}, github), throttlingWarning([]string{"api", "proxy"}, github)
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
	tests := []struct {
		name, body string
		containers []string
		want       string
	}{
		{"nothing to warn about", top + bottom, nil, top + bottom},
		{"appears", top + bottom, []string{"api"}, top + api + bottom},
		{"stays", top + api + bottom, []string{"api"}, top + api + bottom},
		{"names another container", top + api + bottom, []string{"api", "proxy"}, top + both + bottom},
		{"disappears", top + both + bottom, nil, top + bottom},
		{"stays after an edit in the browser", crlf(top + api + bottom), []string{"api"}, crlf(top + api + bottom)},
		{"disappears after an edit in the browser", crlf(top + api + bottom), nil, crlf(top + bottom)},
		{"somebody removed the end", top + throttlingWarningStart + "\n" + bottom, []string{"api"}, top + api + bottom},
		{"another description", "Rewritten by a person", []string{"api"}, api + "Rewritten by a person"},
		{"at the end", top + strings.TrimSpace(api), nil, top},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := WithThrottlingWarning(tt.body, tt.containers, "")
			assert.Equal(t, tt.want, got)
			assert.Equal(t, got, WithThrottlingWarning(got, tt.containers, ""), "a second time changes nothing")
		})
	}
}

func TestGeneratePRDescription_GitLab(t *testing.T) {
	opts := PRDescriptionOptions{Undetected: []string{"api"}, Intent: "Balanced", TargetName: "api"}
	github := GeneratePRDescriptionDetailed(nil, opts)
	opts.Provider = provider.TypeGitLab
	gitlab := GeneratePRDescriptionDetailed(nil, opts)

	assert.Regexp(t, `(?i)merge request|\bMR\b`, gitlab)
	assert.NotRegexp(t, `(?i)pull request|\bPRs?\b`, gitlab)
	assert.NotRegexp(t, `(?i)merge request|\bMRs?\b`, github)
}

func TestGeneratePRDescriptionDetailed_GitOps(t *testing.T) {
	assert.NotContains(t, GeneratePRDescriptionDetailed(nil, PRDescriptionOptions{}), "[!WARNING]")
	assert.Contains(t, GeneratePRDescriptionDetailed(nil, PRDescriptionOptions{GitOps: []string{"It is suspended.", "Two tools apply it."}}),
		"> [!WARNING]\n> **A merge may not change the workload:**\n> - It is suspended.\n> - Two tools apply it.\n\n")
}

func TestWithGitValues(t *testing.T) {
	const top, bottom = "### Summary\n\n", "### Changes\n\nmore\n"
	assert.Equal(t, top+bottom, WithGitValues(top+bottom, nil, ""))
	lower, higher := GitValue{Text: "a limit", Lower: true}, GitValue{Text: "a request"}
	const list = "The tables compare with what is running, and these values are others in Git:\n"
	assert.Equal(t, top+"> [!NOTE]\n> **Git has other values than what is running.** "+list+"> - a request\n\n"+bottom,
		WithGitValues(top+bottom, []GitValue{higher}, ""))
	assert.Equal(t, "> [!WARNING]\n> **This merge request lowers values in Git.** "+list+"> - a request\n> - a limit\n\nsomething",
		WithGitValues("something", []GitValue{higher, lower}, provider.TypeGitLab))
}
