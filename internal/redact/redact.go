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
// errors and messages about them.
package redact

import (
	"encoding/base64"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const placeholder = "REDACTED"

// publicParams are query parameters that hold no secret. They select data in
// VictoriaMetrics.
var publicParams = map[string]bool{"extra_label": true, "extra_filters": true, "extra_filters[]": true}

// HasSecret reports whether URL would remove a part of raw.
func HasSecret(raw string) bool { return URL(raw) != raw }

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

var (
	messageURLRE = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"'<>` + "`" + `]*`)
	// Errors of net/url and strconv quote what they could not parse, and the
	// error of net/url then quotes part of it once more.
	parserErrorRE = regexp.MustCompile(`(?s):? *(?:strconv\.\w+: )?\bpars(?:e|ing) ".*`)
	tokenRE       = regexp.MustCompile(`\b(?:gh[a-z]_|github_pat_|glpat-|gloas-|gldt-|glcbt-|glsoat-)[\w.-]+` +
		`|\beyJ[\w-]+\.[\w-]+\.[\w-]*`)
	authHeaderRE = regexp.MustCompile(`(?i)\b(bearer|basic) [\w.~+/=-]{16,}`)
)

// Text returns message, such as the text of an error, without what may be a
// credential: users, passwords, queries and fragments of URLs, values that
// could not be parsed, tokens of GitHub and GitLab, and Authorization headers.
func Text(message string) string {
	message = parserErrorRE.ReplaceAllString(message, "")
	message = messageURLRE.ReplaceAllStringFunc(message, func(raw string) string {
		address := strings.TrimRight(raw, ".,:;)")
		clean, _, _ := strings.Cut(URL(address), "?")
		if clean == "" {
			clean = placeholder
		}
		return clean + raw[len(address):]
	})
	return Tokens(message)
}

// Tokens returns message without what looks like a token of GitHub or GitLab
// or the value of an Authorization header, and without secrets, which are
// removed whatever they look like. All other text stays.
func Tokens(message string, secrets ...string) string {
	message = removeSecrets(message, secrets)
	message = tokenRE.ReplaceAllString(message, placeholder)
	return authHeaderRE.ReplaceAllString(message, "$1 "+placeholder)
}

// minEncodedSecret is the length from which the base64 form of a secret is
// long enough not to match ordinary text.
const minEncodedSecret = 8

// removeSecrets removes the secrets as they are, in base64, also as part of a
// longer value such as a whole header, and both with characters escaped for a
// URL, JSON or HTML. It ignores the case.
func removeSecrets(message string, secrets []string) string {
	plain, offsets := unescape(message)
	plain = lowerASCII(plain)
	remove := make([]bool, len(plain))
	mark := func(form string, isBase64 bool) {
		form = lowerASCII(form)
		for from := 0; ; {
			i := strings.Index(plain[from:], form)
			if i < 0 {
				return
			}
			start, end := from+i, from+i+len(form)
			from = end
			if isBase64 {
				for start > 0 && isBase64Char(plain[start-1]) {
					start--
				}
				for end < len(plain) && isBase64Char(plain[end]) {
					end++
				}
				for end < len(plain) && plain[end] == '=' {
					end++
				}
				from = end
			}
			for j := start; j < end; j++ {
				remove[j] = true
			}
		}
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		unescaped, _ := unescape(secret)
		mark(unescaped, false)
		if len(secret) < minEncodedSecret {
			continue
		}
		for _, encoding := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			// What comes before the secret shifts it by 0 to 2 bytes. The
			// characters that also depend on what is around it are left out.
			for before := range 3 {
				encoded := encoding.EncodeToString(append(make([]byte, before), secret...))
				end := len(encoded)
				if (before+len(secret))%3 != 0 {
					end--
				}
				mark(encoded[(before*8+5)/6:end], true)
			}
		}
	}
	var out strings.Builder
	for i := range remove {
		switch {
		case !remove[i]:
			out.WriteString(message[offsets[i]:offsets[i+1]])
		case i == 0 || !remove[i-1]:
			out.WriteString(placeholder)
		}
	}
	return out.String()
}

// escapeRE matches a character that is escaped for a URL, JSON or HTML, also
// more than once.
var escapeRE = regexp.MustCompile(`(?i)%(?:25)*([0-9a-f]{2})|\\+(?:u00|x)([0-9a-f]{2})|\\+(/)|&#x0*([0-9a-f]{1,2});|&#0*([0-9]{1,3});|&(quot|apos|amp|lt|gt);`)

var htmlNames = map[string]byte{"quot": '"', "apos": '\'', "amp": '&', "lt": '<', "gt": '>'}

// unescape returns message without escapes, and where each of its bytes starts
// in message, followed by the length of message.
func unescape(message string) (string, []int) {
	plain, offsets := make([]byte, 0, len(message)), make([]int, 0, len(message))
	next := 0
	copyUntil := func(end int) {
		for ; next < end; next++ {
			plain, offsets = append(plain, message[next]), append(offsets, next)
		}
	}
	for _, m := range escapeRE.FindAllStringSubmatchIndex(message, -1) {
		for group, base := range map[int]int{1: 16, 2: 16, 3: 0, 4: 16, 5: 10, 6: 0} {
			start, end := m[2*group], m[2*group+1]
			if start < 0 {
				continue
			}
			c := uint64(message[start])
			if group == 6 {
				c = uint64(htmlNames[strings.ToLower(message[start:end])])
			}
			if base != 0 {
				var err error
				if c, err = strconv.ParseUint(message[start:end], base, 8); err != nil {
					continue
				}
			}
			copyUntil(m[0])
			plain, offsets, next = append(plain, byte(c)), append(offsets, m[0]), m[1]
		}
	}
	copyUntil(len(message))
	return string(plain), append(offsets, len(message))
}

func isBase64Char(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("+/-_", c) >= 0
}

// lowerASCII keeps the length of s, unlike strings.ToLower.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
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
