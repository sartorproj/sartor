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
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/visible"
)

// stored is everything that a delivery or a job can change.
func (f *fixture) stored() string {
	f.t.Helper()
	var all strings.Builder
	for _, table := range []string{"alerts", "alert_signals", "alert_deliveries", "incidents", "audit_events"} {
		require.NoError(f.t, f.db.Query(f.t.Context(), func(rows pgx.Rows) error {
			var text string
			err := rows.Scan(&text)
			all.WriteString(text + "\n")
			return err
		}, "SELECT coalesce(string_agg(r::text, E'\\n' ORDER BY r::text), '') FROM "+table+" r"))
	}
	return all.String()
}

// Whenever the database goes away, nothing is half stored, and the same can be done again.
func TestDatabaseLostAtAnyPoint(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	f := fixtureFor(t, databasetest.Connect(t, proxy.URL))
	ctx := t.Context()
	atAnyPoint := func(name string, job bool, fn func() error) {
		t.Helper()
		saved := false
		for n := 1; ; n++ {
			before := f.stored()
			// Nobody waits this long between two attempts here.
			for _, d := range f.doors {
				*d = *newDoor(d.receiver)
			}
			proxy.CutAt(n)
			err := fn()
			proxy.Restore()
			if saved {
				require.Equal(t, before, f.stored(), "%s, message %d: it was done already", name, n)
			}
			if err == nil {
				require.Greater(t, n, 1, name)
				return
			}
			require.ErrorIs(t, err, database.ErrUnavailable, "%s, message %d", name, n)
			// A job can have saved everything, and then not learn that nothing is left.
			saved = saved || job && before != f.stored()
			if !job {
				require.Equal(t, before, f.stored(), "%s, message %d", name, n)
			}
			require.Less(t, n, 100, name)
		}
	}
	about := func(name, value string) map[string]string {
		return labels("cluster", "east", "namespace", "shop", name, value)
	}
	deliver := func(web, api, gone time.Duration) func() error {
		return func() error {
			return f.send(am, bearer(token), amBody("g", amAlert{"f1", about("deployment", "web"), time.Hour, web}, amAlert{"f2", about("container", "api"), time.Hour, api},
				amAlert{"f3", about("pod", "gone-0"), time.Hour, gone}))
		}
	}
	atAnyPoint("unknown cluster", false, deliver(firing, firing, firing))
	id := f.one().ID

	f.agent("east", true)
	container := map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "api"}}}}}
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.object(groupApps, "v1", kindDeployment, "shop", "api", nil, container)
	atAnyPoint("place", true, func() error { return f.placeAgain(ctx, f.db.InTx) })
	require.Len(t, f.list(), 3)

	atAnyPoint("known cluster", false, func() error {
		return f.send(am, bearer(token), amBody("h", amAlert{"f4", about("container", "api"), time.Hour, firing}))
	})
	atAnyPoint("resolved", false, deliver(0, 0, firing))
	body, err := json.Marshal(integration.Delivery{ID: "1", Signals: []integration.Signal{{Type: integration.IncidentSignal, Fingerprint: "i", State: integration.Firing, Title: "Shop is down"}}})
	require.NoError(t, err)
	atAnyPoint("incident", false, func() error {
		return f.send(signed, http.Header{"Signature": {fmt.Sprint("signed ", len(body))}}, string(body))
	})

	for name, read := range map[string]func(visible.Scope) error{
		"list": func(s visible.Scope) error { _, _, err := f.List(ctx, s, Filter{Limit: 10}); return err },
		"get":  func(s visible.Scope) error { _, err := f.Get(ctx, s, id); return err },
		"incidents": func(visible.Scope) error {
			_, _, err := f.Incidents(ctx, visible.Everything(), Filter{Limit: 10})
			return err
		},
	} {
		atAnyPoint(name, false, func() error { return read(visible.Exactly([]string{"east"})) })
	}

	f.exec("DELETE FROM incidents")
	f.pass(lostAfter + time.Hour)
	atAnyPoint("lost", true, func() error { return f.maintain(ctx, f.db.InTx) })
	for _, a := range f.list() {
		assert.NotEqual(t, "firing", a.State)
	}
}

func TestJobs(t *testing.T) {
	f := newFixture(t)
	f.alertmanager(amBody("old", amAlert{"f1", labels(), time.Hour, 0}))
	f.pass(KeepEnded + time.Hour)
	f.alertmanager(amBody("g", amAlert{"f2", labels("cluster", "east", "namespace", "shop", "deployment", "web"), time.Hour, firing}))
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		jobs.NewRunner(f.db, logr.Discard()).Run(ctx, f.Job(), f.PlaceJob())
	}()
	assert.Eventually(t, func() bool {
		list, _, err := f.List(t.Context(), visible.Everything(), Filter{Limit: 10})
		return err == nil && len(list) == 1 && list[0].Name == "web"
	}, 20*time.Second, 20*time.Millisecond)
	stop()
	<-done
}
