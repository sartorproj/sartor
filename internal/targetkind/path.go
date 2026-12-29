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

package targetkind

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// itemPrefix starts a path that is relative to the item of Component.ForEach.
const itemPrefix = "item."

// Path names one place in a resource: field names separated by dots, and
// [name=x] for the item of a list with that name, for example
// spec.template.spec.containers[name=app].resources. There are no indexes and
// wildcards, so a path stays valid when a list is reordered, and says what to
// create when it does not exist.
type Path struct {
	raw   string
	item  bool
	steps []step
	err   error
}

// step is a field, or the item called name of the list in a field.
type step struct {
	field string
	name  string
}

var stepRE = regexp.MustCompile(`^([A-Za-z_-][A-Za-z0-9_-]*)(?:\[name=([a-z0-9]([-a-z0-9.]*[a-z0-9])?)\])?$`)

func parsePath(raw string) Path {
	p := Path{raw: raw}
	rest := raw
	if after, ok := strings.CutPrefix(rest, itemPrefix); ok {
		p.item, rest = true, after
	}
	for part := range splitSteps(rest) {
		m := stepRE.FindStringSubmatch(part)
		if m == nil {
			p.err = fmt.Errorf("invalid path %q: %q is not a field name or field[name=x]", raw, part)
			return p
		}
		p.steps = append(p.steps, step{field: m[1], name: m[2]})
	}
	return p
}

// splitSteps splits at the dots outside of brackets: container names can't
// have dots, but other names can.
func splitSteps(s string) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		start, depth := 0, 0
		for i, c := range s {
			switch c {
			case '[':
				depth++
			case ']':
				depth--
			case '.':
				if depth == 0 {
					if !yield(s[start:i]) {
						return
					}
					start = i + 1
				}
			}
		}
		yield(s[start:])
	}
}

// UnmarshalJSON keeps a syntax error for validation, which knows the field.
func (p *Path) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*p = Path{}
	if raw != "" {
		*p = parsePath(raw)
	}
	return nil
}

// MarshalJSON returns the path as it was written.
func (p Path) MarshalJSON() ([]byte, error) { return json.Marshal(p.raw) }

func (p Path) named() bool {
	return slices.ContainsFunc(p.steps, func(s step) bool { return s.name != "" })
}

// IsZero reports whether the path is not set.
func (p Path) IsZero() bool { return p.raw == "" }

func (p Path) String() string { return p.raw }

// errWrongType means that a resource does not have the structure a path expects.
var errWrongType = errors.New("unexpected type")

// lookup returns the value at the path, or nil when the path is not set, or the
// value or one of its parents is absent or null. root is the resource and item the current item of ForEach.
func (p Path) lookup(root, item map[string]any) (any, error) {
	if p.IsZero() {
		return nil, nil
	}
	var cur any = root
	if p.item {
		cur = item
	}
	at := ""
	for _, s := range p.steps {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: %w: %q is not an object", p.raw, errWrongType, strings.TrimPrefix(at, "."))
		}
		at += "." + s.field
		if cur = m[s.field]; cur == nil {
			return nil, nil
		}
		if s.name == "" {
			continue
		}
		list, ok := cur.([]any)
		if !ok {
			return nil, fmt.Errorf("%s: %w: %q is not a list", p.raw, errWrongType, strings.TrimPrefix(at, "."))
		}
		at += "[name=" + s.name + "]"
		found := findNamed(list, s.name)
		if found == nil {
			return nil, nil
		}
		cur = found
	}
	return cur, nil
}

func findNamed(list []any, name string) map[string]any {
	for _, v := range list {
		if m, ok := v.(map[string]any); ok && m["name"] == name {
			return m
		}
	}
	return nil
}

func (p Path) object(root, item map[string]any) (map[string]any, error) {
	return typed[map[string]any](p, root, item, "an object")
}

func (p Path) list(root, item map[string]any) ([]any, error) {
	return typed[[]any](p, root, item, "a list")
}

// typed returns the value at the path, or the zero value when it is absent.
func typed[T any](p Path, root, item map[string]any, want string) (T, error) {
	var zero T
	v, err := p.lookup(root, item)
	if err != nil || v == nil {
		return zero, err
	}
	t, ok := v.(T)
	if !ok {
		return zero, fmt.Errorf("%s: %w: want %s", p.raw, errWrongType, want)
	}
	return t, nil
}

// enabled reports whether the path exists and is not false.
func (p Path) enabled(root, item map[string]any) (bool, error) {
	v, err := p.lookup(root, item)
	return err == nil && v != nil && v != false, err
}

// integer returns the number at the path, or nil when it is absent.
func (p Path) integer(root, item map[string]any) (*int64, error) {
	v, err := p.lookup(root, item)
	if err != nil || v == nil {
		return nil, err
	}
	switch n := v.(type) {
	case int64:
		return &n, nil
	case float64:
		if i := int64(n); float64(i) == n {
			return &i, nil
		}
	}
	return nil, fmt.Errorf("%s: %w: want a whole number", p.raw, errWrongType)
}
