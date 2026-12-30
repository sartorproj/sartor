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

// Package tunnel carries the connections of agents through WebSockets, for
// networks where only HTTP gets through. What is inside is encrypted once more,
// because a proxy in between can end the outer TLS connection.
package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// Path is where the server accepts WebSockets.
	Path = "/agent/connect"
	// Network is the network of the addresses of these connections.
	Network = "websocket"

	protocol = "sartor-agent-v1"
	// maxMessage is far above what one write of a TLS connection has.
	maxMessage = 1 << 20
	// acceptTimeout is how long a connection waits for the server to take it.
	acceptTimeout = 10 * time.Second
)

type address string

func (address) Network() string  { return Network }
func (a address) String() string { return string(a) }

// conn is a WebSocket with the address of its other end.
type conn struct {
	net.Conn
	remote address
	done   func()
}

func (c *conn) RemoteAddr() net.Addr { return c.remote }

func (c *conn) Close() error {
	defer c.done()
	return c.Conn.Close()
}

// Dial opens a WebSocket to a ws or wss URL. The client's transport decides about
// proxies and the outer TLS connection.
func Dial(ctx context.Context, client *http.Client, server *url.URL) (net.Conn, error) {
	ws, resp, err := websocket.Dial(ctx, server.String(), &websocket.DialOptions{HTTPClient: client, Subprotocols: []string{protocol}})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, fmt.Errorf("the answer to the WebSocket request is %s: check that the address leads to the server "+
				"and that every proxy on the way supports WebSockets", resp.Status)
		}
		return nil, err
	}
	if ws.Subprotocol() != protocol {
		_ = ws.CloseNow()
		return nil, errors.New("something else than a Sartor server accepted the WebSocket")
	}
	ws.SetReadLimit(maxMessage)
	ctx, cancel := context.WithCancel(context.Background())
	return &conn{Conn: websocket.NetConn(ctx, ws, websocket.MessageBinary), remote: address(server.Host), done: cancel}, nil
}

// Listener accepts the WebSockets that it gets as an http.Handler.
type Listener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

var _ net.Listener = (*Listener)(nil)

// NewListener returns a listener. Something must call Accept and serve HTTP
// requests with it.
func NewListener() *Listener {
	return &Listener{conns: make(chan net.Conn), done: make(chan struct{})}
}

// ServeHTTP turns a request into a connection and returns when that is closed.
func (l *Listener) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{protocol}, CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return // Accept has answered.
	}
	if ws.Subprotocol() != protocol {
		_ = ws.Close(websocket.StatusPolicyViolation, "this is for Sartor agents only")
		return
	}
	ws.SetReadLimit(maxMessage)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &conn{Conn: websocket.NetConn(ctx, ws, websocket.MessageBinary), remote: address(r.RemoteAddr), done: cancel}
	select {
	case l.conns <- c:
		<-ctx.Done()
	case <-l.done:
		_ = ws.Close(websocket.StatusGoingAway, "the server is stopping")
	case <-time.After(acceptTimeout):
		_ = ws.Close(websocket.StatusTryAgainLater, "the server is busy")
	}
}

// Accept implements net.Listener.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener. It doesn't close connections.
func (l *Listener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

// Addr implements net.Listener.
func (l *Listener) Addr() net.Addr { return address(Path) }
