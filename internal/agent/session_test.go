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

package agent

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	discoveryfake "k8s.io/client-go/discovery/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agent/forecast"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/pki"
)

type serverStream = grpc.BidiStreamingServer[agentv1.ConnectRequest, agentv1.ConnectResponse]

// script is a server that does with each connection what a test wants.
type script struct {
	agentv1.UnimplementedAgentServiceServer
	connect  func(serverStream) error
	register func(*agentv1.RegisterRequest) (*agentv1.RegisterResponse, error)
	hello    atomic.Pointer[agentv1.Hello]
}

func (s *script) Register(_ context.Context, r *agentv1.RegisterRequest) (*agentv1.RegisterResponse, error) {
	return s.register(r)
}

func (s *script) Connect(stream serverStream) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	s.hello.Store(first.GetHello())
	return s.connect(stream)
}

// scripted returns an agent that is registered at the server of a script.
func scripted(t *testing.T, authority *pki.Authority, c *cluster, connect func(serverStream) error) *Agent {
	return (&script{connect: connect}).agent(t, authority, c)
}

func (s *script) agent(t *testing.T, authority *pki.Authority, c *cluster) *Agent {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	g := grpc.NewServer(grpc.Creds(credentials.NewTLS(authority.ServerConfig())))
	agentv1.RegisterAgentServiceServer(g, s)
	go func() { _ = g.Serve(l) }()
	t.Cleanup(g.Stop)

	key, err := pki.NewKey()
	require.NoError(t, err)
	request, err := pki.NewRequest(key)
	require.NoError(t, err)
	certificate, err := authority.SignAgent(request, "shop")
	require.NoError(t, err)
	trusted, err := pki.ParseCertificates(authority.Trusted())
	require.NoError(t, err)
	o := Options{
		Servers: []*url.URL{{Scheme: "grpcs", Host: l.Addr().String()}}, ClusterUID: c.uid, Instance: "a", Version: "1.4.0",
		Identity: SecretStore{Client: c.client, Name: types.NamespacedName{Namespace: "sartor", Name: "identity"}},
		Log:      c.logs.logger(),
	}
	require.NoError(t, o.Identity.save(t.Context(), &identity{
		clusterUID: c.uid, key: key, certificate: certificate, authorities: trusted,
	}))
	return newAgent(o, testTiming)
}

func welcome(digest []byte, heartbeat time.Duration) *agentv1.ConnectResponse {
	return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Welcome{Welcome: &agentv1.Welcome{
		Cluster: "shop", ServerVersion: "1.4.0", Digest: digest, HeartbeatInterval: durationpb.New(heartbeat),
	}}}
}

func settings(authorities [][]byte) *agentv1.ConnectResponse {
	return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Settings{
		Settings: &agentv1.Settings{CertificateAuthorities: authorities},
	}}
}

func issued(certificate []byte, message string) *agentv1.ConnectResponse {
	return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_CertificateIssued{
		CertificateIssued: &agentv1.CertificateIssued{Certificate: certificate, Error: message},
	}}
}

func ack(number uint64) *agentv1.ConnectResponse {
	return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Ack{Ack: &agentv1.Ack{Number: number}}}
}

func refusedWith(reason agentv1.RefusalReason, message string) *agentv1.ConnectResponse {
	return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Refused{Refused: &agentv1.Refused{Reason: reason, Message: message}}}
}

// How a connection ends, and what the agent says about it.
func TestSession_Ends(t *testing.T) {
	authority, _ := newAuthority(t)
	then := func(messages ...*agentv1.ConnectResponse) func(serverStream) error {
		return func(s serverStream) error {
			for _, m := range append([]*agentv1.ConnectResponse{welcome(nil, time.Hour)}, messages...) {
				if err := s.Send(m); err != nil {
					return err
				}
			}
			return nil
		}
	}
	for want, connect := range map[string]func(serverStream) error{
		"the server is silent": func(s serverStream) error {
			if err := s.Send(welcome(nil, 20*time.Millisecond)); err != nil {
				return err
			}
			<-s.Context().Done()
			return nil
		},
		"the server closed the connection":                then(),
		"the server confirmed a message that wasn't sent": then(ack(1000)),
		"go away":                               then(refusedWith(agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE, "go away")),
		"the server is stopping":                then(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Reconnect{Reconnect: &agentv1.Reconnect{}}}),
		"the server did not begin with Welcome": func(s serverStream) error { return s.Send(ack(1)) },
		"desc = broken":                         func(s serverStream) error { return errors.Join(then()(s), status.Error(codes.DataLoss, "broken")) },
	} {
		t.Run(want, func(t *testing.T) {
			a := scripted(t, authority, newCluster(t, "uid-1"), connect)
			require.ErrorContains(t, a.attempt(t.Context()), want)
		})
	}
}

// Nothing of this ends the connection.
func TestSession_CarriesOn(t *testing.T) {
	authority, _ := newAuthority(t)
	other, _ := newAuthority(t)
	c := newCluster(t, "uid-1")
	seen := make(chan *agentv1.QueryResult, 1)
	done := errors.New("done")
	a := scripted(t, authority, c, func(s serverStream) error {
		for _, m := range []*agentv1.ConnectResponse{
			welcome(nil, time.Hour), {}, settings(nil), settings([][]byte{[]byte("x")}),
			issued(nil, "too many"), issued([]byte("x"), ""), issued(other.Trusted()[0], ""),
			{Message: &agentv1.ConnectResponse_CancelQuery{CancelQuery: &agentv1.CancelQuery{Id: 5}}},
			{Message: &agentv1.ConnectResponse_Query{Query: &agentv1.Query{Id: 7}}},
		} {
			if err := s.Send(m); err != nil {
				return err
			}
		}
		for {
			m, err := s.Recv()
			if err != nil {
				return err
			}
			if r := m.GetQueryResult(); r != nil {
				seen <- r
				return status.Error(codes.DataLoss, done.Error())
			}
		}
	})
	require.ErrorContains(t, a.attempt(t.Context()), done.Error())
	r := <-seen
	assert.Equal(t, uint64(7), r.GetId())
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_UNSUPPORTED, r.GetError())
}

// The end of a snapshot gets lost. The server has all objects then, but doesn't
// know that they are all.
func TestSession_UnconfirmedSnapshot(t *testing.T) {
	authority, _ := newAuthority(t)
	c := newCluster(t, "uid-1")
	digest := make([]byte, 32)
	var snapshots atomic.Int32
	confirmEnd := false
	a := scripted(t, authority, c, func(s serverStream) error {
		// With a shorter interval, the agent would take a busy machine for a silent server.
		if err := s.Send(welcome(digest, 500*time.Millisecond)); err != nil {
			return err
		}
		began, ended := false, false
		for {
			m, err := s.Recv()
			if err != nil {
				return err
			}
			if m.GetHeartbeat() != nil && confirmEnd && began == ended {
				return nil
			}
			if m.GetSnapshotBegin() != nil {
				began = true
				snapshots.Add(1)
			}
			ended = ended || m.GetSnapshotEnd() != nil
			if m.GetNumber() == 0 {
				continue
			}
			if m.GetSnapshotEnd() != nil && !confirmEnd {
				return nil
			}
			if err := s.Send(ack(m.GetNumber())); err != nil {
				return err
			}
		}
	})
	require.ErrorContains(t, a.attempt(t.Context()), "closed the connection")
	assert.Equal(t, int32(1), snapshots.Load())
	assert.False(t, a.sync.complete)
	confirmEnd = true
	require.ErrorContains(t, a.attempt(t.Context()), "closed the connection")
	assert.Equal(t, int32(2), snapshots.Load(), "it sends another one")
	assert.True(t, a.sync.complete)
	require.ErrorContains(t, a.attempt(t.Context()), "closed the connection")
	assert.Equal(t, int32(2), snapshots.Load(), "and no more after that")
}

// failing makes the writes to the Secret fail as long as fail is true.
func failing(t *testing.T, c *cluster, fail *atomic.Bool) client.Client {
	t.Helper()
	broken := errors.New("the API server is away")
	w, ok := c.client.(client.WithWatch)
	require.True(t, ok)
	return interceptor.NewClient(w, interceptor.Funcs{
		Create: func(ctx context.Context, w client.WithWatch, o client.Object, options ...client.CreateOption) error {
			if fail.Load() {
				return broken
			}
			return w.Create(ctx, o, options...)
		},
		Update: func(ctx context.Context, w client.WithWatch, o client.Object, options ...client.UpdateOption) error {
			if fail.Load() {
				return broken
			}
			return w.Update(ctx, o, options...)
		},
	})
}

// A cluster that is upgraded while the agent is connected can do something else then.
func TestSession_ClusterCapabilities(t *testing.T) {
	authority, _ := newAuthority(t)
	server := &script{connect: func(s serverStream) error {
		if err := s.Send(welcome(nil, time.Hour)); err != nil {
			return err
		}
		<-s.Context().Done()
		return nil
	}}
	a := server.agent(t, authority, newCluster(t, "uid-1"))
	var asked atomic.Int32
	a.timing.cluster = 10 * time.Millisecond
	a.options.ClusterCapabilities = func(context.Context) ([]string, error) {
		switch asked.Add(1) {
		case 1:
			return []string{agentlink.CapabilityNoResize}, nil
		case 2:
			return nil, errors.New("the API server is being upgraded")
		case 3:
			return []string{agentlink.CapabilityNoResize}, nil
		}
		return []string{agentlink.CapabilityResize}, nil
	}
	err := a.attempt(t.Context())
	require.ErrorIs(t, err, errClusterChanged)
	assert.EqualValues(t, 4, asked.Load(), "an answer that is missing changes nothing")
	assert.Contains(t, server.hello.Load().GetAgent().GetCapabilities(), agentlink.CapabilityNoResize)
	pause, _ := a.pause(err, time.Hour)
	assert.Zero(t, pause)
	assert.Contains(t, a.describe(t.Context()).GetCapabilities(), agentlink.CapabilityResize)
}

// An API that doesn't answer must not take the time that the server waits for the agent.
func TestSession_ClusterAway(t *testing.T) {
	authority, _ := newAuthority(t)
	server := &script{connect: func(s serverStream) error { return s.Send(welcome(nil, time.Hour)) }}
	a := server.agent(t, authority, newCluster(t, "uid-1"))
	a.timing.discover = 10 * time.Millisecond
	a.options.ClusterCapabilities = func(ctx context.Context) ([]string, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	require.ErrorContains(t, a.attempt(t.Context()), "the server closed the connection")
	assert.NotContains(t, server.hello.Load().GetAgent().GetCapabilities(), agentlink.CapabilityNoResize, "nobody knows yet")
}

func TestSession_StoresAuthoritiesLater(t *testing.T) {
	authority, _ := newAuthority(t)
	next, _ := newAuthority(t)
	c := newCluster(t, "uid-1")
	var fail atomic.Bool
	a := scripted(t, authority, c, func(s serverStream) error {
		both := append(authority.Trusted(), next.Trusted()...)
		if err := errors.Join(s.Send(welcome(nil, time.Hour)), s.Send(settings(both))); err != nil {
			return err
		}
		<-s.Context().Done()
		return nil
	})
	a.options.Identity.Client = failing(t, c, &fail)
	a.timing.renewAgain = 10 * time.Millisecond
	fail.Store(true)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.attempt(ctx) }()
	eventually(t, func() bool { return strings.Contains(c.logs.String(), "Could not store the certificate authorities") }, "it says so")
	fail.Store(false)
	eventually(t, func() bool {
		list, err := pki.DecodeCertificates(c.secret().Data["ca.crt"])
		return err == nil && len(list) == 2
	}, "stored after all")
	cancel()
	require.Error(t, <-done)
}

// A key that isn't stored must not be used: a certificate for it would be lost with
// the process, and the token with it.
func TestAgent_KeyIsStoredFirst(t *testing.T) {
	s := newServer(t)
	authority, _ := newAuthority(t)
	r := s.start(authority, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1")
	c.putToken(s.token("shop", false))
	o := c.options(r, r.grpc)
	var fail atomic.Bool
	o.Identity.Client = failing(t, c, &fail)
	fail.Store(true)
	a := newAgent(o, testTiming)
	for range 2 {
		require.ErrorContains(t, a.attempt(t.Context()), "the API server is away")
		assert.Nil(t, a.identity.nextKey)
		assert.Nil(t, s.cluster("shop").RegisteredAt)
	}
	fail.Store(false)
	require.NoError(t, a.register(t.Context()))
	assert.NotNil(t, s.cluster("shop").RegisteredAt)
}

// Objects that were deleted while their kind can't be watched are removed as soon
// as it can be read again.
func TestAgent_FailedKindRecovers(t *testing.T) {
	s := newServer(t)
	authority, _ := newAuthority(t)
	r := s.start(authority, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1), deployment("api", 1))
	c.putToken(s.token("shop", false))
	p := c.run(c.options(r, r.grpc), testTiming)
	s.waitFor("api=1", "web=1")
	p.stop()
	require.NoError(t, c.dynamic.Resource(deployments).Namespace("shop").Delete(t.Context(), "api", metav1.DeleteOptions{}))

	// The first list succeeds, and nothing after it.
	var broken atomic.Bool
	broken.Store(true)
	var lists atomic.Int32
	c.dynamic.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return broken.Load() && lists.Add(1) > 1, nil, errors.New("broken")
	})
	c.dynamic.PrependWatchReactor("*", func(k8stesting.Action) (bool, watch.Interface, error) {
		return broken.Load(), nil, errors.New("broken")
	})
	o := c.options(r, r.grpc)
	disco := &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{Resources: []*metav1.APIResourceList{{
		GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Kind: "Deployment", Namespaced: true}},
	}}}}
	runner := collect.NewRunner(c.dynamic, disco, logr.Discard())
	runner.Retry = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Go(func() { runner.Run(ctx, o.Collectors) })
	failed := func() bool {
		return o.Collectors[0].Status().State == agentv1.CollectorState_COLLECTOR_STATE_FAILED && lists.Load() > 1
	}
	eventually(t, failed, "the kind can't be read")
	wg.Go(func() { assert.NoError(t, newAgent(o, testTiming).Start(ctx)) })
	eventually(t, func() bool {
		list := s.cluster("shop").Collectors
		return len(list) == 1 && list[0].State == clusters.CollectorFailed
	}, "the server knows it")
	broken.Store(false)
	s.waitFor("web=1")
}

// A server with the right authority that answers nonsense changes nothing.
func TestAgent_RegistrationThatCannotBeUsed(t *testing.T) {
	authority, _ := newAuthority(t)
	c := newCluster(t, "uid-1")
	good := func(r *agentv1.RegisterRequest) *agentv1.RegisterResponse {
		certificate, err := authority.SignAgent(r.GetCertificateRequest(), "shop")
		assert.NoError(t, err)
		return &agentv1.RegisterResponse{Cluster: "shop", Certificate: certificate.Raw, CertificateAuthorities: authority.Trusted()}
	}
	var change func(*agentv1.RegisterResponse)
	a := (&script{register: func(r *agentv1.RegisterRequest) (*agentv1.RegisterResponse, error) {
		out := good(r)
		change(out)
		return out, nil
	}}).agent(t, authority, c)
	c.putToken(agentlink.TokenPrefix + "abcdefghijkl_secret")
	a.options.TokenFile, a.options.Pin, a.options.OOMPatching = c.token, authority.Pin(), true
	require.NoError(t, a.loadIdentity(t.Context()))
	before := a.identity.certificate
	for want, fn := range map[string]func(*agentv1.RegisterResponse){
		"the certificate that the server sent can't be used":             func(r *agentv1.RegisterResponse) { r.Certificate = []byte("x") },
		"the certificate authorities that the server sent can't be used": func(r *agentv1.RegisterResponse) { r.CertificateAuthorities = nil },
		"the certificate that the server sent is for another key":        func(r *agentv1.RegisterResponse) { r.Certificate = authority.Trusted()[0] },
	} {
		change = fn
		require.ErrorContains(t, a.register(t.Context()), want)
		assert.Equal(t, before, a.identity.certificate)
	}
	change = func(*agentv1.RegisterResponse) {}
	require.NoError(t, a.register(t.Context()))
	assert.NotEqual(t, before, a.identity.certificate)
}

func TestTailorings_Connected(t *testing.T) {
	c := newCluster(t, "uid-1")
	for _, name := range []string{"a", "b"} {
		o := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}}
		require.NoError(t, c.client.Create(t.Context(), o))
		o.Status.Summary = &autoscalingv1alpha1.ResultSummary{}
		require.NoError(t, c.client.Status().Update(t.Context(), o))
	}
	var err error
	patches := 0
	w, ok := c.client.(client.WithWatch)
	require.True(t, ok)
	broken := Tailorings{interceptor.NewClient(w, interceptor.Funcs{
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			patches++
			return err
		},
	})}
	err = errors.New("broken")
	require.ErrorIs(t, broken.Connected(t.Context(), true, ""), err)
	assert.Equal(t, 2, patches, "it goes on with the others")
	err = apierrors.NewForbidden(schema.GroupResource{Resource: "tailorings"}, "", nil)
	require.ErrorIs(t, broken.Connected(t.Context(), true, ""), err)
	assert.Equal(t, 3, patches, "the others are forbidden too")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	away := Tailorings{interceptor.NewClient(w, interceptor.Funcs{
		List: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return ctx.Err()
		},
	})}
	require.ErrorIs(t, away.Connected(ctx, true, ""), context.Canceled)
}

func TestSession_Forecasts(t *testing.T) {
	authority, _ := newAuthority(t)
	c := newCluster(t, "uid-1")
	now := time.Now()
	results := make(chan *agentv1.CommandResult, 2)
	a := scripted(t, authority, c, func(s serverStream) error {
		wrong := &agentv1.Forecast{Namespace: "shop", ScaledObject: "wrong"}
		right := &agentv1.Forecast{
			Namespace: "shop", ScaledObject: "api", Start: timestamppb.New(now), Step: durationpb.New(5 * time.Minute),
			Runs: []*agentv1.PodRun{{Steps: 12, Pods: 7}}, ValidUntil: timestamppb.New(now.Add(time.Hour)),
		}
		for _, m := range []*agentv1.ConnectResponse{
			welcome(nil, time.Hour),
			{Message: &agentv1.ConnectResponse_HeartbeatReply{HeartbeatReply: &agentv1.HeartbeatReply{Time: timestamppb.New(now.Add(time.Hour))}}},
			{Message: &agentv1.ConnectResponse_HeartbeatReply{HeartbeatReply: &agentv1.HeartbeatReply{}}}, // An older server.
			{Message: &agentv1.ConnectResponse_Forecasts{Forecasts: &agentv1.Forecasts{Id: 5, Forecasts: []*agentv1.Forecast{wrong, right}, Complete: true}}},
			{Message: &agentv1.ConnectResponse_Forecasts{Forecasts: &agentv1.Forecasts{Id: 6, Forecasts: []*agentv1.Forecast{right}}}},
		} {
			if err := s.Send(m); err != nil {
				return err
			}
		}
		for {
			m, err := s.Recv()
			if err != nil {
				return err
			}
			if r := m.GetCommandResult(); r != nil {
				if results <- r; r.GetId() == 6 {
					return nil
				}
			}
		}
	})
	elected := make(chan struct{})
	close(elected)
	store := forecast.New(forecast.Options{Client: c.client, Namespace: "sartor", Elected: elected, Log: logr.Discard(), Now: func() time.Time { return now }})
	go func() { _ = store.Start(t.Context()) }()
	a.options.Forecasts, a.options.ForecastAddress = store, "http://forecast:8082"
	d := a.describe(t.Context())
	assert.Contains(t, d.GetCapabilities(), agentlink.CapabilityForecast)
	assert.Equal(t, "http://forecast:8082", d.GetForecastAddress())
	require.ErrorContains(t, a.attempt(t.Context()), "closed the connection")
	assert.Contains(t, (<-results).GetError(), "shop/wrong")
	assert.Empty(t, (<-results).GetError())
	api := types.NamespacedName{Namespace: "shop", Name: "api"}
	assert.EqualValues(t, "ClockWrong", store.Answer(api).Reason)
	store.SetServerTime(now)
	assert.EqualValues(t, 7, store.Answer(api).Pods)
}
