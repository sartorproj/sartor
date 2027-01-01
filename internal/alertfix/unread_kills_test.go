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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/visible"
)

const (
	// allUnread lets every query about kills fail, and sideUnread only the one that says whether
	// the container side was killed. The kill of app is known then.
	allUnread  = "sartor_signal"
	sideUnread = `"oom_memory"`
)

// withSide adds a container that restarted, and that has usage if measured is true.
func withSide(measured bool) func(*world) {
	return func(w *world) {
		pod := &w.workload.Spec.Template.Spec
		side := *pod.Containers[0].DeepCopy()
		side.Name = "side"
		pod.Containers = append(pod.Containers, side)
		_, container, found := strings.Cut(manifest, "- name: app")
		require.True(w, found)
		w.git.SetFile("main", "web.yaml", strings.TrimRight(manifest, "\n")+"\n        - name: side"+container)
		w.side = map[string]float64{"oom_possible": 1, "restarts": 1, "termination_reasons": 9, "oom_kills": 0}
		w.signals["oom_possible"] = w.signals["oom_kills"]
		if measured {
			w.measured = append(w.measured, "side")
		}
	}
}

func noCPULeft(w *world) {
	w.signals["oom_kills"], w.signals["oom_events"], w.signals["throttled_percent"] = 0, 0, 60
	w.evidence = evidence(troubleshoot.Cause{Kind: troubleshoot.CPUThrottling, Confidence: troubleshoot.Possible},
		troubleshoot.ContainerUsage{Container: "app", Throttled: new(60.0)})
}

func (w *world) failing(query string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.unread = query
}

// TestUnreadKills_NoFix can't read the kills of a container when it works out a fix, and can later.
func TestUnreadKills_NoFix(t *testing.T) {
	for name, tt := range map[string]struct {
		change []func(*world)
		unread string
	}{
		"beside a known kill":        {[]func(*world){withSide(true)}, sideUnread},
		"beside throttling":          {[]func(*world){noCPULeft, withSide(true)}, sideUnread},
		"without usage":              {[]func(*world){withSide(false)}, sideUnread},
		"of the one that ran short":  {nil, allUnread},
		"of the one without its CPU": {[]func(*world){noCPULeft}, allUnread},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, tt.change...)
			w.failing(tt.unread)
			for range 2 {
				x := w.again()
				assert.Equal(t, NotPossible, x.State)
				assert.Equal(t, engine.ReasonSignalsUnavailable, x.Reason)
				assert.Equal(t, engine.UnreadKills, x.Message)
				assert.Equal(t, 1, w.number("SELECT count(*) FROM jobs WHERE kind = $1 AND run_at BETWEEN now() AND now() + interval '10 minutes'", jobKind), "it looks again soon")
			}
			_, err := w.propose(w.Fixer, "somebody", "any")
			var not *NotPossibleError
			require.ErrorAs(t, err, &not)
			assert.Empty(t, w.git.PullRequests())

			w.failing("")
			_, err = w.propose(w.Fixer, "somebody", w.ready().Version)
			require.NoError(t, err)
			assert.Len(t, w.git.PullRequests(), 1)
		})
	}
}

// TestUnreadKills_Offered has a fix from before the kills couldn't be read.
func TestUnreadKills_Offered(t *testing.T) {
	for name, asks := range map[string]bool{"without approvals": false, "with approvals": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, withSide(true))
			if !asks {
				a.exec("DELETE FROM policies")
			}
			x := a.ready()
			a.failing(sideUnread)
			a.analyze()
			for range 2 {
				_, err := a.Propose(actor.Into(t.Context(), person(ann)), visible.Everything(), alertID, x.Version)
				var not *NotPossibleError
				require.ErrorAs(t, err, &not)
				assert.Equal(t, engine.UnreadKills, not.Message)
				assert.Empty(t, a.git.PullRequests())
				assert.Zero(t, a.number("SELECT count(*) FROM approvals"))
				now := a.again()
				assert.Equal(t, Ready, now.State, "%s: %s", now.Reason, now.Message)
				assert.Equal(t, x.Version, now.Version)
			}

			// Asking makes Sartor look again, also when no other analysis comes before that.
			a.failing("")
			_, err := a.Propose(actor.Into(t.Context(), person(ann)), visible.Everything(), alertID, x.Version)
			require.Error(t, err)
			time.Sleep(1100 * time.Millisecond) // The times of analyses are in seconds.
			a.work()
			require.Equal(t, x.Version, a.fix().Version)
			c, err := a.Propose(actor.Into(t.Context(), person(ann)), visible.Everything(), alertID, x.Version)
			require.NoError(t, err)
			assert.Equal(t, asks, c.Phase() == history.Proposed)
		})
	}
}

// TestUnreadKills_WaitsForAgent has a fix that waits for the agent, which then can't read the kills.
func TestUnreadKills_WaitsForAgent(t *testing.T) {
	w := newWorld(t, withSide(true))
	w.policy(`{"priority": 5}`)
	x := w.ready()
	w.agents.Disconnect("east")
	w.wait = time.Second
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.ErrorIs(t, err, ErrBusy)

	w.agents.Connect("east", w.metrics)
	w.failing(sideUnread)
	w.analyze()
	assert.Equal(t, Pending, w.again().State, "it goes on waiting")
	assert.Empty(t, w.git.PullRequests())
	w.failing("")
	w.analyze()
	assert.Equal(t, AlreadyOpen, w.again().State)
	assert.NotEmpty(t, w.git.PullRequests())
}

// TestUnreadKills_Open has a fix in an open pull request, also when the alert fires again.
func TestUnreadKills_Open(t *testing.T) {
	a := newApproving(t, withSide(true))
	a.ask(person(ann))
	require.NoError(t, a.decide(bob, true))
	a.apply()
	x, content, commits := a.again(), a.file(), a.git.Commits()
	require.Equal(t, AlreadyOpen, x.State)
	a.failing(sideUnread)
	for _, refire := range []bool{false, true} {
		if refire {
			a.refire()
		}
		a.analyze()
		now := a.again()
		assert.Equal(t, AlreadyOpen, now.State, "%s: %s", now.Reason, now.Message)
		assert.Equal(t, x.Change, now.Change)
	}
	require.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, provider.StateOpen, a.git.PullRequests()[0].State)
	assert.Equal(t, content, a.file())
	assert.Equal(t, commits, a.git.Commits())
	assert.Equal(t, 1, a.number("SELECT count(*) FROM approvals"))
}

// TestUnreadKills_Approval has a request that waits, is approved, and is written while the kills
// can't be read. Its first write can fail.
func TestUnreadKills_Approval(t *testing.T) {
	for name, fails := range map[string]bool{"written at once": false, "written later": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var git *noCommits
			a := newApproving(t, withSide(true), func(w *world) { git = &noCommits{faulty{Provider: w.git}}; w.provider = git })
			c := a.ask(person(ann))
			r := a.request()
			same := func(state approval.State) {
				t.Helper()
				a.analyze()
				x := a.again()
				assert.Equal(t, AlreadyOpen, x.State, "%s: %s", x.Reason, x.Message)
				assert.Equal(t, c.ID, x.Change)
				assert.Equal(t, r.ID, a.request().ID)
				assert.Equal(t, r.Digest, a.request().Digest)
				assert.Equal(t, state, a.request().State, a.request().Message)
				assert.Zero(t, a.git.Commits())
			}
			a.failing(sideUnread)
			same(approval.Pending)
			same(approval.Pending)
			require.NoError(t, a.decide(bob, true))
			if fails {
				git.set(&net.OpError{Op: "dial", Err: errors.New("connection refused")})
				a.until(func() bool {
					return a.number("SELECT count(*) FROM approvals a JOIN change_proposals p ON p.id = a.change_id WHERE a.state = 'used' AND p.waiting_for IS NOT NULL") == 1
				})
				a.exec("UPDATE approvals SET try_at = now() + interval '1 hour'")
				same(approval.Used)
				git.set(nil)
			}
			a.until(func() bool { return a.number("SELECT count(*) FROM change_proposals") == 0 && a.git.Commits() > 0 })
			assert.Equal(t, 1, a.git.Commits())
			assert.Equal(t, 1, a.number("SELECT count(*) FROM approvals"))
			require.Len(t, a.git.PullRequests(), 1)
			app, side, _ := strings.Cut(a.file(), "- name: side")
			assert.Equal(t, 2, strings.Count(app, "memory: 615Mi"), app)
			assert.Equal(t, 2, strings.Count(app, "cpu: 500m"), app)
			assert.Equal(t, 2, strings.Count(side, "memory: 512Mi"), side)
			assert.Equal(t, AlreadyOpen, a.again().State)
		})
	}
}

// TestUnreadKills_OtherPolicy has a fix whose policy goes away or changes after the approval.
func TestUnreadKills_OtherPolicy(t *testing.T) {
	for name, change := range map[string]string{
		"deleted": "DELETE FROM policies",
		"changed": `UPDATE policies SET revision = revision + 1, guardrails = jsonb_set(guardrails, '{maxChangePercent}', '50')`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, withSide(true))
			a.ask(person(ann))
			a.failing(sideUnread)
			require.NoError(t, a.decide(bob, true))
			a.exec(change)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			a.exec("UPDATE approvals SET try_at = now()")
			a.Fleet.Run(ctx)
			a.analyze()
			assert.Zero(t, a.git.Commits(), "nobody has approved it with these policies")
			assert.Empty(t, a.git.PullRequests())
			x := a.again()
			assert.Contains(t, x.Message, "The policies or the override of the workload changed")
			_, err := a.Propose(actor.Into(t.Context(), person(ann)), visible.Everything(), alertID, x.Version)
			var not *NotPossibleError
			require.ErrorAs(t, err, &not)
			assert.Equal(t, engine.UnreadKills, not.Message)
			assert.Zero(t, a.git.Commits())

			a.failing("")
			time.Sleep(1100 * time.Millisecond) // The times of analyses are in seconds.
			x = a.ready()
			_, err = a.Propose(actor.Into(t.Context(), person(ann)), visible.Everything(), alertID, x.Version)
			require.NoError(t, err)
		})
	}
}

// TestUnreadKills_SeenByFix has kills that can't be read since the last normal analysis, so only
// the one for the fix has seen that.
func TestUnreadKills_SeenByFix(t *testing.T) {
	for name, asks := range map[string]bool{"without approvals": false, "with approvals": true} {
		for _, other := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, another text %t", name, other), func(t *testing.T) {
				t.Parallel()
				a := newApproving(t, withSide(true))
				if !asks {
					a.exec("DELETE FROM policies")
				}
				x := a.ready()
				a.failing(sideUnread)
				for range 2 {
					now := a.again()
					assert.Equal(t, Ready, now.State, "%s: %s", now.Reason, now.Message)
					assert.Equal(t, x.Version, now.Version)
				}
				_, err := a.Propose(actor.Into(t.Context(), person(ann)), visible.Everything(), alertID, x.Version)
				var not *NotPossibleError
				require.ErrorAs(t, err, &not)
				assert.Equal(t, engine.UnreadKills, not.Message)
				assert.Empty(t, a.git.PullRequests())
				assert.Zero(t, a.number("SELECT count(*) FROM approvals"))
				assert.Zero(t, a.number("SELECT count(*) FROM audit_events WHERE action = 'fix.propose'"))
				if other {
					a.exec("UPDATE alert_fixes SET version = 'other'") // For example because it costs more by now.
				}

				a.failing("")
				c, err := a.Propose(actor.Into(t.Context(), person(ann)), visible.Everything(), alertID, a.ready().Version)
				require.NoError(t, err)
				assert.Equal(t, asks, c.Phase() == history.Proposed)
			})
		}
	}
}

// TestUnreadKills_Closed has a fix whose pull request somebody closed, so that it is offered again.
func TestUnreadKills_Closed(t *testing.T) {
	w := newWorld(t, withSide(true))
	_, err := w.propose(w.Fixer, "somebody", w.ready().Version)
	require.NoError(t, err)
	w.failing(sideUnread)
	w.again()
	w.git.SetPRState(1, provider.StateClosed, false)
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request'")
	w.track(provider.StateClosed)
	x := w.fix()
	require.Equal(t, Ready, x.State, "%s: %s", x.Reason, x.Message)
	_, err = w.propose(w.Fixer, "somebody", x.Version)
	var not *NotPossibleError
	require.ErrorAs(t, err, &not)
	assert.Len(t, w.git.PullRequests(), 1)

	w.failing("")
	_, err = w.propose(w.Fixer, "somebody", w.ready().Version)
	require.NoError(t, err)
	assert.Len(t, w.git.PullRequests(), 2)
}

// TestUnreadKills_WaitsForGit has a fix that waits for Git, which is back before the kills can be
// read again. No normal analysis has seen that they can't be.
func TestUnreadKills_WaitsForGit(t *testing.T) {
	var git *faulty
	w := newWorld(t, withSide(true), func(w *world) { git = &faulty{Provider: w.git}; w.provider = git })
	x := w.ready()
	git.set(&net.OpError{Op: "dial", Err: errors.New("connection refused")})
	c, err := w.propose(w.Fixer, "somebody", x.Version)
	require.NoError(t, err)
	w.failing(sideUnread)
	git.set(nil)
	for range 2 {
		now := w.again()
		assert.Equal(t, AlreadyOpen, now.State, "%s: %s", now.Reason, now.Message)
		assert.Equal(t, "Waiting", now.Reason)
		assert.Equal(t, c.ID, now.Change)
		assert.Empty(t, w.git.PullRequests())
		assert.Equal(t, 1, w.number("SELECT count(*) FROM jobs WHERE kind = $1 AND run_at BETWEEN now() AND now() + interval '10 minutes'", jobKind))
	}

	w.failing("")
	now := w.again()
	assert.Equal(t, AlreadyOpen, now.State, "%s: %s", now.Reason, now.Message)
	assert.Len(t, w.git.PullRequests(), 1)
	assert.Contains(t, limitOf(w.file()), "memory: 615Mi")
}
