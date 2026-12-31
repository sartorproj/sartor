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

package agents

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/visible"
)

func recorded(name string, at time.Time) *agentv1.RecordedChange {
	return &agentv1.RecordedChange{
		Id: uuid.NewString(), At: timestamppb.New(at), Kind: agentv1.ChangeKind_CHANGE_KIND_ROLLOUT, Count: 1,
		Object: &agentv1.ObjectKey{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: name},
	}
}

func batchOf(since time.Time, changes ...*agentv1.RecordedChange) *agentv1.ConnectRequest {
	b := &agentv1.ChangeBatch{Changes: changes}
	if !since.IsZero() {
		b.RecordingSince = timestamppb.New(since)
	}
	return &agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_ChangeBatch{ChangeBatch: b}}
}

func (f *fixture) changes() (out []string) {
	f.t.Helper()
	list, err := clusterchanges.List(f.t.Context(), f.db, clusterchanges.Query{
		Scope: visible.Everything(), Since: time.Unix(0, 0), Before: time.Now().Add(time.Hour), Limit: 100,
	})
	require.NoError(f.t, err)
	for _, c := range list {
		out = append(out, c.Object.Name)
	}
	return out
}

func (a *agent) recorderSettings() *agentv1.RecorderSettings {
	a.t.Helper()
	s := a.receive().GetRecorderSettings()
	require.NotNil(a.t, s)
	return s
}

func TestHub_Changes(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	hello := helloOf("shop", "1.4.0", agentlink.CapabilityChanges)
	a := f.connect(r, config, false, hello)
	a.welcome()
	assert.Nil(t, a.recorderSettings().GetKnownUntil())
	now := time.Now().UTC().Truncate(time.Millisecond)
	first := recorded("web", now.Add(-time.Minute))
	long := recorded("long", now.Add(-2*time.Minute))
	long.Message = "a\x00" + strings.Repeat("ü", 5000)
	bad := recorded("bad", now)
	bad.Id = "none"
	a.store(batchOf(now.Add(-time.Hour), first, long, bad))
	a.store(batchOf(now.Add(-time.Hour), first))
	assert.Equal(t, []string{"web", "long"}, f.changes(), "each once, without what can't be read")

	require.NoError(t, a.stream.CloseSend())
	a = f.connect(r, config, false, hello)
	a.welcome()
	assert.Equal(t, now.Add(-time.Minute), a.recorderSettings().GetKnownUntil().AsTime())
}

// One change that the database can't keep doesn't stop the others, or the agent would send
// it forever.
func TestHub_LeavesOutChangesThatAreRefused(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	a := f.connect(r, f.register(r, "shop"), false, helloOf("shop", "1.4.0", agentlink.CapabilityChanges))
	a.welcome()
	a.recorderSettings()
	_, err := f.db.Exec(t.Context(), "ALTER TABLE cluster_changes ADD CHECK (object_name <> 'refused')")
	require.NoError(t, err)
	now := time.Now()
	a.store(batchOf(now.Add(-time.Hour), recorded("a", now.Add(-time.Minute)), recorded("refused", now.Add(-2*time.Minute)), recorded("b", now.Add(-3*time.Minute))))
	assert.Equal(t, []string{"a", "b"}, f.changes())
	var gaps []clusterchanges.Gap
	require.NoError(t, f.db.InSnapshot(t.Context(), func(db database.Reader) (err error) {
		q := clusterchanges.Query{Scope: visible.Everything(), Clusters: []string{"shop"}, Since: now.Add(-30 * time.Minute), Before: now.Add(time.Minute)}
		gaps, err = clusterchanges.Gaps(t.Context(), db, q, "", now)
		return err
	}))
	require.Len(t, gaps, 1, "nobody may think that everything is there")
	assert.Equal(t, clusterchanges.Refused, gaps[0].Reason)
	assert.EqualValues(t, 1, gaps[0].Dropped)
	assert.Equal(t, []clusterchanges.Kind{clusterchanges.Rollout}, gaps[0].Kinds)
	assert.WithinDuration(t, now.Add(-2*time.Minute), *gaps[0].From, time.Millisecond)
	a.store(batchOf(now.Add(-time.Hour), recorded("c", now.Add(-4*time.Minute))))
	assert.Equal(t, []string{"a", "b", "c"}, f.changes())
}

func TestHub_ChangesDuringDatabaseOutage(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	f := newFixture(t, proxy.URL)
	r := f.replica(testTiming)
	a := f.connect(r, f.register(r, "shop"), false, helloOf("shop", "1.4.0", agentlink.CapabilityChanges))
	a.welcome()
	a.recorderSettings()
	proxy.Cut()
	now := time.Now()
	for i := range 3 {
		a.send(batchOf(now.Add(-time.Hour), recorded(fmt.Sprint("web-", i), now.Add(-time.Minute*time.Duration(i+1)))))
	}
	time.Sleep(time.Second)
	restored := time.Now()
	proxy.Restore()
	for want := range uint64(3) {
		require.Equal(t, want+1, a.receive().GetAck().GetNumber())
	}
	assert.Equal(t, []string{"web-0", "web-1", "web-2"}, f.changes())
	var heard time.Time
	require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&heard) }, "SELECT last_batch_at FROM recorders"))
	assert.Less(t, heard, restored, "they came before the database was there again")
}
