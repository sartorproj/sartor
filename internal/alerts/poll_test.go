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
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/integration/incidentio"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
)

// incidentList is the list of incidents of incident.io, as its documentation describes it:
// the newest first, and pages that go on after the id of an incident.
type incidentList struct {
	t *testing.T

	mu        sync.Mutex
	incidents []object
	asked     []string // the cursor of each request, and " " for none
	// perPage is less than what is asked for, which can happen.
	perPage int
	// during is called before the answer, with the number of the request.
	during func(n int) (status int)
	// clock is how far that of the service is ahead.
	clock time.Duration
}

func (l *incidentList) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after := q.Get("after")
	l.mu.Lock()
	l.asked = append(l.asked, after+" ")
	n, during := len(l.asked), l.during
	l.mu.Unlock()
	w.Header().Set("Date", time.Now().Add(l.clock).UTC().Format(http.TimeFormat))
	if during != nil {
		if status := during(n); status != 0 {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(status)
			return
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	since, err := time.Parse(time.DateOnly, q.Get("updated_at[gte]"))
	size, wrong := strconv.Atoi(q.Get("page_size"))
	if err != nil || wrong != nil || size < 1 || size > 250 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	text := func(o object, name string) string { s, _ := o[name].(string); return s }
	all := slices.Clone(l.incidents)
	slices.SortStableFunc(all, func(a, b object) int { return strings.Compare(text(b, "created_at"), text(a, "created_at")) })
	if after != "" {
		i := slices.IndexFunc(all, func(o object) bool { return o["id"] == after })
		if i < 0 {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		all = all[i+1:]
	}
	all = slices.DeleteFunc(all, func(o object) bool {
		at, err := time.Parse(time.RFC3339, text(o, "updated_at"))
		assert.NoError(l.t, err)
		return at.Before(since)
	})
	meta := object{"page_size": size, "total_record_count": len(all)}
	if size = min(size, max(l.perPage, 1)); len(all) > size {
		all = all[:size]
		meta["after"] = all[size-1]["id"]
	}
	body, err := json.Marshal(object{"incidents": append([]object{}, all...), "pagination_meta": meta})
	assert.NoError(l.t, err)
	_, _ = w.Write(body) // Nobody reads the rest of one that is too large.
}

// set adds an incident or replaces it. It was created and changed this long ago.
func (l *incidentList) set(id, category string, created, updated time.Duration) {
	i := ioIncident(category, updated)
	i["id"], i["created_at"] = id, ago(created)
	l.remove(id)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.incidents = append(l.incidents, i)
}

func (l *incidentList) remove(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.incidents = slices.DeleteFunc(l.incidents, func(o object) bool { return o["id"] == id })
}

func (l *incidentList) requests() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	asked := l.asked
	l.asked = nil
	return asked
}

const keyVariable = "SARTOR_INCIDENTIO_API_KEY"

// polling returns a fixture with the API of incident.io, and with webhooks if both.
func polling(t *testing.T, both bool) (*hostedFixture, *incidentList) {
	settings := ioSettings(keyVariable, inventedAPIKey)
	if !both {
		delete(settings, "SARTOR_INCIDENTIO_SIGNING_SECRET")
	}
	h := newHosted(t, settings)
	l := &incidentList{t: t, perPage: 100}
	h.lister = l
	return h, l
}

func (h *hostedFixture) service() integration.Poller {
	p, ok := integration.Find[integration.Poller](h.Integrations, h.polls)
	require.True(h.t, ok)
	return p
}

// polled polls once and returns when to do that again.
func (h *hostedFixture) polled() time.Duration {
	h.t.Helper()
	next, err := h.poll(h.t.Context(), h.polls, h.service(), h.db.InTx)
	require.NoError(h.t, err)
	return next
}

func (h *hostedFixture) result() checks.Result {
	h.t.Helper()
	all, err := checks.New(h.Integrations, h.db, logr.Discard()).Results(h.t.Context())
	require.NoError(h.t, err)
	return all[h.polls]
}

func (h *hostedFixture) states() map[string]string {
	h.t.Helper()
	out := map[string]string{}
	for id, i := range h.incidents() {
		out[id] = i.State
	}
	return out
}

// written is the number of the transaction that last changed an incident.
func (h *hostedFixture) written(id string) (n string) {
	h.t.Helper()
	require.NoError(h.t, h.db.Query(h.t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, "SELECT xmin::text FROM incidents WHERE external_id = $1", id))
	return n
}

// With only a key, incidents are the same as with webhooks, and there is no door.
func TestPoll(t *testing.T) {
	h, l := polling(t, false)
	_, err := h.Begin(incidentIO, "192.0.2.1:1", http.Header{})
	require.ErrorIs(t, err, ErrUnknownReceiver)
	assert.True(t, h.Enabled())

	l.set("OPEN", "live", 2*time.Hour, time.Hour)
	l.set("LONG", "live", 300*24*time.Hour, 29*24*time.Hour)
	l.set("OLD", "live", 300*24*time.Hour, 32*24*time.Hour)
	l.set("OVER", "closed", 20*24*time.Hour, 19*24*time.Hour)
	assert.Equal(t, time.Minute, h.polled())
	assert.Equal(t, []string{" "}, l.requests())
	assert.Equal(t, map[string]string{"OPEN": "firing", "LONG": "firing", "OVER": "resolved"}, h.states(), "the first time goes 30 days back")
	i := h.incidents()["OPEN"]
	assert.Equal(t, []string{"INC-1 Checkout is down", "critical", "https://app.example.com/1"}, []string{i.Title, i.Severity, i.SourceURL})
	assert.WithinDuration(t, time.Now(), *h.result().LastPollAt, time.Minute)
	assert.Nil(t, h.result().LastSignalAt)
	assert.Empty(t, h.list(), "alerts come from elsewhere")
	var news int
	require.NoError(t, h.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&news) },
		"SELECT (SELECT count(*) FROM audit_events WHERE action LIKE 'alert%') + (SELECT count(*) FROM messages)"))
	assert.Zero(t, news, "nobody hears of what is old")

	// Only what changed is written again.
	before := h.written("OPEN")
	l.set("OVER", "live", 20*24*time.Hour, time.Second)
	h.polled()
	assert.Equal(t, before, h.written("OPEN"))
	assert.Equal(t, "firing", h.states()["OVER"], "it was opened again")
	l.set("OPEN", "merged", 2*time.Hour, 0)
	h.polled()
	assert.Equal(t, "resolved", h.states()["OPEN"])

	h.exec("UPDATE incidents SET last_seen_at = now() - interval '40 minutes'")
	h.polled()
	assert.WithinDuration(t, time.Now(), h.incidents()["OPEN"].LastSeenAt, time.Minute, "nobody has to ask for what is listed")
}

// Sartor was away, also in the middle of it, and for longer than incidents are kept.
func TestPoll_Away(t *testing.T) {
	h, l := polling(t, false)
	l.set("A", "live", 5*24*time.Hour, 4*24*time.Hour)
	h.polled()
	h.exec("UPDATE incident_polls SET since = now() - interval '3 days'")
	l.set("A", "closed", 5*24*time.Hour, 50*time.Hour)
	l.set("B", "live", 49*time.Hour, 48*time.Hour)
	l.set("TOO OLD", "live", 200*24*time.Hour, 100*24*time.Hour)
	h.polled()
	assert.Equal(t, map[string]string{"A": "resolved", "B": "firing"}, h.states())
	assert.WithinDuration(t, time.Now().Add(-50*time.Hour), *h.incidents()["A"].EndedAt, time.Minute)

	h.exec("UPDATE incident_polls SET since = now() - interval '200 days', cursor = 'GONE', next_since = now()")
	h.polled()
	assert.NotContains(t, h.states(), "TOO OLD")
	assert.Len(t, h.states(), 2)
}

// A page is saved together with where the next one begins.
func TestPoll_RestartInTheMiddle(t *testing.T) {
	h, l := polling(t, false)
	l.perPage = 2
	for n := range 7 {
		l.set(fmt.Sprintf("I%d", n), "live", time.Duration(n+1)*time.Hour, time.Duration(n+1)*time.Minute)
	}
	for _, stop := range []string{"while it asks", "before it saves"} {
		t.Run(stop, func(t *testing.T) {
			h.exec("DELETE FROM incident_polls")
			h.exec("DELETE FROM incidents")
			l.requests()
			ctx, cancel := context.WithCancel(t.Context())
			saved := 0
			do := func(ctx context.Context, fn func(pgx.Tx) error) error {
				if saved++; stop == "before it saves" && saved == 3 {
					cancel()
					return ctx.Err()
				}
				return h.db.InTx(ctx, fn)
			}
			if stop == "while it asks" {
				l.during = func(n int) int {
					if n == 3 {
						cancel()
					}
					return 0
				}
			}
			_, err := h.poll(ctx, incidentIO, h.service(), do)
			require.ErrorIs(t, err, context.Canceled)
			l.during = nil
			assert.Len(t, h.states(), 4)
			assert.Equal(t, []string{" ", "I1 ", "I3 "}, l.requests())
			assert.Nil(t, h.result().LastPollAt)

			// Something changes on a page that was read already.
			l.set("I0", "closed", time.Hour, 0)
			h.polled()
			assert.Equal(t, []string{"I3 ", "I5 "}, l.requests(), "it goes on where it stopped")
			assert.Len(t, h.states(), 7)
			assert.Equal(t, "firing", h.states()["I0"])
			h.polled()
			assert.Equal(t, "resolved", h.states()["I0"], "the next time is from the beginning of this one")
			l.set("I0", "live", time.Hour, time.Minute)
			h.exec("DELETE FROM integration_checks")
		})
	}
}

// Where a page begins can be deleted, or become private.
func TestPoll_CursorGone(t *testing.T) {
	h, l := polling(t, false)
	l.perPage = 2
	for n := range 5 {
		l.set(fmt.Sprintf("I%d", n), "live", time.Duration(n+1)*time.Hour, time.Minute)
	}
	l.during = func(n int) int {
		if n == 2 {
			l.remove("I1")
		}
		return 0
	}
	assert.Equal(t, pollBackoff, h.polled())
	assert.Empty(t, h.result().PollCode, "that isn't worth telling")
	l.during = nil
	assert.Equal(t, time.Minute, h.polled())
	assert.Len(t, h.states(), 5)
}

// Whatever comes first, the newest state stays.
func TestPoll_WithWebhooks(t *testing.T) {
	h, l := polling(t, true)
	const updated = "public_incident.incident_updated_v2"
	now := time.Now()
	hook := func(id, event string, content object) {
		t.Helper()
		require.NoError(t, h.io(ioSecret(1), id, now, event, content))
	}
	// Both say the same.
	l.set("SAME1", "live", 2*time.Hour, time.Hour)
	hook("m1", updated, ioIncident("live", time.Hour))
	h.polled()
	assert.Equal(t, map[string]string{"SAME1": "firing"}, h.states())

	// A webhook arrives while the service answers with what was so before.
	l.during = func(int) int {
		hook("m2", updated, ioIncident("closed", 10*time.Minute))
		return 0
	}
	h.polled()
	assert.Equal(t, "resolved", h.states()["SAME1"])

	// The list is first, and the webhook from before comes late.
	l.during = nil
	l.set("SAME1", "live", 2*time.Hour, 5*time.Minute)
	h.polled()
	hook("m3", updated, ioIncident("closed", 6*time.Minute))
	assert.Equal(t, "firing", h.states()["SAME1"])

	// It becomes private while the service answers.
	l.during = func(int) int {
		hook("m4", "private_incident.incident_updated_v2", object{"id": "SAME1"})
		return 0
	}
	h.polled()
	assert.True(t, h.incidents()["SAME1"].Restricted)
	assert.NotContains(t, fmt.Sprint(h.incidents()), "Checkout")
	assert.False(t, h.asking[incidentIO].proven.Load(), "the webhooks can be from another account")

	// Alerts still come.
	l.during = nil
	hook("m5", "public_alert.alert_created_v1", ioAlert("firing", time.Hour))
	assert.Equal(t, "firing", h.one().State)
}

// The clock of this server is behind, so a list can have times that seem to be in the future.
// They don't make it newer than a webhook that came while the service answered.
func TestPoll_ClockBehind(t *testing.T) {
	h, l := polling(t, true)
	l.clock = time.Hour
	l.set("SAME1", "live", 2*time.Hour, -time.Hour)
	l.during = func(int) int {
		require.NoError(t, h.io(ioSecret(1), "m1", time.Now(), "public_incident.incident_updated_v2", ioIncident("closed", -time.Hour-time.Second)))
		return 0
	}
	h.polled()
	assert.Equal(t, "resolved", h.states()["SAME1"])
	var since time.Time
	read := func() time.Time {
		require.NoError(t, h.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&since) }, "SELECT since FROM incident_polls"))
		return since
	}
	assert.WithinDuration(t, time.Now(), read(), time.Minute, "the clock that is behind counts")

	l.during = nil
	l.clock = -30 * time.Minute
	h.polled()
	assert.WithinDuration(t, time.Now(), read(), time.Minute, "it never goes back")
	h.exec("UPDATE incident_polls SET since = now() - interval '1 day'")
	h.polled()
	assert.WithinDuration(t, time.Now().Add(-30*time.Minute), read(), time.Minute)
}

func TestPoll_Failures(t *testing.T) {
	h, l := polling(t, false)
	h.exec("INSERT INTO integration_checks (integration, checked_at, error_code) VALUES ('incidentio', now(), '')")
	l.set("A", "live", 2*time.Hour, time.Hour)
	status := http.StatusBadGateway
	l.during = func(int) int { return status }
	for n, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		assert.Equal(t, want, h.polled(), n)
		assert.Equal(t, n >= pollFailures-1, h.result().PollCode != "", "a short outage isn't worth telling")
	}
	assert.Equal(t, integration.CodeUnavailable, h.result().PollCode)
	assert.Equal(t, "The incidents can't be read: the service is not available: it answered with the status 502", h.result().PollMessage)
	assert.Len(t, l.requests(), 7, "one request for each")

	status = 0
	assert.Equal(t, time.Minute, h.polled())
	assert.Empty(t, h.result().PollCode+integration.Code(h.result().PollMessage))
	assert.Len(t, h.states(), 1)

	status = http.StatusForbidden
	assert.Equal(t, pollBackoff, h.polled())
	assert.Equal(t, integration.CodeUnauthorized, h.result().PollCode, "that needs somebody at once")
	assert.NotNil(t, h.result().LastPollAt)
	assert.Empty(t, h.result().Code)
	l.requests()

	// Everybody waits as long as the service wants, those who ask for one incident too.
	status = http.StatusTooManyRequests
	assert.Equal(t, 2*time.Minute, h.polled())
	assert.InDelta(t, 2*time.Minute, h.polled(), float64(time.Second))
	assert.Len(t, l.requests(), 1)
	h.asking[incidentIO].add(question{kind: integration.IncidentSignal, fingerprint: "A"})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	h.asking[incidentIO].all(ctx)
	assert.Empty(t, h.asked)
	// And the other way around.
	h.asking[incidentIO].quiet = time.Time{}
	h.asking[incidentIO].hold(time.Minute)
	assert.Positive(t, h.polled())
	assert.Empty(t, l.requests())

	// Turned off, what it was like doesn't matter any more.
	off := ioSettings(keyVariable, inventedAPIKey, "SARTOR_INCIDENTIO_POLL_INTERVAL", "0")
	h.Integrations = newHosted(t, off).Integrations
	assert.Zero(t, h.result().PollCode)
	assert.Nil(t, h.result().LastPollAt)
	assert.Empty(t, h.pollJobs())
}

// endless is a service that never comes to an end.
type endless struct{ integration.Poller }

func (endless) Polling() integration.Polling {
	return integration.Polling{Every: time.Minute, Lookback: time.Hour}
}

func (endless) Poll(context.Context, integration.PollFrom) (integration.PollPage, error) {
	return integration.PollPage{Next: "again"}, nil
}

func TestPoll_Endless(t *testing.T) {
	h, _ := polling(t, false)
	next, err := h.poll(t.Context(), incidentIO, endless{}, h.db.InTx)
	require.NoError(t, err)
	assert.Equal(t, pollBackoff, next)
}

// Without webhooks, nothing else says that an incident became private.
func TestPoll_BecomesPrivate(t *testing.T) {
	h, l := polling(t, false)
	l.set("SAME1", "live", 2*time.Hour, time.Hour)
	h.polled()
	l.remove("SAME1")
	h.polled()
	h.exec("UPDATE incidents SET last_seen_at = now() - interval '2 hours'")
	h.asking[incidentIO].addStale(t.Context())
	assert.Equal(t, []string{"/v2/incidents/SAME1"}, h.questions(incidentIO))
	i := h.incidents()["SAME1"]
	assert.True(t, i.Restricted)
	assert.NotContains(t, fmt.Sprint(i), "Checkout")
}

// Two servers do everything at once, without the lease that keeps them from it.
func TestPoll_TwoAtOnce(t *testing.T) {
	h, l := polling(t, true)
	l.perPage = 10
	want := map[string]string{}
	for n := range 20 {
		id := fmt.Sprintf("I%02d", n)
		l.set(id, "live", time.Duration(n+1)*time.Hour, time.Duration(n+1)*time.Minute)
		want[id] = "firing"
	}
	other := New(h.Options)
	var all sync.WaitGroup
	for _, a := range []*Alerts{h.Alerts, other, h.Alerts} {
		all.Go(func() {
			_, err := a.poll(t.Context(), incidentIO, h.service(), h.db.InTx)
			assert.NoError(t, err)
		})
	}
	for n := range 8 {
		all.Go(func() {
			incident := ioIncident("closed", 0)
			incident["id"] = fmt.Sprintf("I%02d", n)
			assert.NoError(t, h.io(ioSecret(1), fmt.Sprint("m", n), time.Now(), "public_incident.incident_updated_v2", incident))
		})
		want[fmt.Sprintf("I%02d", n)] = "resolved"
	}
	all.Wait()
	assert.Equal(t, want, h.states())
}

// Run polls, and only one of several servers does.
func TestPoll_Run(t *testing.T) {
	h, l := polling(t, false)
	l.perPage = 2
	for n := range 6 {
		l.set(fmt.Sprintf("I%d", n), "live", time.Duration(n+1)*time.Hour, time.Minute)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var all sync.WaitGroup
	for range 3 {
		a := New(h.Options)
		all.Go(func() { a.Run(ctx) })
	}
	require.Eventually(t, func() bool { return h.result().LastPollAt != nil }, 10*time.Second, 20*time.Millisecond)
	assert.Len(t, h.states(), 6)
	assert.Len(t, l.requests(), 3)
	cancel()
	all.Wait()
}

// The database goes away at any point. What was read is then read again.
func TestPoll_DatabaseAway(t *testing.T) {
	h, l := polling(t, false)
	l.perPage = 2
	for n := range 3 {
		l.set(fmt.Sprintf("I%d", n), "live", time.Duration(n+1)*time.Hour, time.Minute)
	}
	away := errors.New("away")
	_, err := h.poll(t.Context(), incidentIO, h.service(), func(ctx context.Context, fn func(pgx.Tx) error) error {
		return h.db.InTx(ctx, func(tx pgx.Tx) error { return errors.Join(fn(tx), away) })
	})
	require.ErrorIs(t, err, away)
	assert.Empty(t, h.states())
	h.polled()
	assert.Len(t, h.states(), 3)
}

// What a later check of the intake needs is there, whichever way an incident came.
func TestIncoming_Links(t *testing.T) {
	h, _ := polling(t, true)
	list, err := h.incoming(t.Context(), incidentIO, []integration.Signal{
		{Type: integration.IncidentSignal, Fingerprint: "I", State: integration.Firing, Key: "a\x00b", Alerts: slices.Repeat([]integration.AlertRef{{ID: "A", Key: "k"}}, 200)},
		{Type: integration.AlertSignal, Fingerprint: "A", State: integration.Firing, Source: "S", Key: "k"},
		{Type: integration.IncidentSignal, Fingerprint: "P", State: integration.UnknownState, Restricted: true, Key: "k", Alerts: []integration.AlertRef{{ID: "A"}}},
	}, time.Now())
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Len(t, list[0].Alerts, maxRefs)
	assert.Equal(t, integration.AlertRef{ID: "A", Key: "k"}, list[0].Alerts[0])
	assert.NotContains(t, list[0].Key, "\x00")
	assert.Equal(t, []string{"S", "k"}, []string{list[1].Source, list[1].Key})
	assert.Empty(t, list[2].Key)
	assert.Empty(t, list[2].Alerts)
}

// With the maximum 90-day lookback, an interrupted first pass resumes instead of dropping its cursor.
func TestPoll_MaxLookbackResume(t *testing.T) {
	settings := ioSettings(keyVariable, inventedAPIKey, "SARTOR_INCIDENTIO_POLL_LOOKBACK", "2160h")
	delete(settings, "SARTOR_INCIDENTIO_SIGNING_SECRET")
	h := newHosted(t, settings)
	l := &incidentList{t: t, perPage: 2}
	h.lister = l
	for n := range 5 {
		l.set(fmt.Sprintf("I%d", n), "live", time.Duration(n+1)*time.Hour, time.Minute)
	}
	ctx, cancel := context.WithCancel(t.Context())
	l.during = func(n int) int {
		if n == 2 {
			cancel()
		}
		return 0
	}
	_, err := h.poll(ctx, incidentIO, h.service(), h.db.InTx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{" ", "I1 "}, l.requests())

	l.during = nil
	assert.Equal(t, time.Minute, h.polled())
	assert.Equal(t, []string{"I1 ", "I3 "}, l.requests(), "resumes from the saved cursor")
	assert.Len(t, h.states(), 5)
	assert.NotNil(t, h.result().LastPollAt)
}

// A later page that is always rejected still counts as a failure and is reported after 3 runs.
func TestPoll_LaterPageRejected(t *testing.T) {
	h, l := polling(t, false)
	l.perPage = 2
	for n := range 5 {
		l.set(fmt.Sprintf("I%d", n), "live", time.Duration(n+1)*time.Hour, time.Minute)
	}
	l.during = func(n int) int {
		if n%2 == 0 {
			return http.StatusUnprocessableEntity
		}
		return 0
	}
	for n, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute} {
		assert.Equal(t, want, h.polled(), n)
		assert.Equal(t, n >= pollFailures-1, h.result().PollCode != "", n)
	}
	assert.Equal(t, integration.CodeRejected, h.result().PollCode)
}

// One incident that can't be read, or is too large, doesn't keep the others from coming.
func TestPoll_LeavesOut(t *testing.T) {
	h, l := polling(t, false)
	for n := range 9 {
		l.set(fmt.Sprintf("I%d", n), "live", time.Duration(n+1)*time.Hour, time.Minute)
	}
	l.incidents[2]["incident_status"] = 7
	l.incidents[5]["summary"] = strings.Repeat("x", 9<<20)
	assert.Equal(t, time.Minute, h.polled())
	assert.Len(t, h.states(), 7)
	r := h.result()
	assert.Empty(t, r.PollCode)
	assert.NotNil(t, r.LastPollAt)
	assert.Contains(t, r.PollMessage, "Some incidents can be missing or out of date: 2 incidents can't be read (")

	// That stays there for a day, because nobody reads an incident again that didn't change.
	l.remove("I2")
	l.remove("I5")
	h.polled()
	assert.Equal(t, r.PollMessage, h.result().PollMessage)
	h.exec("UPDATE incident_polls SET missing_at = now() - interval '25 hours'")
	h.polled()
	assert.Empty(t, h.result().PollMessage)
}

// The last incident of the list is too large. The empty page after it is the end, even
// though that incident doesn't fit in the answer about it alone either.
func TestPoll_LargeLastIncident(t *testing.T) {
	h, l := polling(t, false)
	for n := range 3 {
		l.set(fmt.Sprintf("I%d", n), "live", time.Duration(n+1)*time.Hour, time.Minute)
	}
	l.incidents[2]["summary"] = strings.Repeat("x", 9<<20)
	h.objects["/v2/incidents/I2"] = answerOf("incident", l.incidents[2])
	h.polled()
	h.exec("UPDATE incident_polls SET since = now() - interval '3 days'")
	for range 6 {
		h.polled()
	}
	assert.NotNil(t, h.result().LastPollAt, "it gets to the end")
	assert.Empty(t, h.result().PollCode)
	assert.Contains(t, h.result().PollMessage, "can't be read")
}

// When nothing can be read, the service probably answers in another way now. Nothing may be
// missing once Sartor understands that.
func TestPoll_NothingReadable(t *testing.T) {
	h, l := polling(t, false)
	h.polled()
	h.exec("UPDATE incident_polls SET since = now() - interval '3 days'")
	l.perPage = 1
	l.set("A", "live", 2*time.Hour, 50*time.Hour)
	l.set("B", "live", 2*time.Hour, time.Hour)
	status := l.incidents[0]["incident_status"]
	l.incidents[0]["incident_status"], l.incidents[1]["incident_status"] = 7, 7
	assert.Equal(t, time.Minute, h.polled())
	assert.Equal(t, integration.CodeUnavailable, h.result().PollCode)
	h.polled()
	l.incidents[0]["incident_status"], l.incidents[1]["incident_status"] = status, status
	h.polled()
	assert.Len(t, h.states(), 2)
	assert.Empty(t, h.result().PollCode)
	l.set("A", "live", 2*time.Hour, 0)
	l.set("B", "live", 2*time.Hour, 0)
	l.incidents[1]["incident_status"] = 7
	h.polled()
	assert.Contains(t, h.result().PollMessage, "one incident can't be read")
}

// A page that never can be read doesn't keep what is new from coming.
func TestPoll_LaterPageUnreadable(t *testing.T) {
	h, l := polling(t, false)
	l.perPage = 2
	for n := range 5 {
		l.set(fmt.Sprintf("I%d", n), "live", time.Duration(n+1)*time.Hour, time.Minute)
	}
	l.during = func(int) int {
		if l.asked[len(l.asked)-1] != " " {
			return http.StatusBadGateway
		}
		return 0
	}
	for range pollFailures {
		h.polled()
	}
	assert.Equal(t, integration.CodeUnavailable, h.result().PollCode)
	l.requests()
	l.set("NEW", "live", time.Minute, 0)
	h.polled()
	assert.Equal(t, " ", l.requests()[0], "it begins again")
	assert.Contains(t, h.states(), "NEW")
}

// circling is a service whose pages go round.
type circling struct {
	endless
	before, round int
	asked         int
}

func (c *circling) Poll(_ context.Context, from integration.PollFrom) (integration.PollPage, error) {
	c.asked++
	n, _ := strconv.Atoi(from.Cursor)
	if n++; n > c.before+c.round {
		n = c.before + 1
	}
	return integration.PollPage{Next: strconv.Itoa(n)}, nil
}

func TestPoll_Circle(t *testing.T) {
	h, _ := polling(t, false)
	for _, c := range []*circling{{round: 1}, {round: 2}, {before: 3, round: 5}, {before: 20, round: 9}} {
		next, err := h.poll(t.Context(), incidentIO, c, h.db.InTx)
		require.NoError(t, err)
		assert.Equal(t, pollBackoff, min(next, pollBackoff))
		assert.Positive(t, next)
		assert.Less(t, c.asked, 4*(c.before+c.round)+2, "it is noticed soon")
		var cursor string
		require.NoError(t, h.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&cursor) }, "SELECT cursor FROM incident_polls"))
		assert.Empty(t, cursor, "the next time is from the beginning")
	}
}

// With the key of another account, its incidents are read from the beginning. Those of the
// first one stay as they are, and nothing that is private becomes public.
func TestPoll_AnotherAccount(t *testing.T) {
	h, l := polling(t, false)
	use := func(account string, set func()) {
		t.Helper()
		fake := integrationtest.NewFake(t, h).Deps()
		fake.Clock, fake.Log = time.Now, logr.Discard()
		h.Integrations = integration.Load([]integration.Provider{incidentio.Provider}, func(name string) (string, bool) {
			v, ok := map[string]string{keyVariable: inventedAPIKey}[name]
			return v, ok
		}, fake)
		h.account, l.incidents = "https://app.example.com/"+account, nil
		set()
	}
	one := func() {
		l.set("PUBLIC", "live", 9*24*time.Hour, 8*24*time.Hour)
		l.set("PRIVATE", "live", 9*24*time.Hour, 8*24*time.Hour)
		l.incidents[1]["visibility"] = "private"
	}
	use("one", one)
	h.polled()
	use("one", one)
	h.polled()
	var since time.Time
	read := func() time.Time {
		require.NoError(t, h.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&since) }, "SELECT since FROM incident_polls"))
		return since
	}
	h.exec("UPDATE incident_polls SET since = now() - interval '1 hour'")
	h.polled()
	assert.Equal(t, []string{" ", " ", " "}, l.requests(), "another key of the same account changes nothing")
	assert.WithinDuration(t, time.Now(), read(), time.Minute)

	use("two", func() { l.set("OTHER", "closed", 9*24*time.Hour, 8*24*time.Hour) })
	h.polled()
	assert.Equal(t, map[string]string{"PUBLIC": "firing", "PRIVATE": "unknown", "OTHER": "resolved"}, h.states())
	require.True(t, h.asking[incidentIO].proven.Load())
	h.exec("UPDATE incidents SET last_seen_at = now() - interval '2 hours'")
	h.asking[incidentIO].addStale(t.Context())
	assert.Equal(t, []string{"/v2/incidents/PUBLIC"}, h.questions(incidentIO))
	assert.False(t, h.incidents()["PUBLIC"].Restricted, "another account can't know it")

	use("one", one)
	h.polled()
	assert.Equal(t, "INC-1 Checkout is down", h.incidents()["PUBLIC"].Title)
	assert.True(t, h.incidents()["PRIVATE"].Restricted)
	assert.Equal(t, "Restricted incident", h.incidents()["PRIVATE"].Title)
	var news int
	require.NoError(t, h.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&news) },
		"SELECT (SELECT count(*) FROM audit_events WHERE action LIKE 'alert%') + (SELECT count(*) FROM messages)"))
	assert.Zero(t, news, "nobody hears of what is old")

	// What it doesn't have any more in its own account is private.
	h.exec("UPDATE incidents SET last_seen_at = now() - interval '2 hours'")
	h.asking[incidentIO].addStale(t.Context())
	h.questions(incidentIO)
	assert.True(t, h.incidents()["PUBLIC"].Restricted)
}

// accountUnknown is a service whose pages don't say which account they are from, as
// incident.io's are when asking for the account fails.
type accountUnknown struct{ integration.Poller }

func (a accountUnknown) Poll(ctx context.Context, from integration.PollFrom) (integration.PollPage, error) {
	page, err := a.Poller.Poll(ctx, from)
	page.Account = ""
	return page, err
}

// While the account of the key isn't known, incidents of the account from before stay as
// they are. A page that doesn't name its account doesn't prove that the service doesn't
// have them any more.
func TestPoll_AccountUnknown(t *testing.T) {
	h, l := polling(t, false)
	h.account = "https://app.example.com/one"
	l.set("A", "live", 2*time.Hour, time.Hour)
	h.polled()
	n, l2 := polling(t, false)
	l2.set("B", "live", 2*time.Hour, time.Hour)
	after := New(Options{DB: h.db, Integrations: n.Integrations, Log: h.Options.Log})
	after.asking[incidentIO].settled, after.asking[incidentIO].backoff = 0, time.Millisecond
	_, err := after.poll(t.Context(), incidentIO, accountUnknown{n.service()}, h.db.InTx)
	require.NoError(t, err)
	assert.False(t, after.asking[incidentIO].proven.Load(), "the account of the key isn't known")
	h.exec("UPDATE incidents SET last_seen_at = now() - interval '2 hours' WHERE external_id = 'A'")
	after.asking[incidentIO].addStale(t.Context())
	after.asking[incidentIO].all(t.Context())
	assert.False(t, h.incidents()["A"].Restricted)
}

// A service whose pages are from several accounts can't be read, but that has an end.
func TestPoll_SeveralAccounts(t *testing.T) {
	h, _ := polling(t, false)
	s := &several{}
	_, err := h.poll(t.Context(), incidentIO, s, h.db.InTx)
	require.NoError(t, err)
	assert.LessOrEqual(t, s.asked, 3)
}

type several struct {
	endless
	asked int
}

func (s *several) Poll(context.Context, integration.PollFrom) (integration.PollPage, error) {
	s.asked++
	return integration.PollPage{Account: strconv.Itoa(s.asked), Next: strconv.Itoa(s.asked)}, nil
}

type cutOff struct{ endless }

func (cutOff) Poll(context.Context, integration.PollFrom) (integration.PollPage, error) {
	return integration.PollPage{CutOff: true}, nil
}

func TestPoll_CutOff(t *testing.T) {
	h, _ := polling(t, false)
	_, err := h.poll(t.Context(), incidentIO, cutOff{}, h.db.InTx)
	require.NoError(t, err)
	assert.Empty(t, h.result().PollCode)
	assert.Contains(t, h.result().PollMessage, "the service has more incidents than it lists")
}
