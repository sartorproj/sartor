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

package datadog

import (
	"regexp"
	"strings"
)

const redacted = "REDACTED"

// secretNames are parts of the names of settings and fields that have credentials.
const secretNames = `pass(?:word|wd|phrase)?|pwd|secret|token|api[_-]?key|app[_-]?key|access[_-]?key|private[_-]?key|account[_-]?key|credentials?|signature|\bsig|cookie|session[_-]?id`

// sensitive are what is removed from logs, in this order. Only the first group is, or
// everything if there is none.
var sensitive = []struct {
	re *regexp.Regexp
	// valid is for numbers that have a check digit.
	valid func(string) bool
}{
	{re: regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)},
	// A key that is logged line by line.
	{re: regexp.MustCompile(`(?m)^\s*([A-Za-z0-9+/]{40,}={0,2})\s*$`)},
	{re: regexp.MustCompile(`(?i)\bauthorization["']?\s*[:=]\s*["']?([^"'\r\n]+)`)},
	{re: regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+([\w.~+/=-]{8,})`)},
	{re: regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://([^\s"'<>]*)@`)},
	{re: regexp.MustCompile(`\beyJ[\w-]+\.[\w-]+(?:\.[\w-]*)*`)},
	{re: regexp.MustCompile(`\b(?:gh[a-z]_|github_pat_|gl[a-z]{2,4}-|xox[a-z]-|xapp-|whsec_|sk-|[srp]k_(?:live|test)_|npm_|hf_|AIza)[\w.-]{8,}`)},
	{re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{re: regexp.MustCompile(`(?i)(?:` + secretNames + `)[\w-]*\\?["']?\s*[:=]\s*(?:\\"((?:[^"\\]|\\[^"])+)|"((?:[^"\\]|\\.)+)|'([^']+)|([^\s"'\\&,;]+))`)},
	{re: regexp.MustCompile(`(?i)[\w.%+-]+@[a-z0-9-]+(?:\.[a-z0-9-]+)+`)},
	{re: regexp.MustCompile(`\b[A-Z]{2}\d{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,3})?\b`), valid: isIBAN},
	{re: regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`), valid: isCard},
}

// redact returns text without what looks like a credential or personal data, and how
// many values were removed. It can't find everything.
func redact(text string) (string, int) {
	count := 0
	for _, s := range sensitive {
		matches := s.re.FindAllStringSubmatchIndex(text, -1)
		if len(matches) == 0 {
			continue
		}
		var out strings.Builder
		end := 0
		for _, m := range matches {
			from, to := m[0], m[1]
			for i := 2; i < len(m); i += 2 {
				if m[i] >= 0 {
					from, to = m[i], m[i+1]
				}
			}
			value := text[from:to]
			if strings.HasPrefix(value, redacted) || (s.valid != nil && !s.valid(value)) {
				continue
			}
			out.WriteString(text[end:from] + redacted)
			end = to
			count++
		}
		text = out.String() + text[end:]
	}
	return text, count
}

func isIBAN(s string) bool {
	s = strings.ReplaceAll(s, " ", "")
	if len(s) < 15 {
		return false
	}
	rest := 0
	for _, c := range s[4:] + s[:4] {
		if c >= 'A' {
			rest = (rest*100 + int(c-'A') + 10) % 97
		} else {
			rest = (rest*10 + int(c-'0')) % 97
		}
	}
	return rest == 1
}

// isCard is the check of Luhn.
func isCard(s string) bool {
	sum, double := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] < '0' || s[i] > '9' {
			continue
		}
		digit := int(s[i] - '0')
		if double {
			if digit *= 2; digit > 9 {
				digit -= 9
			}
		}
		sum, double = sum+digit, !double
	}
	return sum%10 == 0
}
