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
	"errors"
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

func labels(pairs ...string) map[string]string {
	out := map[string]string{"alertname": "A", "severity": "warning"}
	for i := 0; i < len(pairs); i += 2 {
		out[pairs[i]] = pairs[i+1]
	}
	return out
}

func TestLife(t *testing.T) {
	f := newFixture(t)
	f.alertmanager(amBody("g", amAlert{"f1", labels(), time.Hour, firing}, amAlert{"f2", labels("severity", "critical"), time.Minute, firing}))
	a := f.one()
	assert.Equal(t, "firing", a.State)
	assert.Equal(t, "critical", a.Severity, "the worst of them")
	assert.Equal(t, "Something is wrong with f2", a.Title)
	assert.Equal(t, int32(1), a.Generation)
	assert.Equal(t, am, a.Receiver)
	assert.Len(t, a.Signals, 2)
	assert.Equal(t, 2, a.SignalCount)
	assert.WithinDuration(t, time.Now().Add(-time.Hour), a.OpenedAt, time.Minute)
	assert.Equal(t, "The alert doesn't say which cluster it is from", a.Unmatched)

	f.pass(5 * time.Minute)
	f.alertmanager(amBody("g", amAlert{"f1", labels(), time.Hour, firing}, amAlert{"f2", labels("severity", "critical"), time.Minute, time.Second}))
	a = f.one()
	assert.Equal(t, "firing", a.State)
	assert.Equal(t, "warning", a.Severity)
	assert.Equal(t, "f1", a.Signals[0].Fingerprint, "those that fire first")
	assert.Equal(t, int64(2), a.Signals[0].SeenCount)

	f.pass(5 * time.Minute)
	f.alertmanager(amBody("g", amAlert{"f1", labels(), time.Hour, time.Second}))
	ended := f.one()
	assert.Equal(t, "resolved", ended.State)
	assert.WithinDuration(t, time.Now(), *ended.EndedAt, time.Minute)
	assert.Equal(t, a.Title, ended.Title)
	assert.Equal(t, []string{"alert.fired", "alert.resolved"}, f.events())

	f.pass(10 * time.Minute)
	f.alertmanager(amBody("g", amAlert{"f1", labels(), time.Second, firing}))
	again := f.one()
	assert.Equal(t, a.ID, again.ID, "it is the same soon after the end")
	assert.Equal(t, int32(2), again.Generation)
	assert.Nil(t, again.EndedAt)

	f.pass(10 * time.Minute)
	f.alertmanager(amBody("g", amAlert{"f1", labels(), time.Hour, 0}))
	f.pass(time.Hour)
	f.alertmanager(amBody("g", amAlert{"f1", labels(), time.Second, firing}))
	list := f.list()
	require.Len(t, list, 2, "and another one much later")
	assert.NotEqual(t, a.ID, list[0].ID)
	assert.Equal(t, []string{"alert.fired", "alert.resolved", "alert.fired", "alert.resolved", "alert.fired"}, f.events())
}

func TestRepeated(t *testing.T) {
	f := newFixture(t)
	body := amBody("g", amAlert{"f1", labels(), time.Hour, firing})
	for range 3 {
		f.alertmanager(body)
	}
	assert.Equal(t, int64(1), f.one().Signals[0].SeenCount, "the same delivery that comes again at once is a second attempt")
	before := f.one().LastSeenAt
	f.pass(4 * time.Hour)
	f.alertmanager(body)
	a := f.one()
	assert.Equal(t, int64(2), a.Signals[0].SeenCount, "and later the alert is repeated")
	assert.False(t, a.LastSeenAt.Before(before))
	assert.Equal(t, int32(1), a.Generation)
	assert.Equal(t, []string{"alert.fired"}, f.events())

	// A service that says when something was so has nothing new to say with the same id.
	s := integration.Signal{Type: integration.AlertSignal, Fingerprint: "x", State: integration.Firing, Title: "X", At: time.Now().Add(-time.Minute)}
	f.signed("d1", s)
	f.pass(time.Hour)
	f.signed("d1", s)
	assert.Equal(t, int64(1), f.signal(signed, "x").SeenCount)
}

func (f *fixture) signal(receiver, fingerprint string) Signal {
	f.t.Helper()
	for _, a := range f.list() {
		if a.Receiver != receiver {
			continue
		}
		d, err := f.Get(f.t.Context(), visible.Everything(), a.ID)
		require.NoError(f.t, err)
		for _, s := range d.Signals {
			if s.Fingerprint == fingerprint {
				return s
			}
		}
	}
	f.t.Fatalf("there is no signal %s", fingerprint)
	return Signal{}
}

func TestReordered(t *testing.T) {
	f := newFixture(t)
	at := func(ago time.Duration, state integration.State) integration.Signal {
		return integration.Signal{Type: integration.AlertSignal, Fingerprint: "x", State: state, Title: string(state), At: time.Now().Add(-ago)}
	}
	f.signed("1", at(10*time.Minute, integration.Resolved))
	assert.Equal(t, "resolved", f.one().State, "an end without a beginning is kept")
	assert.Empty(t, f.events())
	f.signed("2", at(20*time.Minute, integration.Firing))
	assert.Equal(t, "resolved", f.one().State, "so that the beginning that comes late doesn't open it")
	f.signed("3", at(5*time.Minute, integration.Firing))
	assert.Equal(t, "firing", f.one().State)
	f.signed("4", at(7*time.Minute, integration.Resolved))
	assert.Equal(t, "firing", f.one().State, "an older state never replaces a newer one")
	f.signed("5", at(time.Minute, integration.Resolved))
	assert.Equal(t, "resolved", f.one().State)
	assert.Equal(t, []string{"alert.fired", "alert.resolved"}, f.events())
}

func TestReordered_Alertmanager(t *testing.T) {
	f := newFixture(t)
	began := amBody("g", amAlert{"f1", labels(), time.Hour, firing})
	ended := amBody("g", amAlert{"f1", labels(), time.Hour, time.Second})
	f.alertmanager(ended)
	f.alertmanager(began)
	assert.Equal(t, "resolved", f.one().State, "the beginning came late")
	f.pass(2 * time.Minute)
	f.alertmanager(began)
	assert.Equal(t, "firing", f.one().State, "somebody still says that it fires")

	// What fires since after the end is new, however soon it comes.
	f = newFixture(t)
	f.alertmanager(began)
	f.alertmanager(ended)
	f.alertmanager(amBody("g", amAlert{"f1", labels(), 0, firing}))
	assert.Equal(t, "firing", f.one().State)
	assert.Equal(t, int32(2), f.one().Generation)
	f.pass(2 * time.Minute)
	f.alertmanager(amBody("g", amAlert{"f1", labels(), 3 * time.Hour, 2 * time.Hour}))
	assert.Equal(t, "firing", f.one().State, "an end that is older than the beginning")
}

func TestGroups(t *testing.T) {
	f := newFixture(t)
	f.exec("INSERT INTO clusters (name) VALUES ('east'), ('west')")
	f.alertmanager(amBody("g", amAlert{"f1", labels("cluster", "east"), 0, firing}, amAlert{"f2", labels("cluster", "east"), 0, firing}, amAlert{"f3", labels("cluster", "west"), 0, firing}))
	f.alertmanager(amBody("h", amAlert{"f4", labels("cluster", "east"), 0, firing}))
	assert.Len(t, f.list(), 3, "by group and cluster")

	f.alertmanager(amBody("i", amAlert{"f1", labels("cluster", "west"), 0, firing}))
	assert.Len(t, f.list(), 3, "a signal stays where it is")

	// Without a group, those with the same name belong together.
	s := integration.Signal{Type: integration.AlertSignal, Fingerprint: "x", State: integration.Firing, Title: "Disk is full"}
	other := s
	other.Fingerprint = "y"
	f.signed("1", s, other)
	assert.Len(t, f.list(), 4)
}

func TestHostileContent(t *testing.T) {
	f := newFixture(t)
	many := map[string]string{}
	for i := range 200 {
		many[fmt.Sprintf("label_%03d", i)] = strings.Repeat("é", 1000)
	}
	many["alert\x00name"] = "\x00\x1b[31m\u202eevil"
	many["api_token"] = "invented-value"
	future := time.Now().Add(1000 * time.Hour)
	f.signed(strings.Repeat("i", 5000),
		integration.Signal{
			Type: integration.AlertSignal, Fingerprint: strings.Repeat("x", 10000) + "\x00", State: integration.Firing, Severity: "\x00",
			Title: strings.Repeat("ä\n", 1000), Description: "see https://me:hunter2@example.com/?token=hunter2 " + strings.Repeat("d", 10000), Labels: many,
			GroupKey: "\x00", Cluster: "\x00", At: future, StartsAt: &future, SourceURL: "https://me:hunter2@example.com/a?token=hunter2",
		},
		integration.Signal{Type: integration.AlertSignal, Fingerprint: "y", State: integration.Firing, SourceURL: "javascript:alert(1)"},
		integration.Signal{Type: "other", Fingerprint: "z", State: integration.Firing},
	)
	list := f.list()
	require.Len(t, list, 2)
	for _, a := range list {
		d, err := f.Get(t.Context(), visible.Everything(), a.ID)
		require.NoError(t, err)
		s := d.Signals[0]
		assert.False(t, d.OpenedAt.After(time.Now().Add(time.Minute)))
		if s.Fingerprint == "y" {
			assert.Equal(t, noTitle, s.Title)
			assert.Empty(t, s.SourceURL)
			continue
		}
		assert.Len(t, s.Fingerprint, len("sha256-")+64)
		assert.LessOrEqual(t, len(s.Title), maxTitle)
		assert.LessOrEqual(t, len(s.Description), maxDescription)
		assert.Len(t, s.Labels, maxLabels)
		assert.Equal(t, "[31mevil", s.Labels["alertname"])
		assert.Equal(t, redacted, s.Labels["api_token"])
		assert.Equal(t, "unknown", s.Severity)
		assert.NotContains(t, fmt.Sprint(d), "hunter2")
		assert.Equal(t, "https://example.com/a", s.SourceURL)
	}
}

func TestHuge(t *testing.T) {
	f := newFixture(t)
	all := make([]amAlert, 0, 3000)
	for i := range 3000 {
		all = append(all, amAlert{fmt.Sprintf("f%05d", i), labels("instance", fmt.Sprint(i)), time.Hour, firing})
	}
	start := time.Now()
	f.alertmanager(amBody("g", all...))
	assert.Less(t, time.Since(start), 8*time.Second)
	a := f.one()
	assert.Equal(t, maxSignals, a.SignalCount)
	assert.Len(t, a.Signals, maxShown)

	// Every one in a group of its own.
	f = newFixture(t)
	f.exec(`INSERT INTO alerts (id, receiver, group_key, state, severity, title, opened_at, last_seen_at)
		SELECT 'a' || i, 'signed', sha256(i::text::bytea), 'firing', 'info', 'x', now(), now() FROM generate_series(1, $1) i`, maxOpen-10)
	signals := make([]integration.Signal, 0, 100)
	for i := range 100 {
		signals = append(signals, integration.Signal{
			Type: integration.AlertSignal, Fingerprint: fmt.Sprint(i), GroupKey: fmt.Sprint(i), State: integration.Firing, Title: "T",
		})
	}
	f.signed("1", signals...)
	_, total, err := f.List(t.Context(), visible.Everything(), Filter{Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, maxOpen, total)
	assert.Contains(t, f.log.String(), `"leftOut"=90`)
}

func TestForged(t *testing.T) {
	f := newFixture(t)
	body := amBody("secret-group", amAlert{"f1", labels("alertname", "secret-name"), 0, firing})
	require.ErrorIs(t, f.send(am, http.Header{}, body), ErrRefused)
	require.ErrorIs(t, f.send(am, bearer("wrong-secret-token"), body), ErrRefused)
	require.ErrorIs(t, f.send(signed, http.Header{"Signature": {"wrong-secret-token"}}, body), ErrRefused)
	require.ErrorIs(t, f.send("other", bearer(token), body), ErrUnknownReceiver)
	require.ErrorIs(t, f.send(am, bearer(token), "secret-text"), ErrUnreadable)
	assert.Empty(t, f.list())
	for _, table := range []string{"alert_deliveries", "integration_checks", "alert_signals"} {
		require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error {
			var n int
			err := rows.Scan(&n)
			assert.Zero(t, n, "%s: nothing of an unproven sender is stored", table)
			return err
		}, "SELECT count(*) FROM "+table))
	}
	assert.NotContains(t, f.log.String(), "secret", "or logged")
	assert.Contains(t, f.log.String(), "couldn't prove who it is")

	f.alertmanager(body)
	require.NoError(t, f.send(am, bearer(tokenBefore), amBody("g2", amAlert{"f2", labels(), 0, firing})), "the token before is valid too")
	assert.Len(t, f.list(), 2)
}

func TestDoor(t *testing.T) {
	f := newFixture(t)
	const from = "198.51.100.7:1"
	inside := make([]*Visit, 0, atOncePerAddress)
	for range atOncePerAddress {
		v, err := f.Begin(signed, from, nil)
		require.NoError(t, err)
		inside = append(inside, v)
	}
	_, err := f.Begin(signed, from, nil)
	require.ErrorIs(t, err, ErrBusy)
	other, err := f.Begin(signed, "198.51.100.8:1", nil)
	require.NoError(t, err, "others aren't concerned")
	other.End()
	for _, v := range inside {
		v.End()
	}

	// Whoever was refused often gets in one at a time, and never not at all.
	for range 2 * refusalsAtOnce {
		v, err := f.Begin(signed, from, nil)
		require.NoError(t, err)
		require.ErrorIs(t, v.Deliver(t.Context(), http.Header{}, nil), ErrRefused)
		v.End()
	}
	v, err := f.Begin(signed, from, nil)
	require.NoError(t, err)
	_, err = f.Begin(signed, from, nil)
	require.ErrorIs(t, err, ErrBusy)
	v.End()

	// Nobody without the token can take the places of those who have it.
	for i := range atOnce {
		_, err := f.Begin(am, fmt.Sprintf("203.0.113.%d:1", i), bearer("wrong"))
		require.ErrorIs(t, err, ErrRefused)
	}
	for range atOnce {
		_, err := f.Begin(am, from, bearer(token))
		require.NoError(t, err)
	}
	_, err = f.Begin(am, from, bearer(token))
	require.ErrorIs(t, err, ErrBusy)

	d := f.doors[signed]
	for i := range maxAddresses + 100 {
		a := d.enter(prefixOf(fmt.Sprintf("[2001:db8:%x::1]:1", i)))
		require.NotNil(t, a)
		a.refusals.Allow()
		d.leave(a)
	}
	assert.LessOrEqual(t, len(d.addresses), maxAddresses+1)
}

func TestPrefixOf(t *testing.T) {
	assert.Equal(t, "192.0.2.1/32", prefixOf("192.0.2.1:80").String())
	assert.Equal(t, "192.0.2.1/32", prefixOf("[::ffff:192.0.2.1]:80").String())
	assert.Equal(t, "2001:db8::/64", prefixOf("[2001:db8::1%eth0]:80").String())
	assert.False(t, prefixOf("nonsense").IsValid())
}

func TestTwoServers(t *testing.T) {
	url := databasetest.URL(t)
	servers := []*fixture{fixtureFor(t, databasetest.Connect(t, url)), fixtureFor(t, databasetest.Connect(t, url))}
	var wait sync.WaitGroup
	errs := make(chan error, 100)
	// A service sends it again when there is too much at once.
	insist := func(s *fixture, body string) {
		err := ErrBusy
		for errors.Is(err, ErrBusy) {
			err = s.send(am, bearer(token), body)
		}
		errs <- err
	}
	same := amBody("g", amAlert{"f0", labels(), time.Hour, firing})
	for i := range 20 {
		for _, s := range servers {
			wait.Go(func() { insist(s, same) })
			wait.Go(func() {
				insist(s, amBody("g", amAlert{fmt.Sprint("f", i), labels(), time.Hour, firing}, amAlert{"f0", labels(), time.Hour, firing}))
			})
		}
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	a := servers[0].one()
	assert.Equal(t, 20, a.SignalCount)
	assert.Equal(t, int32(1), a.Generation)
	assert.Equal(t, []string{"alert.fired"}, servers[1].events())
}

func TestDatabaseAway(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	f := fixtureFor(t, databasetest.Connect(t, proxy.URL))
	body := amBody("g", amAlert{"f1", labels(), 0, firing})
	proxy.Cut()
	require.ErrorIs(t, f.send(am, bearer(token), body), database.ErrUnavailable)
	require.ErrorIs(t, f.send(am, bearer("wrong"), body), ErrRefused, "who sends it is known without the database")
	proxy.Restore()
	require.Eventually(t, func() bool { return f.send(am, bearer(token), body) == nil }, 20*time.Second, 100*time.Millisecond)
	assert.Equal(t, "firing", f.one().State)
}

func TestIncidents(t *testing.T) {
	f := newFixture(t)
	incident := func(state integration.State, ago time.Duration) integration.Signal {
		return integration.Signal{
			Type: integration.IncidentSignal, Fingerprint: "INC-1", State: state, Severity: integration.Critical, Title: "Checkout is down",
			SourceURL: "https://app.example.com/1", At: time.Now().Add(-ago),
		}
	}
	read := func() Incident {
		t.Helper()
		list, total, err := f.Incidents(t.Context(), visible.Everything(), Filter{Limit: 10})
		require.NoError(t, err)
		require.Equal(t, 1, total)
		return list[0]
	}
	f.signed("1", incident(integration.Firing, time.Hour))
	assert.Equal(t, "firing", read().State)
	f.signed("2", incident(integration.Resolved, time.Minute))
	f.signed("3", incident(integration.Firing, 30*time.Minute))
	i := read()
	assert.Equal(t, "resolved", i.State)
	assert.NotNil(t, i.EndedAt)
	assert.Equal(t, "Checkout is down", i.Title)
	assert.Empty(t, f.list())

	restricted := incident(integration.Firing, 0)
	restricted.Restricted = true
	f.signed("4", restricted)
	i = read()
	assert.True(t, i.Restricted)
	assert.Equal(t, "Restricted incident", i.Title)
	assert.Equal(t, "unknown", i.Severity)
	assert.Empty(t, i.SourceURL)

	got, err := f.Incident(t.Context(), visible.Everything(), i.ID)
	require.NoError(t, err)
	assert.Equal(t, i, *got)
	some := visible.Exactly([]string{"east"})
	_, err = f.Incident(t.Context(), some, i.ID)
	require.ErrorIs(t, err, ErrNotFound)
	list, total, err := f.Incidents(t.Context(), some, Filter{Limit: 10})
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, list)
}

func TestRestrictedAlert(t *testing.T) {
	f := newFixture(t)
	s := integration.Signal{
		Type: integration.AlertSignal, Fingerprint: "x", State: integration.Firing, Title: "hidden", Description: "hidden",
		SourceURL: "https://example.com/hidden", Labels: map[string]string{"a": "hidden"},
	}
	f.signed("1", s)
	s.Restricted, s.State = true, integration.Resolved
	f.signed("2", s)
	a := f.one()
	assert.NotContains(t, fmt.Sprint(a), "hidden")
	assert.Equal(t, "Restricted alert", a.Title)
}

func TestLost(t *testing.T) {
	f := newFixture(t)
	body := amBody("g", amAlert{"f1", labels(), time.Hour, firing})
	f.alertmanager(body)
	f.signed("1", integration.Signal{Type: integration.AlertSignal, Fingerprint: "x", State: integration.Firing, Title: "X"})
	f.pass(23 * time.Hour)
	f.alertmanager(body)
	f.pass(45 * time.Hour)
	f.maintained()
	states := func() (out []string) {
		for _, a := range f.list() {
			out = append(out, a.Receiver+" "+a.State)
		}
		return out
	}
	assert.ElementsMatch(t, []string{"alertmanager firing", "signed firing"}, states(), "the interval was 23 hours")
	f.pass(2 * time.Hour)

	f.started = time.Now()
	f.maintained()
	assert.Contains(t, states(), "alertmanager firing", "this server has just started")
	f.started = time.Now().Add(-2 * settling)
	f.maintained()
	assert.ElementsMatch(t, []string{"alertmanager lost", "signed firing"}, states(), "only a service that repeats alerts can be silent")
	assert.Equal(t, []string{"alert.fired", "alert.fired", "alert.resolved"}, f.events())

	f.alertmanager(body)
	assert.Contains(t, states(), "alertmanager firing")
}

func TestWatchdog(t *testing.T) {
	f := newFixture(t)
	f.exec("INSERT INTO clusters (name) VALUES ('east')")
	dog := amAlert{"dog", labels("alertname", "Watchdog", "cluster", "east", "severity", "none"), 100 * time.Hour, firing}
	body := amBody("w", dog)
	f.alertmanager(body)
	for range 3 {
		f.pass(20 * time.Minute)
		f.alertmanager(body)
		f.maintained()
	}
	assert.Empty(t, f.list(), "it is no alert")
	f.pass(41 * time.Minute)
	f.maintained()
	a := f.one()
	assert.Equal(t, "firing", a.State)
	assert.Equal(t, "warning", a.Severity)
	assert.Equal(t, "east", a.Cluster)
	f.pass(100 * time.Hour)
	f.maintained()
	assert.Equal(t, "firing", f.one().State, "that one isn't repeated")
	f.placed()
	assert.Equal(t, unmatchedWatchdog, f.one().Unmatched)

	f.alertmanager(body)
	assert.Equal(t, "resolved", f.one().State)
	f.maintained()
	assert.Equal(t, "resolved", f.one().State)
	f.pass(25 * time.Minute)
	f.maintained()
	assert.Equal(t, "resolved", f.one().State)

	dog.ended = 0
	f.alertmanager(amBody("w", dog))
	assert.Equal(t, "firing", f.one().State, "somebody turned it off")
}

func TestCleanup(t *testing.T) {
	f := newFixture(t)
	f.alertmanager(amBody("old", amAlert{"f1", labels(), time.Hour, 0}))
	f.alertmanager(amBody("long", amAlert{"f2", labels(), time.Hour, firing}))
	f.signed("1", integration.Signal{Type: integration.IncidentSignal, Fingerprint: "i", State: integration.Resolved})
	f.pass(KeepEnded + time.Hour)
	f.started = time.Now()
	f.maintained()
	assert.Equal(t, "f2", f.one().Signals[0].Fingerprint, "what fires is kept")
	_, total, err := f.Incidents(t.Context(), visible.Everything(), Filter{Limit: 1})
	require.NoError(t, err)
	assert.Zero(t, total)
	require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error {
		var n int
		err := rows.Scan(&n)
		assert.Zero(t, n)
		return err
	}, "SELECT count(*) FROM alert_deliveries"))
}

func TestList(t *testing.T) {
	f := newFixture(t)
	f.exec("INSERT INTO clusters (name) VALUES ('east'), ('west')")
	for i, cluster := range []string{"east", "west", ""} {
		l := labels()
		if cluster != "" {
			l["cluster"] = cluster
		}
		f.alertmanager(amBody(fmt.Sprint("g", i), amAlert{fmt.Sprint("f", i), l, time.Duration(i+1) * time.Hour, firing}))
	}
	names := func(scope visible.Scope, filter Filter) (out []string) {
		t.Helper()
		filter.Limit = 10
		list, _, err := f.List(context.Background(), scope, filter)
		require.NoError(t, err)
		for _, a := range list {
			out = append(out, a.Cluster)
		}
		return out
	}
	all := visible.Everything()
	assert.Equal(t, []string{"east", "west", ""}, names(all, Filter{}))
	assert.Equal(t, []string{"west"}, names(visible.Exactly([]string{"west"}), Filter{}))
	assert.Empty(t, names(visible.Exactly(nil), Filter{}))
	assert.Equal(t, []string{"west"}, names(all.Narrow([]string{"west"}, nil), Filter{}))
	assert.Empty(t, names(all, Filter{Kind: "Deployment"}))
	assert.Empty(t, names(all, Filter{States: []string{"lost"}}))
	before := time.Now().Add(-90 * time.Minute)
	assert.Equal(t, []string{"west", ""}, names(all, Filter{Before: &before}))
	assert.Len(t, names(all, Filter{Since: &before}), 3)
	list := f.list()
	assert.Equal(t, []string{"west", ""}, names(all, Filter{After: &Position{Time: list[0].OpenedAt, ID: list[0].ID}}))

	_, err := f.Get(t.Context(), visible.Exactly([]string{"west"}), list[0].ID)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = f.Get(t.Context(), visible.Exactly([]string{"west"}), list[2].ID)
	require.ErrorIs(t, err, ErrNotFound)
}
