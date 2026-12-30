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

package prometheus

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const connectionOK = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"1"]}]}}`

// connections counts the connections of a server.
type connections struct{ opened, closed atomic.Int64 }

func (c *connections) track(_ net.Conn, state http.ConnState) {
	switch state {
	case http.StateNew:
		c.opened.Add(1)
	case http.StateClosed:
		c.closed.Add(1)
	}
}

func (c *connections) open() int64 { return c.opened.Load() - c.closed.Load() }

func trackedServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *connections) {
	t.Helper()
	c := &connections{}
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ConnState = c.track
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, c
}

func check(t *testing.T, cfg Config) error {
	t.Helper()
	c, err := NewClient(cfg)
	require.NoError(t, err)
	return c.CheckConnection(t.Context())
}

func TestConnections_SharedByClients(t *testing.T) {
	var auth atomic.Value
	srv, conns := trackedServer(t, func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(connectionOK))
	})

	// Clients with other credentials share the connection, not the credentials.
	for range 20 {
		for want, cfg := range map[string]Config{
			"":                   {URL: srv.URL},
			"Bearer one":         {URL: srv.URL, Token: "one"},
			"Bearer two":         {URL: srv.URL, Token: "two"},
			"Basic dTpw":         {URL: srv.URL, Username: "u", Password: "p"},
			"Basic dTpjaGFuZ2Vk": {URL: srv.URL, Username: "u", Password: "changed"},
		} {
			require.NoError(t, check(t, cfg))
			assert.Equal(t, want, auth.Load())
		}
	}
	assert.EqualValues(t, 1, conns.opened.Load())
}

func TestConnections_BoundedAfterParallelQueries(t *testing.T) {
	const parallel = 30
	var arrived sync.WaitGroup
	arrived.Add(parallel)
	srv, conns := trackedServer(t, func(w http.ResponseWriter, _ *http.Request) {
		arrived.Done()
		arrived.Wait()
		_, _ = w.Write([]byte(connectionOK))
	})
	var wg sync.WaitGroup
	for range parallel {
		wg.Go(func() { assert.NoError(t, check(t, Config{URL: srv.URL})) })
	}
	wg.Wait()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.EqualValues(c, transports.Get(false).MaxIdleConnsPerHost, conns.open())
	}, 5*time.Second, 10*time.Millisecond)
}

func TestConnections_ReusedAfterErrors(t *testing.T) {
	status, body := http.StatusOK, ""
	srv, conns := trackedServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	for _, tt := range []struct {
		status int
		body   string
	}{
		{http.StatusInternalServerError, "failed"},
		{http.StatusUnauthorized, "no access"},
		{http.StatusBadRequest, `{"status":"error","errorType":"bad_data","error":"parse error"}`},
		{http.StatusServiceUnavailable, `{"status":"error","errorType":"timeout","error":"timeout"}`},
		{http.StatusOK, "not JSON"},
	} {
		status, body = tt.status, tt.body
		for range 5 {
			assert.Error(t, check(t, Config{URL: srv.URL}))
		}
	}
	assert.EqualValues(t, 1, conns.opened.Load())
}

func TestConnections_ClosedWhenCanceled(t *testing.T) {
	srv, conns := trackedServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush() // cancel while the body is read
		<-r.Context().Done()
	})
	c, err := NewClient(Config{URL: srv.URL})
	require.NoError(t, err)
	for range 5 {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		require.ErrorIs(t, c.CheckConnection(ctx), context.DeadlineExceeded)
		cancel()
	}
	assert.EventuallyWithT(t, func(c *assert.CollectT) { assert.Zero(c, conns.open()) }, 5*time.Second, 10*time.Millisecond)
}

func TestConnections_ServerRestart(t *testing.T) {
	ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(connectionOK)) }
	srv, _ := trackedServer(t, ok)
	require.NoError(t, check(t, Config{URL: srv.URL}))

	srv.Close()
	require.Error(t, check(t, Config{URL: srv.URL}))

	l, err := net.Listen("tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	again := httptest.NewUnstartedServer(http.HandlerFunc(ok))
	require.NoError(t, again.Listener.Close())
	again.Listener = l
	again.Start()
	defer again.Close()
	assert.NoError(t, check(t, Config{URL: srv.URL}))
}

// A connection whose certificate was not verified is never used by a client that
// verifies it.
func TestConnections_InsecureSkipVerify(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(connectionOK)) }))
	defer srv.Close()
	require.NoError(t, check(t, Config{URL: srv.URL, InsecureSkipVerify: true}))
	assert.ErrorContains(t, check(t, Config{URL: srv.URL}), "certificate")
}
