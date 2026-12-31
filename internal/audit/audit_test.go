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

package audit

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

var somebody = actor.Actor{Kind: actor.APIKey, ID: "k1", Name: "ci", CredentialID: "k1", Origin: actor.OriginAPI}

func eventsOf(t *testing.T, l *Log, q Query) []Event {
	t.Helper()
	if q.Limit == 0 {
		q.Limit = 100
	}
	events, err := l.Events(t.Context(), q)
	require.NoError(t, err)
	return events
}

func ids(events []Event) (list []string) {
	for _, e := range events {
		list = append(list, e.ID)
	}
	return list
}

func record(t *testing.T, db *database.DB, e Event) {
	t.Helper()
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error { return Record(t.Context(), tx, e) }))
}

func TestOperation(t *testing.T) {
	l := NewLog(databasetest.New(t), "home", logr.Discard())
	ctx := actor.Into(t.Context(), somebody)
	object := Object{Type: TypeWorkload, Namespace: "apps", Kind: "Deployment", Name: "web"}
	operation, err := l.Begin(ctx, Event{Action: RecommendationApply, Object: object, Details: map[string]any{"a": 1}})
	require.NoError(t, err)
	gone, cancel := context.WithCancel(ctx)
	cancel() // The client doesn't wait for the answer.
	operation.End(gone, "it broke", map[string]any{"b": []string{"x"}})

	events := eventsOf(t, l, Query{Scope: access.Everything()})
	require.Len(t, events, 2)
	end, start := events[0], events[1]
	assert.Equal(t, Started, start.Result)
	assert.Equal(t, Failed, end.Result)
	assert.Equal(t, "it broke", end.Reason)
	assert.Equal(t, start.OperationID, end.OperationID)
	assert.NotEqual(t, start.ID, end.ID)
	assert.Equal(t, somebody, end.Actor)
	assert.Equal(t, "home", end.Object.Cluster)
	assert.Equal(t, map[string]any{"a": 1.0, "b": []any{"x"}}, end.Details)
}

func TestLog_WithoutDatabase(t *testing.T) {
	var l *Log
	operation, err := l.Begin(t.Context(), Event{})
	require.NoError(t, err)
	operation.End(t.Context(), "", nil)
	l.After(t.Context(), Event{})
}

func TestLog_DatabaseAway(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	db := databasetest.Connect(t, proxy.URL)
	var logged strings.Builder
	l := NewLog(db, "home", funcr.New(func(_, args string) { logged.WriteString(args) }, funcr.Options{}))
	operation, err := l.Begin(t.Context(), Event{Action: RecommendationApply})
	require.NoError(t, err)

	proxy.Cut()
	_, err = l.Begin(t.Context(), Event{Action: RecommendationApply})
	require.ErrorIs(t, err, database.ErrUnavailable, "so nothing is changed")
	operation.End(t.Context(), "", nil)
	l.After(actor.Into(t.Context(), somebody), Event{Action: ArgoCDSync, Details: map[string]any{"token": "ghp_0123456789abcdefghij"}})
	l.flush(t.Context())
	assert.Len(t, l.waiting, 2)
	assert.Contains(t, logged.String(), "argocd.sync")
	assert.NotContains(t, logged.String(), "ghp_0")

	proxy.Restore()
	ctx, stop := context.WithCancel(t.Context())
	stop()
	l.waiting = append(l.waiting, l.waiting[0]) // as when the answer to the first attempt was lost
	l.waiting = append(l.waiting, Event{ID: "evt_bad", Action: ArgoCDSync, Result: "refused by the database"})
	l.Run(ctx) // The server stops. It also saves what still waits.
	require.Eventually(t, func() bool { l.flush(t.Context()); return len(l.waiting) == 0 }, 10*time.Second, 10*time.Millisecond)
	events := eventsOf(t, l, Query{Scope: access.Everything()})
	require.Len(t, events, 3)
	assert.Equal(t, somebody, events[0].Actor)
	assert.Equal(t, events[2].OperationID, events[1].OperationID)

	proxy.Cut()
	l.waiting = make([]Event, maxWaiting)
	l.After(t.Context(), Event{Action: ArgoCDSync})
	assert.Len(t, l.waiting, maxWaiting)
	assert.Contains(t, logged.String(), "too many are waiting")
}

func TestLog_Events(t *testing.T) {
	db := databasetest.New(t)
	l := NewLog(db, "home", logr.Discard())
	now := time.Now().UTC().Truncate(time.Second)
	for _, e := range []Event{
		{ID: "1", Time: now, Action: ChangeOpened, Object: Object{Cluster: "a"}},
		{ID: "3", Time: now.Add(time.Second), Action: ChangeMerged, Object: Object{Cluster: "b"}},
		{ID: "2", Time: now.Add(time.Second), Action: ArgoCDSync, Object: Object{Cluster: "a"}},
		{ID: "4", Time: now.Add(2 * time.Second), Action: APIKeyCreate},
	} {
		record(t, db, e)
		record(t, db, e) // The second time changes nothing.
	}
	for name, test := range map[string]struct {
		q    Query
		want []string
	}{
		"all":           {Query{Scope: access.Everything()}, []string{"4", "2", "3", "1"}},
		"one cluster":   {Query{Scope: access.Exactly([]string{"a"})}, []string{"2", "1"}},
		"empty cluster": {Query{Scope: access.Exactly([]string{""})}, nil},
		"no cluster":    {Query{Scope: access.Exactly([]string{})}, nil},
		"action":        {Query{Scope: access.Everything(), Action: "argocd.sync"}, []string{"2"}},
		"group":         {Query{Scope: access.Exactly([]string{"a", "b"}), Action: "change.*"}, []string{"3", "1"}},
		"no pattern":    {Query{Scope: access.Everything(), Action: "change%"}, nil},
	} {
		assert.Equal(t, test.want, ids(eventsOf(t, l, test.q)), name)
		var paged []string
		q := test.q
		q.Limit = 1
		for {
			page := eventsOf(t, l, q)
			if len(page) == 0 {
				break
			}
			paged = append(paged, page[0].ID)
			q.After = &Position{Time: page[0].Time, ID: page[0].ID}
		}
		assert.Equal(t, test.want, paged, name)
	}
}

func TestRecord_CleansWhatItIsGiven(t *testing.T) {
	db := databasetest.New(t)
	l := NewLog(db, "home", logr.Discard())
	secrets := []string{
		"sartor_" + strings.Repeat("a", 12) + "_" + strings.Repeat("b", 52), "whsec_" + strings.Repeat("Aa+/", 8),
		"ghp_0123456789abcdefghij", "hunter2",
	}
	text := "it failed: " + strings.Join(secrets[:3], " and ") + " at https://user:hunter2@example.com/?token=hunter2"
	type list []map[string]string
	record(t, db, Event{
		Action: ArgoCDSync, Object: Object{Name: "a\x00b\xff" + strings.Repeat("ü", maxName)}, Reason: text + strings.Repeat("x", maxText),
		Details: map[string]any{"nested": list{{"a\x00": text}}, "number": int64(1) << 60},
	})
	record(t, db, Event{Action: ArgoCDSync, Details: map[string]any{"big": strings.Repeat("x", maxDetails)}})
	record(t, db, Event{Action: ArgoCDSync, Details: map[string]any{"channel": make(chan int)}})
	events := eventsOf(t, l, Query{Scope: access.Everything()})
	require.Len(t, events, 3)
	encoded, err := json.Marshal(events)
	require.NoError(t, err)
	for _, secret := range secrets {
		assert.NotContains(t, string(encoded), secret)
	}
	assert.Contains(t, string(encoded), "at https://example.com/")
	assert.Contains(t, events[2].Details, "nested")
	assert.LessOrEqual(t, len(events[2].Object.Name), maxName+len("…"))
	assert.Equal(t, map[string]any{"omitted": "they are too large"}, events[1].Details)
	assert.Equal(t, map[string]any{"omitted": "they can't be encoded"}, events[0].Details)
	assert.Equal(t, actor.Actor{Kind: actor.System, Name: "sartor"}, events[0].Actor)
}

func TestValidPattern(t *testing.T) {
	for pattern, want := range map[string]bool{
		"change.opened": true, "change.*": true, "api_key.*": true, "*": false, "": false, "change": false, "change.x": false, "chan*": false,
	} {
		assert.Equal(t, want, ValidPattern(pattern), pattern)
	}
}
