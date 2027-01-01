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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
)

// ErrSuperseded means that the session is over because the agent has connected again.
var ErrSuperseded = errors.New("another agent of the cluster has connected")

// ErrRevoked means that the cluster has no valid certificate any more, or was removed.
var ErrRevoked = errors.New("the agent's certificate was revoked or has expired")

// SessionState is what became of a session.
type SessionState int

const (
	// SessionCurrent goes on.
	SessionCurrent SessionState = iota
	// SessionSuperseded ended because of a newer one.
	SessionSuperseded
	// SessionRevoked ended because the cluster has no valid certificate any more.
	SessionRevoked
)

// Refresh records that the agents of these sessions are connected, and tells
// which sessions are over.
func (s *Store) Refresh(ctx context.Context, sessions []Session) (map[Session]SessionState, error) {
	ids, numbers := make([]int64, len(sessions)), make([]int64, len(sessions))
	for i, session := range sessions {
		ids[i], numbers[i] = session.cluster, session.Number
	}
	// A row that is locked is being written by its session, so it is seen soon.
	_, err := s.db.Exec(ctx, `UPDATE agents SET last_seen_at = now() WHERE cluster_id IN (
		SELECT a.cluster_id FROM agents a JOIN unnest($1::bigint[], $2::bigint[]) AS s (id, number) ON a.cluster_id = s.id AND a.session = s.number
		WHERE a.closed_at IS NULL FOR NO KEY UPDATE OF a SKIP LOCKED)`, ids, numbers)
	if err != nil {
		return nil, err
	}
	// The clusters with a valid certificate, and their newest session.
	current := map[int64]int64{}
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var id, number int64
		err := rows.Scan(&id, &number)
		current[id] = number
		return err
	}, `SELECT cluster_id, session FROM agents a WHERE cluster_id = ANY ($1) AND EXISTS (SELECT FROM agent_certificates k
		WHERE k.cluster_id = a.cluster_id AND k.revoked_at IS NULL AND k.expires_at > now())`, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[Session]SessionState, len(sessions))
	for _, session := range sessions {
		switch number, valid := current[session.cluster]; {
		case !valid:
			out[session] = SessionRevoked
		case number != session.Number:
			out[session] = SessionSuperseded
		default:
			out[session] = SessionCurrent
		}
	}
	return out, nil
}

// Close records that a connection has ended.
func (s *Store) Close(ctx context.Context, session Session) error {
	_, err := s.db.Exec(ctx, "UPDATE agents SET closed_at = now(), last_seen_at = now() WHERE cluster_id = $1 AND session = $2 AND closed_at IS NULL",
		session.cluster, session.Number)
	return err
}

// inSession runs fn in a transaction, unless the session is over.
func (s *Store) inSession(ctx context.Context, session Session, fn func(pgx.Tx) error) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		// The lock keeps a newer session from starting before the commit.
		tag, err := tx.Exec(ctx, "SELECT FROM agents WHERE cluster_id = $1 AND session = $2 FOR NO KEY UPDATE", session.cluster, session.Number)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			newer := false
			err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM agents a JOIN agent_certificates k USING (cluster_id)
				WHERE a.cluster_id = $1 AND k.first_used_at IS NOT NULL)`, session.cluster).Scan(&newer)
			if err == nil && !newer {
				// The cluster was removed, and can already be waiting for its next agent.
				return ErrRevoked
			}
			return cmp.Or(err, ErrSuperseded)
		}
		// This has to be another statement: the one before can have waited for Revoke
		// and wouldn't see what that has changed in another table.
		var valid bool
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM agent_certificates
			WHERE cluster_id = $1 AND revoked_at IS NULL AND expires_at > now())`, session.cluster).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return ErrRevoked
		}
		return fn(tx)
	})
}

// InSession runs fn in a transaction with the ID of the cluster, unless the session is over.
func (s *Store) InSession(ctx context.Context, session Session, fn func(tx pgx.Tx, cluster int64) error) error {
	return s.inSession(ctx, session, func(tx pgx.Tx) error { return fn(tx, session.cluster) })
}

// Report is what an agent says about its cluster besides the objects.
type Report struct {
	// Collectors are what the agent reads and what it can't.
	Collectors []Collector
	// Controller is the namespace of a controller in the cluster, or empty.
	Controller string
	// ControllerUnknown is why the agent couldn't look for one, or empty.
	ControllerUnknown string
}

// SetReport keeps a report. It deletes the nodes and pods of a cluster whose agent
// doesn't collect them any more.
func (s *Store) SetReport(ctx context.Context, session Session, r Report) error {
	collectors := r.Collectors
	if collectors == nil {
		collectors = []Collector{}
	}
	data, err := json.Marshal(collectors)
	if err != nil {
		return err
	}
	return s.inSession(ctx, session, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "UPDATE agents SET collectors = $2 WHERE cluster_id = $1", session.cluster, string(data)); err != nil {
			return err
		}
		// Without a collector for nodes, collecting them is turned off, and what was
		// collected would only get older.
		if !slices.ContainsFunc(collectors, func(c Collector) bool { return c.Capability == agentlink.CapabilityNodes }) {
			if _, err := tx.Exec(ctx, "DELETE FROM node_snapshots WHERE cluster_id = $1", session.cluster); err != nil {
				return err
			}
		}
		running, unknown := "", ""
		if r.Controller != "" {
			running = "A controller runs in the cluster, in the namespace " + r.Controller +
				". The server doesn't analyze the cluster until it is gone."
		}
		if r.ControllerUnknown != "" {
			unknown = "The agent can't tell whether a controller runs in the cluster, which would analyze the same Tailorings as the server: " +
				r.ControllerUnknown
		}
		return errors.Join(setState(ctx, tx, session.cluster, ProblemControllerRunning, running),
			setState(ctx, tx, session.cluster, ProblemControllerUnknown, unknown))
	})
}

// setState records a problem that lasts, or that it is over when message is empty.
func setState(ctx context.Context, tx pgx.Tx, cluster int64, code ProblemCode, message string) error {
	if message == "" {
		_, err := tx.Exec(ctx, "DELETE FROM agent_problems WHERE cluster_id = $1 AND code = $2", cluster, code)
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO agent_problems (cluster_id, code, message) VALUES ($1, $2, $3)
		ON CONFLICT (cluster_id, code) DO UPDATE SET message = excluded.message, last_at = now()`, cluster, code, message)
	return err
}

// Object is an object of a cluster as its agent sent it.
type Object struct {
	agentlink.Key

	Version string
	Hash    []byte
	// Content is JSON.
	Content []byte
	Memory  []ContainerMemory
}

// ContainerMemory says what a container sets for the memory of its runtime.
type ContainerMemory struct {
	// Path is where the pod has the container.
	Path string `json:"path"`
	// Effective are the caps that count, and Variables those in environment
	// variables that only an operator reads.
	Effective []MemoryCap `json:"effective,omitempty"`
	Variables []MemoryCap `json:"variables,omitempty"`
	Warnings  []string    `json:"warnings,omitempty"`
}

// MemoryCap is a limit of a runtime.
type MemoryCap struct {
	Runtime string `json:"runtime"`
	Setting string `json:"setting"`
	Source  string `json:"source"`
	Bytes   int64  `json:"bytes"`
}

// MemoryOf returns what an agent sent.
func MemoryOf(list []*agentv1.ContainerMemory) []ContainerMemory {
	caps := func(list []*agentv1.MemoryCap) (out []MemoryCap) {
		for _, c := range list {
			out = append(out, MemoryCap{Runtime: c.GetRuntime(), Setting: c.GetSetting(), Source: c.GetSource(), Bytes: c.GetBytes()})
		}
		return out
	}
	out := make([]ContainerMemory, 0, len(list))
	for _, m := range list {
		out = append(out, ContainerMemory{
			Path: m.GetPath(), Effective: caps(m.GetEffective()), Variables: caps(m.GetVariables()), Warnings: m.GetWarnings(),
		})
	}
	return out
}

// Hashes returns the hashes of the objects of a session's cluster.
func (s *Store) Hashes(ctx context.Context, session Session) (map[agentlink.Key][]byte, error) {
	out := map[agentlink.Key][]byte{}
	err := s.db.Query(ctx, func(rows pgx.Rows) error {
		var (
			key  agentlink.Key
			hash []byte
		)
		err := rows.Scan(&key.Group, &key.Kind, &key.Namespace, &key.Name, &hash)
		out[key] = hash
		return err
	}, "SELECT api_group, kind, namespace, name, hash FROM cluster_objects WHERE cluster_id = $1", session.cluster)
	return out, err
}

// removeAtOnce is how many objects one statement removes.
const removeAtOnce = 5000

// Apply stores new and changed objects and removes others. No object can be there
// twice. complete says that the server now has everything there is.
func (s *Store) Apply(ctx context.Context, session Session, changed []Object, removed []agentlink.Key, complete bool) error {
	return s.inSession(ctx, session, func(tx pgx.Tx) error {
		if len(changed) > 0 {
			keys := newKeyColumns(len(changed))
			versions, contents, memories := make([]string, len(changed)), make([]string, len(changed)), make([]string, len(changed))
			hashes := make([][]byte, len(changed))
			for i := range changed {
				o := &changed[i]
				keys.add(o.Key)
				memory, err := json.Marshal(append([]ContainerMemory{}, o.Memory...))
				if err != nil {
					return err
				}
				versions[i], hashes[i], contents[i], memories[i] = o.Version, o.Hash, string(o.Content), string(memory)
			}
			_, err := tx.Exec(ctx, `INSERT INTO cluster_objects (cluster_id, api_group, kind, namespace, name, version, hash, content, memory)
				SELECT $1, o.* FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::bytea[], $8::jsonb[], $9::jsonb[]) o
				ON CONFLICT (cluster_id, api_group, kind, namespace, name) DO UPDATE SET version = EXCLUDED.version, hash = EXCLUDED.hash,
					content = EXCLUDED.content, memory = EXCLUDED.memory, updated_at = now()`,
				session.cluster, keys.groups, keys.kinds, keys.namespaces, keys.names, versions, hashes, contents, memories)
			if err != nil {
				return err
			}
		}
		for part := range slices.Chunk(removed, removeAtOnce) {
			keys := newKeyColumns(len(part))
			for _, k := range part {
				keys.add(k)
			}
			_, err := tx.Exec(ctx, `DELETE FROM cluster_objects o USING unnest($2::text[], $3::text[], $4::text[], $5::text[]) k (g, kind, ns, name)
				WHERE cluster_id = $1 AND o.api_group = k.g AND o.kind = k.kind AND o.namespace = k.ns AND o.name = k.name`,
				session.cluster, keys.groups, keys.kinds, keys.namespaces, keys.names)
			if err != nil {
				return err
			}
		}
		if !complete {
			return nil
		}
		_, err := tx.Exec(ctx, "UPDATE agents SET snapshot_at = now() WHERE cluster_id = $1", session.cluster)
		return err
	})
}

type keyColumns struct {
	groups, kinds, namespaces, names []string
}

func newKeyColumns(n int) *keyColumns {
	return &keyColumns{groups: make([]string, 0, n), kinds: make([]string, 0, n), namespaces: make([]string, 0, n), names: make([]string, 0, n)}
}

func (c *keyColumns) add(k agentlink.Key) {
	c.groups, c.kinds = append(c.groups, k.Group), append(c.kinds, k.Kind)
	c.namespaces, c.names = append(c.namespaces, k.Namespace), append(c.names, k.Name)
}
