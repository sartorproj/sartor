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

package policies

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

// Difference is a value that differs. A side without one is nil.
type Difference struct {
	Name   string `json:"name"`
	Before *Value `json:"before,omitempty"`
	After  *Value `json:"after,omitempty"`
}

// Differences returns the values that differ, by name. Guardrails have the prefix
// "guardrails.", and "writes" is whether nothing in the results stops pull requests.
// The same value from somewhere else is no difference.
func Differences(before, after Result) []Difference {
	a, b := before.values(), after.values()
	out := []Difference{}
	for name, old := range a {
		value, ok := b[name]
		switch {
		case !ok:
			out = append(out, Difference{Name: name, Before: &old})
		case !equal(old.Value, value.Value):
			out = append(out, Difference{Name: name, Before: &old, After: &value})
		}
	}
	for name, value := range b {
		if _, ok := a[name]; !ok {
			out = append(out, Difference{Name: name, After: &value})
		}
	}
	slices.SortFunc(out, func(a, b Difference) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (r *Result) values() map[string]Value {
	out := map[string]Value{"writes": {Value: true, Source: Source{Type: FromDefault}}}
	if len(r.Blocks) > 0 {
		source := Source{Type: FromDefault}
		if s := r.Blocks[0].Source; s != nil {
			source = *s
		}
		out["writes"] = Value{Value: false, Source: source}
	}
	for _, s := range r.Settings {
		out[s.Name] = s.Value
	}
	for _, g := range r.Guardrails {
		out["guardrails."+g.Name] = g.Value
	}
	return out
}

func equal(a, b any) bool {
	if x, ok := a.(string); ok {
		if y, ok := b.(string); ok {
			first, errX := ParseDuration(x)
			second, errY := ParseDuration(y)
			if errX == nil && errY == nil {
				return first == second // 7d is 168h.
			}
		}
	}
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}
