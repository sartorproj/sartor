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

// Package clusters keeps the clusters that have an agent: how they are
// registered, the certificates and connections of their agents, and what the
// agents sent.
package clusters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
)

// Errors of the commands.
var (
	ErrExists  = errors.New("the cluster is already there")
	ErrUnknown = errors.New("there is no such cluster for an agent")
)

// Store has the clusters in the database.
type Store struct {
	// Log is optional.
	Log logr.Logger

	db *database.DB
}

// NewStore returns the clusters in db.
func NewStore(db *database.DB) *Store { return &Store{db: db} }

// Cluster is a cluster that has, or will have, an agent.
type Cluster struct {
	Name string
	// UID is empty until an agent has registered.
	UID          string
	RegisteredAt *time.Time

	// The rest is about the last connection.
	Transport         string
	Version           string
	KubernetesVersion string
	Capabilities      []string
	Collectors        []Collector
	ConnectedAt       *time.Time
	LastSeenAt        *time.Time
	ClosedAt          *time.Time
	// SnapshotAt is when the server last had everything there is in the cluster.
	SnapshotAt *time.Time

	// CertificateExpiresAt is nil when the agent has no certificate, or a revoked
	// one.
	CertificateExpiresAt *time.Time
	// TokenExpiresAt is that of the token that can be used the longest, and nil
	// when all of them were used or revoked.
	TokenExpiresAt *time.Time
	Objects        int
	Problems       []Problem
	Metrics        Metrics
}

// Collector says how an agent reads one kind of object.
type Collector struct {
	Capability string `json:"capability"`
	Group      string `json:"group,omitempty"`
	Kind       string `json:"kind"`
	Version    string `json:"version,omitempty"`
	// State is one of the constants below.
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
	Count   int64  `json:"count,omitempty"`
	Omitted int64  `json:"omitted,omitempty"`
}

// The states of a collector.
const (
	CollectorActive       = "active"
	CollectorNotInstalled = "notInstalled"
	CollectorForbidden    = "forbidden"
	CollectorFailed       = "failed"
)

// State is how the connection to an agent is.
type State string

// The states of a cluster.
const (
	// StateWaiting: no agent has registered.
	StateWaiting   State = "waiting"
	StateConnected State = "connected"
	// StateDisconnected: the agent was there minutes ago, as during an update.
	StateDisconnected State = "disconnected"
	// StateUnreachable: the agent has been away for longer.
	StateUnreachable State = "unreachable"
	// StateTooOld: the agent is refused until somebody updates it.
	StateTooOld State = "tooOld"
	// The agent is refused until it gets a new bootstrap token.
	StateCertificateRevoked State = "certificateRevoked"
	StateCertificateExpired State = "certificateExpired"
)

const (
	// seenWithin is how old the last contact of a connection can be. Servers
	// write it much more often, unless they were killed.
	seenWithin = time.Minute
	// awayAfter is when an agent isn't expected to come back by itself.
	awayAfter = 15 * time.Minute
)

// State tells how the connection is.
func (c Cluster) State(now time.Time) State {
	if c.RegisteredAt == nil {
		return StateWaiting
	}
	if c.CertificateExpiresAt == nil {
		return StateCertificateRevoked
	}
	last := *c.RegisteredAt
	if c.LastSeenAt != nil {
		last = *c.LastSeenAt
		if c.ClosedAt == nil && now.Sub(last) < seenWithin {
			return StateConnected
		}
	}
	if !now.Before(*c.CertificateExpiresAt) {
		return StateCertificateExpired
	}
	for _, p := range c.Problems {
		if p.Code == ProblemAgentTooOld && !p.LastAt.Before(last) {
			return StateTooOld
		}
	}
	if now.Sub(last) < awayAfter {
		return StateDisconnected
	}
	return StateUnreachable
}

// ProblemCode is what went wrong.
type ProblemCode string

// Problems that somebody has to look at.
const (
	// ProblemTokenReused: a bootstrap token was used again with another key.
	ProblemTokenReused ProblemCode = "tokenReused"
	// ProblemOtherCluster: a token or certificate was used in another cluster.
	ProblemOtherCluster ProblemCode = "otherCluster"
	// ProblemClusterRegistered: the cluster has another name already.
	ProblemClusterRegistered ProblemCode = "clusterRegistered"
	// ProblemDuplicateAgents: several agents take the connection from each other.
	ProblemDuplicateAgents ProblemCode = "duplicateAgents"
	// ProblemAgentTooOld: the agent is older than the server supports.
	ProblemAgentTooOld ProblemCode = "agentTooOld"
	// ProblemControllerRunning: a controller in the cluster analyzes the
	// Tailorings, so the server doesn't.
	ProblemControllerRunning ProblemCode = "controllerRunning"
	// ProblemControllerUnknown: the agent can't tell whether there is one.
	ProblemControllerUnknown ProblemCode = "controllerUnknown"
	// ProblemMetrics: the usage of the cluster can't be read.
	ProblemMetrics ProblemCode = "metricsUnavailable"
	// ProblemDatabaseRestored: the database is older than what has happened.
	ProblemDatabaseRestored ProblemCode = "databaseRestored"
)

// Problem is something that went wrong with the agent of a cluster.
type Problem struct {
	Code ProblemCode `json:"code"`
	// Message has no secrets.
	Message string    `json:"message"`
	Count   int64     `json:"count"`
	FirstAt time.Time `json:"firstAt"`
	LastAt  time.Time `json:"lastAt"`
}

const (
	maxNameLength = 63
	// maxKnownNameLength is for names that are already in use.
	maxKnownNameLength = 253
)

// NameError says that a cluster can't have a name.
type NameError struct{ message string }

func (e *NameError) Error() string { return e.message }

func event(action audit.Action, cluster string, by actor.Actor, details map[string]any) audit.Event {
	return audit.Event{Actor: by, Action: action, Object: audit.Object{Type: audit.TypeCluster, Cluster: cluster, Name: cluster}, Details: details}
}

// checkName returns a *NameError for a name that no new cluster can have. It is in
// commands, branches, and the text of pull requests.
func checkName(ctx context.Context, tx pgx.Tx, name string) error {
	if len(name) <= maxNameLength && len(validation.IsDNS1123Subdomain(name)) == 0 {
		return nil
	}
	// Tailorings can name clusters as the metrics do, and --cluster-name takes
	// everything. Those clusters must be able to get an agent too.
	if name != "" && len(name) <= maxKnownNameLength && strings.TrimSpace(name) == name && !strings.ContainsFunc(name, unicode.IsControl) {
		known := false
		err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM clusters WHERE name = $1)", name).Scan(&known)
		if known || err != nil {
			return err
		}
	}
	return &NameError{fmt.Sprintf("the name of a new cluster has at most %d lower case letters, digits, '-' and '.', "+
		"and begins and ends with a letter or digit; if the metrics call the cluster something else, set that as its metrics label", maxNameLength)}
}

// Create makes a cluster known, so that an agent can register it. A cluster that
// only has history can be created too, and goes on with it.
func (s *Store) Create(ctx context.Context, name string, by actor.Actor) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		created, err := create(ctx, tx, name, by)
		if err == nil && !created {
			return ErrExists
		}
		return err
	})
}

// New is a cluster to add.
type New struct {
	Name string
	// Source is nil for MetricsAuto.
	Source *MetricsSource
	// Label is that of the cluster in the central metrics, or "" for its name.
	Label         string
	TokenLifetime time.Duration
}

// Add is Create, SetMetrics and CreateToken in one.
func (s *Store) Add(ctx context.Context, n New, by actor.Actor) (token string, expires time.Time, err error) {
	if err := checkLifetime(n.TokenLifetime); err != nil {
		return "", time.Time{}, err
	}
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		created, err := create(ctx, tx, n.Name, by)
		if err == nil && !created {
			err = ErrExists
		}
		if err == nil && (n.Source != nil || n.Label != "") {
			err = setMetrics(ctx, tx, n.Name, n.Source, &n.Label, by)
		}
		if err != nil {
			return err
		}
		id, err := lockCluster(ctx, tx, n.Name)
		if err != nil {
			return err
		}
		token, expires, err = createToken(ctx, tx, id, n.Name, by, false, n.TokenLifetime)
		return err
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expires, nil
}

func create(ctx context.Context, tx pgx.Tx, name string, by actor.Actor) (created bool, err error) {
	if err := checkName(ctx, tx, name); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO clusters (name) VALUES ($1) ON CONFLICT DO NOTHING", name); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, "INSERT INTO agents (cluster_id, created_by) SELECT id, $2 FROM clusters WHERE name = $1 ON CONFLICT DO NOTHING", name, by)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	return true, audit.Record(ctx, tx, event(audit.ClusterCreate, name, by, nil))
}

// problemsShown is how long a problem is shown after it was last seen. Agents
// that take the connection from each other are seen again within minutes. Those
// that last are removed when they are over.
const problemsShown = `CASE WHEN code = 'duplicateAgents' THEN interval '1 hour'
	WHEN code IN ('controllerRunning', 'controllerUnknown', 'metricsUnavailable', 'databaseRestored') THEN interval '100 years' ELSE interval '7 days' END`

// List returns the clusters in scope that have, or will have, an agent, by name.
func (s *Store) List(ctx context.Context, scope access.Scope) (list []Cluster, err error) {
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var (
			c                    Cluster
			collectors, problems []byte
		)
		err := rows.Scan(&c.Name, &c.UID, &c.RegisteredAt, &c.Transport, &c.Version, &c.KubernetesVersion, &c.Capabilities,
			&collectors, &c.ConnectedAt, &c.LastSeenAt, &c.ClosedAt, &c.SnapshotAt, &c.CertificateExpiresAt, &c.TokenExpiresAt, &c.Objects, &problems,
			&c.Metrics.Source, &c.Metrics.Label, &c.Metrics.CheckedAt, &c.Metrics.Error)
		if err != nil {
			return err
		}
		if !scope.Some(c.Name) {
			return nil
		}
		list = append(list, c)
		added := &list[len(list)-1]
		return errors.Join(json.Unmarshal(collectors, &added.Collectors), json.Unmarshal(problems, &added.Problems))
	}, `SELECT c.name, COALESCE(a.cluster_uid, ''), a.registered_at, a.transport, a.version, a.kubernetes_version, a.capabilities,
		a.collectors, a.connected_at, a.last_seen_at, a.closed_at, a.snapshot_at,
		(SELECT max(expires_at) FROM agent_certificates WHERE cluster_id = a.cluster_id AND revoked_at IS NULL),
		(SELECT max(expires_at) FROM agent_tokens WHERE cluster_id = a.cluster_id AND used_at IS NULL AND revoked_at IS NULL),
		(SELECT count(*) FROM cluster_objects WHERE cluster_id = a.cluster_id),
		(SELECT COALESCE(jsonb_agg(jsonb_build_object('code', code, 'message', message, 'count', count, 'firstAt', first_at, 'lastAt', last_at)
			ORDER BY last_at DESC), '[]') FROM agent_problems WHERE cluster_id = a.cluster_id AND last_at > now() - `+problemsShown+`),
		a.metrics_source, a.metrics_label, a.metrics_checked_at, a.metrics_error
		FROM agents a JOIN clusters c ON c.id = a.cluster_id ORDER BY c.name`)
	return list, err
}

// Revoke makes the certificates and tokens of a cluster useless at once. What
// the agent sent stays.
func (s *Store) Revoke(ctx context.Context, name string, by actor.Actor) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		id, err := lockCluster(ctx, tx, name)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE agent_tokens SET revoked_at = now() WHERE cluster_id = $1 AND revoked_at IS NULL AND used_at IS NULL", id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE agents SET revoked_at = now() WHERE cluster_id = $1", id); err != nil {
			return err
		}
		if err := revokeCertificates(ctx, tx, id, nil); err != nil {
			return err
		}
		return audit.Record(ctx, tx, event(audit.ClusterRevoke, name, by, nil))
	})
}

// Remove forgets the agent of a cluster and everything it sent. The history of
// the cluster stays.
func (s *Store) Remove(ctx context.Context, name string, by actor.Actor) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "DELETE FROM agents USING clusters c WHERE c.id = cluster_id AND c.name = $1", name)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrUnknown
		}
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, event(audit.ClusterRemove, name, by, nil))
	})
}

// lockCluster returns the id of a cluster and keeps others from changing its
// registration until the end of the transaction.
func lockCluster(ctx context.Context, tx pgx.Tx, name string) (id int64, err error) {
	err = tx.QueryRow(ctx, "SELECT a.cluster_id FROM agents a JOIN clusters c ON c.id = a.cluster_id WHERE c.name = $1 FOR UPDATE OF a", name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrUnknown
	}
	return id, err
}

// revokeCertificates revokes all certificates of a cluster but one.
func revokeCertificates(ctx context.Context, tx pgx.Tx, cluster int64, except []byte) error {
	_, err := tx.Exec(ctx, `UPDATE agent_certificates SET revoked_at = now()
		WHERE cluster_id = $1 AND revoked_at IS NULL AND fingerprint IS DISTINCT FROM $2`, cluster, except)
	return err
}

// addProblem records that something went wrong.
func addProblem(ctx context.Context, tx pgx.Tx, cluster int64, code ProblemCode, message string) error {
	_, err := tx.Exec(ctx, `INSERT INTO agent_problems (cluster_id, code, message) VALUES ($1, $2, $3)
		ON CONFLICT (cluster_id, code) DO UPDATE SET message = EXCLUDED.message, count = agent_problems.count + 1, last_at = now()`,
		cluster, code, message)
	return err
}
