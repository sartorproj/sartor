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

// Package clickhouse reads the logs of containers from a table in ClickHouse, such as the
// one that the OpenTelemetry collector makes.
package clickhouse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/logsource"
	"github.com/sartorproj/sartor/internal/safehttp"
)

// The settings of the server.
const (
	variableURL       = "SARTOR_CLICKHOUSE_URL"
	variableUsername  = "SARTOR_CLICKHOUSE_USERNAME"
	variablePassword  = "SARTOR_CLICKHOUSE_PASSWORD"
	variableDatabase  = "SARTOR_CLICKHOUSE_DATABASE"
	variableTable     = "SARTOR_CLICKHOUSE_TABLE"
	variableTime      = "SARTOR_CLICKHOUSE_TIME_COLUMN"
	variableSeconds   = "SARTOR_CLICKHOUSE_SECONDS_COLUMN"
	variableBody      = "SARTOR_CLICKHOUSE_BODY_COLUMN"
	variableNamespace = "SARTOR_CLICKHOUSE_NAMESPACE_COLUMN"
	variablePod       = "SARTOR_CLICKHOUSE_POD_COLUMN"
	variableContainer = "SARTOR_CLICKHOUSE_CONTAINER_COLUMN"
	variableColumn    = "SARTOR_CLICKHOUSE_CLUSTER_COLUMN"
	variableCluster   = "SARTOR_CLICKHOUSE_CLUSTER"
)

// Provider reads logs. Metrics are set up in the Atelier.
var Provider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "clickhouse", Name: "ClickHouse", Kinds: []integration.Kind{integration.Logs},
		DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/clickhouse-logs.md",
		Settings: []integration.Setting{
			{Variable: variableURL, Required: true, Help: "The address of the HTTP interface, such as https://clickhouse.example.com:8443"},
			{Variable: variableUsername, Help: "A user that can read the table. Without one, it is the user default"},
			{Variable: variablePassword, Secret: true, Help: "The password of the user"},
			{Variable: variableDatabase, Default: "default", Help: "The database with the table"},
			{Variable: variableTable, Default: "otel_logs", Help: "The table with the logs"},
			{Variable: variableTime, Default: "Timestamp", Help: "The column with the time"},
			{Variable: variableSeconds, Help: "A second column with the time in whole seconds, if the table is partitioned or sorted by it, such as TimestampTime"},
			{Variable: variableBody, Default: "Body", Help: "The column with the line"},
			{Variable: variableNamespace, Default: "ResourceAttributes['k8s.namespace.name']", Help: "The column, or the key of a column with a map, with the namespace"},
			{Variable: variablePod, Default: "ResourceAttributes['k8s.pod.name']", Help: "The same for the name of the pod"},
			{Variable: variableContainer, Default: "ResourceAttributes['k8s.container.name']", Help: "The same for the name of the container"},
			{Variable: variableColumn, Default: "ResourceAttributes['k8s.cluster.name']", Help: "The same for the name of the cluster"},
			{Variable: variableCluster, Help: "The cluster of all logs that don't say from which one they are"},
		},
		Rights: []string{"SELECT on the table with the logs"},
	},
	New: func(env integration.Env, deps integration.Deps) (integration.Instance, error) {
		return newReader(env, deps)
	},
}

const identifier = `[a-zA-Z_][a-zA-Z0-9_]{0,127}`

var (
	identifierRE = regexp.MustCompile(`^` + identifier + `$`)
	// columnRE is a column, or a key of one that is a map. The key has no quotes or
	// backslashes, and is sent apart from the query anyway.
	columnRE = regexp.MustCompile(`^(` + identifier + `)(?:\['([^'\\[:cntrl:]]{1,256})'\])?$`)
	// codeRE is how the text of an error begins.
	codeRE = regexp.MustCompile(`^Code: (\d{1,5})\.`)
)

// reader reads the logs of containers. It keeps nothing.
type reader struct {
	http               *safehttp.Client
	address            string
	username, password string
	now                func() time.Time

	// These are parts of a query, and keys their parameters.
	table, time, seconds, body, namespace, pod, container, column string
	keys                                                          params
	// cluster is the one of logs that name none, or empty if nobody knows it.
	cluster string
}

var _ integration.LogReader = (*reader)(nil)

func newReader(env integration.Env, deps integration.Deps) (*reader, error) {
	base, err := logsource.ParseAddress(variableURL, env.Get(variableURL))
	if err != nil {
		return nil, err
	}
	if base.Path == "" {
		base.Path = "/"
	}
	r := &reader{
		http: deps.HTTP, address: base.String(), username: env.Get(variableUsername), password: env.Get(variablePassword), now: deps.Clock,
		cluster: env.Get(variableCluster), keys: params{},
	}
	for _, c := range []struct {
		variable string
		into     *string
	}{{variableTime, &r.time}, {variableSeconds, &r.seconds}, {variableBody, &r.body}} {
		name := env.Get(c.variable)
		if name == "" && c.variable == variableSeconds {
			continue
		}
		if !identifierRE.MatchString(name) {
			return nil, errors.New(c.variable + " can't be the name of a column")
		}
		*c.into = columnOf(name)
	}
	for _, c := range []struct {
		variable, key string
		into          *string
	}{
		{variableNamespace, "key_namespace", &r.namespace}, {variablePod, "key_pod", &r.pod},
		{variableContainer, "key_container", &r.container}, {variableColumn, "key_cluster", &r.column},
	} {
		parts := columnRE.FindStringSubmatch(env.Get(c.variable))
		if parts == nil {
			return nil, errors.New(c.variable + " has to be a column such as pod, or a key of a map such as ResourceAttributes['k8s.pod.name']")
		}
		*c.into = columnOf(parts[1])
		if parts[2] != "" {
			*c.into += "[{" + c.key + ":String}]"
			r.keys.setString(c.key, parts[2])
		}
	}
	database, table := env.Get(variableDatabase), env.Get(variableTable)
	switch {
	case !identifierRE.MatchString(database):
		return nil, errors.New(variableDatabase + " can't be the name of a database")
	case !identifierRE.MatchString(table):
		return nil, errors.New(variableTable + " can't be the name of a table. The database has a variable of its own")
	case r.cluster != "" && !logsource.IsCluster(r.cluster):
		return nil, errors.New(variableCluster + " can't be the name of a cluster")
	}
	r.table = quoted(database) + "." + quoted(table) + " AS " + source
	return r, logsource.CheckLogin(variableUsername, r.username, variablePassword, r.password)
}

// quoted is an identifier that isn't taken for a word of SQL. It has no backticks.
func quoted(identifier string) string { return "`" + identifier + "`" }

// source is the name of the table in a query. Columns come with it, because one that is
// called like a result of the query would be taken for that.
const source = "sartor_source"

func columnOf(identifier string) string { return source + "." + quoted(identifier) }

// params are the values of a query. ClickHouse never reads them as a part of it.
type params map[string]string

// escape is for values as ClickHouse reads them, which is like a field between tabs.
var escape = strings.NewReplacer("\\", "\\\\", "\t", "\\t", "\n", "\\n", "\r", "\\r", "\x00", "\\0").Replace

func (p params) setString(name, value string) { p[name] = escape(value) }

func (p params) setStrings(name string, values ...string) {
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = "'" + strings.ReplaceAll(escape(value), "'", "\\'") + "'"
	}
	p[name] = "[" + strings.Join(out, ",") + "]"
}

func (p params) setInt(name string, value int64) { p[name] = strconv.FormatInt(value, 10) }

// limits are the settings of every query. With readonly, it can't change anything,
// whatever the user may do.
var limits = url.Values{
	"readonly": {"2"}, "max_execution_time": {"8"}, "cancel_http_readonly_queries_on_client_close": {"1"},
	// Without it, an error in the middle of a query comes after the status 200.
	"wait_end_of_query": {"1"},
}

// codeReadOnly is the error for a user that can't change anything, and no settings either.
const codeReadOnly = 164

// errAnswer is for answers that aren't what ClickHouse documents.
var errAnswer = fmt.Errorf("%w: its answer can't be read, so it may not be ClickHouse", integration.ErrUnavailable)

func rejected(what string) error { return fmt.Errorf("%w: %s", integration.ErrRejected, what) }

// ask runs a query and returns its rows.
func ask[T any](ctx context.Context, r *reader, query string, p params) ([]T, error) {
	got, code, err := r.send(ctx, query, p, limits)
	if code == codeReadOnly {
		// Such a user can only read anyway. Its own settings have to limit the time, as the
		// documentation says.
		got, code, err = r.send(ctx, query, p, url.Values{"wait_end_of_query": {"1"}})
	}
	if err != nil {
		return nil, meaning(code, err)
	}
	var answer struct {
		Data *[]T `json:"data"`
	}
	// The error of json can quote the answer.
	if json.Unmarshal(got.Body, &answer) != nil || answer.Data == nil {
		return nil, errAnswer
	}
	return *answer.Data, nil
}

// send also returns the code of ClickHouse for an error.
func (r *reader) send(ctx context.Context, query string, p params, settings url.Values) (*safehttp.Response, int, error) {
	// In the body, the values can have any length, and aren't in the logs of proxies.
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	fields := map[string]string{"query": query + "\nFORMAT JSON"}
	for name, value := range r.keys {
		if strings.Contains(query, "{"+name+":") {
			fields["param_"+name] = value
		}
	}
	for name, value := range p {
		fields["param_"+name] = value
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if err := form.WriteField(name, fields[name]); err != nil {
			return nil, 0, err
		}
	}
	if err := form.Close(); err != nil {
		return nil, 0, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.address+"?"+settings.Encode(), &body)
	if err != nil {
		return nil, 0, rejected(variableURL + " isn't an address")
	}
	request.Header.Set("Content-Type", form.FormDataContentType())
	if r.username != "" {
		request.SetBasicAuth(r.username, r.password)
	}
	got, err := r.http.Do(request)
	if err := integration.Answered(got, err); err != nil {
		return nil, codeOf(got), err
	}
	if code := codeOf(got); code != 0 {
		return nil, code, errAnswer
	}
	return got, 0, nil
}

func codeOf(got *safehttp.Response) int {
	if got == nil {
		return 0
	}
	text := got.Header.Get("X-ClickHouse-Exception-Code")
	if text == "" {
		if m := codeRE.FindSubmatch(got.Body); m != nil {
			text = string(m[1])
		}
	}
	code, _ := strconv.Atoi(text)
	return code
}

// meaning returns an error that says what to change for those that the settings cause.
// The text of ClickHouse isn't shown, because it quotes the query.
func meaning(code int, err error) error {
	switch code {
	case 192, 193, 194, 516: // unknown user, wrong or missing password
		return fmt.Errorf("%w: check %s and %s", integration.ErrUnauthorized, variableUsername, variablePassword)
	case 497, 291: // not enough rights, no access to the database
		return fmt.Errorf("%w: the user needs SELECT on the table in %s and %s", integration.ErrUnauthorized, variableDatabase, variableTable)
	case 81:
		return rejected("there is no such database as in " + variableDatabase)
	case 60:
		return rejected("there is no such table as in " + variableTable + ", or the user can't see it")
	case 10, 16, 47: // no such column
		return rejected("the table has no column of that name. Compare the variables with _COLUMN at the end to the columns of the table")
	case 27, 41, 43, 53, 130, 386: // an operation that a type doesn't have
		return rejected("a column has another type than is needed. The time has to be DateTime64 or DateTime, the others text, and only a map can have a key")
	case 159, 160, 209: // too slow
		return fmt.Errorf("%w: the query took too long. Look at how the table is partitioned and sorted, and at %s", integration.ErrUnavailable, variableSeconds)
	case 202, 241, 252, 439: // too many queries, out of memory or threads
		return fmt.Errorf("%w: it is overloaded", integration.ErrUnavailable)
	case 201:
		return &integration.RateLimited{}
	case 164, 452: // the settings can't be changed
		return rejected("the user may not change the settings of a query. Allow max_execution_time, or use a user with readonly=1")
	}
	return err
}
