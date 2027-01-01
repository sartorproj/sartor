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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
)

// leadsTo returns the change that an id leads to by now.
func (a *approving) leadsTo(id string) string {
	a.t.Helper()
	current, err := history.NewReader(a.db).Current(a.t.Context(), id)
	require.NoError(a.t, err)
	return current
}

// TestFormerIDs_Approved updates an open pull request with approved values again and again. The ids
// under which they waited stay known.
func TestFormerIDs_Approved(t *testing.T) {
	a := newApproving(t, askFirst)
	a.metrics.CPU = 0.3
	opened := a.approved().ChangeID
	a.apply()
	require.Equal(t, 1, a.git.Commits())
	require.Empty(t, a.leadsTo(opened), "it has its own page")

	var former []string
	update := func(cpu float64) string {
		t.Helper()
		commits := a.git.Commits()
		a.metrics.CPU = cpu
		a.later.Add(int64(30 * 24 * time.Hour))
		a.analyzeNow()
		r := a.request()
		require.Equal(t, approval.Pending, r.State, r.Message)
		require.NotContains(t, append(former, opened), r.ChangeID)
		require.Empty(t, a.leadsTo(r.ChangeID), "it isn't in the pull request yet")
		require.NoError(t, a.decide(bob, r, true))
		a.apply()
		require.Equal(t, commits+1, a.git.Commits())
		return r.ChangeID
	}
	for _, cpu := range []float64{0.2, 0.13, 0.08} {
		former = append(former, update(cpu))
		for _, id := range former {
			assert.Equal(t, opened, a.leadsTo(id))
		}
		assert.Equal(t, opened, a.request().ChangeID)
		require.Len(t, a.git.PullRequests(), 1)
	}

	// What happens to the pull request is saved in the same place.
	a.git.MergePR(1, time.Now(), "abc")
	a.sync(a.server)
	a.track(a.server)
	a.eventually(func() bool {
		a.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request' AND leased_until IS NULL")
		return a.texts("SELECT state FROM changes")[0] == "merged"
	}, "nobody noticed the merge")
	for _, id := range former {
		assert.Equal(t, opened, a.leadsTo(id), "saving the change again keeps them")
	}
	a.metrics.CPU = 0.15
	a.later.Add(int64(30 * 24 * time.Hour))
	a.analyzeNow()
	r := a.request()
	require.NoError(t, a.decide(bob, r, true))
	a.apply()
	require.Len(t, a.git.PullRequests(), 2)
	assert.Empty(t, a.leadsTo(r.ChangeID), "this one has its own pull request")
	for _, id := range former {
		assert.Equal(t, opened, a.leadsTo(id), "another pull request doesn't take it over")
	}
}

// TestFormerIDs_NotCloseable has an approved change that should replace an open pull request, which
// gets its values because it can't be closed.
func TestFormerIDs_NotCloseable(t *testing.T) {
	a := newApproving(t, askFirst)
	opened := a.approved().ChangeID
	a.apply()
	a.gitProvider = uncloseable{a.git}
	a.server = a.another()
	a.metrics.CPU = 0.15
	a.later.Add(int64(30 * 24 * time.Hour))
	a.analyzeNow()
	r := a.request()
	require.NoError(t, a.decide(bob, r, true))
	a.apply()
	require.Equal(t, 2, a.git.Commits())
	require.Len(t, a.git.PullRequests(), 1)
	require.NotEqual(t, opened, r.ChangeID)
	assert.Equal(t, opened, a.leadsTo(r.ChangeID))
}

// TestFormerIDs_Closed replaces a pull request that was closed. Both changes keep their ids.
func TestFormerIDs_Closed(t *testing.T) {
	a := newApproving(t, askFirst)
	opened := a.approved().ChangeID
	a.apply()
	a.metrics.CPU = 0.15
	a.later.Add(int64(30 * 24 * time.Hour))
	a.analyzeNow()
	require.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
	r := a.request()
	require.NoError(t, a.decide(bob, r, true))
	a.apply()
	require.Len(t, a.texts("SELECT id FROM changes"), 2)
	assert.Empty(t, a.leadsTo(r.ChangeID))
	assert.Empty(t, a.leadsTo(opened))
}

// TestFormerIDs_NotRequired is the same when nobody has to approve. The audit log has these ids too.
func TestFormerIDs_NotRequired(t *testing.T) {
	a := newApproving(t, "")
	a.analyzeNow()
	a.metrics.CPU = 0.05
	a.later.Add(int64(30 * 24 * time.Hour))
	a.analyzeNow()
	require.Equal(t, 2, a.git.Commits())
	opened := a.texts("SELECT id FROM changes")
	require.Len(t, opened, 1)
	ids := a.texts("SELECT operation_id FROM audit_events WHERE action = 'change.opening' ORDER BY occurred_at, id")
	require.Len(t, ids, 2)
	assert.Contains(t, ids, opened[0])
	for _, id := range ids {
		if id != opened[0] {
			assert.Equal(t, opened[0], a.leadsTo(id))
		}
	}
}

// TestFormerIDs_StatusWithoutID has a status that doesn't know the id of its change any more, as
// after a Tailoring was created again.
func TestFormerIDs_StatusWithoutID(t *testing.T) {
	a := newApproving(t, askFirst)
	a.metrics.CPU = 0.3
	opened := a.approved().ChangeID
	a.apply()
	a.metrics.CPU = 0.2
	a.later.Add(int64(30 * 24 * time.Hour))
	a.analyzeNow()
	r := a.request()
	require.Equal(t, approval.Pending, r.State, r.Message)
	a.exec("UPDATE tailoring_status SET status = (status::jsonb #- '{changes,0,id}')::json")
	require.NoError(t, a.decide(bob, r, true))
	a.apply()
	require.Equal(t, 2, a.git.Commits())
	require.Equal(t, []string{opened}, a.texts("SELECT id FROM changes"))
	assert.Equal(t, opened, a.leadsTo(r.ChangeID))
	assert.Equal(t, []string{opened, opened}, a.texts("SELECT change_id FROM approvals ORDER BY id"))
}
