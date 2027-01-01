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
	"strings"
	"unicode"
	"unicode/utf8"
)

// What Line returns instead of a line.
const (
	LeftOutBinary  = "[A line with binary data was left out]"
	LeftOutUnclear = "[A line with control characters was left out, because it couldn't be cleaned]"
)

// Line is Log for a line as a container wrote it: it also removes colours and other
// control characters. It says too how many times it looked for secrets. Line ends stay.
//
// Colours can be inside of a secret or right before it. Which of the two it is decides
// whether the parts belong together, and can be another one for each of them. So the line
// is only used if the same is left of it in all of its readings. Equal numbers don't say
// that: each reading can remove another secret.
func Line(raw string) (text string, n, times int) {
	if isBinary(raw) {
		return LeftOutBinary, 0, 0
	}
	if swallowsRE.MatchString(raw) {
		return LeftOutUnclear, 0, 0
	}
	unwrapped, hasSeq, unfinished := stringSequence(raw)
	if unfinished {
		return LeftOutUnclear, 0, 0
	}
	all := readings(strings.ToValidUTF8(raw, "\uFFFD"))
	if all == nil {
		return LeftOutUnclear, 0, 0
	}
	text, n = Log(all[0])
	for i, reading := range all[1:] {
		if other, m := Log(reading); m != n || withoutSpaces(other) != withoutSpaces(text) {
			return LeftOutUnclear, 0, i + 2
		}
	}
	if hasSeq {
		if _, m := Log(WithoutControls(strings.ToValidUTF8(unwrapped, "\uFFFD"), " ")); m != n {
			return LeftOutUnclear, 0, len(all) + 1
		}
	}
	return text, n, len(all)
}

// swallowsRE is an ESC that takes the first letter of a word with it in a terminal. It can
// be a secret or its name, which isn't recognised without that letter. ESC c clears the
// screen, and is often right before a line.
var swallowsRE = regexp.MustCompile(`\x1b(?:[A-OQ-WYZabd-z]\w|cred|[()][C-Za-z]\w)`)

// maxInWord is how many control characters a word can have between its other ones. Each
// doubles the number of readings.
const maxInWord = 4

// readings returns what a line says without its control characters, if each of those in a
// word separates what is around it or not. In the first one, none does. It returns nil
// when there are too many, or some that hide others.
func readings(text string) []string {
	const control = '\x00'
	marked := WithoutControls(text, string(control))
	if strings.IndexByte(marked, control) < 0 {
		return []string{marked}
	}
	// Those at the edge of a word change nothing, and some in a row are like one.
	var parts []string
	var in []int // which one in its word is after each part, or 0 at the edge of a word
	most, start, n := 0, 0, 0
	for i := 0; i < len(marked); {
		if marked[i] != control {
			i++
			continue
		}
		end := i
		for end < len(marked) && marked[end] == control {
			end++
		}
		part := marked[start:i]
		if strings.ContainsFunc(part, unicode.IsSpace) {
			n = 0
		}
		last, _ := utf8.DecodeLastRuneInString(part)
		next, _ := utf8.DecodeRuneInString(marked[end:])
		parts = append(parts, part)
		if i == 0 || end == len(marked) || unicode.IsSpace(last) || unicode.IsSpace(next) {
			in = append(in, 0)
		} else {
			n++
			in = append(in, n)
			most = max(most, n)
		}
		start, i = end, end
	}
	if most > maxInWord {
		return nil
	}
	out := make([]string, 0, 1<<most)
	for separate := range 1 << most {
		var b strings.Builder
		b.Grow(len(marked))
		for i, part := range parts {
			b.WriteString(part)
			if in[i] > 0 && separate&(1<<(in[i]-1)) != 0 {
				b.WriteByte(' ')
			}
		}
		b.WriteString(marked[start:])
		out = append(out, b.String())
	}
	if WithoutControls(out[0], "") != out[0] {
		return nil // Without them, other ones appear.
	}
	return out
}

func withoutSpaces(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

// isBinary tells whether a line isn't text.
func isBinary(s string) bool {
	strange := 0
	for i, r := range s {
		switch {
		case r == 0:
			return true
		case r == utf8.RuneError && !strings.HasPrefix(s[i:], "\uFFFD"), unicode.IsControl(r) && !strings.ContainsRune("\t\r\n\x1b\b", r):
			strange++
		}
	}
	return strange > 0 && strange*10 > len(s)
}

// escapedRE are control characters and colours as others write them, such as in JSON or a
// URL. Spaces and line ends aren't among them.
var escapedRE = regexp.MustCompile(`(?i)(?:\\+(?:u001b|u\{0*1b\}|U0000001b|x1b|x\{0*1b\}|0{0,2}33|e)|%(?:25)*1b|&#(?:x0*1b|0*27);|#033|\^\[|␛|<(?:1b|esc)>)(?:(?:\[|\\+(?:u005b|x5b)|%(?:25)*5b)(?:[0-?]|%(?:25)*3b)*[ -/]*[@-~]|[()][0AB])` +
	`|\\+u(?:00(?:0[0-8bcef]|1[0-9a-f]|7f|8[0-9a-f]|9[0-9a-f]|ad)|200[b-f]|202[a-e]|20[67][0-9a-f]|feff|fe0[0-9a-f]|034f)` +
	`|\\+x(?:0[0-8bcef]|1[0-9a-f]|7f)|%(?:25)*(?:0[0-8bcef]|1[0-9a-f]|7f)`)

// hasEscaped tells fast whether something in s can begin like escapedRE or bareRE. Most lines with
// escapes only have other ones.
func hasEscaped[T string | []byte](s T) bool {
	for i := range len(s) - 1 {
		next := s[i+1]
		switch s[i] {
		case '\\':
			if strings.IndexByte("uUxX03eE", next) >= 0 {
				return true
			}
		case '%':
			if strings.IndexByte("0127", next) >= 0 {
				return true
			}
		case '&':
			if next == '#' {
				return true
			}
		case '[', '#', '^', '<', 0xe2:
			if strings.IndexByte("0123456789m[eE\x90", next) >= 0 {
				return true
			}
		}
	}
	return false
}

var (
	// bareRE is what is left of a colour without its ESC, or with another character for it,
	// and of what tput and grep write next to one.
	bareRE = regexp.MustCompile(`(?:(?:[\x{FFFD}←]?\(B)?[\x{FFFD}←]?\[(\d{1,3}(?:;\d{1,3})*)m|(?:\(B|[\x{FFFD}←])\[m|\[m\[K)(?:[\x{FFFD}←]?\[K)?`)
	// closedRE is the rest of something else in brackets, such as [5m], [31ms], [0m, 5m] and
	// [main]. It is too short for a token.
	closedRE = regexp.MustCompile(`^(?:[\w³µ/%., -]|:\d){0,12}:?\]`)
	resetRE  = regexp.MustCompile(`^(?:0|2[2-9]|[34]9)$`)
)

// withoutBare replaces the colours that have no ESC.
func withoutBare(s, with string) string {
	var out strings.Builder
	start, open := 0, false
	for _, at := range bareRE.FindAllStringSubmatchIndex(s, -1) {
		reset := at[2] < 0 || resetRE.MatchString(s[at[2]:at[3]])
		if (!reset || !open) && closedRE.MatchString(s[at[1]:]) {
			continue
		}
		open = !reset
		out.WriteString(s[start:at[0]])
		out.WriteString(with)
		start = at[1]
	}
	out.WriteString(s[start:])
	return out.String()
}

// MayHaveControls is a fast check that is false for most lines in which WithoutControls
// changes nothing.
func MayHaveControls[T string | []byte](s T) bool {
	if hasEscaped(s) {
		return true
	}
	for i := range len(s) {
		if c := s[i]; c < ' ' && c != '\t' && c != '\r' && c != '\n' || c > '~' {
			return true
		}
	}
	return false
}

// HasControls reports whether s has real control characters or invisible Unicode
// characters (other than tabs and line ends), or written escape sequences. Unlike
// MayHaveControls, it is false for ordinary text with non-ASCII letters, ordinary emoji,
// numbers in brackets, or comparisons.
func HasControls(s string) bool {
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b < ' ' && b != '\t' && b != '\r' && b != '\n' || b == 0x7f {
				return true
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if isInvisible(r) {
			return true
		}
		i += size
	}
	if !hasEscaped(s) {
		return false
	}
	return escapedRE.MatchString(s) || bareRE.MatchString(s) && withoutBare(s, "") != s
}

func isInvisible(r rune) bool {
	return r < 0x20 && r != '\t' && r != '\r' && r != '\n' ||
		r >= 0x7f && r <= 0x9f || r == 0x2028 || r == 0x2029 ||
		unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// stringSequence looks for OSC (ESC ]) and DCS/SOS/PM/APC (ESC P, X, ^, _) sequences.
// It reports whether any is unfinished, and otherwise returns s with their delimiters
// replaced by spaces so their content can be checked for secret names.
func stringSequence(s string) (unwrapped string, has, unfinished bool) {
	if strings.IndexByte(s, '\x1b') < 0 {
		return "", false, false
	}
	var out strings.Builder
	start := 0
	for i := 0; i+1 < len(s); {
		if s[i] != '\x1b' {
			i++
			continue
		}
		kind := s[i+1]
		if kind != ']' && kind != 'P' && kind != 'X' && kind != '^' && kind != '_' {
			i += 2
			continue
		}
		j := i + 2
		for j < len(s) && s[j] != '\x1b' && (kind != ']' || s[j] != 0x07) {
			j++
		}
		var end int
		switch {
		case kind == ']' && j < len(s) && s[j] == 0x07:
			end = j + 1
		case j+1 < len(s) && s[j] == '\x1b' && s[j+1] == '\\':
			end = j + 2
		default:
			return "", true, true
		}
		if !has {
			out.Grow(len(s))
			has = true
		}
		out.WriteString(s[start:i])
		out.WriteByte(' ')
		out.WriteString(s[i+2 : j])
		out.WriteByte(' ')
		i, start = end, end
	}
	if !has {
		return "", false, false
	}
	out.WriteString(s[start:])
	return out.String(), true, false
}

// WithoutControls replaces what can't be seen, and what changes how the rest is shown.
func WithoutControls(s, with string) string {
	// Sequences of terminals begin with ESC or with CSI, and are the only ones that
	// explain what follows them.
	if strings.IndexByte(s, '\x1b') >= 0 || strings.Contains(s, "\u009b") {
		s = stripEscapes(s, with)
	}
	if hasEscaped(s) {
		s = withoutBare(escapedRE.ReplaceAllLiteralString(s, with), with)
	}
	printable := true
	for i := range len(s) {
		if c := s[i]; c != '\t' && c != '\n' && (c < ' ' || c > '~') {
			printable = false
			break
		}
	}
	if printable {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\r':
			out.WriteByte(' ')
		case r == '\t', r == '\n':
			out.WriteRune(r)
		case r < 0x20 || r >= 0x7f && r <= 0x9f || r == 0x2028 || r == 0x2029 ||
			unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point):
			out.WriteString(with)
		case unicode.IsSpace(r):
			out.WriteByte(' ')
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}

// stripEscapes replaces the sequences of terminals in s, such as those for colours, with with.
func stripEscapes(s, with string) string {
	var out strings.Builder
	out.Grow(len(s))
	start := 0
	for i := 0; i < len(s); {
		end, ok := escapeAt(s, i)
		if !ok {
			i++
			continue
		}
		out.WriteString(s[start:i])
		out.WriteString(with)
		i, start = end, end
	}
	out.WriteString(s[start:])
	return out.String()
}

// escapeAt returns where the sequence of terminals at i ends, if there is one. An
// incomplete CSI is the ESC and the [, as the alternative for one character matches both.
func escapeAt(s string, i int) (int, bool) {
	if s[i] == '\x1b' {
		if i+1 >= len(s) {
			return i + 1, true
		}
		switch s[i+1] {
		case '[':
			if end, ok := scanCSI(s, i+2); ok {
				return end, true
			}
			return i + 2, true
		case ']':
			j := i + 2
			for j < len(s) && s[j] != 0x07 && s[j] != '\x1b' {
				j++
			}
			if j < len(s) && s[j] == 0x07 {
				j++
			} else if j+1 < len(s) && s[j] == '\x1b' && s[j+1] == '\\' {
				j += 2
			}
			return j, true
		case 'P', 'X', '^', '_':
			j := i + 2
			for j < len(s) && s[j] != '\x1b' {
				j++
			}
			if j+1 < len(s) && s[j] == '\x1b' && s[j+1] == '\\' {
				j += 2
			}
			return j, true
		default:
			j := scanRange(s, i+1, 0x20, 0x2f)
			if j < len(s) && 0x30 <= s[j] && s[j] <= 0x7e {
				return j + 1, true
			}
			return i + 1, true
		}
	}
	if s[i] == 0xc2 && i+1 < len(s) && s[i+1] == 0x9b {
		return scanCSI(s, i+2)
	}
	return 0, false
}

// scanCSI returns where a CSI that begins at i ends, if it has an end.
func scanCSI(s string, i int) (int, bool) {
	j := scanRange(s, i, 0x30, 0x3f)
	j = scanRange(s, j, 0x20, 0x2f)
	if j < len(s) && 0x40 <= s[j] && s[j] <= 0x7e {
		return j + 1, true
	}
	return 0, false
}

func scanRange(s string, i int, lo, hi byte) int {
	for i < len(s) && lo <= s[i] && s[i] <= hi {
		i++
	}
	return i
}
