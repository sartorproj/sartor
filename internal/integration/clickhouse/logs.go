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

package clickhouse

import (
	"cmp"
	"context"
	"encoding/base64"
	"slices"
	"strconv"
	"time"

	"github.com/sartorproj/sartor/internal/agent/podlogs"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/logsource"
)

const (
	// endOfLong is how much is read of a line that is too long to be shown. It says
	// whether a secret goes on in the next one.
	endOfLong = 4 << 10
	// maxText is how much text fits into an answer as base64, with perRow for the rest of
	// each row.
	maxText = 600 << 10
	perRow  = 400
	// sample is how many of the last rows the connection test looks at.
	sample = 100_000
)

// during is the condition for the time. Both ends are part of it.
func (r *reader) during(p params, from, to time.Time) string {
	p.setInt("from", from.UnixNano())
	p.setInt("to", to.UnixNano())
	out := r.time + " >= fromUnixTimestamp64Nano({from:Int64}) AND " + r.time + " <= fromUnixTimestamp64Nano({to:Int64})"
	if r.seconds != "" {
		p.setInt("from_second", from.Unix())
		p.setInt("to_second", to.Unix())
		out += " AND " + r.seconds + " >= toDateTime({from_second:Int64}) AND " + r.seconds + " <= toDateTime({to_second:Int64})"
	}
	return out
}

// text is a column that is empty without a value.
func text(column string) string { return "ifNull(toString(" + column + "), '')" }

type row struct {
	Time, Pod, Container, Size, Text, Found string
}

// The names of the results can't be those of columns, or conditions would mean them.
func (r *reader) query(where string) string {
	return `SELECT toString(sartor_time) AS time, sartor_pod AS pod, sartor_container AS container,
	toString(sartor_size) AS size, base64Encode(sartor_text) AS text, toString(sartor_found) AS found
FROM (
	SELECT *, count() OVER () AS sartor_found,
		sum(length(sartor_text) + {per_row:UInt32}) OVER (ORDER BY sartor_time DESC ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS sartor_total
	FROM (
		SELECT toUnixTimestamp64Nano(toDateTime64(` + r.time + `, 9)) AS sartor_time, ` + text(r.pod) + ` AS sartor_pod, ` + text(r.container) + ` AS sartor_container,
			length(` + text(r.body) + `) AS sartor_size,
			if(sartor_size <= {max_whole:UInt32}, ` + text(r.body) + `, right(` + text(r.body) + `, {end_of_long:UInt32})) AS sartor_text
		FROM ` + r.table + `
		WHERE ` + where + `
		ORDER BY ` + r.time + ` DESC
		LIMIT {limit:UInt32}
	)
)
WHERE sartor_total <= {max_text:UInt32}
ORDER BY sartor_time DESC`
}

// where has the conditions for the logs of a query.
func (r *reader) where(p params, q integration.LogQuery) string {
	p.setString("namespace", q.Namespace)
	p.setStrings("pods", q.Pods...)
	out := r.during(p, q.From, q.To) + " AND " + r.namespace + " = {namespace:String} AND " + r.pod + " IN {pods:Array(String)}"
	if q.Container != "" {
		p.setString("container", q.Container)
		out += " AND " + r.container + " = {container:String}"
	}
	return out + " AND " + r.ofCluster(p, q)
}

func (r *reader) ofCluster(p params, q integration.LogQuery) string {
	clusters := []string{q.Cluster}
	if q.Cluster == r.cluster {
		clusters = append(clusters, "")
	}
	p.setStrings("clusters", clusters...)
	return text(r.column) + " IN {clusters:Array(String)}"
}

// last returns the last lines, and whether there are more before them.
func (r *reader) last(ctx context.Context, q integration.LogQuery, limit int) ([]podlogs.Record, bool, error) {
	p := params{}
	query := r.query(r.where(p, q))
	p.setInt("limit", int64(limit))
	p.setInt("max_whole", podlogs.MaxWhole)
	p.setInt("end_of_long", endOfLong)
	p.setInt("max_text", maxText)
	p.setInt("per_row", perRow)
	rows, err := ask[row](ctx, r, query, p)
	if err != nil {
		return nil, false, err
	}
	out := make([]podlogs.Record, 0, len(rows))
	more := false
	for _, row := range rows {
		nanoseconds, errTime := strconv.ParseInt(row.Time, 10, 64)
		size, errSize := strconv.Atoi(row.Size)
		found, errFound := strconv.Atoi(row.Found)
		line, errText := base64.StdEncoding.DecodeString(row.Text)
		at := time.Unix(0, nanoseconds).UTC()
		if cmp.Or(errTime, errSize, errFound, errText) != nil || at.Before(q.From) || at.After(q.To) || !slices.Contains(q.Pods, row.Pod) {
			return nil, false, errAnswer
		}
		more = more || found > len(rows) || found == limit
		out = append(out, podlogs.Record{At: at, Pod: row.Pod, Container: row.Container, Text: string(line), Size: size})
	}
	slices.Reverse(out)
	return out, more, nil
}

// Logs implements integration.LogReader. The table doesn't tell which lines are from
// before a restart, so q.Previous is ignored.
func (r *reader) Logs(ctx context.Context, q integration.LogQuery) (integration.LogResult, error) {
	var none integration.LogResult
	if err := q.Validate(); err != nil {
		return none, err
	}
	if !logsource.IsCluster(q.Cluster) {
		return none, rejected("this can't be the name of a cluster")
	}
	maxLines, maxBytes := q.Most()
	// One more says whether there are others.
	records, more, err := r.last(ctx, q, maxLines+podlogs.Before+1)
	switch {
	case err != nil:
		return none, err
	case len(records) == 0:
		return none, r.explain(ctx, q)
	}
	return podlogs.Clean(ctx, records, more, maxLines, maxBytes)
}

type counts struct {
	All         string `json:"all"`
	Named       string `json:"named"`
	Pods        string `json:"pods"`
	NoCluster   string `json:"no_cluster"`
	NoContainer string `json:"no_container"`
}

// some says whether a count is there and not zero.
func some(count string) bool { return count != "" && count != "0" }

// explain returns an error if there may be logs that only aren't found because a column
// has no values, because "no logs" would be wrong then.
func (r *reader) explain(ctx context.Context, q integration.LogQuery) error {
	p := params{}
	during := r.during(p, q.From, q.To)
	p.setString("namespace", q.Namespace)
	p.setStrings("pods", q.Pods...)
	of := r.pod + " IN {pods:Array(String)}"
	got, err := r.count(ctx, `SELECT toString(count()) AS all, toString(countIf(`+text(r.pod)+` != '')) AS pods,
	toString(countIf(`+of+` AND `+text(r.column)+` = '')) AS no_cluster,
	toString(countIf(`+of+` AND `+r.ofCluster(p, q)+` AND `+text(r.container)+` = '')) AS no_container
FROM `+r.table+` WHERE `+during+` AND `+r.namespace+` = {namespace:String}`, p)
	switch {
	case err != nil:
		return err
	case some(got.NoCluster) && r.cluster == "":
		return rejected("the logs of these pods have nothing in " + variableColumn + ", so it isn't known from which cluster they are. Change it, or set " +
			variableCluster + " if all of them are from one")
	case some(got.NoContainer) && q.Container != "":
		return rejected("the logs of these pods have nothing in " + variableContainer)
	case some(got.All) && !some(got.Pods):
		return rejected("the logs of this namespace have nothing in " + variablePod)
	case some(got.All):
		return nil
	}
	return r.named(ctx, q.From, q.To)
}

// named returns an error if there are logs, and the columns have nothing in any of them.
func (r *reader) named(ctx context.Context, from, to time.Time) error {
	p := params{}
	during := r.during(p, from, to)
	p.setInt("sample", sample)
	got, err := r.count(ctx, `SELECT toString(count()) AS all, toString(countIf(sartor_namespace != '')) AS named,
	toString(countIf(sartor_namespace != '' AND sartor_pod != '')) AS pods,
	toString(countIf(sartor_namespace != '' AND sartor_cluster = '')) AS no_cluster,
	toString(countIf(sartor_namespace != '' AND sartor_container = '')) AS no_container
FROM (
	SELECT `+text(r.namespace)+` AS sartor_namespace, `+text(r.pod)+` AS sartor_pod, `+text(r.container)+` AS sartor_container, `+text(r.column)+` AS sartor_cluster
	FROM `+r.table+` WHERE `+during+` LIMIT {sample:UInt32}
)`, p)
	switch {
	case err != nil:
		return err
	case some(got.All) && !some(got.Named):
		return rejected("no log in the table has anything in " + variableNamespace)
	case some(got.All) && !some(got.Pods):
		return rejected("no log in the table has anything in " + variablePod)
	case some(got.All) && got.NoContainer == got.Named:
		return rejected("no log in the table has anything in " + variableContainer)
	case some(got.All) && got.NoCluster == got.Named && r.cluster == "":
		return rejected("no log in the table has anything in " + variableColumn + ". Change it, or set " + variableCluster + " if all of them are from one")
	}
	return nil
}

func (r *reader) count(ctx context.Context, query string, p params) (counts, error) {
	rows, err := ask[counts](ctx, r, query, p)
	if err != nil {
		return counts{}, err
	}
	if len(rows) != 1 || rows[0].All == "" {
		return counts{}, errAnswer
	}
	return rows[0], nil
}

// Check implements integration.Instance. It reads as for an alert, which needs all columns,
// and then looks whether they have something in them.
func (r *reader) Check(ctx context.Context) error {
	now := r.now()
	_, _, err := r.last(ctx, logsource.CheckQuery(now), 1)
	if err != nil {
		return err
	}
	return r.named(ctx, now.Add(-10*time.Minute), now)
}
