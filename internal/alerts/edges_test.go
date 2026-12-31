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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/visible"
)

func (f *fixture) seen(id string, scope visible.Scope) []string {
	f.t.Helper()
	d, err := f.Get(f.t.Context(), scope, id)
	require.NoError(f.t, err)
	got := make([]string, 0, len(d.Signals))
	for _, s := range d.Signals {
		got = append(got, s.Fingerprint)
	}
	assert.Equal(f.t, len(got), d.SignalCount)
	return got
}

// What stored signals are about is found with the settings, and without them it isn't known.
func TestReceiverTurnedOff(t *testing.T) {
	db := databasetest.New(t)
	f := fixtureFor(t, db)
	about := func(cluster string) map[string]string {
		return labels("cluster", cluster, "namespace", "shop", "deployment", "web")
	}
	east := amAlert{"east", about("east"), time.Hour, firing}
	f.alertmanager(amBody("g", east, amAlert{"west", about("west"), time.Hour, firing}))
	f.alertmanager(amBody("g", east, amAlert{"west", about("west"), time.Hour, 0}))
	id := f.one().ID
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.placed()
	scopes := []visible.Scope{
		visible.Exactly([]string{"east"}), access.In(access.Place{Clusters: []string{"east"}, Namespaces: []string{"shop"}}),
	}
	for _, scope := range scopes {
		assert.Equal(t, []string{"east"}, f.seen(id, scope))
	}
	f = fixtureFor(t, db, "SARTOR_ALERTMANAGER_TOKEN", "", "SARTOR_ALERTMANAGER_TOKEN_PREVIOUS", "")
	for _, scope := range scopes {
		assert.Empty(t, f.seen(id, scope))
	}
	assert.Len(t, f.seen(id, visible.Everything()), 2)
}

// The name of a cluster can look like a credential, and so can that of its label.
func TestClusterLooksLikeSecret(t *testing.T) {
	for _, c := range [][2]string{{"cluster_token", "east"}, {"cluster", "glpat-prod"}, {"cluster", "glpat-invented0123456789"}} {
		db := databasetest.New(t)
		f := fixtureFor(t, db, "SARTOR_ALERTMANAGER_CLUSTER_LABEL", c[0])
		f.alertmanager(amBody("g", amAlert{"f", labels(c[0], c[1], "api_token", "invented-value"), time.Hour, firing}))
		f.exec("INSERT INTO clusters (name) VALUES ($1)", c[1])
		f.placed()
		a := f.one()
		assert.Equal(t, c[1], a.Cluster, "%s: it is found later", c)
		assert.Equal(t, c[1], a.Signals[0].Labels[c[0]])
		assert.Equal(t, redacted, a.Signals[0].Labels["api_token"])
		if a.Cluster != "" {
			assert.Equal(t, []string{"f"}, f.seen(a.ID, visible.Exactly([]string{c[1]})), "%s", c)
		}
	}
}

func TestLink(t *testing.T) {
	for address, want := range map[string]string{
		"https://user:12/hunter2@vm/path":                 "",
		"https://user:12/hunter2@vm/path?a=b#c":           "",
		"https://me:hunter2@example.com/a":                "https://example.com/a",
		"https://example.com/graph?g0.expr=up&token=abcd": "https://example.com/graph",
		"https://example.com/graph":                       "https://example.com/graph",
		"https://user:12#34hunter2@vm/x":                  "",
		"https://user:12?34hunter2@vm/x":                  "",
		"https://user:12?34=hunter2@vm/x":                 "",
		"https://me:p@12?34hunter2@vm/x":                  "",
		"https://example.com/a%40b":                       "",
	} {
		assert.Equal(t, want, link(address), address)
	}
}

// fired counts how often the Watchdog was missed.
func (f *fixture) fired() (n int) {
	for _, e := range f.events() {
		if e == "alert.fired" {
			n++
		}
	}
	return n
}

// The first interval can be a short one, because something else in its group changed.
func TestWatchdog_LearnsLongerInterval(t *testing.T) {
	for name, between := range map[string]time.Duration{"always": 0, "with a change in between": 5 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			body := amBody("w", amAlert{"dog", labels("alertname", watchdog), 100 * time.Hour, firing})
			f.alertmanager(body)
			f.pass(5 * time.Minute)
			f.alertmanager(body)
			for range 8 {
				for range 8 {
					f.pass(30 * time.Minute)
					f.maintained()
				}
				f.alertmanager(body)
				if between > 0 {
					f.pass(between)
					f.alertmanager(body)
				}
			}
			assert.LessOrEqual(t, f.fired(), 2)
			assert.Equal(t, "resolved", f.list()[0].State)
			f.pass(9 * time.Hour)
			f.maintained()
			assert.Equal(t, "firing", f.list()[0].State, "it is still missed")
		})
	}
}

// One time that it was away isn't its interval.
func TestWatchdog_OneOutage(t *testing.T) {
	f := newFixture(t)
	body := amBody("w", amAlert{"dog", labels("alertname", watchdog), 1000 * time.Hour, firing})
	send := func() {
		for range 3 {
			f.alertmanager(body)
			f.pass(20 * time.Minute)
		}
		f.alertmanager(body)
	}
	for range 2 {
		send()
		f.pass(10 * time.Hour)
		f.maintained()
		assert.Equal(t, "firing", f.list()[0].State)
		send()
		assert.Equal(t, "resolved", f.list()[0].State)
		f.pass(41 * time.Minute)
		f.maintained()
		assert.Equal(t, "firing", f.list()[0].State, "it is missed as soon as before")
		f.alertmanager(body)
		f.pass(100 * time.Hour)
	}
}

func TestWatchdog_Late(t *testing.T) {
	f := newFixture(t)
	about := labels("alertname", watchdog)
	f.alertmanager(amBody("w", amAlert{"dog", about, time.Hour, firing}))
	f.alertmanager(amBody("w", amAlert{"dog", about, 5 * time.Hour, 2 * time.Hour}))
	assert.Empty(t, f.list(), "that was the end of the time before")

	f.alertmanager(amBody("w", amAlert{"dog", about, time.Hour, 0}))
	assert.Equal(t, "firing", f.one().State)
	f.alertmanager(amBody("w", amAlert{"dog", about, 59 * time.Minute, firing}))
	assert.Equal(t, "firing", f.one().State, "that was on its way since before the end")
	f.pass(2 * time.Minute)
	f.alertmanager(amBody("w", amAlert{"dog", about, 0, firing}))
	assert.Equal(t, "resolved", f.one().State)
}

func TestWatchdog_LimitedKey(t *testing.T) {
	db := databasetest.New(t)
	f := fixtureFor(t, db)
	f.exec("INSERT INTO clusters (name) VALUES ('east')")
	f.alertmanager(amBody("w", amAlert{"dog", labels("alertname", watchdog, "cluster", "east"), time.Hour, firing}))
	f.pass(lostAfter + time.Hour)
	f.maintained()
	id := f.one().ID
	assert.Len(t, f.seen(id, visible.Exactly([]string{"east"})), 1)
	_, err := f.Get(t.Context(), visible.Exactly([]string{"west"}), id)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestMatch_ManyCandidates(t *testing.T) {
	f := newFixture(t)
	f.agent("east", true)
	owner := &targetkind.Ref{Name: "mq"}
	owner.Group, owner.Kind = "rabbitmq.com", "RabbitmqCluster"
	f.object("rabbitmq.com", "v1beta1", "RabbitmqCluster", "shop", "mq", nil, nil)
	spec := map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "app"}}}}}
	for i := range maxCandidates {
		f.object(groupApps, "v1", kindStatefulSet, "shop", fmt.Sprintf("mq-%03d", i), owner, spec)
	}
	about := labels("cluster", "east", "namespace", "shop", "container", "app")
	f.alertmanager(amBody("g", amAlert{"f", about, time.Hour, firing}))
	assert.Equal(t, "mq", f.one().Name, "all are of the same one")
	f.object(groupApps, "v1", kindStatefulSet, "shop", "zz-other", nil, spec)
	f.alertmanager(amBody("g2", amAlert{"f2", about, time.Hour, firing}))
	for _, a := range f.list() {
		if d := f.detail(a.ID); d.Signals[0].Fingerprint == "f2" {
			assert.Empty(t, d.Name)
			assert.Equal(t, "More than 100 workloads match the labels: namespace=shop, container=app", d.Unmatched)
		}
	}
}

func (f *fixture) changeID(from, to string) {
	f.t.Helper()
	var key []byte
	require.NoError(f.t, f.db.Query(f.t.Context(), func(rows pgx.Rows) error { return rows.Scan(&key) }, "SELECT group_key FROM alerts WHERE id = $1", from))
	f.exec("UPDATE alerts SET group_key = sha256('x') WHERE id = $1", from)
	f.exec(`INSERT INTO alerts (id, receiver, group_key, cluster_id, unmatched, state, severity, title, opened_at, last_seen_at)
		SELECT $2, receiver, $3, cluster_id, unmatched, state, severity, title, opened_at, last_seen_at FROM alerts WHERE id = $1`, from, to, key)
	f.exec("UPDATE alert_signals SET alert_id = $2 WHERE alert_id = $1", from, to)
	f.exec("DELETE FROM alerts WHERE id = $1", from)
}

// One alert takes the place that another one leaves.
func TestMatch_KnownLater_InTurn(t *testing.T) {
	for _, ids := range [][2]string{{"alt_1", "alt_2"}, {"alt_2", "alt_1"}} {
		f := newFixture(t)
		about := func(name string) map[string]string {
			return labels("cluster", "east", "namespace", "shop", "deployment", name)
		}
		f.alertmanager(amBody("g", amAlert{"gone", about("gone"), time.Hour, firing}))
		f.changeID(f.one().ID, ids[0])
		f.agent("east", false)
		f.alertmanager(amBody("g", amAlert{"web", about("web"), time.Hour, firing}))
		for _, a := range f.list() {
			if a.ID != ids[0] {
				f.changeID(a.ID, ids[1])
			}
		}
		f.exec("UPDATE agents SET snapshot_at = now()")
		f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
		f.placed()
		assert.Equal(t, "web", f.detail(ids[1]).Name)
		f.alertmanager(amBody("g", amAlert{"another", about("another"), time.Hour, firing}))
		require.Len(t, f.list(), 2)
		assert.Equal(t, 2, f.detail(ids[0]).SignalCount, "what isn't known is still in one alert")
	}
}

// The ids of alerts are random, and what becomes of them may not depend on that.
func TestMatch_KnownLater_AnyOrder(t *testing.T) {
	about := func(pairs ...string) map[string]string { return labels(append(pairs, "namespace", "shop")...) }
	for _, first := range []string{"a", "b"} {
		t.Run(first, func(t *testing.T) {
			f := newFixture(t)
			b := []amAlert{
				{"namespace", about("cluster", "east"), time.Hour, firing},
				{"api1", about("cluster", "west", "deployment", "api"), time.Hour, firing}, {"api2", about("cluster", "west", "deployment", "api"), time.Hour, firing},
			}
			f.alertmanager(amBody("g", b...))
			rename := map[string]string{"a": "alt_2", "b": "alt_1"}
			if first == "a" {
				rename = map[string]string{"a": "alt_1", "b": "alt_2"}
			}
			old := f.one().ID
			f.changeID(old, rename["b"])

			f.agent("east", false)
			f.alertmanager(amBody("g", amAlert{"web", about("cluster", "east", "deployment", "web"), time.Hour, firing}))
			for _, a := range f.list() {
				if a.ID != rename["b"] {
					f.changeID(a.ID, rename["a"])
				}
			}
			f.exec("UPDATE agents SET snapshot_at = now()")
			f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
			f.exec("INSERT INTO clusters (name) VALUES ('west')")
			f.exec("INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'api', '' FROM clusters WHERE name = 'west'")
			f.placed()

			got := map[string][]string{}
			for _, a := range f.list() {
				assert.Equal(t, "firing", a.State)
				got[a.Name] = f.seen(a.ID, visible.Everything())
			}
			assert.Equal(t, map[string][]string{"web": {"web"}, "api": {"api1", "api2"}, "": {"namespace"}}, got)
			assert.Equal(t, "web", f.detail(rename["a"]).Name)
			assert.Equal(t, "api", f.detail(rename["b"]).Name)
			assert.NotContains(t, f.events(), "alert.resolved")
		})
	}
}

// A cluster without an agent has the workloads with a history.
func TestMatch_HistoryLater(t *testing.T) {
	f := newFixture(t)
	f.exec("INSERT INTO clusters (name) VALUES ('east')")
	f.alertmanager(amBody("g", amAlert{"f", labels("cluster", "east", "namespace", "shop", "deployment", "web"), time.Hour, firing}))
	f.placed()
	assert.Empty(t, f.one().Name)
	before := f.placedWith
	f.placed()
	assert.Equal(t, before, f.placedWith)
	f.exec("INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters")
	f.placed()
	assert.Equal(t, "web", f.one().Name)
	before = f.placedWith
	f.exec("INSERT INTO recommendation_points (workload_id, day, analyzed_at) SELECT id, now(), now() FROM workloads")
	f.placed()
	assert.Equal(t, before, f.placedWith, "more history is no reason to look again")
}

func TestReopen_TooMany(t *testing.T) {
	f := newFixture(t)
	about := labels("alertname", "A")
	f.alertmanager(amBody("g", amAlert{"f", about, time.Hour, firing}))
	f.alertmanager(amBody("g", amAlert{"f", about, time.Hour, time.Minute}))
	id := f.one().ID
	f.exec(`INSERT INTO alerts (id, receiver, group_key, state, severity, title, opened_at, last_seen_at)
		SELECT 'other' || i, 'alertmanager', sha256(i::text::bytea), 'firing', 'info', 'x', now(), now() FROM generate_series(1, $1) i`, maxOpen)
	f.alertmanager(amBody("g", amAlert{"f", about, 0, firing}))
	assert.Equal(t, "resolved", f.detail(id).State)
	assert.Contains(t, f.log.String(), `"leftOut"=1`)

	f.exec("DELETE FROM alerts WHERE id = 'other1'")
	f.alertmanager(amBody("g", amAlert{"f", about, 0, firing}, amAlert{"f2", about, 0, firing}))
	d := f.detail(id)
	assert.Equal(t, []any{"firing", int32(2), 2}, []any{d.State, d.Generation, d.SignalCount}, "there is room again")
	f.alertmanager(amBody("g", amAlert{"f", about, 0, firing}, amAlert{"f3", about, 0, firing}))
	assert.Equal(t, 3, f.detail(id).SignalCount, "those that fire go on")
}

// The labels of the Watchdog are other ones now, and nothing says that of the old one.
func TestWatchdog_Relabelled(t *testing.T) {
	for name, ended := range map[string]bool{"without a word": false, "with an end": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			before := amAlert{"before", labels("alertname", watchdog), 1000 * time.Hour, firing}
			after := amBody("w", amAlert{"after", labels("alertname", watchdog, "cluster", "x"), 1000 * time.Hour, firing})
			for range 3 {
				f.alertmanager(amBody("w", before))
				f.pass(15 * time.Minute)
			}
			if ended {
				before.ended = 0
				f.alertmanager(amBody("w", before))
			}
			for i := range 9 * 12 {
				f.alertmanager(after)
				f.maintained()
				if i == 6*12 {
					assert.Equal(t, "firing", f.one().State, "for a week somebody can notice")
				}
				f.pass(2 * time.Hour)
			}
			assert.Equal(t, "lost", f.one().State)
			assert.Equal(t, []string{"alert.fired", "alert.resolved"}, f.events())
			f.pass(2 * 24 * time.Hour)
			f.maintained()
			assert.Equal(t, 2, f.fired(), "the new one is missed as well")
		})
	}
}

// Without the receiver nobody can miss anything.
func TestWatchdog_ReceiverTurnedOff(t *testing.T) {
	db := databasetest.New(t)
	f := fixtureFor(t, db)
	f.alertmanager(amBody("w", amAlert{"dog", labels("alertname", watchdog), time.Hour, firing}))
	f = fixtureFor(t, db, "SARTOR_ALERTMANAGER_TOKEN", "", "SARTOR_ALERTMANAGER_TOKEN_PREVIOUS", "")
	f.pass(longestInterval)
	f.maintained()
	count := func() (n int) {
		require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, "SELECT count(*) FROM alert_deliveries WHERE starts_with(delivery_id, $1)", heartbeatPrefix))
		return n
	}
	assert.Equal(t, 1, count())
	f.pass(2 * 24 * time.Hour)
	f.maintained()
	assert.Zero(t, count())
	assert.Empty(t, f.list())
}

func TestWatchdog_TooMany(t *testing.T) {
	f := newFixture(t)
	many := func(from int, ended time.Duration) string {
		all := make([]amAlert, 0, maxHeartbeats)
		for i := range maxHeartbeats {
			name := fmt.Sprint("dog", from+i)
			all = append(all, amAlert{name, labels("alertname", watchdog, "n", name), time.Hour, ended})
		}
		return amBody("w", all...)
	}
	f.alertmanager(many(0, firing))
	assert.Empty(t, f.log.String())
	f.alertmanager(many(0, 0))
	assert.Len(t, f.list(), maxHeartbeats)
	for _, ended := range []time.Duration{firing, 0} {
		f.alertmanager(many(maxHeartbeats, ended))
		assert.Len(t, f.list(), maxHeartbeats)
	}
	assert.Contains(t, f.log.String(), fmt.Sprintf(`"leftOut"=%d`, maxHeartbeats))
	f.pass(time.Minute)
	f.alertmanager(many(0, firing))
	for _, a := range f.list() {
		assert.Equal(t, "resolved", a.State, "those that are known go on")
	}
}

// Alertmanager can say that an alert is over and fires again after some seconds, both
// with the same beginning.
func TestFiresAgainSoon(t *testing.T) {
	for _, name := range []string{"A", watchdog} {
		f := newFixture(t)
		about := labels("alertname", name)
		again := func(ended time.Duration) string {
			return amBody("g", amAlert{"x", about, 15 * time.Minute, ended})
		}
		f.alertmanager(again(firing))
		f.pass(5 * time.Minute)
		f.alertmanager(again(5 * time.Second))
		over := f.one().State
		f.alertmanager(again(firing))
		assert.Equal(t, over, f.one().State, "%s: it can have been on its way", name)
		f.pass(lateFor)
		f.alertmanager(again(firing))
		assert.NotEqual(t, over, f.one().State, name)
	}
}

// How long nothing came once says little about alerts long after that.
func TestLost_AfterOutage(t *testing.T) {
	f := newFixture(t)
	body := func(name string, ended time.Duration) string {
		return amBody(name, amAlert{name, labels("alertname", name), 1000 * time.Hour, ended})
	}
	f.alertmanager(body("a", firing))
	f.pass(6 * 24 * time.Hour)
	f.alertmanager(body("a", firing))
	f.alertmanager(body("a", 0))
	f.pass(24 * time.Hour)
	f.alertmanager(body("b", firing))
	f.pass(5 * 24 * time.Hour)
	f.maintained()
	assert.Equal(t, "firing", f.signal(am, "b").State)
	f.pass(2 * 24 * time.Hour)
	f.maintained()
	assert.Equal(t, "lost", f.signal(am, "b").State)
}

// Alertmanager says how many alerts it left out, but not which.
func TestTruncated(t *testing.T) {
	f := newFixture(t)
	body := func(n string) string {
		return strings.Replace(amBody("g", amAlert{"a", labels(), time.Hour, firing}), `"version"`, `"truncatedAlerts":`+n+`,"version"`, 1)
	}
	f.alertmanager(body("0"))
	f.alertmanager(body(`"many"`))
	assert.Empty(t, f.log.String())
	f.alertmanager(body("7"))
	f.alertmanager(body("8"))
	assert.Equal(t, 1, strings.Count(f.log.String(), "max_alerts"))
	assert.Contains(t, f.log.String(), `"leftOut"=7`)
	assert.Len(t, f.list(), 1)
}
