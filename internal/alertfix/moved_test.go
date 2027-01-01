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
package alertfix

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
)

// move says that the alert is about the workload vault in another namespace from now on, and forget
// is what goes with that. TestPlace_FixStaysBehind in package alerts has the real one.
const (
	move   = "UPDATE alerts SET namespace = 'bank', name = 'vault' WHERE id = 'alert'"
	forget = "DELETE FROM alert_fixes WHERE alert_id = 'alert'"
	stop   = "DELETE FROM jobs WHERE kind = 'propose-fix' AND key = 'alert'"
)

var (
	shopOnly = access.In(access.Place{Clusters: []string{"east"}, Namespaces: []string{"shop"}})
	bankOnly = access.In(access.Place{Clusters: []string{"east"}, Namespaces: []string{"bank"}})
)

// gone checks that nothing about the workload web is at the alert, also not after another look.
func (w *world) gone(version string) {
	w.Helper()
	for range 2 {
		x, err := w.Fix(w.Context(), bankOnly, alertID)
		require.NoError(w, err)
		assert.Equal(w, []any{"", "", 0}, []any{x.Version, x.Change, len(x.After)}, "%s: %s", x.Reason, x.Message)
		assert.NotContains(w, x.Message, "killed")
		_, err = w.Propose(w.Context(), bankOnly, alertID, version)
		require.Error(w, err)
		x, err = w.Fix(w.Context(), shopOnly, alertID)
		require.NoError(w, err)
		assert.Nil(w, x, "the alert is elsewhere")
		_, err = w.Propose(w.Context(), shopOnly, alertID, version)
		require.ErrorIs(w, err, pgx.ErrNoRows)
		w.again()
	}
}

func TestMoved(t *testing.T) {
	for name, forgets := range map[string]bool{"fix deleted": true, "fix still there": false} {
		moves := func(w *world) {
			if forgets {
				w.exec(stop)
			}
			w.exec(move)
			if forgets {
				w.exec(forget)
			}
		}
		t.Run(name+", ready", func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			x := w.ready()
			moves(w)
			w.gone(x.Version)
			assert.Zero(t, w.git.Commits())
		})
		t.Run(name+", open", func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			_, err := w.propose(w.Fixer, "somebody", w.ready().Version)
			require.NoError(t, err)
			x := w.fix()
			moves(w)
			w.gone(x.Version)
			prs := w.git.PullRequests()
			require.Len(t, prs, 1)
			assert.Equal(t, provider.StateOpen, prs[0].State)
			assert.Equal(t, 1, w.number("SELECT count(*) FROM changes WHERE state = 'open'"))
		})
		t.Run(name+", waits for Git", func(t *testing.T) {
			t.Parallel()
			var git *faulty
			w := newWorld(t, func(w *world) { git = &faulty{Provider: w.git}; w.provider = git })
			x := w.ready()
			git.set(&net.OpError{Op: "dial", Err: errors.New("connection refused")})
			_, err := w.propose(w.Fixer, "somebody", x.Version)
			require.NoError(t, err)
			moves(w)
			git.set(nil)
			w.exec("UPDATE change_proposals SET waiting_for = jsonb_set(waiting_for, '{until}', to_jsonb(now())) WHERE waiting_for ? 'until'")
			w.exec("UPDATE git_provider_state SET paused_until = now()")
			w.gone(x.Version)
			assert.Zero(t, w.git.Commits())
			// Nobody sends it any more, so it doesn't wait forever.
			w.analyze()
			assert.Zero(t, w.number("SELECT count(*) FROM change_proposals"))
		})
		t.Run(name+", waits for an approval", func(t *testing.T) {
			t.Parallel()
			a := newApproving(t)
			c := a.ask(person(ann))
			x := a.fix()
			moves(a.world)
			a.gone(x.Version)
			assert.Equal(t, c.ID, a.request().ChangeID)
			require.NoError(t, a.decide(bob, true))
			a.apply()
			assert.Len(t, a.git.PullRequests(), 1, "it is for the old workload, as it was approved")
			a.gone(x.Version)
		})
	}
}

// moving says that the alert is about something else while Git is read for the last check.
type moving struct {
	provider.Provider
	once sync.Once
	move func()
}

func (p *moving) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	if p.move != nil {
		p.once.Do(p.move)
	}
	return p.Provider.GetFileContent(ctx, repository, path, ref)
}

func TestMoved_WhileSent(t *testing.T) {
	var git *moving
	w := newWorld(t, func(w *world) { git = &moving{Provider: w.git}; w.provider = git })
	x := w.ready()
	git.move = func() { w.exec(stop); w.exec(move); w.exec(forget) }
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.ErrorIs(t, err, ErrChanged)
	assert.Zero(t, w.git.Commits())
	w.gone(x.Version)
}

// opening says that the alert is about something else when the last check is over.
type opening struct {
	provider.Provider
	move func()
}

func (p *opening) CreatePullRequest(ctx context.Context, req provider.CreatePRRequest) (*provider.PullRequest, error) {
	p.move()
	return p.Provider.CreatePullRequest(ctx, req)
}

// TestMoved_AfterTheLastCheck has a pull request for the old workload, and who asked for it gets that.
func TestMoved_AfterTheLastCheck(t *testing.T) {
	var git *opening
	w := newWorld(t, func(w *world) { git = &opening{Provider: w.git}; w.provider = git })
	x := w.ready()
	git.move = func() { w.exec(stop); w.exec(move); w.exec(forget) }
	c, err := w.propose(w.Fixer, "somebody", x.Version)
	require.NoError(t, err)
	assert.Equal(t, "shop/web", c.Workload.Namespace+"/"+c.Workload.Name)
	assert.Equal(t, 1, c.Record.PRNumber)
	require.Len(t, w.git.PullRequests(), 1)
	w.gone(x.Version)
}

// TestMoved_WhileSaved has a fix that is saved at every moment of a move. Neither may fail, and
// nothing may be left of it.
func TestMoved_WhileSaved(t *testing.T) {
	for name, save := range map[string]func(ctx context.Context, w *world, a *alert) error{
		"worked out": func(ctx context.Context, w *world, a *alert) error { return w.keep(ctx, a, a.row) },
		"sent": func(ctx context.Context, w *world, a *alert) error {
			return w.settle(ctx, a.id, a.row.version, func(r *row) { r.state = Pending })
		},
	} {
		for after := range 3 {
			t.Run(fmt.Sprint(name, " after ", after), func(t *testing.T) {
				t.Parallel()
				w := newWorld(t)
				w.ready()
				a, err := w.read(t.Context(), alertID)
				require.NoError(t, err)
				saved := make(chan error, 1)
				require.NoError(t, w.db.InTx(t.Context(), func(tx pgx.Tx) error {
					for i, sql := range []string{stop, move, forget} {
						if _, err := tx.Exec(t.Context(), sql); err != nil {
							return err
						}
						if i == after {
							go func() { saved <- save(context.WithoutCancel(t.Context()), w, a) }()
							time.Sleep(300 * time.Millisecond) // By then it has what it can get.
						}
					}
					return nil
				}))
				require.NoError(t, <-saved)
				assert.Zero(t, w.number("SELECT count(*) FROM alert_fixes"))
			})
		}
	}
}

// TestVersionOf has two workloads with the same file in Git, such as one of two clusters.
func TestVersionOf(t *testing.T) {
	w := newWorld(t)
	w.ready()
	a, err := w.read(t.Context(), alertID)
	require.NoError(t, err)
	p := &a.row.proposal
	fix, _, err := w.Fleet.AnalyzeFix(t.Context(), *p.For)
	require.NoError(t, err)
	assert.Equal(t, history.Workload{Cluster: "east", Namespace: "shop", Group: "apps", Kind: "Deployment", Name: "web"}, a.Workload)
	of := func(place string) string {
		v, err := versionOf(place, fix.Raised, p.Target, p.Why, p.Shown)
		require.NoError(t, err)
		return v
	}
	assert.Equal(t, a.row.version, of(p.Place))
	assert.NotEqual(t, a.row.version, of("another"))
	require.ErrorIs(t, (&row{version: "other", proposal: *p}).unchanged(fix, nil), fleet.ErrFixChanged)
}
