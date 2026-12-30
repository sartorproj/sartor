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

package opencost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// connCounter counts the new connections of the requests with its context.
type connCounter struct {
	ctx    context.Context
	opened int
	idle   chan error
}

func newConnCounter(t *testing.T) *connCounter {
	c := &connCounter{idle: make(chan error, 1)}
	c.ctx = httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) {
			if !i.Reused {
				c.opened++
			}
		},
		PutIdleConn: func(err error) { c.idle <- err },
	})
	return c
}

// waitIdle waits until the connection of the last request can be used again. The
// transport reads the rest of a response in the background after it is closed.
func (c *connCounter) waitIdle(t *testing.T) {
	t.Helper()
	select {
	case err := <-c.idle:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the connection was not kept")
	}
}

func newClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	c, err := NewClient(cfg)
	require.NoError(t, err)
	return c
}

func TestConnections_SharedByClients(t *testing.T) {
	status := http.StatusOK
	handler := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"code":200,"data":[]}` + "\n"))
	}
	srv := httptest.NewServer(http.HandlerFunc(handler))
	defer srv.Close()

	conns := newConnCounter(t)
	for _, status = range []int{http.StatusOK, http.StatusInternalServerError, http.StatusOK} {
		for i := range 5 {
			c := newClient(t, Config{URL: srv.URL, Timeout: time.Duration(i) * time.Minute})
			for name, call := range map[string]func() error{
				"health": func() error { return c.HealthCheck(conns.ctx) },
				"allocations": func() error {
					_, err := c.GetAllocations(conns.ctx, AllocationRequest{Window: "1h", Aggregate: "cluster"})
					return err
				},
				"metrics": func() error { _, err := c.GetMetrics(conns.ctx); return err },
			} {
				err := call()
				assert.Equal(t, status != http.StatusOK, err != nil, "%s: %v", name, err)
				conns.waitIdle(t)
			}
		}
	}
	assert.Equal(t, 1, conns.opened)

	other := httptest.NewServer(http.HandlerFunc(handler))
	defer other.Close()
	srv.Close()
	assert.NoError(t, newClient(t, Config{URL: other.URL}).HealthCheck(conns.ctx), "a changed URL")
	assert.Error(t, newClient(t, Config{URL: srv.URL}).HealthCheck(conns.ctx))
	assert.Equal(t, 2, conns.opened)
}

func TestConnections_Settings(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) }))
	defer srv.Close()
	require.NoError(t, newClient(t, Config{URL: srv.URL, InsecureSkipVerify: true}).HealthCheck(t.Context()))
	assert.ErrorContains(t, newClient(t, Config{URL: srv.URL}).HealthCheck(t.Context()), "certificate")

	assert.Nil(t, transports.Get(false).Proxy)
	assert.Equal(t, 30*time.Second, newClient(t, Config{URL: srv.URL}).httpClient.Timeout)
	assert.Equal(t, time.Second, newClient(t, Config{URL: srv.URL, Timeout: time.Second}).httpClient.Timeout)
}
