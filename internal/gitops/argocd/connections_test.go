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

package argocd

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

func TestConnections_SharedByClients(t *testing.T) {
	status, auth := http.StatusOK, ""
	handler := func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.WriteHeader(status)
		_, _ = w.Write([]byte("{}\n"))
	}
	srv := httptest.NewServer(http.HandlerFunc(handler))
	defer srv.Close()

	// Clients with other tokens share the connection, not the token.
	conns := newConnCounter(t)
	for _, status = range []int{http.StatusOK, http.StatusUnauthorized, http.StatusOK} {
		for _, token := range []string{"one", "two", "one"} {
			c := NewClient(Config{ServerURL: srv.URL, Token: token}, nil)
			for name, call := range map[string]func() error{
				"list":    func() error { _, err := c.ListApplications(conns.ctx); return err },
				"get":     func() error { _, err := c.GetApplication(conns.ctx, "app", ""); return err },
				"refresh": func() error { _, err := c.Refresh(conns.ctx, "app", "", true); return err },
				"sync":    func() error { _, err := c.Sync(conns.ctx, "app", "", SyncRequest{}); return err },
			} {
				err := call()
				assert.Equal(t, "Bearer "+token, auth, name)
				if status == http.StatusOK {
					assert.NoError(t, err, name)
				}
				conns.waitIdle(t)
			}
		}
	}
	assert.Equal(t, 1, conns.opened)

	other := httptest.NewServer(http.HandlerFunc(handler))
	defer other.Close()
	srv.Close()
	_, err := NewClient(Config{ServerURL: other.URL, Token: "three"}, nil).ListApplications(conns.ctx)
	require.NoError(t, err, "a changed URL")
	assert.Equal(t, "Bearer three", auth)
	assert.Equal(t, 2, conns.opened)
}

func TestConnections_Settings(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) }))
	defer srv.Close()
	_, err := NewClient(Config{ServerURL: srv.URL, InsecureSkipVerify: true}, nil).ListApplications(t.Context())
	require.NoError(t, err)
	_, err = NewClient(Config{ServerURL: srv.URL}, nil).ListApplications(t.Context())
	assert.ErrorContains(t, err, "certificate")

	assert.Nil(t, transports.Get(false).Proxy)
	assert.Equal(t, 30*time.Second, NewClient(Config{}, nil).httpClient.Timeout)
	assert.Equal(t, time.Second, NewClient(Config{Timeout: time.Second}, nil).httpClient.Timeout)
}
