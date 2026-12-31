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
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// kills lets the metrics report two OOM kills, and lets the queries fail that contain failing.
func (a *approving) kills(killed bool, failing string) {
	a.metrics.Before = func(w http.ResponseWriter, query string) bool {
		vector := func(signal, value string) {
			_, _ = fmt.Fprintf(w, `{"status": "success", "data": {"resultType": "vector", "result": [
				{"metric": {"container": "app", "sartor_signal": "%s"}, "value": [0, "%s"]},
				{"metric": {"container": "app", "sartor_signal": "termination_reasons"}, "value": [0, "9"]},
				{"metric": {"container": "app", "sartor_signal": "restarts"}, "value": [0, "%[2]s"]}]}}`, signal, value)
		}
		switch {
		case failing != "" && strings.Contains(query, failing):
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status": "error", "errorType": "timeout", "error": "query timed out"}`))
		case strings.Contains(query, `"oom_possible"`) && killed:
			vector("oom_possible", "2")
		case strings.Contains(query, `"oom_possible"`):
			vector("oom_possible", "0")
		case strings.Contains(query, `"oom_kills"`) && killed:
			vector("oom_kills", "2")
		default:
			return false
		}
		return true
	}
}

// everything returns what is in Git and what people were asked.
func (a *approving) everything() map[string]any {
	a.t.Helper()
	out := map[string]any{
		"commits":  a.git.Commits(),
		"requests": a.texts("SELECT concat_ws(' ', id, change_id, state, digest) FROM approvals ORDER BY id"),
		"waiting":  len(a.proposals()),
	}
	for _, pr := range a.git.PullRequests() {
		content, _ := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
		out[fmt.Sprint("pull request ", pr.Number)] = []any{pr.State, pr.Title, a.git.Comments(pr.Number), content}
	}
	return out
}

const unread = "sartor_signal"

func TestUnreadKills_ChangeNothing(t *testing.T) {
	opened := func(a *approving) { a.approved(); a.apply() }
	edited := func(a *approving) {
		branch := a.status(a.east, "api").BranchName
		content, _ := a.git.File(branch, "east.yaml")
		require.Contains(a.t, content, "memory: 512Mi")
		a.git.SetFile(branch, "east.yaml", strings.Replace(content, "memory: 512Mi", "memory: 600Mi", 1))
	}
	for name, tt := range map[string]struct {
		policy, cooldown string
		begin            func(*approving)
		pullRequests     int
	}{
		"open and approved":              {askFirst, "1m", opened, 1},
		"open and approved, in cooldown": {askFirst, "168h", opened, 1},
		"open and edited":                {askFirst, "1m", func(a *approving) { opened(a); edited(a) }, 1},
		"approved but not written": {askFirst, "1m", func(a *approving) {
			a.approved()
			a.exec("UPDATE approvals SET try_at = now() + interval '1 hour'") // What is approved is written by itself.
		}, 0},
		"pending":                          {askFirst, "1m", func(a *approving) { a.pending() }, 0},
		"without approvals":                {"", "1m", func(a *approving) { a.analyzeNow() }, 1},
		"without approvals, in cooldown":   {"", "168h", func(a *approving) { a.analyzeNow() }, 1},
		"without approvals, edited":        {"", "1m", func(a *approving) { a.analyzeNow(); edited(a) }, 1},
		"without approvals, edited, waits": {"", "168h", func(a *approving) { a.analyzeNow(); edited(a) }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, tt.policy)
			a.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration(tt.cooldown))
			a.server = a.another()
			a.kills(false, "")
			tt.begin(a)
			require.Len(t, a.git.PullRequests(), tt.pullRequests)
			before := a.everything()
			var body string
			if tt.pullRequests > 0 {
				body = a.git.Body(1)
			}

			a.kills(false, unread)
			for range 2 {
				s := a.analyzeNow()
				assert.Equal(t, engine.ReasonSignalsUnavailable, readyCondition(t, s).Reason)
				assert.Equal(t, "1Gi", s.LastAnalysis.Containers[0].Recommended.Requests.Memory.String(), "the memory is kept")
				assert.Equal(t, before, a.everything())
				if tt.pullRequests > 0 {
					assert.Equal(t, body, a.git.Body(1))
				}
			}

			a.kills(false, "")
			s := a.analyzeNow()
			assert.NotEqual(t, engine.ReasonSignalsUnavailable, readyCondition(t, s).Reason)
			switch {
			case strings.Contains(name, "edited"):
			case name == "approved but not written":
				assert.Equal(t, 1, a.git.Commits())
				assert.Equal(t, approval.Used, a.request().State)
				assert.Len(t, a.texts("SELECT state FROM approvals"), 1)
			default:
				assert.Equal(t, before, a.everything())
			}
		})
	}
}

// What somebody approved is still written while the OOM kills can't be read.
func TestUnreadKills_ApprovedIsWritten(t *testing.T) {
	a := newApproving(t, askFirst)
	a.kills(false, "")
	r := a.approved()
	a.kills(false, unread)
	a.analyzeNow()
	a.apply()
	assert.Equal(t, r.ID, a.request().ID)
	assert.Equal(t, approval.Used, a.request().State, a.request().Message)
	content, _ := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
	assert.Contains(t, content, "memory: 512Mi")
}

// A known OOM kill counts, also when a query about it fails.
func TestUnreadKills_KnownKill(t *testing.T) {
	for _, failing := range []string{"", `"oom_memory"`} {
		t.Run("with approvals, failing "+failing, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			a.kills(false, "")
			first := a.approved()
			a.apply()
			a.kills(true, failing)
			a.analyzeNow()
			assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
			assert.NotEqual(t, first.ID, a.request().ID)
			assert.Equal(t, approval.Pending, a.request().State)
		})
		t.Run("without approvals, failing "+failing, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, "")
			a.kills(false, "")
			a.analyzeNow()
			a.kills(true, failing)
			a.analyzeNow()
			assert.Equal(t, 2, a.git.Commits())
			content, _ := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
			assert.Contains(t, content, "memory: 1Gi")
		})
	}
}
