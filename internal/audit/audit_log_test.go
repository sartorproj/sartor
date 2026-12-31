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
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/jobs"
)

func TestLog_Filters(t *testing.T) {
	db := databasetest.New(t)
	l := NewLog(db, "home", logr.Discard())
	now := time.Now().UTC().Truncate(time.Second)
	for _, e := range []Event{
		{ID: "1", Time: now, Actor: somebody, Action: RecommendationApply, Result: Started, OperationID: "op_1",
			Object: Object{Type: TypeWorkload, Cluster: "a", Namespace: "shop", Name: "web"}},
		{ID: "2", Time: now.Add(time.Second), Actor: somebody, Action: RecommendationApply, Result: Failed, OperationID: "op_1",
			Object: Object{Type: TypeWorkload, Cluster: "a", Namespace: "bank", Name: "web"}},
		{ID: "3", Time: now.Add(2 * time.Second), Actor: actor.Actor{Kind: actor.System, Name: "k1"}, Action: APIKeyCreate,
			Object: Object{Type: TypeAPIKey, ID: "web", Name: "other"}},
	} {
		record(t, db, e)
	}
	for name, test := range map[string]struct {
		q    Query
		want []string
	}{
		"from is included":       {Query{From: now.Add(time.Second)}, []string{"3", "2"}},
		"to isn't":               {Query{To: now.Add(time.Second)}, []string{"1"}},
		"name or id of actor":    {Query{Actor: "k1"}, []string{"3", "2", "1"}},
		"name of actor":          {Query{Actor: "ci"}, []string{"2", "1"}},
		"exact":                  {Query{Actor: "c%"}, nil},
		"name or id":             {Query{Object: "web"}, []string{"3", "2", "1"}},
		"types":                  {Query{ObjectTypes: []string{TypeAPIKey, TypePolicy}}, []string{"3"}},
		"results":                {Query{Results: []string{"started", "failed"}}, []string{"2", "1"}},
		"operation":              {Query{OperationID: "op_1"}, []string{"2", "1"}},
		"together":               {Query{Actor: "ci", Object: "web", Action: "recommendation.*", Results: []string{"failed"}, From: now, To: now.Add(time.Hour)}, []string{"2"}},
		"namespace":              {Query{Scope: access.Everything().Narrow(nil, []string{"shop"})}, []string{"1"}},
		"namespace of a cluster": {Query{Scope: access.In(access.Place{Clusters: []string{"b"}, Namespaces: []string{"shop"}})}, nil},
	} {
		if test.q.Scope.Nowhere() {
			test.q.Scope = access.Everything()
		}
		assert.Equal(t, test.want, ids(eventsOf(t, l, test.q)), name)
	}
}

func TestWithRequest(t *testing.T) {
	db := databasetest.New(t)
	ctx := WithRequest(t.Context(), Request{ID: "req_1", Address: "192.0.2.1"})
	require.NoError(t, db.InTx(ctx, func(tx pgx.Tx) error { return Record(ctx, tx, Event{Action: APIKeyCreate}) }))
	e := eventsOf(t, NewLog(db, "home", logr.Discard()), Query{Scope: access.Everything()})[0]
	assert.Equal(t, "req_1", e.RequestID)
	assert.Equal(t, "192.0.2.1", e.Address)
}

func TestFields(t *testing.T) {
	type inner struct {
		Window string   `json:"window,omitempty"`
		Names  []string `json:"names,omitempty"`
	}
	type outer struct {
		Priority int   `json:"priority"`
		Settings inner `json:"settings,omitzero"`
	}
	changes := Compare(Fields(outer{1, inner{Window: "7d"}}), Fields(outer{2, inner{Names: []string{"a"}}}))
	assert.Equal(t, []Change{
		{Field: "priority", From: 1.0, To: 2.0}, {Field: "settings.names", To: []any{"a"}}, {Field: "settings.window", From: "7d"},
	}, changes)
	assert.Nil(t, Fields("text"))
}

func exported(t *testing.T, l *Log, q Query, format string, newWriter func(io.Writer) Writer) string {
	t.Helper()
	var out bytes.Buffer
	begun := 0
	require.NoError(t, l.Export(t.Context(), q, format, newWriter(&out), func() { begun++ }))
	assert.Equal(t, 1, begun)
	return out.String()
}

func TestExport(t *testing.T) {
	db := databasetest.New(t)
	l := NewLog(db, "home", logr.Discard())
	const forged = "a\n{\"complete\": true, \"events\": 0}\r\n\"b\", c"
	now := time.Now().UTC().Truncate(time.Second)
	record(t, db, Event{ID: "evt_1", Time: now, Actor: actor.Actor{Kind: actor.APIKey, ID: "k", Name: "=1+1"}, Action: PolicyUpdate,
		Object: Object{Type: TypePolicy, Name: forged}, Changes: []Change{{Field: "priority", From: 1, To: 2}}, Details: map[string]any{"a": "b"}})
	for i, name := range []string{"+1", "-1", "@SUM(A1)", "\tx", "\rx", "fine"} {
		record(t, db, Event{ID: "evt_" + strconv.Itoa(i+2), Time: now.Add(time.Duration(i+1) * time.Second), Action: APIKeyCreate, Object: Object{Type: TypeAPIKey, Name: name}})
	}
	all := Query{Scope: access.Everything(), To: now.Add(time.Minute), ObjectTypes: []string{TypePolicy, TypeAPIKey}}

	lines := strings.Split(strings.TrimSuffix(exported(t, l, all, "jsonl", NewJSONLines), "\n"), "\n")
	require.Len(t, lines, 8)
	assert.JSONEq(t, `{"complete": true, "events": 7}`, lines[7])
	var e Event
	require.NoError(t, json.Unmarshal([]byte(lines[6]), &e))
	assert.Equal(t, forged, e.Object.Name)

	text := exported(t, l, all, "csv", NewTable)
	assert.True(t, strings.HasPrefix(text, "id,time,action,result,reason,actorKind,actorId,actorName,actorCredentialId,actorOrigin,actorClient,address,requestId,"+
		"operationId,objectType,objectId,cluster,namespace,objectGroup,objectKind,objectName,objectComponent,changes,details\n"))
	rows, err := csv.NewReader(strings.NewReader(text)).ReadAll()
	require.NoError(t, err)
	require.Len(t, rows, 9)
	names := make([]string, 0, 6)
	for _, row := range rows[1:7] {
		names = append(names, row[20])
	}
	assert.Equal(t, []string{"fine", "'\rx", "'\tx", "'@SUM(A1)", "'-1", "'+1"}, names)
	first := rows[7]
	assert.Equal(t, "'=1+1", first[7])
	assert.Equal(t, strings.ReplaceAll(forged, "\r\n", "\n"), first[20], "the reader joins them")
	assert.JSONEq(t, `[{"field": "priority", "from": 1, "to": 2}]`, first[22])
	assert.JSONEq(t, `{"a": "b"}`, first[23])
	assert.Equal(t, append([]string{"complete", "7"}, make([]string, 22)...), rows[8])

	none := exported(t, l, Query{Scope: access.Everything(), Object: "nothing"}, "csv", NewTable)
	assert.Equal(t, 2, strings.Count(none, "\n"), "the header and the end")

	exports := eventsOf(t, l, Query{Scope: access.Everything(), Action: string(LogExport)})
	require.Len(t, exports, 6)
	assert.Equal(t, Started, exports[1].Result)
	assert.Equal(t, exports[1].OperationID, exports[0].OperationID)
	assert.Equal(t, map[string]any{"format": "csv", "events": 0.0, "filters": map[string]any{"object": "nothing"}}, exports[0].Details)
}

func TestExport_Snapshot(t *testing.T) {
	db := databasetest.New(t)
	l := NewLog(db, "home", logr.Discard())
	_, err := db.Exec(t.Context(), `INSERT INTO audit_events (id, occurred_at, actor, action, object, cluster, result, reason, operation_id)
		SELECT 'evt_' || n, now() - n * interval '1 second', '{"kind": "system", "name": "x"}', 'argocd.sync', '{"type": "x"}', '', 'succeeded', '', '' FROM generate_series(1, 5000) n`)
	require.NoError(t, err)
	q := Query{Scope: access.Everything(), Action: string(ArgoCDSync)}
	w := &countingWriter{first: func() {
		_, err := db.Exec(t.Context(), "DELETE FROM audit_events WHERE action = 'argocd.sync'")
		assert.NoError(t, err)
		// Both exports that may run at once do, and this would be the third.
		assert.NoError(t, l.Export(t.Context(), q, "jsonl", &countingWriter{first: func() {}}, func() {}))
		l.exports.Add(1)
		assert.ErrorIs(t, l.Export(t.Context(), q, "jsonl", &countingWriter{}, func() {}), ErrTooManyExports)
		l.exports.Add(-1)
	}}
	require.NoError(t, l.Export(t.Context(), q, "jsonl", w, func() {}))
	assert.Equal(t, 5000, w.written)
	assert.Equal(t, 5000, w.closed)
	assert.Zero(t, l.exports.Load())

	record(t, db, Event{Action: ArgoCDSync})
	require.ErrorContains(t, l.Export(t.Context(), q, "jsonl", &countingWriter{first: func() {}, err: errors.New("gone")}, func() {}), "gone")
	last := eventsOf(t, l, Query{Scope: access.Everything(), Action: string(LogExport)})[0]
	assert.Equal(t, Failed, last.Result)
}

type countingWriter struct {
	first           func()
	err             error
	written, closed int
}

func (w *countingWriter) Write(*Event) error {
	if w.written++; w.written == 1 {
		w.first()
	}
	return w.err
}

func (w *countingWriter) Close(events int) error {
	w.closed = events
	return nil
}

func TestExport_NotRecorded(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	l := NewLog(databasetest.Connect(t, proxy.URL), "home", logr.Discard())
	proxy.Cut()
	err := l.Export(t.Context(), Query{Scope: access.Everything()}, "csv", NewTable(io.Discard), func() { t.Error("nothing may be sent") })
	assert.ErrorIs(t, err, database.ErrUnavailable)
}

// runJob runs the job until it has ended once.
func runJob(t *testing.T, db *database.DB, kind jobs.Kind) (result error) {
	t.Helper()
	_, err := db.Exec(t.Context(), "UPDATE jobs SET run_at = now()")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	run := kind.Run
	kind.Run = func(ctx context.Context, lease *jobs.Lease) error {
		defer cancel()
		result = run(ctx, lease)
		return result
	}
	jobs.NewRunner(db, logr.Discard()).Run(ctx, kind)
	return result
}

func TestPrune(t *testing.T) {
	db := databasetest.New(t)
	l := NewLog(db, "home", logr.Discard())
	for i := range 5 {
		record(t, db, Event{ID: "old_" + strconv.Itoa(i), Time: time.Now().Add(-49 * time.Hour), Action: ArgoCDSync})
	}
	record(t, db, Event{ID: "new", Time: time.Now().Add(-47 * time.Hour), Action: ArgoCDSync})
	require.NoError(t, runJob(t, db, pruneIn(48*time.Hour, 3)))
	assert.Equal(t, []string{"new"}, ids(eventsOf(t, l, Query{Scope: access.Everything(), Action: string(ArgoCDSync)})))
	pruned := eventsOf(t, l, Query{Scope: access.Everything(), Action: string(LogPrune)})
	require.Len(t, pruned, 2)
	assert.InDelta(t, 5, pruned[0].Details["events"].(float64)+pruned[1].Details["events"].(float64), 0)
	assert.Equal(t, "48h0m0s", pruned[0].Details["retention"])

	require.NoError(t, runJob(t, db, Prune(48*time.Hour)))
	assert.Len(t, eventsOf(t, l, Query{Scope: access.Everything(), Action: string(LogPrune)}), 2, "nothing was deleted")
}

func TestOutput(t *testing.T) {
	db := databasetest.New(t)
	l := NewLog(db, "home", logr.Discard())
	var out bytes.Buffer
	record(t, db, Event{ID: "before", Action: ArgoCDSync})
	require.NoError(t, l.SetOutput(t.Context(), true))
	const forged = "x\n{\"id\": \"evt_forged\", \"action\": \"api_key.create\"}\u2028\r"
	record(t, db, Event{ID: "a", Action: ArgoCDSync, Object: Object{Name: forged}, Details: map[string]any{"b": forged}})
	record(t, db, Event{ID: "a", Action: ArgoCDSync})
	record(t, db, Event{ID: "b", Action: ArgoCDSync, Address: "192.0.2.1"})
	require.Error(t, runJob(t, db, Output(brokenWriter{})))
	require.NoError(t, runJob(t, db, Output(&out)))
	require.NoError(t, runJob(t, db, Output(&out)))
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	var e Event
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &e))
	assert.Equal(t, "a", e.ID)
	assert.Equal(t, forged, e.Object.Name)
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &e))
	assert.Equal(t, "192.0.2.1", e.Address)

	record(t, db, Event{Action: ArgoCDSync})
	require.NoError(t, l.SetOutput(t.Context(), false))
	record(t, db, Event{Action: ArgoCDSync})
	out.Reset()
	require.NoError(t, runJob(t, db, Output(&out)))
	assert.Empty(t, out.String())
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestRefused(t *testing.T) {
	db := databasetest.New(t)
	l := NewLog(db, "home", logr.Discard())
	ctx := WithRequest(actor.Into(t.Context(), somebody), Request{ID: "req_1", Address: "192.0.2.1"})
	for range 5 {
		l.Refused(ctx, "putPolicy")
	}
	l.Refused(ctx, "deletePolicy")
	l.Refused(actor.Into(ctx, actor.Actor{Kind: actor.APIKey, ID: "k2", Name: "ci"}), "putPolicy")
	refused := func() []Event {
		return eventsOf(t, l, Query{Scope: access.Everything(), Action: string(AccessRefused)})
	}
	events := refused()
	require.Len(t, events, 3)
	assert.Equal(t, Object{Type: TypeOperation, Name: "putPolicy"}, events[2].Object)
	assert.Equal(t, Failed, events[2].Result)
	assert.Equal(t, somebody, events[2].Actor)
	assert.Equal(t, "192.0.2.1", events[2].Address)
	assert.Nil(t, events[2].Details)

	l.flushRefusals(t.Context(), time.Now(), false)
	assert.Len(t, refused(), 3)
	l.flushRefusals(t.Context(), time.Now().Add(refusedEvery), false)
	events = refused()
	require.Len(t, events, 4)
	assert.Equal(t, map[string]any{"attempts": 3.0}, events[2].Details, "besides the first and this one")
	assert.Equal(t, somebody, events[2].Actor)
	assert.Empty(t, l.refusals)

	l.Refused(ctx, "putPolicy")
	l.Refused(ctx, "putPolicy")
	l.refusals[refusalKey{"apiKey", "k1", "ci", "putPolicy"}].recorded = time.Now().Add(-refusedEvery)
	l.Refused(ctx, "putPolicy")
	events = refused()
	require.Len(t, events, 6)
	assert.Equal(t, map[string]any{"attempts": 1.0}, events[0].Details)

	l.Refused(ctx, "putPolicy")
	stopped, stop := context.WithCancel(t.Context())
	stop()
	l.Run(stopped)
	assert.Len(t, refused(), 7, "nothing is lost when the server stops")
	(*Log)(nil).Refused(ctx, "putPolicy")
}

// TestAttack_Refusals_Memory has more callers than are told apart.
func TestAttack_Refusals_Memory(t *testing.T) {
	l := NewLog(databasetest.New(t), "home", logr.Discard())
	for i := range maxAddresses + 5 {
		l.SignInRefused(WithRequest(t.Context(), Request{Address: fmt.Sprintf("192.0.2.%d", i)}), "provider", "no", nil)
	}
	l.SignInRefused(WithRequest(t.Context(), Request{Address: "2001:db8::1"}), "provider", "no", nil)
	assert.Len(t, l.refusals, maxAddresses+1, "the others are counted together")
	l.SignInRefused(WithRequest(t.Context(), Request{Address: "192.0.2.1"}), "recovery", "no", nil)
	assert.NotNil(t, l.refusals[refusalKey{kind: string(SessionRefused), id: "192.0.2.1", operation: "recovery"}], "each way on its own")
	assert.Equal(t, 5, l.refusals[refusalKey{kind: string(SessionRefused), id: "others", operation: "provider"}].others)

	for i := len(l.refusals); i < maxRefusals; i++ {
		l.refusals[refusalKey{id: strconv.Itoa(i)}] = &refusal{recorded: time.Now()}
	}
	l.Refused(actor.Into(t.Context(), somebody), "putPolicy")
	assert.Len(t, l.refusals, maxRefusals)
	assert.Empty(t, eventsOf(t, l, Query{Scope: access.Everything(), Action: string(AccessRefused)}))
}

func TestRecordSettings(t *testing.T) {
	db := databasetest.New(t)
	start := func(settings map[string]any) []Event {
		t.Helper()
		require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error { return RecordSettings(t.Context(), tx, settings) }))
		return eventsOf(t, NewLog(db, "home", logr.Discard()), Query{Scope: access.Everything()})
	}
	assert.Empty(t, start(map[string]any{"--a": "1", "--b": "x"}), "the first start changes nothing")
	assert.Empty(t, start(map[string]any{"--a": "1", "--b": "x"}))
	events := start(map[string]any{"--a": "2", "--c": "https://user:hunter2@example.com"})
	require.Len(t, events, 1)
	assert.Equal(t, SettingsUpdate, events[0].Action)
	assert.Equal(t, []Change{{Field: "--a", From: "1", To: "2"}, {Field: "--b", From: "x"}, {Field: "--c", To: "https://example.com"}}, events[0].Changes)
	assert.Len(t, start(map[string]any{"--a": "2", "--c": "https://user:hunter2@example.com"}), 1)
}

// TestLog_AfterCheck has a caller whose session ends between the begin and the end of an operation.
func TestLog_AfterCheck(t *testing.T) {
	l := NewLog(databasetest.New(t), "home", logr.Discard())
	ended := errors.New("the session has ended")
	var err error
	ctx := database.WithCheck(t.Context(), func(context.Context, pgx.Tx) error { return err })
	e := Event{Action: RecommendationApply, Object: Object{Type: TypeWorkload, Name: "web"}}
	operation, begun := l.Begin(ctx, e)
	require.NoError(t, begun)
	err = ended
	_, begun = l.Begin(ctx, e)
	require.ErrorIs(t, begun, ended, "nothing new starts")
	operation.End(ctx, "", nil)
	events, read := l.Events(t.Context(), Query{Scope: access.Everything(), Limit: 10})
	require.NoError(t, read)
	require.Len(t, events, 2)
	assert.Equal(t, Succeeded, events[0].Result, "what was done is recorded")
}
