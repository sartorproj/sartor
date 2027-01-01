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
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/visible"
)

// hook adds a webhook that gets the alerts of these clusters, or of all without any.
func (f *fixture) hook(name string, clusters ...string) {
	f.t.Helper()
	f.exec(`INSERT INTO webhooks (name, endpoint, encrypted_url, encrypted_secret, actions, clusters, enabled, created_by)
		VALUES ($1, 'x', '', '', '{alert.*}', $2, true, '{}')`, name, clusters)
}

// sent returns what the webhook gets about alerts, oldest first.
func (f *fixture) sent(name string) (list []string) {
	f.t.Helper()
	require.NoError(f.t, f.db.Query(f.t.Context(), func(rows pgx.Rows) error {
		var s string
		err := rows.Scan(&s)
		list = append(list, s)
		return err
	}, `SELECT concat_ws(' ', e.action, nullif(e.cluster, ''), e.details->>'state', e.details->>'title') FROM webhook_deliveries d
		JOIN webhooks w ON w.id = d.webhook_id JOIN audit_events e ON e.id = d.event_id WHERE w.name = $1 ORDER BY d.id`, name))
	return list
}

// shown returns all that a key can read in the list of alerts and in their details.
func (f *fixture) shown(scope visible.Scope) string {
	f.t.Helper()
	list, _, err := f.List(f.t.Context(), scope, Filter{Limit: 100})
	require.NoError(f.t, err)
	out := fmt.Sprint(list)
	for _, a := range list {
		d, err := f.Get(f.t.Context(), scope, a.ID)
		require.NoError(f.t, err)
		out += fmt.Sprint(*d)
	}
	return out
}

var (
	shopOnly = access.In(access.Place{Clusters: []string{"east"}, Namespaces: []string{"shop"}})
	eastOnly = visible.Exactly([]string{"east"})
)

func aboutWeb() map[string]string {
	return labels("cluster", "east", "namespace", "shop", "deployment", "web")
}

// What fires again belongs to an alert about the same, also when no workload is known.
func TestPlace_FiresAgainWithoutWorkload(t *testing.T) {
	for name, other := range map[string]map[string]string{
		"namespace":       labels("cluster", "east", "namespace", "bank", "severity", "critical"),
		"unknown cluster": labels("cluster", "west", "namespace", "bank", "deployment", "vault", "severity", "critical"),
	} {
		for _, webEnds := range []bool{false, true} {
			t.Run(fmt.Sprint(name, ", web ended: ", webEnds), func(t *testing.T) {
				f := newFixture(t)
				web := amAlert{"web", aboutWeb(), 3 * time.Hour, firing}
				f.alertmanager(amBody("g", web, amAlert{"foreign", other, 3 * time.Hour, firing}))
				id := f.one().ID
				f.alertmanager(amBody("g", web, amAlert{"foreign", other, 3 * time.Hour, 10 * time.Minute}))
				f.agent("east", true)
				f.hook("east", "east")
				f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
				f.placed()
				if webEnds {
					web.ended = 6 * time.Minute
					f.alertmanager(amBody("g", web))
				}
				f.alertmanager(amBody("g", amAlert{"foreign", other, 5 * time.Minute, firing}))

				assert.Len(t, f.list(), 2)
				a := f.detail(id)
				assert.Equal(t, map[bool]string{false: "firing", true: "resolved"}[webEnds], a.State)
				assert.Equal(t, []string{"web", "warning", "Something is wrong with web"}, []string{a.Name, a.Severity, a.Title})
				assert.NotContains(t, f.shown(shopOnly), "foreign")
				if name == "unknown cluster" {
					assert.NotContains(t, f.shown(eastOnly), "foreign")
					assert.NotContains(t, fmt.Sprint(f.sent("east")), "foreign")
				}
			})
		}
	}
}

// An alert only gets a workload when there is room for what is about another one.
func TestPlace_NoRoomForOthers(t *testing.T) {
	f := newFixture(t)
	other := labels("cluster", "east", "namespace", "bank", "deployment", "vault", "severity", "critical")
	send := func() {
		f.alertmanager(amBody("g", amAlert{"web", aboutWeb(), time.Hour, firing}, amAlert{"web2", aboutWeb(), time.Hour, firing}, amAlert{"foreign", other, time.Hour, firing}))
	}
	send()
	id := f.one().ID
	f.exec(`INSERT INTO alerts (id, receiver, group_key, state, severity, title, unmatched, opened_at, last_seen_at)
		SELECT 'other' || i, 'alertmanager', sha256(i::text::bytea), 'firing', 'info', 'x', $1, now(), now() FROM generate_series(2, $2) i`, unmatchedWatchdog, maxOpen)
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.object(groupApps, "v1", kindDeployment, "bank", "vault", nil, nil)
	f.placed()
	assert.Equal(t, []any{"firing", "", 3}, []any{f.detail(id).State, f.detail(id).Name, f.detail(id).SignalCount})
	assert.NotContains(t, f.shown(shopOnly), "foreign")

	f.exec("DELETE FROM alerts WHERE id = 'other2'")
	f.pass(2 * time.Minute)
	send()
	assert.Equal(t, []any{"firing", "web", 2}, []any{f.detail(id).State, f.detail(id).Name, f.detail(id).SignalCount})
	assert.NotContains(t, f.shown(shopOnly), "foreign")
}

// An alert that ended stays as it is when it can't fire again.
func TestPlace_NoRoomToFireAgain(t *testing.T) {
	f := newFixture(t)
	other := labels("cluster", "east", "namespace", "bank", "severity", "critical")
	f.alertmanager(amBody("g", amAlert{"web", aboutWeb(), time.Hour, firing}, amAlert{"foreign", other, time.Hour, firing}))
	id := f.one().ID
	f.alertmanager(amBody("g", amAlert{"web", aboutWeb(), time.Hour, 5 * time.Minute}, amAlert{"foreign", other, time.Hour, 5 * time.Minute}))
	f.exec(`INSERT INTO alerts (id, receiver, group_key, state, severity, title, opened_at, last_seen_at)
		SELECT 'other' || i, 'alertmanager', sha256(i::text::bytea), 'firing', 'info', 'x', now(), now() FROM generate_series(1, $1) i`, maxOpen)
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.alertmanager(amBody("g", amAlert{"web", aboutWeb(), time.Minute, firing}))
	assert.Equal(t, []string{"resolved", ""}, []string{f.detail(id).State, f.detail(id).Name})
	assert.NotContains(t, f.shown(shopOnly), "foreign")
}

// Some services can change the labels of an alert while it fires.
func TestPlace_LabelsChange(t *testing.T) {
	for name, c := range map[string]struct {
		cluster  string
		labels   map[string]string
		workload string
	}{
		"other workload":               {"east", labels("namespace", "bank", "deployment", "vault"), "vault"},
		"other namespace, no workload": {"east", labels("namespace", "bank"), ""},
		"other cluster":                {"west", labels("namespace", "shop", "deployment", "web"), ""},
		"nothing about it":             {"east", labels(), "web"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.agent("east", true)
			f.exec("INSERT INTO clusters (name) VALUES ('west')")
			f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
			f.object(groupApps, "v1", kindDeployment, "bank", "vault", nil, nil)
			s := integration.Signal{
				Type: integration.AlertSignal, Fingerprint: "x", GroupKey: "g", State: integration.Firing, Title: "before", Cluster: "east", Labels: aboutWeb(),
			}
			f.signed("1", s)
			require.Equal(t, "web", f.one().Name)
			s.Cluster, s.Labels, s.Title = c.cluster, c.labels, "after"
			f.signed("2", s)
			a := f.one()
			assert.Equal(t, []string{"firing", c.cluster, c.workload}, []string{a.State, a.Cluster, a.Name})
			assert.Equal(t, c.workload == "web", f.shown(shopOnly) != "[]")
		})
	}
}

// A signal that is about something else now is left out when there is no room for it. The
// alert says what it is about, so it can't stay there.
func TestPlace_LabelsChange_NoRoom(t *testing.T) {
	f := newFixture(t)
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	web := amAlert{"web", aboutWeb(), time.Hour, firing}
	f.alertmanager(amBody("g", web, amAlert{"moves", aboutWeb(), time.Hour, firing}))
	id := f.one().ID
	f.exec(`INSERT INTO alerts (id, receiver, group_key, state, severity, title, opened_at, last_seen_at)
		SELECT 'other' || i, 'alertmanager', sha256(i::text::bytea), 'firing', 'info', 'x', now(), now() FROM generate_series(2, $1) i`, maxOpen)
	foreign := labels("cluster", "east", "namespace", "bank", "deployment", "vault", "severity", "critical")
	f.alertmanager(amBody("g", web, amAlert{"moves", foreign, time.Hour, firing}, amAlert{"web2", aboutWeb(), time.Hour, firing}))
	a := f.detail(id)
	assert.Equal(t, []any{"firing", "web", "warning", 3}, []any{a.State, a.Name, a.Severity, a.SignalCount})
	assert.NotContains(t, f.shown(shopOnly), "vault")
	assert.Contains(t, f.log.String(), `"leftOut"=1`)
}

// The setting named another cluster that is there too.
func TestPlace_CorrectedCluster(t *testing.T) {
	for name, again := range map[string]func(*fixture, string){
		"sent again": func(f *fixture, body string) { f.pass(4 * time.Hour); f.alertmanager(body) },
		"by the job": func(f *fixture, _ string) { f.placed() },
	} {
		t.Run(name, func(t *testing.T) {
			db := databasetest.New(t)
			f := fixtureFor(t, db, "SARTOR_ALERTMANAGER_CLUSTER", "east")
			f.exec("INSERT INTO clusters (name) VALUES ('east'), ('west')")
			f.exec("INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters")
			for _, cluster := range []string{"east", "west"} {
				f.hook(cluster, cluster)
			}
			own := amAlert{"own", labels("namespace", "shop", "deployment", "web"), time.Hour, firing}
			named := amAlert{"named", aboutWeb(), time.Hour, firing}
			f.alertmanager(amBody("g", own))
			f.alertmanager(amBody("h", named, own))
			f.alertmanager(amBody("h", named))
			f = fixtureFor(t, db, "SARTOR_ALERTMANAGER_CLUSTER", "west")
			again(f, amBody("g", own))
			got := map[string]string{}
			for _, a := range f.list() {
				got[a.Cluster+" "+a.State] = f.detail(a.ID).Signals[0].Fingerprint
			}
			assert.Equal(t, map[string]string{"west firing": "own", "east firing": "named"}, got)
			assert.NotContains(t, f.shown(eastOnly), "with own")
			assert.Equal(t, []string{"alert.fired west firing Something is wrong with own"}, f.sent("west"))
			assert.Equal(t, []string{
				"alert.fired east firing Something is wrong with own", "alert.fired east firing Something is wrong with named",
				"alert.resolved east lost Something is wrong with own",
			}, f.sent("east"))
			f.placed()
			assert.Len(t, f.sent("west"), 1)
		})
	}
}

// Webhooks for a cluster get the beginning when it is known that an alert is from there.
func TestPlace_EventWithCluster(t *testing.T) {
	db := databasetest.New(t)
	f := fixtureFor(t, db)
	f.hook("east", "east")
	f.hook("all")
	web := amAlert{"web", aboutWeb(), time.Hour, firing}
	f.alertmanager(amBody("g", web))
	assert.Empty(t, f.sent("east"))
	f.agent("east", false)
	f.placed()
	const fired = "alert.fired east firing Something is wrong with web"
	assert.Equal(t, []string{fired}, f.sent("east"))
	f.exec("UPDATE agents SET snapshot_at = now()")
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.placed()
	assert.Equal(t, []string{fired}, f.sent("east"), "the workload is no news")
	web.ended = 0
	f.alertmanager(amBody("g", web))
	const resolved = "alert.resolved east resolved Something is wrong with web"
	assert.Equal(t, []string{fired, resolved}, f.sent("east"))
	assert.Equal(t, []string{"alert.fired firing Something is wrong with web", fired, resolved}, f.sent("all"))
}

// One of several signals names the cluster now, and the others end with the same delivery.
func TestPlace_EndsWithTheDelivery(t *testing.T) {
	f := newFixture(t)
	f.hook("east", "east")
	f.alertmanager(amBody("g", amAlert{"a", aboutWeb(), time.Hour, firing}, amAlert{"b", aboutWeb(), time.Hour, firing}))
	f.agent("east", false)
	f.alertmanager(amBody("g", amAlert{"a", aboutWeb(), time.Hour, firing}, amAlert{"b", aboutWeb(), time.Hour, 0}))
	f.alertmanager(amBody("g", amAlert{"a", aboutWeb(), time.Hour, 0}))
	assert.Equal(t, []string{"alert.fired east firing Something is wrong with a", "alert.resolved east resolved Something is wrong with a"}, f.sent("east"))
}

// A fix is for those who may see its workload, and is never sent for another one.
func TestPlace_FixStaysBehind(t *testing.T) {
	for name, c := range map[string]struct {
		cluster string
		labels  map[string]string
		kept    bool
	}{
		"the same":       {"east", aboutWeb(), true},
		"other workload": {"east", labels("namespace", "bank", "deployment", "vault"), false},
		"other cluster":  {"west", aboutWeb(), false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.agent("east", true)
			f.exec("INSERT INTO clusters (name) VALUES ('west')")
			f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
			f.object(groupApps, "v1", kindDeployment, "bank", "vault", nil, nil)
			s := integration.Signal{
				Type: integration.AlertSignal, Fingerprint: "x", GroupKey: "g", State: integration.Firing, Title: "x", Cluster: "east", Labels: aboutWeb(),
			}
			f.signed("1", s)
			id := f.one().ID
			f.exec("INSERT INTO alert_fixes (alert_id, version, state) VALUES ($1, '1', 'ready')", id)
			f.exec("INSERT INTO jobs (kind, key, cluster_id, version) SELECT $1, id, cluster_id, '1' FROM alerts", FixJob)
			s.Cluster, s.Labels = c.cluster, c.labels
			f.signed("2", s)
			require.Equal(t, id, f.one().ID)
			var fix, job bool
			require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&fix, &job) },
				"SELECT EXISTS (SELECT FROM alert_fixes), EXISTS (SELECT FROM jobs WHERE kind = $1)", FixJob))
			assert.Equal(t, []bool{c.kept, c.kept}, []bool{fix, job})
		})
	}
}

// TestPlace_MovesWhileSaved has alerts that move while their fixes are saved. A save has the job
// first, and still gets the alert and the fix.
func TestPlace_MovesWhileSaved(t *testing.T) {
	f := newFixture(t)
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.object(groupApps, "v1", kindDeployment, "bank", "vault", nil, nil)
	about := func(labels map[string]string) (list []integration.Signal) {
		for _, group := range []string{"g", "h"} {
			list = append(list, integration.Signal{
				Type: integration.AlertSignal, Fingerprint: group, GroupKey: group, State: integration.Firing, Title: "x", Cluster: "east", Labels: labels,
			})
		}
		return list
	}
	f.signed("1", about(aboutWeb())...)
	require.Len(t, f.list(), 2)
	f.exec("INSERT INTO alert_fixes (alert_id, version, state) SELECT id, '1', 'ready' FROM alerts")
	f.exec("INSERT INTO jobs (kind, key, cluster_id, version) SELECT $1, id, cluster_id, '1' FROM alerts", FixJob)

	moved := make(chan error, 1)
	require.NoError(t, f.db.InTx(t.Context(), func(tx pgx.Tx) error {
		lock := func(sql string, args ...any) {
			_, err := tx.Exec(t.Context(), sql, args...)
			require.NoError(t, err, sql)
		}
		lock("SELECT FROM jobs WHERE kind = $1 AND key = (SELECT min(id) FROM alerts) FOR UPDATE", FixJob)
		body, err := json.Marshal(integration.Delivery{ID: "2", Signals: about(labels("namespace", "bank", "deployment", "vault"))})
		require.NoError(t, err)
		go func() {
			moved <- f.send(signed, http.Header{"Signature": {fmt.Sprint("signed ", len(body))}}, string(body))
		}()
		require.Eventually(t, func() bool {
			waits := false
			err := f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&waits) },
				"SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')")
			return err == nil && waits
		}, 10*time.Second, 5*time.Millisecond, "the delivery doesn't wait")
		lock("SELECT FROM jobs WHERE kind = $1 ORDER BY key FOR UPDATE", FixJob)
		lock("SELECT FROM alerts FOR SHARE")
		lock("SELECT FROM alert_fixes FOR UPDATE")
		return nil
	}))
	require.NoError(t, <-moved)
	for _, a := range f.list() {
		assert.Equal(t, "vault", a.Name)
	}
	fixes := 0
	require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&fixes) },
		"SELECT (SELECT count(*) FROM alert_fixes) + (SELECT count(*) FROM jobs WHERE kind = $1)", FixJob))
	assert.Zero(t, fixes)
}
