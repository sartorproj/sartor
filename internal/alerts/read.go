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
package alerts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/visible"
)

// maxShown is how many signals Get returns.
const maxShown = 100

// ErrNotFound means that there is no such alert or incident, or not for who asks.
var ErrNotFound = errors.New("there is no such alert")

// Alert is what belongs together of one service.
type Alert struct {
	ID, Receiver string
	// State is firing, resolved or lost.
	State, Severity, Title, Description, SourceURL string
	// Cluster is empty when it isn't known, and so is the workload.
	Cluster                      string
	Namespace, Group, Kind, Name string
	// Unmatched says why there is no workload.
	Unmatched            string
	Generation           int32
	OpenedAt, LastSeenAt time.Time
	EndedAt              *time.Time
	SignalCount          int
}

// Signal is one alert of the service.
type Signal struct {
	Fingerprint, State, Severity, Title, Description, SourceURL string

	Labels           map[string]string
	StartsAt, EndsAt *time.Time
	LastSeenAt       time.Time
	SeenCount        int64
}

// Message is the last one about an alert to a destination.
type Message struct {
	Integration, Destination, State, Error string
	At                                     time.Time
}

// Detail is an Alert with everything about it.
type Detail struct {
	Alert
	Signals  []Signal
	Messages []Message
}

// Incident is one of the service.
type Incident struct {
	ID, Receiver, ExternalID, State, Severity, Title, SourceURL string

	Restricted            bool
	StartedAt, LastSeenAt time.Time
	// EndedAt is nil while it is open, and when State is unknown.
	EndedAt *time.Time
	// AlertID is the alert that Sartor sent to the service, and that this was opened for, or empty.
	AlertID string
}

// Position is a place in a list, which begins with what started last.
type Position struct {
	Time time.Time `json:"t"`
	ID   string    `json:"i"`
}

// Filter selects alerts or incidents. Empty fields select all.
type Filter struct {
	Namespace     string
	Kind          string
	Group         *string
	Name          string
	States        []string
	Severities    []string
	Since, Before *time.Time
	After         *Position
	Limit         int
}

type conditions struct {
	list []string
	args []any
}

func (c *conditions) argument(v any) string {
	c.args = append(c.args, v)
	return fmt.Sprintf("$%d", len(c.args))
}

func (c *conditions) add(format string, v any) {
	c.list = append(c.list, fmt.Sprintf(format, c.argument(v)))
}

func (c *conditions) String() string { return strings.Join(c.list, " AND ") }

// common adds what is the same for lists of alerts and of incidents.
func (c *conditions) common(f Filter, started string) {
	if len(f.States) > 0 {
		c.add("state = ANY(%s)", f.States)
	}
	if len(f.Severities) > 0 {
		c.add("severity = ANY(%s)", f.Severities)
	}
	if f.Since != nil {
		c.add("(ended_at IS NULL OR ended_at >= %s)", *f.Since)
	}
	if f.Before != nil {
		c.add(started+" < %s", *f.Before)
	}
}

// List returns one page of the alerts in scope, the one that opened last first, and how
// many there are on all pages.
func (a *Alerts) List(ctx context.Context, scope visible.Scope, f Filter) (list []Alert, total int, err error) {
	c := &conditions{}
	c.list = append(c.list, scope.SQL("c.name", "a.namespace", c.argument))
	for column, v := range map[string]string{"a.namespace": f.Namespace, "a.kind": f.Kind, "a.name": f.Name} {
		if v != "" {
			c.add(column+" = %s", v)
		}
	}
	if f.Group != nil {
		c.add("a.api_group = %s", *f.Group)
	}
	c.common(f, "a.opened_at")
	return a.alerts(ctx, scope, c, f)
}

func (a *Alerts) alerts(ctx context.Context, scope visible.Scope, c *conditions, f Filter) (list []Alert, total int, err error) {
	from := " FROM alerts a LEFT JOIN clusters c ON c.id = a.cluster_id WHERE "
	err = a.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&total) }, "SELECT count(*)"+from+c.String(), c.args...)
	if err != nil {
		return nil, 0, err
	}
	if f.After != nil {
		c.list = append(c.list, fmt.Sprintf("(a.opened_at < %[1]s OR a.opened_at = %[1]s AND a.id > %[2]s)", c.argument(f.After.Time), c.argument(f.After.ID)))
	}
	err = a.DB.Query(ctx, func(rows pgx.Rows) error {
		var x Alert
		err := rows.Scan(&x.ID, &x.Receiver, &x.State, &x.Severity, &x.Title, &x.Description, &x.SourceURL, &x.Cluster, &x.Namespace, &x.Group,
			&x.Kind, &x.Name, &x.Unmatched, &x.Generation, &x.OpenedAt, &x.LastSeenAt, &x.EndedAt, &x.SignalCount)
		list = append(list, x)
		return err
	}, `SELECT a.id, a.receiver, a.state, a.severity, a.title, a.description, a.source_url, coalesce(c.name, ''), a.namespace, a.api_group,
			a.kind, a.name, a.unmatched, a.generation, a.opened_at, a.last_seen_at, a.ended_at,
			(SELECT count(*) FROM alert_signals WHERE alert_id = a.id)`+from+c.String()+
		" ORDER BY a.opened_at DESC, a.id LIMIT "+c.argument(f.Limit), c.args...)
	if err != nil {
		return nil, 0, err
	}
	return list, total, a.countVisible(ctx, scope, list)
}

// countVisible lets the numbers of signals be of those in scope only.
func (a *Alerts) countVisible(ctx context.Context, scope visible.Scope, list []Alert) error {
	if scope.All() || len(list) == 0 {
		return nil
	}
	of, ids := map[string]*Alert{}, make([]string, 0, len(list))
	for i := range list {
		of[list[i].ID], ids = &list[i], append(ids, list[i].ID)
		list[i].SignalCount = 0
	}
	return a.DB.Query(ctx, func(rows pgx.Rows) error {
		var id, fingerprint string
		var labels map[string]string
		if err := rows.Scan(&id, &fingerprint, &labels); err != nil {
			return err
		}
		if a.sees(scope, *of[id], fingerprint, labels) {
			of[id].SignalCount++
		}
		return nil
	}, "SELECT alert_id, fingerprint, labels FROM alert_signals WHERE alert_id = ANY($1)", ids)
}

// Get returns an alert in scope, or ErrNotFound.
func (a *Alerts) Get(ctx context.Context, scope visible.Scope, id string) (*Detail, error) {
	c := &conditions{}
	c.list = append(c.list, scope.SQL("c.name", "a.namespace", c.argument))
	c.add("a.id = %s", id)
	list, _, err := a.alerts(ctx, scope, c, Filter{Limit: 1})
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrNotFound
	}
	d := &Detail{Alert: list[0]}
	err = a.DB.Query(ctx, func(rows pgx.Rows) error {
		var s Signal
		err := rows.Scan(&s.Fingerprint, &s.State, &s.Severity, &s.Title, &s.Description, &s.SourceURL, &s.Labels, &s.StartsAt, &s.EndsAt, &s.LastSeenAt, &s.SeenCount)
		if err == nil && len(d.Signals) < maxShown && a.sees(scope, d.Alert, s.Fingerprint, s.Labels) {
			d.Signals = append(d.Signals, s)
		}
		return err
	}, `SELECT fingerprint, state, severity, title, description, source_url, labels, starts_at, ends_at, last_seen_at, seen_count
		FROM alert_signals WHERE alert_id = $1
		ORDER BY state = 'firing' DESC, array_position(ARRAY['critical', 'warning', 'unknown', 'info'], severity), starts_at DESC, fingerprint`, id)
	if err != nil {
		return nil, err
	}
	err = a.DB.Query(ctx, func(rows pgx.Rows) error {
		var m Message
		err := rows.Scan(&m.Integration, &m.Destination, &m.State, &m.Error, &m.At)
		d.Messages = append(d.Messages, m)
		return err
	}, `SELECT DISTINCT ON (integration, destination) integration, destination, state, error,
			CASE state WHEN 'pending' THEN created_at ELSE coalesce(sent_at, finished_at, created_at) END
		FROM messages WHERE alert_id = $1 ORDER BY integration, destination, id DESC`, id)
	if err != nil {
		return nil, err
	}
	// Those that are left out, and those that were over before anything was sent, went nowhere.
	err = a.DB.Query(ctx, func(rows pgx.Rows) error {
		var m Message
		err := rows.Scan(&m.Integration, &m.State, &m.Error, &m.At)
		d.Messages = append(d.Messages, m)
		return err
	}, `SELECT DISTINCT ON (integration) integration, CASE state WHEN 'waiting' THEN 'pending' WHEN 'failed' THEN 'failed' ELSE 'sent' END, error,
			CASE state WHEN 'waiting' THEN wanted_at WHEN 'failed' THEN finished_at ELSE sent_at END
		FROM alert_forwards WHERE alert_id = $1 AND (state IN ('waiting', 'failed') OR sent_at IS NOT NULL AND state IN ('sent', 'lost', 'done'))
		ORDER BY integration, generation DESC`, id)
	return d, err
}

// sees tells whether a signal with these labels, of an alert in scope, is in scope too. One that ended before
// it was known what its alert is about can be from another cluster or namespace. If that isn't sure, it isn't
// in scope. Without the settings of its receiver, it never is.
func (a *Alerts) sees(scope visible.Scope, of Alert, fingerprint string, labels map[string]string) bool {
	if scope.All() {
		return true
	}
	if of.Unmatched == unmatchedWatchdog && strings.HasPrefix(fingerprint, heartbeatPrefix) {
		return true // Sartor made it, and its cluster is that of the alert.
	}
	if a.doors[of.Receiver] == nil {
		return false
	}
	if l := a.locatorOf(of.Receiver); l != nil {
		if cluster, sure := clusterOf(l, labels); !sure || cluster != of.Cluster {
			return false
		}
	}
	return scope.Includes(of.Cluster, "") || subjectOf(labels).namespace == of.Namespace
}

// Incidents returns one page of the incidents, the one that started last first. They have
// no cluster, so only who sees everything sees any.
func (a *Alerts) Incidents(ctx context.Context, scope visible.Scope, f Filter) (list []Incident, total int, err error) {
	if !scope.All() {
		return nil, 0, nil
	}
	c := &conditions{list: []string{"true"}}
	c.common(f, "started_at")
	return a.incidents(ctx, c, f)
}

func (a *Alerts) incidents(ctx context.Context, c *conditions, f Filter) (list []Incident, total int, err error) {
	err = a.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&total) }, "SELECT count(*) FROM incidents WHERE "+c.String(), c.args...)
	if err != nil {
		return nil, 0, err
	}
	if f.After != nil {
		c.list = append(c.list, fmt.Sprintf("(started_at < %[1]s OR started_at = %[1]s AND id > %[2]s)", c.argument(f.After.Time), c.argument(f.After.ID)))
	}
	err = a.DB.Query(ctx, func(rows pgx.Rows) error {
		var i Incident
		err := rows.Scan(&i.ID, &i.Receiver, &i.ExternalID, &i.State, &i.Severity, &i.Title, &i.SourceURL, &i.Restricted, &i.StartedAt, &i.LastSeenAt, &i.EndedAt, &i.AlertID)
		list = append(list, i)
		return err
	}, `SELECT id, receiver, external_id, state, severity, title, source_url, restricted, started_at, last_seen_at,
			CASE WHEN state <> 'unknown' THEN ended_at END, coalesce(alert_id, '')
		FROM incidents WHERE `+c.String()+" ORDER BY started_at DESC, id LIMIT "+c.argument(f.Limit), c.args...)
	return list, total, err
}

// Incident returns an incident, or ErrNotFound.
func (a *Alerts) Incident(ctx context.Context, scope visible.Scope, id string) (*Incident, error) {
	if !scope.All() {
		return nil, ErrNotFound
	}
	c := &conditions{}
	c.add("id = %s", id)
	list, _, err := a.incidents(ctx, c, Filter{Limit: 1})
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrNotFound
	}
	return &list[0], nil
}
