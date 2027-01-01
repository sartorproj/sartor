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

package troubleshoot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/messages/compose"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/visible"
)

func (w *world) told() {
	w.Helper()
	w.look()
	w.later()
	w.look()
}

func (w *world) refresh() {
	w.Helper()
	w.exec("UPDATE alert_storms SET refresh_at = now()")
	w.look()
}

func to(chat, channel string) Content {
	return Content{Destinations: []Destination{{Integration: chat, Channel: channel}}}
}

func TestRouter_StormEndsBeforeItsAlerts(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		t.Run(chat, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.route("r", 1, to(chat, "ops"))
			for i := range 25 {
				w.alert(fmt.Sprintf("a%02d", i), time.Minute)
			}
			w.told()
			w.refresh()
			w.exec("UPDATE alert_notices SET counted_at = now() - interval '11 minutes'")
			w.refresh()
			w.waiting()
			require.Equal(t, 1, w.number("SELECT count(*) FROM alert_storms WHERE ended_at IS NOT NULL"))
			w.resolve("a24")
			w.look()
			w.exec("UPDATE alert_storms SET refresh_at = now(), told_at = now() - interval '6 minutes'")
			w.look()
			assert.NotEmpty(t, w.waiting(), "a critical alert that people heard of is over, and nobody says so")
			key := map[string]string{"threads": "storm/1/threads/ops", "plain": "storm/1/plain/ops/2"}[chat]
			assert.Contains(t, w.content(key).Facts, integration.Fact{Label: stillFiring, Value: "4"})

			w.exec("UPDATE alerts SET state = 'resolved', ended_at = now()")
			w.look()
			w.refresh()
			text := w.content(key + "/over/1").Text
			for i := 20; i < 25; i++ {
				assert.Contains(t, text, fmt.Sprintf("a%02d is wrong (east/shop/web): over since", i))
			}
		})
	}
}

func TestRouter_TeamsWorse(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("r", 1, to("plain", "ops"))
	w.alert("a", time.Minute, "severity = 'warning'")
	w.told()
	require.Len(t, w.waiting(), 1)
	w.exec("UPDATE alerts SET severity = 'critical'")
	w.look()
	assert.NotEmpty(t, w.waiting(), "nobody hears that it is critical")
}

func TestRouter_FlappingThenCritical(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		t.Run(chat, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.route("r", 1, to(chat, "ops"))
			w.alert("a", time.Minute, "severity = 'warning'")
			w.told()
			for range 4 {
				w.resolve("a")
				w.look()
				w.fireAgain("a")
				w.look()
				w.waiting()
			}
			w.resolve("a")
			w.look()
			w.waiting()
			w.fireAgain("a")
			w.exec("UPDATE alerts SET severity = 'critical'")
			w.look()
			heard := 0
			for _, m := range w.waiting() {
				if chat == "plain" || strings.Contains(m, "/reply/") {
					heard++
				}
			}
			assert.NotZero(t, heard, "it was only a warning before, and nobody hears that it is critical")
		})
	}
}

func TestRouter_TeamsWarningStormGoesOn(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("r", 1, to("plain", "ops"))
	add := func(name string, n int) {
		for i := range n {
			w.alert(fmt.Sprintf("%s%02d", name, i), time.Minute, "severity = 'warning'")
		}
		w.told()
	}
	add("a", 25)
	w.refresh()
	require.Len(t, w.waiting(), 21)
	for hour := range 5 {
		w.exec("UPDATE alert_storms SET told_at = now() - interval '1 hour'")
		add(fmt.Sprint("b", hour), 20)
		w.refresh()
	}
	assert.NotEmpty(t, w.waiting(), "100 more warnings in hours, and Teams has nothing about them")
}

func TestRouter_OneStormStopsOthers(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("bad", 1, Content{Match: Match{Namespaces: []string{"bad"}}, Destinations: []Destination{{Integration: "threads", Channel: "bad"}}})
	w.route("ops", 2, to("threads", "ops"))
	for i := range 21 {
		w.alert(fmt.Sprintf("bad%02d", i), time.Minute, "namespace = 'bad'")
	}
	w.told()
	w.exec("UPDATE alerts SET title = $1 WHERE id = 'bad20'", `evil \u0000`)
	for i := range 25 {
		w.alert(fmt.Sprintf("ops%02d", i), time.Minute)
	}
	w.told()
	w.waiting()
	w.exec("UPDATE alert_storms SET refresh_at = now()")
	_, err := w.Troubleshooter.route(t.Context())
	t.Log("route:", err)
	assert.Contains(t, w.waiting(), "storm/2/threads/ops: 5 more critical alerts", "another team's summary is blocked")

	w.exec("UPDATE alert_notices SET counted_at = now() - interval '1 hour'")
	w.exec("UPDATE alert_storms SET refresh_at = now()")
	_, _ = w.Troubleshooter.route(t.Context())
	assert.Zero(t, w.number("SELECT count(*) FROM alert_storms WHERE ended_at IS NULL"), "the storms never end, so new alerts are never told")
	w.alert("later", time.Minute)
	for range 2 {
		_, _ = w.Troubleshooter.route(t.Context())
		w.later()
	}
	assert.Contains(t, w.waiting(), "alert/later/threads/ops: firing later is wrong")
}

func TestRouter_EvidenceWithEscapedNull(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", `bad \u0000 text`, "[]")
	w.alert("a", 10*time.Minute)
	w.look()
	w.collect()
	w.later()
	w.look()
	assert.Equal(t, Ready, w.evidence("a").Changes.Status, "it stays pending for ever")
}

func TestRouter_NoDestinationAtFirst(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("nothing", 1, Content{})
	w.alert("a", time.Minute)
	w.told()
	require.Empty(t, w.waiting())
	require.NoError(t, w.routes.Delete(t.Context(), "nothing", nil))
	w.look()
	assert.NotEmpty(t, w.waiting(), "it fires, has a destination now, and nobody hears of it")
	w.resolve("a")
	w.look()
	assert.Contains(t, w.waiting(), firstMessage+": resolved a is wrong", "who heard that it fires hears that it is over")

	w.route("nothing", 1, Content{})
	w.alert("b", time.Minute)
	w.told()
	w.resolve("b")
	require.NoError(t, w.routes.Delete(t.Context(), "nothing", nil))
	w.look()
	assert.Empty(t, w.waiting(), "the first thing that people hear is that it is over")
}

func TestCause_Unsure(t *testing.T) {
	bad := `[{"path": "spec.template.spec.containers[name=app].image", "before": "web:v1", "after": "web:BAD"}]`
	fix := `[{"path": "spec.template.spec.containers[name=app].image", "before": "web:BAD", "after": "web:FIX"}]`
	for name, c := range map[string]struct {
		ago    time.Duration
		before func(w *world)
		not    string
	}{
		"OOM kill 45 minutes after": {55 * time.Minute, func(w *world) {
			s := quiet()
			s.OOMKills, s.LastOOMKill = new(int32(1)), new(time.Now().Add(-10*time.Minute))
			w.signals(s)
		}, "Likely"},
		"the fix, with repeated failures before it": {10 * time.Minute, func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 30*time.Minute, "", "", bad)
			w.change(clusterchanges.KubernetesEvent, 28*time.Minute, "BackOff", "Back-off", "[]")
			w.change(clusterchanges.KubernetesEvent, 23*time.Minute, "BackOff", "Back-off", "[]")
			w.exec("UPDATE cluster_changes SET count = 20 WHERE at < now() - interval '22 minutes' AND at > now() - interval '24 minutes'")
			w.change(clusterchanges.Spec, 13*time.Minute, "", "", fix)
		}, "Likely cause: Deployment web was changed (image of app web:BAD → web:FIX)"},
		"the fix, with a last failure of the old pods after it": {10 * time.Minute, func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 30*time.Minute, "", "", bad)
			w.change(clusterchanges.KubernetesEvent, 28*time.Minute, "BackOff", "Back-off", "[]")
			w.change(clusterchanges.Spec, 13*time.Minute, "", "", fix)
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "Back-off", "[]")
		}, "Likely cause: Deployment web was changed (image of app web:BAD → web:FIX)"},
		"a normal rollout, one probe failed while a pod started": {10 * time.Minute, func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 38*time.Minute, "", "", image)
			w.change(clusterchanges.KubernetesEvent, 37*time.Minute, "Unhealthy", "Startup probe failed", "[]")
			w.change(clusterchanges.Rollout, 36*time.Minute, "Completed", "", "[]")
		}, "Likely"},
		"a failure after the alert": {20 * time.Minute, func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 45*time.Minute, "", "", image)
			w.change(clusterchanges.Rollout, 43*time.Minute, "Completed", "", "[]")
			w.change(clusterchanges.KubernetesEvent, 6*time.Minute, "Unhealthy", "Readiness probe failed", "[]")
		}, "Likely"},
		"a ConfigMap": {10 * time.Minute, func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Config, 35*time.Minute, "", "", `[{"path": "data.timeout", "withheld": true}]`)
			w.change(clusterchanges.KubernetesEvent, 9*time.Minute, "FailedScheduling", "0/3 nodes are available", "[]")
		}, "Likely"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			c.before(w)
			w.alert("a", c.ago)
			w.look()
			w.collect()
			w.look()
			e := w.evidence("a")
			assert.NotContains(t, causeText(&e.Cause), c.not)
			t.Log(causeText(&e.Cause))
		})
	}
}

func TestRouter_PlacedLater(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.route("bank", 1, Content{Match: Match{Namespaces: []string{"bank"}}, Destinations: []Destination{{Integration: "threads", Channel: "bank"}}})
	w.route("rest", 2, to("threads", "everybody"))
	w.alert("a", 10*time.Minute, "cluster_id = NULL, namespace = '', api_group = '', kind = '', name = ''")
	w.look()
	require.Equal(t, []string{"alert/a/threads/everybody: firing a is wrong"}, w.waiting())
	w.change(clusterchanges.Spec, 12*time.Minute, "", "", image)
	w.exec("UPDATE cluster_changes SET object_namespace = 'bank', object_name = 'vault', workload_name = 'vault'")
	w.exec("UPDATE alerts SET cluster_id = (SELECT id FROM clusters), namespace = 'bank', api_group = 'apps', kind = 'Deployment', name = 'vault'")
	w.look()
	w.collect()
	w.look()
	t.Log(w.waiting())
	m := w.content("alert/a/threads/everybody")
	assert.NotContains(t, fmt.Sprint(m), "vault", "the channel for all gets what is only for the one of bank")
	t.Logf("%s\n%v\n%v", m.Text, m.Facts, m.Changes)
}

func TestRouter_PromotionStatus(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.tailorings = nil
	w.investigated()
	w.exec("UPDATE alert_evidence SET status = 'unavailable', message = 'Sartor couldn''t read it' WHERE kind = 'promotions'")
	e, _, err := w.Evidence(t.Context(), visible.Exactly([]string{"east"}), "a")
	require.NoError(t, err)
	assert.Equal(t, Unavailable, e.Promotions.Status, e.Promotions.Message)
}

func TestRouter_LabelsOfManySignals(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("bank", 1, Content{Match: Match{Labels: map[string]string{"team": "bank"}}, Destinations: []Destination{{Integration: "threads", Channel: "bank"}}})
	w.route("rest", 2, to("threads", "ops"))
	w.alert("a", time.Minute)
	for i := range 300 {
		w.signal("a", fmt.Sprintf("s%03d", i), 0)
	}
	w.exec(`UPDATE alert_signals SET labels = '{"team": "bank"}' WHERE fingerprint = 'first'`)
	w.told()
	t.Log(w.waiting())
	for _, channel := range []string{"ops", "bank"} {
		if w.number("SELECT count(*) FROM messages WHERE key = $1", "alert/a/threads/"+channel) > 0 {
			t.Log(channel, w.content("alert/a/threads/"+channel).Facts)
			assert.Contains(t, w.content("alert/a/threads/"+channel).Facts, integration.Fact{Label: "Alerts", Value: "301, of which 301 fire"})
		}
	}
	assert.Equal(t, 1, w.number("SELECT count(*) FROM messages WHERE key = 'alert/a/threads/bank'"), "a route by label misses its alert")
}

func TestRouter_LongDescription(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.change(clusterchanges.Spec, 14*time.Minute, "", "", image)
	w.change(clusterchanges.KubernetesEvent, 13*time.Minute, "BackOff", "Back-off", "[]")
	w.alert("a", 10*time.Minute)
	w.exec("UPDATE alerts SET description = $1", strings.Repeat("pod down\n", 40))
	w.look()
	w.collect()
	w.look()
	m := w.content(firstMessage)
	require.Contains(t, m.Text, "Likely cause")
	shown, err := compose.Fit(m, 100_000, func(m integration.Message, _ string) any { return m.Text })
	require.NoError(t, err)
	assert.Contains(t, string(shown), "Likely cause")
}

func TestRouter_PoolDeadlock(t *testing.T) {
	url := databasetest.URL(t)
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	w := worldWith(t, databasetest.Connect(t, url))
	small := databasetest.Connect(t, url+sep+"pool_max_conns=4")
	w.cluster()
	w.signals(quiet())
	w.alert("a", 10*time.Minute)
	w.look()
	w.later()
	s := w.server()
	s.DB, s.Alerts = small, w.server().Alerts
	s.Alerts = newAlerts(w, small)
	s.messages = w.messages

	// The router is in the middle of look: this makes it wait where it reads the routes.
	pg, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)
	defer func() { _ = pg.Close(context.Background()) }()
	_, err = pg.Exec(t.Context(), "BEGIN; LOCK TABLE alert_routes IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	done := make(chan error, 1)
	began := time.Now()
	go func() { _, err := s.route(t.Context()); done <- err }()
	time.Sleep(300 * time.Millisecond)
	// Meanwhile the parts of the evidence are saved, as collect does.
	a := &subject{}
	require.NoError(t, w.db.InTx(t.Context(), func(tx pgx.Tx) (err error) { a, err = subjectOf(t.Context(), tx, "a"); return err }))
	e := &Evidence{}
	for kind, p := range e.parts() {
		go func() { _ = s.one(t.Context(), a, kind, p, func(context.Context) error { return nil }) }()
	}
	time.Sleep(300 * time.Millisecond)
	_, err = pg.Exec(t.Context(), "COMMIT")
	require.NoError(t, err)
	err = <-done
	t.Log("route took", time.Since(began), err)
	assert.Less(t, time.Since(began), 5*time.Second, "all servers wait for the lock until the query times out")
}

func TestRouter_Listings(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.timing.keep = time.Hour // However slow the test is.
	var n, asked atomic.Int32
	list := w.Tailorings
	w.Tailorings = func(ctx context.Context) ([]autoscalingv1alpha1.Tailoring, error) { n.Add(1); return list(ctx) }
	h := w.source.GetContainerHistoryFunc
	w.source.GetContainerHistoryFunc = func(ctx context.Context, ns string, of metrics.Workload, a, b time.Duration) (map[string]metrics.ContainerHistory, error) {
		asked.Add(1)
		return h(ctx, ns, of, a, b)
	}
	for i := range 40 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute)
	}
	w.look()
	w.collect()
	assert.NotZero(t, asked.Load())
	assert.Equal(t, int32(1), n.Load())
}

func TestRouter_SlowMetrics(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.source.GetContainerHistoryFunc = func(ctx context.Context, _ string, _ metrics.Workload, _, _ time.Duration) (map[string]metrics.ContainerHistory, error) {
		<-ctx.Done()
		return nil, errors.New("slow")
	}
	w.alert("a", time.Minute)
	w.told()
	assert.Len(t, w.waiting(), 1)
}

func newAlerts(w *world, db *database.DB) *alerts.Alerts {
	return alerts.New(alerts.Options{DB: db, Integrations: w.set, Log: logr.Discard()})
}

// Alerts of a summary that all have their own messages now, because they fired again later.
func TestRouter_NothingLeftInSummary(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("r", 1, to("plain", "ops"))
	for i := range 21 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute)
	}
	w.told()
	w.refresh()
	w.waiting()
	require.Equal(t, 1, w.number("SELECT told_firing FROM alert_storms"))
	w.exec("UPDATE alert_notices SET storm_id = NULL, counted_at = now() - interval '11 minutes'")
	w.refresh()
	assert.Contains(t, w.content("storm/1/plain/ops/2").Text, "have their own messages now")
	assert.Zero(t, w.number("SELECT count(*) FROM alert_storms WHERE refresh_at IS NOT NULL"))
}

// One alert that never ends doesn't keep people from hearing how the others ended.
func TestRouter_StormWithOneThatGoesOn(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		t.Run(chat, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.route("r", 1, to(chat, "ops"))
			for i := range 25 {
				w.alert(fmt.Sprintf("a%02d", i), time.Minute, "severity = 'warning'")
			}
			w.told()
			w.refresh()
			w.exec("UPDATE alert_notices SET counted_at = now() - interval '11 minutes'")
			w.exec("UPDATE alerts SET state = 'resolved', ended_at = now() WHERE id <> 'a24'")
			w.look()
			w.refresh()
			w.waiting()
			key, own := "storm/1/"+chat+"/ops", "alert/a24/"+chat+"/ops"
			assert.Zero(t, w.number("SELECT count(*) FROM messages WHERE key LIKE '%/over/%'"), "it can still end")

			w.exec("UPDATE alert_storms SET started_at = now() - interval '3 hours'")
			w.refresh()
			heard := strings.Join(w.waiting(), "\n")
			assert.Contains(t, heard, key+"/over/1: 1 of 5 alerts in the summary still fires")
			last := w.content(key + "/over/1").Text
			assert.Contains(t, last, "a24 is wrong (east/shop/web): still fires")
			for i := 20; i < 24; i++ {
				assert.Contains(t, last, fmt.Sprintf("a%02d is wrong (east/shop/web): over since", i))
			}
			if chat == "threads" {
				assert.Contains(t, w.content(key).Text, "This summary doesn't change any more")
				for _, f := range w.content(key).Facts {
					assert.NotEqual(t, stillFiring, f.Label)
				}
			}
			w.look()
			assert.Contains(t, heard+strings.Join(w.waiting(), "\n"), own+": firing a24 is wrong")
			assert.Zero(t, w.number("SELECT count(*) FROM alert_storms WHERE ended_at IS NULL OR refresh_at IS NOT NULL"))
			w.look()
			assert.Empty(t, w.waiting(), "all is said")

			w.resolve("a24")
			w.look()
			assert.Contains(t, strings.Join(w.waiting(), "\n"), "resolved a24 is wrong")
		})
	}
}

// It is over in the moment after people heard that it still fires.
func TestRouter_ReleasedAndOver(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("r", 1, to("threads", "ops"))
	for i := range 21 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute)
	}
	w.told()
	w.refresh()
	w.waiting()
	w.exec("UPDATE alert_storms SET started_at = now() - interval '3 hours', refresh_at = now()")
	require.NoError(t, w.storms(t.Context()))
	w.waiting()
	w.resolve("a20")
	w.look()
	assert.Equal(t, []string{"alert/a20/threads/ops: resolved a20 is wrong"}, w.waiting())
}

// When too many still fire, the limits count for them as for new ones.
func TestRouter_StormWithManyThatGoOn(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("r", 1, to("threads", "ops"))
	for i := range 65 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute)
	}
	w.told()
	w.refresh()
	w.waiting()
	w.exec("UPDATE alert_notices SET counted_at = now() - interval '11 minutes'")
	w.exec("UPDATE alert_storms SET started_at = now() - interval '3 hours'")
	w.refresh()
	w.look()
	w.refresh()
	assert.Equal(t, 2, w.number("SELECT count(*) FROM alert_storms"))
	assert.Equal(t, 40, w.number("SELECT count(*) FROM alert_notices WHERE told_at IS NOT NULL"))
	assert.Equal(t, 25, w.number("SELECT count(*) FROM alert_notices WHERE storm_id = 2"))
	assert.Contains(t, w.waiting(), "storm/2/threads/ops: 25 more critical alerts")
	pages := 0
	for page := range 3 {
		pages += strings.Count(w.content(fmt.Sprintf("storm/1/threads/ops/over/%d", page+1)).Text, ": still fires")
	}
	assert.Equal(t, 45, pages, "all critical ones have their name there")
}

// While an alert fires, its signals can turn out to be about another workload, also in another
// cluster. The alert keeps its id and generation, so there is no second message about it.
func TestRouter_SignalsMove(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		t.Run(chat, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.signals(quiet())
			w.route("r", 1, to(chat, "ops"))
			w.change(clusterchanges.Spec, 14*time.Minute, "", "", image)
			w.change(clusterchanges.KubernetesEvent, 13*time.Minute, "BackOff", "Back-off", "[]")
			w.alert("a", 10*time.Minute)
			w.signal("a", "second", 0)
			w.signal("a", "third", 0)
			w.look()
			w.collect()
			w.look()
			key := "alert/a/" + chat + "/ops"
			require.Equal(t, []string{key + ": firing a is wrong"}, w.waiting())
			require.Contains(t, w.content(key).Text, "Likely cause")

			w.exec("INSERT INTO clusters (name) VALUES ('west')")
			w.exec("DELETE FROM alert_signals WHERE fingerprint <> 'first'")
			w.exec("UPDATE alerts SET cluster_id = (SELECT id FROM clusters WHERE name = 'west'), name = 'api', last_seen_at = now()")
			w.look()
			w.collect()
			w.look()
			for _, m := range w.waiting() {
				assert.Equal(t, key+": firing a is wrong", m, "only the message itself changes")
			}
			assert.Equal(t, 1, w.number("SELECT count(*) FROM messages"))
			if chat == "threads" {
				assert.NotContains(t, w.content(key).Text, "Likely cause", "that was about the other workload")
				assert.Contains(t, w.content(key).Facts, integration.Fact{Label: "Workload", Value: "Deployment shop/api"})
			}

			// One comes back. People heard of three.
			w.signal("a", "second", 0)
			w.look()
			assert.NotContains(t, strings.Join(w.waiting(), " "), "/reply/", "that isn't news")
		})
	}
}
