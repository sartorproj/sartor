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
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/visible"
)

// asked is a service that can be asked.
type asked struct {
	mu      sync.Mutex
	asked   []string
	answers map[string]any // an integration.Signal or an error
	hold    chan struct{}
}

func (s *asked) Refresh(ctx context.Context, _ integration.SignalType, id string) (integration.Signal, error) {
	s.mu.Lock()
	hold := s.hold
	s.asked = append(s.asked, id)
	answer := s.answers[id]
	s.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return integration.Signal{}, integration.ErrUnavailable
		}
	}
	if err, ok := answer.(error); ok {
		return integration.Signal{}, err
	}
	signal, ok := answer.(integration.Signal)
	if !ok {
		return signal, integration.ErrRejected
	}
	return signal, nil
}

func (s *asked) answer(id string, a any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[id] = a
}

func (s *asked) questions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.asked
	s.asked = nil
	return list
}

// asking returns a fixture whose receiver signed can be asked.
func asking(t *testing.T) (*fixture, *asked, *asker) {
	f := newFixture(t)
	s := &asked{answers: map[string]any{}}
	q := newAsker(f.Alerts, signed, s)
	q.settled, q.backoff = 0, time.Millisecond
	f.asking[signed] = q
	return f, s, q
}

// all asks for everything that waits.
func (q *asker) all(ctx context.Context) {
	for n, ok := q.next(); ok; n, ok = q.next() {
		q.ask(ctx, n)
	}
}

func (f *fixture) incidents(states ...string) map[string]Incident {
	f.t.Helper()
	list, total, err := f.Incidents(f.t.Context(), visible.Everything(), Filter{Limit: 100, States: states})
	require.NoError(f.t, err)
	require.Len(f.t, list, total)
	out := map[string]Incident{}
	for _, i := range list {
		out[i.ExternalID] = i
	}
	return out
}

func outage(id string, state integration.State, ago time.Duration) integration.Signal {
	return integration.Signal{
		Type: integration.IncidentSignal, Fingerprint: id, State: state, Severity: integration.Critical, Title: "Checkout is down",
		SourceURL: "https://app.example.com/1", At: time.Now().Add(-ago).Truncate(time.Microsecond),
	}
}

func hidden(id string, ago time.Duration) integration.Signal {
	return integration.Signal{
		Type: integration.IncidentSignal, Fingerprint: id, State: integration.UnknownState, Restricted: true, At: time.Now().Add(-ago),
	}
}

func TestUnknownState(t *testing.T) {
	f, s, q := asking(t)
	f.signed("1", outage("a", integration.Firing, time.Hour))
	q.all(t.Context())
	assert.Equal(t, []string{"a"}, s.questions())

	f.signed("2", hidden("a", time.Minute), hidden("b", time.Minute))
	q.all(t.Context())
	assert.Empty(t, s.questions(), "nobody asks for what is private")
	for id, i := range f.incidents() {
		assert.Equal(t, "unknown", i.State, id)
		assert.True(t, i.Restricted)
		assert.Equal(t, "Restricted incident", i.Title)
		assert.Equal(t, "unknown", i.Severity)
		assert.Empty(t, i.SourceURL)
		assert.Nil(t, i.EndedAt, "it isn't known to be over")
		assert.WithinDuration(t, time.Now(), i.LastSeenAt, time.Minute)
	}
	assert.Len(t, f.incidents("unknown"), 2)
	assert.Empty(t, f.incidents("firing"), "or to be open")
	soon := time.Now().Add(time.Hour)
	list, _, err := f.Incidents(t.Context(), visible.Everything(), Filter{Limit: 10, Since: &soon})
	require.NoError(t, err)
	assert.Empty(t, list, "or to go on")

	f.signed("3", outage("a", integration.Firing, 30*time.Minute))
	assert.Equal(t, "unknown", f.incidents()["a"].State, "what comes late from before it was private changes nothing")
	q.all(t.Context())
	assert.Empty(t, s.questions(), "and nobody asks for it")

	f.pass(2 * time.Hour)
	q.addStale(t.Context())
	q.all(t.Context())
	assert.Empty(t, s.questions(), "nothing waits for its end")

	f.pass(KeepEnded - 3*time.Hour)
	f.signed("4", hidden("b", 0))
	f.pass(2 * time.Hour)
	f.maintained()
	assert.Len(t, f.incidents(), 1, "it is deleted 90 days after its last event")
	assert.Contains(t, f.incidents(), "b")
	f.signed("5", hidden("a", 0))
	assert.Equal(t, "unknown", f.incidents()["a"].State, "and a new event brings it back")

	f.signed("6", outage("a", integration.Firing, 0))
	i := f.incidents()["a"]
	assert.Equal(t, "firing", i.State, "it is public again")
	assert.False(t, i.Restricted)
	assert.Equal(t, "Checkout is down", i.Title)
}

func TestEndStays(t *testing.T) {
	f := newFixture(t)
	f.signed("1", outage("a", integration.Resolved, time.Hour))
	ended := *f.incidents()["a"].EndedAt
	changed := outage("a", integration.Resolved, time.Minute)
	changed.Title = "Another title"
	f.signed("2", changed)
	i := f.incidents()["a"]
	assert.Equal(t, "Another title", i.Title)
	assert.Equal(t, ended, *i.EndedAt)

	f.signed("3", outage("a", integration.Firing, 30*time.Second))
	assert.Nil(t, f.incidents()["a"].EndedAt, "it was opened again")
	f.signed("4", outage("a", integration.Resolved, 0))
	assert.True(t, f.incidents()["a"].EndedAt.After(ended))
}

func alertSignal(id string, state integration.State, ago time.Duration) integration.Signal {
	return integration.Signal{
		Type: integration.AlertSignal, Fingerprint: id, State: state, Title: "Disk is full", Description: "On node 1",
		Labels: map[string]string{"node": "1"}, At: time.Now().Add(-ago).Truncate(time.Microsecond),
	}
}

func TestRefresh(t *testing.T) {
	f, s, q := asking(t)
	first := alertSignal("x", integration.Firing, time.Hour)
	incident := outage("x", integration.Firing, time.Hour)
	s.answer("x", first)
	f.signed("1", first)
	q.all(t.Context())
	assert.Equal(t, int64(1), f.signal(signed, "x").SeenCount, "an answer without news isn't a delivery")

	// Both have the same id, and are asked for on their own.
	f.signed("2", incident)
	s.answer("x", outage("x", integration.Resolved, time.Minute))
	q.all(t.Context())
	assert.Equal(t, []string{"x", "x"}, s.questions())
	assert.Equal(t, "resolved", f.incidents()["x"].State, "the end came with the answer")
	assert.Equal(t, "firing", f.one().State)

	// An answer that is older than what came meanwhile changes nothing.
	f.signed("3", alertSignal("x", integration.Resolved, 0))
	s.answer("x", first)
	q.all(t.Context())
	assert.Equal(t, "resolved", f.one().State)
}

func TestStale(t *testing.T) {
	f, s, q := asking(t)
	f.signed("1", alertSignal("lost-end", integration.Firing, time.Hour), alertSignal("still", integration.Firing, time.Hour),
		outage("over", integration.Firing, time.Hour), outage("ended", integration.Resolved, time.Hour))
	for _, ok := q.next(); ok; _, ok = q.next() {
	}
	s.answer("still", alertSignal("still", integration.Firing, time.Hour))
	s.answer("lost-end", alertSignal("lost-end", integration.Resolved, 0))
	s.answer("over", outage("over", integration.Resolved, 0))
	q.addStale(t.Context())
	q.all(t.Context())
	assert.Empty(t, s.questions(), "something was heard of them just now")

	f.pass(2 * time.Hour)
	q.addStale(t.Context())
	q.addStale(t.Context())
	q.all(t.Context())
	assert.ElementsMatch(t, []string{"lost-end", "still", "over"}, s.questions(), "once each")
	assert.Equal(t, "resolved", f.signal(signed, "lost-end").State)
	assert.Equal(t, "firing", f.signal(signed, "still").State)
	assert.Equal(t, "resolved", f.incidents()["over"].State)
	q.addStale(t.Context())
	q.all(t.Context())
	assert.Empty(t, s.questions())

	// Another server asked while it waited here.
	f.pass(2 * time.Hour)
	q.addStale(t.Context())
	f.exec("UPDATE alert_signals SET last_seen_at = now()")
	q.all(t.Context())
	assert.Empty(t, s.questions())

	restricted := alertSignal("private", integration.Firing, time.Hour)
	restricted.Restricted = true
	f.signed("2", restricted)
	f.pass(2 * time.Hour)
	f.exec("UPDATE alert_signals SET last_seen_at = now() WHERE fingerprint = 'still'")
	q.addStale(t.Context())
	q.all(t.Context())
	assert.Empty(t, s.questions(), "nobody asks for private alerts either")
}

func TestGone(t *testing.T) {
	f, s, q := asking(t)
	f.signed("1", alertSignal("a", integration.Firing, time.Hour), outage("i", integration.Firing, time.Hour))
	s.answer("a", integration.ErrGone)
	s.answer("i", integration.ErrGone)
	q.all(t.Context())
	assert.Equal(t, "firing", f.one().State, "the key can be of another account")
	assert.Equal(t, "firing", f.incidents()["i"].State)

	s.answer("other", outage("other", integration.Firing, time.Hour))
	f.signed("2", outage("other", integration.Firing, time.Hour))
	f.signed("3", alertSignal("a", integration.Firing, time.Minute), outage("i", integration.Firing, time.Minute))
	q.all(t.Context())
	a := f.one()
	assert.Equal(t, "lost", a.State)
	assert.Equal(t, "Restricted alert", a.Title)
	assert.NotContains(t, fmt.Sprint(a), "Disk is full")
	assert.NotContains(t, fmt.Sprint(a), "node")
	i := f.incidents()["i"]
	assert.Equal(t, "unknown", i.State, "deleted and private look the same")
	assert.True(t, i.Restricted)
	assert.Equal(t, "Restricted incident", i.Title)
}

// Without its event, only an open incident is found to be private, and after a restart not
// before the service has answered for something.
func TestGone_AfterRestart(t *testing.T) {
	f, s, q := asking(t)
	for _, id := range []string{"open", "other"} {
		s.answer(id, outage(id, integration.Firing, time.Hour))
	}
	s.answer("over", outage("over", integration.Resolved, time.Hour))
	f.signed("1", outage("open", integration.Firing, time.Hour), outage("over", integration.Resolved, time.Hour))
	q.all(t.Context())
	assert.ElementsMatch(t, []string{"open", "over"}, s.questions())

	s.answer("open", integration.ErrGone)
	s.answer("over", integration.ErrGone)
	q = newAsker(f.Alerts, signed, s)
	q.settled, q.backoff = 0, time.Millisecond
	f.asking[signed] = q
	later := func() {
		f.pass(2 * time.Hour)
		q.addStale(t.Context())
		q.all(t.Context())
	}
	later()
	assert.Equal(t, []string{"open"}, s.questions(), "one that is over isn't asked for again")
	assert.Equal(t, "Checkout is down", f.incidents()["open"].Title, "the key can be of another account")

	f.signed("2", outage("other", integration.Firing, 0))
	q.all(t.Context())
	later()
	assert.Equal(t, "Restricted incident", f.incidents()["open"].Title)
	assert.Equal(t, "Checkout is down", f.incidents()["over"].Title)
}

// The audit log isn't changed afterwards, and docs/incident-io.md says so.
func TestGone_AuditLog(t *testing.T) {
	f, s, q := asking(t)
	q.proven.Store(true)
	s.answer("a", integration.ErrGone)
	s.answer("i", integration.ErrGone)
	f.signed("1", alertSignal("a", integration.Firing, time.Hour), outage("i", integration.Firing, time.Hour))
	q.all(t.Context())
	assert.Equal(t, "Restricted alert", f.one().Title)
	var log string
	require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&log) },
		"SELECT coalesce(string_agg(action || ' ' || details::text, ' '), '') FROM audit_events"))
	assert.Contains(t, log, "Disk is full")
	assert.NotContains(t, log, "On node 1", "only the title")
	assert.NotContains(t, log, "Checkout is down", "and nothing of incidents")
}

// Run asks and looks for what is stale at the same time, and both can fail.
func TestLog_Together(t *testing.T) {
	f, _, q := asking(t)
	var all sync.WaitGroup
	for range 10 {
		all.Go(func() { q.log(integration.ErrUnavailable) })
	}
	all.Wait()
	assert.Equal(t, 1, strings.Count(f.log.String(), "couldn't be asked"))
}

func TestAsk_Failures(t *testing.T) {
	f, s, q := asking(t)
	n := question{kind: integration.IncidentSignal, fingerprint: "a"}
	f.signed("1", outage("a", integration.Firing, 0))
	q.next()
	for name, c := range map[string]struct {
		err   error
		times int
	}{
		"away":         {integration.ErrUnavailable, askAttempts},
		"limited":      {&integration.RateLimited{}, askAttempts},
		"refused":      {integration.ErrUnauthorized, 1},
		"rejected":     {integration.ErrRejected, 1},
		"no such type": {integration.ErrNotSupported, 1},
	} {
		s.answer("a", c.err)
		q.ask(t.Context(), n)
		assert.Len(t, s.questions(), c.times, name)
	}
	assert.Equal(t, 1, strings.Count(f.log.String(), "couldn't be asked"), "the log isn't full of it")

	s.answer("a", &integration.RateLimited{After: time.Hour})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	q.ask(ctx, n)
	assert.Len(t, s.questions(), 1, "it waits as long as the service wants")

	for i := range maxAsking + 10 {
		q.add(question{fingerprint: fmt.Sprint(i)})
	}
	q.add(question{fingerprint: "0"})
	assert.Len(t, q.list, maxAsking)
	assert.Len(t, q.known, maxAsking)
}

// The sender doesn't wait for the service to be asked, and Run ends with its context.
func TestRun(t *testing.T) {
	f, s, _ := asking(t)
	s.hold = make(chan struct{})
	s.answer("a", outage("a", integration.Resolved, 0))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { f.Run(ctx); close(done) }()
	start := time.Now()
	for i := range 20 {
		f.signed(fmt.Sprint(i), outage("a", integration.Firing, time.Hour))
	}
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, "firing", f.incidents()["a"].State)
	close(s.hold)
	require.Eventually(t, func() bool { return f.incidents()["a"].State == "resolved" }, 10*time.Second, 20*time.Millisecond)
	assert.Less(t, len(s.questions()), 10, "many deliveries are few questions")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run goes on")
	}
}

// Without the database, nothing is asked, and Run still ends.
func TestAsk_DatabaseAway(t *testing.T) {
	(*Alerts)(nil).Run(t.Context())

	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	f := fixtureFor(t, databasetest.Connect(t, proxy.URL))
	s := &asked{answers: map[string]any{}}
	q := newAsker(f.Alerts, signed, s)
	q.settled, q.backoff = 0, time.Millisecond
	f.signed("1", outage("a", integration.Firing, time.Hour))
	proxy.Cut()
	q.add(question{kind: integration.IncidentSignal, fingerprint: "a"})
	q.all(t.Context())
	assert.Empty(t, s.questions())
	assert.Contains(t, f.log.String(), "couldn't be asked")
	f.log.Reset()
	q.logged = time.Time{}
	q.addStale(t.Context())
	assert.Contains(t, f.log.String(), "couldn't be asked")
	require.ErrorIs(t, f.refreshed(t.Context(), signed, outage("a", integration.Resolved, 0)), database.ErrUnavailable)
}

func TestSiteOf(t *testing.T) {
	for link, want := range map[string]string{
		"https://One.pagerduty.example.com/incidents/1": "one.pagerduty.example.com", "": "", "https://exa mple.com": "",
	} {
		assert.Equal(t, want, siteOf(link), link)
	}
}

// Only those that can be asked are.
func TestAsking(t *testing.T) {
	f := fixtureFor(t, databasetest.New(t))
	assert.Empty(t, f.asking)
	body, err := json.Marshal(integration.Delivery{ID: "1", Signals: []integration.Signal{outage("a", integration.Firing, 0)}})
	require.NoError(t, err)
	require.NoError(t, f.send(signed, http.Header{"Signature": {fmt.Sprint("signed ", len(body))}}, string(body)))
	assert.Equal(t, "firing", f.incidents()["a"].State)
}
