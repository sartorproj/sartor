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

// Package agents is the server's end of the connections to the agents. It keeps
// what they send, and asks them for metrics.
package agents

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/go-logr/logr"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	_ "google.golang.org/grpc/encoding/gzip" // agents compress what they send
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/drains"
	"github.com/sartorproj/sartor/internal/pki"
	"github.com/sartorproj/sartor/internal/tunnel"
)

// HelpURL says what to do when an agent is refused.
const HelpURL = "https://github.com/sartorproj/sartor/blob/main/docs/agent.md#when-the-agent-does-not-connect"

// capabilities are what this server can do.
var capabilities = []string{
	agentlink.CapabilitySnapshot, agentlink.CapabilityPromQL, agentlink.CapabilityClickHouse, agentlink.CapabilityStatus,
	agentlink.CapabilityCertificate, agentlink.CapabilityNodes, agentlink.CapabilityApply, agentlink.CapabilityChanges,
}

// The transports of an agent.
const (
	transportGRPC      = "grpc"
	transportWebSocket = "websocket"
)

const (
	// Every address can register this many agents at once, and one per second.
	// Behind a proxy, all agents have the same address.
	registerBurst = 30
	registerRate  = rate.Limit(1)
	maxLimiters   = 10_000
)

// timing is different in tests.
type timing struct {
	// hello is how long an agent has for its first message.
	hello time.Duration
	// heartbeat is how often agents say that they are there.
	heartbeat time.Duration
	// refresh is how often the sessions are compared with the database.
	refresh time.Duration
	// retry is the longest time between attempts to store something.
	retry time.Duration
	// resync is the shortest time between requests for a snapshot.
	resync time.Duration
	// renewal is the shortest time between two certificates of a session.
	renewal time.Duration
	// reconnect is the time over which agents come back when the server stops.
	reconnect time.Duration
}

var defaultTiming = timing{
	hello: 15 * time.Second, heartbeat: agentlink.HeartbeatInterval, refresh: 5 * time.Second, retry: 15 * time.Second,
	resync: time.Minute, renewal: time.Minute, reconnect: 10 * time.Second,
}

// Options are what a Hub needs.
type Options struct {
	Store *clusters.Store
	// Drains keeps what the agents report about the nodes that they empty, or is nil.
	Drains    *drains.Store
	Authority *pki.Authority
	// Name identifies this server among several.
	Name string
	// Version is the version of the server.
	Version string
	Log     logr.Logger
}

// Hub has the connections of the agents to this server.
type Hub struct {
	agentv1.UnimplementedAgentServiceServer

	options Options
	timing  timing
	server  *grpc.Server

	mu       sync.Mutex
	sessions map[string]*session // by cluster
	stopping bool
	limiters map[string]*rate.Limiter
}

// NewHub returns a hub without connections.
func NewHub(options Options) *Hub { return newHub(options, defaultTiming) }

func newHub(options Options, t timing) *Hub {
	h := &Hub{options: options, timing: t, sessions: map[string]*session{}, limiters: map[string]*rate.Limiter{}}
	h.server = grpc.NewServer(
		grpc.Creds(credentials.NewTLS(options.Authority.ServerConfig())),
		grpc.MaxRecvMsgSize(agentlink.MaxMessage), grpc.MaxConcurrentStreams(4), grpc.ConnectionTimeout(10*time.Second),
		grpc.KeepaliveParams(keepalive.ServerParameters{MaxConnectionIdle: time.Minute}),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (resp any, err error) {
			h.guard(func() { resp, err = next(ctx, req) }, func() { err = errInternal })
			return resp, err
		}),
		grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) (err error) {
			h.guard(func() { err = next(srv, stream) }, func() { err = errInternal })
			return err
		}),
	)
	agentv1.RegisterAgentServiceServer(h.server, h)
	return h
}

var errInternal = status.Error(codes.Internal, "internal error")

// guard keeps a panic from ending the server.
func (h *Hub) guard(fn, failed func()) {
	defer func() {
		if p := recover(); p != nil {
			h.options.Log.Error(fmt.Errorf("panic: %v", p), "Error in the connection of an agent", "stack", string(debug.Stack()))
			failed()
		}
	}()
	fn()
}

// Serve accepts connections until the hub is stopped or the listener fails.
func (h *Hub) Serve(l net.Listener) error {
	err := h.server.Serve(l)
	if errors.Is(err, grpc.ErrServerStopped) {
		return nil
	}
	return err
}

// Run compares the sessions with the database until ctx ends: another server may
// have the agent now, or its certificate was revoked.
func (h *Hub) Run(ctx context.Context) {
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(h.timing.refresh):
		}
		err := h.refresh(ctx)
		if err != nil && ctx.Err() == nil && !failing {
			h.options.Log.Error(err, "Could not check the connections of the agents, keeping them")
		}
		failing = err != nil
	}
}

func (h *Hub) refresh(ctx context.Context) error {
	h.mu.Lock()
	open := make([]*session, 0, len(h.sessions))
	stored := make([]clusters.Session, 0, len(h.sessions))
	for _, s := range h.sessions {
		open = append(open, s)
		stored = append(stored, s.stored)
	}
	h.mu.Unlock()
	if len(open) == 0 {
		return nil
	}
	states, err := h.options.Store.Refresh(ctx, stored)
	if err != nil {
		return err
	}
	for _, s := range open {
		switch states[s.stored] {
		case clusters.SessionSuperseded:
			s.end(superseded())
		case clusters.SessionRevoked:
			s.end(revoked())
		}
	}
	return nil
}

// Stop asks the agents to connect again, to another server or to the next one,
// and closes their connections.
func (h *Hub) Stop(ctx context.Context) {
	h.mu.Lock()
	h.stopping = true
	open := make([]*session, 0, len(h.sessions))
	for _, s := range h.sessions {
		open = append(open, s)
	}
	h.mu.Unlock()
	for _, s := range open {
		s.end(reconnect(h.timing.reconnect))
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.server.GracefulStop()
	}()
	select {
	case <-done:
	case <-ctx.Done():
		h.server.Stop()
	}
}

// Register implements the service.
func (h *Hub) Register(ctx context.Context, r *agentv1.RegisterRequest) (*agentv1.RegisterResponse, error) {
	address, _ := peerOf(ctx)
	if !h.mayRegister(address) {
		return nil, status.Error(codes.ResourceExhausted, "too many registrations from this address, try again later")
	}
	log := h.options.Log.WithValues("address", address)
	if id, ok := agentlink.TokenID(r.GetToken()); ok {
		log = log.WithValues("token", id)
	}
	registered, err := h.options.Store.Register(ctx, clusters.Registration{
		Token: r.GetToken(), CertificateRequest: r.GetCertificateRequest(), ClusterUID: clean(r.GetAgent().GetClusterUid()), Address: address,
	}, h.options.Authority)
	if err != nil {
		refusal := h.refusalOf(err, log, "Could not register an agent")
		log.Info("Agent was not registered", "reason", refusal.Reason, "message", refusal.Message)
		return nil, refusalStatus(refusal)
	}
	log.Info("Agent registered", "cluster", registered.Cluster, "certificateExpires", registered.Certificate.NotAfter)
	return &agentv1.RegisterResponse{
		Certificate: registered.Certificate.Raw, CertificateAuthorities: h.options.Authority.Trusted(), Cluster: registered.Cluster,
	}, nil
}

func (h *Hub) mayRegister(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.limiters[host]
	if !ok {
		if len(h.limiters) >= maxLimiters {
			clear(h.limiters)
		}
		l = rate.NewLimiter(registerRate, registerBurst)
		h.limiters[host] = l
	}
	return l.Allow()
}

// refusalOf returns what the agent is told. Everything that isn't its fault is
// logged, and it can try again.
func (h *Hub) refusalOf(err error, log logr.Logger, message string) *agentv1.Refused {
	var r *clusters.Refusal
	if errors.As(err, &r) {
		if err != error(r) {
			log.Error(err, message) // and something else went wrong
		}
		out := refused(r.Reason, r.Message).GetRefused()
		out.MinimumVersion = r.MinimumVersion
		return out
	}
	log.Error(err, message)
	return refused(agentv1.RefusalReason_REFUSAL_REASON_UNAVAILABLE, "the server can't answer at the moment, for example because of its database").GetRefused()
}

func refusalStatus(r *agentv1.Refused) error {
	code := codes.PermissionDenied
	if r.GetReason() == agentv1.RefusalReason_REFUSAL_REASON_UNAVAILABLE {
		code = codes.Unavailable
	}
	s := status.New(code, r.GetMessage())
	if detailed, err := s.WithDetails(r); err == nil {
		s = detailed
	}
	return s.Err()
}

func refused(reason agentv1.RefusalReason, message string) *agentv1.ConnectResponse {
	return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Refused{
		Refused: &agentv1.Refused{Reason: reason, Message: message, HelpUrl: HelpURL},
	}}
}

func superseded() *agentv1.ConnectResponse {
	return refused(agentv1.RefusalReason_REFUSAL_REASON_SUPERSEDED, "another agent of this cluster has connected")
}

func revoked() *agentv1.ConnectResponse {
	return refused(agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED, clusters.ErrRevoked.Error()+
		": register the cluster again with a new bootstrap token")
}

func invalid(format string, args ...any) *agentv1.ConnectResponse {
	return refused(agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE, fmt.Sprintf(format, args...))
}

// peerOf returns where a call comes from.
func peerOf(ctx context.Context) (address, transport string) {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return "", transportGRPC
	}
	if p.Addr.Network() == tunnel.Network {
		return p.Addr.String(), transportWebSocket
	}
	return p.Addr.String(), transportGRPC
}

const maxText = 1000

// clean makes a text of an agent fit for a log and the database.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if len(s) > maxText {
		s = strings.ToValidUTF8(s[:maxText], "")
	}
	return s
}
