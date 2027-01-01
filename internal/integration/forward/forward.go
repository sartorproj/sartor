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

// Package forward has what the forwarders have in common: their settings, and how an alert is
// shortened to what a service accepts.
package forward

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/messages/compose"
	"github.com/sartorproj/sartor/internal/redact"
)

const (
	suffixSeverities = "_SEVERITIES"
	suffixMatch      = "_MATCH"
	suffixLogLines   = "_LOG_LINES"

	maxLogLines = 50
	maxMatchers = 50

	maxLogLine    = 500
	maxLabels     = 64
	maxLabelName  = 128
	maxLabelValue = 1000
)

var severities = []string{"critical", "warning", "unknown", "info"}

// Settings returns the settings that all forwarders have. Their names begin with prefix.
func Settings(prefix string) []integration.Setting {
	return []integration.Setting{
		{Variable: prefix + suffixSeverities, Help: "The severities that are sent, such as critical,warning. Without any, all are. There are " + strings.Join(severities, ", ")},
		{Variable: prefix + suffixMatch, Help: `Only alerts with these labels are sent, such as team="shop",env!="dev". It can have =, !=, =~ and !~ like in Alertmanager`},
		{Variable: prefix + suffixLogLines, Default: "10", Help: fmt.Sprintf("How many lines of pod logs are sent along, from 0 for none to %d", maxLogLines)},
	}
}

// Read returns how alerts are sent, by the values of Settings.
func Read(env integration.Env, prefix string) (f integration.ForwardingRules, err error) {
	wanted, match, lines := env.Get(prefix+suffixSeverities), env.Get(prefix+suffixMatch), env.Get(prefix+suffixLogLines)
	var only []string
	for s := range strings.FieldsFuncSeq(strings.ToLower(wanted), func(r rune) bool { return r == ',' || r == ' ' }) {
		if !slices.Contains(severities, s) {
			return f, fmt.Errorf("%s can only have %s, with commas between them", prefix+suffixSeverities, strings.Join(severities, ", "))
		}
		only = append(only, s)
	}
	if wanted != "" && len(only) == 0 {
		return f, fmt.Errorf("%s has no severity in it", prefix+suffixSeverities)
	}
	matchers, err := parseMatchers(match)
	if err != nil {
		return f, fmt.Errorf("%s %w", prefix+suffixMatch, err)
	}
	if f.LogLines, err = strconv.Atoi(lines); err != nil || f.LogLines < 0 || f.LogLines > maxLogLines {
		return f, fmt.Errorf("%s must be a number from 0 to %d", prefix+suffixLogLines, maxLogLines)
	}
	f.Filter = strings.Join(only, ",") + " " + match
	f.Matches = func(severity integration.Severity, labels []map[string]string) bool {
		if len(only) > 0 && !slices.Contains(only, string(severity)) {
			return false
		}
		return len(matchers) == 0 || slices.ContainsFunc(labels, func(l map[string]string) bool {
			return !slices.ContainsFunc(matchers, func(m matcher) bool { return !m.matches(l) })
		})
	}
	return f, nil
}

// matcher is a condition for a label. One that isn't there has an empty value.
type matcher struct {
	label, value string
	// expression is instead of value, or nil.
	expression *regexp.Regexp
	not        bool
}

func (m matcher) matches(labels map[string]string) bool {
	value := labels[m.label]
	if m.expression != nil {
		return m.expression.MatchString(value) != m.not
	}
	return (value == m.value) != m.not
}

// The value is in quotes, or has neither quotes nor a comma.
var matcherRE = regexp.MustCompile(`^\s*([^\s=!~",{}]+)\s*(=~|!~|!=|=)\s*("(?:[^"\\]|\\.)*"|[^",{}]*?)\s*(?:,|$)`)

// parseMatchers reads a list of matchers as Alertmanager has them. The errors don't quote it.
func parseMatchers(s string) ([]matcher, error) {
	var list []matcher
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(s, "{"); ok && strings.HasSuffix(rest, "}") {
		s = strings.TrimSuffix(rest, "}")
	}
	for n := 1; strings.TrimSpace(s) != ""; n++ {
		found := matcherRE.FindStringSubmatch(s)
		if found == nil || n > maxMatchers {
			return nil, fmt.Errorf(`can't be read at matcher %d. They are such as team="shop",env!="dev"`, n)
		}
		s = s[len(found[0]):]
		m := matcher{label: found[1], value: found[3], not: found[2][0] == '!'}
		if strings.HasPrefix(m.value, `"`) {
			value, err := strconv.Unquote(m.value)
			if err != nil {
				return nil, fmt.Errorf("has a value that can't be read in matcher %d", n)
			}
			m.value = value
		}
		if strings.HasSuffix(found[2], "~") {
			expression, err := regexp.Compile("^(?:" + m.value + ")$")
			if err != nil {
				return nil, fmt.Errorf("has an expression that can't be read in matcher %d", n)
			}
			m.expression = expression
		}
		list = append(list, m)
	}
	return list, nil
}

// Labels are the original labels in a fixed order.
type Labels []Label

// Label is one of them.
type Label struct{ Name, Value string }

// Map returns them for JSON.
func (l Labels) Map() map[string]string {
	out := make(map[string]string, len(l))
	for _, one := range l {
		out[one.Name] = one.Value
	}
	return out
}

// Parts is an alert that is short enough.
type Parts struct {
	integration.ForwardedAlert
	Labels Labels
	// Note says what was left out, or is empty.
	Note string
}

// Fit returns what render makes of an alert, with at most limit bytes. It never fails because
// there is too much: first lines of logs are left out, then labels, and then parts of the
// message. What is newest in a log stays.
func Fit(a integration.ForwardedAlert, limit int, render func(Parts) any) ([]byte, error) {
	p := Parts{ForwardedAlert: a}
	names := slices.Sorted(maps.Keys(a.Labels))
	lines, labels := 0, 0
	// The name of the rule stays the longest.
	slices.SortStableFunc(names, func(x, y string) int {
		return cmp.Compare(btoi(y == "alertname"), btoi(x == "alertname"))
	})
	for _, name := range names[:min(len(names), maxLabels)] {
		p.Labels = append(p.Labels, Label{compose.Cut(name, maxLabelName), compose.Cut(a.Labels[name], maxLabelValue)})
	}
	p.Logs = nil
	for _, l := range a.Logs {
		own := integration.LogExcerpt{From: compose.Cut(l.From, maxLabelValue)}
		for _, line := range l.Lines[max(len(l.Lines)-maxLogLines, 0):] {
			clean, _ := redact.Log(strings.ToValidUTF8(line, "\uFFFD"))
			own.Lines = append(own.Lines, compose.Cut(clean, maxLogLine))
		}
		p.Logs = append(p.Logs, own)
		lines += len(l.Lines)
	}
	labels = len(names)
	all := func(m integration.Message, note string) any {
		p.Message, p.Note = m, note
		left := 0
		for _, l := range p.Logs {
			left += len(l.Lines)
		}
		for _, missing := range []string{counted(lines-left, "line of logs", "lines of logs"), counted(labels-len(p.Labels), "label", "labels")} {
			switch {
			case missing == "":
			case p.Note == "":
				p.Note = "Left out here: " + missing
			default:
				p.Note += ", " + missing
			}
		}
		return render(p)
	}
	const unlimited = 1 << 30
	for {
		body, err := compose.Fit(a.Message, unlimited, all)
		switch {
		case err != nil || len(body) <= limit:
			return body, err
		case p.shortenLogs():
		case len(p.Labels) > 1:
			p.Labels = p.Labels[:len(p.Labels)/2]
		default:
			body, err = compose.Fit(a.Message, limit, all)
			if errors.Is(err, integration.ErrRejected) && (len(p.Labels) > 0 || p.URL != "") {
				p.Labels, p.URL = nil, ""
				continue
			}
			return body, err
		}
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func counted(n int, one, more string) string {
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, more)
}

// shortenLogs leaves out the older half of the longest log. It returns false without any.
func (p *Parts) shortenLogs() bool {
	if len(p.Logs) == 0 {
		return false
	}
	i := 0
	for n, l := range p.Logs {
		if len(l.Lines) > len(p.Logs[i].Lines) {
			i = n
		}
	}
	lines := p.Logs[i].Lines
	if len(lines) <= 1 {
		p.Logs = slices.Delete(slices.Clone(p.Logs), i, i+1)
		return true
	}
	p.Logs = slices.Clone(p.Logs)
	p.Logs[i].Lines = lines[(len(lines)+1)/2:]
	return true
}
