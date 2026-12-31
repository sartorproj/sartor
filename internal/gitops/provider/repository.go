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
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// repositoryRules describes how a provider names repositories.
type repositoryRules struct {
	// publicHost is the host used when no base URL is configured.
	publicHost string
	// apiPath is the API suffix a base URL may carry.
	apiPath string
	// pathPrefix means a base URL's path is part of every repository URL.
	pathPrefix bool
	// nested allows groups inside groups.
	nested bool
	// format is the short form shown in errors.
	format string
}

var repositoryRulesByType = map[string]repositoryRules{
	TypeGitHub: {publicHost: "github.com", format: "owner/repo"},
	TypeGitLab: {publicHost: "gitlab.com", apiPath: "/api/v4", pathPrefix: true, nested: true, format: "group/project or group/subgroup/project"},
}

var (
	// scpPattern matches the SSH short form "git@host:path" without "git@".
	scpPattern = regexp.MustCompile(`^([^/:]+):(.*)$`)
	// portPattern matches the rest of "host:8443/owner/repo".
	portPattern = regexp.MustCompile(`^[0-9]+/`)
	// userInfoPattern matches everything up to the last "@", after the scheme.
	userInfoPattern = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]*://)?.*@`)
	segmentPattern  = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

// NormalizeRepository converts a repository written as a path
// ("owner/repo"), a URL with or without scheme, or an SSH address
// ("git@host:owner/repo.git") to the path the provider's API expects.
//
// baseURL is the configured base URL; empty means the public service. A
// repository on any other host is rejected, because requests always go to the
// configured one. GitHub repositories are exactly owner/repo; GitLab projects
// can be in nested groups.
func NormalizeRepository(providerType, baseURL, repo string) (string, error) {
	rules, ok := repositoryRulesByType[providerType]
	if !ok {
		return "", NotSupportedError(providerType)
	}
	host, prefix, err := rules.parseBaseURL(baseURL)
	if err != nil {
		return "", err
	}

	path, err := rules.repositoryPath(strings.TrimSpace(repo), host, prefix)
	if err == nil {
		path = strings.TrimSuffix(strings.TrimRight(path, "/"), ".git")
		if !rules.validPath(path) {
			err = fmt.Errorf("expected %s or a URL on %s", rules.format, host)
		}
	}
	if err != nil {
		// The message ends up in a status condition: leave out credentials.
		return "", fmt.Errorf("invalid writeBack.repository %q: %w", userInfoPattern.ReplaceAllString(repo, "$1"), err)
	}
	return path, nil
}

// RepositoryOf returns the URL of the repository with the pull request at address, or "" if
// it doesn't look like one.
func RepositoryOf(address string) string {
	for _, path := range []string{"/-/merge_requests/", "/pull/"} {
		if repository, _, ok := strings.Cut(address, path); ok {
			return repository
		}
	}
	return ""
}

// parseBaseURL returns the host repositories are served from and the path
// prefix of their URLs, without slashes around it.
func (r repositoryRules) parseBaseURL(baseURL string) (host, prefix string, err error) {
	s := strings.TrimSpace(baseURL)
	if s == "" {
		return r.publicHost, "", nil
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return "", "", errors.New("invalid gitProvider.baseURL: expected a URL such as https://git.example.com")
	}
	if r.pathPrefix {
		prefix = strings.Trim(strings.TrimSuffix(strings.TrimRight(u.Path, "/"), r.apiPath), "/")
	}
	return canonicalHost(u.Hostname()), prefix, nil
}

// repositoryPath removes the scheme, credentials, host and path prefix.
func (r repositoryRules) repositoryPath(repo, host, prefix string) (string, error) {
	if strings.Contains(repo, "://") {
		u, err := url.Parse(repo)
		if err != nil || u.Hostname() == "" {
			return "", errors.New("not a valid URL")
		}
		if err := checkHost(u.Hostname(), host); err != nil {
			return "", err
		}
		path := strings.TrimPrefix(u.Path, "/")
		if strings.Contains(u.Scheme, "ssh") {
			return path, nil
		}
		return trimPathPrefix(path, host, prefix)
	}

	address := userInfoPattern.ReplaceAllString(repo, "")
	if m := scpPattern.FindStringSubmatch(address); m != nil && (address != repo || !portPattern.MatchString(m[2])) {
		return strings.TrimPrefix(m[2], "/"), checkHost(m[1], host)
	}

	first, rest, _ := strings.Cut(address, "/")
	first, _, hasPort := strings.Cut(first, ":")
	if canonicalHost(first) == host {
		return trimPathPrefix(rest, host, prefix)
	}
	// Without a scheme, "a.b/c/d" starts with a host; "a.b/c" is a path.
	if hasPort || (strings.Contains(first, ".") && strings.Contains(rest, "/")) {
		err := checkHost(first, host)
		if r.nested {
			err = fmt.Errorf("%w; if %q is a group, write the full URL", err, first)
		}
		return "", err
	}
	return address, nil
}

func (r repositoryRules) validPath(path string) bool {
	segments := strings.Split(path, "/")
	if len(segments) < 2 || (len(segments) > 2 && !r.nested) {
		return false
	}
	for _, s := range segments {
		// GitLab separates a project from its pages with "-", as in
		// "group/project/-/tree/main".
		if !segmentPattern.MatchString(s) || s == "." || s == ".." || s == "-" {
			return false
		}
	}
	return true
}

// canonicalHost maps the names of one service to the host in its web URLs:
// GitHub serves its API from "api.<host>".
func canonicalHost(host string) string {
	host = strings.ToLower(host)
	return strings.TrimPrefix(strings.TrimPrefix(host, "www."), "api.")
}

func checkHost(got, want string) error {
	if canonicalHost(got) != want {
		return fmt.Errorf("the repository is on %s, but the Git provider is configured for %s", got, want)
	}
	return nil
}

func trimPathPrefix(path, host, prefix string) (string, error) {
	if prefix == "" {
		return path, nil
	}
	rest, ok := strings.CutPrefix(path, prefix+"/")
	if !ok {
		return "", fmt.Errorf("the URL is not under %s/%s, where the Git provider is configured", host, prefix)
	}
	return rest, nil
}
