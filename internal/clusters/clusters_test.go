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

package clusters

import (
	"context"
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/pki"
	"github.com/sartorproj/sartor/internal/podvalues"
)

var creator = actor.Actor{Kind: actor.System, Name: "test", Origin: "command"}

type fixture struct {
	*Store

	t  *testing.T
	db *database.DB
	ca *pki.Authority
}

func newFixture(t *testing.T, clusters ...string) *fixture {
	t.Helper()
	return fixtureFor(t, databasetest.New(t), clusters...)
}

func fixtureFor(t *testing.T, db *database.DB, clusters ...string) *fixture {
	t.Helper()
	ca, err := pki.CreateAuthority(t.TempDir())
	require.NoError(t, err)
	f := &fixture{Store: NewStore(db), t: t, db: db, ca: ca}
	for _, name := range clusters {
		require.NoError(t, f.Create(t.Context(), name, creator))
	}
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	_, err := f.db.Exec(f.t.Context(), sql, args...)
	require.NoError(f.t, err)
}

func (f *fixture) token(cluster string, replaces bool) string {
	f.t.Helper()
	secret, expires, err := f.CreateToken(f.t.Context(), cluster, creator, replaces, time.Hour)
	require.NoError(f.t, err)
	assert.WithinDuration(f.t, time.Now().Add(time.Hour), expires, time.Minute)
	return secret
}

func newRequest(t *testing.T) (crypto.Signer, []byte) {
	t.Helper()
	key, err := pki.NewKey()
	require.NoError(t, err)
	request, err := pki.NewRequest(key)
	require.NoError(t, err)
	return key, request
}

func (f *fixture) register(secret, uid string) (*x509.Certificate, error) {
	f.t.Helper()
	_, request := newRequest(f.t)
	r, err := f.Register(f.t.Context(), Registration{Token: secret, CertificateRequest: request, ClusterUID: uid, Address: "192.0.2.1"}, f.ca)
	return r.Certificate, err
}

func (f *fixture) registered(cluster, uid string) *x509.Certificate {
	f.t.Helper()
	c, err := f.register(f.token(cluster, false), uid)
	require.NoError(f.t, err)
	return c
}

func (f *fixture) open(c *x509.Certificate, uid, instance string) (Session, error) {
	return f.Open(f.t.Context(), SessionStart{
		Certificate: c, ClusterUID: uid, Instance: instance, Version: "1.4.0", ServerVersion: "1.4.0", Address: "192.0.2.1",
		KubernetesVersion: "v1.37.4", Transport: "grpc", Server: "server-0", Capabilities: []string{"snapshot/v1"},
	})
}

func (f *fixture) cluster(name string) Cluster {
	f.t.Helper()
	list, err := f.List(f.t.Context(), access.Everything())
	require.NoError(f.t, err)
	for _, c := range list {
		if c.Name == name {
			return c
		}
	}
	require.Fail(f.t, "no such cluster", name)
	return Cluster{}
}

func (f *fixture) problems(cluster string) map[ProblemCode]int64 {
	f.t.Helper()
	out := map[ProblemCode]int64{}
	for _, p := range f.cluster(cluster).Problems {
		out[p.Code] = p.Count
	}
	return out
}

func requireRefusal(t *testing.T, err error, want agentv1.RefusalReason) (message, minimumVersion string) {
	t.Helper()
	var r *Refusal
	require.ErrorAs(t, err, &r)
	require.Equal(t, want, r.Reason, r.Message)
	assert.NotContains(t, r.Message, agentlink.TokenPrefix)
	return r.Message, r.MinimumVersion
}

func TestStore_Names(t *testing.T) {
	f := newFixture(t)
	var wrong *NameError
	unknown := append([]string{
		"BAD!", "Shop", "a b", "it's", `"a"`, "$(id)", "`id`", "a/b", "..", "a..b", "../a", ".a", "a.", "-a", "a_b", "é", strings.Repeat("x", 64),
	}, impossible...)
	for _, bad := range unknown {
		require.ErrorAs(t, f.Create(t.Context(), bad, creator), &wrong, "%q", bad)
		_, err := f.Setup(t.Context(), bad, creator, time.Hour, nil)
		require.ErrorAs(t, err, &wrong, "%q", bad)
		_, _, err = f.Add(t.Context(), New{Name: bad, TokenLifetime: time.Hour}, creator)
		require.ErrorAs(t, err, &wrong, "%q", bad)
	}
	for _, good := range []string{"a", "eu-1.example", "0", strings.Repeat("x", 63)} {
		require.NoError(t, f.Create(t.Context(), good, creator), good)
		require.NoError(t, f.Remove(t.Context(), good, creator))
	}
	// Tailorings and --cluster-name can have brought these.
	for _, known := range []string{"arn:aws:eks:eu-west-1:123:cluster/Prod", "Prod EU", "prod_eu"} {
		f.exec("INSERT INTO clusters (name) VALUES ('" + known + "')")
		require.NoError(t, f.Create(t.Context(), known, creator), known)
		require.ErrorIs(t, f.Create(t.Context(), known, creator), ErrExists)
		require.NoError(t, f.Remove(t.Context(), known, creator))
	}
}

// impossible are names that a known cluster can't have either.
var impossible = []string{"", " shop", "shop\n", "a\x00b", strings.Repeat("x", 254)}

func TestStore_Create(t *testing.T) {
	f := newFixture(t, "shop")
	require.ErrorIs(t, f.Create(t.Context(), "shop", creator), ErrExists)
	f.exec("INSERT INTO clusters (name) VALUES ('history')")
	require.NoError(t, f.Create(t.Context(), "history", creator), "it goes on with its history")
	c := f.cluster("shop")
	assert.Equal(t, Cluster{Name: "shop", Capabilities: []string{}, Collectors: []Collector{}, Problems: []Problem{}, Metrics: Metrics{Source: MetricsAuto}}, c)

	require.NoError(t, f.Remove(t.Context(), "history", creator))
	require.ErrorIs(t, f.Remove(t.Context(), "history", creator), ErrUnknown)
	require.ErrorIs(t, f.Revoke(t.Context(), "history", creator), ErrUnknown)
	_, _, err := f.CreateToken(t.Context(), "history", creator, false, time.Hour)
	require.ErrorIs(t, err, ErrUnknown)
	var n int
	require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, "SELECT count(*) FROM clusters"))
	assert.Equal(t, 2, n, "the history stays")
}

func TestStore_TokenLifetime(t *testing.T) {
	f := newFixture(t, "shop")
	for _, bad := range []time.Duration{-time.Hour, 0, time.Second, MaxTokenLifetime + 1} {
		_, _, err := f.CreateToken(t.Context(), "shop", creator, false, bad)
		require.Error(t, err)
	}
}

func TestStore_KeepsNoSecret(t *testing.T) {
	f := newFixture(t, "shop")
	secret := f.token("shop", false)
	id, ok := agentlink.TokenID(secret)
	require.True(t, ok)
	var row string
	require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&row) }, "SELECT agent_tokens::text FROM agent_tokens"))
	assert.Contains(t, row, id)
	assert.NotContains(t, row, secret[len(agentlink.TokenPrefix)+len(id)+1:])
}

func TestStore_Register(t *testing.T) {
	f := newFixture(t, "shop", "bank")
	secret, unused, other := f.token("shop", false), f.token("shop", false), f.token("bank", false)
	key, request := newRequest(t)
	r := Registration{Token: secret, CertificateRequest: request, ClusterUID: "uid-1", Address: "192.0.2.1"}
	first, err := f.Register(t.Context(), r, f.ca)
	require.NoError(t, err)
	assert.Equal(t, "shop", first.Cluster)
	assert.Equal(t, "shop", first.Certificate.Subject.CommonName)
	assert.Equal(t, key.Public(), first.Certificate.PublicKey)

	again, err := f.Register(t.Context(), r, f.ca)
	require.NoError(t, err, "the answer got lost")
	assert.Equal(t, first.Certificate.Raw, again.Certificate.Raw)
	assert.Empty(t, f.problems("shop"))

	// With another key, somebody else has the token.
	_, err = f.register(secret, "uid-1")
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_TOKEN_USED)
	assert.Equal(t, map[ProblemCode]int64{ProblemTokenReused: 1}, f.problems("shop"))
	assert.Contains(t, f.cluster("shop").Problems[0].Message, "192.0.2.1")
	s, err := f.open(first.Certificate, "uid-1", "a")
	require.NoError(t, err, "the first one stays registered")

	f.exec("UPDATE agent_tokens SET used_at = now() - interval '11 minutes' WHERE used_at IS NOT NULL")
	_, err = f.Register(t.Context(), r, f.ca)
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_TOKEN_USED)

	_, err = f.register(unused, "uid-1")
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_TOKEN_REVOKED)

	// The cluster has a name already.
	_, err = f.register(other, "uid-1")
	message, _ := requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_CLUSTER_REGISTERED)
	assert.NotContains(t, message, "shop", "an agent learns nothing about other clusters")
	assert.Equal(t, ProblemClusterRegistered, f.cluster("bank").Problems[0].Code)
	assert.NotContains(t, f.cluster("bank").Problems[0].Message, "shop", "who sees it may not see that cluster")
	_, err = f.register(other, "uid-2")
	require.NoError(t, err, "a refusal doesn't use up the token")
	assert.Empty(t, f.problems("bank"), "a registration solves the problems")

	// Another cluster takes the name only if that is wanted.
	_, err = f.register(f.token("shop", false), "uid-3")
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_OTHER_CLUSTER)
	assert.Contains(t, f.problems("shop"), ProblemOtherCluster)
	require.NoError(t, f.Apply(t.Context(), s, []Object{newObject("a", "1")}, nil, true))
	assert.Equal(t, 1, f.cluster("shop").Objects)
	replacement, err := f.register(f.token("shop", true), "uid-3")
	require.NoError(t, err)
	c := f.cluster("shop")
	assert.Zero(t, c.Objects, "those are of the other cluster")
	assert.Nil(t, c.SnapshotAt)
	assert.Equal(t, "uid-3", c.UID)
	_, err = f.open(first.Certificate, "uid-1", "a")
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED)
	require.ErrorIs(t, f.Apply(t.Context(), s, []Object{newObject("a", "1")}, nil, true), ErrSuperseded)
	_, err = f.open(replacement, "uid-3", "a")
	require.NoError(t, err)
}

func TestStore_Events(t *testing.T) {
	f := newFixture(t, "shop", "bank")
	log := audit.NewLog(f.db, "home", logr.Discard())
	known := map[string]bool{}
	// news returns the events since the last time, oldest first.
	news := func() (events []audit.Event) {
		t.Helper()
		all, err := log.Events(t.Context(), audit.Query{Scope: access.Everything(), Limit: 100})
		require.NoError(t, err)
		for _, e := range all {
			if !known[e.ID] {
				known[e.ID] = true
				events = append([]audit.Event{e}, events...)
			}
		}
		return events
	}
	created := news()
	require.Len(t, created, 2)
	assert.Equal(t, audit.ClusterCreate, created[0].Action)
	assert.Equal(t, audit.Object{Type: audit.TypeCluster, Cluster: "shop", Name: "shop"}, created[0].Object)
	assert.Equal(t, creator, created[0].Actor)
	require.ErrorIs(t, f.Create(t.Context(), "shop", creator), ErrExists)
	require.ErrorIs(t, f.Revoke(t.Context(), "none", creator), ErrUnknown)
	require.ErrorIs(t, f.Remove(t.Context(), "none", creator), ErrUnknown)
	assert.Empty(t, news(), "nothing was done")

	secret := f.token("shop", false)
	id, _ := agentlink.TokenID(secret)
	events := news()
	require.Len(t, events, 1)
	assert.Equal(t, audit.ClusterTokenCreate, events[0].Action)
	assert.Equal(t, id, events[0].Details["tokenId"])

	_, request := newRequest(t)
	r := Registration{Token: secret, CertificateRequest: request, ClusterUID: "uid-1", Address: "192.0.2.1"}
	_, err := f.Register(t.Context(), r, brokenSigner{})
	require.Error(t, err)
	assert.Empty(t, news())
	for range 2 { // the second time because the answer got lost
		_, err = f.Register(t.Context(), r, f.ca)
		require.NoError(t, err)
	}
	events = news()
	require.Len(t, events, 1)
	assert.Equal(t, audit.ClusterRegister, events[0].Action)
	assert.Equal(t, audit.Succeeded, events[0].Result)
	assert.Equal(t, actor.Actor{Kind: actor.Agent, Name: "shop", CredentialID: id, Origin: actor.OriginAgent}, events[0].Actor)

	// The token is used again, by many at once. An agent tries it every minute.
	var tries sync.WaitGroup
	for range 5 {
		tries.Go(func() {
			_, err := f.register(secret, "uid-2")
			assert.Error(t, err)
		})
	}
	tries.Wait()
	events = news()
	require.Len(t, events, 1)
	assert.Equal(t, audit.ClusterRegister, events[0].Action)
	assert.Equal(t, audit.Failed, events[0].Result)
	assert.Equal(t, string(ProblemTokenReused), events[0].Details["problem"])
	assert.Contains(t, events[0].Reason, "192.0.2.1")
	assert.Equal(t, int64(5), f.problems("shop")[ProblemTokenReused])
	f.exec("UPDATE agent_problems SET last_at = now() - interval '2 hours'")
	_, err = f.register(secret, "uid-2")
	require.Error(t, err)
	assert.Len(t, news(), 1)
	_, err = f.register(agentlink.TokenPrefix+id+"_"+strings.Repeat("a", 52), "uid-2")
	require.Error(t, err)
	assert.Empty(t, news(), "who doesn't have the token can't fill the audit log")

	require.NoError(t, f.Revoke(t.Context(), "shop", creator))
	require.NoError(t, f.Remove(t.Context(), "shop", creator))
	events = news()
	require.Len(t, events, 2, "they stay when the cluster is gone")
	assert.Equal(t, audit.ClusterRevoke, events[0].Action)
	assert.Equal(t, audit.ClusterRemove, events[1].Action)

	var all string
	require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&all) }, "SELECT string_agg(e::text, ' ') FROM audit_events e"))
	assert.NotContains(t, all, secret[len(agentlink.TokenPrefix)+len(id)+1:])
}

func TestStore_RegisterRefuses(t *testing.T) {
	f := newFixture(t, "shop")
	secret, other := f.token("shop", false), f.token("shop", false)
	id, _ := agentlink.TokenID(secret)
	mixed := secret[:len(agentlink.TokenPrefix)+len(id)] + other[len(agentlink.TokenPrefix)+len(id):]
	for _, bad := range []string{"", "sbt_", secret[1:], secret + "a", mixed, agentlink.TokenPrefix + "aaaaaaaaaaaa_" + strings.Repeat("a", 52)} {
		_, err := f.register(bad, "uid-1")
		requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_TOKEN_INVALID)
	}
	for _, uid := range []string{"", strings.Repeat("x", 200)} {
		_, err := f.register(secret, uid)
		requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE)
	}
	_, err := f.Register(t.Context(), Registration{Token: secret, CertificateRequest: []byte("x"), ClusterUID: "uid-1"}, f.ca)
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE)

	_, request := newRequest(t)
	_, err = f.Register(t.Context(), Registration{Token: secret, CertificateRequest: request, ClusterUID: "uid-1"}, brokenSigner{})
	require.ErrorContains(t, err, "signing the certificate")

	f.exec("UPDATE agent_tokens SET expires_at = now()")
	_, err = f.register(secret, "uid-1")
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_TOKEN_EXPIRED)
	require.NoError(t, f.Revoke(t.Context(), "shop", creator))
	_, err = f.register(secret, "uid-1")
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_TOKEN_REVOKED)
	assert.Empty(t, f.problems("shop"), "these are mistakes and no problems of the cluster")
}

type brokenSigner struct{}

func (brokenSigner) SignAgent([]byte, string) (*x509.Certificate, error) {
	return nil, errors.New("broken")
}

func TestStore_ATokenIsUsedOnce(t *testing.T) {
	f := newFixture(t, "shop")
	secret := f.token("shop", false)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		_, request := newRequest(t)
		wg.Go(func() {
			_, errs[i] = f.Register(t.Context(), Registration{Token: secret, CertificateRequest: request, ClusterUID: "uid-1"}, f.ca)
		})
	}
	wg.Wait()
	worked := 0
	for _, err := range errs {
		if err == nil {
			worked++
			continue
		}
		requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_TOKEN_USED)
	}
	assert.Equal(t, 1, worked)
	assert.Equal(t, map[ProblemCode]int64{ProblemTokenReused: 7}, f.problems("shop"))
}

// Two clusters with the same UID register at the same moment under two names.
func TestStore_AClusterHasOneName(t *testing.T) {
	f := newFixture(t, "a", "b")
	secrets := []string{f.token("a", false), f.token("b", false)}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, secret := range secrets {
		_, request := newRequest(t)
		wg.Go(func() {
			_, errs[i] = f.Register(t.Context(), Registration{Token: secret, CertificateRequest: request, ClusterUID: "uid-1"}, f.ca)
		})
	}
	wg.Wait()
	assert.True(t, (errs[0] == nil) != (errs[1] == nil), "%v", errs)
}

func TestStore_Open(t *testing.T) {
	f := newFixture(t, "shop", "bank")
	c := f.registered("shop", "uid-1")
	bank := f.registered("bank", "uid-2")

	_, err := f.open(bank, "uid-1", "a")
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_OTHER_CLUSTER)
	assert.Contains(t, f.problems("bank"), ProblemOtherCluster, "a problem of the cluster whose certificate it is")
	assert.Empty(t, f.problems("shop"))
	_, err = f.open(c, "", "a")
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE)
	_, request := newRequest(t)
	unknown, err := f.ca.SignAgent(request, "shop")
	require.NoError(t, err)
	_, err = f.open(unknown, "uid-1", "a")
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED)

	s, err := f.open(c, "uid-1", "a")
	require.NoError(t, err)
	assert.Equal(t, "shop", s.Cluster)
	got := f.cluster("shop")
	assert.Equal(t, "1.4.0", got.Version)
	assert.Equal(t, "grpc", got.Transport)
	assert.Equal(t, []string{"snapshot/v1"}, got.Capabilities)
	assert.NotNil(t, got.ConnectedAt)
	assert.Nil(t, got.ClosedAt)
	assert.WithinDuration(t, time.Now().Add(pki.AgentLifetime), *got.CertificateExpiresAt, time.Minute)
	require.NoError(t, f.Close(t.Context(), s))
	assert.NotNil(t, f.cluster("shop").ClosedAt)
}

// TestStore_ApplyLimits has an agent that says what it allows, and later one that doesn't.
func TestStore_ApplyLimits(t *testing.T) {
	f := newFixture(t, "shop")
	c := f.registered("shop", "uid-1")
	list, err := podvalues.ParseResources("cpu=10m,memory=32Mi")
	require.NoError(t, err)
	for _, limits := range []*podvalues.Limits{nil, {MaxDecreasePercent: 50, Floor: list}, {}, nil} {
		_, err := f.Open(t.Context(), SessionStart{
			Certificate: c, ClusterUID: "uid-1", Instance: "a", Version: "1.4.0", ServerVersion: "1.4.0", ApplyLimits: limits,
		})
		require.NoError(t, err)
		places, err := f.Places(t.Context())
		require.NoError(t, err)
		require.Len(t, places, 1)
		if limits == nil {
			assert.Nil(t, places[0].ApplyLimits)
			continue
		}
		require.NotNil(t, places[0].ApplyLimits)
		assert.Equal(t, limits.Message(), places[0].ApplyLimits.Message())
	}
}

func TestStore_OldAgents(t *testing.T) {
	f := newFixture(t, "shop")
	c := f.registered("shop", "uid-1")
	open := func(version string) error {
		_, err := f.Open(t.Context(), SessionStart{Certificate: c, ClusterUID: "uid-1", Instance: "a", Version: version, ServerVersion: "1.4.0"})
		return err
	}
	for _, version := range []string{"1.4.0", "1.3.9", "1.2.0", "1.7.0", "2.0.0", "dev"} {
		require.NoError(t, open(version), version)
	}
	_, minimum := requireRefusal(t, open("1.1.9"), agentv1.RefusalReason_REFUSAL_REASON_AGENT_TOO_OLD)
	assert.Equal(t, "1.2", minimum)
	assert.Contains(t, f.problems("shop"), ProblemAgentTooOld)
	require.NoError(t, open("1.2.0"))
	assert.Empty(t, f.problems("shop"), "it was updated")
}

func TestStore_Renew(t *testing.T) {
	f := newFixture(t, "shop")
	first := f.registered("shop", "uid-1")
	s, err := f.open(first, "uid-1", "a")
	require.NoError(t, err)
	_, request := newRequest(t)
	lost, err := f.Renew(t.Context(), s, request, f.ca)
	require.NoError(t, err)
	_, request = newRequest(t)
	second, err := f.Renew(t.Context(), s, request, f.ca)
	require.NoError(t, err)
	_, err = f.open(lost, "uid-1", "a")
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED)
	s, err = f.open(first, "uid-1", "a")
	require.NoError(t, err, "valid until the new one is used")
	s2, err := f.open(second, "uid-1", "a")
	require.NoError(t, err)
	_, err = f.open(first, "uid-1", "a")
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED)

	_, err = f.Renew(t.Context(), s, request, f.ca)
	require.ErrorIs(t, err, ErrSuperseded)
	_, err = f.Renew(t.Context(), s2, []byte("x"), f.ca)
	requireRefusal(t, err, agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE)
	_, err = f.Renew(t.Context(), s2, request, brokenSigner{})
	require.Error(t, err)
}

func TestStore_Refresh(t *testing.T) {
	f := newFixture(t, "shop", "bank", "gone", "expired")
	opened := func(name string) (*x509.Certificate, Session) {
		c := f.registered(name, "uid-"+name)
		s, err := f.open(c, "uid-"+name, "a")
		require.NoError(t, err)
		return c, s
	}
	c, old := opened("shop")
	shop, err := f.open(c, "uid-shop", "a")
	require.NoError(t, err)
	_, bank := opened("bank")
	_, gone := opened("gone")
	_, expired := opened("expired")
	f.exec("UPDATE agents SET last_seen_at = now() - interval '1 hour'")
	require.NoError(t, f.Revoke(t.Context(), "bank", creator))
	require.NoError(t, f.Remove(t.Context(), "gone", creator))
	f.exec("UPDATE agent_certificates SET expires_at = now() WHERE cluster_id = $1", expired.cluster)

	states, err := f.Refresh(t.Context(), []Session{old, shop, bank, gone, expired})
	require.NoError(t, err)
	assert.Equal(t, map[Session]SessionState{
		old: SessionSuperseded, shop: SessionCurrent, bank: SessionRevoked, gone: SessionRevoked, expired: SessionRevoked,
	}, states)
	assert.WithinDuration(t, time.Now(), *f.cluster("shop").LastSeenAt, time.Minute)
	assert.Nil(t, f.cluster("bank").CertificateExpiresAt)

	require.NoError(t, f.Close(t.Context(), old), "changes nothing")
	assert.Nil(t, f.cluster("shop").ClosedAt)

	// A session that writes at the moment is neither waited for nor over.
	require.NoError(t, f.inSession(t.Context(), shop, func(pgx.Tx) error {
		states, err := f.Refresh(t.Context(), []Session{shop})
		assert.Equal(t, SessionCurrent, states[shop])
		return err
	}))
}

func TestStore_DuplicateAgents(t *testing.T) {
	f := newFixture(t, "shop")
	c := f.registered("shop", "uid-1")
	open := func(instance string) Session {
		s, err := f.open(c, "uid-1", instance)
		require.NoError(t, err)
		return s
	}
	open("a")
	open("a")
	assert.Empty(t, f.problems("shop"), "the same one again")
	require.NoError(t, f.Close(t.Context(), open("b")))
	open("c")
	assert.Empty(t, f.problems("shop"), "once is normal when the agent moves")
	f.exec("UPDATE agents SET last_seen_at = now() - interval '2 minutes'")
	open("d")
	assert.Empty(t, f.problems("shop"), "the one before was away")
	open("e")
	assert.Equal(t, map[ProblemCode]int64{ProblemDuplicateAgents: 1}, f.problems("shop"))
	open("d")
	assert.Equal(t, map[ProblemCode]int64{ProblemDuplicateAgents: 2}, f.problems("shop"))

	f.exec("UPDATE agents SET takeovers_since = now() - interval '31 minutes'")
	open("e")
	assert.Equal(t, map[ProblemCode]int64{ProblemDuplicateAgents: 2}, f.problems("shop"), "the count starts again")
	f.exec("UPDATE agent_problems SET last_at = now() - interval '61 minutes'")
	assert.Empty(t, f.problems("shop"))
}

func newObject(name, content string) Object {
	return Object{
		Key:     agentlink.Key{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: name},
		Version: "v1", Hash: fmt.Appendf(nil, "%032s", content), Content: fmt.Appendf(nil, `{"v":%q}`, content),
		Memory: []ContainerMemory{{Path: "spec.template.spec.containers[name=app]", Warnings: []string{content}}},
	}
}

func TestStore_Objects(t *testing.T) {
	f := newFixture(t, "shop", "bank")
	s, err := f.open(f.registered("shop", "uid-1"), "uid-1", "a")
	require.NoError(t, err)
	bank, err := f.open(f.registered("bank", "uid-2"), "uid-2", "a")
	require.NoError(t, err)
	a, b := newObject("a", "1"), newObject("b", "1")
	require.NoError(t, f.Apply(t.Context(), s, []Object{a, b}, nil, false))
	require.NoError(t, f.Apply(t.Context(), bank, []Object{a}, nil, false))
	assert.Nil(t, f.cluster("shop").SnapshotAt)

	a2 := newObject("a", "2")
	require.NoError(t, f.Apply(t.Context(), s, []Object{a2}, []agentlink.Key{b.Key, {Kind: "Nothing"}}, true))
	assert.NotNil(t, f.cluster("shop").SnapshotAt)
	hashes, err := f.Hashes(t.Context(), s)
	require.NoError(t, err)
	assert.Equal(t, map[agentlink.Key][]byte{a.Key: a2.Hash}, hashes)
	hashes, err = f.Hashes(t.Context(), bank)
	require.NoError(t, err)
	assert.Equal(t, map[agentlink.Key][]byte{a.Key: a.Hash}, hashes, "each cluster has its own")

	require.NoError(t, f.SetReport(t.Context(), s, Report{Collectors: []Collector{{Capability: "collector.deployments/v1", Group: "apps", Kind: "Deployment", State: CollectorActive, Count: 1}}}))
	assert.Equal(t, int64(1), f.cluster("shop").Collectors[0].Count)
	require.NoError(t, f.SetReport(t.Context(), s, Report{}))
	assert.Empty(t, f.cluster("shop").Collectors)

	broken := newObject("c", "1")
	broken.Content = []byte(`{"v":"\u0000"}`)
	err = f.Apply(t.Context(), s, []Object{newObject("d", "1"), broken}, nil, false)
	require.Error(t, err)
	assert.True(t, database.Refused(err))
	assert.Equal(t, 1, f.cluster("shop").Objects, "all or nothing")
}

func TestStore_ManyObjects(t *testing.T) {
	f := newFixture(t, "shop")
	s, err := f.open(f.registered("shop", "uid-1"), "uid-1", "a")
	require.NoError(t, err)
	n := removeAtOnce + 10
	objects, keys := make([]Object, n), make([]agentlink.Key, n)
	for i := range objects {
		objects[i] = newObject(fmt.Sprintf("o%d", i), "1")
		keys[i] = objects[i].Key
	}
	require.NoError(t, f.Apply(t.Context(), s, objects, nil, true))
	assert.Equal(t, n, f.cluster("shop").Objects)
	require.NoError(t, f.Apply(t.Context(), s, nil, keys[1:], false))
	assert.Equal(t, 1, f.cluster("shop").Objects)
}

func TestStore_WithoutDatabase(t *testing.T) {
	db, err := database.Open("postgres://localhost:1/none")
	require.NoError(t, err)
	t.Cleanup(db.Close)
	s := NewStore(db)
	_, request := newRequest(t)
	secret := agentlink.TokenPrefix + "aaaaaaaaaaaa_" + strings.Repeat("a", 52)
	_, err = s.Register(t.Context(), Registration{Token: secret, CertificateRequest: request, ClusterUID: "uid"}, nil)
	require.ErrorIs(t, err, database.ErrUnavailable)
	_, err = s.Refresh(t.Context(), []Session{{}})
	require.ErrorIs(t, err, database.ErrUnavailable)
}

func TestCluster_State(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration) *time.Time {
		at := now.Add(-d)
		return &at
	}
	tooOld := func(d time.Duration) []Problem { return []Problem{{Code: ProblemAgentTooOld, LastAt: *ago(d)}} }
	valid, expired := new(now.Add(time.Hour)), ago(time.Minute)
	for name, test := range map[string]struct {
		cluster Cluster
		want    State
	}{
		"no agent yet":                 {Cluster{}, StateWaiting},
		"registered just now":          {Cluster{CertificateExpiresAt: valid, RegisteredAt: ago(time.Second)}, StateDisconnected},
		"registered, never seen":       {Cluster{CertificateExpiresAt: valid, RegisteredAt: ago(time.Hour)}, StateUnreachable},
		"connected":                    {Cluster{CertificateExpiresAt: valid, RegisteredAt: ago(time.Hour), LastSeenAt: ago(20 * time.Second)}, StateConnected},
		"silent":                       {Cluster{CertificateExpiresAt: valid, RegisteredAt: ago(time.Hour), LastSeenAt: ago(2 * time.Minute)}, StateDisconnected},
		"closed":                       {Cluster{CertificateExpiresAt: valid, RegisteredAt: ago(time.Hour), LastSeenAt: ago(time.Second), ClosedAt: ago(0)}, StateDisconnected},
		"away":                         {Cluster{CertificateExpiresAt: valid, RegisteredAt: ago(time.Hour), LastSeenAt: ago(16 * time.Minute), ClosedAt: ago(16 * time.Minute)}, StateUnreachable},
		"too old":                      {Cluster{CertificateExpiresAt: valid, RegisteredAt: ago(time.Hour), LastSeenAt: ago(time.Hour), Problems: tooOld(time.Minute)}, StateTooOld},
		"was too old before that":      {Cluster{CertificateExpiresAt: valid, RegisteredAt: ago(time.Hour), LastSeenAt: ago(5 * time.Minute), Problems: tooOld(10 * time.Minute)}, StateDisconnected},
		"revoked":                      {Cluster{RegisteredAt: ago(time.Hour), LastSeenAt: ago(time.Second)}, StateCertificateRevoked},
		"expired":                      {Cluster{CertificateExpiresAt: expired, RegisteredAt: ago(time.Hour), LastSeenAt: ago(time.Second), ClosedAt: ago(0)}, StateCertificateExpired},
		"expired, but still connected": {Cluster{CertificateExpiresAt: expired, RegisteredAt: ago(time.Hour), LastSeenAt: ago(time.Second)}, StateConnected},
	} {
		assert.Equal(t, test.want, test.cluster.State(now), name)
	}
}

func TestStore_TokenExpiresAt(t *testing.T) {
	s := NewStore(databasetest.New(t))
	require.NoError(t, s.Create(t.Context(), "shop", actor.Actor{Kind: actor.System}))
	expires := func() *time.Time {
		list, err := s.List(t.Context(), access.Everything())
		require.NoError(t, err)
		return list[0].TokenExpiresAt
	}
	assert.Nil(t, expires())
	create := func(lifetime time.Duration) time.Time {
		_, at, err := s.CreateToken(t.Context(), "shop", actor.Actor{Kind: actor.System}, false, lifetime)
		require.NoError(t, err)
		return at
	}
	long := create(24 * time.Hour)
	create(time.Hour)
	assert.True(t, long.Equal(*expires()), "the older one can still be used")
	_, err := s.db.Exec(t.Context(), "UPDATE agent_tokens SET expires_at = now() - interval '1 minute'")
	require.NoError(t, err)
	assert.True(t, expires().Before(time.Now()))
	require.NoError(t, s.Revoke(t.Context(), "shop", creator))
	assert.Nil(t, expires())
}

func TestStore_RevokedSession(t *testing.T) {
	f := newFixture(t, "shop")
	s, err := f.open(f.registered("shop", "uid-1"), "uid-1", "a")
	require.NoError(t, err)
	_, request := newRequest(t)

	// Renew waits for the revocation, and must see what it changed.
	done := make(chan error, 1)
	require.NoError(t, f.db.InTx(t.Context(), func(tx pgx.Tx) error {
		id, err := lockCluster(t.Context(), tx, "shop")
		require.NoError(t, err)
		go func() {
			_, err := f.Renew(t.Context(), s, request, f.ca)
			done <- err
		}()
		time.Sleep(100 * time.Millisecond)
		return revokeCertificates(t.Context(), tx, id, nil)
	}))
	require.ErrorIs(t, <-done, ErrRevoked)
	require.ErrorIs(t, f.Apply(t.Context(), s, []Object{newObject("a", "{}")}, nil, false), ErrRevoked)
	assert.Nil(t, f.cluster("shop").CertificateExpiresAt)
}

// A connection from before the cluster was removed isn't taken for a new one.
func TestStore_SessionOfARemovedCluster(t *testing.T) {
	f := newFixture(t, "shop")
	old, err := f.open(f.registered("shop", "uid-1"), "uid-1", "a")
	require.NoError(t, err)
	require.NoError(t, f.Remove(t.Context(), "shop", creator))
	require.ErrorIs(t, f.Apply(t.Context(), old, nil, nil, true), ErrRevoked)
	require.NoError(t, f.Create(t.Context(), "shop", creator))
	require.ErrorIs(t, f.Apply(t.Context(), old, nil, nil, true), ErrRevoked, "the agent needs the new token")
	s, err := f.open(f.registered("shop", "uid-1"), "uid-1", "a")
	require.NoError(t, err)
	assert.Equal(t, old.cluster, s.cluster)
	assert.Greater(t, s.Number, old.Number)
	require.ErrorIs(t, f.Apply(t.Context(), old, nil, nil, true), ErrSuperseded)
}

func TestStore_SetupAfterRevoke(t *testing.T) {
	f := newFixture(t, "shop")
	require.NoError(t, f.Revoke(t.Context(), "shop", creator), "before it had a token")
	result, err := f.Setup(t.Context(), "shop", creator, time.Hour, nil)
	require.NoError(t, err)
	assert.Equal(t, SetupRevoked, result)

	c := f.registered("shop", "uid-1")
	_, err = f.open(c, "uid-1", "a")
	require.NoError(t, err)
	result, err = f.Setup(t.Context(), "shop", creator, time.Hour, nil)
	require.NoError(t, err)
	assert.Equal(t, SetupRegistered, result)
}

type memorySecret struct{ token string }

func (s *memorySecret) Token(context.Context) (string, error) { return s.token, nil }

func (s *memorySecret) Store(_ context.Context, bootstrap string) error {
	s.token = bootstrap
	return nil
}

// Whenever the database goes away, the caller learns that this was the reason, and
// can do the same again.
func TestStore_DatabaseLostAtAnyPoint(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	f := fixtureFor(t, databasetest.Connect(t, proxy.URL))
	ctx := t.Context()
	atAnyPoint := func(name string, fn func() error) {
		t.Helper()
		for n := 1; ; n++ {
			f.exec("SELECT 1") // so that there is a connection
			proxy.CutAt(n)
			err := fn()
			proxy.Restore()
			if err == nil {
				require.Greater(t, n, 1, name)
				return
			}
			require.ErrorIs(t, err, database.ErrUnavailable, "%s, message %d", name, n)
			require.Less(t, n, 100, name)
		}
	}
	var secret memorySecret
	for _, want := range []SetupResult{SetupNewToken, SetupHasToken} {
		atAnyPoint("setup", func() error {
			got, err := f.Setup(ctx, "shop", creator, time.Hour, &secret)
			if err == nil {
				assert.Equal(t, want, got)
			}
			return err
		})
	}
	atAnyPoint("create", func() error { return f.Create(ctx, "bank", creator) })
	var value string
	atAnyPoint("token", func() (err error) {
		value, _, err = f.CreateToken(ctx, "bank", creator, true, time.Hour)
		return err
	})
	_, request := newRequest(t)
	var c *x509.Certificate
	atAnyPoint("register", func() error {
		r, err := f.Register(ctx, Registration{Token: value, CertificateRequest: request, ClusterUID: "uid-1"}, f.ca)
		c = r.Certificate
		return err
	})
	var s Session
	atAnyPoint("open", func() (err error) {
		s, err = f.open(c, "uid-1", "a")
		return err
	})
	atAnyPoint("apply", func() error {
		return f.Apply(ctx, s, []Object{newObject("a", "{}")}, []agentlink.Key{newObject("b", "{}").Key}, true)
	})
	atAnyPoint("renew", func() error {
		_, err := f.Renew(ctx, s, request, f.ca)
		return err
	})
	atAnyPoint("refresh", func() error {
		states, err := f.Refresh(ctx, []Session{s})
		assert.Equal(t, SessionCurrent, states[s])
		return err
	})
	assert.Equal(t, 1, f.cluster("bank").Objects)
	atAnyPoint("list", func() error {
		_, err := f.List(ctx, access.Everything())
		return err
	})
	atAnyPoint("revoke", func() error { return f.Revoke(ctx, "bank", creator) })
	atAnyPoint("remove", func() error { return f.Remove(ctx, "bank", creator) })
}
