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

// Package query answers the server's queries for metrics from a Prometheus or
// ClickHouse that only the agent can reach. The server never gets the credentials.
package query

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-logr/logr"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/redact"
)

// Proxy sends queries to a Prometheus or, after NewClickHouse, to a ClickHouse.
type Proxy struct {
	// URL is its address, which can have a path and parameters.
	URL string
	// CredentialsDir has the files username and password, or token. It is empty
	// when none are needed.
	CredentialsDir     string
	InsecureSkipVerify bool
	Log                logr.Logger

	clickhouse *clickhouse.Executor
	// maxResult is agentlink.MaxQueryResult except in tests.
	maxResult int
}

// New returns a Proxy, or an error for an address that can't work.
func New(address, credentialsDir string, insecureSkipVerify bool, log logr.Logger) (*Proxy, error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, redact.Error(err)
	}
	if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("it must look like https://host[:port][/path]")
	}
	return &Proxy{
		URL: address, CredentialsDir: credentialsDir, InsecureSkipVerify: insecureSkipVerify, Log: log, maxResult: agentlink.MaxQueryResult,
	}, nil
}

// failure is why there is no answer.
type failure struct {
	reason  agentv1.QueryError
	message string
}

func (f *failure) Error() string { return f.message }

func fail(reason agentv1.QueryError, format string, args ...any) error {
	return &failure{reason: reason, message: fmt.Sprintf(format, args...)}
}

// Failed is the answer to a query that isn't run.
func Failed(id uint64, reason agentv1.QueryError, message string) *agentv1.QueryResult {
	return &agentv1.QueryResult{Id: id, Error: reason, Message: message, Last: true}
}

// Run answers a query with calls of send. It sends nothing more after ctx is done
// or send has failed.
func (p *Proxy) Run(ctx context.Context, q *agentv1.Query, send func(*agentv1.QueryResult) error) {
	timeout := agentlink.MaxQueryTime
	if t := q.GetTimeout().AsDuration(); t > 0 {
		timeout = min(timeout, t)
	}
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	began := time.Now()
	err := p.run(limited, q, send)
	p.Log.V(1).Info("Answered a query", "id", q.GetId(), "query", q.GetPromql().GetQuery()+q.GetClickhouse().GetName(), "duration", time.Since(began), "error", err)
	if err == nil || ctx.Err() != nil {
		return
	}
	var f *failure
	switch {
	case errors.As(err, &f):
	case errors.Is(limited.Err(), context.DeadlineExceeded):
		f = &failure{agentv1.QueryError_QUERY_ERROR_TIMEOUT, fmt.Sprintf("the query took longer than %s", timeout.Round(time.Millisecond))}
	default:
		f = &failure{agentv1.QueryError_QUERY_ERROR_UNREACHABLE, "the metrics can't be reached from the cluster: " + redact.Error(err).Error()}
	}
	_ = send(Failed(q.GetId(), f.reason, f.message))
}

func (p *Proxy) run(ctx context.Context, q *agentv1.Query, send func(*agentv1.QueryResult) error) error {
	status, body, err := p.ask(ctx, q)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()

	part := &agentv1.QueryResult{Id: q.GetId(), Status: int32(status)}
	for total := 0; ; {
		data := make([]byte, agentlink.QueryChunk)
		n, err := io.ReadFull(body, data)
		if total += n; total > p.maxResult {
			return fail(agentv1.QueryError_QUERY_ERROR_TOO_LARGE, "the answer is larger than %d MiB", p.maxResult>>20)
		}
		last := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if err != nil && !last {
			return err
		}
		part.Data, part.Last = data[:n], last
		if err := send(part); err != nil || last {
			return nil
		}
		part = &agentv1.QueryResult{Id: q.GetId()}
	}
}

func (p *Proxy) ask(ctx context.Context, q *agentv1.Query) (status int, body io.ReadCloser, err error) {
	if p.clickhouse != nil {
		return p.askClickHouse(ctx, q.GetClickhouse())
	}
	if q.GetClickhouse() != nil {
		return 0, nil, fail(agentv1.QueryError_QUERY_ERROR_UNSUPPORTED, "the metrics of this agent aren't in ClickHouse")
	}
	path, form, err := formOf(q.GetPromql())
	if err != nil {
		return 0, nil, err
	}
	resp, err := p.post(ctx, path, form)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, resp.Body, nil
}

func formOf(q *agentv1.PromQLQuery) (path string, form url.Values, err error) {
	form = url.Values{"query": {q.GetQuery()}}
	fields := map[string]string{}
	switch q.GetKind() {
	case agentv1.QueryKind_QUERY_KIND_INSTANT:
		path, fields["time"] = "api/v1/query", q.GetTime()
	case agentv1.QueryKind_QUERY_KIND_RANGE:
		path, fields["start"], fields["end"], fields["step"] = "api/v1/query_range", q.GetStart(), q.GetEnd(), q.GetStep()
	default:
		return "", nil, fail(agentv1.QueryError_QUERY_ERROR_UNSUPPORTED, "this agent doesn't know the query: it is older than the server")
	}
	for name, value := range fields {
		if value != "" {
			form.Set(name, value)
		}
	}
	return path, form, nil
}

func (p *Proxy) post(ctx context.Context, path string, form url.Values) (*http.Response, error) {
	config := prometheus.Config{URL: p.URL, InsecureSkipVerify: p.InsecureSkipVerify}
	var err error
	if config.Username, config.Password, config.Token, err = readCredentials(p.CredentialsDir); err != nil {
		return nil, err
	}
	endpoint, client, err := prometheus.HTTPClient(config)
	if err != nil {
		return nil, err
	}
	target := endpoint.JoinPath(path)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(request)
	if err != nil || resp.StatusCode != http.StatusMethodNotAllowed && resp.StatusCode != http.StatusNotImplemented {
		return resp, err
	}
	// Some proxies only let GET through.
	_ = resp.Body.Close()
	target.RawQuery = form.Encode()
	if request, err = http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil); err != nil {
		return nil, err
	}
	return client.Do(request)
}

// readCredentials reads them for every query, because they can be replaced.
func readCredentials(dir string) (username, password, token string, err error) {
	if dir == "" {
		return "", "", "", nil
	}
	for name, field := range map[string]*string{"username": &username, "password": &password, "token": &token} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", "", "", errors.New("the credentials for the metrics can't be read")
		}
		if name == "password" {
			*field = strings.TrimRight(string(data), "\r\n") // It can begin or end with a space.
		} else {
			*field = strings.TrimSpace(string(data))
		}
	}
	if username == "" && token == "" {
		return "", "", "", errors.New("there are no credentials for the metrics: neither a username nor a token")
	}
	return username, password, token, nil
}
