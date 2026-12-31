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
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/nodes"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	checkKind = "consolidation"

	// checkWorkers is how many clusters a server checks at once.
	checkWorkers = 2
	// checkTime is how long the check of one cluster can take. What isn't checked by
	// then is reported as such.
	checkTime    = time.Minute
	checkTimeout = 3 * time.Minute
	// checkAgain is when a check is repeated that failed, and checkDaily when one
	// without anything new is.
	checkAgain = 10 * time.Minute
	checkDaily = 24 * time.Hour

	// unseenFor is how long nobody may have looked at a cluster without the blockers
	// starting over: they may have been gone in the meantime.
	unseenFor = 2 * time.Hour
	// keepResolved is how long blockers are listed that are gone.
	keepResolved = 30 * 24 * time.Hour
)

// checks doesn't need the agents, because the nodes and pods are in the database.
func (f *Fleet) checks() jobs.Pool {
	return jobs.Pool{
		Kind:    jobs.Kind{Name: checkKind, Every: checkDaily, Timeout: checkTimeout, Run: f.runCheck},
		Workers: checkWorkers, PerCluster: 1, Clusters: f.withNodes,
	}
}

func (f *Fleet) withNodes(ctx context.Context) (ids []int64, err error) {
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var id int64
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, "SELECT cluster_id FROM node_snapshots")
	return ids, err
}

// syncConsolidations makes sure that there is one job for each cluster whose nodes
// are collected, which is due when there are new ones or the prices change. Otherwise
// the clusters would have amounts with old and new prices.
func (f *Fleet) syncConsolidations(ctx context.Context) error {
	prices, err := f.pricesVersion(ctx)
	if err != nil {
		return err
	}
	_, err = f.DB.Exec(ctx, `WITH wanted AS (
			SELECT cluster_id AS id, extract(epoch FROM received_at)::text || ' ' || $2 AS version FROM node_snapshots
		), gone AS (
			DELETE FROM jobs WHERE id IN (SELECT id FROM jobs j
				WHERE j.kind = $1 AND NOT EXISTS (SELECT FROM wanted w WHERE w.id = j.cluster_id) FOR UPDATE SKIP LOCKED)
		)
		INSERT INTO jobs (kind, key, cluster_id, version) SELECT $1, w.id::text, w.id, w.version FROM wanted w
		WHERE NOT EXISTS (SELECT FROM jobs j WHERE j.kind = $1 AND j.key = w.id::text AND j.version = w.version)
		ON CONFLICT (kind, key) DO UPDATE SET version = excluded.version, run_at = now() WHERE jobs.version <> excluded.version`, checkKind, prices)
	return err
}

// pricesVersion changes with what the Atelier says about prices. It leaves out those
// that OpenCost answers with, because each server could have others.
func (f *Fleet) pricesVersion(ctx context.Context) (string, error) {
	if f.NodePrices == nil {
		return "", nil
	}
	atelier, err := f.ownAtelier(ctx)
	if err != nil || atelier == nil {
		return "", err
	}
	data, err := json.Marshal([]any{atelier.Spec.Pricing, atelier.Spec.OpenCost})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8]), nil
}

// ownAtelier returns nil when there is none.
func (f *Fleet) ownAtelier(ctx context.Context) (*autoscalingv1alpha1.Atelier, error) {
	atelier, err := f.Own.Atelier(ctx)
	if errors.Is(err, store.ErrNoAtelier) {
		return nil, nil
	}
	return atelier, err
}

// runCheck checks one cluster. When it fails, the last report stays.
func (f *Fleet) runCheck(ctx context.Context, lease *jobs.Lease) error {
	id, err := strconv.ParseInt(lease.Key, 10, 64)
	if err != nil {
		return fmt.Errorf("the job %q isn't for a cluster: %w", lease.Key, err)
	}
	c := &check{fleet: f, cluster: id}
	if found, err := c.read(ctx); err != nil || !found {
		return err
	}
	log := f.Log.WithValues("cluster", c.name)
	facts, err := nodes.Decode(c.data)
	if err != nil {
		log.Error(err, "The nodes can't be read")
		lease.RunAgainIn(checkAgain)
		return lease.InTx(ctx, func(tx pgx.Tx) error {
			return c.inPlace(ctx, tx, func() error {
				_, err := tx.Exec(ctx, `INSERT INTO consolidation_reports (cluster_id, error, failed_at) VALUES ($1, $2, now())
					ON CONFLICT (cluster_id) DO UPDATE SET error = excluded.error, failed_at = excluded.failed_at,
						revision = consolidation_reports.revision + 1`, id, asText("The nodes that the agent sent can't be read: "+err.Error()))
				return err
			})
		})
	}
	prices, err := f.nodePrices(ctx)
	if err != nil {
		return err
	}
	limited, cancel := context.WithTimeout(ctx, checkTime)
	defer cancel()
	start := time.Now()
	result := consolidation.Assess(limited, facts, consolidation.Options{
		Cluster: c.name, CollectedAt: c.collectedAt, Since: c.since(), Prices: prices,
	})
	if ctx.Err() != nil {
		return ctx.Err() // The server stops, so it isn't the cluster that takes so long.
	}
	log.V(1).Info("nodes checked", "duration", time.Since(start).Round(time.Millisecond), "nodes", result.Report.Totals.Nodes,
		"blocked", result.Report.Totals.Blocked, "removable", result.Report.Totals.Removable.Nodes)
	report, err := pack(result)
	if err != nil {
		return err
	}
	return lease.InTx(ctx, func(tx pgx.Tx) error {
		return c.inPlace(ctx, tx, func() error { return c.save(ctx, tx, result.Report, report, len(facts.GetMissing()) == 0) })
	})
}

func (f *Fleet) nodePrices(ctx context.Context) (consolidation.Prices, error) {
	if f.NodePrices == nil {
		return consolidation.Prices{}, nil
	}
	atelier, err := f.ownAtelier(ctx)
	if err != nil {
		return consolidation.Prices{}, err
	}
	return f.NodePrices(ctx, atelier), nil
}

// check is the check of one cluster.
type check struct {
	fleet   *Fleet
	cluster int64
	name    string

	collectedAt time.Time
	data        []byte
	// known are the blockers that were there before.
	known map[string]seen
}

type seen struct{ first, last time.Time }

func (c *check) read(ctx context.Context) (found bool, err error) {
	err = c.fleet.DB.Query(ctx, func(rows pgx.Rows) error {
		found = true
		return rows.Scan(&c.name, &c.collectedAt, &c.data)
	}, "SELECT c.name, n.collected_at, n.facts FROM node_snapshots n JOIN clusters c ON c.id = n.cluster_id WHERE n.cluster_id = $1", c.cluster)
	if err != nil || !found {
		return false, err
	}
	c.collectedAt = c.collectedAt.UTC()
	c.known = map[string]seen{}
	err = c.fleet.DB.Query(ctx, func(rows pgx.Rows) error {
		var id string
		var s seen
		err := rows.Scan(&id, &s.first, &s.last)
		c.known[id] = s
		return err
	}, "SELECT id, first_seen, last_seen FROM consolidation_blockers WHERE cluster_id = $1 AND resolved_at IS NULL", c.cluster)
	return true, err
}

func (c *check) outdated(s seen) bool { return c.collectedAt.Sub(s.last) > unseenFor }

func (c *check) since() map[string]time.Time {
	out := make(map[string]time.Time, len(c.known))
	for id, s := range c.known {
		if !c.outdated(s) {
			out[id] = s.first.UTC()
		}
	}
	return out
}

// inPlace runs fn unless the nodes were deleted in the meantime.
func (c *check) inPlace(ctx context.Context, tx pgx.Tx, fn func() error) error {
	tag, err := tx.Exec(ctx, "SELECT FROM node_snapshots WHERE cluster_id = $1 FOR KEY SHARE", c.cluster)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return fn()
}

// save keeps the report and what became of the blockers. Unless all kinds could be
// read, a blocker that isn't in the report can still be there.
func (c *check) save(ctx context.Context, tx pgx.Tx, r *consolidation.Report, packed []byte, complete bool) error {
	gone := make(map[string]bool, len(c.known))
	for id := range c.known {
		gone[id] = true
	}
	ids, first := make([]string, 0, len(r.Blockers)), make([]time.Time, 0, len(r.Blockers))
	for _, b := range r.Blockers {
		ids, first = append(ids, b.ID), append(first, b.Since)
		delete(gone, b.ID)
	}
	for id := range gone {
		if !complete && !c.outdated(c.known[id]) {
			delete(gone, id)
		}
	}
	contents, err := c.contents(ctx, tx, gone)
	if err != nil {
		return err
	}
	for id := range gone {
		content := contents[id]
		if content == nil || !complete {
			_, err = tx.Exec(ctx, "DELETE FROM consolidation_blockers WHERE cluster_id = $1 AND id = $2", c.cluster, id)
		} else {
			_, err = tx.Exec(ctx, "UPDATE consolidation_blockers SET resolved_at = $3, content = $4 WHERE cluster_id = $1 AND id = $2",
				c.cluster, id, c.collectedAt, content)
		}
		if err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO consolidation_blockers (cluster_id, id, first_seen, last_seen)
		SELECT $1, id, first, $4 FROM unnest($2::text[], $3::timestamptz[]) AS b (id, first)
		ON CONFLICT (cluster_id, id) DO UPDATE SET first_seen = excluded.first_seen, last_seen = excluded.last_seen, resolved_at = NULL, content = NULL`,
		c.cluster, ids, first, c.collectedAt)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "DELETE FROM consolidation_blockers WHERE cluster_id = $1 AND resolved_at < now() - $2::interval", c.cluster, keepResolved)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO consolidation_reports (cluster_id, collected_at, report) VALUES ($1, $2, $3)
		ON CONFLICT (cluster_id) DO UPDATE SET collected_at = excluded.collected_at, report = excluded.report, error = '', failed_at = NULL,
			revision = consolidation_reports.revision + 1`, c.cluster, c.collectedAt, packed)
	return err
}

// Found is a blocker with all of its workloads.
type Found struct {
	Blocker   consolidation.Blocker  `json:"blocker"`
	Workloads []consolidation.Object `json:"workloads,omitempty"`
}

// contents returns what the last report said about blockers that are gone. Those that
// go by themselves aren't worth keeping, such as the ones of each run of a job.
func (c *check) contents(ctx context.Context, tx pgx.Tx, gone map[string]bool) (map[string][]byte, error) {
	if len(gone) == 0 {
		return nil, nil
	}
	var packed []byte
	err := tx.QueryRow(ctx, "SELECT report FROM consolidation_reports WHERE cluster_id = $1", c.cluster).Scan(&packed)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && packed == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	last, err := unpack(packed)
	if err != nil {
		c.fleet.Log.Error(err, "The last report can't be read, so the blockers in it aren't listed as resolved", "cluster", c.name)
		return nil, nil
	}
	out := map[string][]byte{}
	for _, b := range last.Report.Blockers {
		if !gone[b.ID] || b.Effect == consolidation.Temporary || b.Reason == consolidation.ReasonJob {
			continue
		}
		if out[b.ID], err = json.Marshal(Found{b, last.Workloads[b.ID]}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func pack(r *consolidation.Result) ([]byte, error) {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	err := errors.Join(json.NewEncoder(w).Encode(r), w.Close())
	return b.Bytes(), err
}

func unpack(data []byte) (*consolidation.Result, error) {
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	out := &consolidation.Result{}
	if err := json.NewDecoder(r).Decode(out); err != nil {
		return nil, err
	}
	if out.Report == nil {
		return nil, errors.New("it is empty")
	}
	return out, nil
}

// ConsolidationState says whether the nodes of a cluster are checked.
type ConsolidationState string

// The states.
const (
	ConsolidationReady        ConsolidationState = "ready"
	ConsolidationPending      ConsolidationState = "pending"
	ConsolidationOff          ConsolidationState = "off"
	ConsolidationNoPermission ConsolidationState = "noPermission"
	ConsolidationFailed       ConsolidationState = "failed"
	ConsolidationDisconnected ConsolidationState = "disconnected"
	ConsolidationNoAgent      ConsolidationState = "noAgent"
)

// Consolidation is what is known about the nodes of a cluster with an agent.
type Consolidation struct {
	Cluster string
	State   ConsolidationState
	// Message says what to do. It is empty when State is ready.
	Message string
	// Result is the last one, or nil. It can be there in any state.
	*consolidation.Result
}

// consolidations keeps the reports, because decoding them takes long.
type consolidations struct {
	mu   sync.Mutex
	last map[string]checked
}

type checked struct {
	revision int64
	err      string
	result   *consolidation.Result
}

// Consolidations returns what is known about the nodes of each cluster with an agent that is
// in scope as a whole, by name. Nobody may change the reports.
func (f *Fleet) Consolidations(ctx context.Context, scope access.Scope) ([]Consolidation, error) {
	list, err := f.Clusters.List(ctx, scope)
	if err != nil {
		return nil, err
	}
	reports, err := f.consolidationReports(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Consolidation, 0, len(list))
	for _, c := range list {
		if !scope.Includes(c.Name, "") {
			continue
		}
		r := reports[c.Name]
		item := Consolidation{Cluster: c.Name, Result: r.result}
		item.State, item.Message = consolidationState(c, r, f.Now())
		out = append(out, item)
	}
	return out, nil
}

func (f *Fleet) consolidationReports(ctx context.Context) (map[string]checked, error) {
	c := &f.consolidations
	c.mu.Lock()
	defer c.mu.Unlock()
	current := map[string]checked{}
	var changed []string
	err := f.DB.Query(ctx, func(rows pgx.Rows) error {
		var name string
		var r checked
		if err := rows.Scan(&name, &r.revision, &r.err); err != nil {
			return err
		}
		if last, ok := c.last[name]; ok && last.revision == r.revision {
			r = last
		} else {
			changed = append(changed, name)
		}
		current[name] = r
		return nil
	}, "SELECT c.name, r.revision, r.error FROM consolidation_reports r JOIN clusters c ON c.id = r.cluster_id")
	if err != nil {
		return nil, err
	}
	for _, name := range changed {
		delete(current, name) // It can be gone by now.
		err := f.DB.Query(ctx, func(rows pgx.Rows) error {
			var r checked
			var packed []byte
			if err := rows.Scan(&r.revision, &r.err, &packed); err != nil {
				return err
			}
			if packed != nil {
				result, err := unpack(packed)
				if err != nil {
					return fmt.Errorf("the report on the nodes of %s: %w", name, err)
				}
				r.result = result
			}
			current[name] = r
			return nil
		}, "SELECT r.revision, r.error, r.report FROM consolidation_reports r JOIN clusters c ON c.id = r.cluster_id WHERE c.name = $1", name)
		if err != nil {
			return nil, err
		}
	}
	c.last = current
	return current, nil
}

const (
	// lastWithoutNodes is the last release whose agent can't collect nodes.
	lastWithoutNodes = "0.3.0"

	turnOnNodes = "Start the agent with --collect-nodes. With the Helm chart, set agent.collectNodes.enabled=true in the release " +
		"that runs the agent of this cluster."
)

func consolidationState(c clusters.Cluster, r checked, now time.Time) (ConsolidationState, string) {
	state := c.State(now)
	if state == clusters.StateWaiting {
		return ConsolidationNoAgent, "Its agent has never connected."
	}
	if !slices.Contains(c.Capabilities, agentlink.CapabilityNodes) && c.ConnectedAt != nil {
		return ConsolidationOff, fmt.Sprintf("The agent of this cluster%s is too old to collect nodes and pods. It needs a version later than %s. %s",
			inBrackets(c.Version), lastWithoutNodes, "After the update: "+strings.ToLower(turnOnNodes[:1])+turnOnNodes[1:])
	}
	var known, denied []string
	broken := ""
	for _, k := range c.Collectors {
		if k.Capability != agentlink.CapabilityNodes {
			continue
		}
		known = append(known, k.Kind)
		// Without the others there is still a report, which says what is missing.
		if k.Kind != "Pod" && k.Kind != "Node" {
			continue
		}
		switch k.State {
		case clusters.CollectorForbidden:
			denied = append(denied, strings.ToLower(k.Kind)+"s")
		case clusters.CollectorFailed:
			broken = k.Message
		}
	}
	if len(known) == 0 && len(c.Collectors) > 0 {
		return ConsolidationOff, "The agent of this cluster doesn't collect nodes and pods, because that is off by default. " + turnOnNodes
	}
	switch state {
	case clusters.StateConnected:
	case clusters.StateTooOld:
		return ConsolidationDisconnected, "The server refuses the agent of this cluster, because it is too old. Update it."
	case clusters.StateCertificateRevoked, clusters.StateCertificateExpired:
		return ConsolidationDisconnected, "The agent of this cluster has no valid certificate any more. It needs a new bootstrap token."
	default:
		message := "The agent of this cluster isn't connected."
		if c.LastSeenAt != nil {
			message = fmt.Sprintf("The agent of this cluster isn't connected. It was last seen on %s.", c.LastSeenAt.UTC().Format("2006-01-02 at 15:04 UTC"))
		}
		return ConsolidationDisconnected, message
	}
	switch {
	case len(denied) > 0:
		return ConsolidationNoPermission, fmt.Sprintf("The agent has no permission to list %s in the whole cluster. Give its ServiceAccount the ClusterRole "+
			"in config/agent/nodes_role.yaml. The Helm chart creates it with agent.collectNodes.enabled=true.", strings.Join(denied, " and "))
	case broken != "":
		return ConsolidationFailed, "The agent couldn't read the nodes and pods: " + broken
	case r.err != "":
		return ConsolidationFailed, r.err
	case r.result == nil:
		return ConsolidationPending, "The agent hasn't sent nodes and pods yet, or they are being checked. That takes some minutes after it has connected."
	}
	return ConsolidationReady, ""
}

func inBrackets(version string) string {
	if version == "" {
		return ""
	}
	return " (" + version + ")"
}

// Resolved returns the blockers that are gone in the clusters that are in scope as a whole.
func (f *Fleet) Resolved(ctx context.Context, scope access.Scope) (list []Found, err error) {
	args := []any{keepResolved}
	where := scope.SQL("c.name", "''", func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	})
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var found Found
		var content []byte
		var at time.Time
		if err := rows.Scan(&content, &at); err != nil {
			return err
		}
		if err := json.Unmarshal(content, &found); err != nil {
			return err
		}
		at = at.UTC()
		found.Blocker.ResolvedAt = &at
		list = append(list, found)
		return nil
	}, `SELECT b.content, b.resolved_at FROM consolidation_blockers b JOIN clusters c ON c.id = b.cluster_id
		WHERE b.resolved_at > now() - $1::interval AND `+where, args...)
	return list, err
}
