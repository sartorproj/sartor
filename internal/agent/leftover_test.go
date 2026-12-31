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

package agent

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/clusters"
)

func TestTailorings_WriteRemovesTheLastAnalysis(t *testing.T) {
	c := newCluster(t, "uid-1")
	w := Tailorings{c.client}
	now := metav1.NewTime(time.Now().Truncate(time.Second))
	left := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web", UID: "one"}}
	left.Status = autoscalingv1alpha1.TailoringStatus{
		LastAnalysis: &autoscalingv1alpha1.AnalysisResult{Timestamp: now}, PRNumber: 7,
		RecommendationHistory: []autoscalingv1alpha1.RecommendationPoint{{Time: now}},
	}
	require.NoError(t, c.client.Create(t.Context(), left))
	require.NoError(t, c.client.Status().Update(t.Context(), left))
	read := func() (*autoscalingv1alpha1.Tailoring, string) {
		t.Helper()
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(autoscalingv1alpha1.GroupVersion.WithKind("Tailoring"))
		require.NoError(t, c.client.Get(t.Context(), client.ObjectKeyFromObject(left), obj))
		var typed autoscalingv1alpha1.Tailoring
		require.NoError(t, c.client.Get(t.Context(), client.ObjectKeyFromObject(left), &typed))
		return &typed, collect.ControllerMark(obj)
	}
	write := func(imported string) *autoscalingv1alpha1.Tailoring {
		t.Helper()
		require.NoError(t, w.Write(t.Context(), &agentv1.TailoringStatus{Namespace: "shop", Name: "web", Uid: "one", Imported: imported}))
		got, _ := read()
		return got
	}
	_, mark := read()
	require.NotEmpty(t, mark)

	for _, other := range []string{"", "older"} {
		got := write(other)
		assert.NotNil(t, got.Status.LastAnalysis)
		assert.NotNil(t, got.Status.Summary)
		assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, autoscalingv1alpha1.ConditionTypeHistoryImported))
	}
	for range 2 {
		got := write(mark)
		assert.Nil(t, got.Status.LastAnalysis)
		assert.Equal(t, 7, got.Status.PRNumber)
		assert.Len(t, got.Status.RecommendationHistory, 1, "a controller goes on with it")
		assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, autoscalingv1alpha1.ConditionTypeHistoryImported))
		_, now := read()
		assert.Equal(t, mark, now, "what the agent writes doesn't count")
	}

	back, _ := read()
	back.Status.LastAnalysis, back.Status.PRNumber = &autoscalingv1alpha1.AnalysisResult{Timestamp: now}, 8
	require.NoError(t, c.client.Status().Update(t.Context(), back))
	assert.NotNil(t, write(mark).Status.LastAnalysis, "the controller has written since then")
}

func TestControllerMark(t *testing.T) {
	obj := func(status map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"status": status}}
	}
	own := map[string]any{"type": autoscalingv1alpha1.ConditionTypeAgentConnected}
	assert.Empty(t, collect.ControllerMark(obj(nil)))
	assert.Empty(t, collect.ControllerMark(obj(map[string]any{"summary": map[string]any{}, "conditions": []any{own}})))
	assert.NotEmpty(t, collect.ControllerMark(obj(map[string]any{"conditions": []any{own, map[string]any{"type": "Ready"}}})))
}

// TestAgent_RestoredDatabase has a server with a copy of the database from before
// the last pull request.
func TestAgent_RestoredDatabase(t *testing.T) {
	s := newServer(t)
	ca, _ := newAuthority(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1")
	c.putToken(s.token("shop", false))
	p := c.run(c.options(r, r.grpc), testTiming)
	secure := func() error { return r.hub.Secure(t.Context(), "shop") }
	eventually(t, func() bool { return s.connected("shop") }, "a connection")
	eventually(t, func() bool { return secure() == nil }, "a mark")
	first := string(c.secret().Data[secretMark])
	require.NotEmpty(t, first)
	require.NoError(t, secure())
	second := string(c.secret().Data[secretMark])
	assert.NotEqual(t, first, second)

	restored := func() bool {
		for _, problem := range s.cluster("shop").Problems {
			if problem.Code == clusters.ProblemDatabaseRestored {
				return true
			}
		}
		return false
	}
	p.stop()
	p = c.run(c.options(r, r.grpc), testTiming)
	eventually(t, func() bool { return secure() == nil }, "the same database after a restart")
	assert.False(t, restored())
	second = string(c.secret().Data[secretMark])

	// The agent stays connected while the database is replaced.
	_, err := s.db.Exec(t.Context(), "DELETE FROM agent_marks WHERE mark = $1", second)
	require.NoError(t, err)
	require.ErrorIs(t, secure(), clusters.ErrRestored)
	require.ErrorIs(t, secure(), clusters.ErrRestored, "until everything was compared")
	assert.True(t, restored())
	assert.Equal(t, second, string(c.secret().Data[secretMark]))

	_, err = s.db.Exec(t.Context(), "DELETE FROM agent_problems")
	require.NoError(t, err)
	require.NoError(t, secure())

	// It connects after that.
	p.stop()
	_, err = s.db.Exec(t.Context(), "DELETE FROM agent_marks")
	require.NoError(t, err)
	c.run(c.options(r, r.grpc), testTiming)
	eventually(t, restored, "a problem")

	// The same is true for a cluster that was removed, of which nothing is known.
	require.NoError(t, s.store.Remove(t.Context(), "shop", actor.Actor{Kind: actor.System}))
	c.putToken(s.token("shop", false))
	eventually(t, func() bool { return s.connected("shop") && restored() }, "a problem again")
}
