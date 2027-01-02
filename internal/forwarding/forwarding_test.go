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

package forwarding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/alertlogs"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/alertmanager"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/visible"
)

// router is a service like the real ones: what fires with the key of something that is resolved opens
// a new one, and an end without a beginning is ignored.
type router struct {
	// reads is true for one that can be asked.
	reads bool

	mu     sync.Mutex
	err    error
	asking error
	filter string
	wants  func(integration.Severity) bool
	got    []string
	last   integration.ForwardedAlert
	opened map[string]int
	open   map[string]bool
	// before is called once while an alert is sent, and has it arrived anyway.
	before func()
}

func (r *router) Check(context.Context) error { return nil }
func (r *router) CanRead() bool               { return r.reads }

func (r *router) Rules() integration.ForwardingRules {
	r.mu.Lock()
	defer r.mu.Unlock()
	wants := r.wants
	return integration.ForwardingRules{
		Receiver: "x", Filter: r.filter, LogLines: 10, Every: time.Millisecond,
		Matches: func(s integration.Severity, _ []map[string]string) bool { return wants == nil || wants(s) },
	}
}

func (r *router) Fires(_ context.Context, key string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.open[key], r.asking
}

func (r *router) Forward(ctx context.Context, a integration.ForwardedAlert) error {
	r.mu.Lock()
	before := r.before
	r.before = nil
	r.mu.Unlock()
	if before != nil {
		before()
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%w: %w", integration.ErrUnavailable, ctx.Err())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		r.got = append(r.got, "refused")
		return r.err
	}
	number := a.Key[strings.LastIndexByte(a.Key, '-')+1:]
	r.got, r.last = append(r.got, fmt.Sprintf("%s %s %s", a.Message.State, a.Message.Title, number)), a
	if a.Message.State == integration.Resolved {
		r.open[a.Key] = false
	} else if !r.open[a.Key] {
		r.open[a.Key] = true
		r.opened[a.Key]++
	}
	return nil
}

func (r *router) fail(err error) { r.mu.Lock(); defer r.mu.Unlock(); r.err = err }

func (r *router) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	got := r.got
	r.got = nil
	return got
}

// world has a service that can be asked, and one that can't.
type world struct {
	*testing.T
	db        *database.DB
	io, pd    *router
	set       *integration.Set
	alerts    *alerts.Alerts
	queue     *Queue
	complete  bool
	text      string
	logs      alertlogs.Excerpt
	logsReady bool
}

const amToken = "invented-token-of-alertmanager-1"

func newRouter(reads bool) *router {
	return &router{reads: reads, opened: map[string]int{}, open: map[string]bool{}}
}

func provider(id string, i integration.Instance) integration.Provider {
	return integration.Provider{
		Descriptor: integration.Descriptor{ID: id, Name: id, Kinds: []integration.Kind{integration.Forwarding}, Settings: []integration.Setting{{Variable: "SARTOR_X_TOKEN", Required: true}}},
		New:        func(integration.Env, integration.Deps) (integration.Instance, error) { return i, nil },
	}
}

func newWorld(t *testing.T) *world {
	w := &world{T: t, db: databasetest.New(t), io: newRouter(true), pd: newRouter(false), complete: true, logsReady: true}
	w.with(provider("io", w.io), provider("pd", w.pd))
	w.run()
	return w
}

// with starts a server with these services.
func (w *world) with(services ...integration.Provider) {
	w.set = integration.Load(append(services, alertmanager.Provider), func(name string) (string, bool) {
		v, ok := map[string]string{"SARTOR_ALERTMANAGER_TOKEN": amToken, "SARTOR_X_TOKEN": "x"}[name]
		return v, ok
	}, integration.Deps{})
	w.alerts = alerts.New(alerts.Options{DB: w.db, Integrations: w.set, Log: logr.Discard()})
	w.queue = w.server()
}

func (w *world) server() *Queue {
	return New(Options{DB: w.db, Integrations: w.set, Log: logr.Discard(), Summary: w.summary, Logs: func(context.Context, string, int) (alertlogs.Excerpt, bool, error) {
		return w.logs, w.logsReady, nil
	}})
}

func (w *world) summary(ctx context.Context, id string) (s *troubleshoot.Summary, err error) {
	return s, w.db.Query(ctx, func(rows pgx.Rows) error {
		s = &troubleshoot.Summary{Complete: w.complete, Message: integration.Message{Text: w.text}}
		return rows.Scan(&s.Title, &s.Severity, &s.Generation)
	}, "SELECT title, severity, generation FROM alerts WHERE id = $1", id)
}

func (w *world) exec(sql string, args ...any) {
	w.Helper()
	_, err := w.db.Exec(w.Context(), sql, args...)
	require.NoError(w, err)
}

func (w *world) text1(sql string) (s string) {
	w.Helper()
	require.NoError(w, w.db.Query(w.Context(), func(rows pgx.Rows) error { return rows.Scan(&s) }, sql))
	return s
}

// signal is an alert of Alertmanager, which started a minute ago.
func (w *world) signal(name, group, severity, status string) map[string]any {
	now := time.Now()
	one := map[string]any{
		"status": status, "labels": map[string]string{"alertname": group, "instance": name, "severity": severity},
		"annotations": map[string]string{"summary": group}, "startsAt": now.Add(-time.Minute), "endsAt": time.Time{}, "fingerprint": name,
	}
	if status == "resolved" {
		one["endsAt"] = now
	}
	return one
}

func (w *world) deliver(group string, signals ...map[string]any) {
	w.Helper()
	body, err := json.Marshal(map[string]any{"version": "4", "groupKey": group, "alerts": signals})
	require.NoError(w, err)
	h := http.Header{"Authorization": {"Bearer " + amToken}}
	v, err := w.alerts.Begin("alertmanager", "192.0.2.1:1234", h)
	require.NoError(w, err)
	defer v.End()
	require.NoError(w, v.Deliver(w.Context(), h, body))
}

// fire and end are about the only alert of a group.
func (w *world) fire(group string) { w.Helper(); w.fires(group, "warning") }
func (w *world) fires(group, severity string) {
	w.Helper()
	one := w.signal(group, group, severity, "firing")
	one["startsAt"] = time.Now()
	w.deliver(group, one)
}
func (w *world) end(group string) {
	w.Helper()
	one := w.signal(group, group, "warning", "resolved")
	one["startsAt"], one["endsAt"] = time.Now().Add(-time.Millisecond), time.Now()
	w.deliver(group, one)
}

// run lets all services have their turn.
func (w *world) run() { w.Helper(); w.runWith(w.queue) }

func (w *world) runWith(q *Queue) {
	w.Helper()
	for _, kind := range q.Jobs()[1:] {
		require.NoError(w, w.do(kind))
	}
}

func (w *world) do(kind jobs.Kind) (result error) {
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = $1", kind.Name)
	ctx, cancel := context.WithTimeout(w.Context(), time.Minute)
	defer cancel()
	run := kind.Run
	kind.Run = func(jobCtx context.Context, lease *jobs.Lease) error {
		defer cancel()
		result = run(jobCtx, lease)
		return result
	}
	jobs.NewRunner(w.db, logr.Discard()).Run(ctx, kind)
	return result
}

// due lets the time pass until everything is tried again.
func (w *world) due() {
	w.Helper()
	w.exec("UPDATE alert_forwards SET next_attempt_at = now(), update_at = CASE WHEN update_at IS NOT NULL THEN now() END WHERE state IN ('waiting', 'sent')")
	w.exec("UPDATE forward_destinations SET paused_until = NULL")
}

func (w *world) status(id string) Status {
	w.Helper()
	all, err := Statuses(w.Context(), w.db)
	require.NoError(w, err)
	return all[id]
}

// expect says what both services got.
func (w *world) expect(what ...string) {
	w.Helper()
	assert.Equal(w, what, w.io.sent())
	assert.Equal(w, what, w.pd.sent())
}

func (w *world) nothing() { w.Helper(); w.expect([]string(nil)...) }

var errDown = fmt.Errorf("%w: status 500", integration.ErrUnavailable)

func TestForward(t *testing.T) {
	w := newWorld(t)
	w.fire("A")
	w.run()
	w.expect("firing A 1")
	assert.True(t, integration.WasForwarded(w.io.last.Key))
	assert.Equal(t, w.text1("SELECT id FROM alerts"), integration.ForwardedID(w.io.last.Key))
	assert.Equal(t, map[string]string{"alertname": "A", "instance": "A", "severity": "warning"}, w.io.last.Labels)
	for range 3 { // Alertmanager repeats everything.
		w.fire("A")
		w.run()
	}
	w.nothing()
	w.end("A")
	w.run()
	w.expect("resolved A 1")
	w.end("A")
	w.due()
	w.run()
	w.nothing()
	s := w.status("io")
	assert.Zero(t, s.Waiting+s.Failed)
	assert.NotNil(t, s.LastSentAt)
	assert.Empty(t, s.LastError)
}

func TestFlapping(t *testing.T) {
	w := newWorld(t)
	w.fire("A")
	w.end("A")
	w.run()
	w.nothing()
	w.fire("A")
	w.end("A")
	w.fire("A")
	w.run()
	w.expect("firing A 3")

	w.end("A")
	w.fire("A")
	w.run()
	w.expect("resolved A 3", "firing A 4")
	w.end("A")
	w.fire("A")
	w.end("A")
	w.run()
	w.expect("resolved A 4")
	for key, n := range w.io.opened {
		assert.Equal(t, 1, n, key)
		assert.False(t, w.io.open[key])
	}
}

// Whether the service got it isn't known after a request without an answer, but it is when the service
// refused it.
func TestEndBeforeDelivery(t *testing.T) {
	w := newWorld(t)
	w.io.fail(errDown)
	w.pd.fail(integration.ErrUnauthorized)
	w.fire("A")
	w.run()
	w.expect("refused")
	w.end("A")
	w.run()
	w.nothing()
	w.io.fail(nil)
	w.pd.fail(nil)
	w.due()
	w.run()
	assert.Equal(t, []string{"resolved A 1"}, w.io.sent())
	assert.Empty(t, w.pd.sent(), "it never had it")
	assert.Zero(t, w.status("pd").Waiting)

	// The same while it fires again.
	w.io.fail(errDown)
	w.fire("A")
	w.run()
	w.end("A")
	w.fire("A")
	w.io.sent()
	w.io.fail(nil)
	w.due()
	w.run()
	assert.Equal(t, []string{"resolved A 2", "firing A 3"}, w.io.sent())
}

// An alert can end while it is sent.
func TestEndMeanwhile(t *testing.T) {
	w := newWorld(t)
	w.io.before = func() { w.end("A") }
	w.fire("A")
	w.run()
	assert.Equal(t, []string{"firing A 1", "resolved A 1"}, w.io.sent())
	assert.Empty(t, w.pd.sent(), "it was over when its turn came")
}

func TestGroup(t *testing.T) {
	w := newWorld(t)
	one, two := w.signal("one", "G", "warning", "firing"), w.signal("two", "G", "warning", "firing")
	w.deliver("G", one)
	w.run()
	w.expect("firing G 1")
	w.deliver("G", one, two)
	w.run()
	w.nothing()
	w.due()
	w.run()
	assert.Equal(t, []string{"firing G 1"}, w.io.sent(), "it is told of the other one, with the same key")
	assert.Equal(t, "one, two", w.io.last.Labels["instance"])
	assert.Empty(t, w.pd.sent())

	w.deliver("G", w.signal("one", "G", "warning", "resolved"), two)
	w.run()
	w.nothing()
	w.deliver("G", w.signal("two", "G", "warning", "resolved"))
	w.run()
	w.expect("resolved G 1")
	three := w.signal("three", "G", "warning", "firing")
	three["startsAt"] = time.Now()
	w.deliver("G", three)
	w.run()
	w.expect("firing G 2")
	assert.Equal(t, 1, w.io.opened[w.io.last.Key])
}

func TestDeletedAndRestarted(t *testing.T) {
	w := newWorld(t)
	w.fire("sent")
	w.run()
	w.expect("firing sent 1")
	w.io.fail(errDown)
	w.pd.fail(errDown)
	w.fire("trying")
	w.run()
	w.expect("refused")
	w.exec("DELETE FROM alerts")
	w.queue = w.server()
	w.io.fail(nil)
	w.pd.fail(nil)
	w.due()
	w.run()
	assert.ElementsMatch(t, []string{"resolved sent 1", "resolved trying 1"}, w.io.sent())
	assert.ElementsMatch(t, []string{"resolved sent 1", "resolved trying 1"}, w.pd.sent())

	// A server that stops while it sends has used up an attempt, and another one tries again.
	w.fire("B")
	w.io.before = func() { panic("the server is gone") }
	assert.Panics(t, func() {
		d := &destination{Queue: w.queue, id: "io", service: w.io, how: w.io.Rules()}
		lease := w.lease("forward-alerts-io")
		_ = d.run(t.Context(), lease)
	})
	w.exec("UPDATE jobs SET leased_until = NULL")
	w.run()
	assert.Empty(t, w.io.sent(), "not at once")
	w.due()
	w.run()
	assert.Equal(t, []string{"firing B 1"}, w.io.sent())
	assert.Equal(t, 1, w.io.opened[w.io.last.Key])
}

// lease takes a job as a server does that stops right after.
func (w *world) lease(kind string) (lease *jobs.Lease) {
	w.Helper()
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = $1", kind)
	ctx, cancel := context.WithCancel(w.Context())
	jobs.NewRunner(w.db, logr.Discard()).Run(ctx, jobs.Kind{Name: kind, Every: time.Hour, Timeout: time.Minute, Run: func(_ context.Context, l *jobs.Lease) error {
		lease = l
		cancel()
		return context.Canceled
	}})
	w.exec("UPDATE jobs SET leased_until = now() + interval '1 minute' WHERE kind = $1", kind)
	return lease
}

func TestRefused(t *testing.T) {
	w := newWorld(t)
	refused := fmt.Errorf("%w with the status 400", integration.ErrRejected)
	w.io.fail(refused)
	w.pd.fail(refused)
	w.fire("A")
	w.run()
	w.expect("refused")
	for range 3 {
		w.due()
		w.fire("A")
		w.run()
	}
	w.nothing()
	s := w.status("io")
	assert.Equal(t, []any{0, 1}, []any{s.Waiting, s.Failed})
	assert.Contains(t, s.LastError, "status 400")
	assert.NotNil(t, s.LastErrorAt)
	assert.Nil(t, s.PausedUntil, "it is only about this alert")
	d, err := w.alerts.Get(t.Context(), visible.Everything(), w.text1("SELECT id FROM alerts"))
	require.NoError(t, err)
	require.Len(t, d.Messages, 2)
	assert.Equal(t, "failed", d.Messages[0].State)
	assert.Contains(t, d.Messages[0].Error, "status 400")

	// The next one is as good as any.
	w.io.fail(nil)
	w.pd.fail(nil)
	w.fire("B")
	w.end("A")
	w.run()
	w.expect("firing B 1")
}

func TestOutage(t *testing.T) {
	w := newWorld(t)
	w.io.fail(errDown)
	for i := range 20 {
		w.fire(fmt.Sprint("A", i))
	}
	w.run()
	assert.Len(t, w.io.sent(), 1, "the others wait with it")
	assert.Len(t, w.pd.sent(), 20, "and nobody waits for it elsewhere")
	s := w.status("io")
	assert.Equal(t, 20, s.Waiting)
	require.NotNil(t, s.PausedUntil)
	first := time.Until(*s.PausedUntil)
	for range 4 {
		w.exec("UPDATE forward_destinations SET paused_until = NULL")
		w.run()
	}
	assert.Len(t, w.io.sent(), 4)
	assert.Greater(t, time.Until(*w.status("io").PausedUntil), 4*first)
	w.io.fail(nil)
	w.exec("UPDATE forward_destinations SET paused_until = NULL")
	w.run()
	assert.Len(t, w.io.sent(), 20, "after the first success nobody waits for the next attempt")
	assert.NotEmpty(t, w.status("io").LastError)
	assert.Nil(t, w.status("io").PausedUntil)

	// It can't go on for ever.
	w.io.fail(integration.ErrUnauthorized)
	w.fire("B")
	w.run()
	w.exec("UPDATE alert_forwards SET wanted_at = now() - interval '25 hours' WHERE state = 'waiting'")
	w.due()
	w.run()
	assert.Equal(t, 1, w.status("io").Failed)
	w.io.sent()
	w.due()
	w.run()
	assert.Empty(t, w.io.sent())
}

func TestRateLimited(t *testing.T) {
	w := newWorld(t)
	w.io.fail(&integration.RateLimited{After: time.Hour})
	w.pd.fail(&integration.RateLimited{})
	w.fire("A")
	w.fire("B")
	w.run()
	w.expect("refused")
	assert.WithinDuration(t, time.Now().Add(time.Hour), *w.status("io").PausedUntil, time.Minute)
	assert.WithinDuration(t, time.Now().Add(limitedFor), *w.status("pd").PausedUntil, time.Minute)
	assert.Equal(t, "0", w.text1("SELECT max(attempts)::text FROM alert_forwards"), "it isn't the fault of the alert")
	w.run()
	w.nothing()
}

// Each alert is sent once however many servers there are.
func TestServers(t *testing.T) {
	w := newWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	var wait sync.WaitGroup
	for range 4 {
		q := w.server()
		for _, kind := range q.Jobs() {
			kind.Every, kind.Poll = time.Millisecond, 2*time.Millisecond
			wait.Go(func() { jobs.NewRunner(w.db, logr.Discard()).Run(ctx, kind) })
		}
	}
	for i := range 30 {
		w.fire(fmt.Sprint("A", i))
	}
	all := func(n int) func() bool {
		return func() bool {
			done := true
			for _, r := range []*router{w.io, w.pd} {
				r.mu.Lock()
				done = done && len(r.got) >= n
				r.mu.Unlock()
			}
			return done
		}
	}
	require.Eventually(t, all(30), 20*time.Second, 10*time.Millisecond)
	for i := range 30 {
		w.end(fmt.Sprint("A", i))
	}
	require.Eventually(t, all(60), 20*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	cancel()
	wait.Wait()
	for _, r := range []*router{w.io, w.pd} {
		got := r.sent()
		assert.Len(t, got, 60)
		slices.Sort(got)
		assert.Len(t, slices.Compact(got), 60, "nothing came twice")
	}
}

func TestTurnedOn(t *testing.T) {
	w := newWorld(t)
	later := newRouter(false)
	for i := range 10 {
		w.fire(fmt.Sprint("A", i))
	}
	w.with(provider("later", later))
	w.run()
	assert.Empty(t, later.sent(), "what fires already doesn't come all at once")
	w.fire("A1")
	w.end("A2")
	w.fire("B")
	w.run()
	assert.Equal(t, []string{"firing B 1"}, later.sent())
	w.fire("A2")
	w.fires("A3", "critical")
	w.run()
	assert.Equal(t, []string{"firing A3 1", "firing A2 2"}, later.sent(), "one that fires again, and one that is worse than it was")

	// One that arrives late, although it began long before.
	w.fire("C")
	w.exec("UPDATE alerts SET opened_at = now() - interval '1 hour' WHERE title = 'C'")
	w.run()
	assert.Empty(t, later.sent())
	w.end("C")
	w.end("A0")
	w.run()
	assert.Empty(t, later.sent(), "nor do their ends")
}

func TestFilter(t *testing.T) {
	w := newWorld(t)
	w.io.wants = func(s integration.Severity) bool { return s == integration.Critical }
	w.io.filter = "critical"
	w.queue = w.server()
	w.run()
	w.fire("A")
	w.fires("B", "critical")
	w.run()
	assert.Equal(t, []string{"firing B 1"}, w.io.sent())
	assert.Equal(t, []string{"firing B 1", "firing A 1"}, w.pd.sent())
	w.fires("A", "critical")
	w.run()
	assert.Equal(t, []string{"firing A 1"}, w.io.sent(), "it got worse")
	w.fires("B", "warning")
	w.run()
	w.end("B")
	w.run()
	assert.Equal(t, []string{"resolved B 1"}, w.io.sent(), "the end of what was sent always comes")

	// Other settings are no reason to send what fires already.
	w.fire("C")
	w.run()
	w.io.wants, w.io.filter = nil, ""
	w.queue = w.server()
	w.run()
	w.fire("C")
	w.run()
	assert.Empty(t, w.io.sent())
	w.fire("D")
	w.run()
	assert.Equal(t, []string{"firing D 1"}, w.io.sent())
}

// What other services have sent is theirs.
func TestOtherReceivers(t *testing.T) {
	w := newWorld(t)
	w.fire("A")
	w.exec("UPDATE alerts SET receiver = 'incidentio'")
	w.run()
	w.nothing()
}

func TestPatience(t *testing.T) {
	w := newWorld(t)
	w.complete, w.logsReady = false, false
	w.fire("A")
	w.run()
	w.nothing()
	w.due()
	w.run()
	w.nothing()
	w.complete, w.text = true, "the cause"
	w.due()
	w.run()
	w.nothing()
	w.logsReady = true
	w.due()
	w.run()
	w.expect("firing A 1")
	assert.Equal(t, "the cause", w.pd.last.Message.Text)

	w.complete = false
	w.fire("B")
	w.run()
	w.exec("UPDATE alert_forwards SET wait_until = now()")
	w.due()
	w.run()
	assert.Equal(t, []string{"firing B 1"}, w.pd.sent(), "it doesn't wait for ever")

	// Nobody waits for what is over.
	w.io.sent()
	w.end("B")
	w.run()
	w.expect("resolved B 1")
}

func TestUpdate(t *testing.T) {
	w := newWorld(t)
	w.complete = false
	for _, name := range []string{"A", "B", "C"} {
		w.fire(name)
	}
	w.run()
	w.exec("UPDATE alert_forwards SET wait_until = now()")
	w.due()
	w.run()
	assert.Len(t, w.io.sent(), 3)
	w.pd.sent()
	w.due()
	w.run()
	w.nothing() // There is nothing new.

	w.complete, w.text = true, "the cause"
	id := w.text1("SELECT key FROM alert_forwards WHERE title = 'B' AND integration = 'io'")
	w.io.mu.Lock()
	w.io.open[id] = false // Somebody resolved it there.
	w.io.mu.Unlock()
	w.end("C")
	w.run()
	w.io.sent()
	w.pd.sent()
	w.due()
	w.run()
	assert.Equal(t, []string{"firing A 1"}, w.io.sent(), "only what still fires on both sides")
	assert.Equal(t, "the cause", w.io.last.Message.Text)
	assert.Empty(t, w.pd.sent(), "it can't be asked")
	for key, n := range w.io.opened {
		assert.Equal(t, 1, n, "%s was opened again", key)
	}
	w.end("A")
	w.end("B")
	w.run()
	assert.ElementsMatch(t, []string{"resolved A 1", "resolved B 1"}, w.io.sent())
}

// When the service can't be asked, alerts are still sent.
func TestUpdate_RetryAfterFailure(t *testing.T) {
	w := newWorld(t)
	w.fire("A")
	w.run()
	w.io.sent()
	w.io.fail(integration.ErrUnavailable)
	w.text = "more"
	w.due()
	w.run()
	assert.Len(t, w.io.sent(), 1)
	w.io.fail(nil)
	w.exec("UPDATE forward_destinations SET paused_until = NULL")
	w.due()
	w.run()
	assert.Equal(t, []string{"firing A 1"}, w.io.sent(), "failed update is sent on the next tick")
	assert.Equal(t, "more", w.io.last.Message.Text)
}

// An alert that gets worse after its last update is tried again like a new one.
func TestWorse_RetryAfterLastUpdate(t *testing.T) {
	w := newWorld(t)
	w.fire("A")
	w.run()
	w.io.sent()
	w.exec("UPDATE alert_forwards SET updates = 3, update_at = NULL")
	w.fires("A", "critical")
	w.io.fail(integration.ErrUnavailable)
	w.run()
	w.io.sent()
	w.io.fail(nil)
	w.exec("UPDATE forward_destinations SET paused_until = NULL")
	w.exec("UPDATE alert_forwards SET update_at = now() WHERE update_at IS NOT NULL")
	w.run()
	assert.Equal(t, []string{"firing A 1"}, w.io.sent())
	assert.Equal(t, integration.Critical, w.io.last.Message.Severity)
}

func TestUpdate_Unreadable(t *testing.T) {
	w := newWorld(t)
	w.fire("A")
	w.run()
	w.io.sent()
	w.io.asking = integration.ErrUnauthorized
	w.text = "more"
	w.due()
	w.run()
	assert.Empty(t, w.io.sent())
	s := w.status("io")
	assert.Contains(t, s.LastError, "still fires")
	assert.Nil(t, s.PausedUntil)
	w.fire("B")
	w.run()
	assert.Equal(t, []string{"firing B 1"}, w.io.sent())
}

func TestWorse(t *testing.T) {
	w := newWorld(t)
	w.fire("A")
	w.run()
	w.expect("firing A 1")
	w.fires("A", "critical")
	w.run()
	assert.Equal(t, []string{"firing A 1"}, w.io.sent(), "it is told at once")
	assert.Equal(t, integration.Critical, w.io.last.Message.Severity)
	w.run()
	assert.Empty(t, w.io.sent())
	assert.Empty(t, w.pd.sent())
}

// When nobody reports an alert any more, nobody knows that it is over.
func TestLost(t *testing.T) {
	w := newWorld(t)
	w.fire("A")
	w.run()
	w.expect("firing A 1")
	w.exec("UPDATE alerts SET state = 'lost', ended_at = now()")
	w.exec("UPDATE alert_signals SET state = 'lost'")
	w.run()
	w.nothing()
	w.fire("A")
	w.run()
	w.nothing()
	w.end("A")
	w.run()
	w.expect("resolved A 1")

	// Or its end comes after all.
	w.fire("A")
	w.run()
	w.io.sent()
	w.pd.sent()
	w.exec("UPDATE alerts SET state = 'lost', ended_at = now()")
	w.exec("UPDATE alert_signals SET state = 'lost'")
	w.run()
	w.exec("UPDATE alerts SET state = 'resolved'")
	w.run()
	assert.Len(t, w.io.sent(), 1)
}

// The settings are gone for a while, in which an alert isn't reported and then comes back.
func TestLost_WhileServiceIsGone(t *testing.T) {
	w := newWorld(t)
	w.fire("A")
	w.run()
	w.exec("UPDATE alerts SET state = 'lost', ended_at = now()")
	w.exec("UPDATE alert_signals SET state = 'lost'")
	w.run()
	w.io.sent()
	w.pd.sent()
	w.exec("DELETE FROM forward_destinations")
	w.fire("A")
	w.run()
	w.nothing()
	w.end("A")
	w.run()
	w.expect("resolved A 1")
}

func TestLogs(t *testing.T) {
	w := newWorld(t)
	w.logs = alertlogs.Excerpt{{From: "web/app", Lines: []string{"one", "two"}}}
	w.fire("A")
	w.run()
	assert.Equal(t, []integration.LogExcerpt{{From: "web/app", Lines: []string{"one", "two"}}}, w.io.last.Logs)
	assert.Equal(t, "2", w.text1("SELECT count(*)::text FROM audit_events WHERE action = 'alert.logs_read'"), "one for each service")
	w.text = "more"
	w.due()
	w.run()
	assert.Equal(t, "2", w.text1("SELECT count(*)::text FROM audit_events WHERE action = 'alert.logs_read'"), "the same lines count once")
	w.end("A")
	w.run()
	assert.Empty(t, w.io.last.Logs)
}

// An alert can end while it is read what is known about it.
func TestEndsMeanwhile(t *testing.T) {
	w := newWorld(t)
	meanwhile := func(do func()) {
		w.queue.Summary = func(ctx context.Context, id string) (*troubleshoot.Summary, error) {
			s, err := w.summary(ctx, id)
			if do != nil {
				f := do
				do = nil
				f()
			}
			return s, err
		}
	}
	w.with(provider("io", w.io))
	w.fire("A")
	meanwhile(func() { w.end("A") })
	w.run()
	w.nothing()

	w.fire("B")
	w.run()
	assert.Equal(t, []string{"firing B 1"}, w.io.sent())
	w.text = "more"
	w.due()
	meanwhile(func() { w.end("B") })
	w.run()
	assert.Equal(t, []string{"resolved B 1"}, w.io.sent(), "no update comes before or after it")
}

// People have to hear of an alert also when its logs can't be read.
func TestLogs_Unreadable(t *testing.T) {
	w := newWorld(t)
	w.queue.Logs = func(context.Context, string, int) (alertlogs.Excerpt, bool, error) {
		return nil, false, errors.New("the database is slow")
	}
	w.fire("A")
	w.run()
	w.expect("firing A 1")
	assert.Empty(t, w.io.last.Logs)
}

func TestLabels_ManyValues(t *testing.T) {
	w := newWorld(t)
	signals := make([]map[string]any, 0, maxValues+2)
	for n := range maxValues + 2 {
		signals = append(signals, w.signal(fmt.Sprintf("web-%02d", n), "A", "warning", "firing"))
	}
	w.deliver("A", signals...)
	w.run()
	labels := w.io.last.Labels
	assert.Equal(t, "A", labels["alertname"])
	assert.True(t, strings.HasSuffix(labels["instance"], ", …"), labels["instance"])
	assert.Equal(t, maxValues, strings.Count(labels["instance"], "web-"))
}

func TestClean(t *testing.T) {
	w := newWorld(t)
	w.fire("A")
	w.fire("B")
	w.run()
	w.end("B")
	w.run()
	w.io.sent()
	w.pd.sent()
	count := func() string { return w.text1("SELECT count(*)::text FROM alert_forwards") }
	clean := func() { w.Helper(); require.NoError(t, w.do(w.queue.Jobs()[0])) }
	clean()
	assert.Equal(t, "4", count())
	w.exec("UPDATE alert_forwards SET finished_at = finished_at - interval '31 days', wanted_at = wanted_at - interval '31 days'")
	clean()
	assert.Equal(t, "2", count(), "what fires is still known")
	w.run()
	w.nothing()

	// A service that is turned off for a moment is the same, and one that was off for long is new.
	w.with()
	require.Len(t, w.queue.Jobs(), 1)
	clean()
	assert.Equal(t, "2", w.text1("SELECT count(*)::text FROM forward_destinations"))
	w.exec("UPDATE forward_destinations SET seen_at = now() - interval '1 hour'")
	clean()
	assert.Equal(t, "0", w.text1("SELECT count(*)::text FROM forward_destinations"))
	w.fire("C")
	w.with(provider("io", w.io), provider("pd", w.pd))
	w.run()
	w.nothing()
	w.end("A")
	w.run()
	w.expect("resolved A 1")
}

// Nothing of a service keeps alerts from being taken.
func TestHangs(t *testing.T) {
	w := newWorld(t)
	w.queue.timing.request = 50 * time.Millisecond
	w.io.before = func() {
		w.fire("B")
		time.Sleep(100 * time.Millisecond)
	}
	w.fire("A")
	w.run()
	assert.Contains(t, w.status("io").LastError, context.DeadlineExceeded.Error())
	assert.Len(t, w.pd.sent(), 2)
}

func TestBackoff(t *testing.T) {
	assert.Equal(t, 10*time.Second, backoff(10*time.Second, 0, time.Hour))
	assert.Equal(t, 40*time.Second, backoff(10*time.Second, 2, time.Hour))
	assert.Equal(t, time.Hour, backoff(10*time.Second, 1000, time.Hour))
	long := errors.New(strings.Repeat("ü", 2*maxError))
	assert.Len(t, []rune(short(long)), maxError+1)
}
