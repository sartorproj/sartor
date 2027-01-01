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
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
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
	"google.golang.org/protobuf/types/known/timestamppb"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agent/podlogs"
	"github.com/sartorproj/sartor/internal/agent/query"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
	"github.com/sartorproj/sartor/internal/pki"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/tunnel"
)

var testTiming = timing{
	dial: 2 * time.Second, start: 2 * time.Second, retry: 20 * time.Millisecond, retryMax: 100 * time.Millisecond,
	files: 50 * time.Millisecond, refused: 50 * time.Millisecond, superseded: time.Hour, tooOld: time.Hour, sync: 20 * time.Millisecond, volatile: time.Hour,
	renew: time.Hour, renewAgain: 0, away: time.Hour, controller: 20 * time.Millisecond, discover: time.Second,
}

var by = actor.Actor{Kind: actor.System, Name: "test"}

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

func eventually(t *testing.T, check func() bool, message string) {
	t.Helper()
	require.Eventually(t, check, 20*time.Second, 10*time.Millisecond, message)
}

// server is what the agents connect to.
type server struct {
	t     *testing.T
	db    *database.DB
	store *clusters.Store
	logs  *logBuffer
}

func newServer(t *testing.T) *server {
	t.Helper()
	db := databasetest.New(t)
	return &server{t: t, db: db, store: clusters.NewStore(db), logs: &logBuffer{}}
}

func newAuthority(t *testing.T) (*pki.Authority, string) {
	t.Helper()
	dir := t.TempDir()
	a, err := pki.CreateAuthority(dir)
	require.NoError(t, err)
	return a, dir
}

// replica is one process of the server.
type replica struct {
	hub  *agents.Hub
	pin  string
	grpc *url.URL
	// wss is the address of a proxy that ends TLS.
	wss  *url.URL
	http *httptest.Server
	stop func()
}

func (s *server) start(authority *pki.Authority, version, address string) *replica {
	s.t.Helper()
	r := &replica{pin: authority.Pin()}
	r.hub = agents.NewHub(agents.Options{Store: s.store, Authority: authority, Name: "test", Version: version, Log: s.logs.logger()})
	l, err := net.Listen("tcp", address)
	require.NoError(s.t, err)
	ws := tunnel.NewListener()
	r.http = httptest.NewTLSServer(ws)
	r.grpc = &url.URL{Scheme: "grpcs", Host: l.Addr().String()}
	r.wss = &url.URL{Scheme: "wss", Host: r.http.Listener.Addr().String(), Path: tunnel.Path}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { assert.NoError(s.t, r.hub.Serve(l)) })
	wg.Go(func() { assert.NoError(s.t, r.hub.Serve(ws)) })
	wg.Go(func() { r.hub.Run(ctx) })
	r.stop = sync.OnceFunc(func() {
		stopping, stopped := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopped()
		r.hub.Stop(stopping)
		cancel()
		wg.Wait()
		_ = ws.Close()
		r.http.CloseClientConnections()
		r.http.Close()
	})
	s.t.Cleanup(r.stop)
	return r
}

func (s *server) token(name string, replaces bool) string {
	s.t.Helper()
	if err := s.store.Create(s.t.Context(), name, by); err != nil {
		require.ErrorIs(s.t, err, clusters.ErrExists)
	}
	secret, _, err := s.store.CreateToken(s.t.Context(), name, by, replaces, time.Hour)
	require.NoError(s.t, err)
	return secret
}

func (s *server) cluster(name string) clusters.Cluster {
	s.t.Helper()
	list, err := s.store.List(s.t.Context(), access.Everything())
	require.NoError(s.t, err)
	for _, c := range list {
		if c.Name == name {
			return c
		}
	}
	require.Fail(s.t, "no cluster", name)
	return clusters.Cluster{}
}

func (s *server) connected(name string) bool {
	return s.cluster(name).State(time.Now()) == clusters.StateConnected
}

// reconnected returns a function that is true once a later connection than the one
// from now is there.
func (s *server) reconnected(name string) func() bool {
	s.t.Helper()
	before := s.cluster(name).ConnectedAt
	return func() bool { return s.connected(name) && !s.cluster(name).ConnectedAt.Equal(*before) }
}

func (s *server) objects(name string) (out []string) {
	s.t.Helper()
	require.NoError(s.t, s.db.Query(s.t.Context(), func(rows pgx.Rows) error {
		var name string
		err := rows.Scan(&name)
		out = append(out, name)
		return err
	}, `SELECT o.name || '=' || (content->'spec'->>'replicas') FROM cluster_objects o JOIN clusters c ON c.id = cluster_id
		WHERE c.name = $1 ORDER BY 1`, name))
	return out
}

func (s *server) waitFor(objects ...string) {
	s.t.Helper()
	eventually(s.t, func() bool { return assert.ObjectsAreEqual(objects, s.objects("shop")) }, fmt.Sprint(objects))
}

var deployments = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

func deployment(name string, replicas int64) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": name, "namespace": "shop", "uid": name},
		"spec": map[string]any{"replicas": replicas, "template": map[string]any{"spec": map[string]any{"containers": []any{
			map[string]any{"name": "app", "args": []any{"--password=hidden", "-Xmx512m"}},
		}}}},
	}}
}

// cluster is a Kubernetes cluster with agents.
type cluster struct {
	t       *testing.T
	uid     string
	client  client.Client
	dynamic *dynamicfake.FakeDynamicClient
	token   string // the file
	logs    *logBuffer
}

func newCluster(t *testing.T, uid string, objects ...*unstructured.Unstructured) *cluster {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))
	c := &cluster{
		t: t, uid: uid, token: filepath.Join(t.TempDir(), "token"), logs: &logBuffer{},
		client: fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&autoscalingv1alpha1.Tailoring{}).
			WithIndex(&coordinationv1.Lease{}, "metadata.name", func(o client.Object) []string { return []string{o.GetName()} }).Build(),
		dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			deployments: "DeploymentList",
			{Group: "apps", Version: "v1", Resource: "replicasets"}:         "ReplicaSetList",
			{Group: "apps", Version: "v1", Resource: "controllerrevisions"}: "ControllerRevisionList",
		}),
	}
	for _, o := range objects {
		c.create(o)
	}
	return c
}

func (c *cluster) create(o *unstructured.Unstructured) {
	c.t.Helper()
	_, err := c.dynamic.Resource(deployments).Namespace(o.GetNamespace()).Create(c.t.Context(), o, metav1.CreateOptions{})
	require.NoError(c.t, err)
}

func (c *cluster) putToken(token string) {
	c.t.Helper()
	require.NoError(c.t, os.WriteFile(c.token, []byte(token+"\n"), 0o600))
}

func (c *cluster) options(r *replica, servers ...*url.URL) Options {
	c.t.Helper()
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(c.t, err)
	o := Options{
		Servers: servers, Pin: r.pin, TokenFile: c.token, ClusterUID: c.uid, Instance: "one", Version: "1.4.0",
		KubernetesVersion: "v1.37.4", Status: Tailorings{c.client}, Leases: c.client, Log: c.logs.logger(), OuterCAs: x509.NewCertPool(),
		Identity: SecretStore{Client: c.client, Name: types.NamespacedName{Namespace: "sartor", Name: "identity"}},
	}
	o.OuterCAs.AddCert(r.http.Certificate())
	for _, k := range collect.All(kinds) {
		if k.Kind == "Deployment" {
			o.Collectors = append(o.Collectors, k)
		}
	}
	return o
}

// process is a running agent.
type process struct {
	agent *Agent
	stop  func()
}

func (c *cluster) run(o Options, t timing) *process {
	c.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	p := &process{agent: newAgent(o, t)}
	var wg sync.WaitGroup
	disco := &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{Resources: []*metav1.APIResourceList{{
		GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Kind: "Deployment", Namespaced: true}},
	}}}}
	runner := collect.NewRunner(c.dynamic, disco, logr.Discard())
	runner.Retry = 10 * time.Millisecond
	collectors := o.Collectors
	if o.Recorder != nil {
		collectors = slices.Concat(collectors, o.Recorder.Collectors())
		wg.Go(func() { o.Recorder.Run(ctx) })
	}
	wg.Go(func() { runner.Run(ctx, collectors) })
	wg.Go(func() { assert.NoError(c.t, p.agent.Start(ctx)) })
	p.stop = sync.OnceFunc(func() {
		cancel()
		wg.Wait()
	})
	c.t.Cleanup(p.stop)
	return p
}

func (c *cluster) secret() *corev1.Secret {
	c.t.Helper()
	var s corev1.Secret
	require.NoError(c.t, c.client.Get(c.t.Context(), types.NamespacedName{Namespace: "sartor", Name: "identity"}, &s))
	return &s
}

func TestAgent(t *testing.T) {
	ca, _ := newAuthority(t)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = silent.Close() }()

	for name, blocked := range map[string]*url.URL{
		"direct": nil, "refused": {Scheme: "grpcs", Host: closed.Addr().String()}, "dropped": {Scheme: "grpcs", Host: silent.Addr().String()},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t)
			r := s.start(ca, "1.4.0", "127.0.0.1:0")
			c := newCluster(t, "uid-1", deployment("web", 1), deployment("api", 2))
			token := s.token("shop", false)
			c.putToken(token)
			servers, transport := []*url.URL{r.grpc, r.wss}, "grpc"
			if blocked != nil {
				servers, transport = []*url.URL{blocked, r.wss}, "websocket"
			}
			quick := testTiming
			quick.dial = 200 * time.Millisecond
			p := c.run(c.options(r, servers...), quick)
			s.waitFor("api=2", "web=1")
			eventually(t, func() bool { return s.cluster("shop").SnapshotAt != nil }, "a complete snapshot")
			got := s.cluster("shop")
			assert.Equal(t, transport, got.Transport)
			assert.Equal(t, "uid-1", got.UID)
			assert.Equal(t, "v1.37.4", got.KubernetesVersion)
			assert.Contains(t, got.Capabilities, agentlink.CapabilitySnapshot)
			assert.NotContains(t, got.Capabilities, agentlink.CapabilityPromQL, "there is no address for metrics")
			assert.Equal(t, clusters.CollectorActive, got.Collectors[0].State)

			// Changes arrive without another snapshot.
			c.create(deployment("new", 3))
			require.NoError(t, c.dynamic.Resource(deployments).Namespace("shop").Delete(t.Context(), "api", metav1.DeleteOptions{}))
			_, err := c.dynamic.Resource(deployments).Namespace("shop").Update(t.Context(), deployment("web", 9), metav1.UpdateOptions{})
			require.NoError(t, err)
			s.waitFor("new=3", "web=9")
			assert.Equal(t, got.SnapshotAt, s.cluster("shop").SnapshotAt)

			// The next process goes on with the certificate, also without a token.
			p.stop()
			eventually(t, func() bool { return s.cluster("shop").ClosedAt != nil }, "the end of the connection")
			require.NoError(t, os.Remove(c.token))
			c.create(deployment("later", 1))
			c.run(c.options(r, servers...), quick)
			s.waitFor("later=1", "new=3", "web=9")

			secret := c.secret()
			key := string(secret.Data["tls.key"])
			assert.Contains(t, key, "PRIVATE KEY")
			assert.NotContains(t, secret.Data, "next.key")
			for _, logs := range []string{c.logs.String(), s.logs.String()} {
				assert.NotContains(t, logs, token)
				assert.NotContains(t, logs, token[len(token)-52:])
				assert.NotContains(t, logs, strings.Split(key, "\n")[1])
				assert.NotContains(t, logs, "hidden")
			}
			assert.Contains(t, c.logs.String(), "Registered the cluster")
		})
	}
}

func TestAgent_Tokens(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	c.run(c.options(r, r.grpc), testTiming)
	says := func(text string) {
		t.Helper()
		eventually(t, func() bool { return strings.Contains(c.logs.String(), text) }, text)
	}
	says("there is no new bootstrap token")
	c.putToken("something")
	says("not valid")

	expired := s.token("shop", false)
	_, err := s.db.Exec(t.Context(), "UPDATE agent_tokens SET expires_at = now() - interval '1 second'")
	require.NoError(t, err)
	c.putToken(expired)
	says("expired")

	// Another cluster was faster with the token.
	used := s.token("shop", false)
	other := newCluster(t, "uid-2")
	other.putToken(used)
	thief := other.run(other.options(r, r.wss), testTiming)
	eventually(t, func() bool { return s.connected("shop") }, "the other cluster")
	c.putToken(used)
	says("already used")
	eventually(t, func() bool { return len(s.cluster("shop").Problems) > 0 }, "a problem")
	assert.Equal(t, clusters.ProblemTokenReused, s.cluster("shop").Problems[0].Code)

	c.putToken(s.token("shop", false))
	says("create a token with --replace")
	c.putToken(s.token("shop", true))
	s.waitFor("web=1")
	assert.Equal(t, "uid-1", s.cluster("shop").UID)
	thief.stop()
}

func TestAgent_WrongPin(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1")
	c.putToken(s.token("shop", false))
	o := c.options(r, r.grpc)
	o.Pin = "sha256:" + strings.Repeat("0", 64)
	p := c.run(o, testTiming)
	eventually(t, func() bool { return strings.Contains(c.logs.String(), "expected hash") }, "it doesn't trust the server")
	p.stop()
	o.Pin, o.PinFile = "", filepath.Join(t.TempDir(), "ca-hash")
	c.run(o, testTiming)
	says := func(text string) {
		t.Helper()
		eventually(t, func() bool { return strings.Contains(c.logs.String(), text) }, text)
	}
	says("server-ca-hash-file")
	require.NoError(t, os.WriteFile(o.PinFile, []byte("sha256:1"), 0o600))
	says("64 hexadecimal digits")
	assert.Nil(t, s.cluster("shop").RegisteredAt)
	require.NoError(t, os.WriteFile(o.PinFile, []byte(r.pin+"\n"), 0o600))
	eventually(t, func() bool { return s.connected("shop") }, "the file is read again")
}

func TestAgent_Revoked(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	c.putToken(s.token("shop", false))
	p := c.run(c.options(r, r.grpc), testTiming)
	s.waitFor("web=1")
	eventually(t, func() bool { return s.connected("shop") }, "a connection")
	require.NoError(t, s.store.Revoke(t.Context(), "shop", actor.Actor{Kind: actor.System}))
	eventually(t, func() bool { return strings.Contains(c.logs.String(), "revoked") }, "it was told why")
	eventually(t, func() bool { return strings.Contains(c.logs.String(), "there is no new bootstrap token") }, "it needs a token")
	assert.False(t, s.connected("shop"))

	// A new process learns it again.
	p.stop()
	c.run(c.options(r, r.grpc), testTiming)
	c.putToken(s.token("shop", false))
	eventually(t, func() bool { return s.connected("shop") }, "a new certificate")
}

// A certificate that the agent has doesn't make it use a new token.
func TestAgent_ExpiredCertificate(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	c.putToken(s.token("shop", false))
	p := c.run(c.options(r, r.grpc), testTiming)
	s.waitFor("web=1")
	p.stop()
	c.putToken(s.token("shop", false))
	before, again := c.secret().Data["tls.crt"], s.reconnected("shop")
	p = c.run(c.options(r, r.grpc), testTiming)
	eventually(t, again, "a connection")
	p.stop()
	assert.Equal(t, before, c.secret().Data["tls.crt"])

	i := &identity{certificate: p.agent.identity.certificate}
	assert.True(t, i.valid(time.Now()))
	assert.False(t, i.valid(i.certificate.NotAfter.Add(time.Second)))
	expired := *i.certificate
	expired.NotAfter = time.Now().Add(-time.Hour)
	p.agent.identity.certificate = &expired
	require.NoError(t, p.agent.register(t.Context()))
	assert.NotEqual(t, before, c.secret().Data["tls.crt"])
	assert.True(t, p.agent.identity.valid(time.Now()))
}

func TestAgent_CopiedCluster(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	c.putToken(s.token("shop", false))
	c.run(c.options(r, r.grpc), testTiming)
	s.waitFor("web=1")

	secret := c.secret()
	secret.ResourceVersion = ""
	copied := newCluster(t, "uid-2")
	require.NoError(t, copied.client.Create(t.Context(), secret))
	copied.run(copied.options(r, r.grpc), testTiming)
	eventually(t, func() bool { return strings.Contains(copied.logs.String(), "from another cluster") }, "it isn't used")
	copied.putToken(s.token("copy", false))
	eventually(t, func() bool { return s.connected("copy") }, "its own name")
	assert.Equal(t, "uid-1", s.cluster("shop").UID)

	// If somebody makes it lie about that, the server notices.
	secret.Data["cluster-uid"] = []byte("uid-3")
	secret.ResourceVersion = ""
	lying := newCluster(t, "uid-3")
	require.NoError(t, lying.client.Create(t.Context(), secret))
	lying.run(lying.options(r, r.grpc), testTiming)
	eventually(t, func() bool {
		p := s.cluster("shop").Problems
		return len(p) > 0 && p[0].Code == clusters.ProblemOtherCluster
	}, "the problem is recorded")
	assert.True(t, s.connected("shop"))
}

// The authority is replaced while the agent is connected and while it is away.
func TestAgent_NewAuthority(t *testing.T) {
	s := newServer(t)
	_, oldDir := newAuthority(t)
	next, nextDir := newAuthority(t)
	trust := func(dir string, other string) *pki.Authority {
		pem, err := os.ReadFile(filepath.Join(other, pki.CertificateFile))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, pki.TrustedFile), pem, 0o600))
		a, err := pki.LoadAuthority(dir)
		require.NoError(t, err)
		return a
	}
	old, err := pki.LoadAuthority(oldDir)
	require.NoError(t, err)
	r := s.start(old, "1.4.0", "127.0.0.1:0")
	address := r.grpc.Host
	c := newCluster(t, "uid-1", deployment("web", 1))
	token := s.token("shop", false)
	c.putToken(token)
	p := c.run(c.options(r, r.grpc), testTiming)
	s.waitFor("web=1")
	stored := func() []*x509.Certificate {
		list, err := pki.DecodeCertificates(c.secret().Data["ca.crt"])
		require.NoError(t, err)
		return list
	}
	require.Len(t, stored(), 1)
	issuer := func() string {
		list, err := pki.DecodeCertificates(c.secret().Data["tls.crt"])
		require.NoError(t, err)
		for _, ca := range stored() {
			if list[0].CheckSignatureFrom(ca) == nil {
				return pki.PinOf(ca)
			}
		}
		return ""
	}

	r.stop()
	r = s.start(trust(oldDir, nextDir), "1.4.0", address)
	eventually(t, func() bool { return len(stored()) == 2 }, "it trusts both")
	assert.Equal(t, old.Pin(), issuer())
	r.stop()
	r = s.start(trust(nextDir, oldDir), "1.4.0", address)
	eventually(t, func() bool { return issuer() == next.Pin() }, "a certificate of the new one")
	eventually(t, func() bool { return s.connected("shop") }, "connected again")
	r.stop()
	require.NoError(t, os.Remove(filepath.Join(nextDir, pki.TrustedFile)))
	alone, err := pki.LoadAuthority(nextDir)
	require.NoError(t, err)
	r = s.start(alone, "1.4.0", address)
	eventually(t, func() bool { return len(stored()) == 1 && s.connected("shop") }, "without the old one")

	// Nobody prepared this one, so it takes a new token.
	r.stop()
	lost, _ := newAuthority(t)
	r = s.start(lost, "1.4.0", address)
	eventually(t, func() bool { return strings.Contains(c.logs.String(), "failed to verify certificate") }, "it doesn't trust the server")
	assert.NotEqual(t, lost.Pin(), issuer())
	p.stop()
	c.putToken(s.token("shop", false))
	c.run(c.options(r, r.grpc), testTiming)
	eventually(t, func() bool { return issuer() == lost.Pin() && s.connected("shop") }, "registered again")
}

// A process that was frozen goes on after another one has taken over.
func TestAgent_IdentityOfAnotherProcess(t *testing.T) {
	s := newServer(t)
	authority, _ := newAuthority(t)
	r := s.start(authority, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	o := c.options(r, r.grpc)
	frozen := newAgent(o, testTiming)
	require.ErrorIs(t, frozen.attempt(t.Context()), errNoToken)

	c.putToken(s.token("shop", false))
	p := c.run(o, testTiming)
	s.waitFor("web=1")
	p.stop()
	now := c.secret().Data

	require.ErrorIs(t, frozen.attempt(t.Context()), errIdentityChanged)
	assert.Equal(t, now, c.secret().Data)
	require.NoError(t, frozen.loadIdentity(t.Context()))
	assert.True(t, frozen.identity.valid(time.Now()), "it continues with the one of the other")

	// The same while it is connected and asks for a new certificate.
	late := *frozen.identity
	other := *frozen.identity
	key, err := pki.NewKey()
	require.NoError(t, err)
	other.nextKey = key
	require.NoError(t, o.Identity.save(t.Context(), &other))
	now = c.secret().Data
	session := &session{Agent: &Agent{options: o, identity: &late}, ctx: t.Context()}
	require.ErrorIs(t, session.askForCertificate(), errIdentityChanged)
	assert.Equal(t, now, c.secret().Data)
	require.NoError(t, o.Identity.save(t.Context(), &other), "the other isn't disturbed")
}

func TestAgent_ServerRestart(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	c.putToken(s.token("shop", false))
	c.run(c.options(r, r.grpc), testTiming)
	s.waitFor("web=1")
	eventually(t, func() bool { return s.cluster("shop").SnapshotAt != nil }, "a snapshot")
	// The agent sends everything again if it doesn't know that the server has it. The
	// confirmation of the snapshot was queued before the next change is stored, and
	// arrives before a command that is sent after that.
	c.create(deployment("next", 1))
	s.waitFor("next=1", "web=1")
	require.ErrorContains(t, r.hub.SendStatus(t.Context(), "shop", &agentv1.TailoringStatus{Namespace: "shop", Name: "missing"}), "not found")
	first := s.cluster("shop")
	disconnects := func() int { return strings.Count(c.logs.String(), "Not connected to the server") }
	before := disconnects()
	r.stop()
	eventually(t, func() bool { return disconnects() > before }, "the agent knows that the server is gone")
	c.create(deployment("api", 2)) // while there is no server
	s.start(ca, "1.5.0", r.grpc.Host)
	s.waitFor("api=2", "next=1", "web=1")
	again := s.cluster("shop")
	assert.NotEqual(t, first.ConnectedAt, again.ConnectedAt)
	assert.Equal(t, first.SnapshotAt, again.SnapshotAt, "it only sent what changed")

	// The server lost everything it knew about the cluster.
	_, err := s.db.Exec(t.Context(), "DELETE FROM cluster_objects")
	require.NoError(t, err)
	c.run(c.options(r, r.grpc), testTiming)
	s.waitFor("api=2", "next=1", "web=1")
}

func TestAgent_Duplicates(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	c.putToken(s.token("shop", false))
	often := testTiming
	often.superseded = 300 * time.Millisecond
	c.run(c.options(r, r.grpc), often)
	s.waitFor("web=1")
	two := c.options(r, r.grpc)
	two.Instance = "two"
	c.run(two, often)
	eventually(t, func() bool { return strings.Contains(c.logs.String(), "Not connected to the server") }, "the first one waits")
	eventually(t, func() bool { return s.connected("shop") }, "the second one is connected")
	eventually(t, func() bool {
		p := s.cluster("shop").Problems
		return len(p) > 0 && p[0].Code == clusters.ProblemDuplicateAgents
	}, "the problem is recorded")
}

func TestAgent_Versions(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	c.putToken(s.token("shop", false))
	for _, version := range []string{"1.2.0", "1.3.7", "1.5.0", "dev"} {
		o := c.options(r, r.grpc)
		o.Version = version
		p := c.run(o, testTiming)
		eventually(t, func() bool { return s.connected("shop") && s.cluster("shop").Version == version }, version)
		p.stop()
		eventually(t, func() bool { return !s.connected("shop") }, "gone")
	}
	o := c.options(r, r.grpc)
	o.Version = "1.1.9"
	c.run(o, testTiming)
	eventually(t, func() bool { return strings.Contains(c.logs.String(), "the oldest version it accepts is 1.2") }, "it says what to do")
	eventually(t, func() bool { return s.cluster("shop").State(time.Now()) == clusters.StateTooOld }, "also on the server")
}

func TestAgent_LargeSnapshot(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1")
	const count = 3000
	for i := range count {
		d := deployment(fmt.Sprintf("web-%04d", i), 1)
		d.SetLabels(map[string]string{"app": strings.Repeat(string(rune('a'+i%26)), 4<<10)})
		c.create(d)
	}
	huge := deployment("huge", 1)
	huge.SetLabels(map[string]string{"app": strings.Repeat("x", agentlink.MaxMessage)})
	c.create(huge)
	c.putToken(s.token("shop", false))
	c.run(c.options(r, r.wss), testTiming)
	eventually(t, func() bool { return s.cluster("shop").SnapshotAt != nil }, "a snapshot")
	got := s.cluster("shop")
	assert.Equal(t, count, got.Objects)
	assert.Equal(t, int64(1), got.Collectors[0].Omitted, "one is too large for a message")
}

func TestAgent_Queries(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1")
	prometheus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := r.BasicAuth(); user != "me" || password != "swordfish" {
			http.Error(w, "who?", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, r.FormValue("query")+strings.Repeat(".", 600<<10))
	}))
	defer prometheus.Close()
	credentials := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(credentials, "username"), []byte("me"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(credentials, "password"), []byte("swordfish\n"), 0o600))
	c.putToken(s.token("shop", false))
	o := c.options(r, r.grpc)
	var err error
	o.Queries, err = query.New(prometheus.URL, credentials, false, o.Log)
	require.NoError(t, err)
	c.run(o, testTiming)
	eventually(t, func() bool { return s.connected("shop") }, "a connection")
	assert.Contains(t, s.cluster("shop").Capabilities, agentlink.CapabilityPromQL)

	ask := &http.Client{Transport: r.hub.Transport("shop", false)}
	// The database has the connection slightly before the hub can use it.
	eventually(t, func() bool {
		resp, err := ask.PostForm(agents.MetricsURL+"/api/v1/query", url.Values{"query": {"up"}})
		if err == nil {
			_ = resp.Body.Close()
		}
		return !errors.Is(err, agents.ErrNotConnected)
	}, "ready for queries")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			resp, err := ask.PostForm(agents.MetricsURL+"/api/v1/query", url.Values{"query": {fmt.Sprint("up", i)}})
			if assert.NoError(t, err) {
				body, err := io.ReadAll(resp.Body)
				assert.NoError(t, err)
				assert.True(t, strings.HasPrefix(string(body), fmt.Sprint("up", i, ".")))
				assert.Len(t, body, 600<<10+len(fmt.Sprint("up", i)))
				assert.NoError(t, resp.Body.Close())
			}
		})
	}
	wg.Wait()
	assert.NotContains(t, c.logs.String()+s.logs.String(), "swordfish")
}

// TestAgent_Logs asks for a log through the connection.
func TestAgent_Logs(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1")
	hangs := make(chan struct{}, 1)
	kubernetes := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/slow/") {
			hangs <- struct{}{}
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, time.Now().UTC().Format(time.RFC3339Nano)+" password=swordfish\n")
	}))
	defer kubernetes.Close()
	c.putToken(s.token("shop", false))
	question := func(pod string) *agentv1.PodLogsQuery {
		return &agentv1.PodLogsQuery{Namespace: "shop", Pod: pod, Container: "app", Since: timestamppb.New(time.Now().Add(-time.Minute)), MaxLines: 10, MaxBytes: 1000}
	}
	ask := func(pod string) (logs *agentv1.PodLogs, err error) {
		// The database has the connection slightly before the hub can use it.
		eventually(t, func() bool {
			logs, err = r.hub.PodLogs(t.Context(), "shop", true, question(pod))
			return !errors.Is(err, agents.ErrNotConnected)
		}, "ready for queries")
		return logs, err
	}

	o := c.options(r, r.grpc)
	p := c.run(o, testTiming)
	eventually(t, func() bool { return s.connected("shop") }, "a connection")
	assert.Contains(t, s.cluster("shop").Capabilities, agentlink.CapabilityPodLogs, "also when it is turned off")
	_, err := ask("web")
	var refused *agents.QueryError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_DISABLED, refused.Reason)
	p.stop()

	o = c.options(r, r.grpc)
	o.Logs, err = podlogs.New(&rest.Config{Host: kubernetes.URL}, nil, o.Log)
	require.NoError(t, err)
	p = c.run(o, testTiming)
	var logs *agentv1.PodLogs
	eventually(t, func() bool {
		logs, err = ask("web")
		return err == nil
	}, "the new agent answers")
	require.Len(t, logs.GetLines(), 1)
	assert.Equal(t, "password=REDACTED", logs.GetLines()[0].GetText())

	// The agent goes away while it reads.
	failed := make(chan error, 1)
	go func() {
		_, err := r.hub.PodLogs(t.Context(), "shop", true, question("slow"))
		failed <- err
	}()
	<-hangs
	p.stop()
	require.ErrorIs(t, <-failed, agents.ErrNotConnected)
	assert.NotContains(t, c.logs.String()+s.logs.String(), "swordfish")
}

// TestAgent_ClickHouse reads the metrics like the server, and the other side has no
// ClickHouse but what it is asked.
func TestAgent_ClickHouse(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := r.BasicAuth(); user != "me" || password != "swordfish" {
			http.Error(w, "who?", http.StatusUnauthorized)
			return
		}
		if r.FormValue("param_cluster") == "shop-production" && r.FormValue("param_workload") == "web" {
			_, _ = io.WriteString(w, `{"container":"app","cpu_p95":0.25,"cpu_p99":0.5,"mem_p95":1,"mem_p99":2,"oldest_sample":3}`)
		}
	}))
	defer backend.Close()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"username": "me", "password": "swordfish\n",
		"config.yaml": "url: " + backend.URL + "\nclusterAttribute: k8s.cluster.name\ncluster: shop-production\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	c.putToken(s.token("shop", false))
	o := c.options(r, r.grpc)
	var err error
	o.Queries, err = query.NewClickHouse(filepath.Join(dir, "config.yaml"), dir, o.Log)
	require.NoError(t, err)
	c.run(o, testTiming)
	eventually(t, func() bool { return s.connected("shop") }, "a connection")
	assert.Contains(t, s.cluster("shop").Capabilities, agentlink.CapabilityClickHouse)
	assert.NotContains(t, s.cluster("shop").Capabilities, agentlink.CapabilityPromQL)

	source := clickhouse.NewRemoteClient(r.hub.ClickHouse("shop", false))
	eventually(t, func() bool { return !errors.Is(source.CheckConnection(t.Context()), agents.ErrNotConnected) }, "ready for queries")
	require.NoError(t, source.CheckConnection(t.Context()))
	usage, err := source.GetContainerMetrics(t.Context(), "shop", metrics.Workload{Kind: "Deployment", Name: "web"}, time.Hour)
	require.NoError(t, err)
	require.Len(t, usage, 1)
	assert.Equal(t, "250m", usage[0].P95CPU.String())

	require.NoError(t, os.WriteFile(filepath.Join(dir, "password"), []byte("salmon"), 0o600))
	require.ErrorContains(t, source.CheckConnection(t.Context()), "HTTP 401: who?")
	assert.NotContains(t, c.logs.String()+s.logs.String(), "swordfish")
	assert.NotContains(t, c.logs.String()+s.logs.String(), "salmon")
}

func TestAgent_Status(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1")
	for _, name := range []string{"web", "other"} {
		require.NoError(t, c.client.Create(t.Context(), &autoscalingv1alpha1.Tailoring{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, UID: types.UID("uid-" + name)},
		}))
	}
	c.putToken(s.token("shop", false))
	quick := testTiming
	quick.away = 50 * time.Millisecond
	c.run(c.options(r, r.grpc), quick)
	eventually(t, func() bool { return s.connected("shop") }, "a connection")
	result := &agentv1.TailoringStatus{
		Namespace: "shop", Name: "web", Uid: "uid-web", ObservedGeneration: 4, Confidence: 80,
		Containers: []*agentv1.ContainerSummary{{Name: "app", CpuRequest: "250m", MemoryRequest: "1Gi", MemoryLimit: "1Gi"}},
	}
	var err error
	eventually(t, func() bool {
		err = r.hub.SendStatus(t.Context(), "shop", result)
		return !errors.Is(err, agents.ErrNotConnected)
	}, "sent")
	require.NoError(t, err)
	tailoring := func(name string) *autoscalingv1alpha1.Tailoring {
		var out autoscalingv1alpha1.Tailoring
		require.NoError(t, c.client.Get(t.Context(), types.NamespacedName{Namespace: "shop", Name: name}, &out))
		return &out
	}
	got := tailoring("web").Status
	assert.Equal(t, int32(80), got.Summary.Confidence)
	assert.Equal(t, "250m", got.Summary.Containers[0].Requests.Cpu().String())
	assert.Equal(t, "1Gi", got.Summary.Containers[0].Limits.Memory().String())
	assert.NotContains(t, got.Summary.Containers[0].Limits, corev1.ResourceCPU)
	eventually(t, func() bool { return tailoring("web").Status.Conditions[0].Status == metav1.ConditionTrue }, "connected")

	for want, change := range map[string]func(*agentv1.TailoringStatus){
		"replaced":       func(r *agentv1.TailoringStatus) { r.Uid = "old" },
		"not found":      func(r *agentv1.TailoringStatus) { r.Name = "missing" },
		"not a quantity": func(r *agentv1.TailoringStatus) { r.Containers[0].CpuLimit = "lots" },
	} {
		bad := &agentv1.TailoringStatus{Namespace: "shop", Name: "web", Uid: "uid-web", Containers: []*agentv1.ContainerSummary{{Name: "app"}}}
		change(bad)
		require.ErrorContains(t, r.hub.SendStatus(t.Context(), "shop", bad), want)
	}

	// Only those with a result say that the server is away.
	r.stop()
	eventually(t, func() bool { return tailoring("web").Status.Conditions[0].Status == metav1.ConditionFalse }, "disconnected")
	assert.Contains(t, tailoring("web").Status.Conditions[0].Message, "not been connected")
	assert.NotNil(t, tailoring("web").Status.Summary)
	assert.Empty(t, tailoring("other").Status.Conditions)
	s.start(ca, "1.4.0", r.grpc.Host)
	eventually(t, func() bool { return tailoring("web").Status.Conditions[0].Status == metav1.ConditionTrue }, "connected again")
	require.NoError(t, s.store.Revoke(t.Context(), "shop", actor.Actor{Kind: actor.System}))
	eventually(t, func() bool {
		return strings.Contains(tailoring("web").Status.Conditions[0].Message, "refused the agent: the agent's certificate was revoked")
	}, "refused")
}
