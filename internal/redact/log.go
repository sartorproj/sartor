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
	"regexp"
	"slices"
	"strings"
)

var (
	privateKeyRE = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----` +
		`(?:.*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|.*)`)
	// Each line of a key is logged on its own.
	keyLineRE = regexp.MustCompile(`(?:^|\s)([A-Za-z0-9+/]{60,76}={0,2})\s*$`)

	// net/url quotes the address it can't parse, and then a part of it again.
	quotedAddressRE = regexp.MustCompile(`\b(?:parse|invalid (?:port|userinfo|character|URL escape|host)) \\*"([^"\\]*)`)
	webhookRE       = regexp.MustCompile(`(?i)https://(?:hooks\.slack\.com|[\w.-]+\.webhook\.office\.com|discord(?:app)?\.com/api/webhooks)/[^\s"'<>\\]+`)
	dsnRE           = regexp.MustCompile(`([^\s:@/"'=]+:[^\s@"']*(?:@[^\s@"'(]*)*)@(?:tcp6?|udp|unix)\(`)

	secretNameRE = regexp.MustCompile(`(?i)([\w.-]*(?:password|passwd|passphrase|pwd|secret|token` +
		`|(?:api|access|private|secret|account)[ _.-]?key|credentials?|authorization|cookie))` +
		`(?:\\*["'])?(\s*(?:=>|:=|={1,3}|:)\s*|\s+)(\\*["'])?`)
	passwordNameRE = regexp.MustCompile(`(?i)(?:password|passwd|passphrase|pwd)$`)
	headerNameRE   = regexp.MustCompile(`(?i)(?:authorization|cookie)$`)
	nextNameRE     = regexp.MustCompile(`[&,;][\w.-]+[=:]`)
	wordRE         = regexp.MustCompile(`^[A-Za-z]+[.,;:!]?$`)
	lowerWordRE    = regexp.MustCompile(`^[a-z]+[.,;:!]?$`)
	noSecretRE     = regexp.MustCompile(`(?i)^(?:|true|false|null|<?nil>?|none|undefined|\*+)$`)

	moreTokensRE = regexp.MustCompile(`\b(?:(?:AKIA|ASIA)[A-Z0-9]{16}\b|AIza[\w-]{35}|ya29\.[\w-]{20,}|GOCSPX-[\w-]{20,}` +
		`|xox[a-z]-[\w-]{10,}|xapp-[\w-]{10,}|[srp]k_(?:live|test)_\w{10,}|whsec_[\w+/=-]{16,}|sk-[\w-]{20,}` +
		`|npm_[A-Za-z0-9]{36}|SG\.[\w-]{16,}\.[\w-]{16,})`)
	emailRE = regexp.MustCompile(`([\w.%+-]+)@[\w-]+(?:\.[\w-]+)*\.[A-Za-z]{2,}`)
	ibanRE  = regexp.MustCompile(`[A-Z]{2}[0-9]{2}(?:[ -]?[A-Z0-9]){11,30}`)
	// Digits as on a card: all together or in groups.
	digitsRE = regexp.MustCompile(`[0-9]+(?:[ -][0-9]+)*`)
)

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
	l.replace(privateKeyRE, 0, nil)
	l.replace(keyLineRE, 1, func(s string) bool {
		return strings.ContainsAny(s, "0123456789") && strings.ToLower(s) != s && strings.ToUpper(s) != s
	})
	l.replace(quotedAddressRE, 1, nil)
	l.replace(webhookRE, 0, nil)
	l.replace(dsnRE, 1, nil)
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
	l.named()
	l.replace(tokenRE, 0, nil)
	l.replace(moreTokensRE, 0, nil)
	l.replace(logAuthRE, 1, nil)
	l.replace(emailRE, 0, func(s string) bool {
		user, _, _ := strings.Cut(s, "@")
		return user != gitUser && user != placeholder
	})
	l.ibans()
	l.cards()
	return l.text, l.removed
}

var logAuthRE = regexp.MustCompile(`(?i)\b(?:bearer|basic) ([\w.~+/=-]{16,})`)

type logLine struct {
	text    string
	removed int
}

// span is a part of the line, from start to before end.
type span struct{ start, end int }

// remove replaces the spans, which are in order and don't overlap.
func (l *logLine) remove(spans []span) {
	if len(spans) == 0 {
		return
	}
	var out strings.Builder
	next := 0
	for _, s := range spans {
		out.WriteString(l.text[next:s.start])
		out.WriteString(placeholder)
		next = s.end
	}
	out.WriteString(l.text[next:])
	l.text, l.removed = out.String(), l.removed+len(spans)
}

// replace removes a group of each match, if it is a secret.
func (l *logLine) replace(re *regexp.Regexp, group int, secret func(string) bool) {
	var spans []span
	for _, m := range re.FindAllStringSubmatchIndex(l.text, -1) {
		s := span{m[2*group], m[2*group+1]}
		if value := l.text[s.start:s.end]; value != "" && value != placeholder && (secret == nil || secret(value)) {
			spans = append(spans, s)
		}
	}
	l.remove(spans)
}

// named removes the values of what has a name such as password.
func (l *logLine) named() {
	var spans []span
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
		name, separator, start := l.text[m[2]:m[3]], l.text[m[4]:m[5]], m[1]
		from = m[3]
		if strings.TrimSpace(separator) == "" && !strings.HasPrefix(name, "-") {
			continue // only a flag can have its value after a space
		}
		var end int
		if m[6] >= 0 {
			end = quoteEnd(l.text, start, m[7]-m[6]-1)
		} else {
			end = l.valueEnd(name, start)
			if strings.HasPrefix(l.text[start:], "[") && end > start {
				start++
			}
			spaced := strings.TrimRight(separator, " \t") != separator
			if spaced && l.isProse(name, start, end) {
				continue
			}
		}
		value := l.text[start:end]
		if noSecretRE.MatchString(value) || strings.HasPrefix(value, placeholder) || strings.HasPrefix(value, "{") {
			continue
		}
		spans = append(spans, span{start, end})
		from = end
	}
	l.remove(spans)
}

// quoteEnd returns where the text ends that starts after a quote with this many
// backslashes.
func quoteEnd(text string, start, backslashes int) int {
	quote := text[start-1]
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
func (l *logLine) valueEnd(name string, start int) int {
	rest := l.text[start:]
	if strings.HasPrefix(rest, "[") {
		if i := strings.IndexByte(rest, ']'); i > 0 {
			return start + i
		}
		return len(l.text)
	}
	stop := " \t\r\n\"'"
	if headerNameRE.MatchString(name) {
		stop = "\r\n\"'" // the scheme and the parts of a cookie have spaces between them
	}
	if i := strings.IndexAny(rest, stop); i >= 0 {
		rest = rest[:i]
	}
	if !headerNameRE.MatchString(name) {
		if m := nextNameRE.FindStringIndex(rest); m != nil {
			rest = rest[:m[0]]
		}
	}
	return start + len(strings.TrimRight(rest, `\)]},;`))
}

// isProse reports whether what follows "name: " is a sentence and no value, such
// as in "invalid token: expired".
func (l *logLine) isProse(name string, start, end int) bool {
	value := l.text[start:end]
	first, more, _ := strings.Cut(value, " ")
	switch {
	case headerNameRE.MatchString(name):
		return !strings.Contains(value, "=") && lowerWordRE.MatchString(first) &&
			!slices.Contains([]string{"bearer", "basic", "digest", "token", "negotiate"}, first) || first != "" && more == "" && wordRE.MatchString(first)
	case passwordNameRE.MatchString(name):
		return lowerWordRE.MatchString(value) && strings.TrimSpace(l.text[end:]) != "" && strings.HasPrefix(l.text[end:], " ")
	}
	return len(value) < 4 || wordRE.MatchString(value)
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
				if size := g.end - g.start; last > first && (size < 4 || size > 6) {
					break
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
