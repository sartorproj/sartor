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

package agents

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/drains"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
	"github.com/sartorproj/sartor/internal/pki"
	"github.com/sartorproj/sartor/internal/podvalues"
	"github.com/sartorproj/sartor/internal/tunnel"
)

var testTiming = timing{
	hello: 2 * time.Second, heartbeat: 5 * time.Second, refresh: 50 * time.Millisecond, retry: 150 * time.Millisecond,
	resync: 0, renewal: 0, reconnect: time.Second,
}

type logBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *logBuffer) logger() logr.Logger {
	return funcr.New(func(prefix, args string) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.text.WriteString(prefix + args + "\n")
	}, funcr.Options{Verbosity: 10})
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// replica is a server with a hub.
type replica struct {
	hub     *Hub
	address string // of direct connections
	http    *httptest.Server
}

type fixture struct {
	t     *testing.T
	db    *database.DB
	store *clusters.Store
	ca    *pki.Authority
	logs  *logBuffer
}

func newFixture(t *testing.T, databaseURL string) *fixture {
	t.Helper()
	db := databasetest.Connect(t, databaseURL)
	ca, err := pki.CreateAuthority(t.TempDir())
	require.NoError(t, err)
	return &fixture{t: t, db: db, store: clusters.NewStore(db), ca: ca, logs: &logBuffer{}}
}

func (f *fixture) replica(timing timing) *replica {
	f.t.Helper()
	h := newHub(Options{Store: f.store, Drains: &drains.Store{DB: f.db}, Authority: f.ca, Name: "test", Version: "1.4.0", Log: f.logs.logger()}, timing)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(f.t, err)
	ws := tunnel.NewListener()
	// The proxy in front of the server ends TLS and sends plain HTTP.
	r := &replica{hub: h, address: l.Addr().String(), http: httptest.NewTLSServer(ws)}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { assert.NoError(f.t, h.Serve(l)) })
	wg.Go(func() { assert.NoError(f.t, h.Serve(ws)) })
	wg.Go(func() { h.Run(ctx) })
	f.t.Cleanup(func() {
		cancel()
		stopping, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		h.Stop(stopping)
		wg.Wait()
		_ = ws.Close()
		r.http.CloseClientConnections()
		r.http.Close()
	})
	return r
}

func (r *replica) dial(t *testing.T, config *tls.Config, webSocket bool) agentv1.AgentServiceClient {
	t.Helper()
	options := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(config))}
	if webSocket {
		u, err := url.Parse("wss" + strings.TrimPrefix(r.http.URL, "https") + tunnel.Path)
		require.NoError(t, err)
		options = append(options, grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return tunnel.Dial(ctx, r.http.Client(), u)
		}))
	}
	c, err := grpc.NewClient("passthrough:///"+r.address, options...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return agentv1.NewAgentServiceClient(c)
}

func (f *fixture) token(cluster string) string {
	f.t.Helper()
	by := actor.Actor{Kind: actor.System, Name: "test"}
	if err := f.store.Create(f.t.Context(), cluster, by); err != nil {
		require.ErrorIs(f.t, err, clusters.ErrExists)
	}
	secret, _, err := f.store.CreateToken(f.t.Context(), cluster, by, true, time.Hour)
	require.NoError(f.t, err)
	return secret
}

func newRequest(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	key, err := pki.NewKey()
	require.NoError(t, err)
	request, err := pki.NewRequest(key)
	require.NoError(t, err)
	return tls.Certificate{PrivateKey: key}, request
}

// register returns the TLS configuration of a registered agent.
func (f *fixture) register(r *replica, cluster string) *tls.Config {
	f.t.Helper()
	own, request := newRequest(f.t)
	resp, err := r.dial(f.t, pki.PinnedConfig(f.ca.Pin()), false).Register(f.t.Context(), &agentv1.RegisterRequest{
		Token: f.token(cluster), CertificateRequest: request, Agent: &agentv1.Agent{ClusterUid: "uid-" + cluster},
	})
	require.NoError(f.t, err)
	assert.Equal(f.t, cluster, resp.GetCluster())
	own.Certificate = [][]byte{resp.GetCertificate()}
	trusted, err := pki.ParseCertificates(resp.GetCertificateAuthorities())
	require.NoError(f.t, err)
	return pki.AgentConfig(own, trusted)
}

// agent is a scripted agent.
type agent struct {
	t      *testing.T
	stream grpc.BidiStreamingClient[agentv1.ConnectRequest, agentv1.ConnectResponse]
	number uint64
	digest agentlink.Digest
}

func helloOf(cluster, version string, capabilities ...string) *agentv1.ConnectRequest {
	return &agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{Agent: &agentv1.Agent{
		Version: version, ClusterUid: "uid-" + cluster, Instance: "a", KubernetesVersion: "v1.37.4", Capabilities: capabilities,
	}}}}
}

func (f *fixture) connect(r *replica, config *tls.Config, webSocket bool, hello *agentv1.ConnectRequest) *agent {
	f.t.Helper()
	stream, err := r.dial(f.t, config, webSocket).Connect(f.t.Context())
	require.NoError(f.t, err)
	require.NoError(f.t, stream.Send(hello))
	return &agent{t: f.t, stream: stream}
}

// welcome returns the first message, and expects Settings after it.
func (a *agent) welcome() *agentv1.Welcome {
	a.t.Helper()
	m := a.receive()
	require.NotNil(a.t, m.GetWelcome(), "%v", m)
	require.NotNil(a.t, a.receive().GetSettings())
	return m.GetWelcome()
}

func (a *agent) receive() *agentv1.ConnectResponse {
	a.t.Helper()
	m, err := a.stream.Recv()
	require.NoError(a.t, err)
	return m
}

// ended expects this as the last message.
func (a *agent) ended(want agentv1.RefusalReason) *agentv1.Refused {
	a.t.Helper()
	m := a.receive()
	require.NotNil(a.t, m.GetRefused(), "%v", m)
	require.Equal(a.t, want, m.GetRefused().GetReason(), m.GetRefused().GetMessage())
	assert.Equal(a.t, HelpURL, m.GetRefused().GetHelpUrl())
	_, err := a.stream.Recv()
	require.ErrorIs(a.t, err, io.EOF)
	return m.GetRefused()
}

func (a *agent) send(m *agentv1.ConnectRequest) {
	a.t.Helper()
	switch m.GetMessage().(type) {
	case *agentv1.ConnectRequest_Report, *agentv1.ConnectRequest_SnapshotBegin, *agentv1.ConnectRequest_Objects, *agentv1.ConnectRequest_SnapshotEnd,
		*agentv1.ConnectRequest_NodeSnapshot, *agentv1.ConnectRequest_ChangeBatch:
		a.number++
		m.Number = a.number
	}
	require.NoError(a.t, a.stream.Send(m))
}

// store sends a message and waits for its Ack.
func (a *agent) store(m *agentv1.ConnectRequest) {
	a.t.Helper()
	a.send(m)
	require.Equal(a.t, a.number, a.receive().GetAck().GetNumber())
}

func object(kind, name, content string) *agentv1.Object {
	return &agentv1.Object{
		Key: &agentv1.ObjectKey{Group: "apps", Kind: kind, Namespace: "shop", Name: name}, Version: "v1",
		Content: fmt.Appendf(nil, `{"v":%q}`, content), Hash: fmt.Appendf(nil, "%032s", content),
		Memory: []*agentv1.ContainerMemory{{Path: "p", Effective: []*agentv1.MemoryCap{{Runtime: "jvm", Setting: "-Xmx", Source: "args", Bytes: 1}}}},
	}
}

func (a *agent) objects(changed []*agentv1.Object, removed ...*agentv1.Object) *agentv1.ConnectRequest {
	m := &agentv1.Objects{Changed: changed}
	for _, o := range changed {
		a.digest.Toggle(agentlink.KeyOf(o.GetKey()), o.GetHash())
	}
	for _, o := range removed {
		a.digest.Toggle(agentlink.KeyOf(o.GetKey()), o.GetHash())
		m.Removed = append(m.Removed, o.GetKey())
	}
	return &agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Objects{Objects: m}}
}

func begin() *agentv1.ConnectRequest {
	return &agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_SnapshotBegin{SnapshotBegin: &agentv1.SnapshotBegin{}}}
}

func end() *agentv1.ConnectRequest {
	return &agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_SnapshotEnd{SnapshotEnd: &agentv1.SnapshotEnd{}}}
}

func reportOf(state agentv1.CollectorState) *agentv1.ConnectRequest {
	return &agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Report{Report: &agentv1.Report{Collectors: []*agentv1.Collector{{
		Capability: "collector.workloads/v1", Group: "apps", Kind: "Deployment", State: state, Count: 1, Message: "line\nbreak",
	}}}}}
}

func (a *agent) heartbeat() *agentv1.ConnectRequest {
	return &agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Heartbeat{Heartbeat: &agentv1.Heartbeat{Digest: a.digest[:]}}}
}

func (f *fixture) cluster(name string) clusters.Cluster {
	f.t.Helper()
	list, err := f.store.List(f.t.Context(), access.Everything())
	require.NoError(f.t, err)
	for _, c := range list {
		if c.Name == name {
			return c
		}
	}
	require.Fail(f.t, "no cluster", name)
	return clusters.Cluster{}
}

func (f *fixture) names() (out []string) {
	f.t.Helper()
	require.NoError(f.t, f.db.Query(f.t.Context(), func(rows pgx.Rows) error {
		var name string
		err := rows.Scan(&name)
		out = append(out, name)
		return err
	}, "SELECT o.kind || '/' || o.name || '=' || (content->>'v') FROM cluster_objects o JOIN clusters c ON c.id = cluster_id WHERE c.name = 'shop' ORDER BY 1"))
	return out
}

func eventually(t *testing.T, check func() bool) {
	t.Helper()
	require.Eventually(t, check, 10*time.Second, 10*time.Millisecond)
}

func TestHub_Snapshot(t *testing.T) {
	for _, webSocket := range []bool{false, true} {
		t.Run(fmt.Sprintf("webSocket=%t", webSocket), func(t *testing.T) {
			f := newFixture(t, databasetest.URL(t))
			r := f.replica(testTiming)
			config := f.register(r, "shop")
			a := f.connect(r, config, webSocket, helloOf("shop", "1.4.0"))
			w := a.welcome()
			assert.Equal(t, "shop", w.GetCluster())
			assert.Equal(t, "1.4.0", w.GetServerVersion())
			assert.Equal(t, make([]byte, 32), w.GetDigest(), "it has nothing")

			web, db := object("Deployment", "web", "1"), object("StatefulSet", "db", "1")
			a.store(reportOf(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE))
			a.store(begin())
			a.store(a.objects([]*agentv1.Object{web, db}))
			a.store(end())
			c := f.cluster("shop")
			assert.NotNil(t, c.SnapshotAt)
			assert.Equal(t, map[bool]string{false: "grpc", true: "websocket"}[webSocket], c.Transport)
			assert.Equal(t, "line break", c.Collectors[0].Message)

			web2 := object("Deployment", "web", "2")
			a.digest.Toggle(agentlink.KeyOf(web.GetKey()), web.GetHash())
			a.store(a.objects([]*agentv1.Object{web2}, db))
			assert.Equal(t, []string{"Deployment/web=2"}, f.names())
			a.send(a.heartbeat())
			require.NotNil(t, a.receive().GetHeartbeatReply())
			a.digest.Toggle(agentlink.Key{Kind: "Other"}, nil)
			a.send(a.heartbeat())
			require.NotNil(t, a.receive().GetHeartbeatReply())
			require.NotNil(t, a.receive().GetResyncRequest(), "the agent has others")

			// It connects again: what it no longer has is removed.
			a = f.connect(r, config, webSocket, helloOf("shop", "1.4.0"))
			var want agentlink.Digest
			want.Toggle(agentlink.KeyOf(web2.GetKey()), web2.GetHash())
			assert.Equal(t, want[:], a.welcome().GetDigest())
			a.store(begin())
			a.store(a.objects([]*agentv1.Object{db}))
			a.store(end())
			assert.Equal(t, []string{"StatefulSet/db=1"}, f.names())
			assert.Empty(t, f.cluster("shop").Problems)
		})
	}
}

// Objects of a kind that can't be read at the moment are kept, and don't make the
// server ask for them again and again.
func TestHub_KeepsWhatCannotBeRead(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	a := f.connect(r, config, false, helloOf("shop", "1.4.0"))
	a.welcome()
	web, db := object("Deployment", "web", "1"), object("StatefulSet", "db", "1")
	a.store(begin())
	a.store(a.objects([]*agentv1.Object{web, db}))
	a.store(end())

	a = f.connect(r, config, false, helloOf("shop", "1.4.0"))
	a.welcome()
	for range 2 {
		a.digest = agentlink.Digest{}
		a.store(reportOf(agentv1.CollectorState_COLLECTOR_STATE_FAILED))
		a.store(begin())
		a.store(a.objects([]*agentv1.Object{db}))
		a.store(end())
		assert.Equal(t, []string{"Deployment/web=1", "StatefulSet/db=1"}, f.names())
		a.send(a.heartbeat())
		require.NotNil(t, a.receive().GetHeartbeatReply())
	}
	a.store(a.objects([]*agentv1.Object{web}))
	a.send(a.heartbeat())
	require.NotNil(t, a.receive().GetHeartbeatReply())
	a.store(reportOf(agentv1.CollectorState_COLLECTOR_STATE_NOT_INSTALLED))
	a.store(begin())
	a.digest = agentlink.Digest{}
	a.store(a.objects([]*agentv1.Object{db}))
	a.store(end())
	assert.Equal(t, []string{"StatefulSet/db=1"}, f.names())
}

// An agent that isn't allowed to apply changes any more doesn't read what it applied before, and new
// pods still get those values.
func TestHub_KeepsWhatWasApplied(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	applied := object("AppliedResources", "applied", "1")
	applied.Key.Group = "autoscaling.sartorproj.io"
	report := func(state agentv1.CollectorState) *agentv1.ConnectRequest {
		m := reportOf(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE)
		m.GetReport().Collectors = append(m.GetReport().Collectors, &agentv1.Collector{Group: "autoscaling.sartorproj.io", Kind: "AppliedResources", State: state})
		return m
	}
	connected := func(report *agentv1.ConnectRequest, objects ...*agentv1.Object) []string {
		a := f.connect(r, config, false, helloOf("shop", "1.4.0"))
		a.welcome()
		a.store(report)
		a.store(begin())
		a.store(a.objects(objects))
		a.store(end())
		a.send(a.heartbeat())
		require.NotNil(t, a.receive().GetHeartbeatReply())
		return f.names()
	}
	web := object("Deployment", "web", "1")
	both := []string{"AppliedResources/applied=1", "Deployment/web=1"}
	assert.Equal(t, both, connected(report(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE), web, applied))
	assert.Equal(t, both, connected(reportOf(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE), web))
	assert.Equal(t, both, connected(report(agentv1.CollectorState_COLLECTOR_STATE_FORBIDDEN), web))
	assert.Equal(t, both, connected(report(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE), web, applied))
	assert.Equal(t, both[1:], connected(report(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE), web), "somebody has deleted it")
	connected(report(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE), web, applied)
	assert.Equal(t, both[1:], connected(report(agentv1.CollectorState_COLLECTOR_STATE_NOT_INSTALLED), web))
}

func TestHub_LeavesOutWhatTheDatabaseCannotKeep(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	a := f.connect(r, f.register(r, "shop"), false, helloOf("shop", "1.4.0"))
	a.welcome()
	bad := object("Deployment", "bad", "1")
	bad.Content = []byte(`{"v":"private\u0000"}`)
	a.store(a.objects([]*agentv1.Object{object("Deployment", "a", "1"), bad, object("Deployment", "z", "1")}))
	assert.Equal(t, []string{"Deployment/a=1", "Deployment/z=1"}, f.names())
	a.send(a.heartbeat())
	require.NotNil(t, a.receive().GetHeartbeatReply())
	a.store(a.objects([]*agentv1.Object{object("Deployment", "b", "1")}))
	assert.Contains(t, f.logs.String(), "Deployment shop/bad")
	assert.NotContains(t, f.logs.String(), "private")

	bad = object("Deployment", "a", "2")
	bad.Content = []byte(`{"v":"private\u0000"}`)
	a.store(a.objects([]*agentv1.Object{bad}))
	assert.Equal(t, []string{"Deployment/b=1", "Deployment/z=1"}, f.names(), "what was there is out of date")
}

func TestHub_RefusesInvalidMessages(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	noHash, noName, noJSON := object("Deployment", "a", "1"), object("Deployment", "", "1"), object("Deployment", "a", "1")
	noHash.Hash, noJSON.Content = nil, []byte("{")
	many := &agentv1.Report{Collectors: make([]*agentv1.Collector, maxCollectors+1)}
	for i := range many.GetCollectors() {
		many.Collectors[i] = &agentv1.Collector{}
	}
	for name, m := range map[string]*agentv1.ConnectRequest{
		"no hash":        (&agent{}).objects([]*agentv1.Object{noHash}),
		"no name":        (&agent{}).objects([]*agentv1.Object{noName}),
		"no JSON":        (&agent{}).objects([]*agentv1.Object{noJSON}),
		"end only":       end(),
		"second Hello":   helloOf("shop", "1.4.0"),
		"many collector": {Message: &agentv1.ConnectRequest_Report{Report: many}},
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			a := f.connect(r, config, false, helloOf("shop", "1.4.0"))
			a.welcome()
			a.send(m)
			a.ended(agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE)
		})
	}
	f.t = t

	a := f.connect(r, config, false, begin())
	_, err := a.stream.Recv()
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "no Hello")
	a = f.connect(r, config, false, helloOf("shop", "1.4.0"))
	a.welcome()
	huge := object("Deployment", "a", "1")
	huge.Content = []byte(`"` + strings.Repeat("x", agentlink.MaxMessage) + `"`)
	a.send(a.objects([]*agentv1.Object{huge}))
	_, err = a.stream.Recv()
	assert.Equal(t, codes.ResourceExhausted, status.Code(err), "too large")
}

func TestHub_RefusesAnAgentThatDoesNotWait(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	f := newFixture(t, proxy.URL)
	r := f.replica(testTiming)
	a := f.connect(r, f.register(r, "shop"), false, helloOf("shop", "1.4.0"))
	a.welcome()
	proxy.Cut()
	for range 2*agentlink.MaxUnacknowledged + 10 {
		a.number++
		if a.stream.Send(&agentv1.ConnectRequest{Number: a.number, Message: begin().GetMessage()}) != nil {
			break
		}
		if a.stream.Send(&agentv1.ConnectRequest{Number: a.number, Message: a.objects([]*agentv1.Object{object("Deployment", "a", "1")}).GetMessage()}) != nil {
			break
		}
	}
	for {
		m := a.receive()
		if m.GetAck() != nil {
			continue
		}
		require.Equal(t, agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE, m.GetRefused().GetReason())
		break
	}
}

func TestHub_Registration(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	secret := f.token("shop")
	first := r.dial(t, pki.PinnedConfig(f.ca.Pin()), true)
	_, request := newRequest(t)
	register := func(token string) error {
		_, err := first.Register(t.Context(), &agentv1.RegisterRequest{
			Token: token, CertificateRequest: request, Agent: &agentv1.Agent{ClusterUid: "uid-shop"},
		})
		return err
	}
	err := register("sbt_wrong")
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	details := status.Convert(err).Details()
	require.Len(t, details, 1)
	assert.Equal(t, agentv1.RefusalReason_REFUSAL_REASON_TOKEN_INVALID, details[0].(*agentv1.Refused).GetReason())
	require.NoError(t, register(secret))

	// Without a certificate there is nothing else to call.
	s, err := first.Connect(t.Context())
	require.NoError(t, err)
	_, err = s.Recv()
	assert.Equal(t, codes.Unauthenticated, status.Code(err))

	for range registerBurst {
		err = register("sbt_wrong")
	}
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
	r.hub.limiters = map[string]*rate.Limiter{}
	for i := range maxLimiters + 1 {
		require.True(t, r.hub.mayRegister(fmt.Sprint(i)))
	}
	assert.Len(t, r.hub.limiters, 1)

	id, _ := agentlink.TokenID(secret)
	logs := f.logs.String()
	assert.Contains(t, logs, id)
	assert.NotContains(t, logs, secret[len("sbt_")+len(id):])
	assert.NotContains(t, logs, "PRIVATE")
}

func TestHub_RefusesOtherAuthorities(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	other, err := pki.CreateAuthority(t.TempDir())
	require.NoError(t, err)
	_, err = r.dial(t, pki.PinnedConfig(other.Pin()), false).Register(t.Context(), &agentv1.RegisterRequest{})
	require.ErrorContains(t, err, "expected hash", "the agent doesn't trust the server")

	own, request := newRequest(t)
	c, err := other.SignAgent(request, "shop")
	require.NoError(t, err)
	own.Certificate = [][]byte{c.Raw}
	trusted, err := pki.ParseCertificates(f.ca.Trusted())
	require.NoError(t, err)
	s, err := r.dial(t, pki.AgentConfig(own, trusted), false).Connect(t.Context())
	if err == nil {
		_, err = s.Recv()
	}
	require.Error(t, err, "the server doesn't trust the agent")

	plain, err := grpc.NewClient(r.address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = plain.Close() }()
	_, err = agentv1.NewAgentServiceClient(plain).Register(t.Context(), &agentv1.RegisterRequest{})
	require.Error(t, err)
}

func TestHub_Identity(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	shop := f.register(r, "shop")
	f.register(r, "bank")
	f.connect(r, shop, false, helloOf("bank", "1.4.0")).ended(agentv1.RefusalReason_REFUSAL_REASON_OTHER_CLUSTER)
	assert.Equal(t, clusters.ProblemOtherCluster, f.cluster("shop").Problems[0].Code)
	assert.Nil(t, f.cluster("bank").ConnectedAt)

	refusal := f.connect(r, shop, false, helloOf("shop", "1.1.0")).ended(agentv1.RefusalReason_REFUSAL_REASON_AGENT_TOO_OLD)
	assert.Equal(t, "1.2", refusal.GetMinimumVersion())
	f.connect(r, shop, false, helloOf("shop", "1.2.0")).welcome()
}

func TestHub_Revocation(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	shop, bank := f.register(r, "shop"), f.register(r, "bank")
	a, b := f.connect(r, shop, false, helloOf("shop", "1.4.0")), f.connect(r, bank, false, helloOf("bank", "1.4.0"))
	a.welcome()
	b.welcome()
	require.NoError(t, f.store.Revoke(t.Context(), "shop", actor.Actor{Kind: actor.System}))
	require.NoError(t, f.store.Remove(t.Context(), "bank", actor.Actor{Kind: actor.System}))
	a.ended(agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED)
	b.ended(agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED)
	f.connect(r, shop, false, helloOf("shop", "1.4.0")).ended(agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED)
	f.connect(r, bank, false, helloOf("bank", "1.4.0")).ended(agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED)
	f.connect(r, f.register(r, "shop"), false, helloOf("shop", "1.4.0")).welcome()
}

func TestHub_Renewal(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	limited := testTiming
	limited.renewal = time.Hour
	r := f.replica(limited)
	config := f.register(r, "shop")
	a := f.connect(r, config, false, helloOf("shop", "1.4.0"))
	a.welcome()
	own, request := newRequest(t)
	ask := func(der []byte) *agentv1.CertificateIssued {
		a.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_CertificateRequest{
			CertificateRequest: &agentv1.CertificateRequest{CertificateRequest: der},
		}})
		return a.receive().GetCertificateIssued()
	}
	issued := ask(request)
	require.Empty(t, issued.GetError())
	assert.Contains(t, ask(request).GetError(), "too many")

	c, err := x509.ParseCertificate(issued.GetCertificate())
	require.NoError(t, err)
	assert.Equal(t, "shop", c.Subject.CommonName)
	own.Certificate = [][]byte{issued.GetCertificate()}
	renewed := pki.AgentConfig(own, []*x509.Certificate{mustParse(t, f.ca.Trusted()[0])})
	next := f.connect(r, renewed, false, helloOf("shop", "1.4.0"))
	next.welcome()
	a.ended(agentv1.RefusalReason_REFUSAL_REASON_SUPERSEDED)
	f.connect(r, config, false, helloOf("shop", "1.4.0")).ended(agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED)

	a = next
	assert.NotEmpty(t, ask([]byte("nothing")).GetError())
}

func mustParse(t *testing.T, der []byte) *x509.Certificate {
	t.Helper()
	c, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return c
}

// Two servers share the database, and the agent moves from one to the other.
func TestHub_SeveralServers(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	one, two := f.replica(testTiming), f.replica(testTiming)
	config := f.register(one, "shop")
	a := f.connect(one, config, false, helloOf("shop", "1.4.0"))
	a.welcome()
	b := f.connect(two, config, true, helloOf("shop", "1.4.0"))
	b.welcome()
	a.ended(agentv1.RefusalReason_REFUSAL_REASON_SUPERSEDED)
	b.store(begin())
	b.store(end())
	assert.Nil(t, f.cluster("shop").ClosedAt, "the end of the first one changes nothing")
	_, err := one.hub.session("shop", "")
	require.ErrorIs(t, err, ErrNotConnected)
}

// A session that is over in the database can't write, even before its server has
// noticed.
func TestHub_SupersededWhileWriting(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	slow := testTiming
	slow.refresh = time.Hour
	one, two := f.replica(slow), f.replica(slow)
	config := f.register(one, "shop")
	for name, m := range map[string]func(a *agent) *agentv1.ConnectRequest{
		"objects": func(a *agent) *agentv1.ConnectRequest {
			return a.objects([]*agentv1.Object{object("Deployment", "a", "1")})
		},
		"certificate": func(*agent) *agentv1.ConnectRequest {
			_, request := newRequest(t)
			return &agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_CertificateRequest{
				CertificateRequest: &agentv1.CertificateRequest{CertificateRequest: request},
			}}
		},
	} {
		a := f.connect(one, config, false, helloOf("shop", "1.4.0"))
		a.welcome()
		f.connect(two, config, false, helloOf("shop", "1.4.0")).welcome()
		a.send(m(a))
		a.ended(agentv1.RefusalReason_REFUSAL_REASON_SUPERSEDED)
		assert.Empty(t, f.names(), name)
	}
}

// The same when its certificate was revoked: it must not get another one.
func TestHub_RevokedWhileWriting(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	slow := testTiming
	slow.refresh = time.Hour
	r := f.replica(slow)
	_, request := newRequest(t)
	for _, m := range []*agentv1.ConnectRequest{
		reportOf(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE),
		{Message: &agentv1.ConnectRequest_CertificateRequest{CertificateRequest: &agentv1.CertificateRequest{CertificateRequest: request}}},
	} {
		a := f.connect(r, f.register(r, "shop"), false, helloOf("shop", "1.4.0"))
		a.welcome()
		require.NoError(t, f.store.Revoke(t.Context(), "shop", actor.Actor{Kind: actor.System}))
		a.send(m)
		a.ended(agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED)
	}
}

// An agent that sends but doesn't read can't keep its connection.
func TestHub_AgentThatDoesNotRead(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	quick := testTiming
	quick.heartbeat = 200 * time.Millisecond
	r := f.replica(quick)
	const window = 1 << 16
	c, err := grpc.NewClient("passthrough:///"+r.address, grpc.WithTransportCredentials(credentials.NewTLS(f.register(r, "shop"))),
		grpc.WithInitialWindowSize(window), grpc.WithInitialConnWindowSize(window))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	stream, err := agentv1.NewAgentServiceClient(c).Connect(t.Context())
	require.NoError(t, err)
	require.NoError(t, stream.Send(helloOf("shop", "1.4.0")))
	// Before the first connection of a cluster, the database says that it is closed.
	var open *session
	eventually(t, func() bool {
		r.hub.mu.Lock()
		defer r.hub.mu.Unlock()
		open = r.hub.sessions["shop"]
		return open != nil
	})
	// One is more than fits between the two. Answers to heartbeats alone would take
	// thousands of them.
	for range 2 {
		require.NoError(t, open.send(t.Context(), &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Settings{
			Settings: &agentv1.Settings{CertificateAuthorities: [][]byte{make([]byte, 2*window)}},
		}}))
	}
	go func() {
		a := &agent{}
		for stream.Send(a.heartbeat()) == nil {
		}
	}()
	eventually(t, func() bool { return f.cluster("shop").ClosedAt != nil })
	_, err = r.hub.session("shop", "")
	require.ErrorIs(t, err, ErrNotConnected)
}

func TestHub_DatabaseOutage(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	f := newFixture(t, proxy.URL)
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	other := f.register(r, "bank")
	a := f.connect(r, config, false, helloOf("shop", "1.4.0", agentlink.CapabilityPromQL))
	a.welcome()
	proxy.Cut()
	a.send(a.objects([]*agentv1.Object{object("Deployment", "web", "1")}))
	// The connection is still good for everything else.
	for range 3 * agentlink.MaxUnacknowledged {
		a.send(a.heartbeat())
		require.NotNil(t, a.receive().GetHeartbeatReply())
	}
	for range agentlink.MaxUnacknowledged - 1 {
		a.send(a.objects(nil))
	}
	f.connect(r, other, false, helloOf("bank", "1.4.0")).ended(agentv1.RefusalReason_REFUSAL_REASON_UNAVAILABLE)
	_, request := newRequest(t)
	_, err := r.dial(t, pki.PinnedConfig(f.ca.Pin()), false).Register(t.Context(), &agentv1.RegisterRequest{
		Token: "sbt_aaaaaaaaaaaa_" + strings.Repeat("a", 52), CertificateRequest: request, Agent: &agentv1.Agent{ClusterUid: "uid"},
	})
	assert.Equal(t, codes.Unavailable, status.Code(err))
	proxy.Restore()
	for want := range uint64(agentlink.MaxUnacknowledged) {
		require.Equal(t, want+1, a.receive().GetAck().GetNumber())
	}
	assert.Equal(t, []string{"Deployment/web=1"}, f.names())
}

func TestHub_SilentAgent(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	quick := testTiming
	quick.heartbeat, quick.hello = 50*time.Millisecond, 50*time.Millisecond
	r := f.replica(quick)
	config := f.register(r, "shop")
	a := f.connect(r, config, false, helloOf("shop", "1.4.0"))
	a.welcome()
	_, err := a.stream.Recv()
	require.ErrorIs(t, err, io.EOF)
	eventually(t, func() bool { return f.cluster("shop").ClosedAt != nil })

	s, err := r.dial(t, config, false).Connect(t.Context())
	require.NoError(t, err)
	_, err = s.Recv()
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
}

func TestHub_Stop(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	a := f.connect(r, config, true, helloOf("shop", "1.4.0"))
	a.welcome()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.hub.Stop(t.Context())
	}()
	assert.Equal(t, durationpb.New(time.Second).AsDuration(), a.receive().GetReconnect().GetSpread().AsDuration())
	<-done
	assert.NotNil(t, f.cluster("shop").ClosedAt)
	_, answer := r.hub.open(t.Context(), clusters.SessionStart{}, logr.Discard())
	assert.NotNil(t, answer.GetReconnect())
}

func TestHub_APanicEndsOnlyTheConnection(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	r.hub.options.Authority = nil
	_, err := r.dial(t, pki.PinnedConfig(f.ca.Pin()), false).Register(t.Context(), &agentv1.RegisterRequest{
		Token: f.token("shop"), CertificateRequest: func() []byte { _, der := newRequest(t); return der }(), Agent: &agentv1.Agent{ClusterUid: "uid"},
	})
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Contains(t, f.logs.String(), "panic")
	r.hub.options.Authority = f.ca
	f.register(r, "shop")
}

// proxyClient returns an HTTP client that queries through an agent.
func proxyClient(r *replica, cluster string, background bool) *http.Client {
	return &http.Client{Transport: r.hub.Transport(cluster, background)}
}

func post(ctx context.Context, c *http.Client, path string, form url.Values) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, MetricsURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, "", err
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), err
}

func (a *agent) answer(id uint64, r *agentv1.QueryResult) {
	a.t.Helper()
	r.Id = id
	a.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_QueryResult{QueryResult: r}})
}

func TestHub_Queries(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	client := proxyClient(r, "shop", false)
	_, _, err := post(t.Context(), client, instantPath, nil)
	require.ErrorIs(t, err, ErrNotConnected)
	old := f.connect(r, config, false, helloOf("shop", "1.4.0"))
	old.welcome()
	_, _, err = post(t.Context(), client, instantPath, nil)
	require.ErrorContains(t, err, "no capability query.promql/v1")

	a := f.connect(r, config, false, helloOf("shop", "1.4.0", agentlink.CapabilityPromQL))
	a.welcome()
	type result struct {
		status int
		body   string
		err    error
	}
	ask := func(ctx context.Context, c *http.Client, path string, form url.Values) chan result {
		out := make(chan result, 1)
		go func() {
			code, body, err := post(ctx, c, path, form)
			out <- result{code, body, err}
		}()
		return out
	}
	out := ask(t.Context(), client, rangePath, url.Values{"query": {"up"}, "start": {"1"}, "end": {"2"}, "step": {"60"}})
	q := a.receive().GetQuery()
	assert.Equal(t, agentv1.QueryKind_QUERY_KIND_RANGE, q.GetPromql().GetKind())
	assert.Equal(t, []string{"up", "1", "2", "60"}, []string{q.GetPromql().GetQuery(), q.GetPromql().GetStart(), q.GetPromql().GetEnd(), q.GetPromql().GetStep()})
	assert.LessOrEqual(t, q.GetTimeout().AsDuration(), agentlink.MaxQueryTime)
	a.answer(q.GetId()+100, &agentv1.QueryResult{Data: []byte("another"), Last: true})
	a.answer(q.GetId(), &agentv1.QueryResult{Status: 400, Data: []byte("ab")})
	a.answer(q.GetId(), &agentv1.QueryResult{Data: []byte("cd"), Last: true})
	assert.Equal(t, result{400, "abcd", nil}, <-out)

	out = ask(t.Context(), client, instantPath+"?time=5", url.Values{"query": {"up"}})
	q = a.receive().GetQuery()
	assert.Equal(t, agentv1.QueryKind_QUERY_KIND_INSTANT, q.GetPromql().GetKind())
	assert.Equal(t, "5", q.GetPromql().GetTime())
	a.answer(q.GetId(), &agentv1.QueryResult{Error: agentv1.QueryError_QUERY_ERROR_UNREACHABLE, Message: "no\nroute"})
	got := <-out
	require.ErrorContains(t, got.err, "no route")

	// Too much data.
	out = ask(t.Context(), client, instantPath, nil)
	id := a.receive().GetQuery().GetId()
	for range agentlink.MaxQueryResult/agentlink.QueryChunk + 1 {
		a.answer(id, &agentv1.QueryResult{Status: 200, Data: make([]byte, agentlink.QueryChunk)})
	}
	require.ErrorContains(t, (<-out).err, "too large")
	assert.Equal(t, id, a.receive().GetCancelQuery().GetId())

	// The caller goes away.
	ctx, cancel := context.WithCancel(t.Context())
	out = ask(ctx, client, instantPath, nil)
	id = a.receive().GetQuery().GetId()
	cancel()
	require.ErrorIs(t, (<-out).err, context.Canceled)
	assert.Equal(t, id, a.receive().GetCancelQuery().GetId())

	// Work in the background leaves one of the four places free.
	waiting := make([]chan result, 0, agentlink.MaxQueries)
	for range agentlink.MaxQueries {
		waiting = append(waiting, ask(t.Context(), proxyClient(r, "shop", true), instantPath, nil))
	}
	ids := make([]uint64, 0, agentlink.MaxQueries)
	for range backgroundQueries {
		ids = append(ids, a.receive().GetQuery().GetId())
	}
	out = ask(t.Context(), client, instantPath, nil)
	id = a.receive().GetQuery().GetId()
	a.answer(id, &agentv1.QueryResult{Status: 200, Last: true})
	assert.Equal(t, 200, (<-out).status)
	a.answer(ids[0], &agentv1.QueryResult{Status: 200, Last: true})
	a.receive()

	// Every call ends with the connection.
	require.NoError(t, a.stream.CloseSend())
	failed := 0
	for _, w := range waiting {
		if errors.Is((<-w).err, ErrNotConnected) {
			failed++
		}
	}
	assert.Equal(t, backgroundQueries, failed)

	for _, path := range []string{"/api/v1/labels", "/api/v1/admin/tsdb/delete_series"} {
		_, _, err := post(t.Context(), client, path, nil)
		require.ErrorContains(t, err, "only answers queries")
	}
	r2, err := http.NewRequest(http.MethodPost, MetricsURL+instantPath, strings.NewReader("query=%zz"))
	require.NoError(t, err)
	_, err = client.Do(r2)
	require.ErrorContains(t, err, "not a form")
	_, _, err = post(t.Context(), client, instantPath, url.Values{"query": {strings.Repeat("x", maxForm)}})
	require.ErrorContains(t, err, "too long")
}

func TestHub_ClickHouse(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	q := clickhouse.Query{
		Name: "fleetUsage", Version: 1, Parameters: map[string]string{"start": "1"},
		Tables: []clickhouse.Table{{Name: "workloads", Columns: []string{"cluster", "name"}, Rows: []byte("\tapi\n")}},
	}
	runner := r.hub.ClickHouse("shop", true)
	_, _, err := runner.RunQuery(t.Context(), q)
	require.ErrorIs(t, err, ErrNotConnected)
	old := f.connect(r, config, false, helloOf("shop", "1.4.0", agentlink.CapabilityPromQL))
	old.welcome()
	_, _, err = runner.RunQuery(t.Context(), q)
	require.ErrorIs(t, err, ErrNoCapability)
	require.ErrorContains(t, err, "the agent of shop can't do this: it has no capability query.clickhouse/v1")
	require.NoError(t, old.stream.CloseSend())

	a := f.connect(r, config, false, helloOf("shop", "1.5.0", agentlink.CapabilityClickHouse))
	a.welcome()
	_, _, err = post(t.Context(), proxyClient(r, "shop", false), instantPath, nil)
	require.ErrorContains(t, err, "no capability query.promql/v1")
	type result struct {
		status int
		body   string
		err    error
	}
	ask := func(q clickhouse.Query) chan result {
		out := make(chan result, 1)
		go func() {
			status, body, err := runner.RunQuery(t.Context(), q)
			out <- result{status, string(body), err}
		}()
		return out
	}
	out := ask(q)
	m := a.receive().GetQuery()
	got, err := clickhouse.QueryOf(m.GetClickhouse())
	require.NoError(t, err)
	assert.Equal(t, q, got)
	assert.LessOrEqual(t, m.GetTimeout().AsDuration(), agentlink.MaxQueryTime)
	a.answer(m.GetId(), &agentv1.QueryResult{Status: 200, Data: []byte("ab")})
	a.answer(m.GetId(), &agentv1.QueryResult{Data: []byte("cd"), Last: true})
	assert.Equal(t, result{200, "abcd", nil}, <-out)

	for reason, unsupported := range map[agentv1.QueryError]bool{
		agentv1.QueryError_QUERY_ERROR_UNSUPPORTED: true, agentv1.QueryError_QUERY_ERROR_UNREACHABLE: false,
	} {
		out = ask(q)
		a.answer(a.receive().GetQuery().GetId(), &agentv1.QueryResult{Error: reason, Message: "why", Last: true})
		err := (<-out).err
		require.ErrorContains(t, err, "why")
		assert.Equal(t, unsupported, errors.Is(err, metrics.ErrNotSupported))
	}

	random := make([]byte, agentlink.MaxMessage)
	_, _ = rand.Read(random)
	for want, size := range map[string]int{"too long": len(random), "too many workloads": agentlink.MaxQueryTable + 1} {
		large := q
		large.Tables = []clickhouse.Table{{Name: "workloads", Rows: slices.Grow(random, size)[:size]}}
		_, _, err = runner.RunQuery(t.Context(), large)
		require.ErrorContains(t, err, want)
	}

	// 20,000 workloads with names that don't compress well.
	var rows bytes.Buffer
	for i := range 20000 {
		_, _ = fmt.Fprintf(&rows, "\tteam-%d\tDeployment\tservice-%x\tapp\n", i%300, random[i*4:i*4+4])
	}
	q.Tables[0].Rows = rows.Bytes()
	out = ask(q)
	m = a.receive().GetQuery()
	got, err = clickhouse.QueryOf(m.GetClickhouse())
	require.NoError(t, err)
	assert.Equal(t, q, got)
	a.answer(m.GetId(), &agentv1.QueryResult{Status: 200, Last: true})
	require.NoError(t, (<-out).err)
}

func TestHub_SendStatus(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	require.ErrorIs(t, r.hub.SendStatus(t.Context(), "shop", &agentv1.TailoringStatus{}), ErrNotConnected)
	a := f.connect(r, config, false, helloOf("shop", "1.4.0", agentlink.CapabilityStatus))
	a.welcome()
	for _, want := range []string{"", "forbidden"} {
		done := make(chan error, 1)
		go func() { done <- r.hub.SendStatus(t.Context(), "shop", &agentv1.TailoringStatus{Name: "web"}) }()
		m := a.receive().GetTailoringStatus()
		assert.Equal(t, "web", m.GetName())
		a.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_CommandResult{CommandResult: &agentv1.CommandResult{Id: 99}}})
		a.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_CommandResult{CommandResult: &agentv1.CommandResult{Id: m.GetId(), Error: want}}})
		err := <-done
		if want == "" {
			require.NoError(t, err)
		} else {
			require.EqualError(t, err, "the agent said: "+want)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, r.hub.SendStatus(ctx, "shop", &agentv1.TailoringStatus{}), context.DeadlineExceeded)
	require.NoError(t, a.stream.CloseSend())
	require.ErrorIs(t, r.hub.SendStatus(t.Context(), "shop", &agentv1.TailoringStatus{}), ErrNotConnected)
}

// TestHub_ApplyLimits has what an agent allows. The server takes one that says it in a way it can't
// read for one that doesn't say it.
func TestHub_ApplyLimits(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	for _, tt := range []struct {
		limits *agentv1.ApplyLimits
		want   *podvalues.Limits
	}{
		{&agentv1.ApplyLimits{MaxDecreasePercent: 30}, &podvalues.Limits{MaxDecreasePercent: 30}},
		{&agentv1.ApplyLimits{MaxDecreasePercent: 30, CpuFloor: "much"}, nil},
		{&agentv1.ApplyLimits{}, &podvalues.Limits{}},
		{nil, nil},
	} {
		hello := helloOf("shop", "1.4.0", agentlink.CapabilityApply)
		hello.GetHello().ApplyLimits = tt.limits
		f.connect(r, config, false, hello).welcome()
		places, err := f.store.Places(t.Context())
		require.NoError(t, err)
		require.Len(t, places, 1)
		assert.Equal(t, tt.want, places[0].ApplyLimits)
	}
}

// TestHub_ChangesWithoutGit has the messages about changes without Git. An agent that refused one doesn't have
// it. After any other error, nobody knows.
func TestHub_ChangesWithoutGit(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	a := f.connect(r, config, false, helloOf("shop", "1.4.0"))
	a.welcome()
	require.ErrorContains(t, r.hub.SetBrake(t.Context(), "shop", &agentv1.SetBrake{}), "no capability "+agentlink.CapabilityApply)
	a = f.connect(r, config, false, helloOf("shop", "1.4.0", agentlink.CapabilityApply))
	a.welcome()
	for name, ask := range map[string]struct {
		send func() error
		id   func(*agentv1.ConnectResponse) (id uint64, content string)
	}{
		"apply": {
			func() error { return r.hub.ApplyChange(t.Context(), "shop", &agentv1.ApplyChange{Change: "c1"}) },
			func(m *agentv1.ConnectResponse) (uint64, string) {
				return m.GetApplyChange().GetId(), m.GetApplyChange().GetChange()
			},
		},
		"undo": {
			func() error { return r.hub.UndoChange(t.Context(), "shop", &agentv1.UndoChange{Change: "c1"}) },
			func(m *agentv1.ConnectResponse) (uint64, string) {
				return m.GetUndoChange().GetId(), m.GetUndoChange().GetChange()
			},
		},
		"brake": {
			func() error { return r.hub.SetBrake(t.Context(), "shop", &agentv1.SetBrake{BrakeId: "c1"}) },
			func(m *agentv1.ConnectResponse) (uint64, string) {
				return m.GetSetBrake().GetId(), m.GetSetBrake().GetBrakeId()
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, answer := range []*agentv1.CommandResult{{}, {Error: "no", Refused: true}, {Error: "the API server is away"}} {
				done := make(chan error, 1)
				go func() { done <- ask.send() }()
				id, content := ask.id(a.receive())
				assert.Equal(t, "c1", content)
				answer.Id = id
				a.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_CommandResult{CommandResult: answer}})
				err := <-done
				var refused *RefusedError
				assert.Equal(t, answer.GetRefused(), errors.As(err, &refused))
				if answer.GetError() == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, answer.GetError())
				}
			}
		})
	}
}

// An agent that wasn't installed for it is never asked to empty a node. What one says about its drains
// is stored.
func TestHub_Drains(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	a := f.connect(r, config, false, helloOf("shop", "1.4.0", agentlink.CapabilityApply))
	a.welcome()
	require.ErrorIs(t, r.hub.StartDrain(t.Context(), "shop", &agentv1.StartDrain{}), ErrNoCapability)
	require.ErrorIs(t, r.hub.StopDrain(t.Context(), "shop", &agentv1.StopDrain{}), ErrNoCapability)
	_, err := r.hub.DrainPlan(t.Context(), "shop", &agentv1.DrainPlanQuery{})
	require.ErrorIs(t, err, ErrNoCapability)

	a = f.connect(r, config, false, helloOf("shop", "1.4.0", agentlink.CapabilityDrain))
	a.welcome()
	require.ErrorIs(t, r.hub.ApplyChange(t.Context(), "shop", &agentv1.ApplyChange{}), ErrNoCapability)
	done := make(chan error, 1)
	go func() { done <- r.hub.StartDrain(t.Context(), "shop", &agentv1.StartDrain{Drain: "d1"}) }()
	start := a.receive().GetStartDrain()
	assert.Equal(t, "d1", start.GetDrain())
	a.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_CommandResult{CommandResult: &agentv1.CommandResult{Id: start.GetId(), Error: "no", Refused: true}}})
	var refused *RefusedError
	require.ErrorAs(t, <-done, &refused)
	go func() { done <- r.hub.StopDrain(t.Context(), "shop", &agentv1.StopDrain{Drain: "d1"}) }()
	stop := a.receive().GetStopDrain()
	assert.Equal(t, "d1", stop.GetDrain())
	a.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_CommandResult{CommandResult: &agentv1.CommandResult{Id: stop.GetId()}}})
	require.NoError(t, <-done)

	for data, ok := range map[string]bool{`{"nodes": 3, "blocked": []}`: true, `[`: false} {
		answers := make(chan *consolidation.DrainAnswer, 1)
		go func() {
			answer, err := r.hub.DrainPlan(t.Context(), "shop", &agentv1.DrainPlanQuery{})
			done <- err
			answers <- answer
		}()
		a.answer(a.receive().GetQuery().GetId(), &agentv1.QueryResult{Status: 200, Data: []byte(data), Last: true})
		err, answer := <-done, <-answers
		assert.Equal(t, ok, err == nil)
		if ok {
			assert.Equal(t, 3, answer.Nodes)
		}
	}

	_, err = f.db.Exec(t.Context(), `INSERT INTO node_drains (id, cluster_id, node, state, plan, dry_run, sent_at)
		SELECT 'd1', id, 'a', 'running', '{"node": "a", "evict": [], "stay": [], "blockers": []}', false, now() FROM clusters`)
	require.NoError(t, err)
	now := timestamppb.Now()
	// PostgreSQL can't keep this one, which mustn't end the connection.
	a.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_DrainReport{DrainReport: &agentv1.DrainReport{Drains: []*agentv1.Drain{
		{Drain: "d1", Node: "a", NodeUid: "uid-a", Digest: "digest", Phase: agentv1.DrainPhase_DRAIN_PHASE_EVICTING, Message: "a\x00b", StartedAt: now, UpdatedAt: now},
	}}}})
	require.Eventually(t, func() bool {
		return strings.Contains(f.logs.String(), "can't keep what the agent said about its drains")
	}, 10*time.Second, 20*time.Millisecond)
	a.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_DrainReport{DrainReport: &agentv1.DrainReport{Drains: []*agentv1.Drain{
		{Drain: "d1", Node: "a", NodeUid: "uid-a", Digest: "digest", Phase: agentv1.DrainPhase_DRAIN_PHASE_ENDED, Result: agentv1.DrainResult_DRAIN_RESULT_REMOVED, StartedAt: now, UpdatedAt: now, EndedAt: now},
	}}}})
	store := &drains.Store{DB: f.db}
	require.Eventually(t, func() bool {
		d, err := store.Get(t.Context(), "shop", "d1")
		return err == nil && d != nil && d.EndedAt != nil && d.Result == "removed"
	}, 10*time.Second, 20*time.Millisecond)
}

// Forecasts are only for the connection they were made for: another one needs all of them.
func TestHub_SendForecasts(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	_, err := r.hub.Session("shop", agentlink.CapabilityForecast)
	require.ErrorIs(t, err, ErrNotConnected)
	require.ErrorIs(t, r.hub.SendForecasts(t.Context(), "shop", 1, &agentv1.Forecasts{}), ErrNotConnected)

	a := f.connect(r, config, false, helloOf("shop", "1.4.0", agentlink.CapabilityForecast))
	a.welcome()
	session, err := r.hub.Session("shop", agentlink.CapabilityForecast)
	require.NoError(t, err)
	require.ErrorIs(t, r.hub.SendForecasts(t.Context(), "shop", session+1, &agentv1.Forecasts{}), ErrNotConnected)
	done := make(chan error, 1)
	go func() {
		done <- r.hub.SendForecasts(t.Context(), "shop", session, &agentv1.Forecasts{Complete: true})
	}()
	m := a.receive().GetForecasts()
	assert.True(t, m.GetComplete())
	a.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_CommandResult{CommandResult: &agentv1.CommandResult{Id: m.GetId()}}})
	require.NoError(t, <-done)
}

func TestCalls_AfterTheEnd(t *testing.T) {
	s := &session{over: make(chan struct{}), out: make(chan *agentv1.ConnectResponse)}
	s.calls.init()
	full := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, acquire(ctx, s, full), context.Canceled)
	require.ErrorIs(t, s.send(ctx, &agentv1.ConnectResponse{}), context.Canceled)
	close(s.over)
	s.calls.fail(ErrNotConnected)
	require.ErrorIs(t, acquire(t.Context(), s, full), ErrNotConnected)
	_, _, err := s.calls.addCommand()
	require.ErrorIs(t, err, ErrNotConnected)
	_, err = s.query(t.Context(), &agentv1.Query{})
	require.ErrorIs(t, err, ErrNotConnected)
}

func TestClean(t *testing.T) {
	assert.Equal(t, "a b c", clean("a\nb\x00c"))
	assert.Len(t, clean(strings.Repeat("x", 5000)), maxText)
	assert.Equal(t, strings.Repeat("é", 500), clean(strings.Repeat("é", 501)))
	assert.Len(t, clean("x"+strings.Repeat("é", 501)), 999)
}

type closed struct {
	io.Reader
	closed bool
}

func (c *closed) Close() error {
	c.closed = true
	return nil
}

func TestTransport_ClosesTheBody(t *testing.T) {
	for _, path := range []string{"/api/v1/labels", "/api/v1/query"} {
		body := &closed{Reader: strings.NewReader("query=up")}
		r := httptest.NewRequest(http.MethodPost, "http://agent"+path, body)
		_, err := (&Hub{}).Transport("shop", false).RoundTrip(r)
		require.Error(t, err)
		assert.True(t, body.closed, path)
	}
}
