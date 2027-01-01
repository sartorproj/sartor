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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/service"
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
			for range 3 {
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

// A second change to an open pull request is written with exactly the approved values.
func TestUnreadKills_ApprovedForOpen(t *testing.T) {
	a := newApproving(t, askFirst)
	a.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration("1h"))
	a.server = a.another()
	a.kills(false, "")
	a.metrics.CPU = 0.15
	first := a.approved()
	a.apply()
	a.metrics.CPU = 0.1
	a.analyzeNow()
	second := a.request()
	require.NotEqual(t, first.ID, second.ID)
	require.NotNil(t, second.Content.PullRequest, "it goes into the open one")
	require.NoError(t, a.decide(bob, second, true))
	a.exec("UPDATE approvals SET try_at = now() + interval '1 hour' WHERE state = 'approved'")

	a.kills(false, unread)
	a.metrics.CPU = 0.3 // Nobody has approved what this needs.
	for range 3 {
		a.analyzeNow()
		require.Equal(t, approval.Approved, a.request().State, a.request().Message)
	}
	a.apply()
	assert.Equal(t, approval.Used, a.request().State, a.request().Message)
	assert.Equal(t, 2, a.git.Commits())
	require.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, provider.StateOpen, a.git.PullRequests()[0].State)
	assert.Empty(t, a.git.Comments(1))
	content, _ := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
	assert.Contains(t, content, "cpu: 120m")
	assert.Contains(t, content, "memory: 512Mi")
}

// besideKilled has the container app, which was OOM-killed, and side, which restarted. When a
// detail query fails, only the OOM kills of side are unknown.
func besideKilled(t *testing.T, policy, cooldown string) (a *approving, fail func(bool)) {
	const file = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
        - name: app
          resources:
            requests: {cpu: 200m, memory: 1Gi}
            limits: {memory: 1Gi}
        - name: side
          resources:
            requests: {cpu: 200m, memory: 1Gi}
            limits: {memory: 1Gi}
`
	d := deployment("api")
	app := &d.Spec.Template.Spec.Containers[0]
	app.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}
	side := *app.DeepCopy()
	side.Name = "side"
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, side)
	a = newApprovingOf(t, policy, d)
	a.git.SetFile("main", "east.yaml", file)
	a.metrics.Containers = []string{"app", "side"}
	a.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration(cooldown))
	a.server = a.another()

	var failing atomic.Bool
	a.metrics.Before = func(w http.ResponseWriter, query string) bool {
		var results []string
		add := func(container, signal, value string) {
			results = append(results, fmt.Sprintf(`{"metric": {"container": "%s", "sartor_signal": "%s"}, "value": [0, "%s"]}`, container, signal, value))
		}
		switch {
		case strings.Contains(query, `"oom_possible"`):
			for container, times := range map[string]string{"app": "2", "side": "1"} {
				add(container, "oom_possible", times)
				add(container, "restarts", times)
				add(container, "termination_reasons", "9")
			}
		case strings.Contains(query, `"oom_kills"`):
			add("app", "oom_kills", "2")
			add("side", "oom_kills", "0")
		case strings.Contains(query, `"oom_memory"`) && failing.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		case strings.Contains(query, `"oom_memory"`):
			add("app", "oom_memory", "1073741824")
		default:
			return false
		}
		_, _ = fmt.Fprintf(w, `{"status": "success", "data": {"resultType": "vector", "result": [%s]}}`, strings.Join(results, ","))
		return true
	}
	return a, failing.Store
}

// A known OOM kill of another container changes nothing: the open pull request can have its fix.
func TestUnreadKills_BesideKnown(t *testing.T) {
	for policyName, policy := range map[string]string{"with approvals": askFirst, "without approvals": ""} {
		for _, cooldown := range []string{"1m", "168h"} {
			for _, edited := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, cooldown %s, edited %t", policyName, cooldown, edited), func(t *testing.T) {
					t.Parallel()
					a, fail := besideKilled(t, policy, cooldown)
					if a.analyzeNow(); policy != "" {
						require.NoError(t, a.decide(bob, a.request(), true))
						a.apply()
					}
					branch := a.status(a.east, "api").BranchName
					content, _ := a.git.File(branch, "east.yaml")
					require.Contains(t, content, "memory: 1229Mi", "app is raised")
					require.Contains(t, content, "memory: 512Mi", "side is lowered")
					if edited {
						a.git.SetFile(branch, "east.yaml", strings.ReplaceAll(content, "memory: 512Mi", "memory: 600Mi"))
					}
					before, body := a.everything(), a.git.Body(1)

					fail(true)
					for range 3 {
						s := a.analyzeNow()
						require.Contains(t, s.LastAnalysis.Explanation.Containers[0].Guards[len(s.LastAnalysis.Explanation.Containers[0].Guards)-1].Message, "was OOM-killed at least")
						assert.Equal(t, engine.ReasonSignalsUnavailable, readyCondition(t, s).Reason)
						assert.Equal(t, before, a.everything())
						assert.Equal(t, body, a.git.Body(1))
					}
					fail(false)
					assert.NotEqual(t, engine.ReasonSignalsUnavailable, readyCondition(t, a.analyzeNow()).Reason)
					if !edited {
						assert.Equal(t, before, a.everything())
					}
				})
			}
		}
		t.Run(policyName+", nothing open", func(t *testing.T) {
			t.Parallel()
			a, fail := besideKilled(t, policy, "1m")
			fail(true)
			for range 3 {
				a.analyzeNow()
				assert.Empty(t, a.git.PullRequests())
				assert.Zero(t, a.count("approvals"))
			}
			fail(false)
			if a.analyzeNow(); policy != "" {
				require.NoError(t, a.decide(bob, a.request(), true))
				a.apply()
			}
			content, _ := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
			assert.Contains(t, content, "memory: 1229Mi", "the raise only waited")
		})
	}
}

// Nobody can write the last analysis by hand either.
func TestUnreadKills_Apply(t *testing.T) {
	a := newApproving(t, "")
	a.kills(false, unread)
	a.analyzeNow()
	item := (&asking{fixture: a.fixture, server: a.server, git: a.git, east: a.east}).apply(true)
	assert.Equal(t, service.ResultSkipped, item.Result)
	assert.Equal(t, service.SkipKillsUnread, item.Reason)
	assert.Zero(t, a.git.Commits())
}
