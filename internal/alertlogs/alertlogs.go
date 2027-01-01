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

// Package alertlogs reads the logs around the start of an alert through the agent of its
// cluster, and what that can't read from services for logs. It keeps them for a short time.
// They can have secrets in them that nothing recognizes, so they never go into errors,
// messages or the log of the server.
package alertlogs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/seal"
	"github.com/sartorproj/sartor/internal/visible"
)

// Kept is how long logs are stored.
const Kept = 7 * 24 * time.Hour

const (
	// before and after say which time around the start of an alert is read.
	before = 20 * time.Minute
	after  = 10 * time.Minute
	// latest is how long after the start logs are still looked for.
	latest = 6 * time.Hour
	// liveTime is how long somebody waits for logs that aren't stored.
	liveTime = 9 * time.Second
)

// sourceAgent is the source of everything that an agent read. Otherwise it is the id of an
// integration.
const sourceAgent = "agent"

// ErrNotFound means that there is no such alert among those that can be seen.
var ErrNotFound = errors.New("there is no such alert")

// Status says whether there are logs. The values are those of the API.
type Status string

const (
	Pending      Status = "pending"
	Ready        Status = "ready"
	Partial      Status = "partial"
	Off          Status = "off"
	NotAllowed   Status = "notAllowed"
	NotRecorded  Status = "notRecorded"
	NotSupported Status = "notSupported"
	AgentTooOld  Status = "agentTooOld"
	Gone         Status = "gone"
	Unavailable  Status = "unavailable"
	NoWorkload   Status = "noWorkload"
)

// Agents reads logs in other clusters.
type Agents interface {
	// Connected returns the clusters whose agents are connected to this server.
	Connected(capability string) []string
	PodLogs(ctx context.Context, cluster string, background bool, q *agentv1.PodLogsQuery) (*agentv1.PodLogs, error)
}

// Options are what a Store needs.
type Options struct {
	DB *database.DB
	// Sealer encrypts the logs. Without a key, nothing is stored.
	Sealer *seal.Sealer
	// Agents is nil when none can connect.
	Agents Agents
	// Integrations has the services that are asked for what agents can't read. It can be nil.
	Integrations *integration.Set
	Log          logr.Logger
}

// Store has the logs of alerts.
type Store struct {
	Options

	clusters *clusters.Store
	now      func() time.Time
	lives    lives
}

// New returns a store.
func New(o Options) *Store {
	return &Store{Options: o, clusters: clusters.NewStore(o.DB), now: time.Now}
}

// Alert is what callers need to know of an alert to decide who may read its logs.
type Alert struct {
	ID, Cluster, Namespace, Group, Kind, Name string

	unmatched  string
	firing     bool
	generation int
	// began is when it fired the first time in this generation.
	began time.Time
	// started is when the newest of its signals began.
	started time.Time
	labels  []map[string]string

	clusterID int64
	// agent is whether the cluster has one, and capable whether that can read logs.
	agent, seen, capable, connected bool
	// lost is true when the agent has been away for so long that nobody waits for it.
	lost bool
}

// Logs are those of an alert.
type Logs struct {
	Status Status
	// Message says what is missing and why. It never has text of a log.
	Message string
	Items   []Item

	outside outside
}

// Item is what was read of a container.
type Item struct {
	Pod, Container string
	// Previous is true for the container before the last restart.
	Previous  bool
	Source    string
	Lines     []Line
	Truncated bool
	Redacted  int
	// BeforeStart is true when there was too much in the log to read up to the start of
	// the alert. All lines are then from before it.
	BeforeStart bool
	ReadAt      time.Time
	// ExpiresAt is zero for logs that aren't stored.
	ExpiresAt time.Time
}

// Line is a line of a log.
type Line struct {
	Time *time.Time `json:"time,omitempty"`
	Text string     `json:"text"`
}

// Summary says whether there are logs, without anything that is in them.
type Summary struct {
	Status  Status
	Message string
	// Lines is how many there are. ReadAt and ExpiresAt are zero when nothing is stored.
	Lines             int
	ReadAt, ExpiresAt time.Time
}

// Find returns an alert that can be seen.
func (s *Store) Find(ctx context.Context, scope visible.Scope, id string) (Alert, error) {
	args := []any{id, agentlink.CapabilityPodLogs}
	where := scope.SQL("coalesce(c.name, '')", "a.namespace", func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	})
	var a Alert
	found := false
	err := s.DB.Query(ctx, func(rows pgx.Rows) error {
		found = true
		var labels []byte
		if err := rows.Scan(&a.ID, &a.Cluster, &a.Namespace, &a.Group, &a.Kind, &a.Name, &a.unmatched, &a.firing, &a.generation, &a.began,
			&a.started, &labels, &a.clusterID, &a.agent, &a.seen, &a.capable, &a.connected, &a.lost); err != nil {
			return err
		}
		return json.Unmarshal(labels, &a.labels)
	}, `SELECT a.id, coalesce(c.name, ''), a.namespace, a.api_group, a.kind, a.name, a.unmatched, a.ended_at IS NULL, a.generation, `+beganSQL+`,
			`+startedSQL+`,
			(SELECT coalesce(jsonb_agg(labels ORDER BY starts_at DESC NULLS LAST, fingerprint), '[]') FROM alert_signals WHERE alert_id = a.id AND state = 'firing'),
			coalesce(a.cluster_id, 0), g.cluster_id IS NOT NULL, g.last_seen_at IS NOT NULL, coalesce($2 = ANY(g.capabilities), false),
			coalesce(g.closed_at IS NULL AND g.last_seen_at > now() - interval '1 minute', false), `+lostSQL+`
		FROM alerts a LEFT JOIN clusters c ON c.id = a.cluster_id LEFT JOIN agents g ON g.cluster_id = a.cluster_id
		WHERE a.id = $1 AND `+where, args...)
	if err == nil && !found {
		err = ErrNotFound
	}
	return a, err
}

// place is the workload that the logs are of. An alert can be about another one later.
type place struct{ cluster, namespace, group, kind, name string }

func (a Alert) place() place { return place{a.Cluster, a.Namespace, a.Group, a.Kind, a.Name} }

// storedSQL are the rows of an alert, while it is about the same workload as when it was found.
const storedSQL = `FROM alert_logs l JOIN alerts a ON a.id = l.alert_id
	WHERE l.alert_id = $1 AND l.generation = $2 AND expires_at > now()
		AND (coalesce(a.cluster_id, 0), a.namespace, a.api_group, a.kind, a.name) = ($3, $4, $5, $6, $7)`

func (a Alert) storedArgs() []any {
	return []any{a.ID, a.generation, a.clusterID, a.Namespace, a.Group, a.Kind, a.Name}
}

// beganSQL is when the generation of the alert a began, which is later than when it was
// opened if it fired again.
const beganSQL = `least(now(), coalesce((SELECT started_at FROM alert_watches WHERE alert_id = a.id AND generation = a.generation),
	CASE WHEN a.generation <= 1 THEN a.opened_at END,
	(SELECT min(starts_at) FROM alert_signals WHERE alert_id = a.id AND state = 'firing'), a.ended_at, now()))`

// startedSQL is when the newest signal of the alert a began. A clock can be ahead.
const startedSQL = `least(now(), coalesce((SELECT max(starts_at) FROM alert_signals WHERE alert_id = a.id AND state = 'firing'), a.opened_at))`

// lostSQL is whether the agent g is gone for longer than a restart or an update takes.
const lostSQL = `coalesce(g.last_seen_at < now() - interval '5 minutes', false)`

// Logs returns the logs of an alert that Find returned. Without a key to store them, they
// are read now.
func (s *Store) Logs(ctx context.Context, a Alert) (Logs, error) {
	if s.Sealer == nil {
		if why := s.missing(a); why.Status != Pending {
			return why, nil
		}
		return s.live(ctx, a)
	}
	stored, err := s.stored(ctx, a)
	if err != nil {
		return Logs{}, err
	}
	if stored == nil {
		return s.missing(a), nil
	}
	return *stored, nil
}

// Summarize says whether there are logs of an alert. It reads nothing in the cluster.
func (s *Store) Summarize(ctx context.Context, id string) (Summary, error) {
	a, err := s.Find(ctx, visible.Everything(), id)
	if err != nil {
		return Summary{}, err
	}
	var out Summary
	var items []storedName
	var sealed []byte
	err = s.DB.Query(ctx, func(rows pgx.Rows) error {
		var i storedName
		var lines int
		var readAt, expiresAt time.Time
		var all []byte
		if err := rows.Scan(&i.Pod, &i.Container, &i.Previous, &lines, &readAt, &expiresAt, &all); err != nil {
			return err
		}
		if i.Pod == "" {
			out.ReadAt, out.ExpiresAt, sealed = readAt, expiresAt, all
			return nil
		}
		items, out.Lines = append(items, i), out.Lines+lines
		return nil
	}, `SELECT pod, container, previous, line_count, read_at, expires_at, CASE pod WHEN '' THEN sealed END `+storedSQL, a.storedArgs()...)
	switch {
	case err != nil:
		return Summary{}, err
	case sealed != nil:
		var o outcome
		if err := s.open(a, name{}, sealed, &o); err != nil {
			return Summary{Status: Unavailable, Message: otherKey}, nil
		}
		o = o.left(items)
		out.Status, out.Message = o.Status, o.Message
		return out, nil
	}
	why := s.missing(a)
	if why.Status == Pending && s.Sealer == nil {
		why = Logs{Status: NotRecorded, Message: "Logs aren't stored, because the server has no " + seal.KeyVariable + ". They are read when somebody opens them"}
	}
	return Summary{Status: why.Status, Message: why.Message}, nil
}

const otherKey = "The logs were stored with another " + seal.KeyVariable

// missing says why nothing is stored for an alert. It is Pending when that can change.
func (s *Store) missing(a Alert) Logs {
	now := s.now()
	switch {
	case a.Name == "":
		return Logs{Status: NoWorkload, Message: a.unmatched}
	case now.Sub(a.began) > Kept && now.Sub(a.started) > latest:
		return Logs{Status: Gone, Message: tooOld}
	case !a.firing:
		return Logs{Status: NotRecorded, Message: "Logs are only read while an alert is firing, and none were stored before it ended"}
	case s.unread(a) != nil && len(s.sources()) > 0:
		if now.Sub(a.started) > latest {
			return Logs{Status: NotRecorded, Message: tooLate}
		}
		return Logs{Status: Pending}
	case !a.agent || s.Agents == nil:
		return Logs{Status: NotSupported, Message: "Logs are read by an agent, and there is none in this cluster"}
	case !a.seen:
		return Logs{Status: Unavailable, Message: "The agent of the cluster hasn't connected yet"}
	case !a.capable:
		return Logs{Status: AgentTooOld, Message: "The agent of the cluster can't read logs. A newer version can"}
	case now.Sub(a.started) > latest:
		return Logs{Status: NotRecorded, Message: tooLate}
	case !a.connected:
		return Logs{Status: Unavailable, Message: "The agent of the cluster is not connected"}
	}
	return Logs{Status: Pending}
}

// outcome is what is known about all logs of an alert together. It is stored like a
// container without a name.
type outcome struct {
	Status  Status `json:"status"`
	Message string `json:"message,omitempty"`
	// BeforeStart are the logs that have no line from after the start of the alert.
	BeforeStart []storedName `json:"beforeStart,omitempty"`
	// Items are all logs that were there. Those of an earlier try are deleted before the rest.
	Items []storedName `json:"items,omitempty"`
	// Outside is what the services for logs said.
	Outside outside `json:"outside,omitzero"`
}

const (
	tooOld  = "Logs are deleted after 7 days"
	tooLate = "Nobody read the logs in the 6 hours after the alert began"
)

// left returns what is known when only these logs are still there.
func (o outcome) left(items []storedName) outcome {
	var deleted []string
	for _, i := range o.Items {
		if !slices.Contains(items, i) {
			deleted = append(deleted, name{i.Pod, i.Container, i.Previous}.String())
		}
	}
	switch len(deleted) {
	case 0:
	case len(o.Items):
		o.Status, o.Message = Gone, tooOld
	default:
		o.Status = Partial
		if o.Message != "" {
			o.Message += ". "
		}
		o.Message += tooOld + ", and these already are: " + list(deleted)
	}
	return o
}

// name is what a row is about.
type name struct {
	pod, container string
	previous       bool
}

// storedName is a name as it is stored.
type storedName struct {
	Pod       string `json:"pod"`
	Container string `json:"container"`
	Previous  bool   `json:"previous,omitempty"`
}

func (i Item) name() name { return name{i.Pod, i.Container, i.Previous} }

func (n name) stored() storedName { return storedName{n.pod, n.container, n.previous} }

// about ties what is encrypted to its row, so that it can't be moved to another alert.
func (n name) about(a Alert) string {
	return fmt.Sprintf("alert-logs/%s/%d/%s/%s/%t", a.ID, a.generation, n.pod, n.container, n.previous)
}

func (s *Store) open(a Alert, n name, sealed []byte, into any) error {
	content, err := s.Sealer.Open(n.about(a), sealed)
	if err != nil {
		return err
	}
	return json.Unmarshal(content, into)
}

func (s *Store) seal(a Alert, n name, v any) ([]byte, error) {
	content, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return s.Sealer.Seal(n.about(a), content)
}

// stored returns nil when nobody has tried to read logs.
func (s *Store) stored(ctx context.Context, a Alert) (*Logs, error) {
	var out *Logs
	var items []Item
	var all outcome
	unreadable := false
	err := s.DB.Query(ctx, func(rows pgx.Rows) error {
		var i Item
		var sealed []byte
		if err := rows.Scan(&i.Pod, &i.Container, &i.Previous, &i.Source, &sealed, &i.Truncated, &i.Redacted, &i.ReadAt, &i.ExpiresAt); err != nil {
			return err
		}
		if i.Pod == "" {
			if s.open(a, i.name(), sealed, &all) != nil {
				unreadable = true
			}
			out = &Logs{}
			return nil
		}
		if s.open(a, i.name(), sealed, &i.Lines) != nil {
			unreadable = true
			return nil
		}
		items = append(items, i)
		return nil
	}, `SELECT pod, container, previous, source, sealed, truncated, redacted, read_at, expires_at `+storedSQL+`
		ORDER BY pod, container, previous DESC`, a.storedArgs()...)
	switch {
	case err != nil || out == nil:
		return nil, err
	case unreadable:
		return &Logs{Status: Unavailable, Message: otherKey}, nil
	}
	left := make([]storedName, 0, len(items))
	for i := range items {
		left = append(left, items[i].name().stored())
		items[i].BeforeStart = slices.Contains(all.BeforeStart, left[i])
	}
	all = all.left(left)
	out.Status, out.Message, out.Items, out.outside = all.Status, all.Message, items, all.Outside
	return out, nil
}
