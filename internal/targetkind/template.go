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
	"fmt"
	"regexp"
	"strings"
)

// Template is a name with placeholders:
//
//	{name}       the name of the resource
//	{label:key}  one of its labels
//	{item.path}  a field of the current item of Component.ForEach
//	*            any characters of a name; only in PodSource.Name
type Template struct {
	raw   string
	parts []templatePart
	err   error
}

// templatePart is literal text or a placeholder.
type templatePart struct {
	text  string
	label string
	item  Path
	name  bool
}

const wildcard = "*"

var (
	placeholderRE = regexp.MustCompile(`\{([^{}]*)\}`)
	literalRE     = regexp.MustCompile(`^[a-z0-9.*-]*$`)
)

func parseTemplate(raw string) Template {
	t := Template{raw: raw}
	literal := func(s string) {
		if !literalRE.MatchString(s) && t.err == nil {
			t.err = fmt.Errorf("invalid name %q: %q can't be part of a Kubernetes name", raw, s)
		}
		if s != "" {
			t.parts = append(t.parts, templatePart{text: s})
		}
	}
	end := 0
	for _, m := range placeholderRE.FindAllStringSubmatchIndex(raw, -1) {
		literal(raw[end:m[0]])
		end = m[1]
		inner := raw[m[2]:m[3]]
		label, isLabel := strings.CutPrefix(inner, "label:")
		switch {
		case inner == "name":
			t.parts = append(t.parts, templatePart{name: true})
		case isLabel && label != "":
			t.parts = append(t.parts, templatePart{label: label})
		case strings.HasPrefix(inner, itemPrefix):
			p := parsePath(inner)
			if p.err != nil && t.err == nil {
				t.err = p.err
			}
			t.parts = append(t.parts, templatePart{item: p})
		case t.err == nil:
			t.err = fmt.Errorf("invalid name %q: unknown placeholder {%s}, want {name}, {label:key} or {item.path}", raw, inner)
		}
	}
	literal(raw[end:])
	return t
}

// UnmarshalJSON keeps a syntax error for validation, which knows the field.
func (t *Template) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*t = Template{}
	if raw != "" {
		*t = parseTemplate(raw)
	}
	return nil
}

// MarshalJSON returns the template as it was written.
func (t Template) MarshalJSON() ([]byte, error) { return json.Marshal(t.raw) }

// IsZero reports whether the template is not set.
func (t Template) IsZero() bool { return t.raw == "" }

func (t Template) String() string { return t.raw }

func (t Template) usesItem() bool {
	for _, p := range t.parts {
		if !p.item.IsZero() {
			return true
		}
	}
	return false
}

func (t Template) hasWildcard() bool { return strings.Contains(t.raw, wildcard) }

// expand fills in the placeholders. A missing value is an error: a name
// without it would match the pods of something else.
func (t Template) expand(name string, labels map[string]string, item map[string]any) (string, error) {
	var sb strings.Builder
	for _, p := range t.parts {
		value := p.text
		switch {
		case p.name:
			value = name
		case p.label != "":
			value = labels[p.label]
		case !p.item.IsZero():
			v, err := typed[string](p.item, nil, item, "text")
			if err != nil {
				return "", err
			}
			value = v
		}
		if value == "" {
			return "", fmt.Errorf("can't build the name %q: %s is not set", t.raw, p)
		}
		if p.text == "" && strings.Contains(value, wildcard) {
			return "", fmt.Errorf("can't build the name %q: %s is %q", t.raw, p, value)
		}
		sb.WriteString(value)
	}
	return sb.String(), nil
}

func (p templatePart) String() string {
	switch {
	case p.name:
		return "the resource's name"
	case p.label != "":
		return "label " + p.label
	case !p.item.IsZero():
		return p.item.String()
	}
	return p.text
}

// matchName reports whether name matches the pattern, where * stands for one
// or more characters.
func matchName(pattern, name string) bool {
	parts := strings.Split(pattern, wildcard)
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	re, err := regexp.Compile("^" + strings.Join(parts, "[a-z0-9.-]+") + "$")
	return err == nil && re.MatchString(name)
}
