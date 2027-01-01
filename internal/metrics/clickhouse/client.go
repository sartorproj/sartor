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

// Package clickhouse implements metrics.Source on ClickHouse tables filled by
// the OpenTelemetry collector, using ClickHouse's HTTP interface.
//
// The queries are the SQL templates in queries. They reduce samples the way the
// PromQL queries of the prometheus package do.
package clickhouse

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/redact"
)

const (
	defaultDatabase         = "default"
	defaultGaugeTable       = "otel_metrics_gauge"
	defaultSumTable         = "otel_metrics_sum"
	defaultMaxExecutionTime = 30 * time.Second

	// The tables of the preset PresetSigNoz.
	defaultSigNozDatabase  = "signoz_metrics"
	defaultSamplesTable    = "distributed_samples_v4"
	defaultTimeSeriesTable = "distributed_time_series_v4"

	// maxResultRows fails a query that returns far more than any built-in
	// query does, such as an override without the right GROUP BY.
	maxResultRows = 1_000_000
	// maxResultBytes bounds the memory a result takes.
	maxResultBytes = 128 << 20
	// maxErrorBytes bounds how much of an error response is reported.
	maxErrorBytes = 512
)

// Config holds the configuration of the ClickHouse client. Empty optional
// fields use the defaults of the exporter that fills the preset's tables.
type Config struct {
	// URL is the address of the HTTP interface, without credentials.
	URL string
	// Username and Password are sent with basic auth when Username is set.
	Username, Password string
	// InsecureSkipVerify skips TLS verification.
	InsecureSkipVerify bool
	// Database holds the metrics, in GaugeTable and SumTable or, with
	// PresetSigNoz, in SamplesTable and TimeSeriesTable.
	Database, GaugeTable, SumTable, SamplesTable, TimeSeriesTable string
	// Preset is PresetOTel (the default), PresetPrometheusNames or
	// PresetSigNoz.
	Preset string
	// ClusterAttribute, when set, is matched against Workload.Cluster in
	// every query.
	ClusterAttribute string
	// Queries are SQL templates replacing built-in queries by name.
	Queries map[string]string
	// MaxExecutionTime is the server-side limit of a query.
	MaxExecutionTime time.Duration
	// Credentials, when set, is asked before every query instead of using Username
	// and Password.
	Credentials func() (username, password string, err error)
}

// Client queries ClickHouse for container metrics.
type Client struct {
	config   Config
	endpoint string
	http     *http.Client
	queries  map[string]string
	now      func() time.Time
	// remote, when set, runs the queries instead.
	remote Runner
}

// NewClient creates a ClickHouse client. It fails on an invalid URL,
// identifier or query template and does not contact the server.
func NewClient(cfg Config) (*Client, error) {
	setDefault(&cfg.Preset, PresetOTel)
	if cfg.Preset == PresetSigNoz {
		setDefault(&cfg.Database, defaultSigNozDatabase)
	}
	setDefault(&cfg.Database, defaultDatabase)
	setDefault(&cfg.GaugeTable, defaultGaugeTable)
	setDefault(&cfg.SumTable, defaultSumTable)
	setDefault(&cfg.SamplesTable, defaultSamplesTable)
	setDefault(&cfg.TimeSeriesTable, defaultTimeSeriesTable)
	if cfg.MaxExecutionTime == 0 {
		cfg.MaxExecutionTime = defaultMaxExecutionTime
	}
	if cfg.MaxExecutionTime < time.Second {
		return nil, fmt.Errorf("invalid ClickHouse maxExecutionTime %s: must be at least 1s", cfg.MaxExecutionTime)
	}

	endpoint, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid ClickHouse URL: %w", redact.Error(err))
	}
	if endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return nil, errors.New("invalid ClickHouse URL: must be an http or https address")
	}
	if endpoint.User != nil {
		return nil, errors.New("invalid ClickHouse URL: must not contain credentials; use secretRef")
	}
	settings := endpoint.Query()
	// A query can read but not write. Unlike 1, 2 allows the settings below.
	settings.Set("readonly", "2")
	settings.Set("max_execution_time", strconv.Itoa(int(math.Ceil(cfg.MaxExecutionTime.Seconds()))))
	settings.Set("max_result_rows", strconv.Itoa(maxResultRows))
	settings.Set("cancel_http_readonly_queries_on_client_close", "1")
	// Without it an error in the middle of a query arrives after a 200.
	settings.Set("wait_end_of_query", "1")
	endpoint.RawQuery = settings.Encode()
	endpoint.Fragment = ""

	queries, err := renderQueries(cfg.Preset, identifiers{
		Database: cfg.Database, GaugeTable: cfg.GaugeTable, SumTable: cfg.SumTable,
		SamplesTable: cfg.SamplesTable, TimeSeriesTable: cfg.TimeSeriesTable,
	}, cfg.Queries)
	if err != nil {
		return nil, err
	}
	return &Client{
		config:   cfg,
		endpoint: endpoint.String(),
		queries:  queries,
		now:      time.Now,
		http: &http.Client{
			Transport: &http.Transport{
				Proxy:           http.ProxyFromEnvironment,
				TLSClientConfig: &tls.Config{InsecureSkipVerify: cfg.InsecureSkipVerify},
				IdleConnTimeout: 30 * time.Second,
			},
			// Following a redirect would drop the query or the credentials.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func setDefault(s *string, value string) {
	if *s == "" {
		*s = value
	}
}

// params are the bound parameters of a query, by name without "param_".
type params map[string]string

// escapeParam escapes a value the way ClickHouse reads a parameter: as a
// tab-separated field.
var escapeParam = strings.NewReplacer("\\", "\\\\", "\t", "\\t", "\n", "\\n", "\r", "\\r", "\x00", "\\0").Replace

func (p params) setString(name, value string) { p[name] = escapeParam(value) }

// setStrings binds an array of strings.
func (p params) setStrings(name string, values []string) {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = "'" + strings.ReplaceAll(escapeParam(v), "'", "\\'") + "'"
	}
	p[name] = "[" + strings.Join(quoted, ",") + "]"
}

func (p params) setInt(name string, value int64) { p[name] = strconv.FormatInt(value, 10) }

func (p params) setBool(name string, value bool) { p[name] = strconv.FormatBool(value) }

func (p params) setFloat(name string, value float64) {
	p[name] = strconv.FormatFloat(value, 'g', -1, 64)
}

// externalTable is a table sent along with a query, for values that exceed
// the length limit of a parameter (128 KiB by default).
type externalTable struct {
	name string
	// columns are the names of its columns, all of type String.
	columns []string
	rows    [][]string
}

// encode writes the rows as tab-separated values.
func (t externalTable) encode() Table {
	var sb bytes.Buffer
	for _, row := range t.rows {
		for i, value := range row {
			if i > 0 {
				sb.WriteByte('\t')
			}
			sb.WriteString(escapeParam(value))
		}
		sb.WriteByte('\n')
	}
	return Table{Name: t.name, Columns: t.columns, Rows: sb.Bytes()}
}

// run executes the named query and decodes every row into a T.
func run[T any](ctx context.Context, c *Client, name string, p params, tables ...externalTable) ([]T, error) {
	rows, err := c.post(ctx, name, p, tables)
	if err != nil {
		return nil, fmt.Errorf("ClickHouse query %s failed: %w", name, err)
	}
	var out []T
	for dec := json.NewDecoder(bytes.NewReader(rows)); ; {
		var raw json.RawMessage
		if err := dec.Decode(&raw); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, fmt.Errorf("ClickHouse query %s returned invalid JSON: %w", name, err)
		}
		if len(out) == 0 {
			if err := checkColumns(raw, resultColumns[name]); err != nil {
				return nil, fmt.Errorf("ClickHouse query %s: %w", name, err)
			}
		}
		var row T
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, fmt.Errorf("ClickHouse query %s returned an unexpected row: %w", name, err)
		}
		out = append(out, row)
	}
}

func checkColumns(row json.RawMessage, columns []string) error {
	var got map[string]json.RawMessage
	if err := json.Unmarshal(row, &got); err != nil {
		return fmt.Errorf("unexpected row: %w", err)
	}
	for _, column := range columns {
		if _, ok := got[column]; !ok {
			return fmt.Errorf("the result has no column %q (required: %s)", column, strings.Join(columns, ", "))
		}
	}
	return nil
}

// post runs the named query and returns its rows.
func (c *Client) post(ctx context.Context, name string, p params, tables []externalTable) ([]byte, error) {
	encoded := make([]Table, len(tables))
	for i, t := range tables {
		encoded[i] = t.encode()
	}
	if c.remote != nil {
		status, body, err := c.remote.RunQuery(ctx, Query{Name: name, Version: queryVersion(name), Parameters: p, Tables: encoded})
		if err == nil && status != http.StatusOK {
			err = failed(status, string(body))
		}
		return body, err
	}
	return c.local(ctx, name, p, encoded)
}

// local runs a query on the ClickHouse of c.
func (c *Client) local(ctx context.Context, name string, p params, tables []Table) ([]byte, error) {
	// The server enforces the limit; this only covers one that hangs.
	ctx, cancel := context.WithTimeout(ctx, c.config.MaxExecutionTime+10*time.Second)
	defer cancel()
	resp, err := c.send(ctx, c.queries[name], p, tables)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, failed(resp.StatusCode, errorText(resp))
	}
	rows, err := io.ReadAll(io.LimitReader(resp.Body, maxResultBytes+1))
	if err != nil {
		return nil, redact.Error(err)
	}
	if len(rows) > maxResultBytes {
		return nil, fmt.Errorf("the result is larger than %d MiB", maxResultBytes>>20)
	}
	return rows, nil
}

// limitCode matches TOO_MANY_ROWS, MEMORY_LIMIT_EXCEEDED and TOO_MANY_BYTES, which are about
// what a query reads. TOO_MANY_ROWS_OR_BYTES is about its result: a configured query is wrong then.
var limitCode = regexp.MustCompile(`\bCode: (158|241|307)\b`)

func failed(status int, message string) error {
	err := fmt.Errorf("HTTP %d: %s", status, message)
	if limitCode.MatchString(message) {
		return &metrics.TooLargeError{Cause: err}
	}
	return err
}

// errorText returns the beginning of the message of a response that isn't OK.
func errorText(resp *http.Response) string {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	message := strings.TrimSpace(strings.ToValidUTF8(string(body), ""))
	if code := resp.Header.Get("X-ClickHouse-Exception-Code"); message == "" && code != "" {
		// ClickHouse 24.3 sends no body for an error during execution.
		message = "Code: " + code
	}
	return message
}

// send sends a query with its parameters in the request body, so they are
// neither limited in length nor logged by proxies.
func (c *Client) send(ctx context.Context, query string, p params, tables []Table) (*http.Response, error) {
	username, password := c.config.Username, c.config.Password
	if c.config.Credentials != nil {
		var err error
		if username, password, err = c.config.Credentials(); err != nil {
			return nil, err
		}
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	fields := params{"query": query + "\nFORMAT JSONEachRow"}
	for name, value := range p {
		fields["param_"+name] = value
	}
	for name, value := range fields {
		if err := form.WriteField(name, value); err != nil {
			return nil, err
		}
	}
	endpoint := c.endpoint
	for _, t := range tables {
		w, err := form.CreateFormFile(t.Name, t.Name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(t.Rows); err != nil {
			return nil, err
		}
		endpoint += "&" + url.Values{t.Name + "_structure": {strings.Join(t.Columns, " String, ") + " String"}}.Encode()
	}
	if err := form.Close(); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return nil, redact.Error(err)
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("User-Agent", "sartor")
	if username != "" {
		req.SetBasicAuth(username, password)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, redact.Error(err)
	}
	return resp, nil
}

// number is a numeric column. ClickHouse writes NaN and infinity as null and,
// depending on its settings, 64-bit integers as strings.
type number struct {
	value float64
	valid bool
}

func (n *number) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(data), `"`)
	if s == "null" {
		*n = number{}
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("%s is not a number", data)
	}
	// As in the Prometheus client, no usage or count is negative.
	*n = number{value: v, valid: !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0}
	return nil
}

// ptr returns the value, or nil when there is none.
func (n number) ptr() *float64 {
	if !n.valid {
		return nil
	}
	return &n.value
}

// count returns the value as a count, or nil when it is not one.
func (n number) count() *int32 {
	if !n.valid || n.value > math.MaxInt32 {
		return nil
	}
	v := int32(math.Round(n.value))
	return &v
}
