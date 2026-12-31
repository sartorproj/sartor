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
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/store"
)

// TestRecordApplied has two changes of a workload. The first one was watched when the second came.
func TestRecordApplied(t *testing.T) {
	at := &metav1.Time{Time: time.Unix(1_800_000_000, 0)}
	type entry = autoscalingv1alpha1.AppliedWorkload
	type want struct {
		phase autoscalingv1alpha1.AppliedPhase
		state string
		over  bool
	}
	first := want{autoscalingv1alpha1.AppliedWatching, provider.StateMerged, false}
	for name, tt := range map[string]struct {
		applied       *entry
		early         bool
		second, first want
	}{
		"nothing reported yet":       {nil, true, want{"", provider.StateOpen, false}, want{autoscalingv1alpha1.AppliedDone, provider.StateMerged, true}},
		"only the first reported":    {&entry{Change: "c1", Phase: autoscalingv1alpha1.AppliedWatching, Active: true, ActiveAt: at, RolledOutAt: at}, true, want{"", provider.StateOpen, false}, first},
		"the second never came":      {&entry{Change: "c1", Phase: autoscalingv1alpha1.AppliedWatching, Active: true, ActiveAt: at, RolledOutAt: at}, false, want{autoscalingv1alpha1.AppliedSuperseded, provider.StateClosed, true}, first},
		"the second is tried":        {&entry{Change: "c2", EarlierChange: "c1", Phase: autoscalingv1alpha1.AppliedFirst, Active: true}, false, want{autoscalingv1alpha1.AppliedFirst, provider.StateOpen, false}, first},
		"the second failed early":    {&entry{Change: "c2", EarlierChange: "c1", Phase: autoscalingv1alpha1.AppliedFailed, Active: true}, false, want{autoscalingv1alpha1.AppliedFailed, provider.StateClosed, false}, first},
		"the second is undone early": {&entry{Change: "c2", EarlierChange: "c1", Phase: autoscalingv1alpha1.AppliedUndone, Active: true}, false, want{autoscalingv1alpha1.AppliedUndone, provider.StateClosed, false}, first},
		"both are undone":            {&entry{Change: "c2", Phase: autoscalingv1alpha1.AppliedUndone}, false, want{autoscalingv1alpha1.AppliedUndone, provider.StateClosed, false}, want{autoscalingv1alpha1.AppliedUndone, provider.StateClosed, true}},
		"new pods get the second":    {&entry{Change: "c2", Phase: autoscalingv1alpha1.AppliedBatches, Active: true, ActiveAt: at}, false, want{autoscalingv1alpha1.AppliedBatches, provider.StateMerged, false}, want{autoscalingv1alpha1.AppliedDone, provider.StateMerged, true}},
	} {
		t.Run(name, func(t *testing.T) {
			s := autoscalingv1alpha1.TailoringStatus{Changes: []autoscalingv1alpha1.ChangeRecord{
				{ID: "c2", State: provider.StateOpen, Applied: &autoscalingv1alpha1.ChangeApplied{}},
				{ID: "c1", State: provider.StateMerged, MergedAt: at, RolledOutAt: at, Applied: &autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedWatching}},
			}}
			changed := RecordApplied(&s, tt.applied, tt.early)
			for i, w := range []want{tt.second, tt.first} {
				c := s.Changes[i]
				assert.Equal(t, w, want{c.Applied.Phase, c.State, c.Applied.Over}, c.ID)
			}
			assert.Equal(t, tt.second != want{"", provider.StateOpen, false} || tt.first != first, changed)
			assert.False(t, RecordApplied(&s, tt.applied, tt.early), "the same again is nothing new")
		})
	}
}

// TestRecordApplied_Baseline has a second change before the first was found to be good. What the
// first one did must not count as normal.
func TestRecordApplied_Baseline(t *testing.T) {
	at := &metav1.Time{Time: time.Unix(1_800_000_000, 0)}
	signals := []autoscalingv1alpha1.ContainerSignals{{Name: "app"}}
	for phase, inherited := range map[autoscalingv1alpha1.VerificationPhase]bool{
		autoscalingv1alpha1.VerificationObserving: true, autoscalingv1alpha1.VerificationRegressed: true, autoscalingv1alpha1.VerificationVerified: false,
	} {
		written := []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app"}}
		s := autoscalingv1alpha1.TailoringStatus{Changes: []autoscalingv1alpha1.ChangeRecord{
			{ID: "c2", State: provider.StateOpen, Written: written, Applied: &autoscalingv1alpha1.ChangeApplied{}},
			{
				ID: "c1", State: provider.StateMerged, MergedAt: at, Written: written, Baseline: signals, BaselineWindow: &metav1.Duration{Duration: time.Hour},
				Applied:      &autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedDone},
				Verification: &autoscalingv1alpha1.ChangeVerification{Phase: phase},
			},
		}}
		require.True(t, RecordApplied(&s, &autoscalingv1alpha1.AppliedWorkload{Change: "c2", Phase: autoscalingv1alpha1.AppliedBatches, Active: true, ActiveAt: at}, false))
		assert.Equal(t, inherited, s.Changes[0].BaselineWindow != nil, phase)
	}
}

// TestAwaitAgent has a change whose pods don't all have the values yet.
func TestAwaitAgent(t *testing.T) {
	written := []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app"}}
	for name, tt := range map[string]struct {
		phase   autoscalingv1alpha1.AppliedPhase
		newer   []autoscalingv1alpha1.ChangeRecord
		want    autoscalingv1alpha1.VerificationPhase
		message string
	}{
		"goes on":              {autoscalingv1alpha1.AppliedBatches, nil, autoscalingv1alpha1.VerificationAwaitingRollout, "Waiting for the rollout: 2 of 5 pods"},
		"has failed":           {autoscalingv1alpha1.AppliedFailed, nil, autoscalingv1alpha1.VerificationInconclusive, "The agent doesn't go on with the change: 2 of 5 pods"},
		"a newer one is tried": {autoscalingv1alpha1.AppliedBatches, []autoscalingv1alpha1.ChangeRecord{{State: provider.StateOpen, Written: written}}, autoscalingv1alpha1.VerificationAwaitingRollout, "Waiting for the rollout: 2 of 5 pods"},
		"replaced":             {autoscalingv1alpha1.AppliedBatches, []autoscalingv1alpha1.ChangeRecord{{State: provider.StateMerged, Written: written}}, autoscalingv1alpha1.VerificationInconclusive, "replaced the values before all pods had them."},
	} {
		t.Run(name, func(t *testing.T) {
			c := autoscalingv1alpha1.ChangeRecord{
				Written: written, Applied: &autoscalingv1alpha1.ChangeApplied{Phase: tt.phase, Message: "2 of 5 pods"},
				Verification: &autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationAwaitingRollout},
			}
			awaitAgent(&c, tt.newer)
			assert.Equal(t, tt.want, c.Verification.Phase)
			assert.Contains(t, c.Verification.Message, tt.message)
		})
	}
}

// TestNewLimit has the limits that a container would have after a change.
func TestNewLimit(t *testing.T) {
	cpu, memory := new(resource.MustParse("1")), new(resource.MustParse("1Gi"))
	both := &writer.ResourceValues{CPU: cpu, Memory: memory}
	for name, tt := range map[string]struct {
		update *writer.ResourceValues
		live   *autoscalingv1alpha1.ResourceValues
		want   string
	}{
		"no limits":     {nil, nil, ""},
		"both are new":  {both, nil, "cpu"},
		"CPU is new":    {both, &autoscalingv1alpha1.ResourceValues{Memory: memory}, "cpu"},
		"memory is new": {both, &autoscalingv1alpha1.ResourceValues{CPU: cpu}, "memory"},
		"both changed":  {both, &autoscalingv1alpha1.ResourceValues{CPU: memory, Memory: cpu}, ""},
	} {
		assert.Equal(t, tt.want, newLimit(tt.update, tt.live), name)
	}
}

// TestPrepareForAgent_Changed has a change after one of two containers. The new one replaces it,
// so it has the values of both, also when only one of them gets others.
func TestPrepareForAgent_Changed(t *testing.T) {
	values := func(cpu, memory string) *autoscalingv1alpha1.ResourceValues {
		return &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse(cpu)), Memory: new(resource.MustParse(memory))}
	}
	recommend := func(name, cpu string) autoscalingv1alpha1.ContainerRecommendation {
		return autoscalingv1alpha1.ContainerRecommendation{Name: name, Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: values(cpu, "1Gi")}}
	}
	tl := &autoscalingv1alpha1.Tailoring{Status: autoscalingv1alpha1.TailoringStatus{LastAnalysis: &autoscalingv1alpha1.AnalysisResult{
		Containers: []autoscalingv1alpha1.ContainerRecommendation{recommend("app", "150m"), recommend("log", "100m")},
	}}}
	live := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app": {Requests: values("200m", "1Gi")}, "log": {Requests: values("100m", "1Gi"), Limits: values("1", "2Gi")}, "other": {Requests: values("1", "1Gi")},
	}
	for name, tt := range map[string]struct{ changed, want []string }{
		"the first change":     {nil, []string{"app"}},
		"after one of the log": {[]string{"log", "gone"}, []string{"app", "log"}},
	} {
		t.Run(name, func(t *testing.T) {
			kube := fake.NewClientBuilder().Build()
			e := &Engine{Cluster: kube, Store: store.Kubernetes{Client: kube}}
			req, plan := e.prepareForAgent(t.Context(), tl, &autoscalingv1alpha1.Atelier{}, &writeback.AgentTarget{Live: live, Template: live, Changed: tt.changed},
				func(*writeback.Guard) {}, logr.Discard())
			names := make([]string, 0, len(req.Updates))
			for _, u := range req.Updates {
				names = append(names, u.ContainerName)
			}
			assert.Equal(t, tt.want, names)
			assert.Len(t, plan.Updates, 1)
			if len(req.Updates) == 2 {
				assert.Equal(t, live["log"], ValuesOf(req.Updates[1]))
			}
		})
	}
}
