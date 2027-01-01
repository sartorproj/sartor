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

// Package clusterchanges keeps what the agents record: what changed in their clusters, and
// when nobody was looking.
package clusterchanges

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
)

// Kind is what changed. They are the types of the API.
type Kind string

const (
	Rollout         Kind = "rollout"
	Spec            Kind = "spec"
	Config          Kind = "config"
	KubernetesEvent Kind = "kubernetesEvent"
	OOMPatch        Kind = "oomPatch"
	Node            Kind = "node"
)

var kinds = map[agentv1.ChangeKind]Kind{
	agentv1.ChangeKind_CHANGE_KIND_ROLLOUT: Rollout, agentv1.ChangeKind_CHANGE_KIND_SPEC: Spec,
	agentv1.ChangeKind_CHANGE_KIND_CONFIG: Config, agentv1.ChangeKind_CHANGE_KIND_KUBERNETES_EVENT: KubernetesEvent,
	agentv1.ChangeKind_CHANGE_KIND_OOM_PATCH: OOMPatch, agentv1.ChangeKind_CHANGE_KIND_NODE: Node,
}

// Reason says why there is a gap.
type Reason string

const (
	// Off: recording is turned off in the agent.
	Off     Reason = "off"
	NoAgent Reason = "noAgent"
	// AgentTooOld: the agent can't record.
	AgentTooOld Reason = "agentTooOld"
	// AgentAway: the agent didn't run, or can't be reached.
	AgentAway Reason = "agentAway"
	// BufferFull: the agent couldn't keep everything until the server was there again.
	BufferFull Reason = "bufferFull"
	// Refused: the database couldn't keep it.
	Refused Reason = "refused"
	// Expired: it was deleted because of its age or because there was too much.
	Expired Reason = "expired"
	// pending is no gap yet: the agent still had changes to send that are from then on. It
	// becomes AgentAway when they never come.
	pending Reason = "pending"
	// Agents say why they didn't see some kinds: Off, "watchFailed" or "forbidden".
)

// Field is a field that changed.
type Field struct {
	Path     string  `json:"path"`
	Before   *string `json:"before,omitempty"`
	After    *string `json:"after,omitempty"`
	Withheld bool    `json:"withheld,omitempty"`
}

// Change is something that changed in a cluster.
type Change struct {
	// Position is only set for one that was read.
	Position

	ChangeID string
	Cluster  string
	Kind     Kind
	Object   agentlink.Key
	// Workload has no kind when the change belongs to none, or that isn't known.
	Workload   agentlink.Key
	Fields     []Field
	Reason     string
	Message    string
	Count      int32
	Manager    string
	Revision   string
	Backfilled bool
}

// Position is the place of a change in a list, which begins with the newest.
type Position struct {
	At time.Time `json:"at"`
	ID int64     `json:"id"`
}

// Batch is what an agent sent at once.
type Batch struct {
	// Since is when the agent began to record, or nil if that is turned off.
	Since    *time.Time
	Changes  []Change
	Dropped  int64
	From, To time.Time
	// Refused are changes that the database can't keep.
	Refused []Change
	// Gaps are all that go on, and those that ended.
	Gaps     []Unwatched
	Received time.Time
}

// Unwatched is a time in which an agent didn't see changes of some kinds. From, Kinds and
// Reason stay the same while it goes on.
type Unwatched struct {
	From time.Time
	// To is nil while it goes on. When it is From, nothing was missed after all.
	To     *time.Time
	Kinds  []Kind
	Reason Reason
}

const (
	maxText   = 2048
	maxFields = 200
	maxGaps   = 200
	// maxAhead is how much later than the clock of the server a change can have happened.
	maxAhead = 5 * time.Minute
)

// BatchOf returns what is in a message. It leaves out what can't be used, because the
// agent would only send it again.
func BatchOf(m *agentv1.ChangeBatch, received time.Time) Batch {
	b := Batch{Received: received}
	if m.GetRecordingSince() == nil {
		return b
	}
	at := func(t *timestamppb.Timestamp) time.Time {
		if t == nil || t.CheckValid() != nil || t.AsTime().After(received.Add(maxAhead)) || t.AsTime().Year() < 2000 {
			return received
		}
		return t.AsTime().Truncate(time.Microsecond) // as PostgreSQL does
	}
	// These tell something again, so they aren't replaced by a time that is another one
	// for every batch, also when the clock of the agent is ahead.
	same := func(t *timestamppb.Timestamp) time.Time {
		if t.CheckValid() != nil || t.AsTime().Year() < 2000 {
			return time.Unix(0, 0)
		}
		return t.AsTime().Truncate(time.Microsecond)
	}
	since := same(m.GetRecordingSince())
	b.Since = &since
	for _, g := range m.GetGaps()[:min(len(m.GetGaps()), maxGaps)] {
		gap := Unwatched{From: same(g.GetFrom()), Reason: Reason(clean(g.GetReason()))}
		for _, k := range g.GetKinds() {
			if kind := kinds[k]; kind != "" {
				gap.Kinds = append(gap.Kinds, kind)
			}
		}
		if len(g.GetKinds()) == 0 {
			gap.Kinds = slices.Collect(maps.Values(kinds))
		}
		slices.Sort(gap.Kinds)
		if gap.Kinds = slices.Compact(gap.Kinds); len(gap.Kinds) == 0 {
			continue
		}
		if g.GetTo() != nil {
			to := same(g.GetTo())
			if to.Before(gap.From) {
				// The clock was set back. Nothing was missed only if they are the same.
				to = later(received, gap.From)
			}
			gap.To = &to
		}
		b.Gaps = append(b.Gaps, gap)
	}
	if m.GetDropped() > 0 {
		b.Dropped = int64(min(m.GetDropped(), 1<<62))
		b.From, b.To = at(m.GetDroppedFrom()), at(m.GetDroppedTo())
		if b.To.Before(b.From) {
			b.To = b.From
		}
		b.To = b.To.Add(time.Microsecond) // the last one was at that time
	}
	for _, c := range m.GetChanges() {
		id, err := uuid.Parse(c.GetId())
		kind := kinds[c.GetKind()]
		if err != nil || kind == "" || c.GetObject().GetKind() == "" || c.GetObject().GetName() == "" {
			continue
		}
		change := Change{
			Position: Position{At: at(c.GetAt())}, ChangeID: id.String(), Kind: kind, Object: keyOf(c.GetObject()), Workload: keyOf(c.GetWorkload()),
			Reason: clean(c.GetReason()), Message: clean(c.GetMessage()), Count: int32(min(max(c.GetCount(), 1), 1<<30)),
			Manager: clean(c.GetManager()), Revision: clean(c.GetRevision()), Backfilled: c.GetBackfilled(), Fields: []Field{},
		}
		for _, f := range c.GetFields()[:min(len(c.GetFields()), maxFields)] {
			field := Field{Path: clean(f.GetPath()), Withheld: f.GetValueWithheld()}
			if !field.Withheld {
				field.Before, field.After = cleanValue(f.Before), cleanValue(f.After)
			}
			change.Fields = append(change.Fields, field)
		}
		b.Changes = append(b.Changes, change)
	}
	return b
}

// later returns the end of a gap that isn't empty.
func later(end, start time.Time) time.Time {
	if end.After(start) {
		return end
	}
	return start.Add(time.Millisecond)
}

func keyOf(k *agentv1.ObjectKey) agentlink.Key {
	return agentlink.Key{Group: clean(k.GetGroup()), Kind: clean(k.GetKind()), Namespace: clean(k.GetNamespace()), Name: clean(k.GetName())}
}

// clean returns s without what PostgreSQL can't keep, and not longer than is allowed.
func clean(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
	if len(s) <= maxText {
		return s
	}
	end := maxText
	for !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func cleanValue(s *string) *string {
	if s == nil {
		return nil
	}
	v := clean(*s)
	return &v
}

// Save stores a batch of a cluster. Storing it twice does nothing.
func (b *Batch) Save(ctx context.Context, tx pgx.Tx, cluster int64) error {
	if err := b.saveRecorder(ctx, tx, cluster); err != nil {
		return err
	}
	if b.Dropped > 0 {
		_, err := tx.Exec(ctx, `INSERT INTO recorder_gaps (cluster_id, from_at, to_at, reason, dropped) SELECT $1, $2, $3, $4, $5
			WHERE NOT EXISTS (SELECT FROM recorder_gaps WHERE cluster_id = $1 AND from_at = $2 AND to_at = $3 AND reason = $4)`,
			cluster, b.From, b.To, BufferFull, b.Dropped)
		if err != nil {
			return err
		}
	}
	if err := b.saveRefused(ctx, tx, cluster); err != nil {
		return err
	}
	if len(b.Changes) == 0 {
		return nil
	}
	n := len(b.Changes)
	var (
		ids, kinds                       = make([]string, n), make([]string, n)
		groups, of, namespaces, names    = make([]string, n), make([]string, n), make([]string, n), make([]string, n)
		workloadGroups, workloads, named = make([]string, n), make([]string, n), make([]string, n)
		fields, reasons, messages        = make([]string, n), make([]string, n), make([]string, n)
		managers, revisions              = make([]string, n), make([]string, n)
		times                            = make([]time.Time, n)
		counts                           = make([]int32, n)
		backfilled                       = make([]bool, n)
	)
	for i := range b.Changes {
		c := &b.Changes[i]
		data, err := json.Marshal(c.Fields)
		if err != nil {
			return err
		}
		ids[i], kinds[i], times[i], counts[i], backfilled[i] = c.ChangeID, string(c.Kind), c.At, c.Count, c.Backfilled
		groups[i], of[i], namespaces[i], names[i] = c.Object.Group, c.Object.Kind, c.Object.Namespace, c.Object.Name
		workloadGroups[i], workloads[i], named[i] = c.Workload.Group, c.Workload.Kind, c.Workload.Name
		fields[i], reasons[i], messages[i], managers[i], revisions[i] = string(data), c.Reason, c.Message, c.Manager, c.Revision
	}
	_, err := tx.Exec(ctx, `INSERT INTO cluster_changes (cluster_id, change_id, at, kind, object_group, object_kind, object_namespace, object_name,
			workload_group, workload_kind, workload_name, fields, reason, message, count, manager, revision, backfilled)
		SELECT $1, c.* FROM unnest($2::uuid[], $3::timestamptz[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[],
			$9::text[], $10::text[], $11::text[], $12::jsonb[], $13::text[], $14::text[], $15::integer[], $16::text[], $17::text[], $18::boolean[]) c
		ON CONFLICT (cluster_id, change_id) DO NOTHING`,
		cluster, ids, times, kinds, groups, of, namespaces, names, workloadGroups, workloads, named, fields, reasons, messages, counts,
		managers, revisions, backfilled)
	return err
}

// saveRefused stores one gap for each kind of the changes that can't be kept.
func (b *Batch) saveRefused(ctx context.Context, tx pgx.Tx, cluster int64) error {
	type span struct {
		from, to time.Time
		n        int64
	}
	spans := map[Kind]span{}
	for i := range b.Refused {
		c := &b.Refused[i]
		s, ok := spans[c.Kind]
		if !ok || c.At.Before(s.from) {
			s.from = c.At
		}
		if end := c.At.Add(time.Microsecond); end.After(s.to) {
			s.to = end
		}
		s.n++
		spans[c.Kind] = s
	}
	for _, kind := range slices.Sorted(maps.Keys(spans)) {
		s := spans[kind]
		_, err := tx.Exec(ctx, `INSERT INTO recorder_gaps (cluster_id, from_at, to_at, kinds, reason, dropped) SELECT $1, $2, $3, $4, $5, $6
			WHERE NOT EXISTS (SELECT FROM recorder_gaps WHERE cluster_id = $1 AND from_at = $2 AND to_at = $3 AND kinds = $4 AND reason = $5)`,
			cluster, s.from, s.to, []Kind{kind}, Refused, s.n)
		if err != nil {
			return err
		}
	}
	return nil
}

// saveRecorder notes that the agent is recording, and when it wasn't before.
func (b *Batch) saveRecorder(ctx context.Context, tx pgx.Tx, cluster int64) error {
	var (
		since *time.Time
		last  time.Time
	)
	err := tx.QueryRow(ctx, "SELECT recording_since, last_batch_at FROM recorders WHERE cluster_id = $1 FOR UPDATE", cluster).Scan(&since, &last)
	first := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !first {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO recorders (cluster_id, recording_since, last_batch_at) VALUES ($1, $2, $3)
		ON CONFLICT (cluster_id) DO UPDATE SET recording_since = excluded.recording_since, last_batch_at = greatest(recorders.last_batch_at, excluded.last_batch_at)`,
		cluster, b.Since, b.Received)
	if err != nil {
		return err
	}
	same := since != nil && b.Since != nil && b.Since.Equal(*since)
	if err := b.saveGaps(ctx, tx, cluster, last, same); err != nil {
		return err
	}
	start := b.Since
	if start != nil && start.After(b.Received) {
		start = &b.Received
	}
	gap := func(from time.Time, to *time.Time, reason Reason) error {
		_, err := tx.Exec(ctx, "INSERT INTO recorder_gaps (cluster_id, from_at, to_at, reason) VALUES ($1, $2, $3, $4)", cluster, from, to, reason)
		return err
	}
	switch {
	case first:
		// Nothing was recorded before.
		return gap(time.Unix(0, 0), start, Off)
	case since == nil && b.Since != nil:
		_, err := tx.Exec(ctx, "UPDATE recorder_gaps SET to_at = greatest(from_at, $2) WHERE cluster_id = $1 AND to_at IS NULL AND kinds = '{}'", cluster, *start)
		return err
	case since != nil && b.Since == nil:
		return gap(last, nil, Off)
	case since != nil && !same && !start.Equal(last):
		// Another process. Its clock can be behind that of the server.
		from, to := last, *start
		if to.Before(from) {
			from, to = to, from
		}
		return gap(from, &to, AgentAway)
	}
	return nil
}

// long is how long a gap was, or 0 while it goes on.
func (g *Unwatched) long() time.Duration {
	if g.To == nil {
		return 0
	}
	return g.To.Sub(g.From)
}

// isAhead tells whether g is the stored one, but by a clock that is ahead. One that began
// in the future was stored with another time, so it is only known by how long it was. It is
// only matched while that time is still in the future and at most maxAhead after the stored
// one: a later one of the same length is a gap of its own, even if it looks the same.
func (g *Unwatched) isAhead(stored *Unwatched, received time.Time) bool {
	return g.long() > 0 && stored.long() == g.long() && g.From.After(stored.From) &&
		g.From.After(received) && g.From.Sub(stored.From) <= maxAhead
}

// placed returns g with times that aren't in the future. from is where it begins in the
// database, or nil when it isn't there.
func (g Unwatched) placed(from *time.Time, received time.Time) Unwatched {
	long, began, to := g.long(), g.From, received
	switch {
	case from != nil:
		g.From = *from
		if end := from.Add(long); end.Before(to) {
			to = end
		}
	case g.From.After(received):
		g.From = received
	}
	if long > 0 && began.After(g.From) {
		g.From, g.To = to.Add(-long), &to
	}
	if g.To != nil && (g.To.After(received) || !g.To.After(g.From)) {
		end := later(received, g.From)
		g.To = &end
	}
	return g
}

// stored is a gap in the database.
type stored struct {
	Unwatched
	row  int64
	told bool
}

// gapsWithKinds returns those that go on or ended after since.
func gapsWithKinds(ctx context.Context, tx pgx.Tx, cluster int64, since time.Time) (known []*stored, err error) {
	rows, err := tx.Query(ctx, "SELECT id, from_at, to_at, kinds, reason FROM recorder_gaps WHERE cluster_id = $1 AND kinds <> '{}' AND (to_at IS NULL OR to_at > $2)",
		cluster, since)
	if err != nil {
		return nil, err
	}
	var g stored
	_, err = pgx.ForEachRow(rows, []any{&g.row, &g.From, &g.To, &g.Kinds, &g.Reason}, func() error {
		one := g
		known = append(known, &one)
		return nil
	})
	return known, err
}

// saveGaps stores what the agent didn't see. Except for those that Job makes, only such gaps
// have kinds. last is when it was heard before, and same whether that was the same process.
func (b *Batch) saveGaps(ctx context.Context, tx pgx.Tx, cluster int64, last time.Time, same bool) error {
	// What was still to come is there now, or is said again.
	late := "DELETE FROM recorder_gaps WHERE cluster_id = $1 AND reason = $2"
	args := []any{cluster, pending}
	if !same {
		late, args = "UPDATE recorder_gaps SET reason = $3, to_at = greatest(from_at, $4) WHERE cluster_id = $1 AND reason = $2", append(args, AgentAway, last)
	}
	if _, err := tx.Exec(ctx, late, args...); err != nil {
		return err
	}
	known, err := gapsWithKinds(ctx, tx, cluster, b.Received.Add(-Kept))
	if err != nil {
		return err
	}
	find := func(g *Unwatched, is func(*stored) bool) *stored {
		for _, k := range known {
			if !k.told && k.Reason == g.Reason && slices.Equal(k.Kinds, g.Kinds) && is(k) {
				k.told = true
				return k
			}
		}
		return nil
	}
	of := make([]*stored, len(b.Gaps))
	for i := range b.Gaps {
		of[i] = find(&b.Gaps[i], func(k *stored) bool { return k.From.Equal(b.Gaps[i].From) })
	}
	for i := range b.Gaps {
		g, nothing := b.Gaps[i], b.Gaps[i].To != nil && b.Gaps[i].To.Equal(b.Gaps[i].From)
		if of[i] == nil && same {
			if find(&g, func(k *stored) bool { return g.isAhead(&k.Unwatched, b.Received) }) != nil {
				continue
			}
			of[i] = find(&g, func(k *stored) bool { return k.To == nil })
		}
		if of[i] != nil {
			g = g.placed(&of[i].From, b.Received)
		} else {
			g = g.placed(nil, b.Received)
		}
		switch {
		case nothing && of[i] != nil:
			_, err = tx.Exec(ctx, "DELETE FROM recorder_gaps WHERE id = $1", of[i].row)
		case nothing:
		case of[i] != nil:
			_, err = tx.Exec(ctx, "UPDATE recorder_gaps SET from_at = $2, to_at = $3 WHERE id = $1 AND (from_at, to_at) IS DISTINCT FROM ($2, $3)", of[i].row, g.From, g.To)
		default:
			_, err = tx.Exec(ctx, "INSERT INTO recorder_gaps (cluster_id, from_at, to_at, kinds, reason) VALUES ($1, $2, $3, $4, $5)",
				cluster, g.From, g.To, g.Kinds, g.Reason)
		}
		if err != nil {
			return err
		}
	}
	var ended []int64
	for _, k := range known {
		if k.To == nil && !k.told {
			ended = append(ended, k.row)
		}
	}
	if len(ended) == 0 {
		return nil
	}
	// They were those of another process.
	_, err = tx.Exec(ctx, "UPDATE recorder_gaps SET to_at = greatest(from_at, $2) WHERE id = ANY($1)", ended, last)
	return err
}

// KnownUntil returns when the last change of a cluster happened that is stored, or nil
// when there is none.
func KnownUntil(ctx context.Context, tx pgx.Tx, cluster int64) (at *time.Time, err error) {
	err = tx.QueryRow(ctx, "SELECT max(at) FROM cluster_changes WHERE cluster_id = $1", cluster).Scan(&at)
	return at, err
}
