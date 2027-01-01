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

// Package databasetest gives tests a PostgreSQL database.
package databasetest

import (
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database"
)

// ServerVariable is the environment variable with the URL of a PostgreSQL server
// on which the user can create databases. Tests that need one are skipped
// without it, unless SARTOR_REQUIRE_POSTGRES is set.
const ServerVariable = "SARTOR_TEST_DATABASE_URL"

// URL returns the URL of a new and empty database, which is dropped after the test.
func URL(t testing.TB) string {
	t.Helper()
	server := os.Getenv(ServerVariable)
	if server == "" {
		if os.Getenv("SARTOR_REQUIRE_POSTGRES") != "" {
			t.Fatal(ServerVariable + " is not set")
		}
		t.Skip(ServerVariable + " is not set")
	}
	u, err := url.Parse(server)
	require.NoError(t, err)
	name := "sartor_test_" + strings.ToLower(rand.Text())
	admin(t, server, "CREATE DATABASE "+name)
	t.Cleanup(func() { admin(t, server, "DROP DATABASE "+name+" WITH (FORCE)") })
	u.Path = "/" + name
	return u.String()
}

func admin(t testing.TB, server, sql string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, server)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, sql)
	require.NoError(t, err)
}

// New returns a new database that is ready.
func New(t testing.TB) *database.DB {
	t.Helper()
	return Connect(t, URL(t))
}

// Connect prepares the database with this URL and closes it after the test.
func Connect(t testing.TB, databaseURL string) *database.DB {
	t.Helper()
	db, err := database.Open(databaseURL)
	require.NoError(t, err)
	t.Cleanup(db.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, db.Prepare(ctx, logr.Discard()))
	return db
}

// Proxy passes connections on to a database until it is cut.
type Proxy struct {
	URL string

	target string
	mu     sync.Mutex
	cut    bool
	left   int // until Cut, or 0
	conns  map[net.Conn]bool
}

// NewProxy returns a proxy for the database with this URL.
func NewProxy(t testing.TB, databaseURL string) *Proxy {
	t.Helper()
	u, err := url.Parse(databaseURL)
	require.NoError(t, err)
	p := &Proxy{target: u.Host, conns: map[net.Conn]bool{}}
	if u.Port() == "" {
		p.target = net.JoinHostPort(u.Hostname(), "5432")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	u.Host = listener.Addr().String()
	p.URL = u.String()
	t.Cleanup(func() {
		_ = listener.Close()
		p.Cut()
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go p.serve(conn)
		}
	}()
	return p
}

// Cut closes all connections and every new one.
func (p *Proxy) Cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cut = true
	for conn := range p.conns {
		_ = conn.Close()
	}
	clear(p.conns)
}

// CutAt closes all connections, like Cut, instead of passing on the nth message
// from now. A commit that is passed on is always answered.
func (p *Proxy) CutAt(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.left = n
}

// count reports whether a message can be passed on.
func (p *Proxy) count() bool {
	p.mu.Lock()
	if p.left != 1 {
		p.left = max(p.left-1, 0)
		p.mu.Unlock()
		return true
	}
	p.left = 0
	p.mu.Unlock()
	p.Cut()
	return false
}

// IsCut tells whether it is cut.
func (p *Proxy) IsCut() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cut
}

// Restore lets new connections through again.
func (p *Proxy) Restore() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cut, p.left = false, 0
}

func (p *Proxy) serve(client net.Conn) {
	defer func() { _ = client.Close() }()
	server, err := net.Dial("tcp", p.target)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	p.mu.Lock()
	if p.cut {
		p.mu.Unlock()
		return
	}
	p.conns[client], p.conns[server] = true, true
	p.mu.Unlock()

	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		buffer := make([]byte, 32<<10)
		for {
			n, err := client.Read(buffer)
			if err != nil || !p.count() {
				return
			}
			if _, err := server.Write(buffer[:n]); err != nil {
				return
			}
		}
	}()
	go func() {
		_, _ = io.Copy(client, server)
		done <- struct{}{}
	}()
	<-done
}
