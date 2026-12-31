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

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agent"
	"github.com/sartorproj/sartor/internal/agent/collect"
)

// TestEnvtest_BackFromTheServer runs the controller again after a server was in
// charge, whose agent has removed the last analysis.
func TestEnvtest_BackFromTheServer(t *testing.T) {
	for name, closed := range map[string]bool{"open": false, "ignored": true} {
		t.Run(name, func(t *testing.T) {
			e := newPREnv(t)
			ctx := context.Background()
			req := ctrl.Request{NamespacedName: e.key}
			now := time.Now()
			analyzer := e.analyzer(func() time.Time { return now })
			_, err := analyzer.Reconcile(ctx, req)
			require.NoError(t, err)
			if closed {
				e.git.SetPRState(1, "closed", false)
				e.git.SetLabels(1, SartorIgnoreLabel)
				tracker := &PullRequestReconciler{Client: e.client, ControllerNamespace: "example", NewGitProvider: e.newProvider}
				_, err = tracker.Reconcile(ctx, req)
				require.NoError(t, err)
			}
			before := e.stored(t)
			require.Equal(t, 1, before.Status.PRNumber)
			require.Equal(t, closed, before.Status.Ignored)

			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(autoscalingv1alpha1.GroupVersion.WithKind("Tailoring"))
			require.NoError(t, e.client.Get(ctx, e.key, obj))
			require.NoError(t, agent.Tailorings{Client: e.client}.Write(ctx, &agentv1.TailoringStatus{
				Namespace: e.key.Namespace, Name: e.key.Name, Uid: string(before.UID), Imported: collect.ControllerMark(obj),
			}))
			moved := e.stored(t)
			require.Nil(t, moved.Status.LastAnalysis)
			require.NotNil(t, moved.Status.Summary)

			now = now.Add(24 * time.Hour)
			_, err = analyzer.Reconcile(ctx, req)
			require.NoError(t, err)
			after := e.stored(t)
			assert.NotNil(t, after.Status.LastAnalysis)
			assert.Nil(t, after.Status.Summary)
			for _, condition := range []string{autoscalingv1alpha1.ConditionTypeAgentConnected, autoscalingv1alpha1.ConditionTypeHistoryImported} {
				assert.Nil(t, meta.FindStatusCondition(after.Status.Conditions, condition))
			}
			assert.Len(t, after.Status.RecommendationHistory, 2)
			assert.Equal(t, before.Status.Changes[0].Before, after.Status.Changes[0].Before)
			assert.Equal(t, 1, after.Status.PRNumber)
			assert.Equal(t, closed, after.Status.Ignored)
			assert.Len(t, e.git.PullRequests(), 1, "no other pull request")
		})
	}
}
