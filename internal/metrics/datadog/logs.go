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

	"github.com/sartorproj/sartor/internal/agent/podlogs"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	logPage = 100
	// maxLogPages is enough for all lines, unless most are dropped.
	maxLogPages = 5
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
	if err := q.Validate(); err != nil {
		return "", err
	}
	if !tagValueRE.MatchString(q.Cluster) {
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

	maxLines, maxBytes := q.Most()
	r := &logRecords{query: q}
	cursor, wanted := "", maxLines+podlogs.Before
	for page := 0; ; page++ {
		if page == maxLogPages {
			r.more = true
			break
		}
		got, err := l.search(ctx, filter, q.From, q.To, min(wanted+1, logPage), cursor)
		if errors.Is(err, safehttp.ErrTooLarge) && len(r.newest) > 0 {
			r.more = true
			break
		}
		if err != nil {
			return none, err
		}
		r.add(got)
		cursor = ""
		if got.Meta != nil {
			cursor = got.Meta.Page.After
		}
		if cursor == "" || len(got.Data) == 0 {
			break
		}
		if len(r.newest) > wanted {
			r.more = true
			break
		}
	}
	if len(r.newest) == 0 {
		if r.more {
			return none, errLogsPartial
		}
		return none, l.explain(ctx, q, base)
	}
	slices.Reverse(r.newest)
	slices.SortStableFunc(r.newest, func(a, b podlogs.Record) int { return a.At.Compare(b.At) })
	return podlogs.Clean(ctx, r.newest, r.more, maxLines, maxBytes)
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

// logRecords collects lines, beginning with the last one.
type logRecords struct {
	query  integration.LogQuery
	newest []podlogs.Record
	// more is true when there are lines that aren't among them.
	more bool
}

func (r *logRecords) add(got *logAnswer) {
	r.more = r.more || got.partial()
	for _, d := range got.Data {
		a := d.Attributes
		if a.Timestamp.Before(r.query.From) || a.Timestamp.After(r.query.To) {
			continue
		}
		record := podlogs.Record{At: a.Timestamp.UTC(), Pod: tagOf(a.Tags, tagPod), Container: tagOf(a.Tags, tagContainer), Text: a.Message}
		if record.Pod == "" && len(r.query.Pods) == 1 {
			record.Pod = r.query.Pods[0]
		}
		if !slices.Contains(r.query.Pods, record.Pod) {
			r.more = true
			continue
		}
		if record.Container == "" {
			record.Container = r.query.Container
		}
		if record.Text == "" && len(a.Attributes) > 0 && string(a.Attributes) != "null" {
			// Lines that are JSON can come without a message.
			record.Text = string(a.Attributes)
		}
		record.Size = len(record.Text)
		r.newest = append(r.newest, record)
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
