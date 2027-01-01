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
package engine

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/store"
)

// raised plans a raise for the container app, which has 500m and 512Mi and should have 750m
// and 615Mi.
func raised(t *testing.T, change func(*autoscalingv1alpha1.Tailoring, *Basis, *Short)) (*Raised, error) {
	t.Helper()
	tl, basis, objects := toRaise(t)
	short := Short{Container: "app", Memory: true}
	if change != nil {
		change(tl, basis, &short)
	}
	e := &Engine{Store: store.Kubernetes{Client: objects}}
	return e.PlanRaise(t.Context(), tl, wbAtelier("", wbControllerNS), basis, []Short{short}, "Why. ", logr.Discard())
}

// toRaise returns the workload of raised, with what the engine reads.
func toRaise(t *testing.T) (*autoscalingv1alpha1.Tailoring, *Basis, client.Client) {
	t.Helper()
	tl := mmTailoring("api")
	now := autoscalingv1alpha1.ResourceRequirements{Requests: values("500m", "512Mi"), Limits: values("500m", "512Mi")}
	basis := &Basis{
		Analysis: &autoscalingv1alpha1.AnalysisResult{Containers: []autoscalingv1alpha1.ContainerRecommendation{{
			Name: "app", Current: now, Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: values("250m", "615Mi"), Limits: values("750m", "615Mi")},
		}}},
		Live:        map[string]autoscalingv1alpha1.ResourceRequirements{"app": now},
		KilledAt:    map[string]*resource.Quantity{"app": q("512Mi")},
		ThrottledAt: map[string]*resource.Quantity{"app": q("500m")},
	}
	return tl, basis, fake.NewClientBuilder().WithScheme(unitScheme(t)).WithObjects(fitProfile(mmTailoringNS, "percentile", "")).Build()
}

func TestPlanRaise(t *testing.T) {
	r, err := raised(t, nil)
	require.NoError(t, err)
	require.Nil(t, r.Blocked)
	assert.Equal(t, "615Mi", r.After[0].Limits.Memory.String())
	assert.Nil(t, r.After[0].Limits.CPU)
	assert.Nil(t, r.After[0].Requests.CPU, "it would be lower")
	assert.Contains(t, r.Request.Body, "Why. ")
	assert.Equal(t, "chore(sartor): raise resources of Deployment apps/web, which ran short", r.Request.CommitMessage)

	r, err = raised(t, func(_ *autoscalingv1alpha1.Tailoring, _ *Basis, s *Short) { s.Memory, s.CPU = false, true })
	require.NoError(t, err)
	assert.Equal(t, "750m", r.After[0].Limits.CPU.String())
	assert.Nil(t, r.After[0].Requests, "the live one stays")

	r, err = raised(t, func(tl *autoscalingv1alpha1.Tailoring, b *Basis, _ *Short) {
		tl.Spec.Target.Component = "worker"
		b.Analysis.Containers[0].Recommended.Requests = nil
	})
	require.NoError(t, err)
	assert.Contains(t, r.Request.CommitMessage, "which ran short (worker)")

	// The agent has raised the live limit already, and Git has the old one.
	r, err = raised(t, func(_ *autoscalingv1alpha1.Tailoring, b *Basis, s *Short) {
		live := b.Live["app"]
		live.Limits = values("500m", "615Mi")
		b.Live["app"], s.Patched = live, q("512Mi")
	})
	require.NoError(t, err)
	assert.Equal(t, "512Mi", r.Before[0].Limits.Memory.String())
	assert.Equal(t, "615Mi", r.After[0].Limits.Memory.String())
}

func TestPlanRaise_Not(t *testing.T) {
	cpu := func(s *Short) { s.Memory, s.CPU = false, true }
	for name, tt := range map[string]struct {
		change func(*autoscalingv1alpha1.Tailoring, *Basis, *Short)
		reason string
	}{
		"excluded": {func(tl *autoscalingv1alpha1.Tailoring, _ *Basis, _ *Short) {
			tl.Spec.ExcludeContainers = []string{"app"}
		}, ReasonExcluded},
		"not analyzed": {func(_ *autoscalingv1alpha1.Tailoring, _ *Basis, s *Short) { s.Container = "other" }, ReasonNotAnalyzed},
		"init container": {func(_ *autoscalingv1alpha1.Tailoring, b *Basis, _ *Short) {
			b.Analysis.Containers[0].Role = autoscalingv1alpha1.ContainerRoleInit
		}, ReasonExcluded},
		"unknown kill": {func(_ *autoscalingv1alpha1.Tailoring, b *Basis, _ *Short) { b.KilledAt = nil }, ReasonLimitUnknown},
		"no cpu limit": {func(_ *autoscalingv1alpha1.Tailoring, b *Basis, s *Short) {
			cpu(s)
			b.Analysis.Containers[0].Current.Limits = nil
		}, ReasonNoCPULimit},
		"unknown throttling": {func(_ *autoscalingv1alpha1.Tailoring, b *Basis, s *Short) { cpu(s); b.ThrottledAt = nil }, ReasonLimitUnknown},
		"not often": {func(_ *autoscalingv1alpha1.Tailoring, b *Basis, s *Short) {
			cpu(s)
			b.Analysis.Containers[0].Recommended.Limits = values("500m", "615Mi")
		}, ReasonNotOften},
		"only the memory request": {func(_ *autoscalingv1alpha1.Tailoring, b *Basis, _ *Short) {
			b.Live["app"] = autoscalingv1alpha1.ResourceRequirements{Requests: values("500m", "256Mi"), Limits: values("500m", "615Mi")}
		}, ReasonEnoughAlready},
		"the memory it was killed with": {func(_ *autoscalingv1alpha1.Tailoring, b *Basis, _ *Short) {
			b.Live["app"] = autoscalingv1alpha1.ResourceRequirements{Requests: values("500m", "256Mi"), Limits: values("500m", "256Mi")}
			b.Analysis.Containers[0].Recommended = autoscalingv1alpha1.ResourceRequirements{Requests: values("250m", "512Mi"), Limits: values("750m", "512Mi")}
		}, ReasonGuardrailLimit},
		"only the cpu request": {func(_ *autoscalingv1alpha1.Tailoring, b *Basis, s *Short) {
			cpu(s)
			b.Live["app"] = autoscalingv1alpha1.ResourceRequirements{Requests: values("100m", "512Mi"), Limits: values("500m", "512Mi")}
			b.Analysis.Containers[0].Recommended.Limits = values("500m", "615Mi")
		}, ReasonNotOften},
		"has more": {func(_ *autoscalingv1alpha1.Tailoring, b *Basis, _ *Short) {
			b.Live["app"] = autoscalingv1alpha1.ResourceRequirements{Requests: values("500m", "1Gi"), Limits: values("500m", "1Gi")}
		}, ReasonEnoughAlready},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := raised(t, tt.change)
			var why *NoRaise
			require.ErrorAs(t, err, &why)
			assert.Equal(t, tt.reason, why.Reason, why.Message)
			assert.Equal(t, why.Message, err.Error())
		})
	}
	_, err := (&Engine{}).shortOnly(mmTailoring("api"), &Basis{}, nil)
	assert.EqualError(t, err, "No container ran short")
}

func TestPlanRaise_Blocked(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*autoscalingv1alpha1.Tailoring)
		reason string
	}{
		"paused":  {func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Paused = true }, "Paused"},
		"ignored": {func(tl *autoscalingv1alpha1.Tailoring) { tl.Status.Ignored = true }, ReasonIgnored},
		"another target": {func(tl *autoscalingv1alpha1.Tailoring) {
			other := tl.TargetIdentity()
			other.Name = "old"
			tl.Status.PRNumber, tl.Status.PRUrl = 7, "https://example.com/7"
			tl.Status.Changes = []autoscalingv1alpha1.ChangeRecord{{PRNumber: 7, PRUrl: tl.Status.PRUrl, State: "open", Target: &other}}
			tl.Status.Conditions = []metav1.Condition{{Type: ConditionTypePRMerged}}
		}, ReasonOtherTargetPullRequest},
		"a place that isn't valid": {func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.WriteBack.Repository = "../web" }, ReasonInvalidGitPlace},
	} {
		t.Run(name, func(t *testing.T) {
			r, err := raised(t, func(tl *autoscalingv1alpha1.Tailoring, _ *Basis, _ *Short) { tt.change(tl) })
			require.NoError(t, err)
			require.NotNil(t, r.Blocked)
			assert.Equal(t, tt.reason, r.Blocked.Reason, r.Blocked.Message)
			assert.NotEmpty(t, r.After, "the values are known")
		})
	}
}

// The fix of an alert is a pull request, and the workload gets its changes without one.
func TestPlanRaise_AppliedWithoutGit(t *testing.T) {
	tl, basis, objects := toRaise(t)
	e := &Engine{Store: store.Kubernetes{Client: objects}, decided: &Decided{Agent: &writeback.AgentTarget{Live: basis.Live}}}
	r, err := e.PlanRaise(t.Context(), tl, wbAtelier("", wbControllerNS), basis, []Short{{Container: "app", Memory: true}}, "Why. ", logr.Discard())
	require.NoError(t, err)
	require.NotNil(t, r.Blocked)
	assert.Equal(t, ReasonAppliedWithoutGit, r.Blocked.Reason)
	assert.Equal(t, "615Mi", r.After[0].Limits.Memory.String(), "the values are known")
	assert.Empty(t, r.Request.Updates)
}

func TestPlanRaise_OnlyTheContainer(t *testing.T) {
	r, err := raised(t, func(tl *autoscalingv1alpha1.Tailoring, b *Basis, _ *Short) {
		b.Scaling = &autoscalingv1alpha1.ScalingSummary{VPA: []autoscalingv1alpha1.VPARecommendation{{Name: "web", Containers: []autoscalingv1alpha1.VPAContainerBounds{
			{Name: "app", MinAllowed: values("100m", "100Mi"), MaxAllowed: values("1", "1Gi")},
		}}}}
	})
	require.NoError(t, err)
	assert.Nil(t, r.Request.VPABounds)
	assert.Nil(t, r.Request.Autoscaler)
	assert.Nil(t, r.Request.AlignedResources)
}

func TestPlanRaise_CPUWithUnknownKill(t *testing.T) {
	r, err := raised(t, func(_ *autoscalingv1alpha1.Tailoring, b *Basis, s *Short) { s.CPU, b.KilledAt = true, nil })
	require.NoError(t, err)
	assert.Equal(t, "750m", r.After[0].Limits.CPU.String())
	assert.Nil(t, r.After[0].Limits.Memory, "nobody knows what it had")
	assert.Nil(t, r.After[0].Requests)
}
