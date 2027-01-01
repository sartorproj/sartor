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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
)

// analyzeOn does the analysis of the workload once, on this server.
func (a *approving) analyzeOn(s *Fleet) error {
	a.later.Add(int64(7 * time.Hour))
	return jobs.Now(a.t.Context(), s.DB, analysisKind, a.texts("SELECT key FROM jobs WHERE kind = 'analyze'")[0], time.Minute, s.runJob)
}

// consistent checks what is true at every moment, whatever was interrupted.
func (a *approving) consistent(commits int, at string) {
	a.t.Helper()
	require.Equal(a.t, commits, a.git.Commits(), at)
	require.LessOrEqual(a.t, a.count("approvals WHERE state IN ('pending', 'approved')"), 1, at)
	require.Equal(a.t, a.count("approvals"), a.events(audit.ApprovalRequested), "every request has its event: %s", at)
	require.Equal(a.t, a.count("approvals WHERE state IN ('ended', 'expired')"), a.events(audit.ApprovalEnded), at)
	require.Equal(a.t, a.count("approvals WHERE decided_at IS NOT NULL"), a.events(audit.ApprovalApprove)+a.events(audit.ApprovalReject), at)
	require.Zero(a.t, a.count("approvals a WHERE state IN ('pending', 'approved') AND NOT EXISTS (SELECT FROM change_proposals WHERE id = a.change_id)"), at)
	if a.count("approvals") > 0 {
		r := a.request()
		digest, err := r.Content.Digest()
		require.NoError(a.t, err)
		require.Equal(a.t, digest, r.Digest, at)
		require.Equal(a.t, r.Unknown, r.Content.RequesterUnknown, at)
	}
}

// TestApproval_DatabaseLost loses the database at every message of everything that asks somebody,
// decides, or ends a request. Nothing is ever half done or written to Git, and the next attempt
// goes on.
func TestApproval_DatabaseLost(t *testing.T) {
	decide := func(approve bool) func(*approving, *Fleet) error {
		return func(a *approving, s *Fleet) error {
			r := a.request()
			return approval.Decide(actor.Into(a.t.Context(), person(bob)), s.DB, a.people,
				approval.Decision{Change: r.ChangeID, Digest: r.Digest, Comment: "because", Approve: approve, Person: bob})
		}
	}
	apply := func(a *approving, s *Fleet) error {
		a.exec("UPDATE approvals SET try_at = now()")
		return inLanes(a.t.Context(), s, s.applyApproved)
	}
	pending := func(a *approving) { a.pending() }
	requests := func(n int, last approval.State) func(*approving) {
		return func(a *approving) {
			assert.Equal(a.t, n, a.count("approvals"))
			assert.Equal(a.t, last, a.request().State)
		}
	}
	for name, tt := range map[string]struct {
		before func(*approving)
		do     func(*approving, *Fleet) error
		// commits is how many there are before, and at every moment.
		commits int
		after   func(*approving)
	}{
		"asking": {
			before: func(a *approving) { a.sync(a.server) }, do: (*approving).analyzeOn, after: requests(1, approval.Pending),
		},
		"the same values": {before: pending, do: (*approving).analyzeOn, after: requests(1, approval.Pending)},
		"other values": {
			before: func(a *approving) { a.pending(); a.metrics.CPU = 0.15 }, do: (*approving).analyzeOn, after: requests(2, approval.Pending),
		},
		"enough as it is": {
			before: func(a *approving) { a.pending(); a.override(`{"settings": {"minChangePercent": 90}}`) }, do: (*approving).analyzeOn,
			after: requests(1, approval.Ended),
		},
		"another override": {
			before: func(a *approving) { a.pending(); a.overrideBy(ann) }, do: (*approving).analyzeOn,
			after: func(a *approving) {
				requests(2, approval.Pending)(a)
				assert.True(a.t, a.request().Include(ann))
			},
		},
		"another file in Git": {
			before: func(a *approving) { a.pending(); a.git.SetFile("main", "east.yaml", withBounds) }, do: (*approving).analyzeOn,
			after: func(a *approving) {
				requests(2, approval.Pending)(a)
				assert.Contains(a.t, changing(a.request()), "minAllowed.cpu: 150m -> 120m")
			},
		},
		"rejected before": {
			before: func(a *approving) { require.NoError(a.t, a.decide(bob, a.pending(), false)) }, do: (*approving).analyzeOn,
			after: requests(1, approval.Rejected),
		},
		"an open pull request that is too low": {
			before: func(a *approving) {
				a.approved()
				a.apply()
				a.metrics.CPU = 0.15
			},
			do: (*approving).analyzeOn, commits: 1,
			after: func(a *approving) {
				requests(2, approval.Pending)(a)
				assert.Equal(a.t, provider.StateClosed, a.git.PullRequests()[0].State)
				assert.Len(a.t, a.git.Comments(1), 1)
			},
		},
		"somebody else asks too": {
			before: pending, do: func(a *approving, s *Fleet) error {
				result, err := (&asking{fixture: a.fixture, server: s, git: a.git, east: a.east}).
					tryAs(actor.Actor{Kind: actor.APIKey, ID: "gone", Name: "ci"}, true)
				if err == nil && (len(result.Workloads) != 1 || result.Workloads[0].Reason != "waitingForApproval") {
					return errors.New("not asked")
				}
				return err
			},
			after: func(a *approving) {
				requests(1, approval.Pending)(a)
				assert.True(a.t, a.request().Unknown)
			},
		},
		"approving": {before: pending, do: decide(true), after: func(a *approving) {
			requests(1, approval.Approved)(a)
			assert.Nil(a.t, a.proposals()[0].WaitingFor)
		}},
		"rejecting": {before: pending, do: decide(false), after: func(a *approving) {
			requests(1, approval.Rejected)(a)
			assert.Len(a.t, a.changes(history.Rejected), 1)
		}},
		"the approver was removed": {
			before: func(a *approving) { a.approved(); a.exec("DELETE FROM users WHERE id = 'usr_bob'") }, do: apply,
			after: requests(2, approval.Pending),
		},
		"nobody decided in time": {
			before: func(a *approving) { a.pending(); a.exec("UPDATE approvals SET expires_at = now()") },
			do:     func(a *approving, s *Fleet) error { return approval.Sweep(a.t.Context(), s.DB) },
			after: func(a *approving) {
				requests(1, approval.Expired)(a)
				assert.Len(a.t, a.changes(history.Withdrawn), 1)
			},
		},
		"policies that changed": {
			before: func(a *approving) {
				a.pending()
				a.replaced(`{"priority": 6, "guardrails": {"approval": {"required": true}}}`)
			},
			do: func(a *approving, s *Fleet) error { return s.renewRequests(a.t.Context()) },
			after: func(a *approving) {
				assert.Equal(a.t, 1, a.count("jobs WHERE kind = 'analyze' AND run_at <= now()"))
				a.analyzeNow()
				requests(2, approval.Pending)(a)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			tt.before(a)
			proxy := databasetest.NewProxy(t, a.url)
			db := databasetest.Connect(t, proxy.URL)
			for n := 1; ; n++ {
				require.Less(t, n, 500)
				a.eventually(func() bool { return db.Ping(t.Context()) == nil }, "no connection")
				s := a.fixture.server(db)
				s.People, s.Now = a.people, a.server.Now
				proxy.CutAt(n)
				lost, done := make(chan bool), make(chan struct{})
				go func() {
					// Some of it waits until the database is there again.
					for !proxy.IsCut() {
						select {
						case <-done:
							lost <- proxy.IsCut()
							return
						case <-time.After(time.Millisecond):
						}
					}
					time.Sleep(10 * time.Millisecond)
					proxy.Restore()
					lost <- true
				}()
				err := tt.do(a, s)
				close(done)
				through := !<-lost
				proxy.Restore()
				a.consistent(tt.commits, fmt.Sprintf("message %d: %v", n, err))
				if through {
					require.NoError(t, err)
					require.Greater(t, n, 3)
					break
				}
				a.exec("UPDATE jobs SET leased_until = NULL")
			}
			tt.after(a)
		})
	}
}
