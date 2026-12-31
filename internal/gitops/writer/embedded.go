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
	"strings"

	"gopkg.in/yaml.v3"
)

// embeddedYAML parses the YAML in a text value, such as a key of a ConfigMap.
func embeddedYAML(text *yaml.Node) (*yamlFile, error) {
	return parseYAMLFile([]byte(text.Value))
}

// embed writes the changes of inner back to the text it was parsed from, the
// value of key. Changes inside a block of text are made in the lines of the
// file, so everything else in it stays as it is.
func (f *yamlFile) embed(key, text *yaml.Node, inner *yamlFile) error {
	content, err := inner.render()
	if err != nil {
		return err
	}
	if string(content) == text.Value {
		return nil
	}
	in := newInserter(f)
	reps, ok := in.embedChanges(text, inner, content)
	if !ok {
		reps, ok = in.embedText(key, text, string(content))
	}
	if ok {
		f.embedded = append(f.embedded, reps...)
	} else {
		f.reformat = true
	}
	text.Value = string(content)
	return nil
}

// embedChanges moves the changes of inner to where its lines are in the file.
func (in *inserter) embedChanges(text *yaml.Node, inner *yamlFile, content []byte) ([]replacement, bool) {
	patched, ok := inner.patchInPlace()
	if text.Style&yaml.LiteralStyle == 0 || !ok || !bytes.Equal(patched, content) {
		return nil, false
	}
	reps, ok := inner.replacements()
	if !ok {
		return nil, false
	}
	indent := -1
	lines := newInserter(inner)
	for i := 1; i <= len(lines.lineStarts); i++ {
		line := strings.TrimRight(lines.line(i), "\r\n")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if text.Line+i > len(in.lineStarts) {
			return nil, false
		}
		outer := strings.TrimRight(in.line(text.Line+i), "\r\n")
		if indent < 0 {
			indent = len(outer) - len(line)
		}
		if indent < 0 || outer != strings.Repeat(" ", indent)+line {
			return nil, false
		}
	}

	pad := strings.Repeat(" ", max(indent, 0))
	for i, r := range reps {
		// New and removed lines start before the indentation.
		lineWise := r.start == r.end || r.text == ""
		start, atLineStart, ok := in.outerOffset(lines, text.Line, r.start, len(pad), lineWise)
		if !ok {
			return nil, false
		}
		end := start + r.end - r.start
		if r.end > r.start {
			if end, _, ok = in.outerOffset(lines, text.Line, r.end, len(pad), lineWise); !ok {
				return nil, false
			}
		}
		out := strings.Split(r.text, "\n")
		for j, line := range out {
			if line != "" && (j > 0 || atLineStart) {
				out[j] = pad + line
			}
		}
		reps[i] = replacement{start, end, strings.Join(out, in.newline)}
	}
	return reps, true
}

// outerOffset returns where an offset of an embedded text is in the file, whose
// line above its first one is header. New lines go before the indentation, for
// which the second result is true.
func (in *inserter) outerOffset(lines *inserter, header, offset, indent int, insert bool) (int, bool, bool) {
	line := len(lines.lineStarts)
	for line > 1 && lines.lineStarts[line-1] > offset {
		line--
	}
	column := offset - lines.lineStarts[line-1]
	if header+line > len(in.lineStarts) {
		return len(in.src), true, column == 0 && len(in.src) > 0 && in.src[len(in.src)-1] == '\n'
	}
	start := in.lineStarts[header+line-1]
	if column == 0 && insert {
		return start, true, true
	}
	return start + indent + column, false, true
}

// embedText replaces the whole text and keeps its style.
func (in *inserter) embedText(key, text *yaml.Node, content string) ([]replacement, bool) {
	start, ok := in.offset(text)
	if !ok || start >= len(in.src) {
		return nil, false
	}
	style := text.Style & (yaml.LiteralStyle | yaml.FoldedStyle | yaml.SingleQuotedStyle | yaml.DoubleQuotedStyle)
	encoded, err := yaml.Marshal(&yaml.Node{Kind: yaml.ScalarNode, Tag: tagStr, Value: content, Style: style})
	if err != nil {
		return nil, false
	}
	value := strings.TrimSuffix(string(encoded), "\n")

	switch in.src[start] {
	case '"', '\'':
		if strings.Contains(value, "\n") {
			return nil, false
		}
		end := closingQuote(in.src, start)
		return []replacement{{start, end, value}}, end > 0
	case '|', '>':
		_, body, ok := strings.Cut(value, "\n")
		header, _, _ := strings.Cut(string(in.src[start:in.lineStarts[text.Line]]), "#")
		if !ok || strings.ContainsAny(header, "123456789") {
			return nil, false
		}
		if !strings.Contains(header, "+") {
			body = strings.TrimRight(body, "\n")
		}
		lines := strings.Split(body, "\n")
		own := len(lines[0]) - len(strings.TrimLeft(lines[0], " "))
		pad := strings.Repeat(" ", key.Column-1+in.step)
		for i, line := range lines {
			if line = line[min(own, len(line)):]; line != "" {
				line = pad + line
			}
			lines[i] = line
		}
		from, to := in.lineStarts[text.Line], len(in.src)
		if last := in.lastLine(text, key.Column-1); last < len(in.lineStarts) {
			to = in.lineStarts[last]
		}
		return []replacement{{from, to, strings.Join(lines, in.newline) + in.newline}}, true
	}
	return nil, false
}

// closingQuote returns the offset behind the quoted text at start, or -1.
func closingQuote(src []byte, start int) int {
	quote := src[start]
	for i := start + 1; i < len(src); i++ {
		switch {
		case quote == '"' && src[i] == '\\':
			i++
		case src[i] != quote:
		case quote == '\'' && i+1 < len(src) && src[i+1] == quote:
			i++
		default:
			return i + 1
		}
	}
	return -1
}
