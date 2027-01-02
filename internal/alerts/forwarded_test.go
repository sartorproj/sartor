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
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/safehttp"
)

// sender is a service that gets alerts, and that the receiver signed has its incidents from.
type sender struct{}

func (sender) Check(context.Context) error                               { return nil }
func (sender) Forward(context.Context, integration.ForwardedAlert) error { return nil }
func (sender) Rules() integration.ForwardingRules {
	return integration.ForwardingRules{Receiver: signed}
}

// forwards sets that service up, and has an alert that was sent there.
func (f *fixture) forwards() (alert string) {
	f.t.Helper()
	f.Integrations = integration.Load([]integration.Provider{{
		Descriptor: integration.Descriptor{ID: "sender", Settings: []integration.Setting{{Variable: "SARTOR_X_TOKEN", Required: true}}},
		New:        func(integration.Env, integration.Deps) (integration.Instance, error) { return sender{}, nil },
	}}, func(string) (string, bool) { return "x", true }, integration.Deps{})
	f.exec("INSERT INTO forward_destinations (integration, filter) VALUES ('sender', '')")
	f.alertmanager(amBody("g", amAlert{"1", map[string]string{"alertname": "Down"}, time.Minute, -1}))
	return f.one().ID
}

func (f *fixture) number(sql string, args ...any) (n int) {
	f.t.Helper()
	require.NoError(f.t, f.db.Query(f.t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, sql, args...))
	return n
}

// page is a service that lists everything at once.
type page []integration.Signal

func (page) Polling() integration.Polling {
	return integration.Polling{Every: time.Minute, Lookback: time.Hour}
}

func (p page) Poll(context.Context, integration.PollFrom) (integration.PollPage, error) {
	return integration.PollPage{Signals: p, At: time.Now()}, nil
}

// Whatever a service lists, and however it says which alert an incident is about.
func TestPoll_Forwarded(t *testing.T) {
	f := newFixture(t)
	alert := f.forwards()
	key := integration.ForwardKey(alert, 1)
	one := func(kind integration.SignalType, id string, change func(*integration.Signal)) integration.Signal {
		s := integration.Signal{Type: kind, Fingerprint: id, State: integration.Firing, Title: id, At: time.Now().Add(-time.Second)}
		change(&s)
		return s
	}
	all := page{
		one(integration.AlertSignal, "own", func(s *integration.Signal) { s.Key = key }),
		one(integration.AlertSignal, "own and private", func(s *integration.Signal) { s.Key, s.Restricted = key, true }),
		one(integration.AlertSignal, "private", func(s *integration.Signal) { s.Restricted = true }),
		one(integration.AlertSignal, "another", func(s *integration.Signal) { s.Key = "shop/web" }),
		one(integration.IncidentSignal, "with the key", func(s *integration.Signal) { s.Key = key }),
		one(integration.IncidentSignal, "with its alerts", func(s *integration.Signal) { s.Alerts = []integration.AlertRef{{ID: "1"}, {ID: "2", Key: key}} }),
		one(integration.IncidentSignal, "of others", func(s *integration.Signal) { s.Key = "shop/web" }),
		one(integration.IncidentSignal, "deleted", func(s *integration.Signal) { s.Key = integration.ForwardKey("alt_gone", 1) }),
		one(integration.IncidentSignal, "private too", func(s *integration.Signal) { s.Key, s.Restricted = key, true }),
	}
	for range 2 {
		next, err := f.poll(t.Context(), signed, all, f.db.InTx)
		require.NoError(t, err)
		assert.Equal(t, time.Minute, next)
		list := f.list()
		titles := make([]string, 0, len(list))
		for _, a := range list {
			titles = append(titles, a.Title)
		}
		assert.ElementsMatch(t, []string{"Something is wrong with 1", "another"}, titles)
		links := map[string]string{}
		for id, i := range f.incidents("firing") {
			links[id] = i.AlertID
		}
		assert.Equal(t, map[string]string{"with the key": alert, "with its alerts": alert, "of others": "", "deleted": "", "private too": ""}, links)
	}
}

// tracer is a service whose incidents don't say which alerts they have.
type tracer struct {
	*asked
	key    string
	err    error
	traced []string
}

func (s *tracer) SentTo(_ context.Context, incident string) (string, error) {
	s.traced = append(s.traced, incident)
	return s.key, s.err
}

func TestTrace(t *testing.T) {
	f, service, q := asking(t)
	s := &tracer{asked: service}
	q.service = s
	alert := f.forwards()
	// poll lists the incidents, asks for what is missing, and returns for which.
	poll := func(signals ...integration.Signal) []string {
		t.Helper()
		_, err := f.poll(t.Context(), signed, page(signals), f.db.InTx)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		q.all(ctx)
		got := s.traced
		s.traced = nil
		return got
	}
	link := func(id string) string { return f.incidents("firing")[id].AlertID }
	started := time.Now().Add(-10 * time.Second)
	incident := integration.Signal{Type: integration.IncidentSignal, Fingerprint: "I", State: integration.Firing, StartsAt: &started, At: started}

	// Too many requests are too many for everybody.
	s.err = &integration.RateLimited{After: time.Hour}
	assert.Equal(t, []string{"I"}, poll(incident))
	assert.InDelta(t, maxAskWait, q.held(), float64(time.Second))
	q.add(question{kind: integration.IncidentSignal, fingerprint: "I"})
	assert.Empty(t, poll(incident))
	assert.Empty(t, service.questions())
	q.quiet, q.untraced = time.Time{}, time.Time{}

	// Nobody waits for a link that the service has no answer for.
	s.err = integration.ErrUnavailable
	assert.Equal(t, []string{"I"}, poll(incident))
	assert.Zero(t, q.held())
	s.err = nil
	assert.Empty(t, poll(incident))
	assert.Empty(t, link("I"))
	assert.Contains(t, f.log.String(), "unable to find the alerts of an incident")
	q.untraced = time.Time{}

	// The service can add the alert a little later than it opens the incident.
	assert.Equal(t, []string{"I"}, poll(incident))
	assert.Empty(t, link("I"))
	s.key = integration.ForwardKey(alert, 1)
	assert.Equal(t, []string{"I"}, poll(incident))
	assert.Equal(t, alert, link("I"))
	assert.Empty(t, poll(incident), "it is known now")

	// One that has none is asked for only once after a while, and one from before never.
	s.key = ""
	f.exec("UPDATE forward_destinations SET since = now() - interval '2 hours'")
	f.exec("UPDATE incidents SET alert_id = NULL, alerts_asked_at = NULL, started_at = now() - interval '1 hour'")
	assert.Equal(t, []string{"I"}, poll())
	assert.Empty(t, poll())
	f.exec("UPDATE incidents SET alerts_asked_at = NULL, started_at = now() - interval '3 hours'")
	assert.Empty(t, poll())

	// An answer to a question for the incident itself leads to the same.
	s.key = integration.ForwardKey(alert, 1)
	f.exec("UPDATE incidents SET started_at = now(), state_at = now() - interval '1 minute'")
	now := time.Now()
	service.answer("I", integration.Signal{Type: integration.IncidentSignal, Fingerprint: "I", State: integration.Firing, StartsAt: &now, At: now})
	q.add(question{kind: integration.IncidentSignal, fingerprint: "I"})
	q.all(t.Context())
	assert.Equal(t, alert, link("I"))

	// Nobody asks for what became private, or when nothing is sent there any more.
	f.exec("UPDATE incidents SET alert_id = NULL, alerts_asked_at = NULL, restricted = true")
	s.traced = nil
	assert.Empty(t, poll())
	f.exec("UPDATE incidents SET restricted = false")
	q.add(question{kind: integration.IncidentSignal, fingerprint: "I", alerts: true})
	f.Integrations = integration.Load(nil, nil, integration.Deps{})
	assert.Empty(t, poll())
}

// Many incidents that nobody asked for yet don't keep the service from everything else.
func TestTrace_Many(t *testing.T) {
	f, service, q := asking(t)
	s := &tracer{asked: service}
	q.service = s
	f.forwards()
	f.exec("UPDATE forward_destinations SET since = now() - interval '2 days'")
	list := make(page, 0, 50)
	now := time.Now()
	list = append(list, integration.Signal{Type: integration.IncidentSignal, Fingerprint: "new", State: integration.Firing, StartsAt: &now, At: now})
	for n := range 49 {
		started := time.Now().Add(-time.Duration(n+10) * time.Minute)
		list = append(list, integration.Signal{Type: integration.IncidentSignal, Fingerprint: fmt.Sprint(n), State: integration.Firing, StartsAt: &started, At: started})
	}
	// The new one is asked for each time.
	for _, want := range []int{20, 20, 12, 1} {
		_, err := f.poll(t.Context(), signed, list, f.db.InTx)
		require.NoError(t, err)
		q.all(t.Context())
		assert.Len(t, s.traced, want)
		if want == 20 && len(s.traced) > 0 {
			assert.Contains(t, s.traced, "new", "one that just began comes first")
		}
		s.traced = nil
	}
	assert.Equal(t, 50, f.number("SELECT count(*) FROM incidents WHERE alerts_asked_at IS NOT NULL"))
}

// perIncident answers differently for each incident.
type perIncident struct {
	*asked
	keys   map[string]string
	errs   map[string]error
	traced []string
}

func (s *perIncident) SentTo(_ context.Context, id string) (string, error) {
	s.traced = append(s.traced, id)
	return s.keys[id], s.errs[id]
}

func endedAgo(id string, ago time.Duration) integration.Signal {
	at := time.Now().Add(-ago)
	return integration.Signal{Type: integration.IncidentSignal, Fingerprint: id, State: integration.Resolved, StartsAt: &at, At: at, Title: id}
}

// An incident that there is no answer for doesn't keep the others from their links.
func TestTrace_OneRefused(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		most int
	}{
		"gone":         {integration.ErrGone, 1},
		"rejected":     {integration.ErrRejected, 200},
		"unauthorized": {integration.ErrUnauthorized, 200},
	} {
		t.Run(name, func(t *testing.T) {
			f, service, q := asking(t)
			s := &perIncident{asked: service, keys: map[string]string{}, errs: map[string]error{"newer": c.err}}
			q.service = s
			alert := f.forwards()
			f.exec("UPDATE forward_destinations SET since = now() - interval '1 day'")
			s.keys["older"] = integration.ForwardKey(alert, 1)
			for range 200 {
				q.untraced = time.Time{}
				_, err := f.poll(t.Context(), signed, page{endedAgo("older", 2*time.Hour), endedAgo("newer", time.Hour)}, f.db.InTx)
				require.NoError(t, err)
				q.all(t.Context())
				if f.incidents()["older"].AlertID != "" {
					break
				}
			}
			assert.Equal(t, alert, f.incidents()["older"].AlertID)
			refused := 0
			for _, id := range s.traced {
				if id == "newer" {
					refused++
				}
			}
			assert.LessOrEqual(t, refused, c.most)
		})
	}
}

// Temporary or account-wide refusals are logged and tried again later, not counted as a final answer.
func TestTrace_TransientRefusals(t *testing.T) {
	for _, status := range []int{302, 402, 409, 412, 403, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f, service, q := asking(t)
			s := &perIncident{asked: service, keys: map[string]string{}, errs: map[string]error{"I": integration.Answered(&safehttp.Response{Status: status}, nil)}}
			q.service = s
			alert := f.forwards()
			f.exec("UPDATE forward_destinations SET since = now() - interval '1 day'")
			poll := func() {
				q.untraced = time.Time{}
				_, err := f.poll(t.Context(), signed, page{endedAgo("I", time.Hour)}, f.db.InTx)
				require.NoError(t, err)
				q.all(t.Context())
			}
			poll()
			assert.Contains(t, f.log.String(), "unable to find the alerts of an incident")
			assert.Empty(t, f.incidents()["I"].AlertID)
			s.errs, s.keys["I"] = nil, integration.ForwardKey(alert, 1)
			poll()
			assert.Equal(t, alert, f.incidents()["I"].AlertID)
		})
	}
}

// After too many requests there are no more of these, and everything else goes on first.
func TestTrace_Limited(t *testing.T) {
	f, service, q := asking(t)
	s := &perIncident{asked: service, errs: map[string]error{}}
	q.service = s
	f.forwards()
	f.exec("UPDATE forward_destinations SET since = now() - interval '1 day'")
	list := make(page, 0, 20)
	for n := range 20 {
		id := fmt.Sprint(n)
		s.errs[id] = &integration.RateLimited{After: 50 * time.Millisecond}
		list = append(list, endedAgo(id, time.Duration(n+10)*time.Minute))
	}
	for range 2 {
		_, err := f.poll(t.Context(), signed, list, f.db.InTx)
		require.NoError(t, err)
		q.all(t.Context())
		assert.Len(t, s.traced, 1)
		time.Sleep(60 * time.Millisecond)
	}
}

// Another service that gets alerts for longer says nothing about this one.
func TestTrace_SinceOfAnother(t *testing.T) {
	f, service, q := asking(t)
	s := &perIncident{asked: service}
	q.service = s
	f.forwards()
	f.exec("INSERT INTO forward_destinations (integration, filter, since) VALUES ('another', '', now() - interval '80 days')")
	_, err := f.poll(t.Context(), signed, page{endedAgo("old", 20*24*time.Hour)}, f.db.InTx)
	require.NoError(t, err)
	q.all(t.Context())
	assert.Empty(t, s.traced)
}

// A private alert that Sartor sent can end after nothing is sent there any more.
func TestPrivate_TurnedOff(t *testing.T) {
	f := newFixture(t)
	alert := f.forwards()
	private := func(id string, state integration.State) {
		t.Helper()
		f.signed(id+string(state), integration.Signal{Type: integration.AlertSignal, Fingerprint: id, State: state, Restricted: true, At: time.Now()})
	}
	count := func() int { t.Helper(); return f.number("SELECT count(*) FROM alerts WHERE receiver = $1", signed) }
	f.exec("INSERT INTO alert_forwards (alert_id, integration, receiver, generation, key, title, severity, state) VALUES ($1, 'sender', $2, 1, 'k', '', '', 'sent')", alert, signed)
	private("own", integration.Firing)
	assert.Zero(t, count())
	f.Integrations = integration.Load(nil, nil, integration.Deps{})
	private("own", integration.Resolved)
	assert.Zero(t, count())
	// New ones of others are taken again, with their ends.
	private("other", integration.Firing)
	private("other", integration.Resolved)
	assert.Equal(t, 1, count())
	assert.Equal(t, 1, f.number("SELECT count(*) FROM alerts WHERE receiver = $1 AND state = 'resolved'", signed))
	// Where nothing was ever sent, an end alone is kept as before.
	f.exec("DELETE FROM alert_forwards")
	private("late", integration.Resolved)
	assert.Equal(t, 2, count())
}
