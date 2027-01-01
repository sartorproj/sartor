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

package agents

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
)

// ErrNotConnected means that the agent of a cluster isn't connected to this server.
var ErrNotConnected = errors.New("the agent of the cluster is not connected")

// ErrNoCapability means that the agent of a cluster can't do what it is asked for. It
// could before, if it was started with other flags in between.
var ErrNoCapability = errors.New("can't do this: it has no capability")

// MetricsURL is the address for a Prometheus client that uses Transport. It only
// has a form that the client accepts.
const MetricsURL = "http://agent.invalid"

// backgroundQueries is how many queries of an agent work in the background can
// use, so that people don't have to wait for it.
const backgroundQueries = agentlink.MaxQueries - 1

// calls are the questions to an agent that wait for their answers.
type calls struct {
	mu       sync.Mutex
	next     uint64
	queries  map[uint64]*pendingQuery
	commands map[uint64]chan error
	closed   error

	slots, background chan struct{}
}

type pendingQuery struct {
	status int
	data   bytes.Buffer
	// done gets nil when the answer is complete.
	done chan error
}

func (c *calls) init() {
	c.queries, c.commands = map[uint64]*pendingQuery{}, map[uint64]chan error{}
	c.slots, c.background = make(chan struct{}, agentlink.MaxQueries), make(chan struct{}, backgroundQueries)
}

// fail ends all calls, also those to come.
func (c *calls) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = err
	for id, q := range c.queries {
		q.done <- err
		delete(c.queries, id)
	}
	for id, done := range c.commands {
		done <- err
		delete(c.commands, id)
	}
}

func (c *calls) addQuery() (uint64, *pendingQuery, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed != nil {
		return 0, nil, c.closed
	}
	c.next++
	q := &pendingQuery{done: make(chan error, 1)}
	c.queries[c.next] = q
	return c.next, q, nil
}

func (c *calls) addCommand() (uint64, chan error, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed != nil {
		return 0, nil, c.closed
	}
	c.next++
	done := make(chan error, 1)
	c.commands[c.next] = done
	return c.next, done, nil
}

// drop forgets a call, and tells whether it was still waiting.
func (c *calls) drop(id uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, query := c.queries[id]
	_, command := c.commands[id]
	delete(c.queries, id)
	delete(c.commands, id)
	return query || command
}

// part takes a part of the answer to a query.
func (c *calls) part(r *agentv1.QueryResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	q := c.queries[r.GetId()]
	if q == nil {
		return // Nobody waits for it any more.
	}
	finish := func(err error) {
		q.done <- err
		delete(c.queries, r.GetId())
	}
	if r.GetError() != agentv1.QueryError_QUERY_ERROR_UNSPECIFIED {
		finish(&QueryError{Reason: r.GetError(), Message: clean(r.GetMessage())})
		return
	}
	if q.status == 0 {
		q.status = int(r.GetStatus())
	}
	if q.data.Len()+len(r.GetData()) > agentlink.MaxQueryResult {
		finish(&QueryError{Reason: agentv1.QueryError_QUERY_ERROR_TOO_LARGE, Message: "the answer is too large"})
		return
	}
	q.data.Write(r.GetData())
	if r.GetLast() {
		finish(nil)
	}
}

func (c *calls) result(r *agentv1.CommandResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	done := c.commands[r.GetId()]
	if done == nil {
		return
	}
	delete(c.commands, r.GetId())
	switch {
	case r.GetRefused():
		done <- &RefusedError{clean(r.GetError())}
	case r.GetError() != "":
		done <- errors.New("the agent said: " + clean(r.GetError()))
	default:
		done <- nil
	}
}

// QueryError says why an agent didn't answer a query.
type QueryError struct {
	Reason  agentv1.QueryError
	Message string
}

func (e *QueryError) Error() string { return "the agent did not answer the query: " + e.Message }

// Transport returns a transport for a client of the HTTP API of Prometheus. It
// sends instant and range queries to the agent of a cluster, if that is connected
// to this server. Work in the background leaves room for other queries.
func (h *Hub) Transport(cluster string, background bool) http.RoundTripper {
	return &transport{hub: h, cluster: cluster, background: background}
}

type transport struct {
	hub        *Hub
	cluster    string
	background bool
}

const (
	instantPath = "/api/v1/query"
	rangePath   = "/api/v1/query_range"
	maxForm     = agentlink.MaxMessage / 2
	// maxClickHouse leaves room for the rest of the message.
	maxClickHouse = agentlink.MaxMessage - 64<<10
)

// Connected returns the clusters whose agents are connected to this server and
// have a capability.
func (h *Hub) Connected(capability string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for cluster, s := range h.sessions {
		if slices.Contains(s.capabilities, capability) {
			out = append(out, cluster)
		}
	}
	return out
}

// session returns the session of a cluster, if its agent has a capability.
func (h *Hub) session(cluster, capability string) (*session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[cluster]
	if s == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotConnected, cluster)
	}
	if !slices.Contains(s.capabilities, capability) {
		return nil, fmt.Errorf("the agent of %s %w %s", cluster, ErrNoCapability, capability)
	}
	return s, nil
}

// RoundTrip implements http.RoundTripper.
func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	query, err := queryOf(r)
	if err != nil {
		return nil, err
	}
	answer, err := t.hub.ask(r.Context(), t.cluster, agentlink.CapabilityPromQL, t.background, &agentv1.Query{Query: &agentv1.Query_Promql{Promql: query}})
	if err != nil {
		return nil, err
	}
	return &http.Response{
		Status: http.StatusText(answer.status), StatusCode: answer.status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
		Body: io.NopCloser(&answer.data), ContentLength: int64(answer.data.Len()),
	}, nil
}

// ClickHouse returns what runs the queries of a ClickHouse client at the agent of a
// cluster, like Transport.
func (h *Hub) ClickHouse(cluster string, background bool) clickhouse.Runner {
	return &runner{hub: h, cluster: cluster, background: background}
}

type runner struct {
	hub        *Hub
	cluster    string
	background bool
}

// RunQuery implements clickhouse.Runner.
func (r *runner) RunQuery(ctx context.Context, q clickhouse.Query) (int, []byte, error) {
	query, err := q.Proto()
	if err != nil {
		return 0, nil, err
	}
	if proto.Size(query) > maxClickHouse {
		return 0, nil, errors.New("the query is too long for an agent")
	}
	answer, err := r.hub.ask(ctx, r.cluster, agentlink.CapabilityClickHouse, r.background, &agentv1.Query{Query: &agentv1.Query_Clickhouse{Clickhouse: query}})
	if e := (*QueryError)(nil); errors.As(err, &e) && e.Reason == agentv1.QueryError_QUERY_ERROR_UNSUPPORTED {
		// The analysis goes on without what it doesn't need.
		return 0, nil, fmt.Errorf("%w: %w", err, metrics.ErrNotSupported)
	}
	if err != nil {
		return 0, nil, err
	}
	return answer.status, answer.data.Bytes(), nil
}

// ask sends a query to the agent of a cluster when it has room for it.
func (h *Hub) ask(ctx context.Context, cluster, capability string, background bool, q *agentv1.Query) (*pendingQuery, error) {
	s, err := h.session(cluster, capability)
	if err != nil {
		return nil, err
	}
	if background {
		if err := acquire(ctx, s, s.calls.background); err != nil {
			return nil, err
		}
		defer func() { <-s.calls.background }()
	}
	if err := acquire(ctx, s, s.calls.slots); err != nil {
		return nil, err
	}
	defer func() { <-s.calls.slots }()
	return s.query(ctx, q)
}

func acquire(ctx context.Context, s *session, slots chan struct{}) error {
	select {
	case slots <- struct{}{}:
		return nil
	case <-s.over:
		return ErrNotConnected
	case <-ctx.Done():
		return ctx.Err()
	}
}

func queryOf(r *http.Request) (*agentv1.PromQLQuery, error) {
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}
	kind := agentv1.QueryKind_QUERY_KIND_INSTANT
	switch {
	case strings.HasSuffix(r.URL.Path, rangePath):
		kind = agentv1.QueryKind_QUERY_KIND_RANGE
	case !strings.HasSuffix(r.URL.Path, instantPath):
		return nil, fmt.Errorf("an agent only answers queries, not %s", r.URL.Path)
	}
	form := r.URL.Query()
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxForm+1))
		if err != nil {
			return nil, err
		}
		if len(body) > maxForm {
			return nil, errors.New("the query is too long for an agent")
		}
		posted, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, errors.New("the query is not a form")
		}
		for k, v := range posted {
			form[k] = v
		}
	}
	return &agentv1.PromQLQuery{
		Kind: kind, Query: form.Get("query"), Time: form.Get("time"), Start: form.Get("start"), End: form.Get("end"), Step: form.Get("step"),
	}, nil
}

// query sends q, whose id and timeout are set here.
func (s *session) query(ctx context.Context, q *agentv1.Query) (*pendingQuery, error) {
	timeout := agentlink.MaxQueryTime
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline))
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	id, pending, err := s.calls.addQuery()
	if err != nil {
		return nil, err
	}
	q.Id, q.Timeout = id, durationpb.New(timeout)
	err = s.send(ctx, &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Query{Query: q}})
	if err == nil {
		select {
		case err = <-pending.done:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if err == nil {
		return pending, nil
	}
	tooLarge := false
	if e := (*QueryError)(nil); errors.As(err, &e) {
		tooLarge = e.Reason == agentv1.QueryError_QUERY_ERROR_TOO_LARGE
	}
	if s.calls.drop(id) || tooLarge {
		// The agent needn't go on. If the message can't be sent, its own limits end
		// the query.
		select {
		case s.out <- &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_CancelQuery{CancelQuery: &agentv1.CancelQuery{Id: id}}}:
		default:
		}
	}
	return nil, err
}

// SendStatus lets the agent of a cluster write a result into the status of a
// Tailoring, and waits until it has. The id is set here.
func (h *Hub) SendStatus(ctx context.Context, cluster string, result *agentv1.TailoringStatus) error {
	s, err := h.session(cluster, agentlink.CapabilityStatus)
	if err != nil {
		return err
	}
	return s.command(ctx, func(id uint64) *agentv1.ConnectResponse {
		result.Id = id
		return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_TailoringStatus{TailoringStatus: result}}
	})
}

// Session returns a number for the connection of an agent with a capability, which is
// another one after it was lost.
func (h *Hub) Session(cluster, capability string) (int64, error) {
	s, err := h.session(cluster, capability)
	if err != nil {
		return 0, err
	}
	return s.stored.Number, nil
}

// SendForecasts lets the agent of a cluster answer KEDA with these forecasts. It fails
// with ErrNotConnected when the agent has another connection now. The id is set here.
func (h *Hub) SendForecasts(ctx context.Context, cluster string, session int64, forecasts *agentv1.Forecasts) error {
	s, err := h.session(cluster, agentlink.CapabilityForecast)
	if err != nil {
		return err
	}
	if s.stored.Number != session {
		return fmt.Errorf("%w: %s", ErrNotConnected, cluster)
	}
	return s.command(ctx, func(id uint64) *agentv1.ConnectResponse {
		forecasts.Id = id
		return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Forecasts{Forecasts: forecasts}}
	})
}

// command sends what message returns and waits until the agent has done it.
func (s *session) command(ctx context.Context, message func(id uint64) *agentv1.ConnectResponse) error {
	id, done, err := s.calls.addCommand()
	if err != nil {
		return err
	}
	defer s.calls.drop(id)
	if err := s.send(ctx, message(id)); err != nil {
		return err
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
