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

package tunnel

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func serve(t *testing.T, h http.Handler) *url.URL {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	u, err := url.Parse("ws" + strings.TrimPrefix(s.URL, "http") + Path)
	require.NoError(t, err)
	return u
}

func echo(l *Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			_, _ = io.Copy(c, c)
			_ = c.Close()
		}()
	}
}

func TestTunnel(t *testing.T) {
	l := NewListener()
	defer func() { _ = l.Close() }()
	go echo(l)
	u := serve(t, l)
	c, err := Dial(t.Context(), http.DefaultClient, u)
	require.NoError(t, err)
	assert.Equal(t, Network, c.RemoteAddr().Network())
	assert.Equal(t, u.Host, c.RemoteAddr().String())

	want := bytes.Repeat([]byte("0123456789abcdef"), 1<<14)
	go func() {
		for part := want; len(part) > 0; part = part[min(len(part), 32<<10):] {
			_, _ = c.Write(part[:min(len(part), 32<<10)])
		}
	}()
	got := make([]byte, len(want))
	_, err = io.ReadFull(c, got)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	require.NoError(t, c.SetReadDeadline(time.Now().Add(10*time.Millisecond)))
	_, err = c.Read(got)
	require.Error(t, err)
	_ = c.Close()
}

func TestDial_SaysWhatIsWrong(t *testing.T) {
	_, err := Dial(t.Context(), http.DefaultClient, serve(t, http.NotFoundHandler()))
	require.ErrorContains(t, err, "404 Not Found")
	_, err = Dial(t.Context(), http.DefaultClient, serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err == nil {
			_ = c.CloseNow()
		}
	})))
	require.ErrorContains(t, err, "something else than a Sartor server")
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	_, err = Dial(t.Context(), http.DefaultClient, &url.URL{Scheme: "ws", Host: closed.Addr().String()})
	require.Error(t, err)
}

func TestListener_Refuses(t *testing.T) {
	l := NewListener()
	u := serve(t, l)

	resp, err := http.Get("http://" + u.Host + Path)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUpgradeRequired, resp.StatusCode)

	_, _, err = websocket.Dial(t.Context(), u.String(), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"https://example.com"}}})
	require.ErrorContains(t, err, "403", "a web page can't connect")

	other, _, err := websocket.Dial(t.Context(), u.String(), nil)
	require.NoError(t, err)
	_, _, err = other.Read(t.Context())
	assert.Equal(t, websocket.StatusPolicyViolation, websocket.CloseStatus(err))

	require.NoError(t, l.Close())
	require.NoError(t, l.Close())
	_, err = l.Accept()
	require.ErrorIs(t, err, net.ErrClosed)
	c, err := Dial(t.Context(), http.DefaultClient, u)
	require.NoError(t, err)
	_, err = c.Read(make([]byte, 1))
	require.Error(t, err, "the server is stopping")
	assert.Equal(t, Path, l.Addr().String())
}

func TestDial_IsNotBoundToItsContext(t *testing.T) {
	l := NewListener()
	defer func() { _ = l.Close() }()
	go echo(l)
	ctx, cancel := context.WithCancel(t.Context())
	c, err := Dial(ctx, http.DefaultClient, serve(t, l))
	require.NoError(t, err)
	cancel()
	_, err = c.Write([]byte("x"))
	require.NoError(t, err)
	_, err = io.ReadFull(c, make([]byte, 1))
	require.NoError(t, err)
	require.NoError(t, c.Close())
}
