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

package messages

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/jobs"
)

// chat keeps what it gets.
type chat struct {
	limits integration.MessageLimits

	mu  sync.Mutex
	err error
	// noUpdate is what only Update returns.
	noUpdate error
	got      []string
	last     integration.Message
	times    []time.Time
	// before is called while a message is sent.
	before func()
}

func (c *chat) Check(context.Context) error                       { return nil }
func (c *chat) Limits() integration.MessageLimits                 { return c.limits }
func (c *chat) ValidateDestination(integration.Destination) error { return nil }
func (c *chat) fail(err error)                                    { c.mu.Lock(); defer c.mu.Unlock(); c.err = err }
func (c *chat) during(f func())                                   { c.mu.Lock(); defer c.mu.Unlock(); c.before = f }
func (c *chat) add(ctx context.Context, what string, m integration.Message) (int, error) {
	c.mu.Lock()
	before := c.before
	c.before = nil
	c.mu.Unlock()
	if before != nil {
		before()
	}
	if ctx.Err() != nil {
		return 0, fmt.Errorf("%w: %w", integration.ErrUnavailable, ctx.Err())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.times = append(c.times, time.Now())
	if c.err != nil {
		return 0, c.err
	}
	c.got, c.last = append(c.got, what), m
	return len(c.got), nil
}

func (c *chat) Post(ctx context.Context, to integration.Destination, m integration.Message) (integration.Ref, error) {
	what := "post " + to.Channel + ": " + m.Title
	if m.Thread != "" {
		what += " in " + string(m.Thread)
	}
	n, err := c.add(ctx, what, m)
	if err != nil || !c.limits.CanUpdate {
		return "", err
	}
	return integration.Ref(fmt.Sprint(n)), nil
}

func (c *chat) Update(ctx context.Context, ref integration.Ref, m integration.Message) error {
	c.mu.Lock()
	refused := c.noUpdate
	c.mu.Unlock()
	if refused != nil {
		return refused
	}
	_, err := c.add(ctx, "update "+string(ref)+": "+m.Title, m)
	return err
}

// sent returns what was sent since the last call.
func (c *chat) sent() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	got := c.got
	c.got = nil
	return got
}

func (c *chat) attempts() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.times)
}

// world has a chat in which messages can be changed, and one in which they can't.
type world struct {
	*testing.T
	db     *database.DB
	store  *Store
	sender *Sender
	a, b   *chat
	set    *integration.Set
}

func newWorld(t *testing.T) *world {
	w := &world{
		T: t, db: databasetest.New(t),
		a: &chat{limits: integration.MessageLimits{Bytes: 1, Every: time.Millisecond, CanUpdate: true, CanThread: true}},
		b: &chat{limits: integration.MessageLimits{Bytes: 1, Every: time.Millisecond}},
	}
	provider := func(id string, c *chat) integration.Provider {
		variable := "SARTOR_" + strings.ToUpper(id) + "_TOKEN"
		return integration.Provider{
			Descriptor: integration.Descriptor{ID: id, Name: id, Kinds: []integration.Kind{integration.Messaging}, Settings: []integration.Setting{{Variable: variable, Required: true}}},
			New:        func(integration.Env, integration.Deps) (integration.Instance, error) { return c, nil },
		}
	}
	w.set = integration.Load([]integration.Provider{provider("a", w.a), provider("b", w.b)}, func(name string) (string, bool) {
		return "x", strings.HasSuffix(name, "_TOKEN")
	}, integration.Deps{})
	w.store = NewStore(w.db, w.set)
	w.sender = NewSender(w.store, logr.Discard())
	return w
}

func (w *world) put(m Message) {
	w.Helper()
	require.NoError(w, w.db.InTx(w.Context(), func(tx pgx.Tx) error { return w.store.Put(w.Context(), tx, m) }))
}

func (w *world) exec(sql string, args ...any) {
	w.Helper()
	_, err := w.db.Exec(w.Context(), sql, args...)
	require.NoError(w, err)
}

// run runs the job of a sender once.
func (w *world) run() { w.Helper(); require.NoError(w, w.runWith(w.sender)) }

func (w *world) runWith(s *Sender) (result error) {
	w.Helper()
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'send-messages'")
	ctx, cancel := context.WithTimeout(w.Context(), time.Minute)
	defer cancel()
	job := s.Jobs()[1]
	run := job.Run
	job.Run = func(jobCtx context.Context, lease *jobs.Lease) error {
		defer cancel()
		result = run(jobCtx, lease)
		return result
	}
	jobs.NewRunner(s.db, logr.Discard()).Run(ctx, job)
	return result
}

// clean runs the other job once.
func (w *world) clean() {
	w.Helper()
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'clean-messages'")
	ctx, cancel := context.WithTimeout(w.Context(), time.Minute)
	defer cancel()
	job := w.sender.Jobs()[0]
	run := job.Run
	job.Run = func(ctx context.Context, lease *jobs.Lease) error {
		defer cancel()
		err := run(ctx, lease)
		assert.NoError(w, err)
		return err
	}
	jobs.NewRunner(w.db, logr.Discard()).Run(ctx, job)
}

func (w *world) old() {
	w.Helper()
	w.exec(`UPDATE messages SET created_at = now() - interval '6 minutes',
		content = content || CASE WHEN content ? 'Since' THEN jsonb_build_object('Since', now() - interval '6 minutes') ELSE '{}' END`)
}

func (w *world) due() {
	w.Helper()
	w.exec("UPDATE messages SET next_attempt_at = now() WHERE state = 'pending'")
}

// list returns the messages, the oldest first.
func (w *world) list() []Status {
	w.Helper()
	list, err := w.store.List(w.Context(), Query{Limit: 100})
	require.NoError(w, err)
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
	return list
}

func (w *world) states() (states []string) {
	w.Helper()
	for _, m := range w.list() {
		states = append(states, m.To.Integration+" "+m.State)
	}
	return states
}

func to(id string, title string, change ...func(*Message)) Message {
	m := Message{Key: "k", To: Destination{Integration: id, Channel: "C"}, Content: integration.Message{Title: title, State: integration.Firing}}
	for _, c := range change {
		c(&m)
	}
	return m
}

func key(k string) func(*Message)     { return func(m *Message) { m.Key = k } }
func replyTo(k string) func(*Message) { return func(m *Message) { m.ReplyTo = k } }
func fallback(id string) func(*Message) {
	return func(m *Message) { m.Fallback = &Destination{Integration: id, Channel: "F"} }
}
func resolved(m *Message) { m.Content.State = integration.Resolved }

var errDown = fmt.Errorf("%w: status 500", integration.ErrUnavailable)

func TestUpdate(t *testing.T) {
	w := newWorld(t)
	w.put(to("a", "one"))
	w.put(to("a", "two")) // Nobody has seen the first one.
	w.run()
	assert.Equal(t, []string{"post C: two"}, w.a.sent())
	assert.Equal(t, "k", w.a.last.Key)
	first := w.list()[0]
	assert.Equal(t, Sent, first.State)
	assert.Equal(t, "two", first.Title)
	assert.NotNil(t, first.FinishedAt)
	assert.Nil(t, first.NextAttemptAt)

	w.put(to("a", "two"))
	w.run()
	assert.Empty(t, w.a.sent(), "the same again changes nothing")

	w.put(to("a", "three"))
	w.put(to("a", "four", resolved))
	w.run()
	assert.Equal(t, []string{"update 1: four"}, w.a.sent())
	require.Len(t, w.list(), 1)
	assert.Equal(t, first.SentAt, w.list()[0].SentAt)
}

func TestSecondMessage(t *testing.T) {
	w := newWorld(t)
	w.put(to("b", "one"))
	w.run()
	w.put(to("b", "more details"))
	w.run()
	assert.Equal(t, []string{"post C: one"}, w.b.sent(), "only another state is worth another message")
	w.put(to("b", "done", resolved))
	w.put(to("b", "done", resolved))
	w.put(to("b", "really done", resolved))
	w.run()
	assert.Equal(t, []string{"post C: really done"}, w.b.sent())
	w.put(to("b", "again"))
	w.run()
	assert.Equal(t, []string{"post C: again"}, w.b.sent())
	assert.Equal(t, []string{"b sent", "b sent", "b sent"}, w.states())

	// Another key that starts the same has nothing to do with it.
	w.put(to("b", "other", key("k2")))
	w.run()
	assert.Equal(t, []string{"post C: other"}, w.b.sent())
}

func TestReplies(t *testing.T) {
	w := newWorld(t)
	w.a.fail(errDown)
	w.put(to("a", "alert"))
	w.run()
	w.put(to("a", "evidence", key("k/e"), replyTo("k")))
	w.a.fail(nil)
	w.run()
	assert.Empty(t, w.a.sent(), "the message it belongs to is first")
	w.due()
	w.run()
	assert.Equal(t, []string{"post C: alert"}, w.a.sent()[:1])
	w.run()
	assert.Equal(t, []string{"a sent", "a sent"}, w.states())

	w.put(to("b", "evidence", key("b/e"), replyTo("k")))
	assert.Len(t, w.list(), 2, "a chat without threads gets no replies")

	w.a.fail(integration.ErrRejected)
	w.put(to("a", "lost", key("l")))
	w.run()
	w.a.fail(nil)
	w.put(to("a", "alone", key("l/e"), replyTo("l")))
	w.run()
	got := w.a.sent()
	assert.Equal(t, "post C: alone", got[len(got)-1])
}

func TestReplyIsInTheThread(t *testing.T) {
	w := newWorld(t)
	w.put(to("a", "alert"))
	w.put(to("a", "evidence", key("k/e"), replyTo("k")))
	w.run()
	w.run()
	assert.Equal(t, []string{"post C: alert", "post C: evidence in 1"}, w.a.sent())
}

func TestRetriesForADay(t *testing.T) {
	w := newWorld(t)
	w.a.fail(errDown)
	w.put(to("a", "x"))
	total := time.Duration(0)
	for i := range maxAttempts + 2 {
		w.run()
		w.run() // It isn't due.
		m := w.list()[0]
		if i < len(delays) {
			require.Equal(t, i+1, w.a.attempts())
			assert.WithinDuration(t, time.Now().Add(delays[i]), *m.NextAttemptAt, 5*time.Second)
			assert.Contains(t, m.Error, "status 500")
			total += delays[i]
		}
		w.due()
	}
	assert.InDelta(t, 24, total.Hours(), 1)
	assert.Equal(t, maxAttempts, w.a.attempts())
	m := w.list()[0]
	assert.Equal(t, Failed, m.State)
	assert.Equal(t, maxAttempts, m.Attempts)
	assert.NotNil(t, m.FinishedAt)

	w.put(to("a", "x"))
	assert.Equal(t, Failed, w.list()[0].State, "the same isn't tried again")
	w.a.fail(nil)
	w.put(to("a", "y"))
	w.run()
	assert.Equal(t, []string{"post C: y"}, w.a.sent())
}

func TestCredentialRefused(t *testing.T) {
	for _, problem := range []error{integration.ErrUnauthorized, integration.ErrRejected, integration.ErrNotSupported, errors.New("new")} {
		w := newWorld(t)
		w.a.fail(fmt.Errorf("%w: ask https://me:hunter2@chat.example.com", problem))
		var log strings.Builder
		w.sender.log = funcr.New(func(_, args string) { log.WriteString(args) }, funcr.Options{})
		w.put(to("a", "x", fallback("b")))
		w.run()
		m := w.list()[0]
		if integration.CodeOf(problem) == integration.CodeUnavailable {
			assert.Equal(t, Pending, m.State)
			continue
		}
		assert.Equal(t, Failed, m.State, problem)
		assert.Equal(t, 1, m.Attempts)
		assert.NotEmpty(t, m.Error)
		assert.NotContains(t, m.Error, "hunter2")
		assert.Contains(t, log.String(), "Giving up")
		assert.NotContains(t, log.String(), "hunter2")
		w.run()
		assert.Equal(t, []string{"post F: x"}, w.b.sent(), "the second destination doesn't wait then")
	}
}

func TestRateLimit(t *testing.T) {
	w := newWorld(t)
	w.a.fail(&integration.RateLimited{After: time.Hour})
	w.put(to("a", "x"))
	w.run()
	assert.WithinDuration(t, time.Now().Add(time.Hour), *w.list()[0].NextAttemptAt, 5*time.Second, "it asked for more than the first delay")
	w.put(to("a", "y", key("k2"), func(m *Message) { m.To.Channel = "D" }))
	w.put(to("b", "z", key("k3")))
	w.due()
	w.run()
	assert.Equal(t, 1, w.a.attempts(), "it counts for all its channels")
	assert.Equal(t, []string{"post C: z"}, w.b.sent())
	assert.Equal(t, 0, w.list()[1].Attempts)
}

func TestPace(t *testing.T) {
	w := newWorld(t)
	w.a.limits.Every = 200 * time.Millisecond
	for i := range 4 {
		w.put(to("a", fmt.Sprint(i), key(fmt.Sprint(i))))
	}
	w.put(to("a", "elsewhere", key("e"), func(m *Message) { m.To.Channel = "D" }))
	start := time.Now()
	w.run()
	assert.GreaterOrEqual(t, time.Since(start), 600*time.Millisecond)
	got := w.a.sent()
	require.Len(t, got, 5)
	assert.Contains(t, got[:2], "post D: elsewhere", "channels don't wait for each other")

	// Nothing starts that can't be sent in this run.
	w.a.limits.Every = time.Hour
	w.put(to("a", "a", key("a")))
	w.put(to("a", "b", key("b")))
	w.run()
	assert.Len(t, w.a.sent(), 1)
	w.run()
	assert.Empty(t, w.a.sent())
	assert.Equal(t, 0, w.list()[6].Attempts)
}

func TestSecondDestination(t *testing.T) {
	w := newWorld(t)
	w.b.fail(errDown)
	w.put(to("b", "x", fallback("a")))
	w.run()
	assert.Equal(t, []string{"b pending"}, w.states(), "it waits for some minutes")
	w.exec("UPDATE messages SET created_at = now() - interval '6 minutes'")
	w.run()
	w.run()
	assert.Equal(t, []string{"post F: x"}, w.a.sent())
	assert.Equal(t, []string{"b pending", "a sent"}, w.states(), "the first one is still tried")

	w.b.fail(nil)
	w.put(to("b", "done", resolved, fallback("a")))
	w.due()
	w.run()
	assert.Equal(t, []string{"update 1: done"}, w.a.sent(), "who has seen it also learns how it went on")
	assert.Equal(t, []string{"post C: done"}, w.b.sent())

	// Once the first one worked, the second one isn't needed.
	w.put(to("b", "y", key("y"), fallback("a")))
	w.run()
	w.exec("UPDATE messages SET created_at = now() - interval '6 minutes'")
	w.run()
	assert.Empty(t, w.a.sent())
}

// A reply for the second destination goes into the thread there, if it has any.
func TestSecondDestination_Replies(t *testing.T) {
	w := newWorld(t)
	other := func(m *Message) { m.To.Channel = "D" }
	w.a.fail(errDown)
	w.put(to("a", "x", other, fallback("a")))
	w.put(to("a", "x", key("x"), other, fallback("b")))
	w.exec("UPDATE messages SET created_at = now() - interval '6 minutes'")
	w.run()
	w.put(to("a", "e", key("k/e"), other, replyTo("k"), fallback("a")))
	w.put(to("a", "e", key("x/e"), other, replyTo("x"), fallback("b")))
	w.exec("UPDATE messages SET created_at = now() - interval '6 minutes'")
	w.a.fail(nil)
	w.exec("UPDATE messages SET next_attempt_at = now() + CASE WHEN key LIKE '%/fallback' THEN interval '0' ELSE interval '1 hour' END")
	w.run()
	w.run()
	assert.Equal(t, []string{"post F: x", "post F: e in 1"}, w.a.sent())
	assert.Equal(t, []string{"post F: x"}, w.b.sent())
}

func TestLate(t *testing.T) {
	w := newWorld(t)
	w.put(to("a", "x", func(m *Message) { m.Content.Text = "details" }))
	w.exec("UPDATE messages SET created_at = '2026-01-02T03:04:05Z'")
	w.run()
	assert.Equal(t, "This message is late. It couldn't be sent since 2026-01-02 03:04 UTC.\ndetails", w.a.last.Text)
	w.put(to("a", "y"))
	w.run()
	assert.Empty(t, w.a.last.Text, "a change isn't late")
}

func TestChangedWhileSending(t *testing.T) {
	w := newWorld(t)
	for _, c := range []*chat{w.a, w.b} {
		id := map[*chat]string{w.a: "a", w.b: "b"}[c]
		c.during(func() { w.put(to(id, "done", key(id), resolved)) })
		w.put(to(id, "x", key(id)))
	}
	w.run()
	w.run()
	assert.Equal(t, []string{"post C: x", "update 1: done"}, w.a.sent())
	assert.Equal(t, []string{"post C: x", "post C: done"}, w.b.sent())
	assert.Equal(t, []string{"a sent", "b sent", "b sent"}, w.states())
	assert.Equal(t, "x", w.list()[1].Title, "that is what people have seen")

	// What was refused may be right now.
	w.a.fail(integration.ErrRejected)
	w.a.during(func() { w.put(to("a", "better", key("r"))) })
	w.put(to("a", "wrong", key("r")))
	w.run()
	assert.Equal(t, Pending, w.list()[3].State)
}

func TestResultForTheIntegration(t *testing.T) {
	w := newWorld(t)
	known := func(id string) checks.Result {
		results, err := checks.New(w.set, w.db, logr.Discard()).Results(t.Context())
		require.NoError(t, err)
		return results[id]
	}
	inSettings := func(m *Message) { m.To.Channel = "" }
	post := func(id, k string, problem error, change ...func(*Message)) checks.Result {
		w.a.fail(problem)
		w.b.fail(problem)
		w.sender = NewSender(w.store, logr.Discard()) // Nothing is paused.
		w.put(to(id, k, append(change, key(k))...))
		w.run()
		return known(id)
	}
	assert.Nil(t, known("b").CheckedAt)
	assert.Nil(t, post("b", "limited", &integration.RateLimited{After: time.Hour}, inSettings).CheckedAt, "that says nothing")
	w.exec("DELETE FROM messages")
	w.exec("DELETE FROM jobs WHERE kind = $1", pauseKind)

	r := post("b", "1", nil, inSettings)
	assert.NotNil(t, r.CheckedAt)
	assert.Empty(t, r.Code)
	r = post("b", "2", fmt.Errorf("%w: ask https://me:hunter2@chat.example.com", integration.ErrGone), inSettings)
	assert.Equal(t, integration.CodeRejected, r.Code)
	assert.NotContains(t, r.Message, "hunter2")
	assert.Empty(t, post("b", "3", nil, inSettings).Code)
	assert.Nil(t, known("a").CheckedAt)

	assert.Empty(t, post("a", "4", nil).Code)
	assert.Empty(t, post("a", "5", integration.ErrRejected).Code, "others can still work than the channel that was named")
	assert.Equal(t, integration.CodeUnauthorized, post("a", "6", integration.ErrUnauthorized).Code)
	assert.Empty(t, post("a", "7", nil, inSettings).Code)
	assert.Empty(t, post("a", "7", integration.ErrRejected, inSettings, resolved).Code, "somebody deleted the message")
	assert.Equal(t, integration.CodeRejected, post("a", "8", integration.ErrRejected, inSettings).Code)
}

func TestDeletedAlert(t *testing.T) {
	w := newWorld(t)
	w.exec(`INSERT INTO alerts (id, receiver, group_key, state, severity, title, opened_at, last_seen_at) VALUES ('alert_1', 'r', sha256('x'), 'firing', 'info', 't', now(), now())`)
	about := func(m *Message) { m.Alert = "alert_1" }
	w.put(to("a", "x", about))
	list, err := w.store.List(t.Context(), Query{Alert: "alert_1", Limit: 1})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "alert_1", list[0].Alert)
	w.a.during(func() { w.exec("DELETE FROM alerts") })
	w.run()
	assert.Empty(t, w.list())
}

func TestLeftovers(t *testing.T) {
	w := newWorld(t)
	for _, k := range []string{"crashed", "old", "finished", "kept"} {
		w.put(to("a", k, key(k)))
	}
	w.exec("UPDATE messages SET attempts = $1 WHERE key = 'crashed'", maxAttempts)
	w.exec("UPDATE messages SET next_attempt_at = now() - interval '25 hours' WHERE key = 'old'")
	w.exec("UPDATE messages SET state = 'sent', sent_at = now(), finished_at = now() - interval '31 days' WHERE key = 'finished'")
	w.exec("UPDATE messages SET state = 'sent', sent_at = now(), finished_at = now() - interval '29 days' WHERE key = 'kept'")
	w.run()
	w.clean()
	assert.Empty(t, w.a.sent())
	list := w.list()
	require.Len(t, list, 3)
	assert.Equal(t, []string{"a failed", "a failed", "a sent"}, w.states())
	assert.Contains(t, list[0].Error, "stopped")
	assert.Contains(t, list[1].Error, "in time")
}

// What the service has accepted is saved, or it would be sent again.
func TestServerStopsWhileSending(t *testing.T) {
	w := newWorld(t)
	w.put(to("a", "x"))
	ctx, cancel := context.WithCancel(t.Context())
	w.a.during(cancel)
	jobs.NewRunner(w.db, logr.Discard()).Run(ctx, w.sender.Jobs()[1])
	assert.Equal(t, []string{"a sent"}, w.states())
	w.due()
	w.run()
	assert.Equal(t, []string{"post C: x"}, w.a.sent())
}

// The first server is stuck in a request when its lease ends, and the second takes over.
func TestServerThatLostItsLease(t *testing.T) {
	w := newWorld(t)
	w.put(to("a", "x"))
	w.a.during(func() {
		w.exec("UPDATE jobs SET leased_until = now()")
		w.due()
		assert.NoError(t, w.runWith(NewSender(w.store, logr.Discard())))
	})
	require.ErrorIs(t, w.runWith(w.sender), jobs.ErrLeaseLost)
	assert.Len(t, w.a.sent(), 2)
	assert.Equal(t, 2, w.list()[0].Attempts)
	assert.Equal(t, Sent, w.list()[0].State)
}

func TestPutAtTheSameTime(t *testing.T) {
	w := newWorld(t)
	w.put(to("b", "x"))
	w.run()
	var running sync.WaitGroup
	for range 8 {
		running.Go(func() { w.put(to("b", "done", resolved)) })
		running.Go(func() { w.put(to("a", "new", key("n"))) })
	}
	running.Wait()
	assert.Len(t, w.list(), 3)
}

func TestPut_Refuses(t *testing.T) {
	w := newWorld(t)
	for _, k := range []string{"", "a#2", "a/fallback", strings.Repeat("x", maxKey+1)} {
		err := w.db.InTx(t.Context(), func(tx pgx.Tx) error { return w.store.Put(t.Context(), tx, to("a", "x", key(k))) })
		require.ErrorIs(t, err, ErrKey, k)
	}
	w.put(to("a", "nul\x00", func(m *Message) { m.Content.Text = "\xff" }))
	assert.Equal(t, "nul", w.list()[0].Title)
}

// Another server may have the settings.
func TestNotSetUp(t *testing.T) {
	w := newWorld(t)
	w.put(to("c", "x", fallback("a")))
	w.run()
	assert.Equal(t, []string{"c pending"}, w.states())
	w.exec("UPDATE messages SET created_at = now() - interval '6 minutes'")
	w.run()
	assert.Equal(t, []string{"post F: x"}, w.a.sent())

	// What was left when the settings were removed doesn't stay forever.
	w.exec("UPDATE messages SET next_attempt_at = now() - interval '25 hours' WHERE integration = 'c'")
	w.exec("UPDATE messages SET finished_at = now() - interval '31 days' WHERE integration = 'a'")
	w.sender = NewSender(NewStore(w.db, &integration.Set{}), logr.Discard())
	require.Len(t, w.sender.Jobs(), 1)
	w.clean()
	assert.Equal(t, []string{"c failed"}, w.states())
	w.exec("UPDATE messages SET finished_at = now() - interval '31 days'")
	w.clean()
	assert.Empty(t, w.list())
}

func TestList(t *testing.T) {
	w := newWorld(t)
	for i := range 5 {
		w.put(to([]string{"a", "b"}[i%2], fmt.Sprint(i), key(fmt.Sprint(i))))
	}
	titles := func(q Query) (titles []string) {
		list, err := w.store.List(t.Context(), q)
		require.NoError(t, err)
		for _, m := range list {
			titles = append(titles, m.Title)
		}
		return titles
	}
	assert.Equal(t, []string{"4", "3"}, titles(Query{Limit: 2}))
	assert.Equal(t, []string{"2", "1"}, titles(Query{Limit: 2, Before: w.list()[3].ID}))
	assert.Equal(t, []string{"3", "1"}, titles(Query{Limit: 9, Integration: "b"}))
	assert.Empty(t, titles(Query{Limit: 9, State: Failed}))
	_, err := w.store.List(t.Context(), Query{})
	require.Error(t, err)
}

// The second destination has one message for all that follow each other at the first.
func TestSecondDestination_AfterSecondMessage(t *testing.T) {
	for _, down := range []bool{false, true} {
		w := newWorld(t)
		w.put(to("b", "firing-1", fallback("a")))
		w.run()
		w.b.fail(errDown)
		if down {
			w.a.fail(errDown)
		}
		w.put(to("b", "resolved", resolved, fallback("a")))
		w.run()
		w.old()
		w.run()
		w.run()
		w.put(to("b", "firing-2", fallback("a")))
		w.a.fail(nil)
		w.b.fail(nil)
		for range 2 {
			w.due()
			w.run()
		}
		assert.Equal(t, []string{"post C: firing-1", "post C: firing-2"}, w.b.sent())
		if down {
			assert.Equal(t, []string{"post F: firing-2"}, w.a.sent())
		} else {
			assert.Equal(t, []string{"post F: resolved", "update 1: firing-2"}, w.a.sent())
		}
		assert.Len(t, w.list(), 3)
	}
}

// Whoever takes over has what is right by now, also while somebody changes it.
func TestSecondDestination_ChangedMeanwhile(t *testing.T) {
	w := newWorld(t)
	w.a.fail(errDown)
	w.put(to("a", "firing", fallback("b")))
	w.run()
	w.old()
	require.NoError(t, w.db.InTx(t.Context(), func(tx pgx.Tx) error {
		if err := w.store.Put(t.Context(), tx, to("a", "done", resolved, fallback("b"))); err != nil {
			return err
		}
		w.run() // It doesn't wait for this transaction.
		return nil
	}))
	assert.Empty(t, w.b.sent())
	w.run()
	assert.Equal(t, []string{"post F: done"}, w.b.sent())
}

func TestChangedInTheLastAttempt(t *testing.T) {
	w := newWorld(t)
	w.a.fail(errDown)
	w.put(to("a", "firing", fallback("b")))
	w.exec("UPDATE messages SET attempts = $1", maxAttempts-1)
	w.a.during(func() { w.put(to("a", "done", resolved, fallback("b"))) })
	w.run()
	m := w.list()[0]
	assert.Equal(t, Pending, m.State)
	assert.Zero(t, m.Attempts)
	w.a.fail(nil)
	w.due()
	w.run()
	assert.Equal(t, []string{"post C: done"}, w.a.sent())
	assert.Empty(t, w.b.sent())
}

func TestTextWithEscapes(t *testing.T) {
	w := newWorld(t)
	for text, want := range map[string]string{
		`{"a":"\u0000b"}`: `{"a":"\u0000b"}`, `at the end \u0000`: `at the end \u0000`, `\\u0000`: `\\u0000`, "\\\x00\x00u0000": `\u0000`, "a\x00b": "ab",
	} {
		w.put(to("a", "x", key(text), func(m *Message) { m.Key = fmt.Sprintf("%x", text); m.Content.Text = text }))
		w.run()
		assert.Equal(t, want, w.a.last.Text)
	}
}

func TestTwoServersKeepThePace(t *testing.T) {
	w := newWorld(t)
	w.b.limits.Every = time.Hour
	for _, k := range []string{"1", "2", "3"} {
		w.put(to("b", k, key(k)))
	}
	for range 3 {
		require.NoError(t, w.runWith(NewSender(w.store, logr.Discard())))
	}
	assert.Len(t, w.b.sent(), 1)
	assert.Equal(t, []int{1, 0, 0}, []int{w.list()[0].Attempts, w.list()[1].Attempts, w.list()[2].Attempts})

	w.a.fail(&integration.RateLimited{After: time.Hour})
	for _, k := range []string{"4", "5", "6"} {
		w.put(to("a", k, key(k), func(m *Message) { m.To.Channel = k }))
		require.NoError(t, w.runWith(NewSender(w.store, logr.Discard())))
	}
	assert.Equal(t, 1, w.a.attempts())
	w.a.fail(nil)
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = $1", pauseKind)
	w.due()
	require.NoError(t, w.runWith(NewSender(w.store, logr.Discard())))
	assert.Len(t, w.a.sent(), 3)
}

// The job lets one server send at a time. This is for when two do it all the same.
func TestClaim(t *testing.T) {
	url := databasetest.URL(t)
	db, other := databasetest.Connect(t, url), databasetest.Connect(t, url)
	to := Destination{Integration: "a", Channel: "C"}
	take := func(db *database.DB, before func() error) error {
		return db.InTx(t.Context(), func(tx pgx.Tx) error {
			if err := claim(t.Context(), tx, to, time.Hour); err != nil {
				return err
			}
			return before()
		})
	}
	nothing := func() error { return nil }
	free := func() {
		_, err := db.Exec(t.Context(), "UPDATE jobs SET run_at = now() WHERE kind = $1", pauseKind)
		require.NoError(t, err)
	}
	for range 10 {
		var taken atomic.Int32
		var running sync.WaitGroup
		for i := range 8 {
			running.Go(func() {
				err := take([]*database.DB{db, other}[i%2], nothing)
				var early paused
				if err == nil {
					taken.Add(1)
				} else if assert.ErrorAs(t, err, &early) {
					assert.InDelta(t, time.Hour, time.Duration(early), float64(time.Minute))
				}
			})
		}
		running.Wait()
		assert.Equal(t, int32(1), taken.Load())
		free()
	}

	// The second one waits for the first one, and then goes by what that did.
	for _, result := range []error{nil, errors.New("nothing to send")} {
		second := make(chan error, 1)
		first := take(db, func() error {
			go func() { second <- take(other, nothing) }()
			require.Eventually(t, func() bool {
				waiting := false
				assert.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&waiting) },
					"SELECT EXISTS (SELECT FROM pg_locks WHERE NOT granted)"))
				return waiting
			}, 10*time.Second, 5*time.Millisecond)
			return result
		})
		require.ErrorIs(t, first, result)
		var err error
		select {
		case err = <-second:
		case <-time.After(30 * time.Second):
			t.Fatal("the second one still waits")
		}
		if result == nil {
			var early paused
			require.ErrorAs(t, err, &early)
			assert.NotEmpty(t, early.Error())
			free()
		} else {
			require.NoError(t, err)
		}
	}
}

func TestTwoServersSendAtOnce(t *testing.T) {
	url := databasetest.URL(t)
	for _, every := range []time.Duration{150 * time.Millisecond, time.Hour} {
		w := newWorld(t)
		w.a.limits.Every = every
		w.db = databasetest.Connect(t, url)
		w.exec("DELETE FROM messages")
		w.exec("DELETE FROM jobs")
		w.store = NewStore(w.db, w.set)
		for i := range 6 {
			w.put(to("a", fmt.Sprint(i), key(fmt.Sprint(i))))
		}
		var running sync.WaitGroup
		for _, name := range []string{"one", "two"} {
			db := databasetest.Connect(t, url)
			job := NewSender(NewStore(db, w.set), logr.Discard()).Jobs()[1]
			job.Name = name // With the same name, one would wait for the lease.
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			run := job.Run
			job.Run = func(ctx context.Context, lease *jobs.Lease) error {
				defer cancel()
				err := run(ctx, lease)
				assert.NoError(t, err)
				return err
			}
			running.Go(func() { jobs.NewRunner(db, logr.Discard()).Run(ctx, job) })
		}
		running.Wait()
		if every == time.Hour {
			assert.Len(t, w.a.sent(), 1)
			continue
		}
		assert.Len(t, w.a.sent(), 6)
		for i := 1; i < len(w.a.times); i++ {
			assert.GreaterOrEqual(t, w.a.times[i].Sub(w.a.times[i-1]), every-50*time.Millisecond)
		}
	}
}

// Runners and pools of any version leave the pauses alone.
func TestPausesAreNoJobs(t *testing.T) {
	w := newWorld(t)
	w.exec("INSERT INTO clusters (name) VALUES ('east')")
	w.exec("INSERT INTO jobs (kind, key, run_at) VALUES ($1, 'a/C', now() - interval '1 minute')", pauseKind)
	ran := false
	kind := jobs.Kind{Name: "other", Every: time.Hour, Timeout: time.Minute, Run: func(context.Context, *jobs.Lease) error { ran = true; return nil }}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	jobs.NewRunner(w.db, logr.Discard()).Run(ctx, kind)
	assert.True(t, ran)
	pooled := jobs.Pool{Kind: jobs.Kind{Name: "pooled", Every: time.Hour, Timeout: time.Minute, Run: kind.Run}, Workers: 1, PerCluster: 1,
		Clusters: func(context.Context) ([]int64, error) { return []int64{1}, nil }}
	ctx, cancel = context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	jobs.NewRunner(w.db, logr.Discard()).RunPool(ctx, pooled)
	attempts, rows := -1, 0
	count := func() {
		rows = 0
		require.NoError(t, w.db.Query(t.Context(), func(r pgx.Rows) error { rows++; return r.Scan(&attempts) }, "SELECT attempt FROM jobs WHERE kind = $1", pauseKind))
	}
	count()
	assert.Equal(t, 1, rows)
	assert.Zero(t, attempts)

	w.clean()
	count()
	assert.Equal(t, 1, rows, "it can still be needed")
	w.exec("UPDATE jobs SET run_at = now() - interval '2 hours' WHERE kind = $1", pauseKind)
	w.clean()
	count()
	assert.Zero(t, rows)
}

func TestOtherDestination(t *testing.T) {
	elsewhere := func(m *Message) { m.To.Channel = "D" }
	w := newWorld(t)
	w.a.fail(integration.ErrRejected)
	w.put(to("a", "firing"))
	w.run()
	w.a.fail(nil)
	w.put(to("a", "firing", elsewhere))
	w.run()
	assert.Equal(t, []string{"post D: firing"}, w.a.got, "the channel was wrong")
	assert.Len(t, w.list(), 1)

	// Who has seen the first one doesn't lose it.
	w.put(to("b", "done", resolved))
	w.put(to("b", "done", resolved))
	w.run()
	assert.Equal(t, []string{"post C: done"}, w.b.sent())
	assert.Equal(t, []string{"a sent", "b sent"}, w.states())
	w.put(to("a", "done", resolved, elsewhere))
	w.run()
	w.put(to("a", "details", key("k/e"), elsewhere, replyTo("k")))
	w.run()
	assert.Equal(t, []string{"post D: firing", "post D: done", "post D: details in 2"}, w.a.sent(), "the thread is that of the last message there")

	// What happens while it is sent to the old one.
	w = newWorld(t)
	w.a.during(func() { w.put(to("b", "x")) })
	w.put(to("a", "x"))
	w.run()
	assert.Equal(t, []string{"b pending"}, w.states())
	w.run()
	assert.Equal(t, []string{"post C: x"}, w.b.sent())
}

func TestRefusedChange(t *testing.T) {
	refuseUpdates := func(w *world, err error) { w.a.mu.Lock(); w.a.noUpdate = err; w.a.mu.Unlock() }
	w := newWorld(t)
	w.put(to("a", "firing", fallback("b")))
	w.run()
	refuseUpdates(w, integration.ErrRejected)
	w.put(to("a", "more details", fallback("b")))
	w.run()
	w.run()
	assert.Equal(t, []string{"post C: firing"}, w.a.sent(), "only another state is worth another message")
	assert.Equal(t, []string{"a failed"}, w.states())
	w.put(to("a", "done", resolved, fallback("b")))
	w.run()
	w.run()
	w.put(to("a", "firing again", fallback("b")))
	w.run()
	w.run()
	assert.Equal(t, []string{"post C: done", "post C: firing again"}, w.a.sent())
	assert.Empty(t, w.b.sent())

	// Nothing can be sent there any more.
	w.a.fail(integration.ErrRejected)
	w.put(to("a", "over", resolved, fallback("b")))
	for range 3 {
		w.run()
	}
	assert.Equal(t, []string{"post F: over"}, w.b.sent())
	assert.Equal(t, []string{"a failed", "b sent"}, w.states())

	w = newWorld(t)
	w.put(to("a", "firing", fallback("b")))
	w.run()
	w.exec("UPDATE messages SET created_at = now() - interval '3 days'")
	refuseUpdates(w, integration.ErrUnauthorized)
	w.put(to("a", "done", resolved, fallback("b")))
	w.run()
	w.run()
	assert.Equal(t, []string{"post F: done"}, w.b.sent())
	assert.Empty(t, w.b.last.Text, "that isn't late")
}

// The one that failed says less than the one after it.
func TestRefusedChange_OldDestination(t *testing.T) {
	w := newWorld(t)
	w.put(to("a", "firing", fallback("b")))
	w.run()
	w.a.fail(errDown)
	w.put(to("a", "done", resolved, fallback("b")))
	w.run()
	w.put(to("b", "firing again", fallback("b")))
	w.a.fail(integration.ErrUnauthorized)
	w.due()
	w.run()
	assert.Equal(t, []string{"post C: firing again"}, w.b.sent())
	assert.Equal(t, []string{"a failed", "b sent"}, w.states())
}

func TestLate_SinceWhen(t *testing.T) {
	w := newWorld(t)
	w.b.fail(errDown)
	w.put(to("b", "x", fallback("a")))
	w.exec("UPDATE messages SET created_at = '2026-01-02T03:04:05Z'")
	w.run()
	w.run()
	assert.Contains(t, w.a.last.Text, "since 2026-01-02 03:04 UTC", "the second destination is late as well")

	w = newWorld(t)
	w.a.fail(integration.ErrRejected)
	w.put(to("a", "firing"))
	w.run()
	w.exec("UPDATE messages SET created_at = now() - interval '3 days'")
	w.a.fail(nil)
	w.put(to("a", "new"))
	w.run()
	assert.Equal(t, []string{"post C: new"}, w.a.sent())
	assert.Empty(t, w.a.last.Text)
}

func TestClean_KeepsWhatIsFiring(t *testing.T) {
	w := newWorld(t)
	w.exec(`INSERT INTO alerts (id, receiver, group_key, state, severity, title, opened_at, last_seen_at) VALUES ('alert_1', 'r', sha256('x'), 'firing', 'info', 't', now(), now())`)
	about := func(m *Message) { m.Alert = "alert_1" }
	w.put(to("a", "firing", about))
	w.run()
	w.exec("UPDATE messages SET finished_at = now() - interval '31 days'")
	w.clean()
	w.put(to("a", "done", about, resolved))
	w.run()
	assert.Equal(t, []string{"post C: firing", "update 1: done"}, w.a.sent())
	w.exec("UPDATE alerts SET state = 'resolved', ended_at = now()")
	w.exec("UPDATE messages SET finished_at = now() - interval '31 days'")
	w.clean()
	assert.Empty(t, w.list())
}

// Nothing is sent that can't be counted.
func TestDatabaseFails(t *testing.T) {
	fail := func(w *world, when, table, condition string) {
		w.exec("CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'the disk is full'; END $$")
		w.exec("CREATE TRIGGER fail BEFORE " + when + " ON " + table + " " + condition + " EXECUTE FUNCTION fail()")
	}
	const pauses = "FOR EACH ROW WHEN (NEW.kind = '" + pauseKind + "')"
	for name, test := range map[string]struct {
		before, during func(w *world)
		attempts       int
	}{
		"no table":       {before: func(w *world) { w.exec("ALTER TABLE messages RENAME TO gone") }},
		"no change":      {before: func(w *world) { fail(w, "UPDATE", "messages", "") }},
		"no new message": {before: func(w *world) { w.old(); fail(w, "INSERT", "messages", "") }},
		"no claim":       {before: func(w *world) { fail(w, "INSERT OR UPDATE", "jobs", pauses) }},
		"no pause":       {during: func(w *world) { fail(w, "INSERT OR UPDATE", "jobs", pauses) }, attempts: 1},
		"no result":      {during: func(w *world) { fail(w, "INSERT OR UPDATE", "integration_checks", "") }, attempts: 1},
		"not saved":      {during: func(w *world) { fail(w, "UPDATE", "messages", "") }, attempts: 1},
	} {
		w := newWorld(t)
		w.put(to("a", "x", fallback("b")))
		if test.before != nil {
			test.before(w)
		} else {
			w.a.during(func() { test.during(w) })
		}
		require.Error(t, w.runWith(w.sender), name)
		assert.Equal(t, test.attempts, w.a.attempts(), name)
		assert.Empty(t, w.b.sent(), name)
		if name != "no table" {
			assert.Equal(t, []string{"a pending"}, w.states(), name)
			assert.Equal(t, test.attempts, w.list()[0].Attempts, name)
		}
	}

	w := newWorld(t)
	clean := w.sender.Jobs()[0]
	once := func() (err error) {
		w.exec("UPDATE jobs SET run_at = now()")
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		job := clean
		job.Run = func(ctx context.Context, lease *jobs.Lease) error {
			defer cancel()
			err = clean.Run(ctx, lease)
			return err
		}
		jobs.NewRunner(w.db, logr.Discard()).Run(ctx, job)
		return err
	}
	fail(w, "DELETE", "messages", "")
	require.ErrorContains(t, once(), "the disk is full")
	w.exec("ALTER TABLE messages RENAME TO gone")
	require.Error(t, once())
}

// A message that this version can't read doesn't stop the others.
func TestUnreadable(t *testing.T) {
	w := newWorld(t)
	w.put(to("a", "x", fallback("b")))
	w.exec(`UPDATE messages SET content = content || '{"Facts": 5}'`)
	w.put(to("a", "y", key("y")))
	w.old()
	w.run()
	w.run()
	assert.Equal(t, []string{"a failed", "a sent", "b sent"}, w.states())
	assert.Equal(t, []string{"post C: y"}, w.a.sent())
	assert.Equal(t, []string{"post F: x"}, w.b.sent(), "what can be read of it isn't lost")
}

func TestPut_NoJSON(t *testing.T) {
	w := newWorld(t)
	m := to("a", "x", func(m *Message) {
		m.Content.Changes = []integration.ChangeLine{{At: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}}
	})
	require.NoError(t, w.db.InTx(t.Context(), func(tx pgx.Tx) error {
		require.Error(t, w.store.Put(t.Context(), tx, m))
		return w.store.Put(t.Context(), tx, to("a", "y"))
	}), "the caller can go on")
	_, err := w.store.List(t.Context(), Query{})
	require.Error(t, err)
}

func TestLongError(t *testing.T) {
	w := newWorld(t)
	w.a.fail(fmt.Errorf("%w: %s", integration.ErrRejected, strings.Repeat("ü", 2*maxError)))
	w.put(to("a", "x"))
	w.run()
	assert.Len(t, []rune(w.list()[0].Error), maxError+1)
}

// Without a server for a day, both jobs are due at once, and any server can do them.
func TestSecondDestination_AfterADay(t *testing.T) {
	for _, first := range []string{"send", "clean", "clean without settings"} {
		w := newWorld(t)
		w.b.fail(errDown)
		w.put(to("b", "x", fallback("a")))
		w.exec("UPDATE messages SET created_at = now() - interval '25 hours', next_attempt_at = now() - interval '25 hours'")
		sender := w.sender
		switch first {
		case "clean without settings":
			w.sender = NewSender(NewStore(w.db, &integration.Set{}), logr.Discard())
			fallthrough
		case "clean":
			w.clean()
		}
		w.sender = sender
		w.run()
		w.run()
		assert.Equal(t, []string{"post F: x"}, w.a.sent(), first)
		assert.Equal(t, []string{"b failed", "a sent"}, w.states(), first)
	}
}

// A chat has a message of the alert, and waits to tell of another state.
func TestSecondDestination_ChangeWaits(t *testing.T) {
	w := newWorld(t)
	w.put(to("a", "firing", fallback("b")))
	w.run()
	w.put(to("a", "done", resolved, fallback("b")))
	w.run()
	w.exec("UPDATE messages SET created_at = now() - interval '3 days'")
	w.a.fail(errDown)
	w.put(to("a", "firing again", fallback("b")))
	w.run()
	w.run()
	assert.Empty(t, w.b.sent(), "it hasn't waited for long")
	w.old()
	w.put(to("a", "firing with details", fallback("b")))
	w.run()
	w.run()
	assert.Equal(t, []string{"post F: firing with details"}, w.b.sent(), "it has waited since the state changed")
	assert.Empty(t, w.b.last.Text, "that isn't late")
	assert.Equal(t, []string{"a pending", "b sent"}, w.states())
	w.a.fail(nil)
	w.due()
	w.run()
	assert.Equal(t, []string{"post C: firing", "update 1: done", "update 1: firing with details"}, w.a.sent())

	// Another text, or a state that people see already, isn't worth a second destination.
	w = newWorld(t)
	w.put(to("a", "firing", fallback("b")))
	w.run()
	w.a.fail(errDown)
	w.put(to("a", "details", fallback("b")))
	w.run()
	w.old()
	w.run()
	w.put(to("a", "done", resolved, fallback("b")))
	w.old()
	w.put(to("a", "firing again", fallback("b")))
	w.run()
	w.run()
	assert.Empty(t, w.b.sent())
	w.put(to("a", "done again", resolved, fallback("b")))
	w.run()
	w.run()
	assert.Empty(t, w.b.sent(), "this one has just begun to wait")
	w.old()
	w.run()
	w.run()
	assert.Equal(t, []string{"post F: done again"}, w.b.sent())

	// The state changed while the message was sent.
	w = newWorld(t)
	w.a.during(func() {
		w.put(to("a", "done", resolved, fallback("b")))
		w.a.mu.Lock()
		w.a.noUpdate = errDown
		w.a.mu.Unlock()
	})
	w.put(to("a", "firing", fallback("b")))
	w.run()
	w.exec("UPDATE messages SET created_at = now() - interval '3 days'")
	w.run()
	assert.Empty(t, w.b.sent())
	w.exec("UPDATE messages SET content = content || jsonb_build_object('Since', '2026-01-02T03:04:05Z'::text)")
	w.run()
	w.run()
	assert.Equal(t, []string{"post F: done"}, w.b.sent())
	assert.Contains(t, w.b.last.Text, "since 2026-01-02 03:04 UTC")
}

// What the old destination refuses isn't right any more, because the alert fires again.
func TestRefusedChange_AfterMoving(t *testing.T) {
	w := newWorld(t)
	moved := func(m *Message) { m.To.Channel = "NEW" }
	w.put(to("a", "firing", fallback("b")))
	w.run()
	w.a.fail(errDown)
	w.put(to("a", "done", resolved, fallback("b")))
	w.run()
	w.put(to("a", "firing again", moved, fallback("b")))
	w.a.fail(nil)
	w.a.noUpdate = errDown
	w.run()
	w.old()
	w.due()
	w.run()
	w.run()
	assert.Equal(t, []string{"post C: firing", "post NEW: firing again"}, w.a.sent())
	assert.Empty(t, w.b.sent(), "the old state isn't for the second destination either")
	w.a.noUpdate = integration.ErrRejected
	w.due()
	for range 3 {
		w.run()
	}
	assert.Empty(t, w.a.sent())
	assert.Empty(t, w.b.sent())
	assert.Equal(t, []string{"a failed", "a sent"}, w.states())
}
