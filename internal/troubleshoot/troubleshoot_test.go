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
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
	"github.com/sartorproj/sartor/internal/visible"
)

// chat is an integration for messages that isn't asked for anything in these tests: they
// look at the messages that wait for it.
type chat struct {
	limits    integration.MessageLimits
	noDefault bool
}

func (c *chat) Check(context.Context) error       { return nil }
func (c *chat) Limits() integration.MessageLimits { return c.limits }
func (c *chat) ValidateDestination(d integration.Destination) error {
	if c.noDefault && d.Channel == "" || d.Channel == "wrong" {
		return errors.New("it needs the id of a channel")
	}
	return nil
}

func (c *chat) Post(context.Context, integration.Destination, integration.Message) (integration.Ref, error) {
	return "", nil
}
func (c *chat) Update(context.Context, integration.Ref, integration.Message) error { return nil }

// world has a chat in which messages can be changed, "threads", and one in which they
// can't, "plain". Only threads has a default destination.
type world struct {
	*testing.T
	db     *database.DB
	set    *integration.Set
	routes *Routes
	source *metricstest.Source
	// tailorings are those of all clusters.
	tailorings []autoscalingv1alpha1.Tailoring
	*Troubleshooter
}

func newWorld(t *testing.T) *world { return worldWith(t, databasetest.New(t)) }

func worldWith(t *testing.T, db *database.DB) *world {
	w := &world{T: t, db: db, source: &metricstest.Source{}}
	provider := func(id string, c *chat) integration.Provider {
		return integration.Provider{
			Descriptor: integration.Descriptor{ID: id, Name: id, Kinds: []integration.Kind{integration.Messaging}, Settings: []integration.Setting{{Variable: "SARTOR_X", Required: true}}},
			New:        func(integration.Env, integration.Deps) (integration.Instance, error) { return c, nil },
		}
	}
	w.set = integration.Load([]integration.Provider{
		provider("threads", &chat{limits: integration.MessageLimits{Bytes: 1000, Every: time.Second, CanUpdate: true, CanThread: true}}),
		provider("plain", &chat{limits: integration.MessageLimits{Bytes: 1000, Every: time.Second}, noDefault: true}),
	}, func(string) (string, bool) { return "x", true }, integration.Deps{})
	w.routes = NewRoutes(db, w.set)
	w.Troubleshooter = w.server()
	return w
}

// server returns another server with the same database.
func (w *world) server() *Troubleshooter {
	return New(Options{
		DB: w.db, Integrations: w.set, Alerts: alerts.New(alerts.Options{DB: w.db, Integrations: w.set, Log: logr.Discard()}), Cluster: "home", PublicURL: "https://sartor.example.com", Log: logr.Discard(),
		Tailorings: func(context.Context) ([]autoscalingv1alpha1.Tailoring, error) { return w.tailorings, nil },
		Atelier:    func(context.Context) (*autoscalingv1alpha1.Atelier, error) { return nil, nil },
		Metrics: func(_ context.Context, cluster string, _ *autoscalingv1alpha1.Tailoring) (metrics.Source, string, error) {
			return w.source, cluster, nil
		},
	})
}

func (w *world) exec(sql string, args ...any) {
	w.Helper()
	_, err := w.db.Exec(w.Context(), sql, args...)
	require.NoError(w, err)
}

func (w *world) number(sql string, args ...any) (n int) {
	w.Helper()
	require.NoError(w, w.db.Query(w.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, sql, args...))
	return n
}

// cluster adds one whose agent records changes.
func (w *world) cluster() {
	const name = "east"
	w.Helper()
	w.exec("INSERT INTO clusters (name) VALUES ($1) ON CONFLICT DO NOTHING", name)
	w.exec(`INSERT INTO agents (cluster_id, created_by, registered_at, last_seen_at, capabilities) SELECT id, '{}', now(), now(), ARRAY['recorder.changes/v1'] FROM clusters WHERE name = $1`, name)
	w.exec("INSERT INTO recorders (cluster_id, recording_since) SELECT id, now() - interval '1 day' FROM clusters WHERE name = $1", name)
}

// alert adds one of the Deployment shop/web in east, which began some time ago.
func (w *world) alert(id string, ago time.Duration, change ...string) {
	w.Helper()
	w.exec(`INSERT INTO alerts (id, receiver, group_key, cluster_id, namespace, api_group, kind, name, state, severity, title, description, source_url, opened_at, last_seen_at)
		SELECT $1, 'alertmanager', sha256($1::text::bytea), id, 'shop', 'apps', 'Deployment', 'web', 'firing', 'critical', $1 || ' is wrong', 'Something is wrong',
			'https://alerts.example.com/1', now() - $2::interval, now() FROM clusters WHERE name = 'east'`, id, ago)
	w.signal(id, "first", ago)
	for _, set := range change {
		w.exec("UPDATE alerts SET "+set+" WHERE id = $1", id)
	}
}

func (w *world) signal(alert, fingerprint string, ago time.Duration) {
	w.Helper()
	w.exec(`INSERT INTO alert_signals (alert_id, fingerprint, state, severity, title, labels, starts_at, last_seen_at)
		VALUES ($1, $2, 'firing', 'critical', 'x', '{"team": "payments", "alertname": "x"}', now() - $3::interval, now())`, alert, fingerprint, ago)
}

func (w *world) resolve(id string) {
	w.Helper()
	w.exec("UPDATE alert_signals SET state = 'resolved', ends_at = now() WHERE alert_id = $1", id)
	w.exec("UPDATE alerts SET state = 'resolved', ended_at = now() WHERE id = $1", id)
}

func (w *world) fireAgain(id string) {
	w.Helper()
	w.exec("UPDATE alert_signals SET state = 'firing', starts_at = now(), ends_at = NULL WHERE alert_id = $1", id)
	w.exec("UPDATE alerts SET state = 'firing', ended_at = NULL, generation = generation + 1 WHERE id = $1", id)
}

// look lets the router look once.
func (w *world) look() {
	w.Helper()
	for more := true; more; {
		var err error
		more, err = w.Troubleshooter.route(w.Context())
		require.NoError(w, err)
	}
}

// collect does all jobs that are due.
func (w *world) collect() { w.Helper(); w.collectWith(w.Troubleshooter) }

func (w *world) collectWith(t *Troubleshooter) {
	w.Helper()
	ctx, cancel := context.WithCancel(w.Context())
	pool := t.Pool()
	pool.Poll = 10 * time.Millisecond
	done := make(chan struct{})
	go func() { defer close(done); jobs.NewRunner(t.DB, logr.Discard()).RunPool(ctx, pool) }()
	require.Eventually(w, func() bool {
		return w.number("SELECT count(*) FROM jobs WHERE kind = $1 AND (run_at <= now() OR leased_until > now())", evidenceKind) == 0
	}, 20*time.Second, 10*time.Millisecond)
	cancel()
	<-done
}

// later lets the time pass that a first message waits.
func (w *world) later() {
	w.Helper()
	w.exec("UPDATE alert_watches SET wait_until = now() - interval '1 second', due_at = CASE WHEN due_at IS NOT NULL THEN now() END")
}

// send says that all messages that wait were sent.
func (w *world) send() {
	w.Helper()
	w.exec("UPDATE messages SET state = 'sent', sent_at = coalesce(sent_at, now()), finished_at = now() WHERE state = 'pending'")
}

// waiting returns the messages that wait, as "key: state title", with only the type of the
// key, and sends them.
func (w *world) waiting() (list []string) {
	w.Helper()
	require.NoError(w, w.db.Query(w.Context(), func(rows pgx.Rows) error {
		var key, state, title string
		err := rows.Scan(&key, &state, &title)
		list = append(list, strings.TrimSpace(key+": "+strings.TrimSpace(state+" "+title)))
		return err
	}, "SELECT regexp_replace(regexp_replace(key, '#.*', '#'), '[0-9]{16}', 'N'), content->>'State', content->>'Title' FROM messages WHERE state = 'pending' ORDER BY id"))
	w.send()
	return list
}

func (w *world) content(key string) (m integration.Message) {
	w.Helper()
	require.NoError(w, w.db.Query(w.Context(), func(rows pgx.Rows) error { return rows.Scan(&m) },
		"SELECT content FROM messages WHERE key = $1 OR starts_with(key, $1 || '#') ORDER BY id DESC LIMIT 1", key))
	return m
}

func (w *world) evidence(id string) *Evidence {
	w.Helper()
	e, found, err := w.Evidence(w.Context(), visible.Everything(), id)
	require.NoError(w, err)
	require.True(w, found)
	return e
}

func (w *world) change(kind clusterchanges.Kind, ago time.Duration, reason, message, fields string) {
	w.Helper()
	object := "Deployment"
	if kind == clusterchanges.KubernetesEvent {
		object = "Pod"
	}
	w.exec(`INSERT INTO cluster_changes (cluster_id, change_id, at, kind, object_group, object_kind, object_namespace, object_name,
			workload_group, workload_kind, workload_name, reason, message, fields)
		SELECT id, $1, now() - $2::interval, $3, 'apps', $4, 'shop', 'web', 'apps', 'Deployment', 'web', $5, $6, $7::jsonb FROM clusters WHERE name = 'east'`,
		uuid.NewString(), ago, string(kind), object, reason, message, fields)
}

const firstMessage = "alert/a/threads/"

func TestRouter(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.alert("a", time.Minute)
	w.look()
	assert.Empty(t, w.waiting(), "it waits for the evidence")
	assert.Equal(t, Pending, w.evidence("a").Changes.Status)
	w.collect()
	w.look()
	assert.Equal(t, []string{firstMessage + ": firing a is wrong"}, w.waiting())
	assert.Equal(t, Ready, w.evidence("a").Changes.Status)
	assert.Equal(t, "https://sartor.example.com/alerts/a", w.content(firstMessage).Links[0].URL)

	for range 3 {
		w.look()
		w.exec("UPDATE alerts SET last_seen_at = now()")
	}
	assert.Empty(t, w.waiting(), "nothing is new")

	w.signal("a", "second", 0)
	w.look()
	assert.Equal(t, []string{firstMessage + ": firing a is wrong", firstMessage + "/reply/1/signals-2: 2 alerts in this group fire now"}, w.waiting())

	w.exec("UPDATE alerts SET severity = 'warning'")
	w.look()
	assert.Equal(t, []string{firstMessage + ": firing a is wrong"}, w.waiting(), "nobody has to hear that it is less bad")
	w.exec("UPDATE alerts SET severity = 'critical'")
	w.look()
	assert.Equal(t, []string{firstMessage + ": firing a is wrong", firstMessage + "/reply/1/severity-critical-N: The severity is critical now"}, w.waiting())

	w.resolve("a")
	w.look()
	assert.Equal(t, []string{firstMessage + ": resolved a is wrong", firstMessage + "/reply/1/resolved: resolved It is over after 1 minute"}, w.waiting())

	w.fireAgain("a")
	w.look()
	assert.Equal(t, []string{firstMessage + ": firing a is wrong", firstMessage + "/reply/2/again: firing It fires again"}, w.waiting())
	assert.Equal(t, int32(2), w.evidence("a").Generation)
	assert.Equal(t, Pending, w.evidence("a").Changes.Status, "what was collected is about the time before")
	w.collect()
	assert.True(t, w.evidence("a").Complete)
}

func TestRouter_WithoutEvidence(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.alert("a", time.Minute)
	w.look()
	w.later()
	w.look()
	assert.Equal(t, []string{firstMessage + ": firing a is wrong"}, w.waiting())
	assert.Contains(t, w.content(firstMessage).Text, "Sartor is still looking for a cause")
	w.collect()
	w.look()
	assert.Equal(t, []string{firstMessage + ": firing a is wrong"}, w.waiting(), "the same message has the evidence now")
	assert.Contains(t, w.content(firstMessage).Text, "Sartor found nothing that explains it")
	assert.Zero(t, w.number("SELECT count(*) FROM jobs WHERE kind = $1 AND run_at <= now()", evidenceKind))
	assert.Equal(t, 1, w.number("SELECT count(*) FROM jobs WHERE kind = $1", evidenceKind), "it is collected again later")
}

func TestRouter_WithoutWorkload(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.alert("a", time.Minute, "cluster_id = NULL, namespace = '', api_group = '', kind = '', name = '', unmatched = 'No workload found in labels: alertname'")
	w.look()
	assert.Equal(t, []string{firstMessage + ": firing a is wrong"}, w.waiting(), "there is nothing to wait for")
	assert.Equal(t, NoWorkload, w.evidence("a").Usage.Status)
	assert.Equal(t, Unknown, w.evidence("a").Cause.Confidence)
	assert.Contains(t, w.content(firstMessage).Facts, integration.Fact{Label: "Workload", Value: "not known: No workload found in labels: alertname"})
	_, found, err := w.Evidence(t.Context(), visible.Exactly([]string{"east"}), "a")
	require.NoError(t, err)
	assert.False(t, found, "an alert without a cluster is only for who sees everything")

	// The workload becomes known without an event, and the alert keeps its id.
	w.exec("UPDATE alerts SET cluster_id = (SELECT id FROM clusters), namespace = 'shop', api_group = 'apps', kind = 'Deployment', name = 'web', unmatched = ''")
	w.look()
	w.collect()
	w.look()
	w.send()
	assert.Equal(t, 1, w.number("SELECT count(*) FROM messages"))
	assert.Equal(t, Ready, w.evidence("a").Changes.Status)
	assert.Contains(t, w.content(firstMessage).Facts, integration.Fact{Label: "Workload", Value: "Deployment shop/web"})
}

func TestRouter_OldNews(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.alert("old", 3*time.Hour, "state = 'resolved', ended_at = now() - interval '1 hour'")
	w.alert("short", 3*time.Minute, "state = 'resolved', ended_at = now() - interval '1 minute'")
	w.look()
	w.later()
	w.look()
	assert.Empty(t, w.waiting(), "nobody heard that it fired")
	w.collect()
	w.look()
	w.waiting()
	assert.Zero(t, w.number("SELECT count(*) FROM alert_notices WHERE alert_id = 'old'"))
	assert.Equal(t, Ready, w.evidence("old").Changes.Status, "who looks it up can still read what happened")

	w.alert("ancient", 50*time.Hour, "state = 'resolved', ended_at = now() - interval '49 hours'")
	w.look()
	assert.Equal(t, NotRecorded, w.evidence("ancient").Changes.Status)
	assert.True(t, w.evidence("ancient").Complete)
}

// TestRouter_CriticalStorm has so many critical alerts that they need summaries as well.
func TestRouter_CriticalStorm(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		w := newWorld(t)
		w.cluster()
		w.route("r", 1, Content{Destinations: []Destination{{Integration: chat, Channel: "ops"}}})
		add := func(name string, n int) {
			for i := range n {
				w.alert(fmt.Sprintf("%s%02d", name, i), time.Minute)
			}
			w.look()
			w.later()
			w.look()
		}
		summary := func() []string {
			w.exec("UPDATE alert_storms SET refresh_at = now() WHERE refresh_at IS NOT NULL")
			w.look()
			return w.waiting()
		}
		key := "storm/1/" + chat + "/ops"
		add("a", 25)
		assert.Len(t, w.waiting(), stormLimit)
		assert.Equal(t, []string{key + ": 5 more critical alerts"}, summary())

		// More of them are only in the message that is there until some time has passed.
		add("b", 3)
		assert.Empty(t, w.waiting())
		summary()
		w.exec("UPDATE alert_storms SET told_at = now() - interval '6 minutes'")
		older := func(m string) []string {
			if chat == "plain" {
				return nil // It can't be changed.
			}
			return []string{m}
		}
		assert.Equal(t, append(older(key+": 8 more critical alerts"), key+"/2: 8 more critical alerts"), summary())
		if chat == "threads" {
			first := w.content(key)
			assert.Contains(t, first.Text, "There is a newer summary")
			assert.Contains(t, first.Text, "• a20 is wrong", "what it said stays")
			assert.NotContains(t, first.Facts, integration.Fact{Label: "Still firing", Value: "8"})
		}
		assert.Contains(t, w.content(key+"/2").Text, "summary.\n\n• b00 is wrong", "the new ones come first")
		w.exec("UPDATE alert_storms SET told_at = now() - interval '6 minutes'")
		for _, m := range summary() {
			assert.NotContains(t, m, "/3", "nothing is new")
		}

		// The last ones don't have to wait.
		add("c", 1)
		w.exec("UPDATE alert_notices SET counted_at = now() - interval '11 minutes'")
		assert.Equal(t, append(older(key+"/2: 8 more critical alerts"), key+"/3: 9 more critical alerts"), summary())

		// It goes on until none of them fires.
		w.exec("UPDATE alerts SET state = 'resolved', ended_at = now() WHERE id <> 'c00'")
		w.look()
		w.waiting()
		if chat == "threads" {
			assert.Equal(t, []string{key + "/3: 9 more critical alerts"}, summary())
			assert.Contains(t, w.content(key+"/3").Facts, integration.Fact{Label: "Still firing", Value: "1"})
		} else {
			assert.Empty(t, summary())
		}
		w.resolve("c00")
		w.look()
		if chat == "threads" {
			assert.Equal(t, []string{key + "/3: resolved 9 more critical alerts", key + "/3/over/1: resolved None of 9 alerts in the summary fires any more"}, summary())
		} else {
			assert.Equal(t, []string{key + "/3/over/1: resolved None of 9 alerts in the summary fires any more"}, summary())
		}
		assert.Zero(t, w.number("SELECT count(*) FROM alert_storms WHERE refresh_at IS NOT NULL"))
	}
}

// TestRouter_StormFails has a storm that something is wrong with, and another one.
func TestRouter_StormFails(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("a", 1, Content{Match: Match{Severities: []string{"info"}}, Destinations: []Destination{{Integration: "threads", Channel: "a"}}})
	w.route("b", 2, Content{Destinations: []Destination{{Integration: "threads", Channel: "b"}}})
	for i := range 21 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute, "severity = 'info'")
	}
	w.look()
	w.later()
	w.look()
	for i := range 21 {
		w.alert(fmt.Sprintf("b%02d", i), time.Minute, "severity = 'warning'")
	}
	w.look()
	w.later()
	w.look()
	w.waiting()
	w.exec("UPDATE alert_storms SET refresh_at = now(), fallback = CASE route WHEN 'a' THEN '3'::jsonb END")
	w.look()
	assert.Equal(t, []string{"storm/2/threads/b: 1 more alert"}, w.waiting())
	w.exec("UPDATE alert_storms SET fallback = NULL")
	w.look()
	assert.Empty(t, w.waiting(), "it waits before it tries again")
	clear(w.failed)
	w.look()
	assert.Equal(t, []string{"storm/1/threads/a: 1 more alert"}, w.waiting())
}

// TestRouter_Worse has an alert that becomes critical.
func TestRouter_Worse(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		w := newWorld(t)
		w.cluster()
		w.route("r", 1, Content{Destinations: []Destination{{Integration: chat, Channel: "ops"}}})
		key := "alert/a/" + chat + "/ops"
		severity := func(s string) []string {
			w.exec("UPDATE alerts SET severity = $1", s)
			w.look()
			return w.waiting()
		}
		w.alert("a", time.Minute, "severity = 'warning'")
		w.look()
		w.later()
		w.look()
		if chat == "plain" {
			w.exec("UPDATE alerts SET severity = 'critical'")
			w.look()
			assert.Equal(t, []string{key + ": firing a is wrong"}, w.waiting(), "the first one wasn't sent yet, so it is enough")
			assert.Equal(t, integration.Critical, w.content(key).Severity)
			w.exec("UPDATE alert_notices SET severity = 'warning'")
			w.exec("UPDATE alerts SET severity = 'warning'")
			w.look()
			w.waiting()
			assert.Equal(t, []string{key + "/severity/N: firing a is wrong"}, severity("critical"))
			assert.Empty(t, severity("warning"))
			assert.Equal(t, []string{key + "/severity/N: firing a is wrong"}, severity("critical"), "it was less in between")
		} else {
			w.waiting()
			assert.Equal(t, []string{key + ": firing a is wrong", key + "/reply/1/severity-critical-N: The severity is critical now"}, severity("critical"))
		}

		// It comes and goes so often that nobody hears of it any more, but of that.
		w.exec("UPDATE alerts SET severity = 'warning'")
		for range flapping + 1 {
			w.resolve("a")
			w.look()
			w.fireAgain("a")
			w.look()
		}
		w.waiting()
		if got := severity("critical"); chat == "plain" {
			assert.Equal(t, []string{key + "/severity/N: firing a is wrong"}, got)
			var newest string
			require.NoError(t, w.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&newest) }, "SELECT key FROM messages ORDER BY id DESC LIMIT 1"))
			assert.Contains(t, w.content(newest).Text, "It has fired 6 times now")
		} else {
			assert.Equal(t, []string{key + ": firing a is wrong", key + "/reply/6/severity-critical-N: The severity is critical now"}, got)
		}
		w.resolve("a")
		w.look()
		w.fireAgain("a")
		w.waiting()
		for _, m := range severity("warning") {
			assert.NotContains(t, m, "severity", "nobody has to hear that it is less bad")
		}
		assert.Contains(t, strings.Join(severity("critical"), " "), "severity")
	}
}

// TestRouter_LongAgo has an alert of which Sartor only learns now that it ended days ago.
func TestRouter_LongAgo(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.alert("a", 72*time.Hour)
	w.look()
	w.later()
	w.look()
	w.waiting()
	w.exec("UPDATE alert_signals SET state = 'resolved', ends_at = now() - interval '2 days'")
	w.exec("UPDATE alerts SET state = 'resolved', ended_at = now() - interval '2 days'")
	w.look()
	assert.Equal(t, []string{firstMessage + ": resolved a is wrong", firstMessage + "/reply/1/resolved: resolved It is over after 24 hours"}, w.waiting())
	w.look()
	assert.Empty(t, w.waiting())
}

// TestRouter_ManySignals has more signals than Alerts.Get returns.
func TestRouter_ManySignals(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.alert("a", time.Minute)
	w.exec(`INSERT INTO alert_signals (alert_id, fingerprint, state, severity, title, labels, starts_at, last_seen_at)
		SELECT 'a', 's' || n, 'firing', 'critical', 'x', '{}', now(), now() FROM generate_series(1, 249) n`)
	w.look()
	w.later()
	w.look()
	assert.Contains(t, w.content(firstMessage).Facts, integration.Fact{Label: "Alerts", Value: "250, of which 250 fire"})
}

// TestRouter_ReceiverGone has a signal that ended, of a receiver that isn't set up, so nobody
// can say what it was about. Its labels still choose the route.
func TestRouter_ReceiverGone(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("payments", 1, Content{Match: Match{Labels: map[string]string{"team": "payments"}}, Destinations: []Destination{{Integration: "threads", Channel: "payments"}}})
	w.route("rest", 2, Content{Destinations: []Destination{{Integration: "threads", Channel: "rest"}}})
	w.alert("a", time.Minute)
	w.look()
	w.later()
	w.look()
	require.Equal(t, []string{"alert/a/threads/payments: firing a is wrong"}, w.waiting())
	w.resolve("a")
	w.look()
	assert.Contains(t, w.waiting(), "alert/a/threads/payments: resolved a is wrong")
	assert.NotContains(t, w.content("alert/a/threads/payments").Title, "here before")
}

// TestRouter_OtherNamespace has an alert with a signal that ended in another namespace,
// before it was known what the alert is about.
func TestRouter_OtherNamespace(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("bank", 1, Content{Match: Match{Labels: map[string]string{"team": "bank"}}, Destinations: []Destination{{Integration: "threads", Channel: "bank"}}})
	w.route("rest", 2, Content{Destinations: []Destination{{Integration: "threads", Channel: "ops"}}})
	w.alert("a", time.Minute)
	w.exec(`UPDATE alert_signals SET labels = '{"namespace": "shop"}'`)
	w.exec(`INSERT INTO alert_signals (alert_id, fingerprint, state, severity, title, labels, starts_at, ends_at, last_seen_at)
		VALUES ('a', 'secret', 'resolved', 'critical', 'secret', '{"namespace": "bank", "team": "bank"}', now(), now(), now())`)
	w.look()
	w.collect()
	w.look()
	require.Len(t, w.waiting(), 1)
	m := w.content("alert/a/threads/ops")
	for _, f := range m.Facts {
		assert.NotEqual(t, "Alerts", f.Label, "it is only one alert")
	}
}

// TestRouter_Flapping has an alert that comes and goes all the time.
func TestRouter_Flapping(t *testing.T) {
	for chat, limit := range map[string]int{"threads": 7, "plain": 7} {
		w := newWorld(t)
		w.cluster()
		w.route("r", 1, Content{Destinations: []Destination{{Integration: chat, Channel: "ops"}}})
		w.alert("a", time.Minute)
		w.look()
		w.collect()
		w.look()
		heard := 0
		for i := range 8 {
			for _, m := range w.waiting() {
				if chat == "plain" || strings.Contains(m, "/reply/") || i == 0 {
					heard++
				}
			}
			w.resolve("a")
			w.look()
			for _, m := range w.waiting() {
				if chat == "plain" || strings.Contains(m, "/reply/") {
					heard++
				}
			}
			w.fireAgain("a")
			w.look()
		}
		assert.Equal(t, limit, heard, chat)
		w.waiting()
		if chat == "threads" {
			assert.Equal(t, integration.Firing, w.content("alert/a/threads/ops").State, "the message still says how it is")
		} else {
			assert.Contains(t, w.content("alert/a/plain/ops").Text, "It has fired 4 times now")
		}
	}
}

func TestRouter_Lost(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.alert("a", time.Hour)
	w.look()
	w.later()
	w.look()
	w.waiting()
	w.exec("UPDATE alert_signals SET state = 'lost'")
	w.exec("UPDATE alerts SET state = 'lost', ended_at = now()")
	w.look()
	assert.Equal(t, []string{firstMessage + ": unknown a is wrong", firstMessage + "/reply/1/lost: unknown Nobody reports this alert any more, so it isn't known whether it is over"}, w.waiting())
}

func TestRouter_Plain(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("r", 1, Content{Destinations: []Destination{{Integration: "plain", Channel: "ops"}}})
	const key = "alert/a/plain/ops"
	w.alert("a", time.Minute)
	w.look()
	w.collect()
	w.look()
	assert.Equal(t, []string{key + ": firing a is wrong"}, w.waiting())
	w.signal("a", "second", 0)
	w.look()
	assert.Empty(t, w.waiting(), "it can't be changed, and another one would be noise")
	w.resolve("a")
	w.look()
	assert.Equal(t, []string{key + "#: resolved a is wrong"}, w.waiting())
}

// route puts one that is enabled.
func (w *world) route(name string, position int32, c Content) {
	w.Helper()
	c.Position, c.Enabled = position, true
	_, _, err := w.routes.Put(w.Context(), name, Condition{New: true}, c)
	require.NoError(w, err)
}

func TestRouter_Routes(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	to := func(channel string) []Destination { return []Destination{{Integration: "threads", Channel: channel}} }
	w.route("nothing", 1, Content{Match: Match{Namespaces: []string{"test"}}})
	w.route("payments", 2, Content{Match: Match{Labels: map[string]string{"team": "payments"}, Severities: []string{"critical"}}, Destinations: to("payments"), Continue: true})
	w.route("east", 3, Content{Match: Match{Clusters: []string{"east"}}, Destinations: append(to("payments"), to("east")...)})
	w.route("never", 4, Content{Destinations: to("never")})
	w.alert("a", time.Minute)
	w.alert("quiet", time.Minute, "namespace = 'test'")
	w.alert("info", time.Minute, "severity = 'info'")
	w.alert("other", time.Minute, "cluster_id = NULL, namespace = '', api_group = '', kind = '', name = '', severity = 'info'")
	w.look()
	w.later()
	w.look()
	assert.ElementsMatch(t, []string{
		"alert/a/threads/payments: firing a is wrong", "alert/a/threads/east: firing a is wrong",
		"alert/info/threads/payments: firing info is wrong", "alert/info/threads/east: firing info is wrong",
		"alert/other/threads/never: firing other is wrong",
	}, w.waiting())

	// Who was told hears how it ends, also without the route.
	require.NoError(t, w.routes.Delete(t.Context(), "east", nil))
	w.resolve("info")
	w.look()
	w.exec("DELETE FROM messages WHERE key LIKE '%reply%'")
	assert.ElementsMatch(t, []string{
		"alert/info/threads/payments: resolved info is wrong", "alert/info/threads/east: resolved info is wrong",
		"alert/a/threads/never: firing a is wrong", // It fires, and that is its route now.
	}, w.waiting(), "who never heard of it doesn't have to hear that it is over")
}

func TestRouter_Storm(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	for i := range 60 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute, "severity = CASE WHEN id < 'a50' THEN 'warning' ELSE 'unknown' END")
	}
	w.look()
	w.later()
	w.look()
	all := w.waiting()
	assert.Len(t, all, stormLimit)
	assert.Contains(t, all, "alert/a05/threads/: firing a05 is wrong", "the worst come first")

	// Others can't hide a critical one.
	w.alert("critical", time.Minute)
	w.look()
	w.later()
	w.look()
	assert.Equal(t, []string{"alert/critical/threads/: firing critical is wrong"}, w.waiting())
	w.exec("UPDATE alert_storms SET refresh_at = now()")
	w.look()
	require.Len(t, w.waiting(), 1)
	summary := w.content("storm/1/threads/")
	assert.Equal(t, "40 more alerts", summary.Title)
	assert.Contains(t, summary.Text, "• and 35 more")
	assert.Equal(t, "https://sartor.example.com/alerts", summary.Links[0].URL)

	// One that has no message of its own stays quiet when it is over, and is counted.
	w.resolve("a40")
	w.look()
	assert.Empty(t, w.waiting())
	w.exec("UPDATE alert_storms SET refresh_at = now()")
	w.look()
	assert.Len(t, w.waiting(), 1)
	assert.Contains(t, w.content("storm/1/threads/").Facts, integration.Fact{Label: "Still firing", Value: "39"})

	w.exec("UPDATE alert_notices SET counted_at = now() - interval '11 minutes'")
	w.exec("UPDATE alert_storms SET refresh_at = now()")
	w.look()
	assert.Len(t, w.waiting(), 1)
	assert.Contains(t, w.content("storm/1/threads/").Text, "New alerts have their own messages again")
	w.alert("new", time.Minute)
	w.fireAgain("a40")
	w.look()
	w.later()
	w.look()
	assert.ElementsMatch(t, []string{"alert/new/threads/: firing new is wrong", "alert/a40/threads/: firing a40 is wrong"}, w.waiting())
}

// TestRouter_TwoServers lets several servers do everything at the same time, and some of
// them stop in between.
func TestRouter_TwoServers(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	for i := range 15 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute)
	}
	var all sync.WaitGroup
	for i := range 4 {
		s := w.server()
		s.timing.look, s.timing.patience = 2*time.Millisecond, 300*time.Millisecond
		all.Go(func() {
			for t.Context().Err() == nil {
				ctx, stop := context.WithTimeout(t.Context(), time.Duration(i+1)*70*time.Millisecond)
				s.Run(ctx)
				stop()
				if w.number("SELECT count(*) FROM alert_notices WHERE told_at IS NOT NULL") == 15 {
					return
				}
			}
		})
	}
	all.Wait()
	assert.Equal(t, 15, w.number("SELECT count(*) FROM messages"))
	assert.Equal(t, 15, w.number("SELECT count(DISTINCT alert_id) FROM messages"))
}

func TestRouter_DatabaseAway(t *testing.T) {
	url := databasetest.URL(t)
	proxy := databasetest.NewProxy(t, url)
	w := worldWith(t, databasetest.Connect(t, url))
	w.cluster()
	w.alert("a", time.Minute)
	db := databasetest.Connect(t, proxy.URL)
	s := w.server()
	s.DB, s.timing.look, s.timing.patience = db, 5*time.Millisecond, 0
	proxy.Cut()
	_, err := s.route(t.Context())
	require.ErrorIs(t, err, database.ErrUnavailable)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, w.number("SELECT count(*) FROM messages"))
	proxy.Restore()
	require.Eventually(t, func() bool { return w.number("SELECT count(*) FROM messages") == 1 }, 20*time.Second, 20*time.Millisecond)
	stop()
	<-done
}

// An alert that fires again keeps when it was opened, but what is said is about the new start.
func TestEvidence_StartsAt(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	at := func(what string) (at time.Time) {
		t.Helper()
		require.NoError(t, w.db.InTx(t.Context(), func(tx pgx.Tx) error { return tx.QueryRow(t.Context(), what).Scan(&at) }))
		return at
	}
	startsAt := func(id string) *time.Time { t.Helper(); return w.evidence(id).StartsAt }
	w.alert("a", 72*time.Hour)
	w.look()
	w.collect()
	w.look()
	require.NotEmpty(t, w.waiting())
	opened := at("SELECT opened_at FROM alerts WHERE id = 'a'")
	assert.WithinDuration(t, opened, *startsAt("a"), 0)

	w.resolve("a")
	w.look()
	w.waiting()
	w.fireAgain("a")
	again := at("SELECT starts_at FROM alert_signals WHERE alert_id = 'a'")
	assert.WithinDuration(t, again, *startsAt("a"), 0, "also before the router looks at it")
	w.look()
	w.collect()
	w.look()
	w.waiting()
	assert.WithinDuration(t, again, *startsAt("a"), 0)
	assert.Contains(t, w.content(firstMessage).Facts, integration.Fact{Label: sinceLabel, Value: clock(again)})
	w.signal("a", "later", 0)
	w.look()
	assert.WithinDuration(t, again, *startsAt("a"), 0, "another signal doesn't change it")
	w.resolve("a")
	w.look()
	assert.WithinDuration(t, again, *startsAt("a"), 0)
	assert.WithinDuration(t, opened, at("SELECT opened_at FROM alerts WHERE id = 'a'"), 0)

	w.alert("unwatched", 72*time.Hour)
	w.fireAgain("unwatched")
	w.resolve("unwatched")
	assert.Nil(t, startsAt("unwatched"), "nobody noted it, and now is not it")
}

// An alert that fires again and ends before the router looks has no known start.
func TestEvidence_GuessedStart(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.alert("a", 72*time.Hour)
	w.look()
	w.resolve("a")
	w.look()
	w.fireAgain("a")
	w.resolve("a")
	w.exec("UPDATE alerts SET ended_at = now() - interval '20 minutes' WHERE id = 'a'")
	require.Nil(t, w.evidence("a").StartsAt)
	w.look()
	assert.Nil(t, w.evidence("a").StartsAt, "it would begin after it ended")
}

// An alert ends, fires again and ends while the router is away. Only its end is known, so
// that is what everything is about.
func TestRouter_UnknownStart(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.alert("a", 72*time.Hour)
	w.look()
	w.collect()
	w.look()
	require.Len(t, w.waiting(), 1)

	const image = `[{"path": "spec.template.spec.containers[name=app].image", "before": "web:v1", "after": "web:v2"}]`
	w.change(clusterchanges.Spec, 50*time.Minute+30*time.Second, "", "", image)
	w.change(clusterchanges.Rollout, 50*time.Minute+20*time.Second, "Started", "", image)
	w.change(clusterchanges.KubernetesEvent, 48*time.Minute+30*time.Second, "BackOff", "Back-off restarting failed container app", "[]")
	w.change(clusterchanges.Spec, 5*time.Minute, "", "", `[{"path": "spec.replicas", "before": "1", "after": "2"}]`)
	w.resolve("a")
	w.fireAgain("a")
	w.resolve("a")
	w.exec("UPDATE alerts SET ended_at = now() - interval '40 minutes' WHERE id = 'a'")
	w.look()
	w.collect()
	w.look()
	assert.Equal(t, []string{firstMessage + ": resolved a is wrong", firstMessage + "/reply/2/resolved: resolved It is over"}, w.waiting())

	e := w.evidence("a")
	assert.Nil(t, e.StartsAt)
	assert.Len(t, e.Changes.Items, 3, "the last one was long after the end")
	assert.Equal(t, Possible, e.Cause.Confidence, "nobody knows whether it was before the alert")
	assert.Equal(t, "Deployment web was changed (image of app web:v1 → web:v2) 10 minutes before the end of the alert", e.Cause.Summary)
	assert.Contains(t, e.Cause.Missing, "When the alert began isn't known, so this is about the time around its end")
	m := w.content(firstMessage)
	for _, f := range m.Facts {
		assert.NotEqual(t, sinceLabel, f.Label)
	}
	require.NotEmpty(t, m.Changes)
	for _, text := range append(strings.Split(m.Text, "\n"), m.Changes[0].Text, m.Changes[len(m.Changes)-1].Text) {
		assert.NotRegexp(t, `(before|after|around) the alert`, text)
	}
	assert.Contains(t, m.Text, "first seen 8 minutes before the end of the alert")

	w.fireAgain("a")
	w.look()
	assert.NotNil(t, w.evidence("a").StartsAt, "it is known again")
}

// What is said about times names the end when the start isn't known.
func TestSubject_AroundEnd(t *testing.T) {
	at := time.Date(2026, 1, 1, 10, 2, 0, 0, time.UTC)
	for _, known := range []bool{true, false} {
		point, edge := "the alert", "start"
		if !known {
			point, edge = "the end of the alert", "end"
		}
		a := &subject{started: at, aroundEnd: !known}
		assert.Equal(t, "within a minute of "+point, a.apart(at))
		assert.Equal(t, "5 minutes before "+point, a.apart(at.Add(-5*time.Minute)))
		assert.Equal(t, "5 minutes after "+point, a.apart(at.Add(5*time.Minute)))
		assert.Equal(t, "about 2 to 7 minutes before "+point, a.aroundTime(at.Add(-2*time.Minute)))
		assert.Contains(t, a.aroundTime(at), "around the "+edge+" of the alert")
		assert.Equal(t, "about 3 to 8 minutes after "+point, a.aroundTime(at.Add(8*time.Minute)))
	}
}
