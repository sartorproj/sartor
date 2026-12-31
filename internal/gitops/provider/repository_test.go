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

package provider

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeRepository(t *testing.T) {
	const (
		ghe    = "https://github.example.com/api/v3"
		gitlab = "https://gitlab.example.com"
		prefix = "https://example.com/gitlab"
	)
	tests := []struct {
		name, typ, base, in string
		want                string
		wantErr             []string
	}{
		{name: "path", typ: TypeGitHub, in: "acme/gitops", want: "acme/gitops"},
		{name: "path with .git", typ: TypeGitHub, in: "acme/gitops.git", want: "acme/gitops"},
		{name: "dots in the repository name", typ: TypeGitHub, in: "acme/example.com", want: "acme/example.com"},
		{name: "surrounding spaces", typ: TypeGitHub, in: " acme/gitops ", want: "acme/gitops"},
		{name: "host without scheme", typ: TypeGitHub, in: "github.com/acme/gitops", want: "acme/gitops"},
		{name: "https", typ: TypeGitHub, in: "https://github.com/acme/gitops", want: "acme/gitops"},
		{name: "https .git", typ: TypeGitHub, in: "https://github.com/acme/gitops.git", want: "acme/gitops"},
		{name: "trailing slash", typ: TypeGitHub, in: "https://github.com/acme/gitops/", want: "acme/gitops"},
		{name: "http, www and upper case", typ: TypeGitHub, in: "http://www.GitHub.com/acme/gitops", want: "acme/gitops"},
		{name: "query", typ: TypeGitHub, in: "https://github.com/acme/gitops?tab=readme", want: "acme/gitops"},
		{name: "credentials in the URL", typ: TypeGitHub, in: "https://user:pass@github.com/acme/gitops", want: "acme/gitops"},
		{name: "credentials without scheme", typ: TypeGitHub, in: "user:pass@github.com/acme/gitops", want: "acme/gitops"},
		{name: "ssh short form", typ: TypeGitHub, in: "git@github.com:acme/gitops.git", want: "acme/gitops"},
		{name: "ssh URL with port", typ: TypeGitHub, in: "ssh://git@github.com:22/acme/gitops.git", want: "acme/gitops"},
		{name: "API base URL of the public service", typ: TypeGitHub, base: "https://api.github.com", in: "github.com/acme/gitops", want: "acme/gitops"},
		{name: "enterprise", typ: TypeGitHub, base: ghe, in: "https://github.example.com/acme/gitops", want: "acme/gitops"},
		{name: "enterprise path", typ: TypeGitHub, base: ghe, in: "acme/gitops", want: "acme/gitops"},
		{name: "enterprise with port and no scheme", typ: TypeGitHub, base: "https://github.example.com:8443", in: "github.example.com:8443/acme/gitops", want: "acme/gitops"},
		{name: "enterprise on an api subdomain", typ: TypeGitHub, base: "https://api.example.ghe.com", in: "https://example.ghe.com/acme/gitops", want: "acme/gitops"},

		{name: "empty", typ: TypeGitHub, in: "", wantErr: []string{"owner/repo"}},
		{name: "owner only", typ: TypeGitHub, in: "acme", wantErr: []string{"owner/repo"}},
		{name: "host and owner only", typ: TypeGitHub, in: "github.com/acme", wantErr: []string{"owner/repo"}},
		{name: "missing repository name", typ: TypeGitHub, in: "https://github.com/acme/.git", wantErr: []string{"owner/repo"}},
		{name: "browser URL", typ: TypeGitHub, in: "https://github.com/acme/gitops/tree/main", wantErr: []string{"owner/repo"}},
		{name: "nested group on GitHub", typ: TypeGitHub, in: "acme/platform/gitops", wantErr: []string{"owner/repo"}},
		{name: "nested group over ssh on GitHub", typ: TypeGitHub, in: "git@github.com:acme/platform/gitops.git", wantErr: []string{"owner/repo"}},
		{name: "path traversal", typ: TypeGitHub, in: "acme/..", wantErr: []string{"owner/repo"}},
		{name: "invalid characters", typ: TypeGitHub, in: "acme/git ops", wantErr: []string{"owner/repo"}},
		{name: "foreign host", typ: TypeGitHub, in: "https://gitlab.com/acme/gitops", wantErr: []string{"gitlab.com", "github.com"}},
		{name: "foreign host without scheme", typ: TypeGitHub, in: "gitlab.com/acme/gitops", wantErr: []string{"gitlab.com", "github.com"}},
		{name: "foreign host over ssh", typ: TypeGitHub, in: "git@gitlab.com:acme/gitops.git", wantErr: []string{"gitlab.com", "github.com"}},
		{name: "public host with an enterprise base URL", typ: TypeGitHub, base: ghe, in: "https://github.com/acme/gitops", wantErr: []string{"github.com", "github.example.com"}},
		{name: "host that only ends like the configured one", typ: TypeGitHub, in: "https://notgithub.com/acme/gitops", wantErr: []string{"notgithub.com"}},
		{name: "unsupported scheme shape", typ: TypeGitHub, in: "file:///acme/gitops", wantErr: []string{"not a valid URL"}},
		{name: "invalid base URL", typ: TypeGitHub, base: "https://", in: "acme/gitops", wantErr: []string{"gitProvider.baseURL"}},

		{name: "gitlab path", typ: TypeGitLab, in: "acme/gitops", want: "acme/gitops"},
		{name: "gitlab nested path", typ: TypeGitLab, in: "acme/platform/gitops", want: "acme/platform/gitops"},
		{name: "gitlab deeply nested https", typ: TypeGitLab, in: "https://gitlab.com/acme/a/b/c/gitops.git", want: "acme/a/b/c/gitops"},
		{name: "gitlab nested without scheme", typ: TypeGitLab, in: "gitlab.com/acme/platform/gitops", want: "acme/platform/gitops"},
		{name: "gitlab nested ssh", typ: TypeGitLab, in: "git@gitlab.com:acme/platform/gitops.git", want: "acme/platform/gitops"},
		{name: "gitlab self-hosted", typ: TypeGitLab, base: gitlab, in: "https://gitlab.example.com/acme/platform/gitops", want: "acme/platform/gitops"},
		{name: "gitlab self-hosted ssh with port", typ: TypeGitLab, base: gitlab, in: "ssh://git@gitlab.example.com:2222/acme/platform/gitops.git", want: "acme/platform/gitops"},
		{name: "gitlab API base URL", typ: TypeGitLab, base: gitlab + "/api/v4/", in: gitlab + "/acme/gitops", want: "acme/gitops"},
		{name: "gitlab path prefix", typ: TypeGitLab, base: prefix, in: prefix + "/acme/platform/gitops", want: "acme/platform/gitops"},
		{name: "gitlab path prefix with API path", typ: TypeGitLab, base: prefix + "/api/v4", in: "example.com/gitlab/acme/gitops", want: "acme/gitops"},
		{name: "gitlab group named like the prefix", typ: TypeGitLab, base: prefix, in: prefix + "/gitlab/gitops", want: "gitlab/gitops"},
		{name: "gitlab ssh has no path prefix", typ: TypeGitLab, base: prefix, in: "git@example.com:acme/gitops.git", want: "acme/gitops"},
		{name: "gitlab dotted group", typ: TypeGitLab, in: "example.org/gitops", want: "example.org/gitops"},
		{name: "gitlab dotted group in a URL", typ: TypeGitLab, in: "https://gitlab.com/example.org/platform/gitops", want: "example.org/platform/gitops"},

		{name: "gitlab project only", typ: TypeGitLab, in: "https://gitlab.com/gitops", wantErr: []string{"group/project"}},
		{name: "gitlab empty segment", typ: TypeGitLab, in: "acme//gitops", wantErr: []string{"group/project"}},
		{name: "gitlab browser URL", typ: TypeGitLab, in: "https://gitlab.com/acme/gitops/-/tree/main", wantErr: []string{"group/project"}},
		{name: "gitlab foreign host", typ: TypeGitLab, in: "https://github.com/acme/gitops", wantErr: []string{"github.com", "gitlab.com"}},
		{name: "gitlab foreign host or dotted group", typ: TypeGitLab, in: "example.org/platform/gitops", wantErr: []string{"example.org", "gitlab.com", "full URL"}},
		{name: "gitlab outside the path prefix", typ: TypeGitLab, base: prefix, in: "https://example.com/acme/gitops", wantErr: []string{"example.com/gitlab"}},

		{name: "bitbucket", typ: "bitbucket", in: "acme/gitops", wantErr: []string{`git provider "bitbucket" is not supported yet`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeRepository(tt.typ, tt.base, tt.in)
			if tt.wantErr != nil {
				require.Error(t, err)
				for _, want := range tt.wantErr {
					assert.Contains(t, err.Error(), want)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNormalizeRepositoryErrorsHideCredentials(t *testing.T) {
	for _, in := range []string{
		"https://user:s3cret@gitlab.com/acme/gitops",
		"https://s3cret@github.com/acme",
		"https://user:s3cret%zz@github.com/acme/gitops",
		"https://user:s3cret/x@github.com/acme/gitops",
		"user:s3cret@gitlab.com/acme/gitops",
		"s3cret:x-oauth-basic@gitlab.com/acme/gitops",
	} {
		_, err := NormalizeRepository(TypeGitHub, "", in)
		require.Error(t, err, in)
		assert.NotContains(t, err.Error(), "s3cret")
	}
}

func TestRepositoryOf(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/acme/apps/pull/42":                "https://github.com/acme/apps",
		"https://gitlab.example/acme/apps/-/merge_requests/7": "https://gitlab.example/acme/apps",
		"https://github.com/acme/apps":                        "",
	} {
		if got := RepositoryOf(url); got != want {
			t.Errorf("RepositoryOf(%q) = %q, want %q", url, got, want)
		}
	}
}
