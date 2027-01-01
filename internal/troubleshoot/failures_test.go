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
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/messages"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/visible"
)

// flaky is a server whose connections to the database can be cut.
type flaky struct {
	*world
	proxy  *databasetest.Proxy
	server *Troubleshooter
}

func newFlaky(t *testing.T) *flaky {
	url := databasetest.URL(t)
	f := &flaky{world: worldWith(t, databasetest.Connect(t, url)), proxy: databasetest.NewProxy(t, url)}
	f.server = f.world.server()
	f.server.DB = databasetest.Connect(t, f.proxy.URL)
	f.cluster()
	return f
}

// each does something again and again, and loses the database one message later every time,
// until it succeeds. Each failure has to say that the database is away.
func (f *flaky) each(what string, do func(context.Context) error) {
	f.Helper()
	for n := 1; ; n++ {
		// Connections from before may be broken still.
		require.Eventually(f, func() bool {
			_, err := f.server.DB.Exec(f.Context(), "SELECT 1")
			return err == nil
		}, 10*time.Second, time.Millisecond)
		f.proxy.CutAt(n)
		err := do(f.Context())
		f.proxy.Restore()
		if err == nil {
			require.Greater(f, n, 1, what)
			return
		}
		require.ErrorIs(f, err, database.ErrUnavailable, what)
		require.Less(f, n, 500, what)
	}
}

func (f *flaky) routes(what string) {
	f.Helper()
	f.each(what, func(ctx context.Context) error { _, err := f.server.route(ctx); return err })
}

// TestRouter_CutAtEachStep takes alerts from their begin to their end, alone and in a summary.
func TestRouter_CutAtEachStep(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		t.Run(chat, func(t *testing.T) {
			f := newFlaky(t)
			route := to(chat, "ops")
			route.Fallback = &Destination{Integration: "plain", Channel: "second"}
			f.route("r", 1, route)
			f.server.timing.patience = 0

			f.alert("first", time.Minute)
			f.routes("a new alert")
			assert.Equal(t, 1, f.number("SELECT count(*) FROM messages"))
			assert.Equal(t, 1, f.number("SELECT count(*) FROM messages WHERE content->'Fallback' IS NOT NULL"))
			f.waiting()
			f.exec("UPDATE alerts SET severity = 'warning'")
			f.routes("less bad")
			f.resolve("first")
			f.routes("over")
			f.fireAgain("first")
			f.routes("again")
			f.waiting()

			for i := range 24 {
				f.alert(fmt.Sprintf("a%02d", i), time.Minute)
			}
			f.routes("many alerts")
			require.Equal(t, 1, f.number("SELECT count(*) FROM alert_storms"))
			f.exec("UPDATE alert_storms SET refresh_at = now()")
			f.routes("the first summary")
			f.waiting()
			f.alert("late", 0)
			f.routes("one more")
			f.exec("UPDATE alert_storms SET refresh_at = now(), told_at = now() - interval '1 hour'")
			f.routes("the second summary")
			assert.Equal(t, 2, f.number("SELECT posts FROM alert_storms"))
			f.waiting()

			f.exec("UPDATE alert_notices SET counted_at = now() - interval '11 minutes'")
			f.exec("UPDATE alert_storms SET refresh_at = now(), started_at = now() - interval '3 hours'")
			f.exec("UPDATE alerts SET state = 'resolved', ended_at = now() WHERE id LIKE 'a%'")
			f.routes("the end")
			assert.Zero(t, f.number("SELECT count(*) FROM alert_storms WHERE ended_at IS NULL OR refresh_at IS NOT NULL"))
			f.waiting()
			f.routes("the one that goes on")
			assert.Equal(t, 1, f.number("SELECT count(*) FROM messages WHERE alert_id = 'late'"))
			assert.Zero(t, f.number("SELECT count(*) - count(DISTINCT key) FROM messages"))
		})
	}
}

// TestCollect_CutAtEachStep loses the database while a job looks into an alert.
func TestCollect_CutAtEachStep(t *testing.T) {
	f := newFlaky(t)
	f.signals(quiet())
	stage := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kargo.akuity.io/v1alpha1", "kind": "Stage", "metadata": map[string]any{"name": "prod", "namespace": "store"},
	}}
	fleettest.NewCluster(t, f.db, "hub", stage)
	f.alert("a", 10*time.Minute)
	f.look()
	f.each("collecting", func(ctx context.Context) error { return f.server.collect(ctx, &jobs.Lease{Key: "a"}) })
	assert.True(t, f.evidence("a").Complete)
	assert.Equal(t, Ready, f.evidence("a").Changes.Status)
	assert.Contains(t, f.evidence("a").Promotions.Message, "doesn't know of a stage")
	f.each("reading", func(ctx context.Context) error {
		_, found, err := f.server.Evidence(ctx, visible.Everything(), "a")
		assert.True(t, found || err != nil)
		return err
	})

	// All was looked at, so there is nothing more to do for the job.
	f.exec("UPDATE alerts SET opened_at = now() - interval '3 hours'")
	f.exec("UPDATE alert_watches SET started_at = now() - interval '3 hours', wait_until = now() - interval '3 hours'")
	require.Equal(t, 1, f.number("SELECT count(*) FROM jobs WHERE kind = $1", evidenceKind))
	f.each("the last time", func(ctx context.Context) error { return f.server.collect(ctx, &jobs.Lease{Key: "a"}) })
	f.exec("DELETE FROM alerts")
	f.each("an alert that is gone", func(ctx context.Context) error { return f.server.collect(ctx, &jobs.Lease{Key: "a"}) })
	assert.Zero(t, f.number("SELECT count(*) FROM jobs WHERE kind = $1", evidenceKind))
}

func TestRoutes_CutAtEachStep(t *testing.T) {
	f := newFlaky(t)
	routes := NewRoutes(f.server.DB, f.set)
	c := to("threads", "ops")
	c.Position, c.Enabled, c.Fallback = 1, true, &Destination{Integration: "plain", Channel: "second"}
	var r Route
	f.each("creating", func(ctx context.Context) (err error) {
		r, _, err = routes.Put(ctx, "r", Condition{New: true}, c)
		return err
	})
	c.Position = 2
	f.each("changing", func(ctx context.Context) error {
		_, _, err := routes.Put(ctx, "r", Condition{Revision: &r.Revision}, c)
		return err
	})
	f.each("listing", func(ctx context.Context) error { _, err := routes.List(ctx); return err })
	f.each("reading", func(ctx context.Context) error { _, err := routes.Get(ctx, "r"); return err })
	var keys []string
	f.each("testing", func(ctx context.Context) (err error) { keys, err = routes.Test(ctx, "r", "one"); return err })
	require.Len(t, keys, 2)
	assert.Contains(t, f.content(keys[1]).Text, "when they can't be sent to where they belong")
	assert.Equal(t, 2, f.number("SELECT count(*) FROM messages"))
	f.each("deleting", func(ctx context.Context) error { return routes.Delete(ctx, "r", nil) })
	assert.Equal(t, 1, f.number("SELECT count(*) FROM audit_events WHERE action LIKE '%delete%'"))
}

// TestRouter_OneDestinationFails has a channel that nothing can be written for.
func TestRouter_OneDestinationFails(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("r", 1, Content{Destinations: []Destination{{Integration: "threads", Channel: "bad"}, {Integration: "threads", Channel: "good"}}})
	w.exec(`CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE 'not this one'; END $$`)
	w.exec("CREATE TRIGGER bad BEFORE INSERT ON messages FOR EACH ROW WHEN (NEW.key LIKE '%/bad') EXECUTE FUNCTION fail()")
	w.alert("a", time.Minute)
	w.told()
	assert.Equal(t, []string{"alert/a/threads/good: firing a is wrong"}, w.waiting())
	w.look()
	assert.Empty(t, w.waiting(), "it waits before it tries again")

	w.exec("DROP TRIGGER bad ON messages")
	w.exec("UPDATE alert_watches SET due_at = now()")
	for id := range w.failed {
		w.failed[id] = time.Now().Add(-time.Second)
	}
	w.look()
	assert.Contains(t, w.waiting(), "alert/a/threads/bad: firing a is wrong")
	assert.Empty(t, w.failed)
}

// TestRouter_OneAlertFails has an alert that can't be stored, which keeps no other from people.
func TestRouter_OneAlertFails(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.exec(`CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE 'not this one'; END $$`)
	w.exec("CREATE TRIGGER bad BEFORE INSERT ON alert_watches FOR EACH ROW WHEN (NEW.alert_id = 'bad') EXECUTE FUNCTION fail()")
	w.alert("bad", 2*time.Minute)
	w.alert("a", time.Minute)
	w.told()
	assert.Equal(t, []string{firstMessage + ": firing a is wrong"}, w.waiting())
	w.exec("DROP TRIGGER bad ON alert_watches")
	clear(w.failed)
	w.told()
	assert.Equal(t, []string{"alert/bad/threads/: firing bad is wrong"}, w.waiting())
}

// refusing is a chat that takes nothing until it is told to.
type refusing struct {
	chat
	mu       sync.Mutex
	err      error
	received []string
}

func (c *refusing) Post(_ context.Context, d integration.Destination, m integration.Message) (integration.Ref, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return "", c.err
	}
	c.received = append(c.received, d.Channel+": "+m.Title)
	return "1", nil
}

func (c *refusing) become(err error) (received []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	received, c.err, c.received = c.received, err, nil
	return received
}

// TestRouter_ChatRefuses sends the messages, to one chat that refuses them or is away and to
// another one that takes them.
func TestRouter_ChatRefuses(t *testing.T) {
	limits := integration.MessageLimits{Bytes: 1000, Every: time.Millisecond, CanUpdate: true, CanThread: true}
	for name, c := range map[string]struct {
		err      error
		fallback bool
		first    string
	}{
		"the channel is gone":           {integration.ErrGone, true, "failed"},
		"the message is refused":        {integration.ErrRejected, true, "failed"},
		"the channel is gone, no other": {integration.ErrGone, false, "failed"},
		"the chat is away":              {integration.ErrUnavailable, false, "pending"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			bad, good := &refusing{chat: chat{limits: limits}, err: c.err}, &refusing{chat: chat{limits: limits}}
			provider := func(id string, c integration.Instance) integration.Provider {
				return integration.Provider{
					Descriptor: integration.Descriptor{ID: id, Name: id, Kinds: []integration.Kind{integration.Messaging}, Settings: []integration.Setting{{Variable: "SARTOR_X", Required: true}}},
					New:        func(integration.Env, integration.Deps) (integration.Instance, error) { return c, nil },
				}
			}
			w.set = integration.Load([]integration.Provider{provider("bad", bad), provider("good", good)}, func(string) (string, bool) { return "x", true }, integration.Deps{})
			w.routes, w.Troubleshooter = NewRoutes(w.db, w.set), w.server()
			route := to("bad", "ops")
			if c.fallback {
				route.Fallback = &Destination{Integration: "good", Channel: "second"}
			}
			w.route("r", 1, route)

			sender := messages.NewSender(messages.NewStore(w.db, w.set), logr.Discard())
			deliver := func() {
				w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'send-messages'")
				ctx, stop := context.WithTimeout(t.Context(), time.Minute)
				defer stop()
				job := sender.Jobs()[1]
				send := job.Run
				job.Run = func(ctx context.Context, lease *jobs.Lease) error { defer stop(); return send(ctx, lease) }
				jobs.NewRunner(w.db, logr.Discard()).Run(ctx, job)
			}
			w.alert("a", time.Minute)
			w.told()
			deliver()
			assert.Equal(t, 1, w.number("SELECT count(*) FROM messages WHERE key = 'alert/a/bad/ops' AND attempts > 0 AND state = $1", c.first))
			if c.fallback {
				deliver()
				assert.Equal(t, []string{"second: a is wrong"}, good.become(nil), "the second destination hears of it")
			}
			w.look()
			assert.Equal(t, 1, w.number("SELECT count(*) FROM alert_notices"), "it isn't told again")
			assert.Empty(t, bad.become(nil))
			if c.first == "pending" {
				w.exec("UPDATE messages SET next_attempt_at = now()")
				w.exec("DELETE FROM jobs WHERE kind <> 'send-messages'")
				sender = messages.NewSender(messages.NewStore(w.db, w.set), logr.Discard())
				deliver()
				assert.Equal(t, []string{"ops: a is wrong"}, bad.become(nil))
			}
		})
	}
}

// historyOnly is a source without the restarts.
type historyOnly struct{ metrics.Source }

// TestUsage_NoAnswer says why there is no usage. It never looks as if nothing was used.
func TestUsage_NoAnswer(t *testing.T) {
	fails := func(err error) func(w *world) {
		return func(w *world) {
			w.source.GetContainerHistoryFunc = func(ctx context.Context, _ string, _ metrics.Workload, _, _ time.Duration) (map[string]metrics.ContainerHistory, error) {
				if err == nil {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return nil, fmt.Errorf("query: %w", err)
			}
		}
	}
	source := func(src metrics.Source, err error) func(w *world) {
		return func(w *world) {
			w.Metrics = func(context.Context, string, *autoscalingv1alpha1.Tailoring) (metrics.Source, string, error) {
				return src, "", err
			}
		}
	}
	for name, c := range map[string]struct {
		before func(w *world)
		status Status
		says   string
	}{
		"the agent isn't connected": {fails(agents.ErrNotConnected), Unavailable, "isn't connected"},
		"the agent has no metrics":  {fails(agents.ErrNoCapability), NotSupported, "has no metrics"},
		"the agent doesn't answer":  {fails(nil), Unavailable, "didn't answer in time"},
		"the source can't tell":     {fails(metrics.ErrNotSupported), NotSupported, "can't tell the usage"},
		"wrong settings":            {source(nil, &fleet.SourceError{}), Off, ""},
		"no settings":               {source(nil, nil), Off, "isn't set up to read the metrics"},
		"the source fails to open":  {source(nil, agents.ErrNotConnected), Unavailable, "isn't connected"},
		"a kind without known pods": {func(w *world) { w.exec("UPDATE alerts SET kind = 'Rollout', api_group = 'argoproj.io'") }, NotSupported, "only knows the pods of a Rollout after"},
		"an alert from long ago":    {func(w *world) { w.exec("UPDATE alerts SET opened_at = now() - interval '40 days'") }, NotSupported, "too long ago"},
		"no restarts in the source": {func(w *world) { source(historyOnly{w.source}, nil)(w) }, Partial, "don't tell restarts"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.signals(quiet())
			w.timing.query = 300 * time.Millisecond
			w.alert("a", 10*time.Minute)
			c.before(w)
			w.look()
			w.collect()
			u := w.evidence("a").Usage
			assert.Equal(t, c.status, u.Status, u.Message)
			assert.Contains(t, u.Message, c.says)
			if c.status != Partial {
				assert.Empty(t, u.Containers)
			}
		})
	}
}

// Two servers have agents. Each collects only for those that are connected to it, and for
// clusters whose metrics every server can read.
func TestReachable(t *testing.T) {
	w := newWorld(t)
	for i, name := range []string{"here", "there", "central", "away"} {
		w.exec("INSERT INTO clusters (name) VALUES ($1)", name)
		w.exec(`INSERT INTO agents (cluster_id, created_by, registered_at, last_seen_at, snapshot_at, capabilities, metrics_source)
			SELECT id, '{}', now(), CASE WHEN name <> 'away' THEN now() END, now(), ARRAY['query.promql/v1'], CASE WHEN name = 'central' THEN 'central' ELSE 'agent' END FROM clusters WHERE name = $1`, name)
		w.exec("INSERT INTO jobs (kind, key, cluster_id, version) SELECT $1, $2, id, '' FROM clusters WHERE name = $3", evidenceKind, fmt.Sprint(i), name)
	}
	names := func() (list []string) {
		ids, err := w.reachable(t.Context())
		require.NoError(t, err)
		require.NoError(t, w.db.Query(t.Context(), func(rows pgx.Rows) error {
			var name string
			err := rows.Scan(&name)
			list = append(list, name)
			return err
		}, "SELECT name FROM clusters WHERE id = ANY($1) ORDER BY name", ids))
		return list
	}
	assert.Len(t, names(), 4, "without agents every server can")
	w.Clusters, w.Connected = clusters.NewStore(w.db), func() []string { return []string{"here"} }
	assert.Equal(t, []string{"away", "central", "here"}, names(), "one that is away is told as that")
}

func TestDescribe(t *testing.T) {
	object := func(kind clusterchanges.Kind, reason string, fields ...clusterchanges.Field) *clusterchanges.Change {
		return &clusterchanges.Change{Kind: kind, Reason: reason, Object: agentlink.Key{Kind: "Deployment", Namespace: "apps", Name: "web"}, Fields: fields}
	}
	field := func(path string, before, after *string) clusterchanges.Field {
		return clusterchanges.Field{Path: path, Before: before, After: after}
	}
	one, two := ptr.To("1"), ptr.To("2")
	for want, c := range map[string]*clusterchanges.Change{
		"The rollout of Deployment web was completed":          object(clusterchanges.Rollout, completed),
		"The rollout of Deployment web doesn't come to an end": object(clusterchanges.Rollout, "ProgressDeadlineExceeded"),
		"Deployment web was rolled out":                        object(clusterchanges.Rollout, "Started"),
		"Deployment web was rolled out (image of app 1)":       object(clusterchanges.Rollout, "Started", field("spec.template.spec.containers[name=app].image", nil, one)),
		"Deployment web was created (image of app 1)": {Kind: clusterchanges.Rollout, Reason: "Started", Revision: "1", Object: agentlink.Key{Kind: "Deployment", Name: "web"},
			Fields: []clusterchanges.Field{field("spec.template.spec.containers[name=app].image", nil, one)}},
		"Deployment web was deleted":                          object(clusterchanges.Spec, "Deleted"),
		"Deployment web was changed":                          object(clusterchanges.Spec, "", field("spec.replicas", one, one)),
		"Deployment web was changed (replicas none → 2)":      object(clusterchanges.Spec, "", field("spec.replicas", nil, two)),
		"Deployment web was changed (a, b, c, 2 more fields)": object(clusterchanges.Spec, "", field("a", one, two), field("b", one, two), field("c", one, two), field("d", one, two), field("e", one, two)),
		"The agent raised the memory of Deployment web (resources.limits.memory of app 1 → 2)": object(clusterchanges.OOMPatch, "",
			field("spec.template.spec.containers[name=app].resources.limits.memory", one, two)),
	} {
		assert.Equal(t, want, describe(c))
	}
	assert.Equal(t, "3 days", length(80*time.Hour))
	assert.Empty(t, upper(""))
}

// A change of something that can't make pods fail is only possible, and so is one after which
// pods went on to fail as before.
func TestCause_NotTheChange(t *testing.T) {
	t.Run("they failed before", func(t *testing.T) {
		w := newWorld(t)
		w.cluster()
		w.signals(quiet())
		w.change(clusterchanges.KubernetesEvent, 30*time.Minute, "BackOff", "", "[]")
		w.change(clusterchanges.Spec, 20*time.Minute, "", "", image)
		w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "", "[]")
		c := w.investigated().Cause
		assert.Equal(t, Possible, c.Confidence)
		assert.Equal(t, PodsFail, c.Kind)
		assert.Contains(t, strings.Join(c.Reasons, "\n"), "but pods already failed before that")
	})
	t.Run("the agent raised the memory", func(t *testing.T) {
		w := newWorld(t)
		w.cluster()
		w.signals(quiet())
		w.change(clusterchanges.OOMPatch, 11*time.Minute, "", "", `[{"path": "spec.template.spec.containers[name=app].resources.limits.memory", "before": "128Mi", "after": "256Mi"}]`)
		c := w.investigated().Cause
		assert.Equal(t, OutOfMemory, c.Kind)
		assert.Contains(t, c.Summary, "The container app")
		assert.NotEmpty(t, c.Change)
	})
	t.Run("more pods", func(t *testing.T) {
		w := newWorld(t)
		w.cluster()
		w.signals(quiet())
		w.change(clusterchanges.Spec, 14*time.Minute, "", "", `[{"path": "spec.replicas", "before": "1", "after": "2"}]`)
		w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "", "[]")
		assert.Equal(t, Possible, w.investigated().Cause.Confidence)
	})
}

// The metrics only know the last time that a container was killed. A later one doesn't hide
// the one that began the alert.
func TestUsage_KilledAgain(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	killed := func(ago time.Duration) time.Time {
		at := time.Now().Add(-ago).UTC().Truncate(time.Second)
		s := quiet()
		s.OOMKills, s.LastOOMKill = ptr.To[int32](1), &at
		w.signals(s)
		return at
	}
	first := killed(12 * time.Minute)
	before := w.investigated().Cause
	require.Equal(t, OutOfMemory, before.Kind)
	last := killed(time.Minute)
	for range 2 {
		w.exec("UPDATE jobs SET run_at = now()")
		w.collect()
		e := w.evidence("a")
		c := e.Usage.Containers[0]
		assert.True(t, last.Equal(*c.LastOOMKill))
		require.NotNil(t, c.KilledBefore)
		assert.True(t, first.Equal(*c.KilledBefore))
		assert.Equal(t, before.Confidence, e.Cause.Confidence)
		assert.Equal(t, before.Reasons, e.Cause.Reasons)
	}
}
