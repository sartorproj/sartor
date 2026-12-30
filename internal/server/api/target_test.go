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

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// observed records the current target as the analyzed one.
func observed(t *autoscalingv1alpha1.Tailoring) {
	target := t.TargetIdentity()
	t.Status.ObservedTarget = &target
	t.Generation, t.Status.ObservedGeneration = 1, 1
}

func gone(t *autoscalingv1alpha1.Tailoring) {
	t.Status.TargetFound = false
	meta.SetStatusCondition(&t.Status.Conditions, metav1.Condition{
		Type: engine.ConditionTypeTargetFound, Status: metav1.ConditionFalse, Reason: engine.ReasonTargetNotFound,
	})
}

func getJSON[T any](t *testing.T, h *Handler, path string) T {
	t.Helper()
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out struct {
		Data T `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out.Data
}

func TestOtherTarget_IsNeverShownOrApplied(t *testing.T) {
	for name, edit := range map[string]func(*autoscalingv1alpha1.Tailoring){
		"name":      func(t *autoscalingv1alpha1.Tailoring) { t.Spec.Target.Name = "renamed" },
		"kind":      func(t *autoscalingv1alpha1.Tailoring) { t.Spec.Target.Kind = "StatefulSet" },
		"namespace": func(t *autoscalingv1alpha1.Tailoring) { t.Spec.Target.Namespace = "example-jobs" },
		"cluster":   func(t *autoscalingv1alpha1.Tailoring) { t.Spec.Target.Cluster = recClusterB },
	} {
		t.Run(name, func(t *testing.T) {
			tl := recTailoring(recClusterA, "web", observed, edit, func(t *autoscalingv1alpha1.Tailoring) {
				t.Generation = 2
				t.Status.Provisioning = autoscalingv1alpha1.ProvisioningUnder
			})
			env := newRecEnv(t, recAtelier(), recSecret(), tl)
			s := env.connect(t)

			recs := s.list(nil).Recommendations
			require.Len(t, recs, 1)
			assert.False(t, recs[0].Applicable)
			assert.Equal(t, skipTargetChanged, recs[0].NotApplicableReason)
			assert.Contains(t, recs[0].NotApplicableMessage, "Deployment example-namespace/web in example-cluster-a")
			assert.Empty(t, recs[0].Containers)
			assert.Equal(t, excludedNoAnalysis, recs[0].EstimatedSaving.Unavailable)

			got := s.apply(map[string]any{"namespace": "*", "dryRun": false, "confirm": true})
			assert.Equal(t, map[string]int{skipTargetChanged: 1}, got.SkippedByReason)
			env.requireNoWrites(t)

			detail := decodeTool[MCPTailoringDetail](t, callTool(t, s.session(), "get_tailoring", map[string]any{"namespace": recNamespace, "name": tl.Name}))
			assert.Nil(t, detail.Status.LastAnalysis)
			assert.Empty(t, detail.Explanation.Containers)

			path := recNamespace + "/" + tl.Name
			stored := getJSON[autoscalingv1alpha1.Tailoring](t, env.h, "/api/v1/tailorings/"+path)
			assert.Nil(t, stored.Status.LastAnalysis)
			assert.Equal(t, "web", stored.Status.ObservedTarget.Name, "whose analysis was hidden")
			assert.Empty(t, getJSON[ExplanationResponse](t, env.h, "/api/v1/tailorings/"+path+"/explanation").Containers)
			assert.Nil(t, getJSON[*autoscalingv1alpha1.AnalysisResult](t, env.h, "/api/v1/recommendations/"+path))
			assert.Empty(t, getJSON[[]TailoringSummary](t, env.h, "/api/v1/tailorings")[0].LastAnalysis)
			assert.Zero(t, getJSON[DashboardStats](t, env.h, "/api/v1/dashboard/stats").UnderProvisioned)

			savings := getJSON[SavingsReport](t, env.h, "/api/v1/analytics/savings")
			assert.Zero(t, savings.Totals.CPU.NetCores)
			assert.Equal(t, SavingsCounts{Total: 1, SkippedNoAnalysis: 1}, savings.Tailorings)
			assert.Empty(t, getJSON[TopGainsReport](t, env.h, "/api/v1/analytics/top-gains").ByCPU)
		})
	}
}

func TestTargetUnknown_BlocksOnlyApplying(t *testing.T) {
	legacy := func(generation int64) func(*autoscalingv1alpha1.Tailoring) {
		return func(t *autoscalingv1alpha1.Tailoring) { t.Generation, t.Status.ObservedGeneration = generation, 1 }
	}
	env := newRecEnv(t, recAtelier(), recSecret(),
		recTailoring(recClusterA, "as-analyzed", legacy(1)),
		recTailoring(recClusterA, "edited", legacy(2)),
		recTailoring(recClusterA, "older", func(t *autoscalingv1alpha1.Tailoring) { t.Generation = 4 }),
	)
	s := env.connect(t)
	reasons := map[string]string{}
	for _, r := range s.list(nil).Recommendations {
		reasons[r.Target.Name] = r.NotApplicableReason
		assert.NotEmpty(t, r.Containers, r.Target.Name)
		assert.Empty(t, r.EstimatedSaving.Unavailable, r.Target.Name)
	}
	assert.Equal(t, map[string]string{"as-analyzed": "", "edited": skipTargetUnknown, "older": ""}, reasons)
	assert.Equal(t, 3, getJSON[SavingsReport](t, env.h, "/api/v1/analytics/savings").Tailorings.Included, "an upgrade empties nothing")

	got := s.apply(map[string]any{"namespace": "*", "dryRun": false, "confirm": true})
	assert.Equal(t, 2, got.Applied)
	assert.Equal(t, map[string]int{skipTargetUnknown: 1}, got.SkippedByReason)
}

func TestApply_OpenPullRequestOfAnotherTarget(t *testing.T) {
	ctx := context.Background()
	old := recTailoring(recClusterA, "web", func(t *autoscalingv1alpha1.Tailoring) { t.Spec.Target.Name = "old" }, observed)
	env := newRecEnv(t, recAtelier(), recSecret(), old)
	s := env.connect(t)
	write := map[string]any{"cluster": recClusterA, "dryRun": false, "confirm": true}
	require.Equal(t, 1, s.apply(write).Applied)

	key := client.ObjectKeyFromObject(old)
	stored := func() *autoscalingv1alpha1.Tailoring {
		tl := &autoscalingv1alpha1.Tailoring{}
		require.NoError(t, env.client.Get(ctx, key, tl))
		return tl
	}
	tl := stored()
	number := tl.Status.PRNumber
	tl.Spec.Target.Name = "web"
	require.NoError(t, env.client.Update(ctx, tl))
	manifest, _ := env.git.File("main", tl.Spec.WriteBack.Path)
	env.git.SetFile("main", tl.Spec.WriteBack.Path, strings.ReplaceAll(manifest, "name: old", "name: web"))
	tl = stored()
	target := tl.TargetIdentity()
	tl.Status.ObservedTarget = &target
	require.NoError(t, env.client.Status().Update(ctx, tl))
	commits := env.git.Commits()

	// Nothing tracks the pull request, so only Git knows its state.
	got := s.apply(write)
	assert.Equal(t, 1, got.Failed)
	assert.Contains(t, got.Workloads[0].Message, "changes Deployment example-namespace/old in example-cluster-a: it was opened for another workload")

	tl = stored()
	meta.SetStatusCondition(&tl.Status.Conditions, metav1.Condition{
		Type: engine.ConditionTypePRMerged, Status: metav1.ConditionFalse, Reason: engine.ReasonPullRequestOpen,
	})
	require.NoError(t, env.client.Status().Update(ctx, tl))
	got = s.apply(write)
	assert.Equal(t, map[string]int{skipOtherTargetPR: 1}, got.SkippedByReason)
	assert.Contains(t, got.Workloads[0].Message, "for Deployment example-namespace/old in example-cluster-a is still open")
	assert.Equal(t, skipOtherTargetPR, s.list(nil).Recommendations[0].NotApplicableReason)
	assert.Equal(t, commits, env.git.Commits())

	// Closed, but the record was not updated because tracking was off.
	env.git.SetPRState(number, provider.StateClosed, false)
	tl = stored()
	meta.RemoveStatusCondition(&tl.Status.Conditions, engine.ConditionTypePRMerged)
	require.NoError(t, env.client.Status().Update(ctx, tl))
	got = s.apply(write)
	require.Equal(t, 1, got.Applied)
	tl = stored()
	assert.NotEqual(t, number, tl.Status.PRNumber)
	assert.Equal(t, "web", tl.Status.Changes[0].Target.Name)
	assert.Equal(t, "old", tl.Status.Changes[1].Target.Name)
}

// TestApply_TargetChangedMeanwhile edits the Tailoring after the plan was made
// and before anything is written.
func TestApply_TargetChangedMeanwhile(t *testing.T) {
	env := newRecEnv(t, recAtelier(), recSecret(), recTailoring(recClusterA, "web", observed))
	options := env.writeOptions()
	newProvider := options.NewGitProvider
	options.NewGitProvider = func(cfg provider.Config) (provider.Provider, error) {
		tl := &autoscalingv1alpha1.Tailoring{}
		require.NoError(t, env.client.Get(context.Background(), client.ObjectKey{Namespace: recNamespace, Name: "web-" + recClusterA}, tl))
		tl.Spec.Target.Name = "renamed"
		tl.Generation++
		require.NoError(t, env.client.Update(context.Background(), tl))
		return newProvider(cfg)
	}
	s := &recSession{t: t, cs: connectMCPWithWrites(t, env.h, options)}
	got := s.apply(map[string]any{"cluster": recClusterA, "dryRun": false, "confirm": true})
	assert.Equal(t, 1, got.Failed)
	assert.Contains(t, got.Workloads[0].Message, "nothing was written: the Tailoring was edited")
	assert.Empty(t, env.git.Calls)
}

func TestApply_RecordsTheTarget(t *testing.T) {
	env := newRecEnv(t, recAtelier(), recSecret(), recTailoring(recClusterA, "web", observed))
	require.Equal(t, 1, env.connect(t).apply(map[string]any{"cluster": recClusterA, "dryRun": false, "confirm": true}).Applied)
	stored := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, env.client.Get(context.Background(), client.ObjectKey{Namespace: recNamespace, Name: "web-" + recClusterA}, stored))
	require.Len(t, stored.Status.Changes, 1)
	assert.Equal(t, stored.TargetIdentity(), *stored.Status.Changes[0].Target)
}

func TestDeletedTarget_DoesNotCount(t *testing.T) {
	under := func(t *autoscalingv1alpha1.Tailoring) { t.Status.Provisioning = autoscalingv1alpha1.ProvisioningUnder }
	env := newRecEnv(t, recAtelier(), recSecret(),
		recTailoring(recClusterA, "web", observed, under),
		recTailoring(recClusterA, "deleted", observed, under, gone),
		recTailoring(recClusterA, "pending", func(t *autoscalingv1alpha1.Tailoring) {
			t.Status = autoscalingv1alpha1.TailoringStatus{}
			gone(t)
		}),
	)
	assert.Equal(t, 1, getJSON[DashboardStats](t, env.h, "/api/v1/dashboard/stats").UnderProvisioned)
	for _, summary := range getJSON[[]TailoringSummary](t, env.h, "/api/v1/tailorings") {
		assert.Equal(t, summary.TargetName == "web", summary.Provisioning != "", summary.TargetName)
	}

	want := SavingsCounts{Total: 3, Included: 1, SkippedNoAnalysis: 1, SkippedTargetNotFound: 1}
	savings := getJSON[SavingsReport](t, env.h, "/api/v1/analytics/savings")
	assert.Equal(t, want, savings.Tailorings)
	assert.InDelta(t, 0.6, savings.Totals.CPU.NetCores, 1e-9, "2 x (500m - 200m) of web")
	assert.Equal(t, want, getJSON[TopGainsReport](t, env.h, "/api/v1/analytics/top-gains").Tailorings)

	workloads := getJSON[WorkloadSavingsReport](t, env.h, "/api/v1/analytics/savings/workloads")
	assert.Equal(t, want, workloads.Tailorings)
	for _, w := range workloads.Workloads {
		if w.WorkloadName == "deleted" {
			assert.Equal(t, excludedTargetNotFound, *w.ExcludedReason)
			assert.Nil(t, w.Replicas)
		}
	}
}

func TestManagedWorkloads_WithoutDeletedTargets(t *testing.T) {
	web, deleted, pending := fleetTailoring("web", "app"), fleetTailoring("deleted", "app"), fleetTailoring("pending")
	observed(&web)
	observed(&deleted)
	gone(&deleted)
	pending.Status = autoscalingv1alpha1.TailoringStatus{}
	gone(&pending)
	managed, excluded := managedWorkloads([]*autoscalingv1alpha1.Tailoring{&web, &deleted, &pending}, "")
	require.Len(t, managed, 1)
	assert.Equal(t, "web", managed[0].Name)
	assert.Equal(t, FleetExcluded{NotAnalyzed: 1, TargetNotFound: 1}, excluded)
}

func TestVerifiedSavings_StayWithTheirTarget(t *testing.T) {
	merged := time.Now().Add(-time.Hour)
	tl := fleetTailoring("example-api", "app")
	tl.Spec.Target.Cluster = "east"
	tl.Status.Changes = []autoscalingv1alpha1.ChangeRecord{verifiedChange(1, merged)}
	observed(&tl)
	before := buildVerifiedSavingsReport([]autoscalingv1alpha1.Tailoring{tl}, SavingsPricing{})
	require.Positive(t, before.Totals.CPUCores)
	total := func(t *testing.T, tl *autoscalingv1alpha1.Tailoring) {
		t.Helper()
		got := buildVerifiedSavingsReport([]autoscalingv1alpha1.Tailoring{*tl}, SavingsPricing{})
		assert.InDelta(t, before.Totals.CPUCores, got.Totals.CPUCores, 1e-9)
		assert.Equal(t, "east", got.Changes[0].Cluster)
	}

	deleted := *tl.DeepCopy()
	gone(&deleted)
	total(t, &deleted)

	// The new target requests more than the pull request wrote for the old one.
	moved := *tl.DeepCopy()
	moved.Spec.Target.Name, moved.Spec.Target.Cluster = "example-web", "west"
	hideOtherTarget(&moved)
	total(t, &moved)
	target := moved.TargetIdentity()
	moved.Status.ObservedTarget = &target
	moved.Status.LastAnalysis = tl.Status.LastAnalysis.DeepCopy()
	moved.Status.LastAnalysis.Containers[0].Current = resourceRecord("app", "64", "64Gi", "").ResourceRequirements
	total(t, &moved)

	events := func(query string) []FleetEvent {
		return fleetChanges([]autoscalingv1alpha1.Tailoring{moved}, newFleetQuery(t, query), merged.Add(-time.Hour), nil).Events
	}
	assert.Len(t, events("cluster=east"), 1, "listed in the cluster it was made in")
	assert.Empty(t, events("cluster=west"))
}
