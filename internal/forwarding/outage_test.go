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

package forwarding

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/alertlogs"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/troubleshoot"
)

// outage is a server whose connection to the database can be cut at any message.
type outage struct {
	*world
	proxy  *databasetest.Proxy
	server *world
}

func newOutage(t *testing.T) *outage {
	url := databasetest.URL(t)
	o := &outage{proxy: databasetest.NewProxy(t, url)}
	w := &world{T: t, db: databasetest.Connect(t, url), io: newRouter(true), complete: true, logsReady: true}
	w.logs = alertlogs.Excerpt{{From: "web/app", Lines: []string{"one"}}}
	w.with(provider("io", w.io))
	w.run()
	o.world = w
	behind := *w
	behind.db = databasetest.Connect(t, o.proxy.URL)
	behind.queue = (&behind).server()
	o.server = &behind
	return o
}

// runCut has one run in which the connection is lost at the nth message, and tells whether it was.
func (o *outage) runCut(n int) bool {
	o.Helper()
	o.exec("DELETE FROM jobs")
	kind := o.server.queue.Jobs()[1]
	kind.Poll = time.Millisecond
	ctx, cancel := context.WithTimeout(o.Context(), time.Minute)
	defer cancel()
	var started, finished atomic.Bool
	run := kind.Run
	kind.Run = func(ctx context.Context, lease *jobs.Lease) error {
		started.Store(true)
		defer finished.Store(true)
		return run(ctx, lease)
	}
	o.proxy.CutAt(n)
	done := make(chan struct{})
	go func() {
		defer close(done)
		jobs.NewRunner(o.server.db, logr.Discard()).Run(ctx, kind)
	}()
	require.Eventually(o, func() bool { return finished.Load() || o.proxy.IsCut() && !started.Load() }, 30*time.Second, time.Millisecond)
	cut := o.proxy.IsCut()
	cancel()
	<-done
	o.proxy.Restore()
	o.exec("DELETE FROM jobs")
	return cut
}

// Whenever the database goes away, and whatever wasn't saved then, the service has an alert once and
// hears of its end.
func TestDatabaseAway(t *testing.T) {
	type state struct {
		opened int
		open   bool
	}
	fires, over := state{1, true}, state{1, false}
	for name, c := range map[string]struct {
		// before makes what the run with the outage has to do, and after is what happens next.
		before, after func(o *outage, group string)
		// want are the states that the service can be in at the end.
		want []state
	}{
		"fires": {before: func(o *outage, group string) { o.fire(group) }, want: []state{fires}},
		"fires while the service is away": {
			before: func(o *outage, group string) { o.io.fail(integration.ErrUnavailable); o.fire(group) },
			after:  func(o *outage, _ string) { o.io.fail(nil) },
			want:   []state{fires},
		},
		"ends": {before: func(o *outage, group string) { o.fire(group); o.run(); o.end(group) }, want: []state{over}},
		"fires, and ends before the next run": {
			before: func(o *outage, group string) { o.fire(group) },
			after:  func(o *outage, group string) { o.end(group) },
			want:   []state{over, {0, false}}, // It can be over before the service had it.
		},
		"gets worse": {
			before: func(o *outage, group string) { o.fire(group); o.run(); o.fires(group, "critical") },
			want:   []state{fires},
		},
		"is lost, and comes back": {
			before: func(o *outage, group string) {
				o.fire(group)
				o.run()
				o.exec("UPDATE alerts SET state = 'lost', ended_at = now() WHERE title = $1", group)
				o.exec("UPDATE alert_signals SET state = 'lost' WHERE title = $1", group)
				o.run()
				o.fire(group)
			},
			want: []state{fires},
		},
		"fired before the service was set up": {
			before: func(o *outage, group string) { o.exec("DELETE FROM forward_destinations"); o.fire(group) },
			want:   []state{{0, false}},
		},
		"fired before another filter": {
			before: func(o *outage, group string) {
				o.io.wants = func(integration.Severity) bool { return false }
				o.fire(group)
				o.run()
				o.io.wants = nil
				o.exec("UPDATE forward_destinations SET filter = 'another'")
			},
			want: []state{{0, false}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := newOutage(t)
			for n, cut := 1, true; cut; n++ {
				require.Less(t, n, 200)
				group := fmt.Sprint("A", n)
				c.before(o, group)
				cut = o.runCut(n)
				if c.after != nil {
					c.after(o, group)
				}
				for range 2 {
					o.due()
					o.run()
				}
				key := o.text1("SELECT coalesce(max(f.key), '') FROM alert_forwards f JOIN alerts a ON a.id = f.alert_id WHERE a.title = '" + group + "'")
				assert.Contains(t, c.want, state{o.io.opened[key], o.io.open[key]}, "cut at message %d", n)
				if name == "gets worse" {
					assert.Equal(t, integration.Critical, o.io.last.Message.Severity, "cut at message %d", n)
				}
				assert.Empty(t, o.text1("SELECT coalesce(string_agg(state || ' ' || error, ','), '') FROM alert_forwards WHERE state IN ('waiting', 'failed')"), "cut at message %d", n)
				// What is done doesn't come up again in the next round.
				o.exec("UPDATE alerts SET state = 'resolved', ended_at = coalesce(ended_at, now())")
				o.exec("UPDATE alert_signals SET state = 'resolved'")
				o.run()
				assert.False(t, o.io.open[key], "cut at message %d", n)
			}
		})
	}
}

// What can't be read about an alert is no reason to send it without that at once.
func TestDatabaseAway_Evidence(t *testing.T) {
	w := newWorld(t)
	w.fire("A")
	summary := w.queue.Summary
	w.queue.Summary = func(context.Context, string) (*troubleshoot.Summary, error) {
		return nil, errors.New("the database is away")
	}
	for _, kind := range w.queue.Jobs()[1:] {
		require.Error(t, w.do(kind))
	}
	w.nothing()
	w.queue.Summary = summary
	w.run()
	w.expect("firing A 1")
}

// A server that stops ends the request that it began, and another one goes on with the rest.
func TestStop_Between(t *testing.T) {
	w := newWorld(t)
	w.with(provider("io", w.io))
	for i := range 3 {
		w.fire(fmt.Sprint("A", i))
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	w.io.before = func() { stop() }
	kind := w.queue.Jobs()[1]
	jobs.NewRunner(w.db, logr.Discard()).Run(ctx, kind)
	assert.Len(t, w.io.sent(), 1)
	assert.Equal(t, 2, w.status("io").Waiting, "what was sent is known")
	w.runWith(w.server())
	assert.Len(t, w.io.sent(), 2)
	for key, n := range w.io.opened {
		assert.Equal(t, 1, n, key)
	}
}

// A run with much to do ends before its lease does, and the next one goes on.
func TestLongRun(t *testing.T) {
	w := newWorld(t)
	w.with(provider("io", w.io))
	w.fire("A")
	w.fire("B")
	w.queue.timing.run = time.Nanosecond
	w.run()
	assert.Empty(t, w.io.sent())
	w.queue.timing.run = time.Minute
	w.run()
	assert.Len(t, w.io.sent(), 2)
}
