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

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/pki"
	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/tunnel"
	"github.com/sartorproj/sartor/internal/webhook"
)

func TestAgentFlags(t *testing.T) {
	var f agentFlags
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	f.bind(fs)
	require.NoError(t, fs.Parse(nil))
	a, err := f.start(nil, logr.Discard())
	require.NoError(t, err)
	assert.Nil(t, a, "nobody asked for agents")

	assert.Nil(t, f.newFleet(a, fleet.Options{}))
	_, err = (&agentFlags{analysis: true, interval: time.Hour, checkInterval: time.Minute}).start(nil, logr.Discard())
	require.ErrorContains(t, err, "--agent-ca-dir")
	_, err = (&agentFlags{analysis: true, interval: time.Hour, checkInterval: time.Second}).start(nil, logr.Discard())
	require.ErrorContains(t, err, "--pr-check-interval")
	_, err = (&agentFlags{writeToGit: true}).start(nil, logr.Discard())
	require.ErrorContains(t, err, "--enable-analysis")
	_, err = (&agentFlags{analysis: true}).start(nil, logr.Discard())
	require.ErrorContains(t, err, "--analysis-interval")

	dir := t.TempDir()
	f = agentFlags{caDir: dir, addr: "127.0.0.1:0"}
	_, err = f.start(nil, logr.Discard())
	require.ErrorContains(t, err, database.URLVariable)
	db := databasetest.New(t)
	_, err = f.start(db, logr.Discard())
	require.ErrorContains(t, err, "--agent-ca-dir")
	_, err = pki.CreateAuthority(dir)
	require.NoError(t, err)
	f.addr = "nowhere:x"
	_, err = f.start(db, logr.Discard())
	require.ErrorContains(t, err, "--agent-addr")
}

func TestAgentServer(t *testing.T) {
	dir := t.TempDir()
	authority, err := pki.CreateAuthority(dir)
	require.NoError(t, err)
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	proxy.Cut()
	db, err := database.Open(proxy.URL)
	require.NoError(t, err)
	defer db.Close()
	flags := agentFlags{caDir: dir, addr: "127.0.0.1:0"}
	a, err := flags.start(db, logr.Discard())
	require.NoError(t, err)

	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	options := handlerOptions{clusterName: "home", agents: a.store, enableMCP: true}
	auditLog := audit.NewLog(db, "home", logr.Discard())
	options.useDatabase(db, auditLog, webhook.NewStore(db, nil, webhook.Networks{}))
	h := a.wrap(newHandler(api.NewHandler(c), options))
	assert.Equal(t, http.StatusServiceUnavailable, do(h, http.MethodGet, tunnel.Path, nil, "").Code)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		logs := newAlertLogs(db, nil, a, logr.Discard())
		done <- useDatabase(ctx, db, auditLog, a, nil, logs, nil, nil, logr.Discard(), nothingAtStart)
	}()
	proxy.Restore()
	require.Eventually(t, db.Ready, 10*time.Second, 10*time.Millisecond)

	// There is no key at all, and still nobody gets in without one.
	for _, path := range []string{"/api/v1/tailorings", "/api/v2/clusters", mcpPath} {
		assert.Equal(t, http.StatusUnauthorized, do(h, http.MethodGet, path, nil, "").Code, path)
	}
	assert.Equal(t, http.StatusOK, do(h, http.MethodGet, "/healthz", nil, "").Code)
	assert.Equal(t, http.StatusUpgradeRequired, do(h, http.MethodGet, tunnel.Path, nil, "").Code, "agents need no API key")

	require.NoError(t, a.store.Create(t.Context(), "shop", actor.Actor{Kind: actor.System}))
	key := apikey.Key{Name: "x", Role: access.Viewer, CreatedBy: actor.Actor{Kind: actor.System}}
	token, _, err := apikey.NewStore(db).Create(t.Context(), key, time.Hour)
	require.NoError(t, err)
	rec := do(h, http.MethodGet, "/api/v2/clusters/shop", bearer(token), "")
	assert.Contains(t, rec.Body.String(), string(clusters.StateWaiting))

	// Both ways to connect lead to a server with a certificate of the authority.
	config := pki.PinnedConfig(authority.Pin())
	config.NextProtos = []string{"h2"}
	direct, err := tls.Dial("tcp", a.listener.Addr().String(), config)
	require.NoError(t, err)
	require.NoError(t, direct.Close())
	web := httptest.NewServer(h)
	defer web.Close()
	address, err := url.Parse("ws" + web.URL[len("http"):] + tunnel.Path)
	require.NoError(t, err)
	conn, err := tunnel.Dial(t.Context(), http.DefaultClient, address)
	require.NoError(t, err)
	inner := tls.Client(conn, config)
	require.NoError(t, inner.HandshakeContext(t.Context()))
	_ = inner.Close()

	stopping, stopped := context.WithTimeout(t.Context(), time.Second)
	defer stopped()
	cancel()
	a.stop(stopping)
	require.NoError(t, <-done)
	_, err = tls.Dial("tcp", a.listener.Addr().String(), config)
	require.Error(t, err)
}
