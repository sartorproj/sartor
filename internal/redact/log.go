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
	"bytes"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Keys in PEM or from PuTTY. The spaces are other characters in a URL.
const (
	keyBegin = `(?:-{4,5}(?:[ +]|%20)?BEGIN[A-Z0-9 +%]*PRIVATE(?:[ +]|%20)KEY|PuTTY-User-Key-File-\d)`
	keyEnd   = `(?:-{4,5}(?:[ +]|%20)?END[A-Z0-9 +%]*PRIVATE(?:[ +]|%20)KEY(?:(?:[ +]|%20)BLOCK)?(?:[ +]|%20)?-{0,5}|Private-MAC: ?\w*)`
)

// edge is where a token can begin.
const edge = `(?:\b|` + placeholder + `|\\[nrtbf])`

// secretName is what the value of a secret can have as a name.
const secretName = `(?i)([\w.-]*(?:pass(?:word|wd|phrase|code)?|pwd|secret|token|otp|mnemonic|credentials?` +
	`|(?:api|access|private|secret|account|encryption|signing|master|routing|shared|auth|license|deploy|client)[ _.-]?key` +
	`|authorization|x-auth|cookie|session[_-]?id|sessid|signature|auth(?:orization)?[_-]?code)` +
	// password_hash, tokenValue, password[0]
	`(?:s|[_.-]?(?:base64|base|b64|hash|value|text|plain|data|string|old|new|key|\d+)|\[[^\]\[\s]*\])*)`

var (
	privateKeyRE = regexp.MustCompile(`(?s)` + keyBegin + `(?:.*?` + keyEnd + `|.*)`)
	keyEdgeRE    = regexp.MustCompile(`(` + keyBegin + `)|` + keyEnd)
	base64RunRE  = regexp.MustCompile(`[A-Za-z0-9+/]{60,}={0,2}`)

	// net/url quotes the address it can't parse, and then a part of it again.
	quotedAddressRE = regexp.MustCompile(`\b(?:parse|invalid (?:port|userinfo|character|URL escape|host)) \\*"([^"\\]*)`)
	webhookRE       = regexp.MustCompile(`(?i)https://(?:hooks\.slack\.com|[\w.-]+\.webhook\.office\.com|discord(?:app)?\.com/api/webhooks)/[^\s"'<>\\]+`)
	botRE           = regexp.MustCompile(`/bot(\d{6,}:[\w-]{20,})`)
	dsnRE           = regexp.MustCompile(`([^\s:@/"'=]+:[^\s@"']*(?:@[^\s@"'(]*)*)@(?:tcp6?|udp|unix)\(`)
	// Addresses without a scheme, and those of Oracle.
	queryRE  = regexp.MustCompile(`(?i)[?&](?:code|sig)=([^\s&"'<>\\]+)`)
	hostRE   = regexp.MustCompile(`([^\s:@/"'=,]+:[^\s@"']+)@[\w.-]+:\d{2,5}\b`)
	oracleRE = regexp.MustCompile(`(?i)jdbc:oracle:\w+:([^\s/@"']+/[^\s@]+)@|([^\s/@"'=:]+/[^\s/@]+)@//`)

	secretNameRE = regexp.MustCompile(secretName +
		`(\\*["'])?(?:(\s*(?:=>|->|:=|={1,3}|:|：|＝)\s*)|([\s,;]+(?:\\*["'])?value(?:\\*["'])?\s*[:=]\s*)|(,\s*)|((?:\s+[\w:.-]+\s*=\s*\\*(?:"[^<>"]*"|'[^<>']*')(?:\s+[\w:.-]+(?:\s*=\s*(?:\\*(?:"[^<>"]*"|'[^<>']*')|[^\s<>"']+))?){0,9})?\s*>)` +
		`|(\s+(?:is|was)\s+)|\s+)` +
		// The type and the kind of block in YAML, and the kind of string in Python.
		`(?:!{1,2}\w+\s+|[|>][-+]?\s*)?(?:[bBrRuU]{0,2}(\\*["']))?`)
	passwordNameRE = regexp.MustCompile(`(?i)(?:pass(?:word|wd|phrase|code)?|pwd|otp|mnemonic)[^A-Za-z]*$`)
	phraseNameRE   = regexp.MustCompile(`(?i)(?:passphrase|mnemonic)$`)
	headerNameRE   = regexp.MustCompile(`(?i)(?:authorization|cookie|x-auth)$`)
	cookieNameRE   = regexp.MustCompile(`(?i)cookie$`)
	otherNameRE    = regexp.MustCompile(`(?i)(?:by|com|sur|tres|over|under)pass$`)
	countNameRE    = regexp.MustCompile(`(?i)(?:token|key|secret|cookie)s$|^(?:max|min|total|num|used|input|output|prompt|completion)[_.-]?`)
	statusRE       = regexp.MustCompile(`^\d{1,3}$`)
	countRE        = regexp.MustCompile(`^\d{1,7}$`)
	nextNameRE     = regexp.MustCompile(`[&,;][\w.-]+[=:]`)
	pairRE         = regexp.MustCompile(`^[\w.-]+[=:]`)
	wordRE         = regexp.MustCompile(`^[A-Za-z]?[a-z]{1,11}[.,;:!]?$`)
	lowerWordRE    = regexp.MustCompile(`^[a-z]+[.,;:!]?$`)
	causeRE        = regexp.MustCompile(`^(?:[A-Za-z]{1,40}|[A-Za-z]\w{0,11}):$`)
	noSecretRE     = regexp.MustCompile(`(?i)^(?:|true|false|yes|no|null|<?nil>?|none|undefined|\*+)$`)
	objectRE       = regexp.MustCompile(`^\{\s*(?:\\*["']|[\w.-]+\s*[:=]|\})`)
	objectValueRE  = regexp.MustCompile(`(?i)^\{[^{}]*?\bvalue(?:\\*["'])?\s*[:=]\s*(\\*["'])?`)

	// A token can also follow what was removed right before it, or an escaped line end.
	moreTokensRE = regexp.MustCompile(`((?:(?:AKIA|ASIA)[A-Z0-9]{16})+)|` + edge + `((?:AIza[\w-]{35}|ya29\.[\w-]{20,}|GOCSPX-[\w-]{20,}` +
		`|xox[a-z]-[\w-]{10,}|xapp-[\w-]{10,}|[srp]k_(?:live|test)_\w{10,}|whsec_[\w+/=-]{16,}|sk-[\w-]{20,}` +
		`|npm_[A-Za-z0-9]{36}|SG\.[\w-]{16,}\.[\w-]{16,}|hv[sbr]\.[\w-]{20,}|dckr_pat_[\w-]{20,}|hf_[A-Za-z0-9]{20,}` +
		`|pypi-[\w-]{20,}|shp(?:at|ss|ca|pa)_\w{20,}|dop_v1_\w{20,}|AGE-SECRET-KEY-1(?:[A-Z0-9]{58}|[A-Z0-9]{20,})` +
		// Keys in base64: of a PEM file, of the types PKCS #1 and #8, and of OpenSSH.
		`|(?:LS0tLS1CRUdJTi|MII[A-Za-z0-9+/]{60}|MC4CAQAwBQYDK2Vw|b3BlbnNzaC1rZXktdjE)[A-Za-z0-9+/=]*)+)`)
	gitTokensRE = regexp.MustCompile(edge + `(` + strings.ReplaceAll(tokenRE.String(), `\b`, ``) + `)`)
	emailRE     = regexp.MustCompile(`([\p{L}\p{N}_.%+-]+)@[\p{L}\p{N}_-]+(?:\.[\p{L}\p{N}_-]+)*\.\p{L}{2,}`)
	ibanRE      = regexp.MustCompile(`[A-Z]{2}[0-9]{2}(?:[ -]?[A-Z0-9]){11,30}`)
	// Digits as on a card: all together or in groups.
	digitsRE = regexp.MustCompile(`[0-9]+(?:[ -][0-9]+)*`)
)

// said are words that begin what is said about a secret, such as in "token: expired".
var said = func() map[string]bool {
	out := map[string]bool{}
	for word := range strings.FieldsSeq(`a an the this that it its is isn't was wasn't are has have had must should can can't cannot could
		couldn't may might will would do does doesn't did didn't not no none neither nothing never only if when while because for from in on
		at of to with without by and or but
		unable unknown unauthorized unauthenticated unavailable unexpected unsupported unset unspecified undefined unhandled
		denied failed failure failing forbidden invalid incorrect wrong missing mismatch expired expires empty exceeded error err eof
		absent bad blank broken disabled enabled malformed rejected refused required revoked rotated refreshed refreshing
		ok okay done valid verified validated accepted success successful successfully succeeded
		found loaded loading created creating updated updating deleted deleting removed generated issued received ignored ignoring skipped
		skipping changed set using used open read write stat lookup dial get post put patch delete head request response
		please check checking see try trying retrying waiting timeout timed context rpc json yaml tls x509 crypto/bcrypt bcrypt
		redacted hidden masked omitted optional default`) {
		out[word] = true
	}
	return out
}()

// Log returns a line of a log without what may be a secret or personal, and how
// many parts it removed: what Text and Tokens remove, values with a name such as
// password or api_key, cookies, private keys, tokens of other services, email
// addresses, IBANs and card numbers. It removes too much rather than too little.
//
// It needs the whole line, because it doesn't recognise the rest of a secret
// that was cut. So cut afterwards. No pattern finds every secret, for example one
// in a sentence, and none finds names of people.
func Log(line string) (clean string, removed int) {
	l := logLine{text: line}
	l.keys()
	if l.has("parse", "invalid") {
		l.replace(quotedAddressRE, 1, nil)
	}
	if l.has("://") {
		l.replace(webhookRE, 0, nil)
	}
	if l.has("@tcp(", "@tcp6(", "@udp(", "@unix(") {
		l.replace(dsnRE, 1, nil)
	}
	l.addresses()
	if l.has("://") {
		l.text = messageURLRE.ReplaceAllStringFunc(l.text, func(raw string) string {
			address := strings.TrimRight(raw, `.,:;)]}\`)
			out := URL(address)
			switch out {
			case address:
				return raw
			case "":
				out = placeholder
			}
			l.removed++
			return out + raw[len(address):]
		})
	}
	l.values()

	// The same with characters escaped for a URL, JSON or HTML.
	if plain, offsets := unescape(l.text); plain != l.text {
		l.escaped, l.text, l.offsets = l.text, plain, offsets
		l.keys()
		if l.has("://") {
			l.replace(webhookRE, 0, nil)
		}
		l.addresses()
		if l.has("://") {
			// What addresses left of one without a query is fine.
			l.replace(messageURLRE, 0, func(s string) bool {
				return (strings.Contains(s, "?") || !strings.Contains(s, placeholder)) && URL(s) != s
			})
		}
		l.values()
		return l.escaped, l.removed
	}
	return l.text, l.removed
}

// has reports whether the text has any of these parts. It is much faster than a rule
// that finds nothing.
func (l *logLine) has(parts ...string) bool {
	return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(l.text, part) })
}

// nameParts are in all names of secretName, and tokenParts in all of moreTokensRE.
var (
	nameParts = []string{"pass", "pwd", "secret", "token", "otp", "mnemonic", "credential", "key", "auth", "cookie", "sess", "signature"}

	tokenParts = []string{"AKIA", "ASIA", "AIza", "ya29.", "GOCSPX-", "xox", "xapp-", "_live_", "_test_", "whsec_", "sk-", "npm_", "SG.", "hvs.", "hvb.", "hvr.",
		"dckr_pat_", "hf_", "pypi-", "shp", "dop_v1_", "AGE-SECRET-KEY-", "LS0tLS1CRUdJTi", "MII", "MC4CAQAwBQYDK2Vw", "b3BlbnNzaC1rZXktdjE"}
)

// values removes what is recognised by its name or by how it looks.
func (l *logLine) values() {
	if l.has("/bot") {
		l.replace(botRE, 1, nil)
	}
	if l.has("@") {
		l.replace(oracleRE, 1, nil)
		l.replace(oracleRE, 2, nil)
	}
	l.named()
	if l.has("?", "&") {
		l.replace(queryRE, 1, func(s string) bool { return !statusRE.MatchString(s) && !strings.HasPrefix(s, placeholder) })
	}
	if l.has("@") {
		l.replace(hostRE, 1, func(s string) bool { return !strings.HasSuffix(s, placeholder) })
	}
	// Without the first of two tokens, the next one begins after it.
	for before := -1; before != l.removed; {
		before = l.removed
		if l.has("eyJ", "github_pat_", "glpat-", "gloas-", "gldt-", "glcbt-", "glsoat-", "gh") {
			l.replace(gitTokensRE, 1, nil)
		}
		if l.has(tokenParts...) {
			l.replace(moreTokensRE, 1, nil)
			l.replace(moreTokensRE, 2, nil)
		}
	}
	if lowered := lowerASCII(l.text); strings.Contains(lowered, "bearer") || strings.Contains(lowered, "basic") {
		l.replace(logAuthRE, 1, nil)
		l.replace(basicRE, 1, func(s string) bool {
			return strings.ContainsAny(s, "0123456789=") && strings.ToLower(s) != s && strings.ToUpper(s) != s
		})
	}
	if l.has("@") {
		l.replace(emailRE, 0, func(s string) bool {
			user, _, _ := strings.Cut(s, "@")
			return user != gitUser && user != placeholder
		})
	}
	l.ibans()
	l.cards()
}

// MayBeKeyEdge is a fast check that is false for most lines without the beginning or
// the end of a private key: all of them have a P.
func MayBeKeyEdge[T string | []byte](line T) bool {
	switch v := any(line).(type) {
	case string:
		return mayBeKeyEdge(v, strings.IndexByte, strings.HasPrefix)
	case []byte:
		return mayBeKeyEdge(v, bytes.IndexByte, bytes.HasPrefix)
	}
	return false
}

func mayBeKeyEdge[T string | []byte](line T, indexByte func(T, byte) int, hasPrefix func(T, T) bool) bool {
	for from := 0; from < len(line); {
		at := indexByte(line[from:], 'P')
		if at < 0 {
			return false
		}
		at += from
		rest := line[at:]
		if hasPrefix(rest, T("PRIVATE")) || hasPrefix(rest, T("PuTTY-")) || hasPrefix(rest, T("Private-MAC")) {
			return true
		}
		from = at + 1
	}
	return false
}

// InPrivateKey reports whether a private key has begun and not ended after this line,
// if inside says the same of what is before it. Only the last edge in it matters, and
// the edge that contains the last BEGIN, END, PuTTY- or Private-MAC in it is that
// edge, so the rule only has to look there.
func InPrivateKey(line string, inside bool) bool {
	if !MayBeKeyEdge(line) {
		return inside
	}
	last := -1
	for _, part := range []string{"BEGIN", "END", "PuTTY-", "Private-MAC"} {
		if at := strings.LastIndex(line, part); at > last {
			last = at
		}
	}
	if from := max(0, last-8); last >= 0 {
		if m := keyEdgeRE.FindStringSubmatchIndex(line[from:]); m != nil && m[0] <= last-from && last-from < m[1] {
			return m[2] >= 0
		}
	}
	for _, m := range keyEdgeRE.FindAllStringSubmatchIndex(line, -1) {
		inside = m[2] >= 0
	}
	return inside
}

// EndsPrivateKey reports whether a private key that began before this line ends in it.
func EndsPrivateKey(line string) bool {
	if !MayBeKeyEdge(line) {
		return false
	}
	m := keyEdgeRE.FindStringSubmatchIndex(line)
	return m != nil && m[2] < 0
}

// Follows says what of a secret is on the lines after one that ends with its name.
type Follows int

const (
	FollowsNothing Follows = iota
	// FollowsValue is a value on the next line, FollowsList one up to a ], and
	// FollowsBlock one on the lines that are indented more.
	FollowsValue
	FollowsList
	FollowsBlock
	// FollowsPair is a line such as "value: x" after one such as "name: password".
	FollowsPair
)

var (
	followedRE = regexp.MustCompile(`(?:\\*["'])?\s*(?:(?:=>|:=|={1,3}|:)\s*([|>][-+\d]*|\[|\\*["'])?|[,;]?)\s*$`)
	pairNameRE = regexp.MustCompile(`(?i)\b(?:name|key)(?:\\*["'])?\s*[:=]\s*(?:\\*["'])?$`)
	endNameRE  = regexp.MustCompile(secretName + `$`)
)

// mayBeFollowed is a fast check that is false for most lines after which nothing follows.
func mayBeFollowed(line string) bool {
	// Only these, and digits after some of them, can come after the name.
	const between = " \t\r\n\f\\\"'=>:|[+-,;"
	name := strings.TrimRight(line, between)
	if name == "" {
		return false
	}
	if c := name[len(name)-1]; !isWordChar(c) && c != ']' && c < utf8.RuneSelf {
		return false // No name ends with that.
	}
	lower := &logLine{text: lowerASCII(line)}
	if !lower.has(nameParts...) {
		return false
	}
	// Without one of these at the end, only a pair is left.
	return strings.ContainsAny(line[len(strings.TrimRight(name, between+"0123456789")):], ":=") || lower.has("name", "key")
}

// Next returns what follows a line. Its value is then not in it.
func Next(line string) Follows {
	const enough = 256
	line = line[max(0, len(line)-enough):]
	if !mayBeFollowed(line) {
		return FollowsNothing
	}
	end := followedRE.FindStringSubmatchIndex(line)
	if end == nil {
		return FollowsNothing
	}
	name := endNameRE.FindStringIndex(line[:end[0]])
	if name == nil || otherNameRE.MatchString(line[:end[0]]) {
		return FollowsNothing
	}
	opened := ""
	if end[2] >= 0 {
		opened = line[end[2]:end[3]]
	}
	switch {
	case !strings.ContainsAny(line[end[0]:], ":="):
		if pairNameRE.MatchString(line[:name[0]]) {
			return FollowsPair
		}
		return FollowsNothing
	case opened == "[":
		return FollowsList
	case strings.HasPrefix(opened, "|"), strings.HasPrefix(opened, ">"):
		return FollowsBlock
	}
	return FollowsValue
}

var (
	logAuthRE = regexp.MustCompile(`(?i)(?:\b|\\[nrtbf])(?:bearer|basic) ([\w.~+/=-]{16,})`)
	basicRE   = regexp.MustCompile(`(?i)(?:\b|\\[nrtbf])basic ([A-Za-z0-9+/]{8,}={0,2})`)
)

type logLine struct {
	text    string
	removed int

	// With offsets, text is what escaped says without escapes, and they say where each
	// of its bytes is there.
	escaped string
	offsets []int
}

// span is a part of the line, from start to before end.
type span struct{ start, end int }

// remove replaces the spans, which are in order and don't overlap.
func (l *logLine) remove(spans []span) {
	if len(spans) == 0 {
		return
	}
	l.removed += len(spans)
	if l.offsets == nil {
		l.text = without(l.text, spans)
		return
	}
	for i, s := range spans {
		spans[i] = span{l.offsets[s.start], l.offsets[s.end]}
	}
	l.escaped = without(l.escaped, spans)
	l.text, l.offsets = unescape(l.escaped)
}

func without(text string, spans []span) string {
	var out strings.Builder
	next := 0
	for _, s := range spans {
		out.WriteString(text[next:s.start])
		out.WriteString(placeholder)
		next = s.end
	}
	out.WriteString(text[next:])
	return out.String()
}

// replace removes a group of each match, if it is a secret.
func (l *logLine) replace(re *regexp.Regexp, group int, secret func(string) bool) {
	var spans []span
	for _, m := range re.FindAllStringSubmatchIndex(l.text, -1) {
		s := span{m[2*group], m[2*group+1]}
		if s.start < 0 {
			continue
		}
		if value := l.text[s.start:s.end]; value != "" && value != placeholder && (secret == nil || secret(value)) {
			spans = append(spans, s)
		}
	}
	l.remove(spans)
}

// keys removes private keys, and what looks like a line of one.
func (l *logLine) keys() {
	if MayBeKeyEdge(l.text) {
		l.replace(privateKeyRE, 0, nil)
	}
	var spans []span
	for _, m := range base64RunRE.FindAllStringIndex(l.text, -1) {
		s := l.text[m[0]:m[1]]
		var before, after byte
		if m[0] > 0 {
			before = l.text[m[0]-1]
		}
		if m[1] < len(l.text) {
			after = l.text[m[1]]
		}
		switch {
		case len(s) > 80, strings.IndexByte("_-.", before) >= 0 && before != 0, strings.IndexByte("_-", after) >= 0 && after != 0:
		case !strings.ContainsAny(s, "0123456789"), strings.ToLower(s) == s, strings.ToUpper(s) == s:
		case strings.TrimLeftFunc(l.text[m[1]:], unicode.IsSpace) != "" && strings.Count(s, "/") > 6:
			// It is rather a path.
		default:
			spans = append(spans, span{m[0], m[1]})
		}
	}
	l.remove(spans)
}

// addresses removes passwords in addresses that have characters in them with which an
// address ends elsewhere. Without escapes, those that had some are left.
func (l *logLine) addresses() {
	const longest = 300
	var spans []span
	for from := 0; ; {
		i := strings.Index(l.text[from:], "://")
		if i < 0 {
			break
		}
		start := from + i + len("://")
		from = start
		rest := l.text[start:min(len(l.text), start+longest)]
		at := strings.IndexByte(rest, '@')
		if end := strings.IndexAny(rest, "/\r\n"); at < 0 || end >= 0 && end < at {
			continue
		}
		user := rest[:at]
		strange := strings.IndexAny(user, " \t\"'<>`")
		if strange < 0 {
			if l.offsets == nil || user == gitUser || user == placeholder {
				continue // URL can do it.
			}
		} else {
			name, password, found := strings.Cut(user, ":")
			if !found || len(name) > strange || portRE.MatchString(password) {
				continue
			}
		}
		end := start + at
		if i := strings.IndexAny(l.text[end:], " \t\r\n\"'<>`\\"); i >= 0 {
			end += i
		} else {
			end = len(l.text)
		}
		spans = append(spans, span{start, end})
		from = end
	}
	l.remove(spans)
}

var portRE = regexp.MustCompile(`^\d{1,5}(?:\W|$)`)

// named removes the values of what has a name such as password.
func (l *logLine) named() {
	if lower := (&logLine{text: lowerASCII(l.text)}); !lower.has(nameParts...) {
		return
	}
	var spans []span
	var in quotes
	for from := 0; from < len(l.text); {
		m := secretNameRE.FindStringSubmatchIndex(l.text[from:])
		if m == nil {
			break
		}
		for i := range m {
			if m[i] >= 0 {
				m[i] += from
			}
		}
		from = m[3]
		in.read(l.text, m[2])
		value, found := l.value(m, &in)
		if !found {
			continue
		}
		if first := len(spans) - 1; first >= 0 && value.start < spans[first].end {
			continue
		}
		spans = append(spans, value)
		from = max(from, value.end)
		in.read(l.text, value.start) // The quote before it is closed after it.
		in.at, in.before = max(in.at, from), 0
	}
	l.remove(spans)
}

// The groups of secretNameRE: a quote after the name, what is between the name and the
// value, and a quote before the value.
const (
	quotedName = 2 + iota
	assigned
	pair
	comma
	tag
	is
	quoted
)

// nameMatch is a match of secretNameRE.
type nameMatch []int

func (m nameMatch) has(group int) bool { return m[2*group] >= 0 }

func (m nameMatch) of(text string, group int) string {
	if !m.has(group) {
		return ""
	}
	return text[m[2*group]:m[2*group+1]]
}

// hasValue reports whether what is between the name and what follows makes that its value.
func (m nameMatch) hasValue(text string) bool {
	name := m.of(text, 1)
	flag := strings.HasPrefix(name, "-")
	switch {
	case otherNameRE.MatchString(name):
		return false
	case m.has(comma):
		return flag || m.has(quotedName)
	case m.has(tag):
		return m.has(quotedName) || m[2] > 0 && (text[m[2]-1] == '<' || text[m[2]-1] == ':')
	case m.has(assigned), m.has(pair), m.has(is):
		return true
	}
	// Only flags have their value after a space, and passwords in SQL.
	return flag || strings.HasPrefix(m.of(text, quoted), "'") && passwordNameRE.MatchString(name)
}

// value returns what m is the name of, if it is a secret.
func (l *logLine) value(m nameMatch, in *quotes) (span, bool) {
	if !m.hasValue(l.text) {
		return span{}, false
	}
	name, start := m.of(l.text, 1), m[1]
	var end int
	switch rest := l.text[start:]; {
	case m.has(quoted):
		end = quoteEnd(l.text, start, l.text[start-1], len(m.of(l.text, quoted))-1)
	case strings.HasPrefix(rest, "["):
		start++
		if end = strings.IndexByte(l.text[start:], ']') + start; end < start {
			end = len(l.text)
		}
	case strings.HasPrefix(rest, "{") && m.of(l.text, assigned) != "=" && objectRE.MatchString(rest):
		inner := objectValueRE.FindStringSubmatchIndex(rest)
		if inner == nil {
			return span{}, false // Its parts have names of their own.
		}
		start += inner[1]
		if inner[2] >= 0 {
			end = quoteEnd(l.text, start, l.text[start-1], inner[3]-inner[2]-1)
		} else {
			end = l.valueEnd("", start, in, ",}")
		}
	case strings.HasPrefix(rest, "{") && strings.IndexByte(rest, '}') > 1:
		start++ // ODBC has braces around passwords.
		end = start + strings.IndexByte(rest, '}') - 1
	default:
		if end = l.plainEnd(m, name, start, in); end <= start {
			return span{}, false
		}
	}
	value := l.text[start:end]
	switch {
	case noSecretRE.MatchString(value), value == placeholder, countNameRE.MatchString(name) && countRE.MatchString(value):
		return span{}, false
	}
	return span{start, end}, true
}

// plainEnd returns where a value without quotes ends, or 0 if it is none.
func (l *logLine) plainEnd(m nameMatch, name string, start int, in *quotes) int {
	line := l.text[start:in.end(l.text, start, start+enoughWords)]
	separator := m.of(l.text, assigned)
	if trimmed := strings.TrimRight(separator, " \t"); trimmed != separator && strings.HasSuffix(trimmed, ":") &&
		isProse(name, line, l.text[:m[2]]) {
		return 0
	}
	stops := ""
	switch {
	case m.has(tag):
		stops = "<"
	case m.has(quotedName):
		stops = ",}]"
	}
	end := l.valueEnd(name, start, in, stops)
	value := l.text[start:end]
	if m.has(is) && !isStrange(value) || strings.HasPrefix(name, "-") && strings.HasPrefix(value, "--") || !hasLetterOrDigit(value) {
		return 0
	}
	if stops == "" {
		end += more(name, value, line)
	}
	return end
}

// enoughWords is how much of what follows a name says whether it is a sentence.
const enoughWords = 300

// more returns how long the other words are that belong to a value without quotes.
func more(name, value, line string) (size int) {
	rest := line[min(len(value), len(line)):]
	if !strings.HasPrefix(rest, " ") {
		return 0
	}
	for at := 0; at < len(rest); {
		word := rest[at:]
		word = word[len(word)-len(strings.TrimLeft(word, " \t")):]
		at = len(rest) - len(word)
		if i := strings.IndexAny(word, " \t"); i >= 0 {
			word = word[:i]
		}
		if word == "" || pairRE.MatchString(word) {
			break
		}
		at += len(word)
		if phraseNameRE.MatchString(name) || isStrange(word) {
			size = at
		}
	}
	return size
}

// isStrange reports whether a word is rather a secret than one of a sentence.
func isStrange(word string) bool {
	const shortest = 8
	word = strings.ReplaceAll(word, placeholder, "")
	return len(word) >= shortest && !strings.HasPrefix(word, "/") && !strings.Contains(word, "://") &&
		strings.ContainsAny(word, "0123456789") && strings.ToLower(word) != word && strings.ToUpper(word) != word
}

func isWordChar(c byte) bool {
	return c == '_' || isDigit(c) || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func hasLetterOrDigit(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}

// quotes are those that are open at a place of a text, the inner ones last. Quotes in
// quotes have more backslashes.
type quotes struct {
	open []quote
	at   int
	// before is how many backslashes are right before at.
	before int
}

type quote struct {
	char        byte
	backslashes int
}

// read goes on up to end.
func (q *quotes) read(text string, end int) {
	for ; q.at < end; q.at++ {
		c := text[q.at]
		if c == '\\' {
			q.before++
			continue
		}
		before := q.before
		q.before = 0
		if c != '"' && c != '\'' || c == '\'' && isApostrophe(text, q.at) {
			continue
		}
		if i := q.closes(c, before); i >= 0 {
			q.open = q.open[:i]
		} else {
			q.open = append(q.open, quote{c, before})
		}
	}
}

// closes returns which of the open quotes this one closes, or -1.
func (q *quotes) closes(char byte, backslashes int) int {
	for i, open := range q.open {
		if open.char == char && backslashes <= open.backslashes {
			return i
		}
	}
	return -1
}

// end returns where the line or the quotes around a value end, or most.
func (q *quotes) end(text string, start, most int) int {
	before := 0
	for i := start; i < min(len(text), most); i++ {
		switch c := text[i]; c {
		case '\\':
			before++
			continue
		case '\r', '\n':
			return i
		case '"', '\'':
			if q.closes(c, before) >= 0 {
				return i - before
			}
		}
		before = 0
	}
	return min(len(text), most)
}

func isApostrophe(text string, i int) bool {
	return i > 0 && i+1 < len(text) && isWordChar(text[i-1]) && isWordChar(text[i+1])
}

// quoteEnd returns where the text ends that starts after a quote with this many
// backslashes.
func quoteEnd(text string, start int, quote byte, backslashes int) int {
	before := 0
	for i := start; i < len(text); i++ {
		switch text[i] {
		case '\\':
			before++
			continue
		case quote:
			if backslashes == 0 && before%2 == 0 {
				return i
			}
			if backslashes > 0 && before <= backslashes {
				return i - before
			}
		}
		before = 0
	}
	return len(text)
}

// valueEnd returns where a value without quotes ends.
func (l *logLine) valueEnd(name string, start int, in *quotes, stops string) int {
	header := headerNameRE.MatchString(name)
	most := len(l.text)
	if !header {
		if i := strings.IndexAny(l.text[start:], " \t\r\n"+stops); i >= 0 {
			most = start + i
		}
	}
	// The scheme and the parts of a cookie have spaces between them.
	rest := l.text[start:in.end(l.text, start, most)]
	if !header {
		if m := nextNameRE.FindStringIndex(rest); m != nil {
			rest = rest[:m[0]]
		}
	}
	return start + len(strings.TrimRight(rest, ` \)]},;`))
}

// isProse reports whether what follows "name: " is a sentence and no value, such
// as in "invalid token: expired".
func isProse(name, line, before string) bool {
	words := strings.Fields(line)
	if len(words) == 0 || strings.HasSuffix(before, "non-existent ") {
		return true // Kubernetes names the keys that a Secret doesn't have.
	}
	first := strings.ToLower(strings.Trim(words[0], `.,;:!?()"'`))
	const near = 6
	for _, word := range words[1:min(len(words), near)] {
		if isStrange(word) && !pairRE.MatchString(word) {
			return false
		}
	}
	switch {
	case cookieNameRE.MatchString(name):
		return said[first] && !strings.Contains(line, "=")
	case said[first]:
		return true
	case passwordNameRE.MatchString(name):
		return false
	case causeRE.MatchString(words[0]):
		return true
	case headerNameRE.MatchString(name):
		return false
	}
	const small = 3
	return len(first) <= small && countRE.MatchString(first) ||
		wordRE.MatchString(words[0]) && len(words) > 1 && lowerWordRE.MatchString(words[1])
}

// ibanLengths are the lengths of the IBANs of each country.
var ibanLengths = func() map[string]int {
	out := map[string]int{}
	for length, countries := range map[int]string{
		15: "NO", 16: "BE", 18: "DK FI FO GL NL", 19: "MK SI", 20: "AT BA EE KZ LT LU XK", 21: "CH HR LI LV",
		22: "BG BH DE GB GE IE ME RS", 23: "AE GI IL IQ TL", 24: "AD CZ ES MD PK RO SA SE SK TN VG", 25: "PT ST",
		26: "IS TR", 27: "FR GR IT MC MR SM", 28: "AL AZ BY CY DO GT HU LB PL SV", 29: "BR EG PS QA UA", 30: "JO KW MU", 31: "MT SC",
	} {
		for country := range strings.FieldsSeq(countries) {
			out[country] = length
		}
	}
	return out
}()

func (l *logLine) ibans() {
	var spans []span
	for from := 0; from < len(l.text); {
		m := ibanRE.FindStringIndex(l.text[from:])
		if m == nil {
			break
		}
		start := from + m[0]
		from = start + 1
		if end := ibanEnd(l.text, start); end > 0 {
			spans = append(spans, span{start, end})
			from = end
		}
	}
	l.remove(spans)
}

// ibanEnd returns where the IBAN that starts here ends, or 0 if there is none.
func ibanEnd(text string, start int) int {
	length := ibanLengths[text[start:start+2]]
	var compact []byte
	i := start
	for ; i < len(text) && len(compact) < length; i++ {
		switch c := text[i]; {
		case c >= '0' && c <= '9', c >= 'A' && c <= 'Z':
			compact = append(compact, c)
		case c != ' ' && c != '-':
			return 0
		}
	}
	if length == 0 || len(compact) < length {
		return 0
	}
	// The country and the check digits go to the end, and letters count from 10.
	rest := 0
	for _, c := range append(compact[4:], compact[:4]...) {
		if c >= 'A' {
			rest = (rest*100 + int(c-'A') + 10) % 97
		} else {
			rest = (rest*10 + int(c-'0')) % 97
		}
	}
	if rest != 1 {
		return 0
	}
	return i
}

func (l *logLine) cards() {
	var spans []span
	for _, m := range digitsRE.FindAllStringIndex(l.text, -1) {
		// The digits after the point of a number look like a card's.
		fraction := m[0] > 1 && l.text[m[0]-1] == '.' && isDigit(l.text[m[0]-2])
		var groups []span
		for i := m[0]; i < m[1]; i++ {
			if i == m[0] || !isDigit(l.text[i-1]) {
				groups = append(groups, span{i, i})
			}
			if isDigit(l.text[i]) {
				groups[len(groups)-1].end = i + 1
			}
		}
		if fraction {
			groups = groups[1:]
		}
		for first := 0; first < len(groups); first++ {
			var digits string
			for last := first; last < len(groups) && len(digits) < 16; last++ {
				g := groups[last]
				size := g.end - g.start
				if last > first && (size < 4 || size > 6) || len(digits)+size > 16 {
					break // No card is longer, and a longer one isn't copied.
				}
				digits += l.text[g.start:g.end]
				if isCard(digits) {
					spans = append(spans, span{groups[first].start, g.end})
					first = last
					break
				}
			}
		}
	}
	l.remove(spans)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// cardRE has the first digits and the lengths of Visa, Mastercard, American
// Express, Discover, Diners Club, JCB and UnionPay.
var cardRE = regexp.MustCompile(`^(?:4\d{15}|5[1-5]\d{14}|2(?:22[1-9]|2[3-9]\d|[3-6]\d\d|7[01]\d|720)\d{12}|3[47]\d{13}` +
	`|6(?:011|5\d\d|4[4-9]\d|2\d\d)\d{12}|3(?:0[0-5]|[68]\d)\d{11}|35(?:2[89]|[3-8]\d)\d{12})$`)

func isCard(digits string) bool {
	if !cardRE.MatchString(digits) {
		return false
	}
	sum := 0
	for i := range len(digits) {
		d := int(digits[len(digits)-1-i] - '0')
		if i%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}
