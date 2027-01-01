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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/alertlogs"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/alertmanager"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/seal"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/visible"
)

const (
	toVault = "namespace = 'bank', name = 'vault'"
	toWeb   = "namespace = 'shop', name = 'web'"
)

// move does what happens when an alert turns out to be about something else.
func move(ctx context.Context, tx pgx.Tx, id, to string) error {
	for _, sql := range []string{
		"UPDATE alerts SET " + to + " WHERE id = $1",
		"UPDATE alert_watches SET place = '', due_at = now() WHERE alert_id = $1",
		"DELETE FROM alert_evidence WHERE alert_id = $1",
		"DELETE FROM jobs WHERE kind = '" + alerts.EvidenceJob + "' AND key = $1",
	} {
		if _, err := tx.Exec(ctx, sql, id); err != nil {
			return err
		}
	}
	return nil
}

func (w *world) move(id, to string) {
	w.Helper()
	require.NoError(w, w.db.InTx(w.Context(), func(tx pgx.Tx) error { return move(w.Context(), tx, id, to) }))
}

// asJSON has what pointers point to.
func asJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func inEast(namespace string) visible.Scope {
	return access.In(access.Place{Clusters: []string{"east"}, Namespaces: []string{namespace}})
}

// twoPlaces has an alert about web with evidence, and a channel for each of two namespaces.
func twoPlaces(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	for i, namespace := range []string{"shop", "bank"} {
		w.route(namespace, int32(i+1), Content{Match: Match{Namespaces: []string{namespace}}, Destinations: []Destination{{Integration: "threads", Channel: namespace}}})
	}
	w.change(clusterchanges.Spec, 12*time.Minute, "", "", image)
	w.alert("a", 10*time.Minute)
	w.look()
	w.collect()
	return w
}

func TestMoved(t *testing.T) {
	w := twoPlaces(t)
	require.Contains(t, asJSON(w.evidence("a").Changes.Items), "web:v2")
	w.move("a", toVault)
	read := func(namespace string) *Evidence {
		t.Helper()
		e, found, err := w.Evidence(t.Context(), inEast(namespace), "a")
		require.NoError(t, err)
		require.Equal(t, e != nil, found)
		return e
	}
	assert.Nil(t, read("shop"), "it is about something that this key doesn't see")
	before := read("bank")
	assert.Equal(t, Pending, before.Changes.Status, "before the router looked")
	assert.NotContains(t, asJSON(before), "web:v2")

	w.look()
	w.collect()
	w.look()
	assert.Nil(t, read("shop"))
	e := read("bank")
	assert.Equal(t, Ready, e.Changes.Status)
	assert.NotContains(t, asJSON(e), "web:v2")
	assert.Equal(t, []string{"alert/a/threads/bank: firing a is wrong"}, w.waiting(), "nobody was told before it moved")
	assert.NotContains(t, asJSON(w.content("alert/a/threads/bank")), "web")

	w.move("a", toWeb)
	w.move("a", toVault)
	assert.Equal(t, Pending, read("bank").Changes.Status)
	w.look()
	w.collect()
	assert.Equal(t, Ready, read("bank").Changes.Status, "it came back before the router looked, and has evidence again")
}

// Who was told before it moved keeps what they know, and the others get none of it.
func TestMoved_AfterMessage(t *testing.T) {
	w := twoPlaces(t)
	w.look()
	require.Len(t, w.waiting(), 1)
	require.Contains(t, asJSON(w.content("alert/a/threads/shop")), "web:v2")
	w.move("a", toVault)
	w.look()
	assert.NotContains(t, asJSON(w.content("alert/a/threads/bank")), "web:v2")
	w.collect()
	w.look()
	assert.NotContains(t, asJSON(w.content("alert/a/threads/bank")), "web:v2")
	assert.NotContains(t, asJSON(w.content("alert/a/threads/shop")), "vault")
}

// It moves while its evidence is collected, and the router doesn't know that yet.
func TestMoved_WhileCollecting(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.change(clusterchanges.Spec, 12*time.Minute, "", "", image)
	w.alert("a", 10*time.Minute)
	w.look()
	history := w.source.GetContainerHistoryFunc
	w.source.GetContainerHistoryFunc = func(ctx context.Context, namespace string, of metrics.Workload, window, step time.Duration) (map[string]metrics.ContainerHistory, error) {
		if of.Name == "web" {
			w.move("a", toVault)
		}
		return history(ctx, namespace, of, window, step)
	}
	w.collect()
	assert.Zero(t, w.number("SELECT count(*) FROM alert_evidence WHERE kind = 'usage'"), "it came too late")
	w.exec("DELETE FROM alert_evidence")
	w.move("a", toWeb)
	w.look()
	a := w.subject("a")
	w.move("a", toVault)
	// The router may have looked in between, or not.
	for range 2 {
		require.NoError(t, w.one(t.Context(), a, kindSizing, &Sizing{}, func(context.Context) error { return nil }))
		assert.Zero(t, w.number("SELECT count(*) FROM alert_evidence"))
		w.look()
	}
}

func (w *world) subject(id string) (a *subject) {
	w.Helper()
	require.NoError(w, w.db.InTx(w.Context(), func(tx pgx.Tx) (err error) { a, err = subjectOf(w.Context(), tx, id); return err }))
	return a
}

// It moves between what is read: first whether a key sees the alert, and then the evidence.
func TestMoved_WhileReading(t *testing.T) {
	w := twoPlaces(t)
	a := w.subject("a")
	w.move("a", toVault)
	w.look()
	w.collect()
	require.Equal(t, Ready, w.evidence("a").Changes.Status)
	require.NoError(t, w.db.InTx(t.Context(), func(tx pgx.Tx) error {
		e, err := evidenceOf(t.Context(), tx, a)
		require.NoError(t, err)
		assert.Equal(t, Pending, e.Changes.Status, "this one is of vault")
		return nil
	}))

	w.Logs = func(context.Context, string) (Logs, error) {
		w.move("a", toWeb)
		return Logs{Part: Part{Status: Ready}, Lines: 7}, nil
	}
	e, found, err := w.Evidence(t.Context(), inEast("bank"), "a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, Logs{Part: Part{Status: Pending}}, e.Logs)
}

// The router waits for a change of the alert that isn't over yet, and a change waits for the
// router. Else a message could have what is known of one workload and go to who sees another.
func TestMoved_WhileRouterLooks(t *testing.T) {
	w := twoPlaces(t)
	looked := make(chan error, 1)
	require.NoError(t, w.db.InTx(t.Context(), func(tx pgx.Tx) error {
		if err := move(t.Context(), tx, "a", toVault); err != nil {
			return err
		}
		go func() { _, err := w.Troubleshooter.route(context.WithoutCancel(t.Context())); looked <- err }()
		select {
		case err := <-looked:
			return fmt.Errorf("the router didn't wait: %w", err)
		case <-time.After(300 * time.Millisecond):
			return nil
		}
	}))
	require.NoError(t, <-looked)
	w.collect()
	w.look()
	assert.Equal(t, []string{"alert/a/threads/bank: firing a is wrong"}, w.waiting())
	assert.NotContains(t, asJSON(w.content("alert/a/threads/bank")), "web:v2")

	stop := errors.New("stop")
	err := w.db.InTx(t.Context(), func(tx pgx.Tx) error {
		if err := w.Troubleshooter.look(t.Context(), tx, "a"); err != nil {
			return err
		}
		_, err := w.db.Exec(t.Context(), "SET lock_timeout = '100ms'; UPDATE alerts SET "+toWeb)
		assert.Error(t, err, "the alert can't change before the messages are written")
		return stop
	})
	require.ErrorIs(t, err, stop)
}

// The summary of a storm never names what an alert is about now to who was told before.
func TestMoved_InStorm(t *testing.T) {
	w := twoPlaces(t)
	w.exec("DELETE FROM alerts")
	for i := range stormLimit + 2 {
		w.alert(fmt.Sprintf("a%02d", i), 10*time.Minute)
	}
	w.look()
	w.collect()
	w.look()
	const moving = "a21"
	require.Equal(t, 1, w.number("SELECT count(*) FROM alert_notices WHERE storm_id IS NOT NULL AND alert_id = $1", moving))
	w.move(moving, toVault)
	w.look()
	w.collect()
	w.look()
	w.exec("UPDATE alert_storms SET refresh_at = now()")
	require.NoError(t, w.storms(t.Context()))
	var all string
	require.NoError(t, w.db.Query(t.Context(), func(rows pgx.Rows) error {
		var to, content string
		err := rows.Scan(&to, &content)
		if to == "bank" {
			assert.NotContains(t, content, "web")
			assert.Contains(t, content, "vault")
			all += content
		} else {
			assert.NotContains(t, content, "vault")
		}
		return err
	}, "SELECT destination, content::text FROM messages"))
	assert.NotEmpty(t, all)
}

// logAgent has a log in every container, which says only in which namespace it is.
type logAgent struct{ read atomic.Int32 }

func (*logAgent) Connected(string) []string { return []string{"east"} }

func (a *logAgent) PodLogs(_ context.Context, _ string, _ bool, q *agentv1.PodLogsQuery) (*agentv1.PodLogs, error) {
	a.read.Add(1)
	return &agentv1.PodLogs{Lines: []*agentv1.PodLogLine{{Text: "of " + q.GetNamespace()}}}, nil
}

// Alerts of Alertmanager move all the time, while two servers write messages, and collect and
// save evidence and logs. All of them have to take their locks in the same order: else the
// database ends one, and Alertmanager is told that its delivery failed.
func TestMoved_AllAtOnce(t *testing.T) {
	const token = "invented-token-of-an-alertmanager"
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.exec(`UPDATE agents SET snapshot_at = now(), capabilities = capabilities || '{query.pod-logs/v1}', collectors = '[{"capability": "snapshot/v1", "group": "apps", "version": "v1", "kind": "Deployment", "state": "active"}]'`)
	for i, namespace := range []string{"shop", "bank"} {
		w.route(namespace, int32(i+1), Content{Match: Match{Namespaces: []string{namespace}}, Destinations: []Destination{{Integration: "threads", Channel: namespace}}})
		for n := range 8 {
			name := fmt.Sprint("web", n)
			w.exec(`INSERT INTO cluster_objects (cluster_id, api_group, kind, namespace, name, version, hash, content, memory)
				SELECT id, 'apps', 'Deployment', $1, $2, 'v1', 'x', jsonb_build_object('apiVersion', 'apps/v1', 'kind', 'Deployment',
					'metadata', jsonb_build_object('name', $2::text, 'namespace', $1::text, 'uid', $1 || $2)), '[]' FROM clusters`, namespace, name)
			w.change(clusterchanges.Spec, 12*time.Minute, "", "", image)
			w.exec("UPDATE cluster_changes SET object_namespace = $1, object_name = $2, workload_name = $2 WHERE workload_name = 'web'", namespace, name)
		}
	}
	set := integration.Load([]integration.Provider{alertmanager.Provider}, func(name string) (string, bool) {
		if name != "SARTOR_ALERTMANAGER_TOKEN" {
			return "", false
		}
		return token, true
	}, integration.Deps{})
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	received := alerts.New(alerts.Options{DB: w.db, Integrations: set, TargetKinds: kinds, Log: logr.Discard()})
	deliver := func(n int, namespace string) error {
		list := make([]string, 0, 8)
		for i := range 8 {
			list = append(list, fmt.Sprintf(`{"status": "firing", "fingerprint": "f%d", "startsAt": %q, "annotations": {"summary": "Delivery %d"},
				"labels": {"alertname": "x", "cluster": "east", "namespace": %q, "deployment": "web%d", "pod": "web%[5]d-5d8f7c9b6d-x2x4z", "container": "app"}}`,
				i, time.Now().Add(-10*time.Minute).UTC().Format(time.RFC3339), n, namespace, i))
		}
		h := http.Header{"Authorization": {"Bearer " + token}}
		visit, err := received.Begin("alertmanager", "192.0.2.1:1234", h)
		if err != nil {
			return err
		}
		defer visit.End()
		return visit.Deliver(t.Context(), h, []byte(`{"version": "4", "groupKey": "g", "alerts": [`+strings.Join(list, ",")+"]}"))
	}
	require.NoError(t, deliver(0, "shop"))
	require.Equal(t, 8, w.number("SELECT count(*) FROM alerts WHERE namespace = 'shop' AND name <> ''"))

	ctx, cancel := context.WithCancel(t.Context())
	var others sync.WaitGroup
	var logged sync.Map
	key, err := seal.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)
	agent := &logAgent{}
	logs := alertlogs.New(alertlogs.Options{DB: w.db, Sealer: key, Agents: agent,
		Log: funcr.New(func(_, args string) { logged.Store(args, true) }, funcr.Options{})})
	// It looks for work when it starts, and then only every few seconds.
	readLogs := func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		logs.Run(ctx)
	}
	for range 2 {
		server := w.server()
		server.Log = funcr.New(func(_, args string) { logged.Store(args, true) }, funcr.Options{})
		pool := server.Pool()
		pool.Poll = time.Millisecond
		others.Go(func() {
			for ctx.Err() == nil {
				readLogs(ctx)
			}
		})
		others.Go(func() { jobs.NewRunner(w.db, server.Log).RunPool(ctx, pool) })
		others.Go(func() {
			for ctx.Err() == nil {
				if _, err := server.route(ctx); err != nil && ctx.Err() == nil {
					logged.Store(err.Error(), true)
				}
			}
		})
	}
	for n := range 60 {
		assert.NoError(t, deliver(n+1, []string{"bank", "shop"}[n%2]))
	}
	cancel()
	others.Wait()
	logged.Range(func(what, _ any) bool { assert.NotContains(t, what, "deadlock"); return true })

	assert.Positive(t, agent.read.Load())
	w.look()
	w.collect()
	w.look()
	assert.Equal(t, 8, w.number("SELECT count(*) FROM alerts"), "they stay the same")
	w.exec("UPDATE jobs SET leased_until = NULL, run_at = now() WHERE kind = 'alert-logs'")
	require.Eventually(t, func() bool {
		readLogs(t.Context())
		return w.number("SELECT count(DISTINCT alert_id) FROM alert_logs") == 8
	}, 20*time.Second, time.Millisecond)
	require.NoError(t, w.db.Query(t.Context(), func(rows pgx.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		a, err := logs.Find(t.Context(), visible.Everything(), id)
		require.NoError(t, err)
		found, err := logs.Logs(t.Context(), a)
		require.NoError(t, err)
		for _, i := range found.Items {
			assert.Equal(t, "of shop", i.Lines[0].Text)
		}
		return nil
	}, "SELECT id FROM alerts"))
	assert.Equal(t, 8, w.number("SELECT count(*) FROM alert_evidence WHERE kind = 'changes' AND data::text LIKE '%web:v2%' AND data::text LIKE '%\"shop\"%' AND data::text NOT LIKE '%bank%'"))
	assert.Zero(t, w.number("SELECT count(*) FROM messages WHERE destination = 'bank' AND content::text LIKE '%shop/%' OR destination = 'shop' AND content::text LIKE '%bank/%'"))
}
