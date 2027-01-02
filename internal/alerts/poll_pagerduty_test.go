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
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
)

const pagerDutyKey = "SARTOR_PAGERDUTY_API_KEY"

// incidentLog has the two lists of PagerDuty, as its documentation describes them: incidents
// without a filter for changes, and what happened with an incident in each entry as it is now.
type incidentLog struct {
	t *testing.T

	mu        sync.Mutex
	incidents map[string]object
	entries   []object // created_at and id
	// asked are the requests, such as "incidents 0".
	asked   []string
	perPage int
	// bare means that entries only have the id of their incident.
	bare    bool
	account string
	// during is called before the answer, with the number of the request.
	during func(n int) (status int)
}

func (l *incidentLog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	l.mu.Lock()
	l.asked = append(l.asked, strings.TrimPrefix(r.URL.Path, "/")+" "+q.Get("offset"))
	n, during := len(l.asked), l.during
	l.mu.Unlock()
	w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
	if during != nil {
		if status := during(n); status != 0 {
			w.Header().Set("Ratelimit-Reset", "120")
			w.WriteHeader(status)
			return
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	limit, err := strconv.Atoi(q.Get("limit"))
	offset, wrong := strconv.Atoi(q.Get("offset"))
	if err != nil || wrong != nil || limit < 1 || limit > 100 || limit+offset > 10000 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	text := func(o object, name string) string { s, _ := o[name].(string); return s }
	name, all := "incidents", []object{}
	if r.URL.Path == "/incidents" {
		for _, i := range l.incidents {
			created, _ := time.Parse(time.RFC3339, text(i, "created_at"))
			recent := time.Since(created) < 30*24*time.Hour // The default is one month.
			if slices.Contains(q["statuses[]"], text(i, "status")) && (recent || q.Get("date_range") == "all") {
				all = append(all, i)
			}
		}
	} else {
		name = "log_entries"
		since, err := time.Parse(time.RFC3339, q.Get("since"))
		assert.NoError(l.t, err)
		for _, e := range l.entries {
			if at, _ := time.Parse(time.RFC3339, text(e, "created_at")); at.Before(since) {
				continue
			}
			incident := object{"id": e["id"], "type": "incident_reference"}
			if slices.Contains(q["include[]"], "incidents") && !l.bare {
				incident = l.incidents[text(e, "id")]
			}
			all = append(all, object{"created_at": e["created_at"], "incident": incident})
		}
	}
	slices.SortStableFunc(all, func(a, b object) int { return strings.Compare(text(b, "created_at"), text(a, "created_at")) })
	size := min(limit, l.perPage)
	from, to := min(offset, len(all)), min(offset+size, len(all))
	assert.NoError(l.t, json.NewEncoder(w).Encode(object{name: all[from:to], "more": to < len(all)}))
}

// set adds an incident, or what happened to it.
func (l *incidentLog) set(id, status string, created, updated time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	second := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	i := object{
		"id": id, "title": "Checkout is down", "status": status, "urgency": "high", "html_url": "https://" + l.account + ".pagerduty.example.com/incidents/" + id,
		"created_at": second(created), "updated_at": second(updated), "last_status_change_at": second(updated),
	}
	if status == "resolved" {
		i["resolved_at"] = second(updated)
	}
	l.incidents[id] = i
	l.entries = append(l.entries, object{"created_at": second(updated), "id": id})
}

func (l *incidentLog) requests() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	asked := l.asked
	l.asked = nil
	return asked
}

// pollingPagerDuty is polling for PagerDuty.
func pollingPagerDuty(t *testing.T, both bool) (*hostedFixture, *incidentLog) {
	settings := ioSettings(pagerDutyKey, inventedAPIKey)
	if !both {
		delete(settings, "SARTOR_PAGERDUTY_SIGNING_SECRET")
	}
	h := newHosted(t, settings)
	l := &incidentLog{t: t, incidents: map[string]object{}, perPage: 100, account: "one"}
	h.lister, h.polls = l, pagerDuty
	return h, l
}

func TestPollPagerDuty(t *testing.T) {
	h, l := pollingPagerDuty(t, false)
	_, err := h.Begin(pagerDuty, "192.0.2.1:1", http.Header{})
	require.ErrorIs(t, err, ErrUnknownReceiver)

	day := 24 * time.Hour
	l.set("NEW", "triggered", 2*time.Hour, time.Hour)
	l.set("LONG", "acknowledged", 400*day, 300*day)
	l.entries = l.entries[:1] // PagerDuty has no news of the other one.
	l.set("OVER", "resolved", 200*day, 19*day)
	l.set("OLD", "resolved", 200*day, 32*day)
	assert.Equal(t, time.Minute, h.polled())
	assert.Equal(t, []string{"incidents 0", "log_entries 0"}, l.requests())
	assert.Equal(t, map[string]string{"NEW": "firing", "LONG": "firing", "OVER": "resolved"}, h.states())
	i := h.incidents()["LONG"]
	assert.Equal(t, []string{"Checkout is down", "critical", "https://one.pagerduty.example.com/incidents/LONG"}, []string{i.Title, i.Severity, i.SourceURL})
	assert.WithinDuration(t, time.Now().Add(-19*day), *h.incidents()["OVER"].EndedAt, time.Minute)
	assert.NotNil(t, h.result().LastPollAt)
	assert.Empty(t, h.result().PollMessage)
	assert.Empty(t, h.list(), "alerts come from elsewhere")
	var news int
	require.NoError(t, h.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&news) },
		"SELECT (SELECT count(*) FROM audit_events WHERE action LIKE 'alert%') + (SELECT count(*) FROM messages)"))
	assert.Zero(t, news, "nobody hears of what is old")

	// Only what changed is written again. A merged incident is resolved.
	before := h.written("NEW")
	l.set("LONG", "resolved", 400*day, 0)
	l.set("OVER", "triggered", 200*day, 0)
	h.polled()
	assert.Equal(t, before, h.written("NEW"))
	assert.Equal(t, map[string]string{"NEW": "firing", "LONG": "resolved", "OVER": "firing"}, h.states())

	// A new priority has no entry that the documentation promises, but the incident is listed.
	l.incidents["NEW"]["priority"], l.incidents["NEW"]["updated_at"] = object{"summary": "P4"}, ago(0)
	h.polled()
	assert.Equal(t, "info", h.incidents()["NEW"].Severity)
}

// Sartor was away while incidents ended, began and both.
func TestPollPagerDuty_Away(t *testing.T) {
	h, l := pollingPagerDuty(t, false)
	l.set("A", "triggered", 5*24*time.Hour, 4*24*time.Hour)
	h.polled()
	h.exec("UPDATE incident_polls SET since = now() - interval '3 days'")
	l.set("A", "resolved", 5*24*time.Hour, 50*time.Hour)
	l.set("B", "triggered", 49*time.Hour, 48*time.Hour)
	l.set("C", "resolved", 40*time.Hour, 39*time.Hour)
	h.polled()
	assert.Equal(t, map[string]string{"A": "resolved", "B": "firing", "C": "resolved"}, h.states())
	assert.WithinDuration(t, time.Now().Add(-50*time.Hour), *h.incidents()["A"].EndedAt, time.Minute)
}

func TestPollPagerDuty_RestartInTheMiddle(t *testing.T) {
	h, l := pollingPagerDuty(t, false)
	l.perPage = 2
	want := map[string]string{}
	for n := range 3 {
		l.set(fmt.Sprintf("OPEN%d", n), "triggered", time.Duration(n+1)*time.Hour, time.Hour)
		l.set(fmt.Sprintf("OVER%d", n), "resolved", time.Duration(n+1)*time.Hour, time.Minute)
		want[fmt.Sprintf("OPEN%d", n)], want[fmt.Sprintf("OVER%d", n)] = "firing", "resolved"
	}
	all := []string{"incidents 0", "incidents 2", "log_entries 0", "log_entries 2", "log_entries 4"}
	for stop := 1; stop <= len(all); stop++ {
		h.exec("DELETE FROM incident_polls")
		h.exec("DELETE FROM incidents")
		ctx, cancel := context.WithCancel(t.Context())
		l.during = func(n int) int {
			if n == stop {
				cancel()
			}
			return 0
		}
		_, err := h.poll(ctx, pagerDuty, h.service(), h.db.InTx)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, all[:stop], l.requests())
		l.during = nil
		h.polled()
		assert.Equal(t, all[stop-1:], l.requests(), "it goes on where it stopped")
		assert.Equal(t, want, h.states())
	}
}

// Whatever comes first, the newest state stays.
func TestPollPagerDuty_WithWebhooks(t *testing.T) {
	h, l := pollingPagerDuty(t, true)
	hook := func(id, event string, at time.Duration, status string) {
		t.Helper()
		incident := object{"id": "SAME1", "status": status, "title": "Checkout is down", "urgency": "high", "created_at": ago(2 * time.Hour),
			"html_url": "https://one.pagerduty.example.com/incidents/SAME1"}
		require.NoError(t, h.pd("invented-secret-1", id, event, at, incident))
	}
	l.set("SAME1", "triggered", 2*time.Hour, 2*time.Hour)
	hook("e1", "incident.triggered", 2*time.Hour, "triggered")
	h.polled()
	assert.Equal(t, map[string]string{"SAME1": "firing"}, h.states())

	l.during = func(n int) int {
		if n%2 == 1 {
			hook(fmt.Sprint("e2-", n), "incident.resolved", 10*time.Minute, "resolved")
		}
		return 0
	}
	h.polled()
	assert.Equal(t, "resolved", h.states()["SAME1"], "the answer is from before the webhook")

	l.during = nil
	l.set("SAME1", "triggered", 2*time.Hour, 5*time.Minute)
	h.polled()
	hook("e3", "incident.resolved", 6*time.Minute, "resolved")
	assert.Equal(t, "firing", h.states()["SAME1"], "the webhook comes late")
	hook("e4", "incident.resolved", time.Minute, "resolved")
	assert.Equal(t, "resolved", h.states()["SAME1"])
	assert.False(t, h.asking[pagerDuty].proven.Load(), "the webhooks can be from another account")
}

// Two servers do everything at once, without the lease that keeps them from it.
func TestPollPagerDuty_TwoAtOnce(t *testing.T) {
	h, l := pollingPagerDuty(t, true)
	l.perPage = 10
	want := map[string]string{}
	for n := range 20 {
		id := fmt.Sprintf("I%02d", n)
		l.set(id, "triggered", time.Duration(n+1)*time.Hour, time.Duration(n+1)*time.Minute)
		want[id] = "firing"
	}
	other := New(h.Options)
	var all sync.WaitGroup
	for _, a := range []*Alerts{h.Alerts, other, h.Alerts} {
		all.Go(func() {
			_, err := a.poll(t.Context(), pagerDuty, h.service(), h.db.InTx)
			assert.NoError(t, err)
		})
	}
	for n := range 8 {
		id := fmt.Sprintf("I%02d", n)
		want[id] = "resolved"
		all.Go(func() {
			assert.NoError(t, h.pd("invented-secret-1", "e"+id, "incident.resolved", 0, object{"id": id, "status": "resolved", "created_at": ago(time.Hour)}))
		})
	}
	all.Wait()
	assert.Equal(t, want, h.states())
}

// Only one of several servers polls.
func TestPollPagerDuty_Run(t *testing.T) {
	h, l := pollingPagerDuty(t, false)
	l.set("A", "triggered", time.Hour, time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	var all sync.WaitGroup
	for range 3 {
		a := New(h.Options)
		all.Go(func() { a.Run(ctx) })
	}
	require.Eventually(t, func() bool { return h.result().LastPollAt != nil }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, []string{"incidents 0", "log_entries 0"}, l.requests())
	cancel()
	all.Wait()
}

func TestPollPagerDuty_Failures(t *testing.T) {
	h, l := pollingPagerDuty(t, false)
	l.set("A", "triggered", 2*time.Hour, time.Hour)
	status := http.StatusTooManyRequests
	l.during = func(n int) int {
		if n == 2 {
			return status
		}
		return 0
	}
	assert.Equal(t, 2*time.Minute, h.polled())
	assert.Equal(t, map[string]string{"A": "firing"}, h.states())
	assert.InDelta(t, 2*time.Minute, h.polled(), float64(time.Second))
	assert.Equal(t, []string{"incidents 0", "log_entries 0"}, l.requests())
	h.asking[pagerDuty].quiet = time.Time{}
	assert.Equal(t, time.Minute, h.polled())
	assert.Equal(t, []string{"log_entries 0"}, l.requests(), "it goes on where it stopped")

	l.during = func(int) int { return http.StatusUnauthorized }
	assert.Equal(t, pollBackoff, h.polled())
	assert.Equal(t, integration.CodeUnauthorized, h.result().PollCode)
}

// If the entries only have the ids of incidents, Sartor asks for those that it has.
func TestPollPagerDuty_BareEntries(t *testing.T) {
	h, l := pollingPagerDuty(t, false)
	l.bare = true
	l.set("A", "triggered", 2*time.Hour, time.Hour)
	h.polled()
	l.set("A", "resolved", 2*time.Hour, 0)
	h.objects["/incidents/A"] = answerOf("incident", l.incidents["A"])
	h.polled()
	assert.Equal(t, []string{"/incidents/A"}, h.questions(pagerDuty))
	assert.Equal(t, "resolved", h.states()["A"])
	assert.Empty(t, h.result().PollMessage)
}

// Short outages that are far apart don't start a long list again. Every sixth request
// fails, and there are 40 pages of open incidents.
func TestPollPagerDuty_ScatteredFailures(t *testing.T) {
	h, l := pollingPagerDuty(t, false)
	l.perPage = 1
	for n := range 40 {
		l.set(fmt.Sprintf("I%02d", n), "triggered", time.Duration(n+1)*time.Hour, 40*24*time.Hour)
	}
	l.entries = nil
	total := 0
	l.during = func(int) int {
		if total++; total%6 == 0 {
			return http.StatusBadGateway
		}
		return 0
	}
	for range 25 {
		h.polled()
		if h.result().LastPollAt != nil {
			break
		}
	}
	assert.NotNil(t, h.result().LastPollAt, "it gets to the end")
	assert.Len(t, h.states(), 40)
}

// One incident that can't be read, in both lists and in many entries, is one incident.
func TestPollPagerDuty_UnreadableCountedOnce(t *testing.T) {
	h, l := pollingPagerDuty(t, false)
	l.set("GOOD", "triggered", time.Hour, time.Minute)
	for n := range 5 {
		l.set("BAD", "triggered", time.Hour, time.Duration(n)*time.Minute)
	}
	l.incidents["BAD"]["title"] = 7
	h.polled()
	assert.Equal(t, map[string]string{"GOOD": "firing"}, h.states())
	assert.Contains(t, h.result().PollMessage, "one incident can't be read")
}

// An incident that only came by webhook, from the account of its link, stays as it is
// when only polling with the key of another account remains.
func TestPollPagerDuty_WebhooksThenOtherAccount(t *testing.T) {
	h := newHosted(t, ioSettings())
	require.NoError(t, h.pd("invented-secret-1", "e1", "incident.triggered", time.Hour, object{
		"id": "A", "status": "triggered", "title": "Checkout is down", "urgency": "high",
		"created_at": ago(time.Hour), "html_url": "https://one.pagerduty.example.com/incidents/A"}))
	o, l := pollingPagerDuty(t, false)
	after := New(Options{DB: h.db, Integrations: o.Integrations, Log: h.Options.Log})
	after.asking[pagerDuty].settled, after.asking[pagerDuty].backoff = 0, time.Millisecond
	l.account = "two"
	l.set("B", "triggered", time.Hour, time.Minute)
	_, err := after.poll(t.Context(), pagerDuty, o.service(), h.db.InTx)
	require.NoError(t, err)
	h.exec("UPDATE incidents SET last_seen_at = now() - interval '2 hours' WHERE external_id = 'A'")
	after.asking[pagerDuty].addStale(t.Context())
	after.asking[pagerDuty].all(t.Context())
	assert.False(t, h.incidents()["A"].Restricted, "the key of the other account can't know it")
	assert.Equal(t, "Checkout is down", h.incidents()["A"].Title)
}

// What is from before the account was changed stays as it is, and the new one is read from
// the beginning.
func TestPollPagerDuty_AnotherAccount(t *testing.T) {
	h, l := pollingPagerDuty(t, false)
	l.set("A", "triggered", 9*24*time.Hour, 8*24*time.Hour)
	h.polled()
	first := l.incidents
	l.account, l.incidents, l.entries = "two", map[string]object{}, nil
	l.set("B", "resolved", 9*24*time.Hour, 8*24*time.Hour)
	l.set("C", "triggered", time.Hour, time.Hour)
	l.requests()
	h.polled()
	assert.Equal(t, []string{"incidents 0", "incidents 0", "log_entries 0"}, l.requests())
	assert.Equal(t, map[string]string{"A": "firing", "B": "resolved", "C": "firing"}, h.states())

	require.True(t, h.asking[pagerDuty].proven.Load())
	h.exec("UPDATE incidents SET last_seen_at = now() - interval '2 hours' WHERE external_id = 'A'")
	h.asking[pagerDuty].addStale(t.Context())
	h.questions(pagerDuty)
	assert.False(t, h.incidents()["A"].Restricted, "the other account can't know it")
	l.account, l.incidents = "one", first
	h.polled()
	assert.Equal(t, "Checkout is down", h.incidents()["A"].Title)
}
