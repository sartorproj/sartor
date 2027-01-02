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
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
)

// repeatAfter is how long after a delivery the same one is a repetition by the service,
// and not a second attempt.
const repeatAfter = time.Minute

// lateFor is how long after an end a delivery from before it can still be on its way.
// It is shorter than the time that Alertmanager waits before it sends a new group,
// because the same alert can really fire again after that.
const lateFor = 15 * time.Second

// placed is a signal and what it is about.
type placed struct {
	integration.Signal
	place
}

// store saves a delivery completely or not at all. After an error the service has to send
// it again.
func (a *Alerts) store(ctx context.Context, receiver string, d integration.Delivery) error {
	list, err := a.incoming(ctx, receiver, d.Signals, time.Now())
	if err != nil {
		return err
	}
	return a.DB.InTx(ctx, func(tx pgx.Tx) error {
		u, err := a.begin(ctx, tx, receiver)
		if err != nil {
			return err
		}
		if err := checks.Signal(ctx, tx, receiver); err != nil {
			return err
		}
		again, err := u.seenBefore(ctx, identifier(d.ID, maxDeliveryID))
		if err != nil || again == sameAttempt {
			return err
		}
		if again == repetition {
			// The time of the others says that it is still the same news.
			list = slices.DeleteFunc(list, func(s placed) bool { return !s.At.IsZero() })
		}
		return u.take(ctx, list)
	})
}

// incoming is the only way in for what a service says, whether it sends that, lists it or is
// asked for it. What may not come in has to be left out here. now is the latest time that
// the signals can be from.
func (a *Alerts) incoming(ctx context.Context, receiver string, signals []integration.Signal, now time.Time) ([]placed, error) {
	return a.placed(ctx, receiver, a.clean(receiver, withoutOwn(signals), now))
}

// placed finds out what the signals are about.
func (a *Alerts) placed(ctx context.Context, receiver string, signals []integration.Signal) ([]placed, error) {
	m := a.matcherFor(receiver)
	list := make([]placed, 0, len(signals))
	for _, s := range signals {
		p := place{}
		if s.Type == integration.AlertSignal {
			var err error
			if p, err = m.match(ctx, s); err != nil {
				return nil, err
			}
		}
		list = append(list, placed{s, p})
	}
	return list, nil
}

// take changes incidents and alerts by what the signals say.
func (u *update) take(ctx context.Context, list []placed) error {
	list, err := u.withoutHidden(ctx, list)
	if err != nil {
		return err
	}
	var alerts []placed
	for _, s := range list {
		switch s.Type {
		case integration.IncidentSignal:
			if err := u.incident(ctx, s.Signal); err != nil {
				return err
			}
		case integration.AlertSignal:
			alerts = append(alerts, s)
		}
	}
	alerts, err = u.heartbeats(ctx, alerts)
	if err != nil {
		return err
	}
	return u.apply(ctx, alerts)
}

// update changes what is known about one receiver, in one transaction. No other server
// does that for the same receiver at the same time.
type update struct {
	*Alerts

	tx       pgx.Tx
	receiver string
	// listed means that the signals are from a list, in which most have nothing new.
	listed bool
	// account is the one that the list is from, or empty if nobody knows.
	account string
	// now is by the clock of the database, which is the same for all servers.
	now time.Time

	alerts map[string]*alert
	// open and recent are the alerts by group: those that fire, and those that ended
	// so recently that they can fire again.
	open, recent map[string]*alert
	touched      map[string]bool
	// moved are those that fire and are from another cluster now than before, or from one
	// that isn't known.
	moved map[string]bool
	// about is what those are about that relocate changes.
	about map[string]about
	// opened is how many fire, or -1 before they were counted.
	opened int
}

// alert is a row, as far as it matters here.
type alert struct {
	id, key string
	ended   *time.Time
}

func (a *Alerts) begin(ctx context.Context, tx pgx.Tx, receiver string) (*update, error) {
	u := &update{
		Alerts: a, tx: tx, receiver: receiver, opened: -1,
		alerts: map[string]*alert{}, open: map[string]*alert{}, recent: map[string]*alert{}, touched: map[string]bool{}, moved: map[string]bool{}, about: map[string]about{},
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('alerts of ' || $1, 0))", receiver); err != nil {
		return nil, err
	}
	// Not now(), which is before the wait for the lock.
	return u, tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&u.now)
}

type seen int

const (
	never seen = iota
	sameAttempt
	repetition
)

// seenBefore records a delivery and tells whether it was there already.
func (u *update) seenBefore(ctx context.Context, id string) (seen, error) {
	// Those of heartbeats and dropped private ends are in the same table.
	id = strings.Replace(id, heartbeatPrefix, "service-"+heartbeatPrefix, 1)
	id = strings.Replace(id, endedPrivatePrefix, "service-"+endedPrivatePrefix, 1)
	var before *time.Time
	err := u.tx.QueryRow(ctx, `WITH before AS (SELECT received_at FROM alert_deliveries WHERE receiver = $1 AND delivery_id = $2),
		saved AS (INSERT INTO alert_deliveries AS d (receiver, delivery_id, received_at) VALUES ($1, $2, $3)
			ON CONFLICT (receiver, delivery_id) DO UPDATE SET received_at = $3 WHERE d.received_at < $4)
		SELECT (SELECT received_at FROM before)`, u.receiver, id, u.now, u.now.Add(-repeatAfter)).Scan(&before)
	switch {
	case err != nil || before == nil:
		return never, err
	case before.Before(u.now.Add(-repeatAfter)):
		return repetition, nil
	}
	return sameAttempt, nil
}

// previous is what is known about a fingerprint.
type previous struct {
	alert         *alert
	state         string
	stateAt, ends *time.Time
	lastSeen      time.Time
	about         about
}

// moved tells whether a signal that was over fires, and isn't about the same as its alert.
// The alert can have got its cluster and workload from others in the meantime, and then
// what isn't known about this one matters just as well: it can be from elsewhere.
func (p previous) moved(s placed) bool {
	return p.alert != nil && p.state != string(integration.Firing) && s.State == integration.Firing &&
		p.alert.key[halfKey:] != placeKey(s.place)
}

// apply changes alerts by what the signals say. There is at most one of each fingerprint.
func (u *update) apply(ctx context.Context, signals []placed) error {
	if len(signals) == 0 {
		return nil
	}
	before, err := u.load(ctx, signals)
	if err != nil {
		return err
	}
	better := map[string][]placed{}
	for _, s := range signals {
		p := before[s.Fingerprint]
		if p.alert != nil && (p.alert.ended == nil || u.canReopen(p.alert)) && s.State == integration.Firing &&
			s.better(p.about, p.state == string(integration.Firing)) && !u.outdated(s.Signal, p) {
			u.about[p.alert.id] = p.about
			better[p.alert.id] = append(better[p.alert.id], s)
		}
	}
	relocated, err := u.relocate(ctx, better)
	if err != nil {
		return err
	}
	changes := &pgx.Batch{}
	dropped := 0
	for _, s := range signals {
		p := before[s.Fingerprint]
		if u.outdated(s.Signal, p) {
			continue
		}
		keepText := false
		if a, ok := relocated[s.Fingerprint]; ok {
			p.alert = a
		} else if p.moved(s) {
			p.alert = nil
		} else {
			keepText = p.alert != nil && s.silent(p.about)
		}
		alert, err := u.alertOf(ctx, s, p, changes)
		if err != nil {
			return err
		}
		if alert == nil {
			dropped++
			continue
		}
		u.touched[alert.id] = true
		if err := u.save(changes, alert, s.Signal, keepText); err != nil {
			return err
		}
	}
	if dropped > 0 {
		u.Log.Info("Too many alerts of a receiver are firing, so that new ones are left out", "receiver", u.receiver, "limit", maxOpen, "leftOut", dropped)
	}
	if changes.Len() > 0 {
		if err := u.tx.SendBatch(ctx, changes).Close(); err != nil {
			return err
		}
	}
	return u.finish(ctx)
}

// load reads the alerts that the signals can be in.
func (u *update) load(ctx context.Context, signals []placed) (map[string]previous, error) {
	fingerprints, keys := make([]string, 0, len(signals)), make([][]byte, 0, len(signals))
	for _, s := range signals {
		fingerprints, keys = append(fingerprints, s.Fingerprint), append(keys, []byte(groupKey(u.receiver, s)))
	}
	before := map[string]previous{}
	rows, err := u.tx.Query(ctx, `SELECT DISTINCT ON (s.fingerprint) s.fingerprint, s.state, s.state_at, s.ends_at, s.last_seen_at, a.id, a.group_key, a.ended_at,
			coalesce(a.cluster_id, 0), a.namespace, a.api_group, a.kind, a.name
		FROM alert_signals s JOIN alerts a ON a.id = s.alert_id
		WHERE a.receiver = $1 AND s.fingerprint = ANY($2)
		ORDER BY s.fingerprint, s.state = 'firing' DESC, s.last_seen_at DESC, a.ended_at IS NULL DESC, a.ended_at DESC, a.id`, u.receiver, fingerprints)
	if err != nil {
		return nil, err
	}
	var fingerprint, id string
	var key []byte
	var ended *time.Time
	var p previous
	_, err = pgx.ForEachRow(rows, []any{&fingerprint, &p.state, &p.stateAt, &p.ends, &p.lastSeen, &id, &key, &ended, &p.about.cluster, &p.about.workload.Namespace, &p.about.workload.Group, &p.about.workload.Kind, &p.about.workload.Name}, func() error {
		p.alert = u.known(id, string(key), ended)
		keys = append(keys, []byte(p.alert.key))
		before[fingerprint] = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return before, u.loadKeys(ctx, keys)
}

// loadKeys reads the alerts with these keys that fire or can fire again.
func (u *update) loadKeys(ctx context.Context, keys [][]byte) error {
	var id string
	var key []byte
	var ended *time.Time
	rows, err := u.tx.Query(ctx, `SELECT id, group_key, ended_at FROM alerts
		WHERE receiver = $1 AND group_key = ANY($2) AND (ended_at IS NULL OR ended_at > $3)`, u.receiver, keys, u.now.Add(-ReopenWithin))
	if err != nil {
		return err
	}
	_, err = pgx.ForEachRow(rows, []any{&id, &key, &ended}, func() error {
		u.known(id, string(key), ended)
		return nil
	})
	return err
}

func (u *update) known(id, key string, ended *time.Time) *alert {
	a := u.alerts[id]
	if a == nil {
		a = &alert{id: id, key: key}
		if ended != nil {
			a.ended = new(*ended)
		}
		u.alerts[id] = a
	}
	switch other := u.recent[key]; {
	case a.ended == nil:
		u.open[key] = a
	case u.canReopen(a) && (other == nil || other.ended.Before(*a.ended)):
		u.recent[key] = a
	}
	return a
}

func (u *update) canReopen(a *alert) bool {
	return a.ended != nil && a.ended.After(u.now.Add(-ReopenWithin))
}

// outdated tells whether something newer is known already.
func (u *update) outdated(s integration.Signal, p previous) bool {
	at := stateTime(s)
	switch {
	case p.alert == nil:
		return false
	case !s.At.IsZero() || s.State == integration.Resolved:
		return p.stateAt != nil && !at.IsZero() && at.Before(*p.stateAt)
	case p.state != string(integration.Resolved) || s.StartsAt == nil || p.ends == nil:
		return false
	}
	// It only says since when it fires, and that is before the end that is known. Either it
	// was on its way for long, or some part of the service doesn't know of the end. Only
	// that part repeats it.
	return !s.StartsAt.After(*p.ends) && u.now.Sub(p.lastSeen) < lateFor
}

// alertOf returns the alert that a signal belongs to, or nil if there are too many.
func (u *update) alertOf(ctx context.Context, s placed, p previous, changes *pgx.Batch) (*alert, error) {
	key := groupKey(u.receiver, s)
	// A signal that fires stays in its alert, also when its group or its workload is another
	// one now.
	if p.alert != nil {
		if p.alert.ended == nil || s.State != integration.Firing {
			return p.alert, nil
		}
		if u.canReopen(p.alert) {
			key = p.alert.key
		}
	}
	return u.alertFor(ctx, key, s, changes)
}

// alertFor returns the alert with a key for a signal, or nil if there are too many.
func (u *update) alertFor(ctx context.Context, key string, s placed, changes *pgx.Batch) (*alert, error) {
	existing := cmp.Or(u.open[key], u.recent[key])
	if existing != nil && (existing.ended == nil || s.State != integration.Firing) {
		return existing, nil
	}
	if err := u.countOpen(ctx); err != nil {
		return nil, err
	}
	if s.State == integration.Firing {
		if u.opened >= maxOpen {
			return nil, nil
		}
		u.opened++
	}
	if existing != nil {
		existing.ended, u.open[key] = nil, existing
		return existing, nil
	}
	a := &alert{id: "alt_" + strings.ToLower(rand.Text()), key: key}
	opened := u.now
	if s.StartsAt != nil && s.StartsAt.Before(opened) {
		opened = *s.StartsAt
	}
	if s.State == integration.Firing {
		u.open[key] = a
	} else {
		// Only its end came. It is kept, so that its beginning isn't news when it comes late.
		a.ended = &u.now
		u.recent[key] = a
	}
	u.alerts[a.id] = a
	// Generation 0 is one that never fired yet. finish does the rest for all alerts.
	changes.Queue(`INSERT INTO alerts (id, receiver, group_key, cluster_id, namespace, api_group, kind, name, unmatched,
			state, severity, title, generation, opened_at, ended_at, last_seen_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'resolved', $10, $11, 0, $12, $12, $13)`,
		a.id, u.receiver, []byte(key), s.cluster, s.workload.Namespace, s.workload.Group, s.workload.Kind, s.workload.Name, s.unmatched,
		s.Severity, s.Title, opened, u.now)
	return a, nil
}

// countOpen makes sure that opened is known.
func (u *update) countOpen(ctx context.Context) error {
	if u.opened >= 0 {
		return nil
	}
	return u.tx.QueryRow(ctx, "SELECT count(*) FROM alerts WHERE receiver = $1 AND ended_at IS NULL", u.receiver).Scan(&u.opened)
}

// save changes a signal of an alert. With keepText, one that is there already keeps its
// title, description and link.
func (u *update) save(changes *pgx.Batch, a *alert, s integration.Signal, keepText bool) error {
	labels := s.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	encoded, err := json.Marshal(labels)
	if err != nil {
		return err
	}
	var at *time.Time
	if t := stateTime(s); !t.IsZero() {
		at = &t
	}
	if s.Restricted {
		// Nothing of what was known before may stay.
		changes.Queue("UPDATE alerts SET severity = $2, title = $3, description = '', source_url = '' WHERE id = $1", a.id, string(s.Severity), s.Title)
	}
	ends := s.EndsAt
	if s.State == integration.Resolved && ends == nil {
		ends = cmp.Or(at, &u.now)
	}
	changes.Queue(`INSERT INTO alert_signals AS s (alert_id, fingerprint, state, severity, title, description, labels, source_url,
			starts_at, ends_at, state_at, last_seen_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (alert_id, fingerprint) DO UPDATE SET
			longest_gap = CASE WHEN s.state = 'firing' AND $3 = 'firing' THEN greatest(s.longest_gap, $12 - s.last_seen_at) ELSE s.longest_gap END,
			state = $3, severity = $4, labels = $7, title = CASE WHEN $13 THEN s.title ELSE $5 END,
			description = CASE WHEN $13 THEN s.description ELSE $6 END, source_url = CASE WHEN $13 THEN s.source_url ELSE $8 END,
			starts_at = coalesce($9, s.starts_at), ends_at = $10, state_at = $11, last_seen_at = $12, seen_count = s.seen_count + 1`,
		a.id, s.Fingerprint, string(s.State), string(s.Severity), s.Title, s.Description, encoded, s.SourceURL, s.StartsAt, ends, at, u.now, keepText)
	return nil
}

// finish makes the alerts that were touched agree with their signals.
func (u *update) finish(ctx context.Context) error {
	if len(u.touched) == 0 {
		return nil
	}
	ids := make([]string, 0, len(u.touched))
	for id := range u.touched {
		ids = append(ids, id)
	}
	_, err := u.tx.Exec(ctx, `DELETE FROM alert_signals s USING (
			SELECT alert_id, fingerprint, row_number() OVER (PARTITION BY alert_id ORDER BY state = 'firing' DESC, last_seen_at DESC, fingerprint) AS n
			FROM alert_signals WHERE alert_id = ANY($1)
		) o WHERE s.alert_id = o.alert_id AND s.fingerprint = o.fingerprint AND o.n > $2`, ids, maxSignals)
	if err != nil {
		return err
	}
	// The worst signal gives the alert its title. Of an alert that ended, the last one stays.
	rows, err := u.tx.Query(ctx, `WITH old AS (SELECT * FROM alerts WHERE id = ANY($1)),
		signals AS (
			SELECT alert_id, bool_or(state = 'firing') AS firing, bool_or(state = 'lost') AS lost, max(last_seen_at) AS seen,
				max(ends_at) AS ended
			FROM alert_signals WHERE alert_id = ANY($1) GROUP BY alert_id
		), worst AS (
			SELECT DISTINCT ON (alert_id) alert_id, severity, title, description, source_url FROM alert_signals WHERE alert_id = ANY($1)
			ORDER BY alert_id, state = 'firing' DESC, array_position(ARRAY['critical', 'warning', 'unknown', 'info'], severity), starts_at, fingerprint
		)
		UPDATE alerts a SET
			state = CASE WHEN s.firing THEN 'firing' WHEN s.lost THEN 'lost' ELSE 'resolved' END,
			ended_at = CASE WHEN s.firing THEN NULL WHEN old.ended_at IS NOT NULL AND old.generation > 0 THEN old.ended_at
				WHEN s.lost THEN $2 ELSE greatest(least(coalesce(s.ended, $2), $2), old.opened_at) END,
			generation = CASE WHEN s.firing AND old.ended_at IS NOT NULL THEN old.generation + 1 ELSE greatest(old.generation, 1) END,
			last_seen_at = s.seen,
			severity = CASE WHEN s.firing OR old.generation = 0 THEN w.severity ELSE old.severity END,
			title = CASE WHEN s.firing OR old.generation = 0 THEN w.title ELSE old.title END,
			description = CASE WHEN s.firing OR old.generation = 0 THEN w.description ELSE old.description END,
			source_url = CASE WHEN s.firing OR old.generation = 0 THEN w.source_url ELSE old.source_url END
		FROM old JOIN signals s ON s.alert_id = old.id JOIN worst w ON w.alert_id = old.id LEFT JOIN clusters c ON c.id = old.cluster_id
		WHERE a.id = old.id
		RETURNING a.id, a.state, a.title, a.severity, a.generation, coalesce(c.name, ''), a.namespace, a.api_group, a.kind, a.name,
			s.firing AND old.ended_at IS NOT NULL, NOT s.firing AND old.ended_at IS NULL`, ids, u.now)
	if err != nil {
		return err
	}
	var events []audit.Event
	var id, state, title, severity string
	var generation int
	var o audit.Object
	var fired, ended bool
	_, err = pgx.ForEachRow(rows, []any{&id, &state, &title, &severity, &generation, &o.Cluster, &o.Namespace, &o.Group, &o.Kind, &o.Name, &fired, &ended}, func() error {
		o.Type, o.ID = audit.TypeAlert, id
		if fired || u.moved[id] {
			events = append(events, u.event(audit.AlertFired, o, title, severity, string(integration.Firing), generation))
		}
		if ended {
			events = append(events, u.event(audit.AlertResolved, o, title, severity, state, generation))
		}
		delete(u.moved, id)
		return nil
	})
	if err != nil {
		return err
	}
	for _, e := range events {
		if err := audit.Record(ctx, u.tx, e); err != nil {
			return err
		}
	}
	return nil
}

func (u *update) event(action audit.Action, o audit.Object, title, severity, state string, generation int) audit.Event {
	return audit.Event{
		Actor: actor.Actor{Kind: actor.System, Name: "sartor", Origin: actor.OriginAPI}, Action: action, Object: o, Result: audit.Succeeded,
		Details: map[string]any{"receiver": u.receiver, "title": title, "severity": severity, "state": state, "generation": generation},
	}
}

// left records that a cluster has nothing to do with an alert any more. For it, that is the
// end.
func (u *update) left(ctx context.Context, id string) error {
	o := audit.Object{Type: audit.TypeAlert, ID: id}
	var title, severity string
	var generation int
	err := u.tx.QueryRow(ctx, `SELECT c.name, a.namespace, a.api_group, a.kind, a.name, a.title, a.severity, a.generation
		FROM alerts a JOIN clusters c ON c.id = a.cluster_id WHERE a.id = $1`, id).
		Scan(&o.Cluster, &o.Namespace, &o.Group, &o.Kind, &o.Name, &title, &severity, &generation)
	if err != nil {
		return err
	}
	return audit.Record(ctx, u.tx, u.event(audit.AlertResolved, o, title, severity, "lost", generation))
}

// groupKey is the same for signals that belong together.
func groupKey(receiver string, s placed) string {
	group := cmp.Or(s.GroupKey, s.Labels[labelAlertName], s.Title)
	if s.Restricted {
		group = s.Fingerprint
	}
	hash := sha256.Sum256(fmt.Appendf(nil, "%q %q", receiver, group))
	return string(hash[:halfKey]) + placeKey(s.place)
}

func (u *update) incident(ctx context.Context, s integration.Signal) error {
	var at *time.Time
	if t := stateTime(s); !t.IsZero() {
		at = &t
	}
	started := cmp.Or(s.StartsAt, at, &u.now)
	var ended *time.Time
	// The end of one whose state isn't known is that of what is known about it, so that it
	// isn't open and is deleted like others. Incident.EndedAt doesn't have it.
	if s.State != integration.Firing {
		ended = cmp.Or(s.EndsAt, at, &u.now)
	}
	// Changing one that is over doesn't move its end. At the same time, private wins.
	keep := s.State == integration.Resolved && s.EndsAt == nil
	// What is listed again and again is only saved when it has news, or so that it isn't
	// stale.
	_, err := u.tx.Exec(ctx, `INSERT INTO incidents AS i (id, receiver, external_id, state, severity, title, source_url, restricted,
			started_at, ended_at, state_at, last_seen_at, account)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $16)
		ON CONFLICT (receiver, external_id) DO UPDATE SET
			state = $4, severity = $5, title = $6, source_url = $7, restricted = $8, alert_id = CASE WHEN NOT $8 THEN i.alert_id END,
			started_at = least(i.started_at, $9), state_at = $11, last_seen_at = $12,
			ended_at = CASE WHEN $13 AND i.state = 'resolved' THEN i.ended_at ELSE $10 END,
			account = CASE $16 WHEN '' THEN i.account ELSE $16 END
		WHERE (i.state_at IS NULL OR $11::timestamptz IS NULL OR $11 > i.state_at OR $11 = i.state_at AND ($8 OR NOT i.restricted))
			AND NOT ($14 AND (i.state, i.severity, i.title, i.source_url, i.restricted, i.state_at) IS NOT DISTINCT FROM ($4, $5, $6, $7, $8, $11)
				AND $16 IN ('', i.account)
				AND i.last_seen_at > $12::timestamptz - $15::interval)`,
		"inc_"+strings.ToLower(rand.Text()), u.receiver, s.Fingerprint, string(s.State), string(s.Severity), s.Title, s.SourceURL, s.Restricted,
		started, ended, at, u.now, keep, u.listed, staleAfter/2, u.account)
	if err != nil {
		return err
	}
	return u.link(ctx, s)
}
