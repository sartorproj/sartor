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

package loki

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/agent/podlogs"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/logsource"
	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	// smallPage is how many lines fit into an answer whatever their size is, and page
	// how many are asked for when those before them show that they aren't that large.
	smallPage = 20
	page      = 100
	maxPages  = 15
	// endOfLong is how much is read of a line that is too long to be shown. It says
	// whether a secret goes on in the next one.
	endOfLong = 4 << 10
)

// wrapped is the line as base64 after its size, because JSON can't have every byte of it.
var wrapped = fmt.Sprintf(
	"line_format `{{ $size := len __line__ }}{{ $size }} {{ if le $size %d }}{{ b64enc __line__ }}{{ else }}{{ b64enc (substr (int (sub $size %d)) $size __line__) }}{{ end }}`",
	podlogs.MaxWhole, endOfLong,
)

type found struct {
	ResultType string `json:"resultType"`
	Result     []struct {
		Stream map[string]any `json:"stream"`
		// Values have the time and the line.
		Values [][]any `json:"values"`
	} `json:"result"`
}

// one and oneOf return a condition for a label, which is part of a selector or a filter.
func one(label, value string) string { return label + "=" + strconv.Quote(value) }

func oneOf(label string, values ...string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = regexp.QuoteMeta(value)
	}
	return label + "=~" + strconv.Quote(strings.Join(quoted, "|"))
}

// where has the conditions for the logs of a query.
type where struct {
	namespace, pods, container string
	// cluster is for a selector, and filtered for a filter: there, Loki leaves out lines
	// without the label if the condition is a pattern.
	cluster, filtered string
}

func (r *reader) where(q integration.LogQuery) where {
	w := where{namespace: one(r.namespace, q.Namespace), pods: oneOf(r.pod, q.Pods...), cluster: one(r.label, q.Cluster)}
	w.filtered = w.cluster
	if q.Cluster == r.cluster {
		// A label that is missing is empty.
		w.cluster, w.filtered = oneOf(r.label, q.Cluster, ""), "("+w.cluster+" or "+one(r.label, "")+")"
	}
	if q.Container != "" {
		w.container = one(r.container, q.Container)
	}
	return w
}

// selector selects the streams that have all of it in their labels.
func (w where) selector() string {
	all := slices.DeleteFunc([]string{w.namespace, w.cluster, w.pods, w.container}, func(s string) bool { return s == "" })
	return "{" + strings.Join(all, ", ") + "}"
}

// filter finds them also if only the namespace is a label of the stream, and the others
// are structured metadata. Loki has to read more for it.
func (w where) filter() string {
	out := "{" + w.namespace + "} | " + w.filtered + " | " + w.pods
	if w.container != "" {
		out += " | " + w.container
	}
	return out
}

// Logs implements integration.LogReader. Loki doesn't tell which lines are from before a
// restart, so q.Previous is ignored.
func (r *reader) Logs(ctx context.Context, q integration.LogQuery) (integration.LogResult, error) {
	var none integration.LogResult
	if err := q.Validate(); err != nil {
		return none, err
	}
	if !logsource.IsCluster(q.Cluster) {
		return none, rejected("the cluster can't be the value of a label")
	}
	w := r.where(q)
	maxLines, maxBytes := q.Most()
	l, err := r.last(ctx, w.selector(), q, maxLines+podlogs.Before)
	if err == nil && len(l.records) == 0 && !l.more {
		l, err = r.last(ctx, w.filter(), q, maxLines+podlogs.Before)
	}
	switch {
	case err != nil:
		return none, err
	case len(l.records) == 0 && l.more:
		return none, fmt.Errorf("%w: it only had a part of the answer", integration.ErrUnavailable)
	case len(l.records) == 0:
		return none, r.explain(ctx, w, q)
	}
	return podlogs.Clean(ctx, l.records, l.more, maxLines, maxBytes)
}

type lines struct {
	// records are in the order of their times.
	records []podlogs.Record
	more    bool
}

// last returns the last lines of a query, and a few more than are wanted.
func (r *reader) last(ctx context.Context, query string, q integration.LogQuery, wanted int) (lines, error) {
	var out lines
	newest := []podlogs.Record{}
	query += " | keep " + r.pod + ", " + r.container + " | " + wrapped
	end, limit := q.To, smallPage
	for range maxPages {
		got, partial, err := r.read(ctx, query, q.From, end, limit)
		if errors.Is(err, safehttp.ErrTooLarge) && limit > smallPage {
			limit = smallPage
			continue
		}
		if err != nil {
			return out, err
		}
		out.more = out.more || partial
		records, err := r.records(got, q)
		if err != nil {
			return out, err
		}
		added := unseen(newest, records)
		newest = append(newest, added...)
		if len(records) < limit {
			break
		}
		if len(newest) >= wanted || len(added) == 0 {
			// Without new ones, a page isn't enough for all lines of this nanosecond.
			out.more = true
			break
		}
		end = newest[len(newest)-1].At
		size := 0
		for _, record := range added {
			size += len(record.Text)
		}
		if limit = page; size/len(added) > podlogs.MaxWhole/8 {
			limit = smallPage
		}
	}
	slices.Reverse(newest)
	out.records = newest
	return out, nil
}

// unseen returns the records without those that the page before had too, because each
// page begins with the time at which that one ended.
func unseen(before, records []podlogs.Record) []podlogs.Record {
	if len(before) == 0 {
		return records
	}
	at := before[len(before)-1].At
	seen := map[podlogs.Record]int{}
	for _, record := range slices.Backward(before) {
		if !record.At.Equal(at) {
			break
		}
		seen[record]++
	}
	return slices.DeleteFunc(slices.Clone(records), func(record podlogs.Record) bool {
		seen[record]--
		return seen[record] >= 0
	})
}

// read asks for the last lines. Both from and to are part of the time.
func (r *reader) read(ctx context.Context, query string, from, to time.Time, limit int) (*found, bool, error) {
	got, partial, err := ask[found](ctx, r, "query_range", url.Values{
		"query": {query}, "start": {timeOf(from)}, "end": {timeOf(to.Add(1))}, "limit": {strconv.Itoa(limit)}, "direction": {"backward"},
	})
	if err != nil {
		return nil, false, err
	}
	if got == nil || got.ResultType != "streams" {
		return nil, false, errAnswer
	}
	return got, partial, nil
}

// records returns the lines in an answer, newest first.
func (r *reader) records(got *found, q integration.LogQuery) ([]podlogs.Record, error) {
	var out []podlogs.Record
	for _, stream := range got.Result {
		pod, _ := stream.Stream[r.pod].(string)
		container, _ := stream.Stream[r.container].(string)
		if !slices.Contains(q.Pods, pod) || q.Container != "" && container != q.Container {
			return nil, errAnswer
		}
		for _, value := range stream.Values {
			record, ok := recordOf(value)
			if !ok || record.At.Before(q.From) || record.At.After(q.To) {
				return nil, errAnswer
			}
			record.Pod, record.Container = pod, container
			out = append(out, record)
		}
	}
	slices.SortStableFunc(out, func(a, b podlogs.Record) int { return b.At.Compare(a.At) })
	return out, nil
}

func recordOf(value []any) (record podlogs.Record, ok bool) {
	if len(value) < 2 {
		return record, false
	}
	at, _ := value[0].(string)
	line, _ := value[1].(string)
	size, text, _ := strings.Cut(line, " ")
	nanoseconds, errTime := strconv.ParseInt(at, 10, 64)
	length, errSize := strconv.Atoi(size)
	raw, errText := base64.StdEncoding.DecodeString(text)
	if cmp.Or(errTime, errSize, errText) != nil {
		return record, false
	}
	return podlogs.Record{At: time.Unix(0, nanoseconds).UTC(), Text: string(raw), Size: length}, true
}

// explain returns an error if there may be logs that only aren't found because they lack
// a label, because "no logs" would be wrong then.
func (r *reader) explain(ctx context.Context, w where, q integration.LogQuery) error {
	example := func(query string) (map[string]any, error) {
		got, partial, err := r.read(ctx, query, q.From, q.To, 1)
		switch {
		case err != nil:
			return nil, err
		case len(got.Result) > 0:
			return got.Result[0].Stream, nil
		case partial:
			return nil, fmt.Errorf("%w: it only had a part of the answer", integration.ErrUnavailable)
		}
		return nil, nil
	}
	var lacks []string
	if r.cluster == "" {
		lacks = append(lacks, one(r.label, ""))
	}
	if q.Container != "" {
		lacks = append(lacks, "("+w.filtered+" and "+one(r.container, "")+")")
	}
	if len(lacks) > 0 {
		stream, err := example("{" + w.namespace + "} | " + w.pods + " | " + strings.Join(lacks, " or "))
		switch {
		case err != nil:
			return err
		case stream != nil && r.cluster == "" && (stream[r.label] == nil || stream[r.label] == ""):
			return rejected("the logs of these pods have no label " + r.label + ", so it isn't known from which cluster they are. Set " +
				variableLabel + ", or " + variableCluster + " if all of them are from one")
		case stream != nil:
			return rejected("the logs of these pods have no label " + r.container + ". Set " + variableContainer + " to the one with the container")
		}
	}
	if stream, err := example("{" + w.namespace + "} | " + r.pod + `!=""`); err != nil || stream != nil {
		return err
	}
	switch stream, err := example("{" + w.namespace + "}"); {
	case err != nil:
		return err
	case stream != nil:
		return rejected("the logs of this namespace have no label " + r.pod + ". Set " + variablePod + " to the one with the name of the pod")
	}
	names, err := r.labels(ctx, q.From, q.To)
	if err != nil {
		return err
	}
	return r.hasNamespace(names)
}
