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

package signin_test

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

const (
	bob        = "usr_bob"
	insertRule = `INSERT INTO access_rules (name, subject_type, subject_provider, subject_id, role, clusters, namespaces, created_by, updated_by, description) VALUES `
	system     = `'{"kind": "system", "name": "test"}', '{"kind": "system", "name": "test"}', ''`
)

// newRights returns a server that knows bob, who is in the group shop and has no rules yet.
func newRights(t *testing.T) (*signin.Service, *database.DB, *signintest.Provider) {
	t.Helper()
	return newRightsWith(t, func(signintest.Settings, *signintest.Provider) {})
}

func newRightsWith(t *testing.T, change func(signintest.Settings, *signintest.Provider)) (*signin.Service, *database.DB, *signintest.Provider) {
	t.Helper()
	db, p := databasetest.New(t), signintest.NewProvider(t, "main")
	settings := signintest.NewSettings(t, p)
	change(settings, p)
	s, err := signin.New(signin.Options{File: settings.File, Dir: settings.Dir, DB: db, Audit: audit.NewLog(db, "home", logr.Discard()), Log: logr.Discard()})
	require.NoError(t, err)
	exec(t, db, "INSERT INTO users (id, provider, issuer, subject, name, groups) VALUES ($1, 'main', $2, 'bob', 'Bob', '{shop}')", bob, p.URL)
	return s, db, p
}

// newSCIMRights is newRights with an identity provider that has sent bob and his group over SCIM.
func newSCIMRights(t *testing.T) (*signin.Service, *database.DB) {
	t.Helper()
	s, db, p := newRightsWith(t, func(s signintest.Settings, p *signintest.Provider) { s.UseSCIM(t, p) })
	exec(t, db, "UPDATE users SET scim_profile = '{}'")
	exec(t, db, "INSERT INTO scim_groups (id, provider, issuer, name) VALUES ('grp_shop', 'main', $1, 'Shop'), ('grp_others', 'main', $1, 'Others')", p.URL)
	exec(t, db, "INSERT INTO scim_group_members (group_id, user_id) VALUES ('grp_shop', $1)", bob)
	exec(t, db, "INSERT INTO scim_providers (provider) VALUES ('main')")
	return s, db
}

func exec(t *testing.T, db *database.DB, sql string, args ...any) {
	t.Helper()
	_, err := db.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

func may(t *testing.T, s *signin.Service, db *database.DB, user string, a access.Action, cluster, namespace string) (ok bool) {
	t.Helper()
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) (err error) {
		ok, err = s.May(t.Context(), tx, user, a, cluster, namespace)
		return err
	}))
	return ok
}

func TestMay(t *testing.T) {
	s, db, p := newRights(t)
	assert.True(t, s.Configured())
	assert.False(t, (*signin.Service)(nil).Configured())
	assert.False(t, may(t, nil, db, bob, access.Read, "east", "shop"))
	assert.False(t, may(t, s, db, bob, access.Read, "east", "shop"), "no rule")

	exec(t, db, insertRule+"('shop', 'group', 'main', 'shop', 'operator', '{ea*}', '{shop}', "+system+")")
	assert.True(t, may(t, s, db, bob, access.Write, "east", "shop"))
	for _, place := range [][2]string{{"east", "other"}, {"west", "shop"}, {"east", ""}, {"", ""}} {
		assert.False(t, may(t, s, db, bob, access.Write, place[0], place[1]), place)
	}
	assert.False(t, may(t, s, db, bob, access.Administer, "east", "shop"))
	for _, user := range []string{"", "usr_nobody", "shop", "Bob"} {
		assert.False(t, may(t, s, db, user, access.Read, "east", "shop"), user)
	}

	exec(t, db, "UPDATE users SET groups = '{}'")
	assert.False(t, may(t, s, db, bob, access.Read, "east", "shop"), "no longer in the group")
	exec(t, db, insertRule+"('bob', 'person', 'main', 'usr_bob', 'viewer', NULL, NULL, "+system+")")
	assert.True(t, may(t, s, db, bob, access.Read, "west", ""))
	assert.False(t, may(t, s, db, bob, access.Write, "west", "shop"))
	exec(t, db, "UPDATE users SET groups = $1", []string{signintest.AdminGroup})
	assert.True(t, may(t, s, db, bob, access.Administer, "west", ""))

	exec(t, db, "UPDATE users SET issuer = 'https://old.example.com'")
	assert.False(t, may(t, s, db, bob, access.Read, "west", ""), "the settings don't have this identity provider")
	exec(t, db, "UPDATE users SET issuer = $1, provider = 'other'", p.URL)
	assert.False(t, may(t, s, db, bob, access.Read, "west", ""))
}

// removals take the only right of bob away.
var removals = map[string]string{
	"the rule is deleted":           "DELETE FROM access_rules",
	"the rule gets a weaker role":   "UPDATE access_rules SET role = 'viewer'",
	"the rule is for another group": "UPDATE access_rules SET subject_id = 'others'",
	"the rule is for other places":  "UPDATE access_rules SET clusters = '{west}'",
	"bob leaves the group":          "UPDATE users SET groups = '{others}'",
	"bob is deleted":                "DELETE FROM users",
}

// scimRemovals are more of them when the identity provider uses SCIM.
var scimRemovals = map[string]string{
	"the rule is deleted":              "DELETE FROM access_rules",
	"the rule is for another group":    "UPDATE access_rules SET subject_id = 'grp_others'",
	"bob leaves the group":             "DELETE FROM scim_group_members",
	"the group is deleted":             "WITH g AS (UPDATE scim_groups SET deleted_at = now() WHERE id = 'grp_shop') DELETE FROM scim_group_members",
	"bob is disabled":                  "UPDATE users SET active = false",
	"bob is deleted":                   "UPDATE users SET deleted_at = now()",
	"bob and his groups are gone":      "DELETE FROM users",
	"the group is one of another kind": "UPDATE access_rules SET subject_type = 'group'",
}

// eachRemoval runs test for each of them, with a server where bob has the right to change things.
func eachRemoval(t *testing.T, test func(t *testing.T, s *signin.Service, db *database.DB, removal string)) {
	for name, removal := range removals {
		t.Run(name, func(t *testing.T) {
			s, db, _ := newRights(t)
			exec(t, db, insertRule+"('shop', 'group', 'main', 'shop', 'operator', NULL, NULL, "+system+")")
			test(t, s, db, removal)
		})
	}
	for name, removal := range scimRemovals {
		t.Run("SCIM, "+name, func(t *testing.T) {
			s, db := newSCIMRights(t)
			exec(t, db, insertRule+"('shop', 'scimGroup', 'main', 'grp_shop', 'operator', NULL, NULL, "+system+")")
			test(t, s, db, removal)
		})
	}
}

// TestAttack_May_RemovedFirst asks while a removal isn't committed yet.
// TestAttack_May_DatabaseLost loses the database at every message. Nobody may do anything then.
func TestAttack_May_DatabaseLost(t *testing.T) {
	proxy, p := databasetest.NewProxy(t, databasetest.URL(t)), signintest.NewProvider(t, "main")
	db, settings := databasetest.Connect(t, proxy.URL), signintest.NewSettings(t, p)
	s, err := signin.New(signin.Options{File: settings.File, Dir: settings.Dir, DB: db, Audit: audit.NewLog(db, "home", logr.Discard()), Log: logr.Discard()})
	require.NoError(t, err)
	exec(t, db, "INSERT INTO users (id, provider, issuer, subject, name, groups) VALUES ($1, 'main', $2, 'bob', 'Bob', $3)",
		bob, p.URL, []string{signintest.AdminGroup})
	for n := 1; ; n++ {
		require.Less(t, n, 100)
		exec(t, db, "SELECT 1") // so that there is a connection
		proxy.CutAt(n)
		var asked, ok bool
		var problem error
		err := db.InTx(t.Context(), func(tx pgx.Tx) error {
			asked = true
			ok, problem = s.May(t.Context(), tx, bob, access.Administer, "east", "shop")
			return problem
		})
		proxy.Restore()
		if err == nil {
			require.True(t, ok)
			require.Greater(t, n, 3)
			return
		}
		require.ErrorIs(t, err, database.ErrUnavailable)
		require.Equal(t, asked && problem == nil, ok, "message %d", n)
	}
}

func TestAttack_May_RemovedFirst(t *testing.T) {
	for _, level := range []pgx.TxIsoLevel{pgx.ReadCommitted, pgx.RepeatableRead} {
		t.Run(string(level), func(t *testing.T) {
			eachRemoval(t, func(t *testing.T, s *signin.Service, db *database.DB, removal string) {
				type answer struct {
					ok  bool
					err error
				}
				got := make(chan answer, 1)
				require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error {
					if _, err := tx.Exec(t.Context(), removal); err != nil {
						return err
					}
					go func() {
						var a answer
						a.err = db.InTx(t.Context(), func(tx pgx.Tx) (err error) {
							if _, err := tx.Exec(t.Context(), "SET TRANSACTION ISOLATION LEVEL "+string(level)); err != nil {
								return err
							}
							a.ok, err = s.May(t.Context(), tx, bob, access.Write, "east", "shop")
							return err
						})
						got <- a
					}()
					waitForLock(t, db, tx)
					assert.Empty(t, got)
					return nil
				}))
				a := <-got
				assert.False(t, a.ok)
				if level == pgx.ReadCommitted {
					require.NoError(t, a.err)
				} else {
					require.Error(t, a.err, "its snapshot is older than the removal")
				}
			})
		})
	}
}

// TestAttack_May_RemovedLater removes the right while the transaction that asked isn't done.
func TestAttack_May_RemovedLater(t *testing.T) {
	eachRemoval(t, func(t *testing.T, s *signin.Service, db *database.DB, removal string) {
		removed := make(chan error, 1)
		require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error {
			ok, err := s.May(t.Context(), tx, bob, access.Write, "east", "shop")
			assert.True(t, ok)
			go func() {
				_, err := db.Exec(t.Context(), removal)
				removed <- err
			}()
			waitForLock(t, db, tx)
			assert.Empty(t, removed, "it waits")
			return err
		}))
		require.NoError(t, <-removed)
		assert.False(t, may(t, s, db, bob, access.Write, "east", "shop"))
	})
}

func TestApprovers(t *testing.T) {
	where := func(s *signin.Service) access.Scope {
		t.Helper()
		scope, err := s.Approvers(t.Context())
		require.NoError(t, err)
		return scope
	}
	assert.True(t, where(nil).Nowhere())
	const rule = insertRule + "('shop', 'group', 'main', 'shop', 'approver', '{ea*}', '{shop}', " + system + ")"
	for name, removal := range removals {
		t.Run(name, func(t *testing.T) {
			s, db, p := newRights(t)
			assert.True(t, where(s).Nowhere(), "no rule")
			exec(t, db, insertRule+"('operators', 'group', 'main', 'shop', 'operator', NULL, NULL, "+system+")")
			assert.True(t, where(s).Nowhere(), "an operator can't approve")
			exec(t, db, "DELETE FROM access_rules")
			exec(t, db, rule)
			assert.True(t, where(s).Includes("east", "shop"))
			for _, place := range [][2]string{{"east", "other"}, {"west", "shop"}, {"east", ""}} {
				assert.False(t, where(s).Includes(place[0], place[1]), place)
			}
			exec(t, db, removal)
			assert.False(t, where(s).Includes("east", "shop"))
			exec(t, db, "UPDATE users SET groups = $1", []string{signintest.AdminGroup})
			if name != "bob is deleted" {
				assert.True(t, where(s).All(), "an admin can approve")
				exec(t, db, "UPDATE users SET issuer = $1", p.URL+"/old")
				assert.True(t, where(s).Nowhere(), "the settings don't have this identity provider")
			}
		})
	}
}

// waitForLock returns when somebody waits for what tx has locked.
func waitForLock(t *testing.T, db *database.DB, tx pgx.Tx) {
	t.Helper()
	var pid int
	require.NoError(t, tx.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid))
	require.Eventually(t, func() bool {
		waiting := false
		err := db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&waiting) },
			"SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))", pid)
		return err == nil && waiting
	}, 10*time.Second, 5*time.Millisecond)
}
