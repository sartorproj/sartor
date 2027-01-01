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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/redact"
	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	logPage = 100
	// maxLogPages is enough for all lines, unless most are dropped.
	maxLogPages = 5
	// maxAgain is how much is cleaned more than once. Lines with colours take longer.
	maxAgain = 1 << 20
	// maxColouredLine is the longest message with control characters that is cleaned.
	maxColouredLine = 64 << 10
)

var errLogsPartial = fmt.Errorf("failed to ask Datadog for logs: %w", errPartial)

// logReader reads the logs of containers. It keeps nothing.
type logReader struct {
	api        *api
	clusterTag string
}

type logSearch struct {
	Filter struct {
		From  string `json:"from"`
		To    string `json:"to"`
		Query string `json:"query"`
	} `json:"filter"`
	Page struct {
		Cursor string `json:"cursor,omitempty"`
		Limit  int    `json:"limit"`
	} `json:"page"`
	Sort string `json:"sort"`
}

type logAnswer struct {
	Data []struct {
		Attributes struct {
			Attributes json.RawMessage `json:"attributes"`
			Message    string          `json:"message"`
			Tags       []string        `json:"tags"`
			Timestamp  time.Time       `json:"timestamp"`
		} `json:"attributes"`
	} `json:"data"`
	Meta *struct {
		Page struct {
			After string `json:"after"`
		} `json:"page"`
		Status   string            `json:"status"`
		Warnings []json.RawMessage `json:"warnings"`
	} `json:"meta"`
}

func (a *logAnswer) partial() bool {
	return a.Meta != nil && ((a.Meta.Status != "" && a.Meta.Status != "done") || len(a.Meta.Warnings) > 0)
}

func (l *logReader) search(ctx context.Context, query string, from, to time.Time, limit int, cursor string) (*logAnswer, error) {
	var s logSearch
	s.Filter.Query, s.Page.Limit, s.Page.Cursor, s.Sort = query, limit, cursor, "-timestamp"
	s.Filter.From, s.Filter.To = from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano)
	got, err := post[logAnswer](ctx, l.api, logsPath, logsScope, s)
	if err != nil {
		return nil, err
	}
	if got.Data == nil && got.Meta == nil {
		return nil, fmt.Errorf("failed to ask Datadog for logs: %w", errAnswer)
	}
	return got, nil
}

// quoted makes a filter for a tag that has one of the values, which have no quotes.
func quoted(tag string, values ...string) string {
	return tag + `:("` + strings.Join(values, `" OR "`) + `")`
}

func rejected(what string) error { return fmt.Errorf("%w: %s", integration.ErrRejected, what) }

func (l *logReader) query(q integration.LogQuery) (string, error) {
	switch {
	case len(q.Pods) == 0 || len(q.Pods) > integration.MaxLogPods:
		return "", rejected(fmt.Sprintf("logs are for 1 to %d pods", integration.MaxLogPods))
	case !q.From.Before(q.To) || q.To.Sub(q.From) > integration.MaxLogTime:
		return "", rejected(fmt.Sprintf("logs are for up to %s", integration.MaxLogTime))
	case len(validation.IsDNS1123Label(q.Namespace)) > 0:
		return "", rejected("the namespace is not valid")
	case q.Container != "" && len(validation.IsDNS1123Label(q.Container)) > 0:
		return "", rejected("the container is not valid")
	case slices.ContainsFunc(q.Pods, func(pod string) bool { return len(validation.IsDNS1123Subdomain(pod)) > 0 }):
		return "", rejected("the name of a pod is not valid")
	case q.Cluster == "":
		return "", rejected("logs need the cluster of the pods, because there can be pods with these names in others")
	case !tagValueRE.MatchString(q.Cluster):
		return "", rejected("the cluster can't be the value of a tag")
	}
	filter := quoted(tagNamespace, q.Namespace) + " AND " + quoted(tagPod, q.Pods...)
	if q.Container != "" {
		filter += " AND " + quoted(tagContainer, q.Container)
	}
	return filter, nil
}

// Logs implements integration.LogReader. Datadog doesn't tell which lines are from
// before a restart, so q.Previous is ignored.
func (l *logReader) Logs(ctx context.Context, q integration.LogQuery) (integration.LogResult, error) {
	var none integration.LogResult
	base, err := l.query(q)
	if err != nil {
		return none, err
	}
	names := []string{q.Cluster}
	if lower := strings.ToLower(q.Cluster); lower != q.Cluster {
		names = append(names, lower)
	}
	filter := base + " AND " + quoted(l.clusterTag, names...)

	r := newLogResult(q)
	cursor := ""
	for page := range maxLogPages {
		got, err := l.search(ctx, filter, q.From, q.To, min(r.maxLines+1, logPage), cursor)
		if errors.Is(err, safehttp.ErrTooLarge) && len(r.Lines) > 0 {
			r.Truncated = true
			break
		}
		if err != nil {
			return none, err
		}
		r.add(got)
		if got.Meta != nil {
			cursor = got.Meta.Page.After
		} else {
			cursor = ""
		}
		if r.full || cursor == "" || len(got.Data) == 0 {
			break
		}
		r.Truncated = r.Truncated || page == maxLogPages-1
	}
	if len(r.Lines) == 0 {
		if r.Truncated {
			return none, errLogsPartial
		}
		return none, l.explain(ctx, q, base)
	}
	slices.Reverse(r.Lines)
	slices.SortStableFunc(r.Lines, func(a, b integration.LogLine) int { return a.Time.Compare(b.Time) })
	return r.LogResult, nil
}

// explain returns an error if there are logs of the pods without a cluster, because "no
// logs" would be wrong then.
func (l *logReader) explain(ctx context.Context, q integration.LogQuery, base string) error {
	got, err := l.search(ctx, base+" AND -"+l.clusterTag+":*", q.From, q.To, 1, "")
	switch {
	case err != nil:
		return err
	case len(got.Data) > 0:
		return rejected("the logs of these pods in Datadog have no tag " + l.clusterTag + ", so it is not known from which cluster they are")
	case got.partial():
		return errLogsPartial
	}
	return nil
}

// logResult collects lines, beginning with the last one.
type logResult struct {
	integration.LogResult

	query              integration.LogQuery
	maxLines, maxBytes int
	full               bool
	// again is how much was cleaned more than once, because of colours.
	again int
}

func newLogResult(q integration.LogQuery) *logResult {
	r := &logResult{query: q, maxLines: integration.MaxLogLines, maxBytes: integration.MaxLogBytes}
	if q.MaxLines > 0 {
		r.maxLines = min(q.MaxLines, r.maxLines)
	}
	if q.MaxBytes > 0 {
		r.maxBytes = min(q.MaxBytes, r.maxBytes)
	}
	return r
}

func (r *logResult) add(got *logAnswer) {
	r.Truncated = r.Truncated || got.partial()
	for _, d := range got.Data {
		a := d.Attributes
		if a.Timestamp.Before(r.query.From) || a.Timestamp.After(r.query.To) {
			continue
		}
		line := integration.LogLine{Time: a.Timestamp.UTC(), Pod: tagOf(a.Tags, tagPod), Container: tagOf(a.Tags, tagContainer), Text: a.Message}
		if line.Pod == "" && len(r.query.Pods) == 1 {
			line.Pod = r.query.Pods[0]
		}
		if !slices.Contains(r.query.Pods, line.Pod) {
			r.Truncated = true
			continue
		}
		if line.Container == "" {
			line.Container = r.query.Container
		}
		if line.Text == "" && len(a.Attributes) > 0 && string(a.Attributes) != "null" {
			// Lines that are JSON can come without a message.
			line.Text = string(a.Attributes)
		}
		if len(r.Lines) == r.maxLines || r.maxBytes == 0 {
			r.Truncated, r.full = true, true
			return
		}
		if len(line.Text) > maxColouredLine && redact.MayHaveControls(line.Text) {
			r.Truncated = true
			continue
		}
		if r.again > maxAgain {
			r.Truncated, r.full = true, true
			return
		}
		text, removed, again := cleanMessage(line.Text)
		r.again += again
		line.Text = cut(text, integration.MaxLogLine)
		if len(line.Text) > r.maxBytes {
			// Half a line is better than none.
			if r.full = true; len(r.Lines) > 0 {
				r.Truncated = true
				return
			}
			line.Text = cut(line.Text, r.maxBytes)
		}
		r.Truncated = r.Truncated || len(line.Text) < len(text)
		r.maxBytes -= len(line.Text)
		r.Redacted += removed
		r.Lines = append(r.Lines, line)
	}
}

func tagOf(tags []string, name string) string {
	for _, tag := range tags {
		if value, ok := strings.CutPrefix(tag, name+":"); ok {
			return value
		}
	}
	return ""
}

func cut(text string, most int) string {
	if len(text) <= most {
		return text
	}
	for most > 0 && !utf8.RuneStart(text[most]) {
		most--
	}
	return text[:most]
}

// cleanMessage cleans a message line by line when it has more than one, so that one
// unclear line or an unfinished sequence doesn't affect the rest, and then cleans the
// joined lines for secrets that span them.
func cleanMessage(raw string) (text string, removed, again int) {
	if !strings.Contains(raw, "\n") {
		text, removed, times := redact.Line(raw)
		return text, removed, max(0, times-1) * len(raw)
	}
	inKey := false
	parts := strings.Split(raw, "\n")
	for i, part := range parts {
		before := inKey
		if redact.MayBeKeyEdge(part) || strings.IndexByte(part, 'P') >= 0 && redact.MayHaveControls(part) {
			inKey = redact.InPrivateKey(redact.WithoutControls(part, ""), before)
			if inKey == before {
				inKey = redact.InPrivateKey(redact.WithoutControls(part, " "), before)
			}
		}
		if before || inKey {
			parts[i] = "REDACTED"
			removed++
			continue
		}
		clean, n, times := redact.Line(part)
		parts[i] = clean
		removed += n
		again += max(0, times-1) * len(part)
	}
	text, n := redact.Log(strings.Join(parts, "\n"))
	return text, removed + n, again
}
