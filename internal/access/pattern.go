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

package access

import "strings"

// anything stands for any characters in the name of a cluster or namespace.
const anything = "*"

// Matches tells whether s is pattern, in which * stands for any characters.
func Matches(pattern, s string) bool {
	parts := strings.Split(pattern, anything)
	if len(parts) == 1 {
		return pattern == s
	}
	last := parts[len(parts)-1]
	s, ok := strings.CutPrefix(s, parts[0])
	if !ok || !strings.HasSuffix(s, last) {
		return false
	}
	s = strings.TrimSuffix(s, last)
	for _, part := range parts[1 : len(parts)-1] {
		_, after, found := strings.Cut(s, part)
		if !found {
			return false
		}
		s = after
	}
	return true
}

// Overlap tells whether something matches both patterns.
func Overlap(a, b string) bool {
	// possible[j] is true when what is left of a from i, and of b from j, have something in common.
	possible := make([]bool, len(b)+1)
	for i := len(a); i >= 0; i-- {
		next := possible
		possible = make([]bool, len(b)+1)
		for j := len(b); j >= 0; j-- {
			switch {
			case i == len(a) && j == len(b):
				possible[j] = true
			case i < len(a) && a[i] == '*':
				possible[j] = next[j] || j < len(b) && possible[j+1]
			case j < len(b) && b[j] == '*':
				possible[j] = possible[j+1] || i < len(a) && next[j]
			case i < len(a) && j < len(b):
				possible[j] = a[i] == b[j] && next[j+1]
			}
		}
	}
	return possible[0]
}

// IsPattern tells whether name can stand for several ones.
func IsPattern(name string) bool { return strings.Contains(name, anything) }
