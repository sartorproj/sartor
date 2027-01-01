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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// The template and Git have cpu 200m and memory 1Gi, and the agent gives the pods 120m and 512Mi.

func agentDone(t *testing.T) *applying {
	t.Helper()
	a := newStarted(t)
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone)
	return a
}

// inGit changes the base branch.
func (a *applying) inGit(oldNew ...string) {
	a.t.Helper()
	file, ok := a.git.File("main", "east.yaml")
	require.True(a.t, ok)
	changed := strings.NewReplacer(oldNew...).Replace(file)
	require.NotEqual(a.t, file, changed)
	a.git.SetFile("main", "east.yaml", changed)
}

// inPR returns the values in the branch of the pull request.
func (a *applying) inPR() string {
	a.t.Helper()
	file, _ := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
	var out []string
	for l := range strings.Lines(file) {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "cpu:") || strings.HasPrefix(l, "memory:") {
			out = append(out, l)
		}
	}
	return strings.Join(out, " ")
}

func (a *applying) again(times int) {
	a.t.Helper()
	for range times {
		a.later.Add(int64(24 * time.Hour))
		a.analyzeNow()
		a.apply()
	}
}

func (a *applying) ready() string {
	a.t.Helper()
	return readyCondition(a.t, a.status(a.east, "api")).Message
}

// A pull request with the applied values stays as it is, also after the cooldown.
func TestKeepHigher_AgentStays(t *testing.T) {
	a := agentDone(t)
	_, err := a.live()
	require.NoError(t, err)
	want, commits := a.inPR(), a.git.Commits()
	require.Equal(t, "cpu: 120m memory: 512Mi", want)
	a.again(4)
	assert.Equal(t, want, a.inPR())
	assert.Equal(t, commits, a.git.Commits())
	assert.NotContains(t, a.ready(), "stays at")
	assert.NotContains(t, a.ready(), "can be closed")
}

// Somebody raises one value in Git while it is open. Only that one is set back, and only once.
func TestKeepHigher_AgentRaisedLater(t *testing.T) {
	a := agentDone(t)
	_, err := a.live()
	require.NoError(t, err)
	a.inGit("200m", "400m")
	a.again(1)
	assert.Equal(t, "cpu: 400m memory: 512Mi", a.inPR())
	assert.Equal(t, 2, a.git.Commits())
	assert.Contains(t, a.ready(), "stays at 400m in Git")
	assert.NotContains(t, a.ready(), "120m that is running", "Git is compared with the template")
	assert.NotContains(t, a.ready(), "memory request of container app stays")
	a.again(3)
	assert.Equal(t, "cpu: 400m memory: 512Mi", a.inPR())
	assert.Equal(t, 2, a.git.Commits())
}

// Git is above the template before somebody asks for the pull request.
func TestKeepHigher_AgentRaisedBefore(t *testing.T) {
	t.Run("one value", func(t *testing.T) {
		a := agentDone(t)
		a.inGit("200m", "400m")
		_, err := a.live()
		require.NoError(t, err)
		assert.Equal(t, "cpu: 400m memory: 512Mi", a.inPR())
		assert.Contains(t, a.git.PullRequests()[0].Body, "stays at 400m in Git")
		a.again(3)
		assert.Equal(t, "cpu: 400m memory: 512Mi", a.inPR())
		assert.Equal(t, 1, a.git.Commits())
	})
	for name, policy := range map[string]string{"all": "", "all, with approvals": `{"priority": 9, "guardrails": {"approval": {"required": true}}}`} {
		t.Run(name, func(t *testing.T) {
			a := agentDone(t)
			if policy != "" {
				a.policy("git", policy)
			}
			a.inGit("200m", "400m", "1Gi", "2Gi")
			_, err := a.live()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "400m", "the reason is missing")
			assert.NotContains(t, err.Error(), "has these values already")
			assert.Zero(t, a.git.Commits())
		})
	}
}

// Without the rule, the values go to Git whatever it has, and stay there.
func TestKeepHigher_AgentRuleOff(t *testing.T) {
	a := agentDone(t)
	a.policy("off", `{"priority": 9, "settings": {"applyWith": "agent", "keepHigherGitValues": false}}`)
	a.inGit("200m", "400m")
	_, err := a.live()
	require.NoError(t, err)
	a.again(3)
	assert.Equal(t, "cpu: 120m memory: 512Mi", a.inPR())
	assert.Equal(t, 1, a.git.Commits())
}

// The change is undone in the cluster while the pull request is open. Git has what the template has.
func TestKeepHigher_AgentUndone(t *testing.T) {
	a := agentDone(t)
	_, err := a.live()
	require.NoError(t, err)
	a.undo(bob)
	a.orders()
	a.follow()
	require.False(t, a.entry().Active)
	a.again(3)
	assert.Equal(t, 1, a.git.Commits())
	assert.Equal(t, "cpu: 120m memory: 512Mi", a.inPR())
	assert.Equal(t, provider.StateOpen, a.git.PullRequests()[0].State)
}
