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
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// inserter writes the keys and list items that were added to the tree of a
// yamlFile into its text. New nodes have no line, which tells them apart from
// those of the file.
//
// It handles what is common in manifests: new entries at the end of a mapping
// or a list, in block and in flow style, and values that replace an empty one.
// For anything else it gives up, and the file is encoded again.
type inserter struct {
	src        []byte
	docs       []*yaml.Node
	lineStarts []int
	newline    string
	// step and listOffset are how far mappings and lists are indented below
	// their key.
	step       int
	listOffset int
	out        []replacement
	failed     bool
}

// indentStep is the default, and what follows the dash of a list item.
const indentStep = 2

func newInserter(f *yamlFile) *inserter {
	in := &inserter{src: f.src, docs: f.docs, lineStarts: []int{0}, newline: "\n", step: -1, listOffset: -1}
	for i, b := range f.src {
		if b == '\n' {
			in.lineStarts = append(in.lineStarts, i+1)
		}
	}
	if bytes.Contains(f.src, []byte("\r\n")) {
		in.newline = "\r\n"
	}
	for _, doc := range f.docs {
		in.findIndent(doc)
	}
	if in.step <= 0 {
		in.step = indentStep
	}
	if in.listOffset < 0 {
		in.listOffset = in.step
	}
	return in
}

// findIndent takes the indentation of the first mapping and the first list in
// the file.
func (in *inserter) findIndent(n *yaml.Node) {
	for i, c := range n.Content {
		if n.Kind == yaml.MappingNode && i%2 == 1 && !isNew(n.Content[i-1]) && !isFlow(c) && c.Line > n.Content[i-1].Line {
			offset := c.Column - n.Content[i-1].Column
			switch {
			case c.Kind == yaml.SequenceNode && in.listOffset < 0:
				in.listOffset = max(0, offset)
			case c.Kind == yaml.MappingNode && in.step < 0:
				in.step = offset
			}
		}
		in.findIndent(c)
	}
}

func isFlow(n *yaml.Node) bool { return n.Style&yaml.FlowStyle != 0 }

func isNew(n *yaml.Node) bool { return n.Line == 0 }

func (in *inserter) run() bool {
	for _, doc := range in.docs {
		if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
			in.visit(doc.Content[0], false)
		}
	}
	return !in.failed
}

func (in *inserter) visit(n *yaml.Node, flow bool) {
	flow = flow || isFlow(n)
	size := 1
	if n.Kind == yaml.MappingNode {
		size = 2
	} else if n.Kind != yaml.SequenceNode {
		return
	}
	old := 0
	for ; old < len(n.Content) && !isNew(n.Content[old]); old += size {
		value := n.Content[old+size-1]
		if size == 2 && in.emptied(value, flow) {
			in.replaceValue(n.Content[old], value, flow)
			continue
		}
		in.visit(value, flow)
	}
	added := n.Content[old:]
	switch {
	case len(added) == 0:
	case slices.ContainsFunc(added, func(c *yaml.Node) bool { return !isNew(c) }):
		in.failed = true
	case flow:
		in.appendFlow(n, added)
	case old == 0:
		in.failed = true
	default:
		in.appendBlock(n, added)
	}
}

// emptied reports whether a value of the file is replaced as a whole: a new
// node took the place of an empty scalar, or an empty {} or [] got its first
// entry and can become a block.
func (in *inserter) emptied(v *yaml.Node, flow bool) bool {
	if isNew(v) {
		return true
	}
	return !flow && isFlow(v) && v.Kind != yaml.ScalarNode && len(v.Content) > 0 && isNew(v.Content[0])
}

var emptyValueRE = regexp.MustCompile(`^[ \t]*(null|Null|NULL|~|\{[ \t]*\}|\[[ \t]*\])`)

// replaceValue writes value behind key in place of an empty value.
func (in *inserter) replaceValue(key, value *yaml.Node, flow bool) {
	pos, ok := in.offset(key)
	if !ok {
		in.failed = true
		return
	}
	rest := in.src[pos:]
	quoted := len(rest) > 0 && (rest[0] == '"' || rest[0] == '\'')
	token := len(key.Value)
	if quoted {
		token += 2
	}
	// A key with escapes is longer than its value, so this doesn't find a colon.
	if len(rest) <= token || rest[token] != ':' {
		in.failed = true
		return
	}
	pos += token + 1
	end := pos + len(emptyValueRE.Find(in.src[pos:]))
	if after := in.src[end:]; len(after) > 0 && !strings.ContainsRune(" \t\r\n,}]#", rune(after[0])) {
		in.failed = true
		return
	}
	switch {
	case value.Kind == yaml.ScalarNode:
		in.replace(pos, end, " "+in.scalar(value, flow && in.quotes(key)))
	case flow:
		in.replace(pos, end, " "+in.flow(value, in.quotes(key)))
	default:
		in.replace(pos, end, "")
		in.insertLines(key.Line, in.block(value, key.Column-1+in.childIndent(value)))
	}
}

func (in *inserter) childIndent(value *yaml.Node) int {
	if value.Kind == yaml.SequenceNode {
		return in.listOffset
	}
	return in.step
}

// appendBlock adds entries at the end of a block mapping or list.
func (in *inserter) appendBlock(n *yaml.Node, added []*yaml.Node) {
	// The column of a block list is that of its first dash.
	indent := n.Content[0].Column - 1
	if n.Kind == yaml.SequenceNode {
		indent = n.Column - 1
	}
	entries := &yaml.Node{Kind: n.Kind, Content: added}
	in.insertLines(in.lastLine(n, indent), in.block(entries, indent))
}

// lastLine returns the last line of a block node with the given indentation.
func (in *inserter) lastLine(n *yaml.Node, indent int) int {
	last := 0
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		last = max(last, n.Line)
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(n)
	// The rest of a value of several lines, and comments below it, are indented
	// deeper than its key.
	for line := last + 1; line <= len(in.lineStarts); line++ {
		text := in.line(line)
		trimmed := strings.TrimLeft(text, " ")
		if strings.TrimSpace(text) == "" {
			continue
		}
		if len(text)-len(trimmed) <= indent {
			break
		}
		last = line
	}
	return last
}

func (in *inserter) line(n int) string {
	start, end := in.lineStarts[n-1], len(in.src)
	if n < len(in.lineStarts) {
		end = in.lineStarts[n]
	}
	return string(in.src[start:end])
}

// insertLines adds lines after a line of the file.
func (in *inserter) insertLines(line int, lines []string) {
	text := strings.Join(lines, in.newline)
	if line >= len(in.lineStarts) {
		in.replace(len(in.src), len(in.src), in.newline+text)
		return
	}
	in.replace(in.lineStarts[line], in.lineStarts[line], text+in.newline)
}

// appendFlow adds entries before the closing bracket of a flow node.
func (in *inserter) appendFlow(n *yaml.Node, added []*yaml.Node) {
	start, ok := in.offset(n)
	if !ok {
		in.failed = true
		return
	}
	end := closingBracket(in.src, start)
	if end < 0 {
		in.failed = true
		return
	}
	at := len(bytes.TrimRight(in.src[:end], " \t\r\n"))
	quote := len(n.Content) > len(added) && in.quotes(n.Content[0])
	text := in.flow(&yaml.Node{Kind: n.Kind, Content: added}, quote)
	text = text[1 : len(text)-1]
	if last := in.src[at-1]; last != '{' && last != '[' && last != ',' {
		text = ", " + text
	}
	in.replace(at, at, text)
}

// closingBracket returns the offset of the bracket that closes the one at
// start, or -1.
func closingBracket(src []byte, start int) int {
	if start >= len(src) || (src[start] != '{' && src[start] != '[') {
		return -1
	}
	depth, quote := 0, byte(0)
	last := byte(0) // the last character that isn't a space
	for i := start; i < len(src); i++ {
		c := src[i]
		switch {
		case quote == '"' && c == '\\':
			i++
			continue
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case (c == '"' || c == '\'') && strings.IndexByte("{[,:", last) >= 0:
			quote = c
		case c == '#' && (src[i-1] == ' ' || src[i-1] == '\t' || src[i-1] == '\n'):
			return -1 // An entry could end up in the comment.
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			if depth--; depth == 0 {
				return i
			}
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			last = c
		}
	}
	return -1
}

func (in *inserter) replace(start, end int, text string) {
	in.out = append(in.out, replacement{start, end, text})
}

// offset returns where a node of the file starts.
func (in *inserter) offset(n *yaml.Node) (int, bool) {
	if n.Line < 1 || n.Line > len(in.lineStarts) {
		return 0, false
	}
	pos := in.lineStarts[n.Line-1]
	// yaml.v3 columns count characters, not bytes.
	for c := 1; c < n.Column; c++ {
		if pos >= len(in.src) {
			return 0, false
		}
		_, size := utf8.DecodeRune(in.src[pos:])
		pos += size
	}
	return pos, true
}

// quotes reports whether new keys and values next to key need quotes, because
// the file is JSON.
func (in *inserter) quotes(key *yaml.Node) bool {
	for key.Kind != yaml.ScalarNode && len(key.Content) > 0 {
		key = key.Content[0]
	}
	return key.Style&yaml.DoubleQuotedStyle != 0
}

// block returns the lines of a new node.
func (in *inserter) block(n *yaml.Node, indent int) []string {
	var out []string
	pad := strings.Repeat(" ", indent)
	entry := func(prefix string, value *yaml.Node) {
		switch {
		case value.Kind == yaml.ScalarNode && value.Style&yaml.LiteralStyle != 0:
			out = append(out, pad+prefix+" |")
			out = append(out, in.literal(value.Value, indent+in.step)...)
		case value.Kind == yaml.ScalarNode:
			out = append(out, pad+prefix+" "+in.scalar(value, false))
		case value.Kind != yaml.MappingNode && value.Kind != yaml.SequenceNode:
			in.failed = true
		case len(value.Content) == 0:
			out = append(out, pad+prefix+" "+in.flow(value, false))
		case prefix == "-":
			lines := in.block(value, indent+indentStep)
			lines[0] = pad + "- " + strings.TrimLeft(lines[0], " ")
			out = append(out, lines...)
		default:
			out = append(out, pad+prefix)
			out = append(out, in.block(value, indent+in.childIndent(value))...)
		}
	}
	if n.Kind == yaml.SequenceNode {
		for _, c := range n.Content {
			entry("-", c)
		}
		return out
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		entry(in.scalar(n.Content[i], false)+":", n.Content[i+1])
	}
	return out
}

// literal returns the lines of a text that ends with a newline and doesn't start
// with a space.
func (in *inserter) literal(text string, indent int) []string {
	body, ok := strings.CutSuffix(text, "\n")
	if !ok || body == "" || strings.HasSuffix(body, "\n") || strings.ContainsAny(body[:1], " \t\n") {
		in.failed = true
	}
	lines := strings.Split(body, "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = strings.Repeat(" ", indent) + l
		}
	}
	return lines
}

// flow returns a new node on one line.
func (in *inserter) flow(n *yaml.Node, quote bool) string {
	parts := make([]string, 0, len(n.Content))
	switch n.Kind {
	case yaml.ScalarNode:
		return in.scalar(n, quote)
	case yaml.SequenceNode:
		for _, c := range n.Content {
			parts = append(parts, in.flow(c, quote))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			parts = append(parts, in.scalar(n.Content[i], quote)+": "+in.flow(n.Content[i+1], quote))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	in.failed = true
	return ""
}

func (in *inserter) scalar(n *yaml.Node, quote bool) string {
	c := &yaml.Node{Kind: yaml.ScalarNode, Tag: n.Tag, Value: n.Value, Style: n.Style}
	if quote && n.Tag != tagInt {
		c.Tag, c.Style = tagStr, yaml.DoubleQuotedStyle
	}
	out, err := yaml.Marshal(c)
	text := strings.TrimSuffix(string(out), "\n")
	if err != nil || strings.Contains(text, "\n") {
		in.failed = true
	}
	return text
}
