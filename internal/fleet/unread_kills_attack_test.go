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

package fleet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/service"
)

func (a *approving) branchFile() string {
	content, _ := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
	return content
}

func (a *approving) unreadNow(times int) {
	a.t.Helper()
	for range times {
		require.Equal(a.t, engine.ReasonSignalsUnavailable, readyCondition(a.t, a.analyzeNow()).Reason)
	}
}

// noPR commits, but fails to open the pull request.
type noPR struct {
	*fakegit.Provider
	fail atomic.Bool
}

func (n *noPR) CreatePullRequest(ctx context.Context, r provider.CreatePRRequest) (*provider.PullRequest, error) {
	if n.fail.Load() {
		return nil, errors.New("502 bad gateway")
	}
	return n.Provider.CreatePullRequest(ctx, r)
}

// An approved write that failed is tried again, with the same values.
func TestAttack_UnreadWriteFailedOnce(t *testing.T) {
	for _, how := range []string{"commit", "pull request"} {
		for _, cooldown := range []string{"1m", "168h"} {
			t.Run(how+" "+cooldown, func(t *testing.T) {
				t.Parallel()
				a := newApproving(t, askFirst)
				u, n := &unreliable{Provider: a.git}, &noPR{Provider: a.git}
				fail := &u.fail
				if a.gitProvider = u; how != "commit" {
					a.gitProvider, fail = n, &n.fail
				}
				a.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration(cooldown))
				a.server = a.another()
				a.kills(false, "")
				a.approved()
				fail.Store(true)
				a.apply()
				require.Equal(t, approval.Used, a.request().State)
				a.kills(false, unread)
				a.metrics.CPU = 0.3
				a.unreadNow(2)
				fail.Store(false)
				a.apply()
				require.Len(t, a.git.PullRequests(), 1)
				assert.Contains(t, a.branchFile(), "cpu: 120m")
				assert.Contains(t, a.branchFile(), "memory: 512Mi")
				assert.Equal(t, 1, a.count("approvals"))
				before := a.everything()
				a.unreadNow(1)
				a.apply()
				assert.Equal(t, before, a.everything())
			})
		}
	}
}

// The open pull request is only too low because of a known kill, and can't be closed.
func TestAttack_UnreadUncloseable(t *testing.T) {
	for _, small := range []bool{false, true} {
		t.Run(fmt.Sprint("small ", small), func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			a.gitProvider = uncloseable{a.git}
			a.server = a.another()
			if small {
				a.metrics.Memory = 760 << 20
			}
			a.kills(false, "")
			a.approved()
			a.apply()
			a.kills(true, "")
			if !small {
				a.metrics.CPU = 0.11
			}
			a.analyzeNow()
			r := a.request()
			require.Equal(t, approval.Pending, r.State, readyCondition(t, a.status(a.east, "api")).Message)
			require.NoError(t, a.decide(bob, r, true))
			a.exec("UPDATE approvals SET try_at = now() + interval '1 hour'")
			before := a.everything()
			a.kills(false, unread)
			a.unreadNow(2)
			assert.Equal(t, before, a.everything())
			a.apply()
			assert.Equal(t, approval.Used, a.request().State, a.request().Message)
			assert.Equal(t, 2, a.git.Commits())
			assert.Contains(t, a.branchFile(), "memory: 1Gi")
		})
	}
}

// side has no samples, so nothing is recommended for it.
func TestAttack_UnreadWithoutSamples(t *testing.T) {
	a, fail := besideKilled(t, "", "1m")
	a.metrics.Containers = []string{"app"}
	fail(true)
	s := a.analyzeNow()
	assert.Equal(t, engine.ReasonSignalsUnavailable, readyCondition(t, s).Reason)
	assert.Zero(t, a.git.Commits())
}

// The fix for a known kill is approved while the kills of another container can't be read.
func TestAttack_UnreadFixApproved(t *testing.T) {
	a, fail := besideKilled(t, askFirst, "168h")
	a.analyzeNow()
	fail(true)
	before := a.everything()
	a.unreadNow(2)
	assert.Equal(t, before, a.everything())
	require.NoError(t, a.decide(bob, a.request(), true), "it can be approved meanwhile")
	a.metrics.CPU = 0.4
	a.unreadNow(1)
	a.apply(a.another(), a.server, a.another())
	assert.Equal(t, approval.Used, a.request().State, a.request().Message)
	assert.Equal(t, 1, a.git.Commits())
	assert.Contains(t, a.branchFile(), "memory: 1229Mi")
	assert.Contains(t, a.branchFile(), "cpu: 120m")
	assert.NotContains(t, a.branchFile(), "cpu: 4")
	after := a.everything()
	a.unreadNow(2)
	assert.Equal(t, after, a.everything())
}

// Something else happens to the request while the kills can't be read.
func TestAttack_UnreadMeanwhile(t *testing.T) {
	apply := func(a *approving) service.ApplyItem {
		return (&asking{fixture: a.fixture, server: a.server, git: a.git, east: a.east}).applyAs(person(ann), true)
	}
	for name, tt := range map[string]struct {
		approve bool
		do      func(*approving)
		state   approval.State
		commits int
		// stays is the CPU request in Git when it isn't lowered.
		stays string
	}{
		"by hand, pending": {false, func(a *approving) {
			item := apply(a)
			assert.Equal(a.t, service.SkipKillsUnread, item.Reason)
		}, approval.Pending, 0, ""},
		"by hand, approved": {true, func(a *approving) {
			item := apply(a)
			assert.Equal(a.t, service.SkipKillsUnread, item.Reason)
		}, approval.Used, 1, ""},
		"rejected": {false, func(a *approving) { require.NoError(a.t, a.decide(bob, a.request(), false)) }, approval.Rejected, 0, ""},
		"expired": {true, func(a *approving) {
			a.exec("UPDATE approvals SET expires_at = now()")
			require.NoError(a.t, approval.Sweep(a.t.Context(), a.db))
		}, approval.Expired, 0, ""},
		"no policy any more":           {false, func(a *approving) { a.exec("DELETE FROM policies") }, approval.Ended, 0, ""},
		"no policy any more, approved": {true, func(a *approving) { a.exec("DELETE FROM policies") }, approval.Ended, 0, ""},
		"other policy, approved": {true, func(a *approving) {
			a.replaced(`{"priority": 6, "guardrails": {"approval": {"required": true}}}`)
			require.NoError(a.t, a.server.renewRequests(a.t.Context()))
		}, approval.Ended, 0, ""},
		"override, approved": {true, func(a *approving) { a.override(`{"settings": {"minChangePercent": 1}}`) }, approval.Ended, 0, ""},
		"restart, approved":  {true, func(a *approving) { a.server = a.another() }, approval.Used, 1, ""},
		"file moved on, approved": {true, func(a *approving) {
			content, _ := a.git.File("main", "east.yaml")
			a.git.SetFile("main", "east.yaml", "# more\n"+content)
		}, approval.Used, 1, ""},
		"file has other values, approved": {true, func(a *approving) {
			content, _ := a.git.File("main", "east.yaml")
			a.git.SetFile("main", "east.yaml", strings.Replace(content, "cpu: 200m", "cpu: 180m", 1))
		}, approval.Pending, 0, ""},
		"file has a higher value, approved": {true, func(a *approving) {
			content, _ := a.git.File("main", "east.yaml")
			a.git.SetFile("main", "east.yaml", strings.Replace(content, "cpu: 200m", "cpu: 250m", 1))
		}, approval.Used, 1, "250m"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			a.kills(false, "")
			r := a.pending()
			if tt.approve {
				require.NoError(t, a.decide(bob, r, true))
				a.exec("UPDATE approvals SET try_at = now() + interval '1 hour'")
			}
			a.kills(false, unread)
			a.metrics.CPU = 0.3
			a.unreadNow(1)
			tt.do(a)
			a.unreadNow(2)
			a.apply()
			a.unreadNow(1)
			assert.Equal(t, tt.state, a.request().State, a.request().Message)
			require.Equal(t, tt.commits, a.git.Commits())
			if tt.commits > 0 {
				assert.Contains(t, a.branchFile(), "cpu: "+cmp.Or(tt.stays, "120m"))
				assert.Contains(t, a.branchFile(), "memory: 512Mi")
			}

			a.kills(true, "")
			a.analyzeNow()
			a.analyzeNow()
			assert.LessOrEqual(t, a.count("approvals WHERE state = 'pending'"), 1)
			if a.count("policies") > 0 {
				assert.Equal(t, approval.Pending, a.request().State, "the raise is asked for")
				assert.NotContains(t, fmt.Sprint(a.request().Content.Updates), "512Mi")
			}
		})
	}
}

// Somebody merges or closes the pull request, while a second change to it is approved.
func TestAttack_UnreadPullRequestGone(t *testing.T) {
	for _, merged := range []bool{true, false} {
		t.Run(fmt.Sprint("merged ", merged), func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			a.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration("1h"))
			a.server = a.another()
			a.kills(false, "")
			a.metrics.CPU = 0.15
			a.approved()
			a.apply()
			a.metrics.CPU = 0.1
			a.analyzeNow()
			require.NoError(t, a.decide(bob, a.request(), true))
			a.exec("UPDATE approvals SET try_at = now() + interval '1 hour'")
			a.kills(false, unread)
			a.unreadNow(1)
			state := provider.StateClosed
			if merged {
				state = ""
			}
			a.git.SetPRState(1, state, merged)
			a.exec("UPDATE jobs SET run_at = now()")
			a.track(a.server)
			a.unreadNow(1)
			a.apply()
			assert.Equal(t, 1, a.git.Commits(), "it was approved for a pull request that is gone")
			assert.Equal(t, approval.Ended, a.request().State)
			assert.Equal(t, 2, a.count("approvals"))
		})
	}
}

// The policy or override changes before an approved change is written. The last analysis has
// other values, which nobody has approved.
func TestAttack_UnreadPolicyDeleted(t *testing.T) {
	for name, change := range map[string]struct {
		setup        func(*approving)
		change       func(*approving)
		needsApprove bool
	}{
		"policy deleted": {
			change: func(a *approving) { a.exec("DELETE FROM policies") },
		},
		"policy turned off": {
			change: func(a *approving) { a.replaced(`{"priority": 5, "guardrails": {"approval": {"required": false}}}`) },
		},
		"policy disabled": {
			change: func(a *approving) {
				a.replaced(`{"priority": 5, "enabled": false, "guardrails": {"approval": {"required": true}}}`)
			},
		},
		"policy changed": {
			change:       func(a *approving) { a.replaced(`{"priority": 6, "guardrails": {"approval": {"required": true}}}`) },
			needsApprove: true,
		},
		"override added": {
			change:       func(a *approving) { a.override(`{"settings": {"minChangePercent": 1}}`) },
			needsApprove: true,
		},
		"override removed": {
			setup:        func(a *approving) { a.override(`{"settings": {"minChangePercent": 1}}`) },
			change:       func(a *approving) { a.exec("DELETE FROM workload_overrides") },
			needsApprove: true,
		},
	} {
		for _, tried := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, tried before %t", name, tried), func(t *testing.T) {
				t.Parallel()
				a := newApproving(t, askFirst)
				u := &unreliable{Provider: a.git}
				a.gitProvider = u
				a.server = a.another()
				if change.setup != nil {
					change.setup(a)
				}
				a.kills(false, "")
				a.approved()
				if tried {
					u.fail.Store(true)
					a.apply()
					u.fail.Store(false)
					require.Equal(t, approval.Used, a.request().State)
				} else {
					a.exec("UPDATE approvals SET try_at = now() + interval '1 hour'")
				}
				a.kills(false, unread)
				a.metrics.CPU = 0.3
				a.unreadNow(1)
				change.change(a)
				a.apply()
				assert.Zero(t, a.git.Commits())
				a.unreadNow(1)
				a.apply()
				assert.Zero(t, a.git.Commits())

				a.kills(false, "")
				a.analyzeNow()
				if change.needsApprove {
					assert.Zero(t, a.git.Commits())
					assert.Equal(t, approval.Pending, a.request().State)
				} else {
					assert.Equal(t, 1, a.git.Commits(), "nobody has to approve it any more")
					assert.Contains(t, a.branchFile(), "cpu: 300m")
				}
			})
		}
	}
}

// Without any approval policy from the start, nothing is written while OOM kills can't be read.
func TestAttack_UnreadWithoutPolicy(t *testing.T) {
	a := newApproving(t, "")
	a.kills(false, unread)
	a.unreadNow(3)
	assert.Zero(t, a.git.Commits())
	assert.Empty(t, a.git.PullRequests())
	item := (&asking{fixture: a.fixture, server: a.server, git: a.git, east: a.east}).apply(true)
	assert.Equal(t, service.ResultSkipped, item.Result)
	assert.Equal(t, service.SkipKillsUnread, item.Reason)
	assert.Zero(t, a.git.Commits())

	a.kills(false, "")
	a.analyzeNow()
	assert.Equal(t, 1, a.git.Commits())
}

// An approved replacement whose file in Git changed while OOM kills can't be read doesn't close
// the open pull request.
func TestAttack_UnreadFileChangedNoClose(t *testing.T) {
	a := newApproving(t, askFirst)
	a.gitProvider = uncloseable{a.git}
	a.server = a.another()
	a.kills(false, "")
	a.approved()
	a.apply()
	a.metrics.CPU = 0.25
	a.analyzeNow()
	r := a.request()
	require.Equal(t, approval.Pending, r.State)
	require.NoError(t, a.decide(bob, r, true))
	a.exec("UPDATE approvals SET try_at = now() + interval '1 hour'")

	// Now Git allows closing, kills can't be read, and the file in Git changed.
	a.gitProvider = a.git
	a.server = a.another()
	a.kills(false, unread)
	a.unreadNow(1)
	content, _ := a.git.File("main", "east.yaml")
	a.git.SetFile("main", "east.yaml", strings.Replace(content, "cpu: 200m", "cpu: 250m", 1))
	a.apply()
	assert.Equal(t, approval.Pending, a.request().State, "it would write something else")
	assert.Equal(t, 1, a.git.Commits())
	assert.Equal(t, provider.StateOpen, a.git.PullRequests()[0].State)
	assert.Empty(t, a.git.Comments(1))

	a.kills(false, "")
	a.analyzeNow()
	assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State, "it is too low, which counts again")
}
