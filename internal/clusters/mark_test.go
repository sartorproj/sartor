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

package clusters

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

// markFixture has somebody who is signed in.
type markFixture struct {
	*fixture

	mu           sync.Mutex
	logs         []string
	certificates map[string]*x509.Certificate
}

func newMarkFixture(t *testing.T, clusters ...string) *markFixture {
	t.Helper()
	f := &markFixture{fixture: newFixture(t, clusters...), certificates: map[string]*x509.Certificate{}}
	f.Log = funcr.New(func(_, args string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.logs = append(f.logs, args)
	}, funcr.Options{})
	f.exec("INSERT INTO users (id, provider, issuer, subject, name) VALUES ('anna', 'example', 'https://id.example.com', 'anna', 'Anna')")
	f.signIn()
	for _, name := range clusters {
		f.certificates[name] = f.registered(name, "uid-"+name)
	}
	return f
}

func (f *markFixture) one(sql string, into ...any) {
	f.t.Helper()
	require.NoError(f.t, f.db.Query(f.t.Context(), func(rows pgx.Rows) error { return rows.Scan(into...) }, sql))
}

func (f *markFixture) signIn() {
	f.t.Helper()
	f.exec("INSERT INTO sessions (id, secret_hash, user_id, expires_at) VALUES ($1, '', 'anna', now() + interval '1 hour')", rand.Text())
	f.exec("INSERT INTO personal_tokens (id, secret_hash, user_id, name, access, expires_at) VALUES ($1, '', 'anna', 'laptop', 'read', now() + interval '1 hour')", rand.Text())
}

func (f *markFixture) signedIn() bool {
	f.t.Helper()
	var n int
	f.one("SELECT (SELECT count(*) FROM sessions) + (SELECT count(*) FROM personal_tokens)", &n)
	return n > 0
}

// connect opens a session for an agent that keeps a mark.
func (f *markFixture) connect(cluster, mark string) Session {
	f.t.Helper()
	s, err := f.Open(f.t.Context(), SessionStart{Certificate: f.certificates[cluster], ClusterUID: "uid-" + cluster, Instance: "a", Version: "1.4.0",
		ServerVersion: "1.4.0", Address: "192.0.2.1", Transport: "grpc", Server: "server-0", Mark: mark})
	require.NoError(f.t, err)
	return s
}

func (f *markFixture) mark(s Session, held string) string {
	f.t.Helper()
	mark, err := f.NewMark(f.t.Context(), s, held)
	require.NoError(f.t, err)
	return mark
}

// lose does what restoring a backup from before these marks does.
func (f *markFixture) lose(marks ...string) {
	f.t.Helper()
	f.exec("DELETE FROM agent_marks WHERE mark = ANY ($1)", marks)
}

func TestMark_Restored(t *testing.T) {
	for _, connected := range []bool{true, false} {
		f := newMarkFixture(t, "shop", "west")
		s, west := f.connect("shop", ""), f.connect("west", "")
		first := f.mark(s, "")
		second := f.mark(s, first)
		other := f.mark(west, f.mark(west, ""))
		require.True(t, f.signedIn())
		require.Empty(t, f.logs)

		f.lose(second, other)
		if connected {
			f.mark(s, second)
		} else {
			f.connect("shop", second)
		}
		assert.False(t, f.signedIn())
		assert.Contains(t, f.problems("shop"), ProblemDatabaseRestored)
		require.Len(t, f.logs, 1)
		assert.Contains(t, f.logs[0], `"cluster"="shop"`)
		var by, sessions string
		f.one(`SELECT details->>'noticedBy', details->>'sessions' FROM audit_events
			WHERE action = 'session.end_all'`, &by, &sessions)
		assert.Equal(t, "shop", by)
		assert.Equal(t, "1", sessions)

		// The next agent notices the same restore, and changes nothing for people.
		f.signIn()
		f.connect("west", other)
		assert.True(t, f.signedIn())
		assert.Contains(t, f.problems("west"), ProblemDatabaseRestored)
		assert.Len(t, f.logs, 1)

		// Another restore counts again.
		west = f.connect("west", other)
		third := f.mark(west, other)
		f.lose(third)
		f.connect("west", third)
		assert.False(t, f.signedIn())
		assert.Len(t, f.logs, 2)
	}
}

// TestAttack_Mark has agents that say something else than what they were given last. Their
// own cluster is compared with Git again, but nobody is signed out.
func TestAttack_Mark(t *testing.T) {
	f := newMarkFixture(t, "shop", "west")
	s, west := f.connect("shop", ""), f.connect("west", "")
	first := f.mark(s, "")
	current := f.mark(s, first)
	other := f.mark(west, "")
	f.lose(other)
	var key []byte
	f.one("SELECT mark_key FROM sign_in", &key)
	issued, rest, _ := strings.Cut(current, ".")
	for name, mark := range map[string]string{
		"random":              rand.Text(),
		"no signature":        issued + "." + rand.Text(),
		"only dots":           "...",
		"another cluster":     other,
		"changed time":        "9" + issued[1:] + "." + rest,
		"added to it":         current + "0",
		"cut":                 current[:len(current)-1],
		"signed without key":  signMark(nil, s.cluster, "9"+issued[1:]+"."+rand.Text()),
		"signed, not a time":  signMark(key, s.cluster, rand.Text()),
		"upper case":          strings.ToUpper(current),
		"only the signature":  current[strings.LastIndexByte(current, '.'):],
		"text of a signature": current[strings.LastIndexByte(current, '.')+1:],
	} {
		t.Run(name, func(t *testing.T) {
			f.exec("DELETE FROM agent_problems")
			s := f.connect("shop", mark)
			assert.Contains(t, f.problems("shop"), ProblemDatabaseRestored)
			f.mark(s, mark+"x")
			assert.True(t, f.signedIn())
			assert.Empty(t, f.logs)
		})
	}

	t.Run("a mark that is so old that it was deleted", func(t *testing.T) {
		f.exec("UPDATE agent_marks SET created_at = now() - interval '401 days' WHERE mark = $1", first)
		s := f.connect("shop", current)
		current = f.mark(s, current)
		f.connect("shop", first)
		assert.True(t, f.signedIn())
		assert.Empty(t, f.logs)
	})
	t.Run("several marks from after the backup", func(t *testing.T) {
		s := f.connect("shop", current)
		a := f.mark(s, current)
		b := f.mark(s, a)
		c := f.mark(s, b)
		f.lose(a, b, c)
		f.connect("shop", b)
		require.False(t, f.signedIn(), "the restore")
		f.signIn()
		for _, mark := range []string{c, a, b, c} {
			f.connect("shop", mark)
		}
		assert.True(t, f.signedIn())
		assert.Len(t, f.logs, 1)
		current = c
	})
	t.Run("a cluster that was removed and added again", func(t *testing.T) {
		s := f.connect("shop", current)
		old := f.mark(s, current)
		require.NoError(t, f.Remove(t.Context(), "shop", actor.Actor{Kind: actor.System}))
		require.NoError(t, f.Create(t.Context(), "shop", creator))
		f.certificates["shop"] = f.registered("shop", "uid-shop")
		f.connect("shop", old)
		assert.True(t, f.signedIn())
		assert.Len(t, f.logs, 1)
	})
	t.Run("all at once", func(t *testing.T) {
		s := f.connect("west", other)
		held := f.mark(s, other)
		lost := f.mark(s, held)
		f.lose(lost)
		n := len(f.logs)
		var all sync.WaitGroup
		for range 8 {
			all.Go(func() {
				_, err := f.NewMark(t.Context(), s, lost)
				assert.NoError(t, err)
			})
		}
		all.Wait()
		assert.False(t, f.signedIn())
		assert.Len(t, f.logs, n+1)
	})
}

// TestMark_RestoredHalfDone lets the database refuse each statement, and loses it at every message, while an
// agent proves that it was restored. Either all sessions end and it is known why, or the next try notices it again.
func TestMark_RestoredHalfDone(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	f := &markFixture{fixture: fixtureFor(t, databasetest.Connect(t, proxy.URL), "shop"), certificates: map[string]*x509.Certificate{}}
	f.exec("INSERT INTO users (id, provider, issuer, subject, name) VALUES ('anna', 'example', 'https://id.example.com', 'anna', 'Anna')")
	f.signIn()
	f.certificates["shop"] = f.registered("shop", "uid-shop")
	s := f.connect("shop", "")
	held := f.mark(s, "")
	lost := f.mark(s, held)
	f.lose(lost)
	stored := func() (all string) {
		for _, table := range []string{"sessions", "personal_tokens", "sign_in", "agent_marks", "audit_events"} {
			var text string
			f.one("SELECT coalesce(string_agg(r::text, ' ' ORDER BY r::text), '') FROM "+table+" r", &text)
			all += table + text
		}
		return all
	}
	before := stored()

	f.exec("CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$")
	for _, statement := range []string{"INSERT ON agent_marks", "UPDATE ON sign_in", "DELETE ON sessions", "DELETE ON personal_tokens",
		"INSERT ON audit_events", "UPDATE ON tailoring_status", "DELETE ON agent_marks"} {
		_, table, _ := strings.Cut(statement, " ON ")
		f.exec("CREATE TRIGGER refuse BEFORE " + statement + " FOR EACH STATEMENT EXECUTE FUNCTION refuse()")
		mark, err := f.NewMark(t.Context(), s, lost)
		require.ErrorContains(t, err, "refused", statement)
		assert.Empty(t, mark, statement)
		assert.Equal(t, before, stored(), statement)
		f.exec("DROP TRIGGER refuse ON " + table)
	}
	for n := 1; ; n++ {
		require.Less(t, n, 100)
		f.exec("SELECT 1") // so that there is a connection
		proxy.CutAt(n)
		_, err := f.NewMark(t.Context(), s, lost)
		proxy.Restore()
		if err == nil {
			require.Greater(t, n, 7)
			break
		}
		require.ErrorIs(t, err, database.ErrUnavailable, n)
		require.Equal(t, before, stored(), n)
	}
	assert.False(t, f.signedIn())
	var events int
	f.one("SELECT count(*) FROM audit_events WHERE action = 'session.end_all'", &events)
	assert.Equal(t, 1, events)
}

// TestMark_RestoredWhileRemoving has somebody who removes another cluster while an agent proves that the database was
// restored. The removal checks the session last, and neither waits for the other forever.
func TestMark_RestoredWhileRemoving(t *testing.T) {
	f := newMarkFixture(t, "shop", "hub")
	s := f.connect("shop", "")
	lost := f.mark(s, f.mark(s, ""))
	f.lose(lost)
	f.exec(`INSERT INTO cluster_objects (cluster_id, api_group, kind, namespace, name, version, hash, content, memory)
		SELECT id, 'autoscaling.sartorproj.io', 'Tailoring', 'web', 'api', 'v1alpha1', '', '{"spec":{"target":{"cluster":"shop"}}}', '{}' FROM clusters WHERE name = 'hub'`)
	f.exec(`INSERT INTO tailoring_status (cluster_id, namespace, name, uid, status, git_checked_at)
		SELECT id, 'web', 'api', '', '{}', now() FROM clusters WHERE name = 'hub'`)

	noticed := make(chan error, 1)
	waits := func() bool {
		var waiting bool
		f.one("SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')", &waiting)
		return waiting
	}
	ctx := database.WithCheck(t.Context(), func(ctx context.Context, tx pgx.Tx) error {
		go func() {
			_, err := f.NewMark(t.Context(), s, lost)
			noticed <- err
		}()
		require.Eventually(t, waits, 10*time.Second, 10*time.Millisecond)
		tag, err := tx.Exec(ctx, "SELECT FROM sessions FOR KEY SHARE")
		assert.EqualValues(t, 1, tag.RowsAffected())
		return err
	})
	require.NoError(t, f.Remove(ctx, "hub", actor.Actor{Kind: actor.System}))
	require.NoError(t, <-noticed)
	assert.False(t, f.signedIn())
}

// TestMark_Key checks that each database has its own.
func TestMark_Key(t *testing.T) {
	a, b := newMarkFixture(t, "shop"), newMarkFixture(t, "shop")
	var one, two []byte
	a.one("SELECT mark_key FROM sign_in", &one)
	b.one("SELECT mark_key FROM sign_in", &two)
	assert.Len(t, one, 32)
	assert.NotEqual(t, one, two)
	assert.WithinDuration(t, time.Now(), func() time.Time {
		at, ok := issuedAt(one, a.connect("shop", "").cluster, a.mark(a.connect("shop", ""), ""))
		require.True(t, ok)
		return at
	}(), time.Minute)
}
