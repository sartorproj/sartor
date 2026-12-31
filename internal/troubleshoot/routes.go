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

package troubleshoot

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/messages"
)

// MaxRoutes is how many there can be.
const MaxRoutes = 200

// What can go wrong with routes besides an InvalidError.
var (
	ErrNoRoute       = errors.New("there is no such route")
	ErrTooManyRoutes = fmt.Errorf("there can't be more than %d routes", MaxRoutes)
	ErrPositionTaken = errors.New("another route has this position")
	ErrRevision      = errors.New("it isn't what it was when it was read")
	ErrNoRevision    = errors.New("it exists already. Send its ETag as If-Match to replace it")
)

// InvalidError says what is wrong with a route.
type InvalidError struct{ message string }

func (e *InvalidError) Error() string { return e.message }

func invalidf(format string, args ...any) error { return &InvalidError{fmt.Sprintf(format, args...)} }

// Match says which alerts a route is for. Everything that is set must match.
type Match struct {
	Receivers  []string          `json:"receivers,omitempty"`
	Clusters   []string          `json:"clusters,omitempty"`
	Namespaces []string          `json:"namespaces,omitempty"`
	Severities []string          `json:"severities,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
}

// Destination is where messages go.
type Destination struct {
	Integration string `json:"integration"`
	Channel     string `json:"channel,omitempty"`
}

func (d Destination) String() string {
	return strings.TrimSpace(d.Integration + " " + d.Channel)
}

// Content is what somebody says about a route.
type Content struct {
	Description  string        `json:"description,omitempty"`
	Position     int32         `json:"-"`
	Enabled      bool          `json:"-"`
	Match        Match         `json:"match"`
	Destinations []Destination `json:"destinations"`
	Fallback     *Destination  `json:"fallback,omitempty"`
	Continue     bool          `json:"continue,omitempty"`
}

// Route says where messages about some alerts go.
type Route struct {
	Name string
	Content
	Revision             int64
	CreatedAt, UpdatedAt time.Time
	CreatedBy            actor.Actor
	// UpdatedBy is who made or last changed it.
	UpdatedBy *actor.Actor
}

// Condition says what must be true for a route to be saved.
type Condition struct {
	// Revision is that of the route that is replaced.
	Revision *int64
	// New means that there is none yet.
	New bool
}

// Routes has the routes in the database.
type Routes struct {
	db           *database.DB
	integrations *integration.Set
	messages     *messages.Store
}

// NewRoutes returns those in db.
func NewRoutes(db *database.DB, integrations *integration.Set) *Routes {
	return &Routes{db: db, integrations: integrations, messages: messages.NewStore(db, integrations)}
}

const routeSQL = "SELECT name, position, settings, enabled, revision, created_at, created_by, updated_at, updated_by FROM alert_routes"

func readRoutes(ctx context.Context, q querier, where string, args ...any) (list []Route, err error) {
	rows, err := q.Query(ctx, routeSQL+" "+where+" ORDER BY position", args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (r Route, err error) {
		var settings []byte
		err = row.Scan(&r.Name, &r.Position, &settings, &r.Enabled, &r.Revision, &r.CreatedAt, &r.CreatedBy, &r.UpdatedAt, &r.UpdatedBy)
		if err != nil {
			return r, err
		}
		return r, json.Unmarshal(settings, &r.Content)
	})
}

// List returns all routes in their order.
func (s *Routes) List(ctx context.Context) (list []Route, err error) {
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		list, err = readRoutes(ctx, tx, "")
		return err
	})
	return list, err
}

// Get returns a route, or ErrNoRoute.
func (s *Routes) Get(ctx context.Context, name string) (r Route, err error) {
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		r, err = getRoute(ctx, tx, name)
		return err
	})
	return r, err
}

func getRoute(ctx context.Context, q querier, name string) (Route, error) {
	list, err := readRoutes(ctx, q, "WHERE name = $1", name)
	if err != nil || len(list) == 0 {
		return Route{}, cmp.Or(err, ErrNoRoute)
	}
	return list[0], nil
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

const (
	maxPosition     = 1000000
	maxDestinations = 5
	maxValues       = 100
	maxValue        = 1024
)

func (s *Routes) check(name string, c Content) error {
	switch {
	case !nameRE.MatchString(name):
		return invalidf("the name of a route has 1 to 63 lower-case letters, digits and -, and begins and ends with a letter or digit")
	case c.Position < 1 || c.Position > maxPosition:
		return invalidf("position must be from 1 to %d", maxPosition)
	case len(c.Destinations) > maxDestinations:
		return invalidf("there can't be more than %d destinations", maxDestinations)
	case len([]rune(c.Description)) > 1000:
		return invalidf("description can't have more than 1000 characters")
	case c.Fallback != nil && len(c.Destinations) == 0:
		return invalidf("fallback needs at least one of destinations")
	}
	for field, values := range map[string][]string{
		"match.receivers": c.Match.Receivers, "match.clusters": c.Match.Clusters, "match.namespaces": c.Match.Namespaces, "match.severities": c.Match.Severities,
	} {
		if len(values) > maxValues || slices.ContainsFunc(values, func(v string) bool { return v == "" || len(v) > maxValue }) {
			return invalidf("%s can have at most %d values, and none can be empty or too long", field, maxValues)
		}
	}
	for _, v := range c.Match.Severities {
		if !slices.Contains(severities, v) {
			return invalidf("match.severities: there is no severity %q", v)
		}
	}
	if len(c.Match.Labels) > maxValues {
		return invalidf("match.labels can have at most %d labels", maxValues)
	}
	for k, v := range c.Match.Labels {
		if k == "" || len(k)+len(v) > maxValue {
			return invalidf("match.labels: a name can't be empty, and no label too long")
		}
	}
	for i, d := range c.Destinations {
		if slices.Contains(c.Destinations[:i], d) {
			return invalidf("destinations: %s is there twice", d)
		}
		if err := s.destination(fmt.Sprintf("destinations[%d]", i), d); err != nil {
			return err
		}
	}
	if c.Fallback == nil {
		return nil
	}
	if slices.Contains(c.Destinations, *c.Fallback) {
		return invalidf("fallback must be another one than the destinations")
	}
	return s.destination("fallback", *c.Fallback)
}

func (s *Routes) destination(field string, d Destination) error {
	m, ok := integration.Find[integration.Messenger](s.integrations, d.Integration)
	if !ok {
		return invalidf("%s: the integration %q isn't set up in this server, or can't send messages", field, d.Integration)
	}
	if err := m.ValidateDestination(integration.Destination{Channel: d.Channel}); err != nil {
		return invalidf("%s: %v", field, err)
	}
	return nil
}

func (r *Route) event(action audit.Action, details map[string]any) audit.Event {
	return audit.Event{Action: action, Object: audit.Object{Type: audit.TypeAlertRoute, ID: r.Name, Name: r.Name}, Details: details}
}

func (c *Content) details() map[string]any {
	return map[string]any{"position": c.Position, "enabled": c.Enabled, "match": c.Match, "destinations": c.Destinations, "fallback": c.Fallback, "continue": c.Continue}
}

// Put creates or replaces a route. Putting the same again changes nothing.
func (s *Routes) Put(ctx context.Context, name string, condition Condition, c Content) (r Route, created bool, err error) {
	if err := s.check(name, c); err != nil {
		return r, false, err
	}
	if c.Destinations == nil {
		c.Destinations = []Destination{}
	}
	settings, err := json.Marshal(c)
	if err != nil {
		return r, false, err
	}
	err = s.change(ctx, func(tx pgx.Tx) error {
		before, err := getRoute(ctx, tx, name)
		exists := err == nil
		if err != nil && !errors.Is(err, ErrNoRoute) {
			return err
		}
		if condition.New && exists || condition.Revision != nil && (!exists || *condition.Revision != before.Revision) {
			return ErrRevision
		}
		if exists && same(before.Content, c) {
			r = before
			return nil
		}
		if exists && condition.Revision == nil {
			return ErrNoRevision
		}
		var count int
		var taken bool
		if err := tx.QueryRow(ctx, "SELECT count(*), coalesce(bool_or(position = $2 AND name <> $1), false) FROM alert_routes", name, c.Position).Scan(&count, &taken); err != nil {
			return err
		}
		switch {
		case taken:
			return ErrPositionTaken
		case !exists && count >= MaxRoutes:
			return ErrTooManyRoutes
		}
		if _, err := tx.Exec(ctx, `INSERT INTO alert_routes (name, position, settings, enabled, created_by, updated_by) VALUES ($1, $2, $3, $4, $5, $5)
			ON CONFLICT (name) DO UPDATE SET position = $2, settings = $3, enabled = $4, updated_at = now(), updated_by = $5,
				revision = nextval(pg_get_serial_sequence('alert_routes', 'revision'))`,
			name, c.Position, string(settings), c.Enabled, actor.From(ctx)); err != nil {
			return err
		}
		if r, err = getRoute(ctx, tx, name); err != nil {
			return err
		}
		created = !exists
		if created {
			return audit.Record(ctx, tx, r.event(audit.AlertRouteCreate, map[string]any{"after": c.details()}))
		}
		return audit.Record(ctx, tx, r.event(audit.AlertRouteUpdate, map[string]any{"before": before.details(), "after": c.details()}))
	})
	return r, created, err
}

func same(a, b Content) bool {
	x, err := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err == nil && err2 == nil && bytes.Equal(x, y) && a.Position == b.Position && a.Enabled == b.Enabled
}

func (s *Routes) change(ctx context.Context, fn func(pgx.Tx) error) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "LOCK TABLE alert_routes IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			return err
		}
		return lookAgain(ctx, tx)
	})
}

// Delete removes a route. revision can be nil.
func (s *Routes) Delete(ctx context.Context, name string, revision *int64) error {
	return s.change(ctx, func(tx pgx.Tx) error {
		r, err := getRoute(ctx, tx, name)
		if err != nil {
			return err
		}
		if revision != nil && *revision != r.Revision {
			return ErrRevision
		}
		if _, err := tx.Exec(ctx, "DELETE FROM alert_routes WHERE name = $1", name); err != nil {
			return err
		}
		return audit.Record(ctx, tx, r.event(audit.AlertRouteDelete, map[string]any{"before": r.details()}))
	})
}

// Test sends a message to each destination of a route, also the second one, and returns
// their keys.
func (s *Routes) Test(ctx context.Context, name, id string) (keys []string, err error) {
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		keys = nil
		r, err := getRoute(ctx, tx, name)
		if err != nil {
			return err
		}
		all := r.Destinations
		if r.Fallback != nil {
			all = append(slices.Clone(all), *r.Fallback)
		}
		for i, d := range all {
			text := "Messages about alerts of the route " + r.Name + " come here."
			if i == len(r.Destinations) {
				text = "Messages about alerts of the route " + r.Name + " come here when they can't be sent to where they belong."
			}
			key := messageKey("test/"+r.Name+"/"+id, d)
			keys = append(keys, key)
			if err := s.messages.Put(ctx, tx, messages.Message{
				Key: key, To: messages.Destination(d), Content: integration.Message{Title: "Test message from Sartor", Text: "This is a test. " + text},
			}); err != nil {
				return err
			}
		}
		e := r.event(audit.IntegrationTest, map[string]any{"messages": len(keys)})
		return audit.Record(ctx, tx, e)
	})
	return keys, err
}

// matches tells whether a route is for an alert. labels are those of each of its signals.
func (m *Match) matches(a *subject, labels []map[string]string) bool {
	one := func(values []string, v string) bool { return len(values) == 0 || slices.Contains(values, v) }
	if !one(m.Receivers, a.receiver) || !one(m.Clusters, a.cluster) || !one(m.Namespaces, a.namespace) || !one(m.Severities, a.severity) {
		return false
	}
	return len(m.Labels) == 0 || slices.ContainsFunc(labels, func(of map[string]string) bool {
		for k, v := range m.Labels {
			if have, ok := of[k]; !ok || have != v {
				return false
			}
		}
		return true
	})
}

// target is a destination of an alert, and why.
type target struct {
	Destination
	// route is empty for one in the settings of an integration.
	route    string
	fallback *Destination
}

// targetsOf returns where messages about an alert go. The first route that matches counts,
// and those after it only if it says so. No destination is there twice.
func (t *Troubleshooter) targetsOf(routes []Route, a *subject, labels []map[string]string) []target {
	var out []target
	add := func(x target) {
		if !slices.ContainsFunc(out, func(o target) bool { return o.Destination == x.Destination }) {
			out = append(out, x)
		}
	}
	matched := false
	for i := range routes {
		r := &routes[i]
		if !r.Enabled || !r.Match.matches(a, labels) {
			continue
		}
		matched = true
		for _, d := range r.Destinations {
			add(target{d, r.Name, r.Fallback})
		}
		if !r.Continue {
			break
		}
	}
	if matched {
		return out
	}
	for id, m := range integration.Each[integration.Messenger](t.Integrations) {
		if m.ValidateDestination(integration.Destination{}) == nil {
			add(target{Destination: Destination{Integration: id}})
		}
	}
	return out
}
