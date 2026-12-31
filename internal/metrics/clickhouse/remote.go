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
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/metrics"
)

// Query is a built-in query for a Runner. It has no SQL.
type Query struct {
	Name string
	// Version is that of its parameters and its result, see queryVersions.
	Version    int32
	Parameters map[string]string
	Tables     []Table
}

// Table is a table that is sent along with a query. Its columns are strings, and its
// rows tab-separated values.
type Table struct {
	Name    string
	Columns []string
	Rows    []byte
}

// Runner runs queries somewhere else. The body is what ClickHouse answers, or a
// message if status isn't 200.
type Runner interface {
	RunQuery(ctx context.Context, q Query) (status int, body []byte, err error)
}

// queryVersions are the versions of queries that aren't 1 any more. A query gets a new
// one when it needs other parameters or tables, or when its result has other columns
// or another meaning, because the agent that runs it can be older or newer.
var queryVersions = map[string]int32{}

func queryVersion(name string) int32 { return max(queryVersions[name], 1) }

// optionalQueries can be missing in an older agent, because only what is off by default
// needs them, and says so.
var optionalQueries = []string{queryCPULoad}

// queryList is the name of a query for the versions of all queries.
const queryList = "queries"

// remoteVersions returns the queries of a remote client.
func remoteVersions() map[string]int32 {
	out := make(map[string]int32, len(resultColumns))
	for name := range resultColumns {
		// Without a cluster attribute, which only the other side knows, nobody asks for
		// data points that lack it.
		if name != queryGPUUnlabelled {
			out[name] = queryVersion(name)
		}
	}
	return out
}

// NewRemoteClient returns a client whose queries r runs. All data is that of one
// cluster, so workloads and queries must not name any.
func NewRemoteClient(r Runner) *Client { return &Client{remote: r, now: time.Now} }

// checkVersions fails when the other side doesn't have all queries.
func (c *Client) checkVersions(ctx context.Context) error {
	status, body, err := c.remote.RunQuery(ctx, Query{Name: queryList, Version: 1})
	if err != nil {
		return err
	}
	var theirs map[string]int32
	if err := json.Unmarshal(body, &theirs); err != nil || status != http.StatusOK {
		return errors.New("the agent doesn't tell which ClickHouse queries it has")
	}
	var missing []string
	ours := remoteVersions()
	for _, name := range slices.Sorted(maps.Keys(ours)) {
		if theirs[name] != ours[name] && (theirs[name] != 0 || !slices.Contains(optionalQueries, name)) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the agent has other versions of these ClickHouse queries, so what they read is missing: %s. "+
			"Use the same version of Sartor for the agent and the server", strings.Join(missing, ", "))
	}
	return nil
}

// UnsupportedError means that an Executor doesn't run a query.
type UnsupportedError struct{ message string }

func (e *UnsupportedError) Error() string { return e.message }

func unsupported(format string, args ...any) error {
	return &UnsupportedError{fmt.Sprintf(format, args...)}
}

// Executor runs the queries of remote clients, with its own SQL and credentials, and
// only for one cluster.
type Executor struct {
	client  *Client
	cluster string
	queries map[string]string
}

// NewExecutor returns an Executor. cluster is the value of the cluster attribute, and
// both are empty when all data is about the same cluster.
func NewExecutor(cfg Config, cluster string) (*Executor, error) {
	if err := metrics.ValidateClusterAttribute(cfg.ClusterAttribute, cluster); err != nil {
		return nil, err
	}
	cfg.MaxExecutionTime = min(cfg.MaxExecutionTime, agentlink.MaxQueryTime)
	c, err := NewClient(cfg)
	if err != nil {
		return nil, err
	}
	e := &Executor{client: c, cluster: cluster, queries: maps.Clone(c.queries)}
	if cluster != "" {
		// It is the only query that isn't about one cluster.
		e.queries[queryGPUClusters] = "SELECT map('cluster', '') AS labels, found.value AS value FROM (\n" +
			c.queries[queryGPUClusters] + "\n) AS found WHERE found.labels['cluster'] = {cluster:String}"
	}
	return e, nil
}

// Run runs a query. The caller closes the body, which is a message if status isn't 200.
func (e *Executor) Run(ctx context.Context, q Query) (status int, body io.ReadCloser, err error) {
	version := remoteVersions()[q.Name]
	if q.Name == queryList {
		version = queryVersion(queryList)
	}
	switch {
	case version == 0:
		return 0, nil, unsupported("this agent has no ClickHouse query %q: use the same version of Sartor for the agent and the server", q.Name)
	case version != q.Version:
		return 0, nil, unsupported("this agent has version %d of the ClickHouse query %s and not %d: "+
			"use the same version of Sartor for the agent and the server", version, q.Name, q.Version)
	case q.Name == queryList:
		list, err := json.Marshal(remoteVersions())
		return http.StatusOK, io.NopCloser(bytes.NewReader(list)), err
	}
	p := params{}
	for name, value := range q.Parameters {
		if !identifierRE.MatchString(name) {
			return 0, nil, unsupported("the ClickHouse query %s has the invalid parameter %q", q.Name, name)
		}
		p[name] = value
	}
	// Whatever the server asks for, it only gets this cluster.
	p.setString("clusterAttribute", e.client.config.ClusterAttribute)
	p.setString("cluster", e.cluster)
	p.setStrings("clusters", nil)
	if e.cluster != "" {
		p.setStrings("clusters", []string{e.cluster})
	}
	if len(q.Tables) > 1 {
		return 0, nil, unsupported("the ClickHouse query %s has too many tables", q.Name)
	}
	var tables []Table
	for _, t := range q.Tables {
		if t.Name != workloadsTable || !slices.Equal(t.Columns, workloadsColumns) {
			return 0, nil, unsupported("the ClickHouse query %s has an unknown table %q", q.Name, t.Name)
		}
		if t.Rows, err = e.ownRows(t); err != nil {
			return 0, nil, err
		}
		tables = append(tables, t)
	}
	resp, err := e.client.send(ctx, e.queries[q.Name], p, tables)
	if err != nil {
		return 0, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode, io.NopCloser(strings.NewReader(errorText(resp))), nil
	}
	return resp.StatusCode, resp.Body, nil
}

// ownRows returns the rows with this cluster in their first column.
func (e *Executor) ownRows(t Table) ([]byte, error) {
	var out bytes.Buffer
	for line := range bytes.Lines(t.Rows) {
		if bytes.Count(line, []byte("\t")) != len(t.Columns)-1 {
			return nil, unsupported("the table %s has an invalid row", t.Name)
		}
		_, rest, _ := bytes.Cut(line, []byte("\t"))
		out.WriteString(escapeParam(e.cluster) + "\t")
		out.Write(rest)
	}
	return out.Bytes(), nil
}

// Proto returns the query for a message.
func (q Query) Proto() (*agentv1.ClickHouseQuery, error) {
	out := &agentv1.ClickHouseQuery{Name: q.Name, Version: q.Version, Parameters: q.Parameters}
	for _, t := range q.Tables {
		if len(t.Rows) > agentlink.MaxQueryTable {
			return nil, errors.New("the query is about too many workloads")
		}
		var rows bytes.Buffer
		w := gzip.NewWriter(&rows)
		_, err := w.Write(t.Rows)
		if err := errors.Join(err, w.Close()); err != nil {
			return nil, err
		}
		out.Tables = append(out.Tables, &agentv1.ClickHouseTable{Name: t.Name, Columns: t.Columns, Rows: rows.Bytes()})
	}
	return out, nil
}

// QueryOf returns the query in a message.
func QueryOf(m *agentv1.ClickHouseQuery) (Query, error) {
	q := Query{Name: m.GetName(), Version: m.GetVersion(), Parameters: m.GetParameters()}
	left := agentlink.MaxQueryTable
	for _, t := range m.GetTables() {
		r, err := gzip.NewReader(bytes.NewReader(t.GetRows()))
		if err != nil {
			return q, unsupported("the table %s can't be read", t.GetName())
		}
		rows, err := io.ReadAll(io.LimitReader(r, int64(left)+1))
		if err != nil {
			return q, unsupported("the table %s can't be read", t.GetName())
		}
		if left -= len(rows); left < 0 {
			return q, unsupported("the tables are larger than %d MiB", agentlink.MaxQueryTable>>20)
		}
		q.Tables = append(q.Tables, Table{Name: t.GetName(), Columns: t.GetColumns(), Rows: rows})
	}
	return q, nil
}
