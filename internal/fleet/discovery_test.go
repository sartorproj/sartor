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

package fleet

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// scanner is a server that also scans, but only when discover runs.
func (f *fixture) scanner(db *database.DB) *Fleet {
	f.t.Helper()
	server := f.server(db)
	server.Discovery = &service.DiscoveryOptions{Interval: time.Hour}
	server.Scan = (&service.Service{Options: service.Options{Store: server.Own}}).ScanWith
	return server
}

// discover does the scans that are due until check is true.
func (f *fixture) discover(server *Fleet, check func() bool, what string) {
	f.t.Helper()
	require.NoError(f.t, server.syncScans(f.t.Context()))
	f.exec("UPDATE jobs SET run_at = now()")
	ctx, cancel := context.WithCancel(f.t.Context())
	var running sync.WaitGroup
	running.Go(func() {
		p := server.scans()
		p.Poll = 5 * time.Millisecond
		jobs.NewRunner(server.DB, logr.Discard()).RunPool(ctx, p)
	})
	defer running.Wait()
	defer cancel()
	// What a scan saves can be seen before the scan is over. One that is stopped then is
	// due again at once.
	f.eventually(func() bool { return check() && f.count("jobs WHERE leased_until IS NOT NULL") == 0 }, what)
}

func (f *fixture) found(server *Fleet) map[string]service.Discovery {
	f.t.Helper()
	all, err := server.Discoveries(f.t.Context(), access.Everything())
	require.NoError(f.t, err)
	return all
}

func recommendedCPU(t *testing.T, d service.Discovery) string {
	t.Helper()
	require.NotNil(t, d.Report, d.Error)
	require.Len(t, d.Report.Workloads, 1)
	return d.Report.Workloads[0].Containers[0].Recommended.Requests.CPU.String()
}

// TestDiscoveries has the same workload in two clusters, without a Tailoring, and the
// server in a third one with an agent.
func TestDiscoveries(t *testing.T) {
	f := newFixture(t)
	east := usage(0.1)
	f.cluster("east", east, deployment("api"))
	f.cluster("west", usage(0.2), deployment("api"))
	f.cluster("server", usage(0.3), deployment("api"))
	server := f.scanner(f.db)
	assert.Empty(t, f.found(server))
	f.discover(server, func() bool { return len(f.found(server)) == 2 }, "no reports")

	first := f.found(server)
	assert.Equal(t, "120m", recommendedCPU(t, first["east"]))
	assert.Equal(t, "240m", recommendedCPU(t, first["west"]))
	assert.Equal(t, "east", first["east"].Report.Cluster)
	assert.Equal(t, "agent", first["east"].Report.MetricsSource)
	assert.Same(t, first["east"].Report, f.found(server)["east"].Report, "it is only decoded once")
	assert.Zero(t, f.count("tailoring_status"), "a scan only reads")

	// The report stays when the next scan fails.
	var fails atomic.Bool
	fails.Store(true)
	f.agents.Connect("east", (&failing{Handler: east, fails: &fails}).start(t))
	f.discover(server, func() bool { return f.found(server)["east"].Error != "" }, "no failure")
	failed := f.found(server)["east"]
	assert.Equal(t, "120m", recommendedCPU(t, failed))
	assert.False(t, failed.FailedAt.IsZero())
	assert.Empty(t, f.found(server)["west"].Error)
	assert.Equal(t, 1, f.count("jobs WHERE kind = 'discover' AND run_at BETWEEN now() + interval '3 minutes' AND now() + interval '6 minutes'"),
		"it is tried again sooner")

	fails.Store(false)
	f.discover(server, func() bool { return f.found(server)["east"].Error == "" }, "it fails for ever")
	assert.True(t, f.found(server)["east"].FailedAt.IsZero())

	require.NoError(t, clusters.NewStore(f.db).Remove(t.Context(), "east", actor.Actor{Kind: actor.System}))
	require.NoError(t, server.syncScans(t.Context()))
	assert.NotContains(t, f.found(server), "east")
	assert.Equal(t, 1, f.count("jobs WHERE kind = 'discover'"))
}

func TestDiscoveries_NoAtelier(t *testing.T) {
	f := newFixture(t)
	f.cluster("east", usage(0.1), deployment("api"))
	server := f.scanner(f.db)
	complete := server.Own
	server.Own = store.Kubernetes{Client: fake.NewClientBuilder().WithScheme(fleettest.Scheme(t)).Build()}
	f.discover(server, func() bool { return f.found(server)["east"].Error != "" }, "no failure")
	assert.Equal(t, 1, f.count("jobs WHERE kind = 'discover' AND run_at BETWEEN now() AND now() + interval '15 seconds'"))
	server.Own = complete
	f.discover(server, func() bool { return f.found(server)["east"].Report != nil }, "no report")
}

// TestDiscoveries_AgentLeaves says nothing about the cluster then.
func TestDiscoveries_AgentLeaves(t *testing.T) {
	f := newFixture(t)
	metrics := usage(0.1)
	var left atomic.Bool
	metrics.Before = func(_ http.ResponseWriter, query string) bool {
		if strings.Contains(query, "memory") && left.CompareAndSwap(false, true) {
			f.agents.Disconnect("east")
		}
		return false
	}
	f.cluster("east", metrics, deployment("api"))
	server := f.scanner(f.db)
	f.discover(server, func() bool { return f.count("jobs WHERE failures = 1 AND leased_until IS NULL") == 1 }, "it goes on")
	assert.Empty(t, f.found(server))

	f.agents.Connect("east", metrics.Start(t))
	f.discover(server, func() bool { return len(f.found(server)) == 1 }, "no report")
	assert.Equal(t, "120m", recommendedCPU(t, f.found(server)["east"]))
}

func TestDiscoveries_DatabaseAway(t *testing.T) {
	f := newFixture(t)
	f.cluster("east", usage(0.1), deployment("api"))
	proxy := databasetest.NewProxy(t, f.url)
	server, late := f.scanner(databasetest.Connect(t, proxy.URL)), f.scanner(databasetest.Connect(t, proxy.URL))
	f.discover(server, func() bool { return len(f.found(server)) == 1 }, "no report")
	proxy.Cut()
	assert.Equal(t, "120m", recommendedCPU(t, f.found(server)["east"]))
	_, err := late.Discoveries(t.Context(), access.Everything())
	require.ErrorIs(t, err, database.ErrUnavailable)
}

func TestDiscoveries_Off(t *testing.T) {
	f := newFixture(t)
	_, err := f.server(f.db).Discoveries(t.Context(), access.Everything())
	require.ErrorIs(t, err, service.ErrDiscoveryOff)
}

// failing is a metrics backend that can be overloaded.
type failing struct {
	http.Handler
	fails *atomic.Bool
}

func (b *failing) start(t *testing.T) string {
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	return srv.URL
}

func (b *failing) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if b.fails.Load() {
		http.Error(w, "overloaded", http.StatusServiceUnavailable)
		return
	}
	b.Handler.ServeHTTP(w, r)
}
