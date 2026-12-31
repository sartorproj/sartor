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

package clusterchanges

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/visible"
)

const (
	// Kept is how long changes are kept.
	Kept = 30 * 24 * time.Hour
	// quiet is after how long without a word from an agent nobody knows whether it
	// records. It says that it does every minute.
	quiet = 3 * time.Minute
)

// Query selects changes.
type Query struct {
	Scope visible.Scope
	// Clusters are those that were asked for, or nil for all.
	Clusters []string
	// Namespace, Kind and Name are those of the workload, and empty for all.
	Namespace, Kind, Name string
	// Group is nil for every one.
	Group *string
	Types []Kind
	// Since is included, and Before isn't.
	Since, Before time.Time
	After         *Position
	Limit         int
}

// List returns changes, the newest first.
func List(ctx context.Context, db database.Reader, q Query) ([]Change, error) {
	var args []any
	argument := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	// Those of nodes are in no namespace, so only who can see the whole cluster gets them.
	where := []string{q.Scope.SQL("c.name", "x.object_namespace", argument), "x.at >= " + argument(q.Since), "x.at < " + argument(q.Before)}
	equal := func(column, v string) {
		if v != "" {
			where = append(where, column+" = "+argument(v))
		}
	}
	if q.Clusters != nil {
		where = append(where, "c.name = ANY("+argument(q.Clusters)+"::text[])")
	}
	equal("x.object_namespace", q.Namespace)
	equal("x.workload_kind", q.Kind)
	equal("x.workload_name", q.Name)
	if q.Name != "" {
		where = append(where, "x.workload_name <> ''") // for the index
	}
	if q.Group != nil {
		where = append(where, "x.workload_group = "+argument(*q.Group))
	}
	if q.Types != nil {
		where = append(where, "x.kind = ANY("+argument(q.Types)+"::text[])")
	}
	if q.After != nil {
		where = append(where, "(x.at, x.id) < ("+argument(q.After.At)+", "+argument(q.After.ID)+")")
	}
	var out []Change
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var c Change
		var fields []byte
		err := rows.Scan(&c.ID, &c.ChangeID, &c.At, &c.Cluster, &c.Kind, &c.Object.Group, &c.Object.Kind, &c.Object.Namespace, &c.Object.Name,
			&c.Workload.Group, &c.Workload.Kind, &c.Workload.Name, &fields, &c.Reason, &c.Message, &c.Count, &c.Manager, &c.Revision, &c.Backfilled)
		if err != nil {
			return err
		}
		if c.Workload.Kind != "" {
			c.Workload.Namespace = c.Object.Namespace
		} else {
			c.Workload = agentlink.Key{}
		}
		out = append(out, c)
		return json.Unmarshal(fields, &out[len(out)-1].Fields)
	}, `SELECT x.id, x.change_id::text, x.at, c.name, x.kind, x.object_group, x.object_kind, x.object_namespace, x.object_name,
			x.workload_group, x.workload_kind, x.workload_name, x.fields, x.reason, x.message, x.count, x.manager, x.revision, x.backfilled
		FROM cluster_changes x JOIN clusters c ON c.id = x.cluster_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY x.at DESC, x.id DESC LIMIT `+argument(q.Limit), args...)
	return out, err
}

// Gap is a time in which something can have happened that isn't recorded.
type Gap struct {
	Cluster string
	// From is nil when it began before the time that was asked for.
	From *time.Time
	// To is nil when it goes on.
	To     *time.Time
	Reason Reason
	// Dropped is 0 for who can't see the whole cluster.
	Dropped int64
	// Kinds are those that can be missing, or empty for all.
	Kinds []Kind
}

// recorderState is what is known about the agent of a cluster.
type recorderState struct {
	registered, capable, known bool
	since, last                *time.Time
}

// Gaps returns the times in which something that q asks for isn't recorded, in the
// clusters of which its scope has a part. own is the cluster of the server.
func Gaps(ctx context.Context, db database.Reader, q Query, own string, now time.Time) ([]Gap, error) {
	clusters, since, before := q.Clusters, q.Since, q.Before
	names := slices.Clone(clusters)
	if clusters == nil {
		names = append(names, own)
	}
	states := map[string]recorderState{}
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var name string
		var s recorderState
		err := rows.Scan(&name, &s.registered, &s.capable, &s.known, &s.since, &s.last)
		if clusters == nil {
			names = append(names, name)
		}
		states[name] = s
		return err
	}, `SELECT c.name, coalesce(a.registered_at IS NOT NULL, false), coalesce($1 = ANY(a.capabilities), false), r.cluster_id IS NOT NULL, r.recording_since, r.last_batch_at
		FROM clusters c LEFT JOIN agents a ON a.cluster_id = c.id LEFT JOIN recorders r ON r.cluster_id = c.id
		WHERE $2::text[] IS NULL OR c.name = ANY($2)`, agentlink.CapabilityChanges, clusters)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	names = slices.DeleteFunc(slices.Compact(names), func(name string) bool { return !q.Scope.Some(name) })

	var out []Gap
	add := func(g Gap) {
		if !q.Scope.Includes(g.Cluster, "") {
			g.Dropped = 0 // They can be of other namespaces.
		}
		if g.From != nil && !g.From.After(since) {
			g.From = nil
		}
		if g.From != nil && !g.From.Before(before) || g.To != nil && !g.To.After(since) {
			return
		}
		out = append(out, g)
	}
	// away is why nobody knows whether an agent records, or empty when it was heard.
	away := func(s recorderState) Reason {
		switch {
		case s.since == nil || now.Sub(*s.last) <= quiet:
			return ""
		case !s.capable:
			return AgentTooOld
		}
		return AgentAway
	}
	err = db.Query(ctx, func(rows pgx.Rows) error {
		var g Gap
		err := rows.Scan(&g.Cluster, &g.From, &g.To, &g.Reason, &g.Dropped, &g.Kinds)
		if g.Reason == pending {
			s := states[g.Cluster]
			if g.Reason, g.To = away(s), s.last; g.Reason == "" {
				return err
			}
		}
		add(g)
		return err
	}, `SELECT c.name, g.from_at, g.to_at, g.reason, g.dropped, g.kinds FROM recorder_gaps g JOIN clusters c ON c.id = g.cluster_id
		WHERE c.name = ANY($1) AND g.from_at < $2 AND (g.to_at IS NULL OR g.to_at > $3)
			AND (g.kinds = '{}' OR $4::text[] IS NULL OR g.kinds && $4)`, names, before, since, q.Types)
	if err != nil {
		return nil, err
	}
	expired := now.Add(-Kept)
	for _, name := range names {
		s := states[name]
		switch {
		case !s.registered:
			add(Gap{Cluster: name, Reason: NoAgent})
			continue
		case !s.known && s.capable:
			add(Gap{Cluster: name, Reason: AgentAway})
			continue
		case !s.known:
			add(Gap{Cluster: name, Reason: AgentTooOld})
			continue
		}
		if reason := away(s); reason != "" {
			add(Gap{Cluster: name, From: s.last, Reason: reason})
		}
		if since.Before(expired) {
			add(Gap{Cluster: name, To: &expired, Reason: Expired})
		}
	}
	slices.SortFunc(out, func(a, b Gap) int {
		from := func(g Gap) time.Time {
			if g.From == nil {
				return since
			}
			return *g.From
		}
		return cmp.Or(from(a).Compare(from(b)), cmp.Compare(a.Cluster, b.Cluster), cmp.Compare(a.Reason, b.Reason), slices.Compare(a.Kinds, b.Kinds))
	})
	return out, nil
}
