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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/messages"
	"github.com/sartorproj/sartor/internal/visible"
)

// severities begin with the worst.
var severities = []string{"critical", "warning", "unknown", "info"}

func worse(a, b string) bool { return slices.Index(severities, a) < slices.Index(severities, b) }

const (
	// batch is how many alerts are looked at before new ones are searched, so that a
	// critical one doesn't wait for all others.
	batch = 100
	// recent is how long an alert that ended is looked at. Later nothing changes any more,
	// unless people still think that it fires.
	recent = "1 day"
	// news is how long ago an alert can have ended for people to hear of it only then.
	news = 10 * time.Minute
	// flapping is how often an alert fires, with only short breaks, until people don't hear
	// of each time any more.
	flapping = 4
	// retry is when an alert is tried again after something went wrong with it.
	retry = 30 * time.Second
)

// lockSQL lets one server at a time decide what is told, because the limits count for all
// of them. The lock ends with the transaction, also when the server dies.
const lockSQL = "SELECT pg_advisory_xact_lock(hashtextextended('sartor alert messages', 0))"

// Run looks for new and changed alerts until ctx ends. All servers can do that at the same
// time: everything about an alert is in one transaction, which first looks whether another
// one was faster.
func (t *Troubleshooter) Run(ctx context.Context) {
	failing := false
	for {
		more, err := t.route(ctx)
		if err != nil && ctx.Err() == nil && !failing {
			t.Log.Error(err, "Could not look for alerts, trying again")
		}
		failing = err != nil
		wait := t.timing.look/2 + rand.N(t.timing.look)
		if more && err == nil {
			wait = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// route looks at the alerts that changed or are due, the worst first. more is true when
// there can be others.
func (t *Troubleshooter) route(ctx context.Context) (more bool, err error) {
	now := time.Now()
	skip := []string{}
	for id, until := range t.failed {
		if until.After(now) {
			skip = append(skip, id)
		} else {
			delete(t.failed, id)
		}
	}
	var ids []string
	err = t.DB.Query(ctx, func(rows pgx.Rows) error {
		var id string
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, `SELECT a.id FROM alerts a LEFT JOIN alert_watches w ON w.alert_id = a.id
		WHERE a.generation > 0 AND a.id <> ALL ($1) AND (w.due_at <= now()
			OR (a.ended_at IS NULL OR a.ended_at > now() - $2::interval) AND (w.alert_id IS NULL OR w.seen <> `+seenSQL+`)
			OR a.ended_at IS NOT NULL AND a.id IN (SELECT alert_id FROM alert_notices WHERE state = 'firing'))
		ORDER BY array_position($3::text[], a.severity), a.opened_at, a.id LIMIT $4`, skip, recent, severities, batch)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		err := t.DB.InTx(ctx, func(tx pgx.Tx) error { return t.look(ctx, tx, id) })
		if ctx.Err() != nil || errors.Is(err, database.ErrUnavailable) {
			return false, cmp.Or(ctx.Err(), err)
		}
		if err != nil {
			t.Log.Error(err, "Could not tell about an alert, trying again later", "alert", id)
			t.failed[id] = now.Add(retry)
		}
	}
	return len(ids) == batch, t.storms(ctx)
}

// look does what is due for one alert.
func (t *Troubleshooter) look(ctx context.Context, tx pgx.Tx, id string) error {
	if _, err := tx.Exec(ctx, lockSQL); err != nil {
		return err
	}
	var seen, place string
	var generation int32
	var waitUntil time.Time
	var due bool
	err := tx.QueryRow(ctx, "SELECT seen, place, generation, wait_until, coalesce(due_at <= clock_timestamp(), false) FROM alert_watches WHERE alert_id = $1 FOR UPDATE", id).
		Scan(&seen, &place, &generation, &waitUntil, &due)
	first := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !first {
		return err
	}
	a, err := subjectOf(ctx, tx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || !first && a.seen == seen && !due {
		return err
	}
	if first || a.generation != generation || a.place != place {
		if first || a.generation != generation {
			waitUntil = a.now.Add(t.timing.patience)
		}
		if err := t.begin(ctx, tx, a, waitUntil); err != nil {
			return err
		}
	}
	next, err := t.tell(ctx, tx, a, waitUntil)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE alert_watches SET seen = $2, due_at = $3 WHERE alert_id = $1", id, a.seen, next)
	return err
}

// begin starts to collect evidence for an alert that is new, fires again or has another
// workload now. What is known about the one before is of no use.
func (t *Troubleshooter) begin(ctx context.Context, tx pgx.Tx, a *subject, waitUntil time.Time) error {
	if _, err := tx.Exec(ctx, `INSERT INTO alert_watches (alert_id, seen, place, generation, started_at, wait_until) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (alert_id) DO UPDATE SET seen = $2, place = $3, generation = $4, started_at = $5, wait_until = $6`,
		a.id, a.seen, a.place, a.generation, a.started, waitUntil); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM alert_evidence WHERE alert_id = $1", a.id); err != nil {
		return err
	}
	if a.name == "" || a.clusterID == nil {
		_, err := tx.Exec(ctx, "DELETE FROM jobs WHERE kind = $1 AND key = $2", evidenceKind, a.id)
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO jobs (kind, key, cluster_id, version) VALUES ($1, $2, $3, $4)
		ON CONFLICT (kind, key) DO UPDATE SET cluster_id = $3, version = $4, run_at = now(), failures = 0`, evidenceKind, a.id, *a.clusterID, a.version())
	return err
}

// notice is what a destination was told about an alert.
type notice struct {
	target
	toldAt     *time.Time
	storm      *int64
	generation int32
	state      string
	severity   string
	signals    int
}

// tell writes the messages about an alert. It returns when to come back, if a message has
// to wait for the evidence.
func (t *Troubleshooter) tell(ctx context.Context, tx pgx.Tx, a *subject, waitUntil time.Time) (*time.Time, error) {
	notices, err := noticesOf(ctx, tx, a.id)
	if err != nil {
		return nil, err
	}
	if len(notices) == 0 && a.ended != nil && a.now.Sub(*a.ended) > news {
		return nil, nil // It only has evidence, for who looks it up.
	}
	e, err := evidenceOf(ctx, tx, a)
	if err != nil {
		return nil, err
	}
	if len(notices) == 0 && !e.Complete && a.now.Before(waitUntil) {
		return &waitUntil, nil
	}
	routes, err := readRoutes(ctx, tx, "WHERE enabled")
	if err != nil {
		return nil, err
	}
	// This is read after a.seen, so that the router comes back for what changes in between.
	labels, err := t.signals(ctx, tx, a)
	if errors.Is(err, alerts.ErrNotFound) {
		return nil, nil // It moved or was deleted right now.
	}
	if err != nil {
		return nil, err
	}
	// Who was told hears how it goes on, also when the routes are others now. Nobody else
	// has to hear that it is over.
	var targets []target
	if len(notices) == 0 || a.isFiring() {
		targets = t.targetsOf(routes, a, labels)
	}
	for _, to := range targets {
		if !slices.ContainsFunc(notices, func(n *notice) bool { return n.Destination == to.Destination }) {
			notices = append(notices, &notice{target: to})
		}
	}
	var content integration.Message
	if len(notices) > 0 {
		content = t.message(a, e)
	}
	for _, n := range notices {
		if err := t.notify(ctx, tx, a, n, content); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func noticesOf(ctx context.Context, tx pgx.Tx, alert string) ([]*notice, error) {
	rows, err := tx.Query(ctx, `SELECT integration, destination, route, fallback, told_at, storm_id, generation, state, severity, signals
		FROM alert_notices WHERE alert_id = $1 ORDER BY integration, destination`, alert)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*notice, error) {
		n := &notice{}
		var fallback []byte
		err := row.Scan(&n.Integration, &n.Channel, &n.route, &fallback, &n.toldAt, &n.storm, &n.generation, &n.state, &n.severity, &n.signals)
		if err == nil && fallback != nil {
			err = json.Unmarshal(fallback, &n.fallback)
		}
		return n, err
	})
}

// signals counts those of an alert and returns their labels. The alert can still have some
// that ended before it was known what it is about. They can be from another namespace, so
// messages don't count them and routes don't look at them.
func (t *Troubleshooter) signals(ctx context.Context, tx pgx.Tx, a *subject) ([]map[string]string, error) {
	all, err := t.Alerts.Get(ctx, visible.Everything(), a.id)
	if err != nil {
		return nil, err
	}
	own := visible.Everything()
	if a.cluster != "" {
		place := access.Place{Clusters: []string{a.cluster}}
		if a.namespace != "" {
			place.Namespaces = []string{a.namespace}
		}
		own = access.In(place)
	}
	seen, err := t.Alerts.Get(ctx, own, a.id)
	if err != nil {
		return nil, err
	}
	var labels []map[string]string
	a.signals, a.firing = 0, 0
	for _, s := range all.Signals {
		switch {
		case s.State == stateFiring:
			a.firing++
		case !slices.ContainsFunc(seen.Signals, func(o alerts.Signal) bool { return o.Fingerprint == s.Fingerprint }):
			continue
		}
		a.signals++
		labels = append(labels, s.Labels)
	}
	if all.SignalCount > len(all.Signals) {
		// Only the worst ones are here, but people should know how many there are.
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM alert_signals WHERE alert_id = $1 AND state = 'firing'", a.id).Scan(&a.firing); err != nil {
			return nil, err
		}
		a.signals = max(a.firing, seen.SignalCount)
	}
	if len(labels) == 0 {
		// It isn't known what they were about, for example because the receiver isn't set up any more.
		for _, s := range all.Signals {
			labels = append(labels, s.Labels)
		}
	}
	return labels, nil
}

// notify brings one destination up to date.
func (t *Troubleshooter) notify(ctx context.Context, tx pgx.Tx, a *subject, n *notice, content integration.Message) error {
	known := n.generation > 0
	again := known && a.generation > n.generation
	gotWorse := known && a.isFiring() && worse(a.severity, n.severity)
	held := n.toldAt == nil
	// One that is only in a summary stays there until there is news about it.
	if known && held && !again && !gotWorse {
		_, err := tx.Exec(ctx, "UPDATE alert_notices SET state = $4 WHERE alert_id = $1 AND integration = $2 AND destination = $3", a.id, n.Integration, n.Channel, a.state)
		return err
	}
	counts := !known || again && a.generation < flapping || held
	critical := a.severity == severityCritical
	var storm *int64
	if counts {
		var err error
		if storm, err = t.stormOf(ctx, tx, n.target, critical); err != nil {
			return err
		}
	}
	told, err := t.send(ctx, tx, a, n, content, storm != nil, again, gotWorse)
	if err != nil {
		return err
	}
	signals := n.signals
	// There can be fewer, when some turn out to be about other workloads.
	if again || !known || a.signals < signals || a.signals >= 2*signals {
		signals = a.signals
	}
	severity := a.severity
	if known && !worse(a.severity, n.severity) && (!again || a.generation > flapping) {
		severity = n.severity // So that nobody hears twice that it became critical.
	}
	fallback, err := json.Marshal(n.fallback)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO alert_notices AS o (alert_id, integration, destination, route, fallback, told_at, storm_id, generation, state, severity, signals, critical)
		VALUES ($1, $2, $3, $4, NULLIF($5::jsonb, 'null'), $6, $7, $8, $9, $10, $11, $13)
		ON CONFLICT (alert_id, integration, destination) DO UPDATE SET told_at = $6, storm_id = CASE WHEN $12 THEN $7 ELSE o.storm_id END,
			in_summary = o.in_summary AND NOT $12,
			counted_at = CASE WHEN $12 THEN now() ELSE o.counted_at END,
			critical = CASE WHEN $12 THEN $13 ELSE o.critical END, generation = $8, state = $9, severity = $10, signals = $11`,
		a.id, n.Integration, n.Channel, n.route, string(fallback), told, storm, a.generation, a.state, severity, signals, counts, critical)
	return err
}

// send writes the message for one destination, unless it is part of a storm or fired too often.
// It returns when people were last told.
func (t *Troubleshooter) send(ctx context.Context, tx pgx.Tx, a *subject, n *notice, content integration.Message, inStorm, again, gotWorse bool) (*time.Time, error) {
	m := messages.Message{Key: messageKey("alert/"+a.id, n.Destination), Alert: a.id, To: messages.Destination(n.Destination), Content: content}
	if n.fallback != nil {
		m.Fallback = new(messages.Destination(*n.fallback))
	}
	canUpdate, held := t.canUpdate(n.Destination), n.toldAt == nil
	if a.generation >= flapping && a.isFiring() && !canUpdate {
		m.Content.Text += "\n\nIt has fired " + times(int(a.generation)) + " now. There are no more messages about it until it was quiet for some time, unless its severity gets higher."
	}
	switch {
	case !inStorm && !held && !canUpdate && gotWorse && (!again || a.generation > flapping):
		// Where messages can't be changed, another one with the same key would only be sent
		// for another state. One that still waits can be changed.
		waits := false
		err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM messages WHERE (key = $1 OR starts_with(key, $1 || '#')) AND state = 'pending')", m.Key).Scan(&waits)
		if err != nil {
			return nil, err
		}
		if !waits {
			m.Key = fmt.Sprintf("%s/severity/%d/%s", m.Key, a.generation, a.severity)
		}
		return &a.now, t.messages.Put(ctx, tx, m)
	case !held && !canUpdate && (a.generation > flapping || a.generation == flapping && !a.isFiring()):
		return n.toldAt, nil // It would be one more message each time.
	case !inStorm:
		if err := t.messages.Put(ctx, tx, m); err != nil {
			return nil, err
		}
		return &a.now, t.reply(ctx, tx, a, n, m, again, gotWorse)
	case !held && canUpdate:
		// Nobody hears of a message that only changes.
		return n.toldAt, t.messages.Put(ctx, tx, m)
	}
	return n.toldAt, nil
}

// reply says in the thread of a message what people should hear of. A message that only
// changes makes no sound.
func (t *Troubleshooter) reply(ctx context.Context, tx pgx.Tx, a *subject, n *notice, m messages.Message, again, gotWorse bool) error {
	if n.toldAt == nil {
		return nil
	}
	say := func(what, title string, state integration.State) error {
		return t.messages.Put(ctx, tx, messages.Message{
			Key: fmt.Sprintf("%s/reply/%d/%s", m.Key, a.generation, what), Alert: a.id, To: m.To, Fallback: m.Fallback, ReplyTo: m.Key,
			Content: integration.Message{State: state, Title: title},
		})
	}
	ended := !a.isFiring() && (again || n.state == stateFiring)
	higher := ""
	if gotWorse {
		higher = ". Its severity is " + a.severity + " now"
	}
	switch {
	case gotWorse && (!again || a.generation > flapping):
		return say("severity-"+a.severity, "The severity is "+a.severity+" now", integration.NoState)
	case a.generation > flapping || a.generation == flapping && !again:
		return nil
	case a.generation == flapping:
		return say("again", "It has fired "+times(flapping)+" now"+higher+". From now on only the message itself changes, unless the severity gets higher", integration.NoState)
	case ended && a.state == stateLost:
		return say("lost", "Nobody reports this alert any more, so it isn't known whether it is over", integration.UnknownState)
	case ended:
		return say("resolved", "It is over after "+length(a.ended.Sub(a.started)), integration.Resolved)
	case !a.isFiring():
		return nil
	case again || n.state != stateFiring:
		return say("again", "It fires again"+higher, integration.Firing)
	case n.signals > 0 && a.signals >= 2*n.signals:
		return say(fmt.Sprintf("signals-%d", a.signals), fmt.Sprintf("There are %d alerts in this group now", a.signals), integration.NoState)
	}
	return nil
}

func (t *Troubleshooter) canUpdate(d Destination) bool {
	m, ok := integration.Find[integration.Messenger](t.Integrations, d.Integration)
	return ok && m.Limits().CanUpdate
}

// messageKey stays the same for what a message is about and where it goes.
func messageKey(about string, d Destination) string {
	channel := url.PathEscape(d.Channel)
	if len(channel) > 200 {
		sum := sha256.Sum256([]byte(d.Channel))
		channel = hex.EncodeToString(sum[:])
	}
	return about + "/" + url.PathEscape(d.Integration) + "/" + channel
}
