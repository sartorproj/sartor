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
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/service"
)

// messages is what the agent got, with everything that people were asked.
func (a *applying) messages() []string {
	a.t.Helper()
	list := a.texts("SELECT concat_ws(' ', id, change_id, state, digest) FROM approvals ORDER BY id")
	for _, m := range a.agent.Messages() {
		list = append(list, m.(fmt.Stringer).String())
	}
	return list
}

func (a *applying) notRead(s *autoscalingv1alpha1.TailoringStatus) {
	a.t.Helper()
	ready := readyCondition(a.t, s)
	assert.Equal(a.t, engine.ReasonSignalsUnavailable, ready.Reason)
	assert.Contains(a.t, ready.Message, "nothing new is applied until they can be read again")
}

func TestInCluster_UnreadKills(t *testing.T) {
	later := func(a *applying) { a.exec("UPDATE approvals SET try_at = now() + interval '1 hour'") }
	done := func(a *applying) {
		a.approved()
		a.apply()
		a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone)
	}
	for name, tt := range map[string]struct {
		begin func(*applying)
		// state is that of the last request while the OOM kills can't be read, and sent how many
		// changes the agent has by then, and after somebody approves what is asked for later.
		state             approval.State
		sent, afterwards  int
		requestsAfterward int
	}{
		"nothing before": {func(*applying) {}, "", 0, 1, 1},
		"pending":        {func(a *applying) { a.pending() }, approval.Pending, 0, 1, 1},
		"approved":       {func(a *applying) { a.approved(); later(a) }, approval.Approved, 0, 1, 1},
		"applied":        {done, approval.Used, 1, 2, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApplying(t, withAgent)
			a.kills(false, "")
			tt.begin(a)
			before := a.messages()

			a.kills(false, unread)
			a.metrics.CPU = 0.15 // More than what anybody was asked for.
			a.later.Add(int64(30 * 24 * time.Hour))
			a.exec("UPDATE approvals SET expires_at = expires_at + interval '60 days'")
			for range 3 {
				a.notRead(a.analyzeNow())
				assert.Equal(t, before, a.messages())
			}
			if tt.state != "" {
				assert.Equal(t, tt.state, a.request().State)
			}
			assert.Len(t, a.sent(), tt.sent)

			a.kills(false, "")
			a.analyzeNow()
			if r := a.request(); r.State == approval.Pending {
				require.NoError(t, a.decide(bob, r, true))
			}
			a.apply()
			require.Len(t, a.sent(), tt.afterwards)
			assert.Equal(t, "180m", a.sent()[tt.afterwards-1].GetContainers()[0].GetTo().GetCpuRequest())
		})
	}
}

// What somebody approved goes to the agent while the OOM kills can't be read, with exactly these
// values, also when it is sent again.
func TestInCluster_UnreadKillsApproved(t *testing.T) {
	for _, lost := range []string{"nothing", "the answer", "the message"} {
		t.Run(lost+" is lost", func(t *testing.T) {
			t.Parallel()
			a := newApplying(t, withAgent)
			a.kills(false, "")
			r := a.approved()
			a.exec("UPDATE approvals SET try_at = now() + interval '1 hour'")
			a.kills(false, unread)
			a.metrics.CPU = 0.15
			a.notRead(a.analyzeNow())
			require.Equal(t, "180m", a.status(a.east, "api").LastAnalysis.Containers[0].Recommended.Requests.CPU.String())
			require.Equal(t, "1Gi", a.status(a.east, "api").LastAnalysis.Containers[0].Recommended.Requests.Memory.String())
			require.Equal(t, approval.Approved, a.request().State, a.request().Message)

			working := a.server.Agents
			switch lost {
			case "the answer":
				a.server.Agents = brokenAnswers{working}
			case "the message":
				a.agent.Lose = func(bool) bool { return true }
			}
			if lost != "nothing" {
				a.apply()
				a.server.Agents, a.agent.Lose = working, func(bool) bool { return false }
				a.analyzeNow()
			}
			a.apply()
			require.NotEmpty(t, a.sent())
			for _, m := range a.sent() {
				assert.Equal(t, r.ChangeID, m.GetChange())
				to := m.GetContainers()[0].GetTo()
				assert.Equal(t, "120m", to.GetCpuRequest())
				assert.Equal(t, "512Mi", to.GetMemoryRequest())
			}
			assert.Equal(t, r.ID, a.request().ID)
			assert.Equal(t, approval.Used, a.request().State)
			assert.Equal(t, r.ChangeID, a.entry().Change)

			// What was known when somebody was asked tells later whether there are more.
			a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching)
			c := a.analyzeNow().Changes[0]
			require.Len(t, c.Baseline, 1)
			require.NotNil(t, c.Baseline[0].OOMKills)
			assert.Zero(t, *c.Baseline[0].OOMKills)
			assert.Equal(t, autoscalingv1alpha1.VerificationObserving, c.Verification.Phase)
			a.kills(true, "")
			c = a.analyzeNow().Changes[0]
			assert.Equal(t, autoscalingv1alpha1.VerificationRegressed, c.Verification.Phase, c.Verification.Message)
			a.orders()
			assert.Equal(t, autoscalingv1alpha1.AppliedUndoing, a.entry().Phase)
			assert.True(t, a.entry().OnlyMore)
		})
	}
}

// An approval doesn't count for other values, also while the OOM kills can't be read.
func TestInCluster_UnreadKillsPolicyGone(t *testing.T) {
	a := newApplying(t, withAgent)
	a.kills(false, "")
	a.approved()
	a.kills(false, unread)
	a.exec("UPDATE approvals SET try_at = now() + interval '1 hour'")
	a.notRead(a.analyzeNow())
	a.exec("DELETE FROM policies")
	a.apply()
	a.analyzeNow()
	a.apply()
	assert.Empty(t, a.sent())
	assert.Zero(t, a.git.Commits(), "nothing new is written to Git either")
}

// Nobody can apply the last analysis by hand either.
func TestInCluster_UnreadKillsByHand(t *testing.T) {
	a := newApplying(t, withAgent)
	a.kills(false, unread)
	a.analyzeNow()
	item := (&asking{fixture: a.fixture, server: a.server, git: a.git, east: a.east}).apply(true)
	assert.Equal(t, service.ResultSkipped, item.Result)
	assert.Equal(t, service.SkipKillsUnread, item.Reason)
	assert.Zero(t, a.count("approvals"))
	assert.Empty(t, a.agent.Messages())
}

// A pull request with the values that new pods have is something new too.
func TestInCluster_UnreadKillsToGit(t *testing.T) {
	a := newApplying(t, `{"priority": 5, "settings": {"applyWith": "agent"}, "guardrails": {"approval": {"required": true}}}`)
	a.kills(false, "")
	a.approved()
	a.apply()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone)
	a.kills(false, unread)
	a.notRead(a.analyzeNow())
	a.notLive("could not be read")
	assert.Equal(t, 1, a.count("approvals"))

	a.kills(false, "")
	a.analyzeNow()
	_, err := a.live()
	require.NoError(t, err)
	r := a.request()
	require.NoError(t, a.decide(bob, r, true))
	a.exec("UPDATE approvals SET try_at = now() + interval '1 hour'")
	a.kills(false, unread)
	a.metrics.CPU = 0.15
	assert.Equal(t, engine.ReasonSignalsUnavailable, readyCondition(t, a.analyzeNow()).Reason)
	a.apply()
	require.Len(t, a.git.PullRequests(), 1, "somebody approved it")
	assert.Equal(t, approval.Used, a.request().State)
	content, _ := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
	assert.Contains(t, content, "cpu: 120m")
	assert.Contains(t, content, "memory: 512Mi")
}

func TestInCluster_UnreadKillsUndo(t *testing.T) {
	undone := func(a *applying, onlyMore bool) {
		a.t.Helper()
		a.orders()
		assert.Equal(a.t, autoscalingv1alpha1.AppliedUndoing, a.entry().Phase)
		assert.Equal(a.t, onlyMore, a.entry().OnlyMore)
		a.reach(autoscalingv1alpha1.AppliedUndone)
	}
	start := func(t *testing.T) *applying {
		a := newApplying(t, withAgent)
		a.kills(false, "")
		a.approved()
		a.apply()
		a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching)
		require.Equal(t, autoscalingv1alpha1.VerificationObserving, a.analyzeNow().Changes[0].Verification.Phase)
		return a
	}
	t.Run("by a person", func(t *testing.T) {
		t.Parallel()
		a := start(t)
		a.kills(false, unread)
		s := a.analyzeNow()
		a.notRead(s)
		assert.Equal(t, autoscalingv1alpha1.VerificationObserving, s.Changes[0].Verification.Phase, "nobody knows that it got worse")
		a.orders()
		assert.Len(t, a.agent.Messages(), 1)
		a.undo(ann)
		undone(a, false)
	})
	for name, failing := range map[string]string{
		"after a kill":                                  "",
		"after a kill, when more can't be read":         `"oom_memory"`,
		"after a kill, and nothing can be read by then": "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := start(t)
			a.kills(true, failing)
			s := a.analyzeNow()
			assert.Equal(t, autoscalingv1alpha1.VerificationRegressed, s.Changes[0].Verification.Phase, s.Changes[0].Verification.Message)
			assert.NotNil(t, s.Changes[0].Verification.After)
			if strings.HasSuffix(name, "by then") {
				a.kills(true, unread)
				a.notRead(a.analyzeNow())
			}
			undone(a, true)
			assert.Equal(t, 1, a.count("approvals"), "that needs no other approval")
		})
	}
	t.Run("after a kill, while those of another container can't be read", func(t *testing.T) {
		t.Parallel()
		d := deployment("api")
		app := &d.Spec.Template.Spec.Containers[0]
		side := *app.DeepCopy()
		side.Name = "side"
		d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, side)
		a := newApplyingOf(t, withAgent, d)
		a.metrics.Containers = []string{"app", "side"}
		a.killsOf(map[string]int{"app": 0, "side": 0}, "")
		a.approved()
		a.apply()
		a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching)
		a.analyzeNow()
		a.killsOf(map[string]int{"app": 2, "side": -1}, `"oom_memory"`)
		s := a.analyzeNow()
		a.notRead(s)
		assert.Equal(t, autoscalingv1alpha1.VerificationRegressed, s.Changes[0].Verification.Phase, s.Changes[0].Verification.Message)
		undone(a, true)
		a.notRead(a.analyzeNow())
		assert.Len(t, a.sent(), 1)
		assert.Equal(t, 1, a.count("approvals"))
	})
}

// killsOf is kills for each container. One with -1 can have been killed, which only a detail query
// tells.
func (a *applying) killsOf(times map[string]int, failing string) {
	a.metrics.Before = func(w http.ResponseWriter, query string) bool {
		var results []string
		add := func(container, signal string, value int) {
			results = append(results, fmt.Sprintf(`{"metric": {"container": "%s", "sartor_signal": "%s"}, "value": [0, "%d"]}`, container, signal, value))
		}
		switch {
		case failing != "" && strings.Contains(query, failing):
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		case strings.Contains(query, `"oom_possible"`):
			for container, n := range times {
				add(container, "oom_possible", max(n, -n))
				add(container, "restarts", max(n, -n))
				add(container, "termination_reasons", 9)
			}
		case strings.Contains(query, `"oom_kills"`):
			for container, n := range times {
				add(container, "oom_kills", max(n, 0))
			}
		default:
			return false
		}
		_, _ = fmt.Fprintf(w, `{"status": "success", "data": {"resultType": "vector", "result": [%s]}}`, strings.Join(results, ","))
		return true
	}
}

// The fix of an alert is a pull request, so there is none for a workload that the agent changes.
func TestInCluster_FixOfAnAlert(t *testing.T) {
	a := newApplying(t, withAgent)
	a.metrics.Before = func(w http.ResponseWriter, query string) bool {
		for _, signals := range []map[string]string{
			{"oom_possible": "2", "restarts": "2", "termination_reasons": "9"}, {"oom_kills": "2"}, {"oom_memory": "1073741824"},
		} {
			results, asked := make([]string, 0, len(signals)), false
			for name, value := range signals {
				asked = asked || name != "restarts" && name != "termination_reasons" && strings.Contains(query, `"`+name+`"`)
				results = append(results, `{"metric": {"container": "app", "sartor_signal": "`+name+`"}, "value": [0, "`+value+`"]}`)
			}
			if asked {
				_, _ = fmt.Fprintf(w, `{"status": "success", "data": {"resultType": "vector", "result": [%s]}}`, strings.Join(results, ","))
				return true
			}
		}
		return false
	}
	x := FixFor{Home: "east", Key: types.NamespacedName{Namespace: appNamespace, Name: "api"}, Short: []engine.Short{{Container: "app", Memory: true}}}
	fix, _, err := a.server.AnalyzeFix(t.Context(), x)
	require.NoError(t, err)
	require.NotNil(t, fix.Blocked)
	assert.Equal(t, engine.ReasonAppliedWithoutGit, fix.Blocked.Reason)
	assert.Len(t, fix.After, 1, "what it needs is known")

	a.analyzeNow()
	asked := a.count("approvals")
	_, err = a.server.WriteFix(t.Context(), x, fix.Basis, fix.Live, "", func(context.Context, *Fix, *autoscalingv1alpha1.AnalysisResult) error { return nil })
	var refused *engine.NotAllowedError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, engine.ReasonAppliedWithoutGit, refused.Reason)
	assert.Zero(t, a.git.Commits())
	assert.Equal(t, asked, a.count("approvals"))
	assert.Empty(t, a.agent.Messages())
}
