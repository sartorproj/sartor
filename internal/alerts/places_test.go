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
	"slices"
	"strings"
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

// The logs are for those who may see the workload they are of.
func TestPlace_LogsOfAnotherWorkload(t *testing.T) {
	for name, c := range map[string]struct {
		cluster string
		labels  map[string]string
		kept    bool
	}{
		"the same":        {"east", aboutWeb(), true},
		"other workload":  {"east", labels("namespace", "bank", "deployment", "vault"), false},
		"other cluster":   {"west", aboutWeb(), false},
		"unknown cluster": {"north", aboutWeb(), false},
	} {
		t.Run(name, func(t *testing.T) {
			f := placesFixture(t)
			f.exec("INSERT INTO clusters (name) VALUES ('west')")
			f.object(groupApps, "v1", kindDeployment, "bank", "vault", nil, nil)
			s := aboutWebSignal("x")
			f.signed("1", s)
			id := f.one().ID
			f.exec(`INSERT INTO alert_logs (alert_id, pod, container, previous, generation, source, sealed, line_count, truncated, redacted, expires_at)
				VALUES ($1, '', '', false, 1, 'agent', '', 1, false, 0, now() + interval '1 day')`, id)
			f.exec("INSERT INTO jobs (kind, key, cluster_id, version) SELECT 'alert-logs', id, cluster_id, '1' FROM alerts")
			s.Cluster, s.Labels = c.cluster, c.labels
			f.signed("2", s)
			require.Equal(t, id, f.one().ID)
			var logs, reads bool
			require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&logs, &reads) },
				"SELECT EXISTS (SELECT FROM alert_logs), EXISTS (SELECT FROM jobs WHERE kind = 'alert-logs')"))
			assert.Equal(t, []bool{c.kept, c.kept}, []bool{logs, reads})
		})
	}
}

// Two alerts move, and the one with the smaller id needs the key that the other one leaves.
// Their jobs go in the order of the ids all the same, as those who add them expect.
func TestPlace_JobsInOrder(t *testing.T) {
	f := placesFixture(t)
	for _, name := range []string{"cart", "late"} {
		f.object(groupApps, "v1", kindDeployment, "shop", name, nil, nil)
	}
	about := func(id, name string) integration.Signal {
		s := aboutWebSignal(id)
		s.Labels = labels("namespace", "shop", "deployment", name)
		return s
	}
	f.signed("1", about("web", "web"), about("cart", "cart"))
	list := f.list()
	require.Len(t, list, 2)
	slices.SortFunc(list, func(a, b Alert) int { return strings.Compare(a.ID, b.ID) })
	first, second := list[0].Name, list[1].Name
	f.exec("INSERT INTO jobs (kind, key, cluster_id, version) SELECT 'alert-logs', id, cluster_id, '1' FROM alerts")

	sent := make(chan error, 1)
	require.NoError(t, f.db.InTx(t.Context(), func(tx pgx.Tx) error {
		lock := func(id string) {
			_, err := tx.Exec(t.Context(), "SELECT FROM jobs WHERE key = $1 FOR UPDATE", id)
			require.NoError(t, err)
		}
		lock(list[0].ID)
		body, err := json.Marshal(integration.Delivery{ID: "2", Signals: []integration.Signal{about(first, second), about(second, "late")}})
		require.NoError(t, err)
		go func() {
			sent <- f.send(signed, map[string][]string{"Signature": {fmt.Sprint("signed ", len(body))}}, string(body))
		}()
		require.Eventually(t, func() (waits bool) {
			require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&waits) },
				"SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')"))
			return waits
		}, 10*time.Second, 5*time.Millisecond)
		lock(list[1].ID)
		return nil
	}))
	require.NoError(t, <-sent)
	assert.Equal(t, second, f.detail(list[0].ID).Name)
	assert.Equal(t, "late", f.detail(list[1].ID).Name)
}

// The evidence is for those who may see the workload it is of. The router
// looks at the alert next, whatever it is about by then.
func TestPlace_EvidenceStaysBehind(t *testing.T) {
	for name, c := range map[string]struct {
		cluster string
		labels  map[string]string
		kept    bool
	}{
		"the same":           {"east", aboutWeb(), true},
		"other workload":     {"east", labels("namespace", "bank", "deployment", "vault"), false},
		"no workload there":  {"east", labels("namespace", "bank"), false},
		"other cluster":      {"west", aboutWeb(), false},
		"unknown cluster":    {"north", aboutWeb(), false},
		"less known than it": {"east", labels("namespace", "shop"), true},
	} {
		t.Run(name, func(t *testing.T) {
			f := placesFixture(t)
			f.exec("INSERT INTO clusters (name) VALUES ('west')")
			f.object(groupApps, "v1", kindDeployment, "bank", "vault", nil, nil)
			s, other := aboutWebSignal("x"), aboutWebSignal("y")
			other.GroupKey = "other"
			f.signed("1", s, other)
			for _, a := range f.list() {
				f.exec("INSERT INTO alert_watches (alert_id, seen, place, generation, started_at, wait_until) VALUES ($1, 'x', 'x', 1, now(), now())", a.ID)
				f.exec("INSERT INTO alert_evidence (alert_id, kind, generation, status, message) VALUES ($1, 'changes', 1, 'ready', ''), ($1, 'usage', 1, 'ready', '')", a.ID)
				f.exec("INSERT INTO jobs (kind, key, cluster_id, version) SELECT $2, id, cluster_id, '1' FROM alerts WHERE id = $1", a.ID, EvidenceJob)
			}
			s.Cluster, s.Labels = c.cluster, c.labels
			f.signed("2", s)
			require.Len(t, f.list(), 2)
			var evidence, collects, looks int
			require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&evidence, &collects, &looks) },
				`SELECT (SELECT count(*) FROM alert_evidence), (SELECT count(*) FROM jobs WHERE kind = $1),
					(SELECT count(*) FROM alert_watches WHERE place = '' AND due_at <= now())`, EvidenceJob))
			if c.kept {
				assert.Equal(t, []int{4, 2, 0}, []int{evidence, collects, looks})
			} else {
				assert.Equal(t, []int{2, 1, 1}, []int{evidence, collects, looks}, "only that of the other alert stays")
			}
		})
	}
}

func aboutWebSignal(id string) integration.Signal {
	return integration.Signal{
		Type: integration.AlertSignal, Fingerprint: id, GroupKey: "g", State: integration.Firing, Severity: integration.Warning,
		Title: "before", Description: "before", SourceURL: "https://before.example.com", Cluster: "east", Labels: aboutWeb(),
	}
}

// foreign returns the signal with another text and other labels.
func foreign(s integration.Signal, cluster string, l map[string]string) integration.Signal {
	s.Cluster, s.Labels, s.Severity = cluster, l, integration.Critical
	s.Title, s.Description, s.SourceURL = "foreign", "foreign", "https://foreign.example.com"
	return s
}

func placesFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.hook("east", "east")
	f.hook("all")
	return f
}

// What names a cluster that isn't known isn't about the one of its alert any more. Keys
// for that cluster would read about another one.
func TestPlace_ClusterChangesToUnknown(t *testing.T) {
	for _, alone := range []bool{true, false} {
		t.Run(fmt.Sprint("alone: ", alone), func(t *testing.T) {
			f := placesFixture(t)
			if alone {
				f.signed("1", aboutWebSignal("x"))
			} else {
				f.signed("1", aboutWebSignal("x"), aboutWebSignal("y"))
			}
			id := f.one().ID
			moves := foreign(aboutWebSignal("x"), "west", labels("namespace", "shop", "deployment", "web"))
			f.signed("2", moves)
			f.signed("3", moves)

			for _, scope := range []visible.Scope{shopOnly, eastOnly} {
				assert.NotContains(t, f.shown(scope), "foreign")
				assert.Equal(t, alone, f.shown(scope) == "[]")
			}
			assert.NotContains(t, fmt.Sprint(f.sent("east")), "foreign")
			moved := 0
			for _, a := range f.list() {
				if a.Cluster == "" {
					assert.Equal(t, []any{"firing", "", "foreign", 1, alone}, []any{a.State, a.Name, a.Title, a.SignalCount, a.ID == id})
					moved++
				}
			}
			assert.Equal(t, 1, moved)
			if alone {
				assert.Equal(t, []string{"alert.fired east firing before", "alert.resolved east lost before"}, f.sent("east"))
				assert.Equal(t, []string{"alert.fired east firing before", "alert.resolved east lost before", "alert.fired firing foreign"}, f.sent("all"))
			} else {
				a := f.detail(id)
				assert.Equal(t, []any{"firing", "web", "before", "warning", 1}, []any{a.State, a.Name, a.Title, a.Severity, a.SignalCount})
			}

			// It is from there again.
			f.signed("4", aboutWebSignal("x"))
			for _, a := range f.list() {
				if a.State == "firing" {
					assert.Equal(t, []string{"east", "web", "before"}, []string{a.Cluster, a.Name, a.Title})
				}
			}
		})
	}
}

// Without the cluster or the namespace, nothing says that an alert is about something else.
// It stays, but its new text may be about that.
func TestPlace_SaysLess(t *testing.T) {
	for name, c := range map[string]struct {
		cluster string
		labels  map[string]string
	}{
		"no cluster":                    {"", labels("namespace", "shop", "deployment", "web")},
		"no cluster, another namespace": {"", labels("namespace", "bank", "deployment", "vault")},
		"no namespace":                  {"east", labels("cluster", "east", "deployment", "web")},
		"nothing":                       {"", labels()},
	} {
		for _, alone := range []bool{true, false} {
			t.Run(fmt.Sprint(name, ", alone: ", alone), func(t *testing.T) {
				f := placesFixture(t)
				first := []integration.Signal{aboutWebSignal("x")}
				if !alone {
					first = append(first, aboutWebSignal("y"))
				}
				f.signed("1", first...)
				id := f.one().ID
				check := func(state string) {
					t.Helper()
					a := f.one()
					assert.Equal(t, []string{id, state, "east", "web"}, []string{a.ID, a.State, a.Cluster, a.Name})
					assert.Equal(t, []string{"before", "before", "https://before.example.com"}, []string{a.Title, a.Description, a.SourceURL})
					for _, scope := range []visible.Scope{shopOnly, eastOnly} {
						assert.Contains(t, f.shown(scope), "before")
						assert.NotContains(t, f.shown(scope), "foreign")
					}
				}
				less := foreign(aboutWebSignal("x"), c.cluster, c.labels)
				f.signed("2", less)
				check("firing")
				f.signed("3", less)
				check("firing")
				if !alone {
					f.signed("4", aboutWebSignal("y"))
					check("firing")
				}
				for _, hook := range []string{"east", "all"} {
					assert.Equal(t, []string{"alert.fired east firing before"}, f.sent(hook))
				}

				less.State = integration.Resolved
				last := []integration.Signal{less}
				if !alone {
					y := aboutWebSignal("y")
					y.State = integration.Resolved
					last = append(last, y)
				}
				f.signed("5", last...)
				check("resolved")
				for _, hook := range []string{"east", "all"} {
					assert.Equal(t, []string{"alert.fired east firing before", "alert.resolved east resolved before"}, f.sent(hook))
				}
			})
		}
	}
}

// A text that says again what it is about is used.
func TestPlace_SaysItAgain(t *testing.T) {
	f := placesFixture(t)
	f.signed("1", aboutWebSignal("x"))
	f.signed("2", foreign(aboutWebSignal("x"), "", labels()))
	again := aboutWebSignal("x")
	again.Title = "after"
	f.signed("3", again)
	assert.Equal(t, "after", f.one().Title)
	assert.Contains(t, f.shown(shopOnly), "after")
}

// An alert that goes to another cluster takes its new text with it, also without a namespace.
func TestPlace_MovesWithItsText(t *testing.T) {
	f := placesFixture(t)
	f.exec("INSERT INTO clusters (name) VALUES ('west')")
	f.signed("1", aboutWebSignal("x"))
	f.signed("2", foreign(aboutWebSignal("x"), "west", labels()))
	assert.Equal(t, []string{"west", "foreign"}, []string{f.one().Cluster, f.one().Title})
	assert.NotContains(t, f.shown(visible.Exactly([]string{"west"})), "before")
	assert.Equal(t, "[]", f.shown(eastOnly))
}

// The setting names a cluster now that Sartor doesn't have yet.
func TestPlace_CorrectedToUnknownCluster(t *testing.T) {
	for _, setting := range [][2]string{{"SARTOR_ALERTMANAGER_CLUSTER", "west"}, {"SARTOR_ALERTMANAGER_CLUSTER_LABEL", "site"}} {
		for _, again := range []bool{false, true} {
			t.Run(fmt.Sprint(setting[0], ", sent again: ", again), func(t *testing.T) {
				db := databasetest.New(t)
				f := fixtureFor(t, db, "SARTOR_ALERTMANAGER_CLUSTER", "east")
				f.agent("east", true)
				f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
				l := labels("namespace", "shop", "deployment", "web", "site", "west")
				f.alertmanager(amBody("g", amAlert{"x", l, time.Hour, firing}))
				id := f.one().ID
				require.Equal(t, "web", f.one().Name)

				f = fixtureFor(t, db, setting[0], setting[1])
				if again {
					f.pass(4 * time.Hour)
					f.alertmanager(amBody("g", amAlert{"x", l, 5 * time.Hour, firing}))
				} else {
					f.placed()
				}
				assert.Equal(t, []string{id, "firing", ""}, []string{f.one().ID, f.one().State, f.one().Cluster})
				assert.Equal(t, "[]", f.shown(shopOnly))
				f.exec("INSERT INTO clusters (name) VALUES ('west')")
				f.placed()
				assert.Equal(t, []string{id, "west"}, []string{f.one().ID, f.one().Cluster})
			})
		}
	}
}

// What is private has no cluster, which doesn't say that it is from another one. Nothing of
// its old text stays.
func TestPlace_PrivateStays(t *testing.T) {
	f := newFixture(t)
	f.agent("east", true)
	s := integration.Signal{Type: integration.AlertSignal, Fingerprint: "x", GroupKey: "g", State: integration.Firing, Title: "before", Cluster: "east", Labels: aboutWeb()}
	f.signed("1", s)
	f.signed("2", integration.Signal{Type: integration.AlertSignal, Fingerprint: "x", State: integration.Firing, Restricted: true})
	assert.Equal(t, []string{"east", "Restricted alert"}, []string{f.one().Cluster, f.one().Title})
	assert.NotContains(t, f.shown(eastOnly), "before")
}

// Of an alert that has too many labels, some are left out, maybe also the one with the
// cluster. So the job can't tell that it is from elsewhere.
func TestPlace_LeftOutLabelsSayNothing(t *testing.T) {
	db := databasetest.New(t)
	f := fixtureFor(t, db, "SARTOR_ALERTMANAGER_CLUSTER", "east")
	f.exec("INSERT INTO clusters (name) VALUES ('east')")
	many := labels("namespace", "shop")
	for i := range maxLabels {
		many[fmt.Sprint("label", i)] = "x"
	}
	f.alertmanager(amBody("g", amAlert{"x", many, time.Hour, firing}))
	require.Equal(t, "east", f.one().Cluster)
	f = fixtureFor(t, db, "SARTOR_ALERTMANAGER_CLUSTER", "unknown")
	f.placed()
	assert.Equal(t, "east", f.one().Cluster)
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
		"the same":        {"east", aboutWeb(), true},
		"other workload":  {"east", labels("namespace", "bank", "deployment", "vault"), false},
		"other cluster":   {"west", aboutWeb(), false},
		"unknown cluster": {"north", aboutWeb(), false},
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
