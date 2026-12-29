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
// Package redact removes credentials from the URLs of backends and from the
// errors about them.
package redact

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

const placeholder = "REDACTED"

// publicParams are query parameters that hold no secret. They select data in
// VictoriaMetrics.
var publicParams = map[string]bool{"extra_label": true, "extra_filters": true, "extra_filters[]": true}

var paramNameRE = regexp.MustCompile(`^[\w.\[\]-]+$`)

// URL returns raw without the user, the password and the fragment, and with
// REDACTED for the value of query parameters that may be secret. It returns ""
// when it cannot tell the parts of raw apart.
func URL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	// An unescaped /, ? or # in a password ends the host early: the host is
	// then the user, and the rest of the password follows it.
	beforeValues, _, _ := strings.Cut(raw, "=")
	if u.User == nil && strings.Contains(beforeValues+u.Path+u.Fragment, "@") {
		return ""
	}
	query := redactQuery(u.RawQuery)
	if u.User == nil && u.Fragment == "" && query == u.RawQuery {
		return raw
	}
	u.User, u.Fragment, u.RawFragment, u.RawQuery = nil, "", "", query
	return u.String()
}

// gitUser is the user of SSH addresses of Git hosts. It is not a secret.
const gitUser = "git"

// RepoURL is URL for the address of a Git or Helm repository. That can also be
// an SSH address such as git@github.com:org/repo.git or have no scheme. The
// user is only kept when it is git without a password.
func RepoURL(raw string) string {
	if scheme, _, ok := strings.Cut(raw, "://"); ok {
		out := URL(raw)
		if u, err := url.Parse(raw); err == nil && out != "" && u.User != nil && u.User.String() == gitUser {
			out = strings.Replace(out, scheme+"://", scheme+"://"+gitUser+"@", 1)
		}
		return out
	}
	at := strings.LastIndex(raw, "@")
	if strings.ContainsAny(raw, "?#") {
		if at >= 0 {
			return "" // the @ can be in the user or in what follows the path
		}
		return raw[:strings.IndexAny(raw, "?#")]
	}
	if at < 0 || raw[:at] == gitUser {
		return raw
	}
	return raw[at+1:]
}

func redactQuery(raw string) string {
	var out []string
	for pair := range strings.SplitSeq(raw, "&") {
		rawName, _, hasValue := strings.Cut(pair, "=")
		name, err := url.QueryUnescape(rawName)
		if err != nil || !hasValue || !paramNameRE.MatchString(name) {
			continue // the name may be a secret itself
		}
		if !publicParams[name] || strings.Contains(pair, ";") {
			pair = rawName + "=" + placeholder
		}
		out = append(out, pair)
	}
	return strings.Join(out, "&")
}

// Error returns err without the URL that errors of net/url and net/http quote.
// Of a parser's error nothing is left, because it may quote part of a password.
func Error(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	if urlErr.Op == "parse" {
		return errors.New("cannot be parsed")
	}
	return urlErr.Err
}
