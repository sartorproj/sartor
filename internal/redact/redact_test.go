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
package redact

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestURL(t *testing.T) {
	for raw, want := range map[string]string{
		"":                                      "",
		"http://prometheus:9090":                "http://prometheus:9090",
		"http://prometheus:9090/":               "http://prometheus:9090/",
		"http://vm:8481/select/0/prometheus?":   "http://vm:8481/select/0/prometheus?",
		"http://vm?extra_label=cluster=example": "http://vm?extra_label=cluster=example",
		"http://vm?extra_filters%5B%5D=%7Bcluster%3D%22example%22%7D":           "http://vm?extra_filters%5B%5D=%7Bcluster%3D%22example%22%7D",
		"https://user:secret@prometheus:9090/prom":                              "https://prometheus:9090/prom",
		"https://secret@prometheus/":                                            "https://prometheus/",
		"https://user:se%2Fcret@[::1]:9090/a%2Fb":                               "https://[::1]:9090/a%2Fb",
		"http://vm/p?token=secret&extra_label=cluster=example&X-Api.Key=secret": "http://vm/p?token=REDACTED&extra_label=cluster=example&X-Api.Key=REDACTED",
		"http://vm?token=":                     "http://vm?token=REDACTED",
		"http://vm?Extra_Label=secret":         "http://vm?Extra_Label=REDACTED",
		"http://vm?secret":                     "http://vm",
		"http://vm?a%zz=secret&sec%40ret=1":    "http://vm",
		"http://vm?extra_label=a;token=secret": "http://vm?extra_label=REDACTED",
		"http://vm/#secret":                    "http://vm/",
		"http://user:pa%zz@vm":                 "",
		"http://user:secret/@vm":               "",
		"http://user:12/secret@vm":             "",
		"http://user:12#secret@vm":             "",
		"http://user:12?secret@vm":             "",
		"http://user:12#a=secret@vm":           "",
	} {
		assert.Equal(t, want, URL(raw), raw)
	}
}

func TestRepoURL(t *testing.T) {
	for raw, want := range map[string]string{
		"":                                    "",
		"https://github.com/example/repo.git": "https://github.com/example/repo.git",
		"https://user:secret@git.example.com:8443/group/sub/repo":    "https://git.example.com:8443/group/sub/repo",
		"https://secret@github.com/example/repo.git":                 "https://github.com/example/repo.git",
		"https://git:secret@github.com/example/repo.git":             "https://github.com/example/repo.git",
		"https://example@dev.azure.com/example/My%20Project/_git/re": "https://dev.azure.com/example/My%20Project/_git/re",
		"https://git.example.com/repo?private_token=secret":          "https://git.example.com/repo?private_token=REDACTED",
		"https://user:secret/@github.com/example/repo":               "",
		"ssh://git@github.com:22/example/repo.git":                   "ssh://git@github.com:22/example/repo.git",
		"ssh://git@github.com/example/repo.git?token=secret":         "ssh://git@github.com/example/repo.git?token=REDACTED",
		"ssh://git:secret@github.com/example/repo.git":               "ssh://github.com/example/repo.git",
		"git@github.com:example/repo.git":                            "git@github.com:example/repo.git",
		"secret@github.com:example/repo.git":                         "github.com:example/repo.git",
		"user:sec/ret@github.com/example/repo.git":                   "github.com/example/repo.git",
		"registry-1.docker.io/example/charts":                        "registry-1.docker.io/example/charts",
		"127.0.0.1:5000/charts":                                      "127.0.0.1:5000/charts",
		"registry.example.com/charts?token=secret":                   "registry.example.com/charts",
		"user:sec?ret@registry.example.com/charts":                   "",
		"registry.example.com/charts?token=sec@ret":                  "",
		"oci://registry.example.com/charts":                          "oci://registry.example.com/charts",
		"file:///srv/repo":                                           "file:///srv/repo",
	} {
		assert.Equal(t, want, RepoURL(raw), raw)
	}
}

func TestError(t *testing.T) {
	_, err := http.NewRequest(http.MethodGet, "http://user:secret/@vm", nil)
	require.ErrorContains(t, err, "secret")
	assert.EqualError(t, Error(fmt.Errorf("invalid URL: %w", err)), "cannot be parsed")

	_, err = http.Get("http://user@127.0.0.1:1/?token=secret")
	require.ErrorContains(t, err, "secret")
	err = Error(err)
	assert.ErrorContains(t, err, "dial tcp 127.0.0.1:1")
	assert.NotContains(t, err.Error(), "secret")

	other := errors.New("other")
	assert.Equal(t, other, Error(other))
	assert.NoError(t, Error(nil))
}

func TestText(t *testing.T) {
	const token = "0123456789abcdefghij"
	for message, want := range map[string]string{
		"": "",
		"Git provider connection successful, but the token expires on 2030-01-02: replace it in the Secret before then": "",
		"the GitLab token is invalid, expired or revoked: 401 Unauthorized":                                             "",
		"basic authentication is not supported":                                                                         "",
		`Get "https://git.example.com:8443/api/v4/user": dial tcp 192.0.2.1:8443: i/o timeout`:                          "",
		"GitLab at https://git.example.com redirects to https://login.example.com, which is not followed":               "",
		"GET https://user:secret@git.example.com/repos?per_page=1: 401 Bad credentials []":                              "GET https://git.example.com/repos: 401 Bad credentials []",
		`Get "https://secret@git.example.com/#secret": EOF`:                                                             `Get "https://git.example.com/": EOF`,
		"see HTTPS://user:secret@git.example.com, or (http://user:12/secret@git.example.com).":                          "see https://git.example.com, or (REDACTED).",
		`invalid base url: parse "https://user:secret/@git.example.com": invalid port ":secret" after host`:             "invalid base url",
		`failed to parse Location header "https://git.example.com?a=secret": parse "https://\nsecret": invalid`:         `failed to parse Location header "https://git.example.com"`,
		`invalid appId: strconv.ParseInt: parsing "secret": invalid syntax`:                                             "invalid appId",
		"denied: ghp_" + token + ", github_pat_" + token + " and glpat-" + token + ".01.abc":                            "denied: REDACTED, REDACTED and REDACTED",
		"denied: Authorization: Bearer " + token + "==":                                                                 "denied: Authorization: Bearer REDACTED",
		"denied: eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiIxIn0.c2ln-_":                                                           "denied: REDACTED",
	} {
		if want == "" {
			want = message
		}
		assert.Equal(t, want, Text(message))
		assert.Equal(t, want, Text(want), "a clean message stays as it is")
	}
}
