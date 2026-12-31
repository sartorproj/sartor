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

package record

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/visible"
)

// server stores what recorders send.
type server struct {
	t       *testing.T
	db      *database.DB
	cluster int64
	number  uint64
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{t: t, db: databasetest.New(t)}
	require.NoError(t, s.db.InTx(t.Context(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(t.Context(), "INSERT INTO clusters (name) VALUES ('east') RETURNING id").Scan(&s.cluster); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), "INSERT INTO agents (cluster_id, capabilities, registered_at, created_by) VALUES ($1, $2, now(), '{}')",
			s.cluster, []string{agentlink.CapabilityChanges})
		return err
	}))
	return s
}

func (s *server) store(m *agentv1.ChangeBatch, at time.Time) {
	s.t.Helper()
	b := clusterchanges.BatchOf(m, at)
	require.NoError(s.t, s.db.InTx(s.t.Context(), func(tx pgx.Tx) error { return b.Save(s.t.Context(), tx, s.cluster) }))
}

// sync stores one batch of r, if there is one.
func (s *server) sync(r *tester, size int) {
	s.t.Helper()
	s.number++
	if b, _ := r.Next(size, s.number); b != nil {
		s.store(b, r.clock)
		r.Confirmed(s.number)
	}
}

// known returns the changes and gaps of the hour before now in short.
func (s *server) known(now time.Time) (changes, gaps []string) {
	s.t.Helper()
	q := clusterchanges.Query{Scope: visible.Everything(), Since: now.Add(-time.Hour), Before: now.Add(time.Second), Limit: 100}
	list, err := clusterchanges.List(s.t.Context(), s.db, q)
	require.NoError(s.t, err)
	for _, c := range list {
		changes = append(changes, fmt.Sprint(c.At.UTC().Format("15:04:05 "), c.Kind, " ", c.Object.Name))
	}
	found, err := clusterchanges.Gaps(s.t.Context(), s.db, q, "", now)
	require.NoError(s.t, err)
	at := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.UTC().Format("15:04:05")
	}
	for _, g := range found {
		if g.Cluster == "east" && g.Reason != clusterchanges.Off {
			gaps = append(gaps, fmt.Sprintf("%s-%s %s %v", at(g.From), at(g.To), g.Reason, g.Kinds))
		}
	}
	return changes, gaps
}

const settings = `{apiVersion: v1, kind: ConfigMap, metadata: {name: settings, namespace: shop}, data: {a: x, b: x}}`

// A change of something that changes again and again is held for some time.
func TestServer_RestartLosesHeldChange(t *testing.T) {
	s, r := newServer(t), newTester(t, true)
	r.listed(parse(t, settings))
	s.sync(r, 1<<20)
	r.see(edit(t, settings, "a: x", "a: y"))
	r.clock = r.clock.Add(time.Minute)
	r.see(edit(t, settings, "a: x", "a: y", "b: x", "b: y"))
	for range 2 {
		r.flush()
		s.sync(r, 1<<20)
		r.clock = r.clock.Add(time.Minute)
	}
	changes, gaps := s.known(r.clock)
	assert.Equal(t, []string{"12:00:00 config settings"}, changes)
	assert.Empty(t, gaps, "the other one can still come")
	_, gaps = s.known(r.clock.Add(10 * time.Minute))
	assert.Equal(t, []string{"12:01:00-12:02:00 agentAway [config]", "12:02:00- agentAway []"}, gaps, "but not without the agent")

	next := newTester(t, true)
	next.clock = r.clock.Add(10 * time.Second)
	next.since = next.clock
	next.listed(edit(t, settings, "a: x", "a: y", "b: x", "b: y"))
	s.sync(next, 1<<20)
	_, gaps = s.known(next.clock)
	assert.Equal(t, []string{"12:01:00-12:02:00 agentAway [config]", "12:02:00-12:03:10 agentAway []"}, gaps)
}

func TestServer_HeldChangeComes(t *testing.T) {
	s, r := newServer(t), newTester(t, true)
	r.listed(parse(t, settings))
	r.see(edit(t, settings, "a: x", "a: y"))
	s.sync(r, 1<<20)
	r.clock = r.clock.Add(time.Minute)
	r.see(edit(t, settings, "a: x", "a: y", "b: x", "b: y"))
	r.flush()
	s.number++
	batch, _ := r.Next(1<<20, s.number)
	require.NotNil(t, batch, "the server hears at once that something is held")
	s.store(batch, r.clock)
	r.clock = r.clock.Add(time.Second)
	batch, _ = r.Next(1<<20, s.number+1)
	assert.Nil(t, batch, "but only once")
	r.clock = r.clock.Add(repeatWithin)
	r.flush()
	s.sync(r, 1<<20)
	changes, gaps := s.known(r.clock)
	assert.Equal(t, []string{"12:01:00 config settings", "12:00:00 config settings"}, changes)
	assert.Empty(t, gaps)
}

func TestServer_RestartLosesPartOfBuffer(t *testing.T) {
	s, r := newServer(t), newTester(t, false)
	r.listed()
	s.sync(r, 1<<20)
	for _, name := range []string{"a", "b", "c", "d"} { // the server is away
		r.clock = r.clock.Add(10 * time.Minute)
		r.put(changeOf(spec, r.clock, nodeKey(name), nil))
	}
	r.Connected()
	s.sync(r, 100)
	next := newTester(t, false)
	next.clock = r.clock.Add(10 * time.Second)
	next.since = next.clock
	next.listed()
	s.sync(next, 1<<20)
	changes, gaps := s.known(next.clock)
	assert.Equal(t, []string{"12:10:00 spec a"}, changes)
	assert.Equal(t, []string{"12:20:00-12:40:00 agentAway [spec]", "12:40:00-12:40:10 agentAway []"}, gaps)
}

func TestServer_ClockOfAgentIsAhead(t *testing.T) {
	s, r := newServer(t), newTester(t, true)
	now := r.clock
	r.clock = r.clock.Add(time.Hour)
	r.since = r.clock
	r.listed()
	batch, _ := r.Next(1<<20, 1)
	s.store(batch, now)
	r.of("Node").Watching(false)
	for i := range 3 {
		r.clock, now = r.clock.Add(10*time.Minute), now.Add(10*time.Minute)
		batch, _ = r.Next(1<<20, uint64(i+2))
		s.store(batch, now)
	}
	_, gaps := s.known(now)
	assert.Equal(t, []string{"12:10:00- watchFailed [node]"}, gaps, "since the server heard of it")
	r.of("Node").Listed(nil)
	batch, _ = r.Next(1<<20, 5)
	s.store(batch, now)
	_, gaps = s.known(now)
	assert.Equal(t, []string{"11:59:59-12:30:00 watchFailed [node]"}, gaps, "as long as it really was, with the last millisecond")
}

func TestServer_ClockOfAgentIsSetBack(t *testing.T) {
	s, r := newServer(t), newTester(t, true)
	r.listed()
	now := r.clock
	batch, _ := r.Next(1<<20, 1)
	s.store(batch, now)
	r.of("Node").Watching(false)
	r.clock, now = r.clock.Add(10*time.Minute), now.Add(10*time.Minute)
	batch, _ = r.Next(1<<20, 2)
	s.store(batch, now)
	r.clock = r.clock.Add(-time.Hour)
	r.of("Node").Listed(nil)
	batch, _ = r.Next(1<<20, 3)
	s.store(batch, now)
	_, gaps := s.known(now)
	assert.Equal(t, []string{"12:00:00-12:10:00 watchFailed [node]"}, gaps)
}
