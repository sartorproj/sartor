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

// Package troubleshoot finds out what happened around the start of an alert, and tells
// people about it.
package troubleshoot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/kargo/promotions"
	"github.com/sartorproj/sartor/internal/messages"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/visible"
)

// Options are what a Troubleshooter needs.
type Options struct {
	DB           *database.DB
	Integrations *integration.Set
	// Alerts reads the signals of alerts.
	Alerts *alerts.Alerts
	// Cluster is the name of the one the server runs in.
	Cluster string
	// PublicURL is the address of the UI for links in messages, or empty for none.
	PublicURL string
	// Tailorings returns those of all clusters.
	Tailorings func(context.Context) ([]autoscalingv1alpha1.Tailoring, error)
	// Atelier returns nil if there is none.
	Atelier func(context.Context) (*autoscalingv1alpha1.Atelier, error)
	// Metrics returns the source of the usage in a cluster, and the name that the
	// cluster has there. t is the Tailoring of the workload, or nil.
	Metrics func(ctx context.Context, cluster string, t *autoscalingv1alpha1.Tailoring) (metrics.Source, string, error)
	// Clusters are those with an agent, or nil. Connected returns those whose agents are
	// connected to this server and can be asked for metrics.
	Clusters  *clusters.Store
	Connected func() []string
	// Logs says whether there are logs of an alert, and never what is in them. Without it,
	// the evidence says that none are collected. Only Evidence needs it.
	Logs func(ctx context.Context, alert string) (Logs, error)
	// TargetKinds can be nil.
	TargetKinds *targetkind.Registry
	Log         logr.Logger
}

// Troubleshooter collects evidence and writes messages.
type Troubleshooter struct {
	Options
	messages *messages.Store
	timing   timing
	// failed are the alerts that something went wrong with, and when to try them again.
	failed map[string]time.Time
	listed listed
}

// timing is only changed in tests.
type timing struct {
	// look is how often the router looks for news.
	look time.Duration
	// patience is how long a first message waits for the evidence.
	patience time.Duration
	// again is how long after the first time evidence is collected again, because changes
	// and samples come late. The agent sends changes every 10 seconds, so an alert can be
	// faster than the warning that explains it.
	again []time.Duration
	// summary is how often the summary of a storm is brought up to date.
	summary time.Duration
	// keep is how long a list of all Tailorings is used again.
	keep time.Duration
	// query is how long each part of the evidence can take.
	query time.Duration
}

// New returns a Troubleshooter.
func New(o Options) *Troubleshooter {
	return &Troubleshooter{
		Options: o, messages: messages.NewStore(o.DB, o.Integrations), failed: map[string]time.Time{},
		timing: timing{
			look: 2 * time.Second, patience: 20 * time.Second, again: []time.Duration{15 * time.Second, 2 * time.Minute, 10 * time.Minute},
			summary: time.Minute, keep: 5 * time.Second, query: 40 * time.Second,
		},
	}
}

// Status says how much of a kind of evidence there is. They are those of the API.
type Status string

// The statuses. Only Ready means that everything is there.
const (
	Pending      Status = "pending"
	Ready        Status = "ready"
	Partial      Status = "partial"
	Off          Status = "off"
	NotAllowed   Status = "notAllowed"
	NotRecorded  Status = "notRecorded"
	NotSupported Status = "notSupported"
	AgentTooOld  Status = "agentTooOld"
	Unavailable  Status = "unavailable"
	NoWorkload   Status = "noWorkload"
)

// Part is what all kinds of evidence have.
type Part struct {
	Status      Status     `json:"-"`
	Message     string     `json:"-"`
	CollectedAt *time.Time `json:"-"`
}

func (p *Part) part() *Part { return p }

// complete tells whether everything is there.
func (p *Part) complete() bool { return p.Status == Ready }

// Changes are those that the agent recorded, the nearest to the start first.
type Changes struct {
	Part
	Items []clusterchanges.Change `json:"items"`
	Gaps  []clusterchanges.Gap    `json:"gaps"`
}

// Point is a sample, or a time without one.
type Point struct {
	At    time.Time `json:"at"`
	Value *float64  `json:"value,omitempty"`
}

// ContainerUsage is what a container used, in cores and bytes.
type ContainerUsage struct {
	Container string  `json:"container"`
	CPU       []Point `json:"cpu,omitempty"`
	Memory    []Point `json:"memory,omitempty"`
	// These are for the whole time until Until, and nil when they aren't known.
	Throttled *float64 `json:"throttled,omitempty"`
	Restarts  *int32   `json:"restarts,omitempty"`
	OOMKills  *int32   `json:"oomKills,omitempty"`
	// OOMKillsAtLeast is true when there can be more than OOMKills.
	OOMKillsAtLeast bool       `json:"oomKillsAtLeast,omitempty"`
	LastOOMKill     *time.Time `json:"lastOOMKill,omitempty"`
	// KilledBefore is one that was the last when the evidence was collected before, if it was
	// around the start. The metrics only tell the last.
	KilledBefore *time.Time `json:"killedBefore,omitempty"`
}

// Usage is what the containers used around the start.
type Usage struct {
	Part
	From       time.Time        `json:"from"`
	Until      time.Time        `json:"until"`
	Containers []ContainerUsage `json:"containers"`
}

// ContainerSizing is what Sartor recommends for a container.
type ContainerSizing struct {
	Container            string                                   `json:"container"`
	Current, Recommended autoscalingv1alpha1.ResourceRequirements `json:",omitzero"`
	Signals              *autoscalingv1alpha1.ContainerSignals    `json:"signals,omitempty"`
}

// Sizing is the last analysis.
type Sizing struct {
	Part
	Containers []ContainerSizing `json:"containers"`
}

// SartorChanges are those that Sartor made, as a pull request or without Git.
type SartorChanges struct {
	Part
	Items []history.Change `json:"items"`
	// Applied are the steps of those without Git, see stepsOf.
	Applied []clusterchanges.Change `json:"applied,omitempty"`
	// Ended says by the id of such a change when it no longer counted, because the workload
	// itself got other values. An undo is a step instead.
	Ended map[string]time.Time `json:"ended,omitempty"`
}

// Promotions are those of Kargo that change the workload.
type Promotions struct {
	Part
	Items []promotions.Promotion `json:"items"`
}

// Logs says whether there are logs.
type Logs struct {
	Part
	Lines     int
	ExpiresAt *time.Time
}

// NoLogs is what is said about logs in a version that doesn't collect any.
const NoLogs = "This version of Sartor doesn't collect logs"

// Evidence is what is known about the time around the start of an alert.
type Evidence struct {
	Generation int32
	// StartsAt is the start that it is about: when the alert began to fire the last time. It
	// is nil when that isn't known.
	StartsAt *time.Time
	// Complete is true when nothing is pending.
	Complete   bool
	Changes    Changes
	Usage      Usage
	Sizing     Sizing
	Sartor     SartorChanges
	Promotions Promotions
	Logs       Logs
	Cause      Cause
}

const (
	kindChanges    = "changes"
	kindUsage      = "usage"
	kindSizing     = "sizing"
	kindSartor     = "sartorChanges"
	kindPromotions = "promotions"
)

// kept is a kind of evidence.
type kept interface{ part() *Part }

func (e *Evidence) parts() map[string]kept {
	return map[string]kept{
		kindChanges: &e.Changes, kindUsage: &e.Usage, kindSizing: &e.Sizing, kindSartor: &e.Sartor, kindPromotions: &e.Promotions,
	}
}

// querier is a transaction, or the database.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// evidenceOf returns what was collected about an alert.
func evidenceOf(ctx context.Context, q querier, a *subject) (*Evidence, error) {
	e := &Evidence{Generation: a.generation, Logs: Logs{Part: Part{Status: Off, Message: NoLogs}}}
	if a.startKnown && !a.aroundEnd {
		e.StartsAt = new(a.started.UTC())
	}
	parts := e.parts()
	for _, p := range parts {
		*p.part() = Part{Status: Pending}
		switch {
		case a.name == "":
			*p.part() = Part{Status: NoWorkload, Message: cmp.Or(a.unmatched, "The alert isn't about a known workload")}
		case a.missed:
			*p.part() = Part{Status: NotRecorded, Message: "The alert was over long before Sartor could look into it"}
		}
	}
	// The alert can be about something else since a was read.
	rows, err := q.Query(ctx, `SELECT e.kind, e.status, e.message, e.data, e.collected_at FROM alert_evidence e JOIN alerts a ON a.id = e.alert_id
		WHERE e.alert_id = $1 AND e.generation = $2 AND `+placeSQL+" = $3", a.id, a.generation, a.place)
	if err != nil {
		return nil, err
	}
	var kind string
	var data []byte
	var p Part
	_, err = pgx.ForEachRow(rows, []any{&kind, &p.Status, &p.Message, &data, &p.CollectedAt}, func() error {
		to := parts[kind]
		if to == nil || a.name == "" {
			return nil // A newer version made it, or it is about another workload.
		}
		*to.part() = p
		if len(data) == 0 {
			return nil
		}
		if err := json.Unmarshal(data, to); err != nil {
			return fmt.Errorf("the evidence %s of %s: %w", kind, a.id, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.Complete = true
	for _, p := range parts {
		e.Complete = e.Complete && p.part().Status != Pending
	}
	e.Cause = assess(a, e)
	return e, nil
}

// Evidence returns what is known about an alert, and whether there is one in scope.
// Promotions are only those in scope, because Kargo can run in another cluster.
func (t *Troubleshooter) Evidence(ctx context.Context, scope visible.Scope, alert string) (e *Evidence, found bool, err error) {
	var version string
	err = t.DB.InTx(ctx, func(tx pgx.Tx) error {
		a, err := subjectOf(ctx, tx, alert)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !scope.Includes(a.cluster, a.namespace) {
			return nil
		}
		found, version = true, a.version()
		e, err = evidenceOf(ctx, tx, a)
		return err
	})
	if e != nil {
		t.addLogs(ctx, alert, version, e)
		e.Promotions.limit(scope)
		for i := range e.Changes.Gaps {
			// How many are missing in the whole cluster is only for who sees all of it.
			if g := &e.Changes.Gaps[i]; !scope.Includes(g.Cluster, "") {
				g.Dropped = 0
			}
		}
	}
	return e, found, err
}

// addLogs says whether there are logs, if the alert is still about the same. The rest of the
// evidence is there without that too.
func (t *Troubleshooter) addLogs(ctx context.Context, alert, version string, e *Evidence) {
	if t.Logs == nil {
		return
	}
	logs, err := t.Logs(ctx, alert)
	is := ""
	if err == nil {
		err = t.DB.InTx(ctx, func(tx pgx.Tx) (err error) { is, err = placeOf(ctx, tx, alert, ""); return err })
	}
	if err == nil && is != version {
		logs = Logs{Part: Part{Status: Pending}}
	}
	if err != nil {
		t.Log.Error(err, "Unable to find out whether there are logs of an alert", "alert", alert)
		logs = Logs{Part: Part{Status: Unavailable, Message: "Sartor couldn't find out whether there are logs"}}
	}
	e.Logs = logs
	e.Complete = e.Complete && logs.Status != Pending
}

// hiddenMessage is instead of a text of Kargo.
const hiddenMessage = "Only those who see everything can read the message of Kargo"

// limit leaves out what isn't in scope. The message is the same whether there is any, so
// that it doesn't tell. As in the list of promotions, the text of Kargo is only for who sees
// everything, because it can name anything.
func (p *Promotions) limit(scope visible.Scope) {
	if scope.All() || slices.Contains([]Status{NoWorkload, Pending, Off, NotRecorded, Unavailable}, p.Status) {
		return // Nothing was read, which says nothing about what there is.
	}
	var items []promotions.Promotion
	for _, i := range p.Items {
		if !scope.Includes(i.Cluster, i.Project) {
			continue
		}
		var workloads []history.Workload
		for _, w := range i.Workloads {
			if scope.Includes(w.Cluster, w.Namespace) {
				workloads = append(workloads, w)
			}
		}
		if len(workloads) == 0 {
			continue
		}
		i.Workloads, i.Whole, i.Readable, i.Missing = workloads, false, false, true
		if i.Message != "" && !i.Waits {
			i.Message = hiddenMessage
		}
		items = append(items, i)
	}
	p.Items = items
	p.Status, p.Message = Partial, fmt.Sprintf("Of the last %d promotions, only those in the clusters and namespaces that you can see are here", maxPromotions)
}

// subject is an alert as it is now.
type subject struct {
	id, receiver, state, severity, title, description, sourceURL string

	clusterID                             *int64
	cluster, namespace, group, kind, name string
	unmatched                             string
	generation                            int32
	opened                                time.Time
	ended                                 *time.Time
	// signals and firing are how many there are, which only the router reads.
	signals, firing int
	// seen is another one after every change that matters, and place after one of the
	// cluster or the workload.
	seen, place string
	// started is when this generation began.
	started time.Time
	// startKnown is false when started is only a guess.
	startKnown bool
	// aroundEnd is true when it began and ended before anyone noted it. Then started is its
	// end, and what is looked at is the time around that.
	aroundEnd bool
	now       time.Time
	// missed is true when it ended so long ago that the router doesn't look at it any more.
	missed bool
	// rules are the names of the alerts in it, and containers those that their labels name.
	rules, containers []string
}

func (a *subject) isFiring() bool { return a.state == stateFiring }

const (
	stateFiring = "firing"
	stateLost   = "lost"

	seenSQL = `md5(concat_ws('|', a.generation, a.state, a.severity, md5(a.title), md5(a.description), md5(a.source_url), a.cluster_id, a.namespace,
		a.api_group, a.kind, a.name, md5(a.unmatched), (SELECT count(*) || '/' || count(*) FILTER (WHERE s.state = 'firing') FROM alert_signals s WHERE s.alert_id = a.id)))`
	placeSQL = "md5(concat_ws('|', a.cluster_id, a.namespace, a.api_group, a.kind, a.name))"
)

func subjectOf(ctx context.Context, q querier, id string) (*subject, error) {
	a := &subject{id: id}
	err := q.QueryRow(ctx, `SELECT a.receiver, a.state, a.severity, a.title, a.description, a.source_url, a.cluster_id, coalesce(c.name, ''), a.namespace,
			a.api_group, a.kind, a.name, a.unmatched, a.generation, a.opened_at, a.ended_at, `+seenSQL+`,
			`+placeSQL+`,
			CASE WHEN w.generation = a.generation THEN w.started_at WHEN a.generation <= 1 THEN a.opened_at
				ELSE least(greatest(coalesce(x.started, now()), a.opened_at), now()) END,
			coalesce(w.generation = a.generation OR a.generation <= 1 OR x.started IS NOT NULL, false), now(),
			w.alert_id IS NULL AND coalesce(a.ended_at <= now() - $2::interval, false), x.rules, x.containers
		FROM alerts a LEFT JOIN clusters c ON c.id = a.cluster_id LEFT JOIN alert_watches w ON w.alert_id = a.id
			CROSS JOIN LATERAL (SELECT min(s.starts_at) FILTER (WHERE s.state = 'firing') AS started,
					coalesce(array_agg(DISTINCT s.labels ->> 'alertname') FILTER (WHERE s.labels ? 'alertname'), '{}') AS rules,
					coalesce(array_agg(DISTINCT s.labels ->> 'container') FILTER (WHERE s.labels ? 'container'), '{}') AS containers
				FROM alert_signals s WHERE s.alert_id = a.id) x
		WHERE a.id = $1`, id, recent).
		Scan(&a.receiver, &a.state, &a.severity, &a.title, &a.description, &a.sourceURL, &a.clusterID, &a.cluster, &a.namespace,
			&a.group, &a.kind, &a.name, &a.unmatched, &a.generation, &a.opened, &a.ended, &a.seen,
			&a.place, &a.started, &a.startKnown, &a.now, &a.missed, &a.rules, &a.containers)
	// The first start is always known, and can be the same as the end.
	if a.ended != nil && a.generation > 1 && !a.started.Before(*a.ended) {
		a.started, a.aroundEnd = *a.ended, true
	}
	return a, err
}

// placeOf returns the version of an alert as it is now, or nothing if it was deleted. A lock
// lets those who change it wait.
func placeOf(ctx context.Context, q querier, id, lock string) (string, error) {
	a := &subject{}
	err := q.QueryRow(ctx, "SELECT a.generation, "+placeSQL+" FROM alerts a WHERE a.id = $1 "+lock, id).Scan(&a.generation, &a.place)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return a.version(), err
}

// workload is empty when it isn't known.
func (a *subject) workload() history.Workload {
	return history.Workload{Cluster: a.cluster, Namespace: a.namespace, Group: a.group, Kind: a.kind, Name: a.name}
}

func (a *subject) version() string { return strconv.Itoa(int(a.generation)) + "/" + a.place }
