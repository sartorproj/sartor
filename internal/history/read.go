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

package history

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
)

// Reader reads what a Recorder has saved.
type Reader struct{ db *database.DB }

// NewReader returns a reader.
func NewReader(db *database.DB) *Reader { return &Reader{db: db} }

// Filter selects workloads in Scope. Any other empty field selects all.
type Filter struct {
	Scope     access.Scope
	Namespace string
	Kind      string
	Name      string
	// Group and Component select only one value when they are not nil.
	Group, Component *string
}

// Matches tells whether f selects w.
func (f Filter) Matches(w Workload) bool {
	return f.Scope.Includes(w.Cluster, w.Namespace) &&
		(f.Namespace == "" || f.Namespace == w.Namespace) &&
		(f.Kind == "" || f.Kind == w.Kind) &&
		(f.Name == "" || f.Name == w.Name) &&
		(f.Group == nil || *f.Group == w.Group) &&
		(f.Component == nil || *f.Component == w.Component)
}

// conditions are those of a query, with their arguments.
type conditions struct {
	text []string
	args []any
}

// add adds a condition with one %s for each argument.
func (c *conditions) add(condition string, args ...any) {
	places := make([]any, len(args))
	for i, arg := range args {
		places[i] = c.argument(arg)
	}
	c.text = append(c.text, fmt.Sprintf(condition, places...))
}

// argument adds an argument and returns what stands for it.
func (c *conditions) argument(arg any) string {
	c.args = append(c.args, arg)
	return fmt.Sprintf("$%d", len(c.args))
}

func (c *conditions) String() string { return strings.Join(c.text, " AND ") }

func (f Filter) conditions() *conditions {
	c := &conditions{}
	c.text = append(c.text, f.Scope.SQL("c.name", "w.namespace", c.argument))
	for column, value := range map[string]string{"w.namespace": f.Namespace, "w.kind": f.Kind, "w.name": f.Name} {
		if value != "" {
			c.add(column+" = %s", value)
		}
	}
	for column, value := range map[string]*string{"api_group": f.Group, "component": f.Component} {
		if value != nil {
			c.add("w."+column+" = %s", *value)
		}
	}
	return c
}

const workloadColumns = "c.name, w.namespace, w.api_group, w.kind, w.name, w.component"

func workloadFields(w *Workload) []any {
	return []any{&w.Cluster, &w.Namespace, &w.Group, &w.Kind, &w.Name, &w.Component}
}

// Workloads returns the workloads with a history.
func (r *Reader) Workloads(ctx context.Context, f Filter) (workloads []Workload, err error) {
	where := f.conditions()
	err = r.db.Query(ctx, func(rows pgx.Rows) error {
		var w Workload
		if err := rows.Scan(workloadFields(&w)...); err != nil {
			return err
		}
		workloads = append(workloads, w)
		return nil
	}, "SELECT "+workloadColumns+" FROM workloads w JOIN clusters c ON c.id = w.cluster_id WHERE "+where.String(), where.args...)
	return workloads, err
}

// Points returns the points of one workload, oldest first, or none when it isn't in scope.
func (r *Reader) Points(ctx context.Context, scope access.Scope, w Workload) (points []Point, err error) {
	where := w.filter(scope).conditions()
	err = r.db.Query(ctx, func(rows pgx.Rows) error {
		var p Point
		var analyzedAt time.Time
		if err := rows.Scan(&analyzedAt, &p.Replicas, &p.PodSecondsPerDay, &p.CPURequestMilli, &p.MemoryRequestMiB); err != nil {
			return err
		}
		p.Time = metav1.NewTime(analyzedAt)
		points = append(points, p)
		return nil
	}, `SELECT p.analyzed_at, p.replicas, p.pod_seconds_per_day, p.cpu_request_milli, p.memory_request_mib
		FROM recommendation_points p JOIN workloads w ON w.id = p.workload_id JOIN clusters c ON c.id = w.cluster_id
		WHERE `+where.String()+" ORDER BY p.day", where.args...)
	return points, err
}

func (w Workload) filter(scope access.Scope) Filter {
	return Filter{
		Scope: scope.Narrow([]string{w.Cluster}, []string{w.Namespace}), Kind: w.Kind, Name: w.Name, Group: &w.Group, Component: &w.Component,
	}
}

// ChangeQuery selects pull requests.
type ChangeQuery struct {
	Filter
	// State is open, merged or closed, or "" for all.
	State string
	// ID is that of the only one, or "" for all.
	ID string
	// Phases are nil for all. PullRequests leaves out what has none yet, unless Phases
	// asks for that.
	Phases       []Phase
	PullRequests bool
	// Approval selects only changes without a pull request whose approval is in one of these
	// states. Nil is for all changes.
	Approval []string
	// IDs selects only the changes without a pull request that have one of these ids. Nil is for
	// all changes.
	IDs []string
	// Since and Before limit when the change was created. Before isn't included.
	Since, Before *time.Time
	// After is the last change of the page before.
	After *Position
	// Except has the ids of changes that are left out.
	Except []string
	Limit  int
}

// Selects tells whether q selects c, whatever Except has.
func (q *ChangeQuery) Selects(c *Change) bool {
	created := c.Record.CreatedAt.Time
	return q.Approval == nil && q.IDs == nil && (q.Since == nil || !created.Before(*q.Since)) && (q.Before == nil || created.Before(*q.Before)) &&
		q.Matches(c.Workload) && (q.State == "" || q.State == c.Record.State) && (q.ID == "" || q.ID == c.ID) &&
		(q.Phases == nil || slices.Contains(q.Phases, c.Phase())) && (q.After == nil || q.After.Before(*c))
}

// phaseOf is Change.Phase for a row of changes.
const phaseOf = `CASE WHEN h.record->'applied'->>'phase' IN ('Undoing', 'Undone') THEN 'undone' WHEN h.record->'applied'->>'phase' = 'Superseded' THEN 'superseded'
	WHEN h.record->'applied'->>'phase' = 'Failed' THEN 'failed' WHEN h.record->'applied' IS NOT NULL AND (h.state = 'open'
		OR h.state = 'merged' AND h.record->>'rolledOutAt' IS NULL AND COALESCE(h.record->'verification'->>'phase', '') NOT IN ('Verified', 'Regressed', 'Inconclusive')) THEN 'applying'
	WHEN h.state = 'closed' THEN CASE WHEN h.record->>'ignored' = 'true' THEN 'ignored' ELSE 'closed' END WHEN h.state <> 'merged' THEN 'opened'
	ELSE CASE h.record->'verification'->>'phase'
		WHEN 'Verified' THEN 'verified' WHEN 'Regressed' THEN 'regressed' WHEN 'Inconclusive' THEN 'inconclusive'
		ELSE CASE WHEN h.record->>'rolledOutAt' IS NULL THEN 'merged' ELSE 'rolledOut' END END END`

// Position is a place in the list of changes.
type Position struct {
	CreatedAt time.Time
	ID        string
}

// Before tells whether c comes later in the list than p.
func (p Position) Before(c Change) bool {
	created := c.Record.CreatedAt.Time
	return created.Before(p.CreatedAt) || created.Equal(p.CreatedAt) && c.ID > p.ID
}

// namedByServer selects the changes, as h, whose id is from a server.
const namedByServer = "h.record->>'id' = h.id"

// Recognize gives changes from the status of a controller the ids that a server has given
// them before.
func (r *Reader) Recognize(ctx context.Context, changes []Change) error {
	type pullRequest struct {
		cluster   string
		tailoring types.NamespacedName
		url       string
	}
	unknown := map[pullRequest]*Change{}
	var urls []string
	for i := range changes {
		if c := &changes[i]; c.Record.ID == "" && c.Record.PRUrl != "" {
			unknown[pullRequest{c.TailoringCluster, c.Tailoring, c.Record.PRUrl}] = c
			urls = append(urls, c.Record.PRUrl)
		}
	}
	if len(urls) == 0 {
		return nil
	}
	return r.db.Query(ctx, func(rows pgx.Rows) error {
		var key pullRequest
		var id string
		err := rows.Scan(&key.cluster, &key.tailoring.Namespace, &key.tailoring.Name, &key.url, &id)
		if c := unknown[key]; c != nil {
			c.ID, c.Record.ID = id, id
		}
		return err
	}, `SELECT h.tailoring_cluster, h.tailoring_namespace, h.tailoring_name, h.record->>'prUrl', h.id FROM changes h
		WHERE `+namedByServer+" AND h.record->>'prUrl' = ANY($1)", urls)
}

// where returns the conditions that count for every change, as h.
func (q *ChangeQuery) where() *conditions {
	where := q.conditions()
	if q.Approval != nil {
		where.add("EXISTS (SELECT FROM approvals a WHERE a.change_id = h.id AND a.state = ANY(%s) AND a.expires_at > now())", q.Approval)
	}
	if q.IDs != nil {
		where.add("h.id = ANY(%s)", q.IDs)
	}
	if q.ID != "" {
		where.add("h.id = %s", q.ID)
	}
	if q.Since != nil {
		where.add("h.created_at >= %s", *q.Since)
	}
	if q.Before != nil {
		where.add("h.created_at < %s", *q.Before)
	}
	if q.After != nil {
		where.add(`(h.created_at < %s OR h.created_at = %s AND h.id > %s)`, q.After.CreatedAt, q.After.CreatedAt, q.After.ID)
	}
	return where
}

// pullRequests returns the conditions for the table changes.
func (q *ChangeQuery) pullRequests() *conditions {
	where := q.where()
	if q.State != "" {
		where.add("h.state = %s", q.State)
	}
	if q.Phases != nil {
		where.add(phaseOf+" = ANY(%s)", q.Phases)
	}
	if len(q.Except) > 0 {
		where.add("h.id <> ALL(%s)", q.Except)
	}
	return where
}

const joinWorkloads = " h JOIN workloads w ON w.id = h.workload_id JOIN clusters c ON c.id = w.cluster_id WHERE "

// currentChange needs both conditions, because the index only has changes with former ids.
const currentChange = "SELECT id FROM changes WHERE record ? '" + formerIDs + "' AND record->'" + formerIDs + "' ? $1"

// Current returns the id of the change whose open pull request got the values of the change id, which
// isn't one of its own any more, or "". The caller has to check who may see it.
func (r *Reader) Current(ctx context.Context, id string) (current string, err error) {
	if !strings.HasPrefix(id, idPrefix) {
		return "", nil // Only those had another id before.
	}
	err = r.db.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&current) }, currentChange, id)
	return current, err
}

// Turn is when Sartor noticed that a pull request was closed without merging it, or
// that somebody opened it again.
type Turn struct {
	Time  time.Time
	Phase Phase
}

// Known tells which of these changes were ever opened or applied from here.
func (r *Reader) Known(ctx context.Context, ids []string) (map[string]bool, error) {
	known := map[string]bool{}
	err := r.db.Query(ctx, func(rows pgx.Rows) error {
		var id string
		err := rows.Scan(&id)
		known[id] = true
		return err
	}, "SELECT id FROM changes WHERE id = ANY($1) UNION ALL SELECT id FROM change_proposals WHERE id = ANY($1)", ids)
	return known, err
}

// Turns returns those of c, the oldest first. Its record doesn't have them.
func (r *Reader) Turns(ctx context.Context, c *Change) (turns []Turn, err error) {
	err = r.db.Query(ctx, func(rows pgx.Rows) error {
		var t Turn
		var action audit.Action
		if err := rows.Scan(&t.Time, &action); err != nil {
			return err
		}
		if t.Phase = Opened; action == audit.ChangeClosed {
			t.Phase = Closed
		}
		turns = append(turns, t)
		return nil
	}, `SELECT occurred_at, action FROM audit_events WHERE cluster = $1 AND occurred_at >= $2 AND action IN ($3, $4) AND object->>'id' = $5
		ORDER BY occurred_at, id`, c.Workload.Cluster, c.Record.CreatedAt.Time, audit.ChangeClosed, audit.ChangeReopened, c.ID)
	if last := len(turns) - 1; last >= 0 && turns[last].Phase == Closed && c.Phase() == Ignored {
		turns[last].Phase = Ignored
	}
	return turns, err
}

// CountChanges returns how many changes q selects in each phase, whatever After and
// Limit are.
func (r *Reader) CountChanges(ctx context.Context, q ChangeQuery) (map[Phase]int, error) {
	q.After = nil
	counts := map[Phase]int{}
	count := func(rows pgx.Rows) error {
		var phase Phase
		var n int
		err := rows.Scan(&phase, &n)
		if n > 0 {
			counts[phase] += n
		}
		return err
	}
	where := q.pullRequests()
	err := r.db.Query(ctx, count, "SELECT "+phaseOf+", count(*) FROM changes"+joinWorkloads+where.String()+" GROUP BY 1", where.args...)
	if err == nil && q.asks(Proposed) {
		where := q.where()
		err = r.db.Query(ctx, count, "SELECT 'proposed', count(*) FROM change_proposals"+joinWorkloads+where.String(), where.args...)
	}
	if err == nil && (q.asks(Withdrawn) || q.asks(Rejected)) {
		where := q.givenUp()
		err = r.db.Query(ctx, count, "SELECT CASE WHEN h.rejected THEN 'rejected' ELSE 'withdrawn' END, count(*) FROM withdrawn_changes"+joinWorkloads+
			where.String()+" GROUP BY 1", where.args...)
	}
	return counts, err
}

// Changes returns pull requests, and the changes that wait for one or were given up,
// the newest first.
func (r *Reader) Changes(ctx context.Context, q ChangeQuery) (changes []Change, err error) {
	if changes, err = r.proposals(ctx, q); err != nil {
		return nil, err
	}
	withdrawn, err := r.withdrawn(ctx, q)
	if err != nil {
		return nil, err
	}
	changes = append(changes, withdrawn...)
	where := q.pullRequests()
	err = r.db.Query(ctx, func(rows pgx.Rows) error {
		var change Change
		var record []byte
		fields := append(workloadFields(&change.Workload), &change.ID, &change.TailoringCluster, &change.Tailoring.Namespace, &change.Tailoring.Name, &record)
		if err := rows.Scan(fields...); err != nil {
			return err
		}
		var saved savedRecord
		err := json.Unmarshal(record, &saved)
		change.Record, change.Ignored = saved.ChangeRecord, saved.Ignored
		changes = append(changes, change)
		return err
	}, "SELECT "+workloadColumns+`, h.id, h.tailoring_cluster, h.tailoring_namespace, h.tailoring_name, h.record
		FROM changes`+joinWorkloads+where.String()+fmt.Sprintf(` ORDER BY h.created_at DESC, h.id LIMIT %d`, q.Limit), where.args...)
	slices.SortFunc(changes, CompareChanges)
	return changes[:min(len(changes), q.Limit)], err
}
