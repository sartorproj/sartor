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
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/messages"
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
	failing, ready := false, false
	for {
		var more bool
		var err error
		if !ready {
			err = t.DB.InTx(ctx, func(tx pgx.Tx) error { return lookAgain(ctx, tx) })
			ready = err == nil
		}
		if err == nil {
			more, err = t.route(ctx)
		}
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

// lookAgain lets the router look at all alerts that fire or are in a summary that goes on,
// because they can have other destinations now: a route changed, or the settings of a server
// that starts.
func lookAgain(ctx context.Context, tx pgx.Tx) error {
	// An alert that is looked at right now would else keep what the router knew before.
	if _, err := tx.Exec(ctx, lockSQL); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `WITH again AS (
			SELECT w.alert_id FROM alert_watches w JOIN alerts a ON a.id = w.alert_id WHERE a.ended_at IS NULL
				OR a.id IN (SELECT n.alert_id FROM alert_notices n JOIN alert_storms s ON s.id = n.storm_id WHERE s.refresh_at IS NOT NULL)
			ORDER BY w.alert_id FOR UPDATE OF w
		)
		UPDATE alert_watches w SET due_at = now() FROM again WHERE w.alert_id = again.alert_id`)
	return err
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
	if len(ids) == batch {
		return true, nil // A summary would say what others among them were like before.
	}
	return false, t.storms(ctx)
}

// look does what is due for one alert.
func (t *Troubleshooter) look(ctx context.Context, tx pgx.Tx, id string) error {
	if _, err := tx.Exec(ctx, lockSQL); err != nil {
		return err
	}
	// It can't turn out to be about something else before the messages are written. Else they
	// could have the evidence of one workload and go to the destinations of another.
	if _, err := placeOf(ctx, tx, id, "FOR SHARE"); err != nil {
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
	// firing is the most signals that fired since people heard that it fires.
	firing int
	// moved is true when no route names the destination any more, for example because the
	// workload is known now and has a route of its own.
	moved bool
}

// tell writes the messages about an alert. It returns when to come back, if a message has
// to wait for the evidence.
func (t *Troubleshooter) tell(ctx context.Context, tx pgx.Tx, a *subject, waitUntil time.Time) (*time.Time, error) {
	notices, err := noticesOf(ctx, tx, a.id)
	if err != nil {
		return nil, err
	}
	if len(notices) == 0 && !a.isFiring() {
		return nil, nil // Nobody heard that it fired. It only has evidence, for who looks it up.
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
	labels, firing, err := t.Alerts.LabelsOf(ctx, tx, alerts.Alert{
		ID: a.id, Receiver: a.receiver, Cluster: a.cluster, Namespace: a.namespace, Unmatched: a.unmatched,
	})
	if err != nil {
		return nil, err
	}
	a.signals, a.firing = len(labels), firing
	targets := t.targetsOf(routes, a, labels)
	// Who was told hears how it goes on, but only those whom a route still names get details.
	for _, n := range notices {
		n.moved = !slices.ContainsFunc(targets, func(to target) bool { return n.Destination == to.Destination })
	}
	for _, to := range targets {
		if a.isFiring() && !slices.ContainsFunc(notices, func(n *notice) bool { return n.Destination == to.Destination }) {
			notices = append(notices, &notice{target: to})
		}
	}
	var next *time.Time
	content := t.message(a, e)
	for _, n := range notices {
		// One that can't be told doesn't keep the others from it.
		err := pgx.BeginFunc(ctx, tx, func(tx pgx.Tx) error { return t.notify(ctx, tx, a, n, content) })
		if ctx.Err() != nil || errors.Is(err, database.ErrUnavailable) || tx.Conn().IsClosed() {
			return nil, cmp.Or(ctx.Err(), err)
		}
		if err != nil {
			t.Log.Error(err, "Could not tell a destination about an alert, trying again later", "alert", a.id, "destination", n.String())
			next = new(a.now.Add(retry))
			t.failed[a.id] = time.Now().Add(retry)
		}
	}
	return next, nil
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
		err := row.Scan(&n.Integration, &n.Channel, &n.route, &fallback, &n.toldAt, &n.storm, &n.generation, &n.state, &n.severity, &n.firing)
		if err == nil && fallback != nil {
			err = json.Unmarshal(fallback, &n.fallback)
		}
		return n, err
	})
}

// released is true when the summary that an alert was in was closed while it fired. It goes on
// like others.
func (n *notice) released() bool {
	return n.toldAt == nil && n.storm == nil && n.state == stateFiring
}

// severityHeard is the severity that later ones are compared with, to tell what gets worse.
func (n *notice) severityHeard(a *subject) string {
	switch {
	case n.generation == 0:
		return a.severity
	case !a.isFiring():
		return n.severity // Nobody hears that it became worse just before it was over.
	case a.generation <= n.generation && n.severity != severityCritical && !worse(a.severity, n.severity):
		return n.severity // So that nobody hears of each change between those that matter less.
	}
	return a.severity
}

// notify brings one destination up to date.
func (t *Troubleshooter) notify(ctx context.Context, tx pgx.Tx, a *subject, n *notice, content integration.Message) error {
	known := n.generation > 0
	again := known && a.generation > n.generation
	gotWorse := known && a.isFiring() && worse(a.severity, n.severity)
	held := n.toldAt == nil
	critical := a.severity == severityCritical
	released := n.released()
	// One that is only in a summary stays there until there is news about it that belongs here.
	// That it fires again while others hear of it is still news when it comes back.
	if known && held && (n.moved || !released && (!a.isFiring() || !again && !gotWorse)) {
		_, err := tx.Exec(ctx, `UPDATE alert_notices SET state = $4, generation = CASE WHEN $6 THEN generation ELSE $5 END, moved = $6
			WHERE alert_id = $1 AND integration = $2 AND destination = $3`, a.id, n.Integration, n.Channel, a.state, a.generation, n.moved)
		return err
	}
	// No limit counts for one that becomes critical.
	escalates := gotWorse && critical
	counts := !known || again && a.generation < flapping || held || escalates
	var storm *int64
	// People heard that a released one fires, so they also hear when it is over by now.
	if counts && !escalates && (!released || a.isFiring()) {
		var err error
		if storm, err = t.stormOf(ctx, tx, n.target, critical); err != nil {
			return err
		}
	}
	told, err := t.send(ctx, tx, a, n, content, storm != nil, again, gotWorse)
	if err != nil {
		return err
	}
	firing := a.firing
	// Some can turn out to be about other workloads and come back, which isn't news.
	if !again && known && firing < 2*n.firing {
		firing = n.firing
	}
	fallback, err := json.Marshal(n.fallback)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO alert_notices AS o (alert_id, integration, destination, route, fallback, told_at, storm_id, generation, state, severity, signals, critical)
		VALUES ($1, $2, $3, $4, NULLIF($5::jsonb, 'null'), $6, $7, $8, $9, $10, $11, $13)
		ON CONFLICT (alert_id, integration, destination) DO UPDATE SET told_at = $6, storm_id = CASE WHEN $12 THEN $7 ELSE o.storm_id END,
			in_summary = o.in_summary AND NOT $12, moved = $14,
			counted_at = CASE WHEN $12 THEN now() ELSE o.counted_at END,
			critical = CASE WHEN $12 THEN $13 ELSE o.critical END, generation = $8, state = $9, severity = $10, signals = $11`,
		a.id, n.Integration, n.Channel, n.route, string(fallback), told, storm, a.generation, a.state, n.severityHeard(a), firing, counts, critical, n.moved)
	return err
}

// send writes the message for one destination, unless it is part of a storm or fired too often.
// It returns when people were last told.
func (t *Troubleshooter) send(ctx context.Context, tx pgx.Tx, a *subject, n *notice, content integration.Message, inStorm, again, gotWorse bool) (*time.Time, error) {
	m := messages.Message{Key: messageKey("alert/"+a.id, n.Destination), Alert: a.id, To: messages.Destination(n.Destination), Content: content}
	if n.fallback != nil {
		m.Fallback = new(messages.Destination(*n.fallback))
	}
	canUpdate, held := t.limits(n.Destination).CanUpdate, n.toldAt == nil
	var last *said
	if !held && (n.moved || !canUpdate) {
		var err error
		if last, err = lastOf(ctx, tx, m.Key); err != nil {
			return nil, err
		}
	}
	if n.moved {
		m.Content = last.goesOn(content)
	}
	const often = "\n\nIt has fired "
	if a.generation >= flapping && a.isFiring() && !canUpdate && !strings.Contains(m.Content.Text, often) {
		m.Content.Text += often + times(int(a.generation)) + " now. There are no more messages about it until it was quiet for some time, unless its severity gets higher."
	}
	switch {
	case inStorm && !held && canUpdate:
		// Nobody hears of a message that only changes.
		return n.toldAt, t.put(ctx, tx, m)
	case inStorm:
		return n.toldAt, nil
	case gotWorse && last != nil && !canUpdate && (a.generation > flapping || last.State == integration.Firing):
		// Another message with the same key would only be sent for another state. One that
		// still waits can be changed.
		if !last.waits {
			m.Key = fmt.Sprintf("%s/severity/%d", m.Key, a.now.UnixMicro())
		}
		return &a.now, t.put(ctx, tx, m)
	case !held && !canUpdate && (a.generation > flapping || a.generation == flapping && !a.isFiring()):
		return n.toldAt, nil // It would be one more message each time.
	}
	if err := t.put(ctx, tx, m); err != nil {
		return nil, err
	}
	return &a.now, t.reply(ctx, tx, a, n, m, again, gotWorse)
}

// put saves a message. Texts come from others, and one that can't be saved must not keep
// anything else from being told.
func (t *Troubleshooter) put(ctx context.Context, tx pgx.Tx, m messages.Message) error {
	c := &m.Content
	c.Title, c.Text = storable(c.Title), storable(c.Text)
	c.Facts, c.Changes, c.Links = slices.Clone(c.Facts), slices.Clone(c.Changes), slices.Clone(c.Links)
	for i, f := range c.Facts {
		c.Facts[i].Label, c.Facts[i].Value = storable(f.Label), storable(f.Value)
	}
	for i, l := range c.Changes {
		c.Changes[i].Text = storable(l.Text)
	}
	for i, l := range c.Links {
		c.Links[i].URL = storable(l.URL)
	}
	return t.messages.Put(ctx, tx, m)
}

// storable replaces what PostgreSQL can't have in JSON, also written as an escape.
func storable(s string) string {
	return strings.ToValidUTF8(strings.NewReplacer("\x00", "", `\u0000`, "\uFFFD").Replace(s), "\uFFFD")
}

// said is the last message with a key.
type said struct {
	integration.Message
	waits bool
}

// lastOf returns nil if there is none any more.
func lastOf(ctx context.Context, tx pgx.Tx, key string) (*said, error) {
	s := &said{}
	err := tx.QueryRow(ctx, "SELECT content, state = $2 FROM messages WHERE key = $1 OR starts_with(key, $1 || '#') ORDER BY id DESC LIMIT 1", key, messages.Pending).
		Scan(&s.Message, &s.waits)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return s, err
}

// goesOn returns the message for those who get no more details: what they were told already,
// and how the alert is now.
func (s *said) goesOn(now integration.Message) integration.Message {
	m := integration.Message{Title: "An alert that was here before"}
	if s != nil {
		m = s.Message
	}
	m.State, m.Severity, m.Facts = now.State, now.Severity, slices.Clone(m.Facts)
	since := func(f integration.Fact) bool { return f.Label == sinceLabel }
	if i, j := slices.IndexFunc(m.Facts, since), slices.IndexFunc(now.Facts, since); i >= 0 && j >= 0 {
		m.Facts[i] = now.Facts[j]
	}
	// It would stay as it was, and how many there are now is a detail.
	m.Facts = slices.DeleteFunc(m.Facts, func(f integration.Fact) bool { return f.Label == alertsLabel })
	return m
}

// reply says in the thread of a message what people should hear of. A message that only
// changes makes no sound.
func (t *Troubleshooter) reply(ctx context.Context, tx pgx.Tx, a *subject, n *notice, m messages.Message, again, gotWorse bool) error {
	if n.toldAt == nil {
		return nil
	}
	say := func(what, title string, state integration.State) error {
		return t.put(ctx, tx, messages.Message{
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
		return say(fmt.Sprintf("severity-%s-%d", a.severity, a.now.UnixMicro()), "The severity is "+a.severity+" now", integration.NoState)
	case a.generation > flapping || a.generation == flapping && !again:
		return nil
	case a.generation == flapping:
		return say("again", "It has fired "+times(flapping)+" now"+higher+". From now on only the message itself changes, unless the severity gets higher", integration.NoState)
	case ended && a.state == stateLost:
		return say("lost", "Nobody reports this alert any more, so it isn't known whether it is over", integration.UnknownState)
	case ended:
		over := "It is over"
		if !a.aroundEnd {
			over += " after " + length(a.ended.Sub(a.started))
		}
		return say("resolved", over, integration.Resolved)
	case !a.isFiring():
		return nil
	case again || n.state != stateFiring:
		return say("again", "It fires again"+higher, integration.Firing)
	case !n.moved && n.firing > 0 && a.firing >= 2*n.firing:
		return say(fmt.Sprintf("signals-%d", a.firing), fmt.Sprintf("%d alerts in this group fire now", a.firing), integration.NoState)
	}
	return nil
}

// limits are zero for a chat that isn't set up here.
func (t *Troubleshooter) limits(d Destination) (l integration.MessageLimits) {
	if m, ok := integration.Find[integration.Messenger](t.Integrations, d.Integration); ok {
		l = m.Limits()
	}
	return l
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
