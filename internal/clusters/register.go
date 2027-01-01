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
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/pki"
	"github.com/sartorproj/sartor/internal/podvalues"
	"github.com/sartorproj/sartor/internal/token"
)

const (
	// MaxTokenLifetime is the longest time until a bootstrap token expires.
	MaxTokenLifetime = 7 * 24 * time.Hour
	// retryPeriod is how long an agent gets its certificate again for the same
	// token and key, because it may have missed the first answer.
	retryPeriod = 10 * time.Minute

	maxUIDLength = 128
)

// Refusal says why an agent isn't accepted. The message is for the people who
// run the agent, and tells nothing about other clusters.
type Refusal struct {
	Reason  agentv1.RefusalReason
	Message string
	// MinimumVersion is only set for an agent that is too old.
	MinimumVersion string
}

func (r *Refusal) Error() string { return r.Message }

func refuse(reason agentv1.RefusalReason, format string, args ...any) *Refusal {
	return &Refusal{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// problem is a refusal that is also recorded, for the people who run the server.
type problem struct {
	*Refusal

	cluster int64
	name    string
	code    ProblemCode
	message string
	// event is recorded too, unless the same problem was there shortly before.
	event *audit.Event
}

// problemPeriod is how long the same problem doesn't get another event. Agents
// try again by themselves.
const problemPeriod = time.Hour

func (p *problem) Unwrap() error { return p.Refusal }

// inTx runs fn in a transaction. A problem that it returns is recorded, although
// the transaction isn't committed.
func (s *Store) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	err := s.db.InTx(ctx, fn)
	var p *problem
	if !errors.As(err, &p) {
		return err
	}
	recorded := s.db.InTx(ctx, func(tx pgx.Tx) error { return p.record(ctx, tx) })
	if recorded != nil {
		return errors.Join(p.Refusal, fmt.Errorf("recording the problem: %w", recorded))
	}
	return p.Refusal
}

func (p *problem) record(ctx context.Context, tx pgx.Tx) error {
	// Lock first, then read in a second statement so that it sees what a concurrent
	// transaction committed before releasing the lock.
	var one int
	if err := tx.QueryRow(ctx, "SELECT 1 FROM agents WHERE cluster_id = $1 FOR UPDATE", p.cluster).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
		return nil // The cluster was removed in the meantime.
	} else if err != nil {
		return err
	}
	known := false
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM agent_problems WHERE cluster_id = $1 AND code = $2 AND last_at > now() - $3::interval)`,
		p.cluster, p.code, problemPeriod).Scan(&known)
	if err != nil {
		return err
	}
	if err := addProblem(ctx, tx, p.cluster, p.code, p.message); err != nil || known || p.event == nil {
		return err
	}
	return audit.Record(ctx, tx, *p.event)
}

// Signer signs the certificate of an agent.
type Signer interface {
	SignAgent(request []byte, cluster string) (*x509.Certificate, error)
}

// CreateToken returns a new bootstrap token for a cluster. With replaces, it can
// also register another cluster than the one that has the name now.
func (s *Store) CreateToken(
	ctx context.Context, cluster string, by actor.Actor, replaces bool, lifetime time.Duration,
) (secret string, expires time.Time, err error) {
	if err := checkLifetime(lifetime); err != nil {
		return "", time.Time{}, err
	}
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		clusterID, err := lockCluster(ctx, tx, cluster)
		if err != nil {
			return err
		}
		secret, expires, err = createToken(ctx, tx, clusterID, cluster, by, replaces, lifetime)
		return err
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return secret, expires, nil
}

func checkLifetime(lifetime time.Duration) error {
	if lifetime < time.Minute || lifetime > MaxTokenLifetime {
		return errors.New("a bootstrap token must expire after at least a minute and at most 7 days")
	}
	return nil
}

func createToken(
	ctx context.Context, tx pgx.Tx, cluster int64, name string, by actor.Actor, replaces bool, lifetime time.Duration,
) (secret string, expires time.Time, err error) {
	secret, id := token.New(agentlink.TokenPrefix)
	err = tx.QueryRow(ctx, `INSERT INTO agent_tokens (id, secret_hash, cluster_id, replaces, created_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, now() + $6) RETURNING expires_at`, id, token.Hash(secret), cluster, replaces, by, lifetime).Scan(&expires)
	if err != nil {
		return "", time.Time{}, err
	}
	return secret, expires, audit.Record(ctx, tx, event(audit.ClusterTokenCreate, name, by,
		map[string]any{"tokenId": id, "replaces": replaces, "expiresAt": expires.UTC()}))
}

// Registration is what an agent sends to get its first certificate.
type Registration struct {
	Token              string
	CertificateRequest []byte
	ClusterUID         string
	// Address is where the agent calls from.
	Address string
}

// Registered is the result of a registration.
type Registered struct {
	Cluster     string
	Certificate *x509.Certificate
}

// Register exchanges a bootstrap token for a certificate. The error is a Refusal
// if the agent is the reason.
func (s *Store) Register(ctx context.Context, r Registration, signer Signer) (Registered, error) {
	if err := checkUID(r.ClusterUID); err != nil {
		return Registered{}, err
	}
	request, err := pki.ParseRequest(r.CertificateRequest)
	if err != nil {
		return Registered{}, refuse(agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE, "the certificate request can't be used: %v", err)
	}
	id, ok := agentlink.TokenID(r.Token)
	if !ok {
		return Registered{}, errInvalidToken()
	}
	var out Registered
	err = s.inTx(ctx, func(tx pgx.Tx) (err error) {
		out, err = register(ctx, tx, id, r, request, signer)
		if p := (*problem)(nil); errors.As(err, &p) {
			p.event = new(registerEvent(p.name, id, r))
			p.event.Result, p.event.Reason, p.event.Details["problem"] = audit.Failed, p.message, p.code
		}
		return err
	})
	return out, err
}

func registerEvent(cluster, tokenID string, r Registration) audit.Event {
	by := actor.Actor{Kind: actor.Agent, Name: cluster, CredentialID: tokenID, Origin: actor.OriginAgent}
	return event(audit.ClusterRegister, cluster, by, map[string]any{"clusterUid": r.ClusterUID, "address": r.Address})
}

func checkUID(uid string) error {
	if uid == "" || len(uid) > maxUIDLength {
		return refuse(agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE, "the agent didn't send the UID of the namespace kube-system")
	}
	return nil
}

func errInvalidToken() error {
	return refuse(agentv1.RefusalReason_REFUSAL_REASON_TOKEN_INVALID, "the bootstrap token is not valid: it is incomplete, "+
		"from another server, or its cluster was removed")
}

type tokenRow struct {
	cluster          int64
	name             string
	uid              string
	hash             []byte
	replaces         bool
	revoked, expired bool
	used, usedRecent bool
	certificate      []byte
	key              []byte
}

func register(
	ctx context.Context, tx pgx.Tx, id string, r Registration, request *x509.CertificateRequest, signer Signer,
) (Registered, error) {
	var t tokenRow
	err := tx.QueryRow(ctx, `SELECT a.cluster_id, c.name, COALESCE(a.cluster_uid, ''), t.secret_hash, t.replaces, t.revoked_at IS NOT NULL,
			t.expires_at <= now(), t.used_at IS NOT NULL, COALESCE(t.used_at > now() - $2::interval, false), k.certificate, k.public_key
		FROM agent_tokens t JOIN agents a ON a.cluster_id = t.cluster_id JOIN clusters c ON c.id = a.cluster_id
		LEFT JOIN agent_certificates k ON k.token_id = t.id AND k.revoked_at IS NULL
		WHERE t.id = $1 FOR UPDATE OF a, t`, id, retryPeriod).
		Scan(&t.cluster, &t.name, &t.uid, &t.hash, &t.replaces, &t.revoked, &t.expired, &t.used, &t.usedRecent, &t.certificate, &t.key)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Registered{}, errInvalidToken()
	case err != nil:
		return Registered{}, err
	// Only who has the whole token learns more about it.
	case !token.Matches(r.Token, t.hash):
		return Registered{}, errInvalidToken()
	case t.used:
		return registerAgain(&t, r, request)
	case t.revoked:
		return Registered{}, refuse(agentv1.RefusalReason_REFUSAL_REASON_TOKEN_REVOKED, "the bootstrap token was revoked")
	case t.expired:
		return Registered{}, refuse(agentv1.RefusalReason_REFUSAL_REASON_TOKEN_EXPIRED, "the bootstrap token has expired")
	}
	if err := checkCluster(ctx, tx, &t, r); err != nil {
		return Registered{}, err
	}

	certificate, err := signer.SignAgent(r.CertificateRequest, t.name)
	if err != nil {
		return Registered{}, fmt.Errorf("signing the certificate: %w", err)
	}
	if t.uid != "" && t.uid != r.ClusterUID {
		if _, err := tx.Exec(ctx, "DELETE FROM cluster_objects WHERE cluster_id = $1", t.cluster); err != nil {
			return Registered{}, err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM node_snapshots WHERE cluster_id = $1", t.cluster); err != nil {
			return Registered{}, err
		}
		if _, err := tx.Exec(ctx, "UPDATE agents SET snapshot_at = NULL, collectors = '[]' WHERE cluster_id = $1", t.cluster); err != nil {
			return Registered{}, err
		}
	}
	// Whoever had a certificate before loses it, and the connection with it.
	if err := revokeCertificates(ctx, tx, t.cluster, nil); err != nil {
		return Registered{}, err
	}
	if err := insertCertificate(ctx, tx, t.cluster, &id, certificate); err != nil {
		return Registered{}, err
	}
	for _, sql := range []string{
		"UPDATE agent_tokens SET used_at = now() WHERE cluster_id = $1 AND id = $2",
		// The other tokens of the cluster would replace this agent.
		"UPDATE agent_tokens SET revoked_at = now() WHERE cluster_id = $1 AND id <> $2 AND used_at IS NULL AND revoked_at IS NULL",
	} {
		if _, err := tx.Exec(ctx, sql, t.cluster, id); err != nil {
			return Registered{}, err
		}
	}
	if _, err := tx.Exec(ctx, "DELETE FROM agent_problems WHERE cluster_id = $1", t.cluster); err != nil {
		return Registered{}, err
	}
	_, err = tx.Exec(ctx, `UPDATE agents SET cluster_uid = $2, registered_at = now(), revoked_at = NULL, session = nextval('agent_sessions'),
		closed_at = COALESCE(closed_at, now()), takeovers = 0 WHERE cluster_id = $1`, t.cluster, r.ClusterUID)
	if err != nil {
		return Registered{}, err
	}
	registered := registerEvent(t.name, id, r)
	registered.Details["replaced"] = t.uid != "" && t.uid != r.ClusterUID
	return Registered{Cluster: t.name, Certificate: certificate}, audit.Record(ctx, tx, registered)
}

// registerAgain answers an agent whose token was used already: by itself, if it
// has the key of the certificate.
func registerAgain(t *tokenRow, r Registration, request *x509.CertificateRequest) (Registered, error) {
	if bytes.Equal(t.key, request.RawSubjectPublicKeyInfo) && t.uid == r.ClusterUID && t.usedRecent {
		certificate, err := x509.ParseCertificate(t.certificate)
		return Registered{Cluster: t.name, Certificate: certificate}, err
	}
	return Registered{}, &problem{
		Refusal: refuse(agentv1.RefusalReason_REFUSAL_REASON_TOKEN_USED, "the bootstrap token was already used: create a new one"),
		cluster: t.cluster, name: t.name, code: ProblemTokenReused,
		message: fmt.Sprintf("A bootstrap token that was already used was sent again, from %s. If that wasn't an agent that was "+
			"installed again, somebody else has the token. Then revoke the cluster's certificate and register it again.", r.Address),
	}
}

// checkCluster refuses a cluster that has another name already, and one that
// isn't the cluster that has the name.
func checkCluster(ctx context.Context, tx pgx.Tx, t *tokenRow, r Registration) error {
	var other int64
	err := tx.QueryRow(ctx, "SELECT cluster_id FROM agents WHERE cluster_uid = $1 AND cluster_id <> $2", r.ClusterUID, t.cluster).Scan(&other)
	switch {
	case err == nil:
		return &problem{
			Refusal: refuse(agentv1.RefusalReason_REFUSAL_REASON_CLUSTER_REGISTERED, "this cluster is already registered under another name: "+
				"remove that one on the server first, or use its name"),
			cluster: t.cluster, name: t.name, code: ProblemClusterRegistered,
			// It is also shown to those who may only see this cluster, so it doesn't
			// have the other name.
			message: "An agent wanted to register its cluster under this name, but it is already registered under another one.",
		}
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	case t.uid != "" && t.uid != r.ClusterUID && !t.replaces:
		return &problem{
			Refusal: refuse(agentv1.RefusalReason_REFUSAL_REASON_OTHER_CLUSTER, "the bootstrap token is for a cluster that is already registered, "+
				"and this is another one: create a token with --replace if this one takes its place"),
			cluster: t.cluster, name: t.name, code: ProblemOtherCluster,
			message: fmt.Sprintf("Another cluster wanted to register under this name, from %s. "+
				"If it takes the place of this one, create a token with --replace.", r.Address),
		}
	}
	return nil
}

func insertCertificate(ctx context.Context, tx pgx.Tx, cluster int64, tokenID *string, c *x509.Certificate) error {
	_, err := tx.Exec(ctx, `INSERT INTO agent_certificates (fingerprint, cluster_id, token_id, public_key, certificate, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, pki.Fingerprint(c), cluster, tokenID, c.RawSubjectPublicKeyInfo, c.Raw, c.NotAfter)
	return err
}

// Renew returns a new certificate for the agent of a session. The one it uses
// stays valid until the new one is used.
func (s *Store) Renew(ctx context.Context, session Session, request []byte, signer Signer) (*x509.Certificate, error) {
	if _, err := pki.ParseRequest(request); err != nil {
		return nil, refuse(agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE, "the certificate request can't be used: %v", err)
	}
	certificate, err := signer.SignAgent(request, session.Cluster)
	if err != nil {
		return nil, fmt.Errorf("signing the certificate: %w", err)
	}
	err = s.inSession(ctx, session, func(tx pgx.Tx) error {
		// Those of earlier requests got lost.
		if _, err := tx.Exec(ctx, "UPDATE agent_certificates SET revoked_at = now() WHERE cluster_id = $1 AND first_used_at IS NULL AND revoked_at IS NULL",
			session.cluster); err != nil {
			return err
		}
		return insertCertificate(ctx, tx, session.cluster, nil, certificate)
	})
	return certificate, err
}

// SessionStart is what an agent says when it connects.
type SessionStart struct {
	// Certificate is the one that the TLS connection was made with.
	Certificate       *x509.Certificate
	ClusterUID        string
	Address           string
	Instance          string
	Transport         string
	Version           string
	KubernetesVersion string
	Capabilities      []string
	// Mark is what the agent was last given to keep, or empty.
	Mark string
	// ApplyLimits are what the agent allows for a change, or nil if it doesn't say.
	ApplyLimits *podvalues.Limits
	// ForecastAddress is where KEDA reads forecasts from the agent, or empty.
	ForecastAddress string

	// Server identifies this server, and ServerVersion is its version.
	Server        string
	ServerVersion string
}

// Session is a connection of an agent. Only the newest one of a cluster can
// change something.
type Session struct {
	Cluster string
	// Number grows with each connection.
	Number int64

	cluster int64
}

const (
	// aliveFor is how long an agent counts as connected after it was last seen.
	aliveFor = time.Minute
	// takeoverPeriod is the time within which several takeovers are a problem. A
	// single one is normal when the agent moves to another node.
	takeoverPeriod = 30 * time.Minute
	maxTakeovers   = 2
)

// Open starts a session, which ends the one before. The error is a Refusal if the
// agent is the reason.
func (s *Store) Open(ctx context.Context, start SessionStart) (Session, error) {
	if err := checkUID(start.ClusterUID); err != nil {
		return Session{}, err
	}
	var out Session
	ended := false
	err := s.inTx(ctx, func(tx pgx.Tx) (err error) {
		if out, err = open(ctx, tx, start); err != nil {
			return err
		}
		ended, err = checkMark(ctx, tx, out, start.Mark)
		return err
	})
	if err == nil && ended {
		s.logRestored(out)
	}
	return out, err
}

func open(ctx context.Context, tx pgx.Tx, start SessionStart) (Session, error) {
	var (
		session           Session
		uid               string
		revoked, takeover bool
		firstUse          bool
		takeovers         int
	)
	fingerprint := pki.Fingerprint(start.Certificate)
	err := tx.QueryRow(ctx, `SELECT a.cluster_id, c.name, COALESCE(a.cluster_uid, ''), k.revoked_at IS NOT NULL, k.first_used_at IS NULL,
			a.instance <> $2 AND a.closed_at IS NULL AND COALESCE(a.last_seen_at > now() - $3::interval, false),
			CASE WHEN a.takeovers_since > now() - $4::interval THEN a.takeovers ELSE 0 END
		FROM agent_certificates k JOIN agents a ON a.cluster_id = k.cluster_id JOIN clusters c ON c.id = a.cluster_id
		WHERE k.fingerprint = $1 FOR UPDATE OF a, k`, fingerprint, start.Instance, aliveFor, takeoverPeriod).
		Scan(&session.cluster, &session.Cluster, &uid, &revoked, &firstUse, &takeover, &takeovers)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Session{}, refuse(agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED, "the server doesn't know the agent's certificate, "+
			"because the cluster was removed or the server has another database: register the cluster again with a new bootstrap token")
	case err != nil:
		return Session{}, err
	case revoked:
		return Session{}, refuse(agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED, "the agent's certificate was revoked: "+
			"register the cluster again with a new bootstrap token")
	case uid != start.ClusterUID:
		return Session{}, &problem{
			Refusal: refuse(agentv1.RefusalReason_REFUSAL_REASON_OTHER_CLUSTER, "the agent's certificate is that of another cluster: "+
				"register this one with a bootstrap token of its own"),
			cluster: session.cluster, name: session.Cluster, code: ProblemOtherCluster,
			message: fmt.Sprintf("The certificate of this cluster was used in another one, from %s. If the cluster was copied, "+
				"register the copy under its own name. If not, revoke the certificate and register this cluster again.", start.Address),
		}
	}
	if minimum, tooOld := agentlink.TooOld(start.ServerVersion, start.Version); tooOld {
		refusal := refuse(agentv1.RefusalReason_REFUSAL_REASON_AGENT_TOO_OLD, "the agent has version %s, and the server needs %s or newer: "+
			"update the agent", start.Version, minimum)
		refusal.MinimumVersion = minimum
		return Session{}, &problem{
			Refusal: refusal, cluster: session.cluster, name: session.Cluster, code: ProblemAgentTooOld,
			message: fmt.Sprintf("The agent has version %s, and this server needs %s or newer. Update the agent.", start.Version, minimum),
		}
	}

	if firstUse {
		// The agent has stored it, so it no longer needs those before.
		if err := revokeCertificates(ctx, tx, session.cluster, fingerprint); err != nil {
			return Session{}, err
		}
		if _, err := tx.Exec(ctx, "UPDATE agent_certificates SET first_used_at = now() WHERE fingerprint = $1", fingerprint); err != nil {
			return Session{}, err
		}
	}
	if takeover {
		takeovers++
	}
	if takeover && takeovers >= maxTakeovers {
		err := addProblem(ctx, tx, session.cluster, ProblemDuplicateAgents, "Several agents take the connection of this cluster from each other. "+
			"Check that the agent is installed only once and with leader election, and that no copy of the cluster uses its certificate.")
		if err != nil {
			return Session{}, err
		}
	}
	if _, err := tx.Exec(ctx, "DELETE FROM agent_problems WHERE cluster_id = $1 AND code = $2", session.cluster, ProblemAgentTooOld); err != nil {
		return Session{}, err
	}
	err = tx.QueryRow(ctx, `UPDATE agents SET session = nextval('agent_sessions'), server = $2, instance = $3, transport = $4, version = $5,
			kubernetes_version = $6, capabilities = COALESCE($7::text[], '{}'), connected_at = now(), last_seen_at = now(), closed_at = NULL, apply_limits = $10,
			forecast_address = $11,
			takeovers = $8, takeovers_since = CASE WHEN $8 = 0 THEN NULL WHEN $8 = 1 AND $9::boolean THEN now() ELSE takeovers_since END
		WHERE cluster_id = $1 RETURNING session`, session.cluster, start.Server, start.Instance, start.Transport, start.Version,
		start.KubernetesVersion, start.Capabilities, takeovers, takeover, start.ApplyLimits, start.ForecastAddress).Scan(&session.Number)
	return session, err
}
