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

package writer

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
)

// yamlFile is a parsed (possibly multi-document) YAML file that records edits so
// that it can be written back with the smallest possible textual diff.
//
// The original bytes are patched in place, so comments, blank lines, quoting and
// indentation outside of the changed values are untouched; see inserter for new
// keys. When that is not possible, the node tree is re-encoded with a
// two-space indent.
const (
	tagMap  = "!!map"
	tagStr  = "!!str"
	tagInt  = "!!int"
	tagNull = "!!null"
)

type yamlFile struct {
	src        []byte
	docs       []*yaml.Node
	edits      []scalarEdit
	structural bool
	// embedded are the changes inside of text values that are YAML themselves,
	// and reformat means that one of them can't be made in the text.
	embedded []replacement
	reformat bool
	// removed are the lines of entries that are gone.
	removed []replacement
	// refused is why the file must not be written.
	refused error
}

type scalarEdit struct {
	node     *yaml.Node
	oldValue string
	oldStyle yaml.Style
	newValue string
	// key is true when the node is a key of a mapping.
	key bool
}

// parseYAMLFile parses every document in content. It returns ErrEncrypted for a
// file encrypted with SOPS, so that no writer can change one.
func parseYAMLFile(content []byte) (*yamlFile, error) {
	f := &yamlFile{src: content}
	dec := yaml.NewDecoder(bytes.NewReader(content))
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to parse YAML: %w", err)
		}
		f.docs = append(f.docs, &doc)
	}
	if len(f.docs) == 0 {
		return nil, fmt.Errorf("invalid YAML document")
	}
	if err := checkNotEncrypted(f.docs...); err != nil {
		return nil, err
	}
	return f, nil
}

// rootMapping returns the top-level mapping of document i.
func (f *yamlFile) rootMapping(i int) (*yaml.Node, error) {
	doc := f.docs[i]
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, fmt.Errorf("invalid YAML document")
	}
	if doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected mapping node at document root")
	}
	return doc.Content[0], nil
}

// ensureMapping returns the mapping stored under key in parent, creating it if needed.
func (f *yamlFile) ensureMapping(parent *yaml.Node, key string) (*yaml.Node, error) {
	idx := findKeyIndex(parent, key)
	if idx == -1 {
		f.markStructural(parent)
		node := &yaml.Node{Kind: yaml.MappingNode, Tag: tagMap}
		parent.Content = append(parent.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: tagStr, Value: key}, node)
		return node, nil
	}
	node := parent.Content[idx+1]
	if node.Kind == yaml.ScalarNode && (node.Tag == tagNull || node.Value == "" || node.Value == "~") {
		// "resources:" or "resources: ~" with no value: turn it into a mapping.
		f.markStructural(parent)
		*node = yaml.Node{Kind: yaml.MappingNode, Tag: tagMap, LineComment: node.LineComment}
		return node, nil
	}
	if node.Kind == yaml.ScalarNode && hasVariable(node.Value) {
		return nil, variableError(key, node.Value)
	}
	if node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected mapping at key %q", key)
	}
	return node, nil
}

// ensureSequence returns the sequence stored under key in parent, creating it if needed.
func (f *yamlFile) ensureSequence(parent *yaml.Node, key string) (*yaml.Node, error) {
	idx := findKeyIndex(parent, key)
	if idx == -1 {
		f.markStructural(parent)
		node := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		parent.Content = append(parent.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: tagStr, Value: key}, node)
		return node, nil
	}
	node := parent.Content[idx+1]
	if node.Kind == yaml.ScalarNode && (node.Tag == tagNull || node.Value == "" || node.Value == "~") {
		f.markStructural(parent)
		*node = yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", LineComment: node.LineComment}
		return node, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("expected sequence at key %q", key)
	}
	return node, nil
}

// markStructural records that mapping is about to receive new keys.
func (f *yamlFile) markStructural(_ *yaml.Node) {
	f.structural = true
}

// setScalar sets mapping[key] = value, recording the edit.
func (f *yamlFile) setScalar(mapping *yaml.Node, key, value string) {
	idx := findKeyIndex(mapping, key)
	if idx == -1 {
		f.markStructural(mapping)
		mapping.Content = append(mapping.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: tagStr, Value: key},
			&yaml.Node{Kind: yaml.ScalarNode, Value: value})
		return
	}
	node := mapping.Content[idx+1]
	if node.Kind != yaml.ScalarNode || node.Tag == tagNull {
		f.structural = true
		mapping.Content[idx+1] = &yaml.Node{Kind: yaml.ScalarNode, Value: value}
		return
	}
	if sameQuantity(node.Value, value) {
		return
	}
	if hasVariable(node.Value) {
		if f.refused == nil {
			f.refused = variableError(key, node.Value)
		}
		return
	}
	f.edits = append(f.edits, scalarEdit{node: node, oldValue: node.Value, oldStyle: node.Style, newValue: value})
	node.Value = value
	// Let the value resolve its own tag: "500m" must not keep an "!!int" tag from "1".
	node.Tag = ""
}

// renameKey changes the name of a key and keeps its place and value.
func (f *yamlFile) renameKey(mapping *yaml.Node, from, to string) {
	i := findKeyIndex(mapping, from)
	if i < 0 || from == to {
		return
	}
	key := mapping.Content[i]
	f.edits = append(f.edits, scalarEdit{node: key, oldValue: key.Value, oldStyle: key.Style, newValue: to, key: true})
	key.Value = to
}

// removeKey removes a key and its value from a mapping.
func (f *yamlFile) removeKey(mapping *yaml.Node, key string) {
	i := findKeyIndex(mapping, key)
	if i < 0 {
		return
	}
	f.removeLines(mapping, mapping.Content[i], mapping.Content[i].Column, "")
	mapping.Content = slices.Delete(mapping.Content, i, i+2)
}

// removeItem removes an item from a list.
func (f *yamlFile) removeItem(list *yaml.Node, i int) {
	f.removeLines(list, list.Content[i], list.Column, "-")
	list.Content = slices.Delete(list.Content, i, i+1)
}

// removeLines removes an entry of parent that starts at n. Its line has the marker
// before it, in the given column.
func (f *yamlFile) removeLines(parent, n *yaml.Node, column int, marker string) {
	f.structural = true
	in := newInserter(f)
	if isFlow(parent) || isNew(n) || len(parent.Content) <= 2 && parent.Kind == yaml.MappingNode || len(parent.Content) == 1 {
		f.reformat = true
		return
	}
	before := []rune(in.line(n.Line))[:n.Column-1]
	if strings.TrimSpace(string(before)) != marker {
		f.reformat = true
		return
	}
	entry := n
	if marker == "" {
		i := slices.Index(parent.Content, n)
		entry = &yaml.Node{Line: n.Line, Content: parent.Content[i : i+2]}
	}
	last, end := in.lastLine(entry, column-1), len(f.src)
	if last < len(in.lineStarts) {
		end = in.lineStarts[last]
	}
	f.removed = append(f.removed, replacement{start: in.lineStarts[n.Line-1], end: end})
}

// setText is setScalar for a value that must stay a text, such as "50".
func (f *yamlFile) setText(mapping *yaml.Node, key, value string) {
	edits := len(f.edits)
	f.setScalar(mapping, key, value)
	if len(f.edits) == edits {
		return
	}
	node := f.edits[edits].node
	node.Tag = tagStr
	if _, err := strconv.ParseFloat(value, 64); err == nil && node.Style == 0 {
		node.Style = yaml.DoubleQuotedStyle
	}
}

// hasVariable reports whether a value is filled in later from a variable, as
// Flux does for spec.postBuild.
func hasVariable(value string) bool { return strings.Contains(value, "${") }

func variableError(key, value string) error {
	return fmt.Errorf("the value of %s is %q: it comes from a variable, and replacing it would disconnect the file from it. "+
		"Change the variable, or write the value out in the file", key, value)
}

// sameQuantity reports whether two strings denote the same value, so "1" and
// "1000m" are not rewritten into each other on every run.
func sameQuantity(a, b string) bool {
	if a == b {
		return true
	}
	qa, errA := resource.ParseQuantity(a)
	qb, errB := resource.ParseQuantity(b)
	return errA == nil && errB == nil && qa.Cmp(qb) == 0
}

// render returns the updated file content.
func (f *yamlFile) render() ([]byte, error) {
	if f.refused != nil {
		return nil, f.refused
	}
	if !f.structural && len(f.edits) == 0 && len(f.embedded) == 0 && !f.reformat {
		return f.src, nil
	}
	if out, ok := f.patchInPlace(); ok {
		return out, nil
	}
	return f.reencode()
}

// reencode serializes the edited node tree.
func (f *yamlFile) reencode() ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	for _, doc := range f.docs {
		if err := enc.Encode(doc); err != nil {
			return nil, fmt.Errorf("failed to encode YAML: %w", err)
		}
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("failed to encode YAML: %w", err)
	}
	return buf.Bytes(), nil
}

// replacement is a change of the bytes from start to end.
type replacement struct {
	start, end int
	text       string
}

// patchInPlace rewrites only the bytes of edited scalars and inserts new keys.
// It returns ok=false if any edit cannot be located exactly or the result does
// not parse back to the edited tree, in which case the caller falls back to
// re-encoding.
func (f *yamlFile) patchInPlace() ([]byte, bool) {
	reps, ok := f.replacements()
	if !ok {
		return nil, false
	}
	// They are applied from the end. At the same place, the entries of the inner
	// mapping, which were found first, must come before those of the outer one.
	slices.Reverse(reps)
	sort.SliceStable(reps, func(i, j int) bool { return reps[i].start > reps[j].start })
	out := append([]byte(nil), f.src...)
	for i, r := range reps {
		if i > 0 && r.end > reps[i-1].start {
			return nil, false
		}
		out = append(out[:r.start], append([]byte(r.text), out[r.end:]...)...)
	}

	if !f.equivalent(out) {
		return nil, false
	}
	return out, true
}

// replacements returns the changes of the text, or false when one of them can't
// be located.
func (f *yamlFile) replacements() ([]replacement, bool) {
	in := newInserter(f)
	if f.reformat || !in.run() {
		return nil, false
	}
	reps := slices.Concat(in.out, f.embedded, f.removed)
	for _, e := range f.edits {
		// A value in a mapping that is new as a whole is inserted with it.
		if e.node.Line == 0 {
			continue
		}
		start, ok := in.offset(e.node)
		if !ok {
			return nil, false
		}

		var token, replacementText string
		switch e.oldStyle {
		case 0:
			token, replacementText = e.oldValue, e.newValue
			if needsQuoting(e.newValue) || e.node.Style == yaml.DoubleQuotedStyle {
				replacementText = fmt.Sprintf("%q", e.newValue)
			}
		case yaml.DoubleQuotedStyle:
			token, replacementText = `"`+e.oldValue+`"`, `"`+e.newValue+`"`
		case yaml.SingleQuotedStyle:
			token, replacementText = `'`+e.oldValue+`'`, `'`+e.newValue+`'`
		default:
			return nil, false
		}
		end := start + len(token)
		if end > len(f.src) || string(f.src[start:end]) != token {
			return nil, false
		}
		if e.oldStyle == 0 && end < len(f.src) && !isPlainScalarTerminator(f.src[end]) && (!e.key || f.src[end] != ':') {
			return nil, false
		}
		reps = append(reps, replacement{start: start, end: end, text: replacementText})
	}

	return reps, true
}

func isPlainScalarTerminator(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', ',', ']', '}', '#':
		return true
	}
	return false
}

// needsQuoting reports whether a value cannot be written as a plain scalar.
func needsQuoting(v string) bool {
	return v == "" || strings.ContainsAny(v, ":#{}[],&*!|>'\"%@`\n") || strings.TrimSpace(v) != v
}

// equivalent reports whether out decodes to the same data as the edited tree.
func (f *yamlFile) equivalent(out []byte) bool {
	reparsed, err := parseYAMLFile(out)
	if err != nil || len(reparsed.docs) != len(f.docs) {
		return false
	}
	for i := range f.docs {
		var want, got interface{}
		if err := f.docs[i].Decode(&want); err != nil {
			return false
		}
		if err := reparsed.docs[i].Decode(&got); err != nil {
			return false
		}
		if !reflect.DeepEqual(want, got) {
			return false
		}
	}
	return true
}
