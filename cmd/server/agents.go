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
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/drains"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/pki"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/tunnel"
)

// agentFlags say whether agents can connect.
type agentFlags struct {
	caDir, addr string
	// addresses are for the commands that install an agent.
	addresses []string
	analysis  bool
	interval  time.Duration
	// writeToGit and checkInterval are only used with analysis.
	writeToGit    bool
	checkInterval time.Duration
}

func (f *agentFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.caDir, "agent-ca-dir", "",
		"Accept connections from agents in other clusters, with the certificate authority in this directory "+
			"(tls.crt and tls.key, as \"server agent-ca create\" writes them). It needs a database, and every "+
			"request to the API needs an API key then.")
	fs.StringVar(&f.addr, "agent-addr", ":8443",
		"The address for direct connections of agents with TLS, or \"\" for none. "+
			"Agents can always connect with WebSocket on "+tunnel.Path+" of --addr. Only used with --agent-ca-dir.")
	fs.Func("agent-server-addresses",
		"The addresses under which agents reach this server, separated by commas, such as "+
			"grpcs://sartor.example.com:8443 or wss://sartor.example.com. They are only shown to those who add a cluster.",
		func(value string) error {
			f.addresses = nil
			for address := range strings.SplitSeq(value, ",") {
				if address = strings.TrimSpace(address); address == "" {
					continue
				}
				if !apiv2.ServerAddress.MatchString(address) {
					return fmt.Errorf("%q must look like grpcs://host:port or wss://host", address)
				}
				f.addresses = append(f.addresses, address)
			}
			return nil
		})
	fs.BoolVar(&f.analysis, "enable-analysis", false,
		"Analyze the Tailorings of the clusters with an agent, and keep the results in the database. "+
			"It only recommends without --enable-git-writeback. It needs --agent-ca-dir. "+
			"No controller may analyze the Tailorings of these clusters too.")
	fs.DurationVar(&f.interval, "analysis-interval", engine.DefaultAnalysisInterval,
		"The minimum time between two analyses of a Tailoring. Only used with --enable-analysis.")
	fs.BoolVar(&f.writeToGit, "enable-git-writeback", false,
		"Allow changes in the clusters with an agent, of any kind: pull requests with the recommendations, and also "+
			"changes that the agent applies without Git where a policy says so. Those need this flag too, but no Git "+
			"provider. It needs --enable-analysis. "+
			"Nothing is written for a workload while a pull request that a controller opened for it is open.")
	fs.DurationVar(&f.checkInterval, "pr-check-interval", engine.PRCheckInterval,
		"How often the state of an open pull request is checked. At least 1m. Only used with --enable-analysis.")
}

// newFleet returns nil without --enable-analysis.
func (f *agentFlags) newFleet(a *agentServer, o fleet.Options) *fleet.Fleet {
	if !f.analysis {
		return nil
	}
	o.Clusters, o.Agents, o.Interval = a.store, a.hub, f.interval
	o.WriteToGit, o.PRCheckInterval = f.writeToGit, f.checkInterval
	o.Log.Info("the Tailorings of clusters with an agent are analyzed here", "interval", f.interval,
		"writesToGit", f.writeToGit)
	return fleet.New(o)
}

// agentServer has the connections to the agents.
type agentServer struct {
	store    *clusters.Store
	hub      *agents.Hub
	db       *database.DB
	listener net.Listener // nil without direct connections
	tunnel   *tunnel.Listener
	log      logr.Logger
	access   apiv2.AgentAccess
	serving  sync.WaitGroup
}

// caWarning is how long before its end the certificate authority is reported.
// Agents that are away for less than that learn of a new one in time.
const caWarning = 180 * 24 * time.Hour

// start returns nil without --agent-ca-dir. Agents are only accepted after run.
func (f *agentFlags) start(db *database.DB, log logr.Logger) (*agentServer, error) {
	if f.analysis && f.interval <= 0 {
		return nil, errors.New("--analysis-interval must be more than 0")
	}
	if f.analysis && f.checkInterval < engine.MinPRCheckInterval {
		return nil, fmt.Errorf("--pr-check-interval must be at least %s", engine.MinPRCheckInterval)
	}
	if f.writeToGit && !f.analysis {
		return nil, errors.New("--enable-git-writeback needs --enable-analysis")
	}
	if f.caDir == "" {
		if f.analysis {
			return nil, errors.New("--enable-analysis needs --agent-ca-dir, because the Tailorings come from agents")
		}
		return nil, nil
	}
	if db == nil {
		return nil, fmt.Errorf("--agent-ca-dir needs a database: set %s", database.URLVariable)
	}
	authority, err := pki.LoadAuthority(f.caDir)
	if err != nil {
		return nil, fmt.Errorf("--agent-ca-dir: %w", err)
	}
	name, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	a := &agentServer{db: db, store: clusters.NewStore(db), tunnel: tunnel.NewListener(), log: log.WithName("agents")}
	a.store.Log = a.log
	a.hub = agents.NewHub(agents.Options{
		Store: a.store, Drains: &drains.Store{DB: db}, Authority: authority, Name: name, Version: version, Log: a.log,
	})
	a.access = apiv2.AgentAccess{CAHash: authority.Pin(), Servers: f.addresses}
	if f.addr != "" {
		if a.listener, err = net.Listen("tcp", f.addr); err != nil {
			return nil, fmt.Errorf("--agent-addr: %w", err)
		}
	}
	a.log.Info("Agents can connect; every request to the API needs an API key",
		"directAddress", f.addr, "webSocketPath", tunnel.Path,
		"certificateAuthority", authority.Pin(), "expires", authority.NotAfter())
	if time.Until(authority.NotAfter()) < caWarning {
		a.log.Error(errors.New("the certificate authority for agents expires soon"), "Replace it as docs/agent.md says",
			"expires", authority.NotAfter())
	}
	return a, nil
}

// run accepts agents until ctx ends or stop is called. The database must be ready.
func (a *agentServer) run(ctx context.Context) {
	for _, l := range []net.Listener{a.listener, a.tunnel} {
		if l == nil {
			continue
		}
		a.serving.Go(func() {
			if err := a.hub.Serve(l); err != nil && ctx.Err() == nil {
				a.log.Error(err, "Agents can't connect any more", "address", l.Addr().String())
			}
		})
	}
	a.serving.Go(func() { a.hub.Run(ctx) })
}

// stop asks the agents to connect to another server and waits until they are gone.
func (a *agentServer) stop(ctx context.Context) {
	a.hub.Stop(ctx)
	_ = a.tunnel.Close()
	if a.listener != nil {
		_ = a.listener.Close()
	}
	a.serving.Wait()
}

// wrap serves the WebSocket connections of agents. They have a certificate
// instead of an API key.
func (a *agentServer) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != tunnel.Path:
			next.ServeHTTP(w, r)
		case !a.db.Ready():
			http.Error(w, "waiting for the database", http.StatusServiceUnavailable)
		default:
			a.tunnel.ServeHTTP(w, r)
		}
	})
}
