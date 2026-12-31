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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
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
