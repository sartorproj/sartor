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

package httptransport

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShared_Get(t *testing.T) {
	s := New(nil)
	assert.Same(t, s.Get(false), s.Get(false))
	assert.Same(t, s.Get(true), s.Get(true))
	assert.NotSame(t, s.Get(false), s.Get(true))
	assert.False(t, s.Get(false).TLSClientConfig.InsecureSkipVerify)
	assert.True(t, s.Get(true).TLSClientConfig.InsecureSkipVerify)
	assert.Nil(t, s.Get(false).Proxy)

	proxy := &url.URL{Scheme: "http", Host: "proxy.example"}
	for _, insecure := range []bool{false, true} {
		got, err := New(http.ProxyURL(proxy)).Get(insecure).Proxy(&http.Request{})
		require.NoError(t, err)
		assert.Equal(t, proxy, got)
	}
}

// The server of an earlier URL gets no more requests, so its connections are idle.
func TestShared_IdleConnectionsClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var open atomic.Int64
		l := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }),
			ConnState: func(_ net.Conn, state http.ConnState) {
				switch state {
				case http.StateNew:
					open.Add(1)
				case http.StateClosed:
					open.Add(-1)
				}
			},
		}
		go func() { _ = srv.Serve(l) }()
		defer func() { _ = srv.Close() }()

		transport := New(nil).Get(false)
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			l.conns <- server
			return client, nil
		}
		resp, err := (&http.Client{Transport: transport}).Get("http://server.example")
		require.NoError(t, err)
		_, err = io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		time.Sleep(29 * time.Second)
		synctest.Wait()
		assert.EqualValues(t, 1, open.Load())
		time.Sleep(2 * time.Second)
		synctest.Wait()
		assert.Zero(t, open.Load())
	})
}

type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe"} }
