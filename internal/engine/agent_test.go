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
	"github.com/sartorproj/sartor/internal/podvalues"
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

// TestRecordApplied_Tried has a pod that shows that the values are good while nothing else changes.
func TestRecordApplied_Tried(t *testing.T) {
	at := &metav1.Time{Time: time.Unix(1_800_000_000, 0)}
	s := autoscalingv1alpha1.TailoringStatus{Changes: []autoscalingv1alpha1.ChangeRecord{{ID: "c", State: provider.StateOpen, Applied: &autoscalingv1alpha1.ChangeApplied{}}}}
	entry := &autoscalingv1alpha1.AppliedWorkload{Change: "c", Phase: autoscalingv1alpha1.AppliedWaiting, Active: true, ActiveAt: at}
	require.True(t, RecordApplied(&s, entry, false))
	assert.Nil(t, s.Changes[0].Applied.TriedAt)
	entry.TriedAt = &metav1.Time{Time: at.Add(time.Hour)}
	require.True(t, RecordApplied(&s, entry, false))
	assert.Equal(t, entry.TriedAt, s.Changes[0].Applied.TriedAt)
	assert.False(t, RecordApplied(&s, entry, false), "the same again is nothing new")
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

func TestKeepKills(t *testing.T) {
	type signals = autoscalingv1alpha1.ContainerSignals
	record := func(hours int, list ...signals) *autoscalingv1alpha1.ChangeRecord {
		return &autoscalingv1alpha1.ChangeRecord{Baseline: list, BaselineWindow: &metav1.Duration{Duration: time.Duration(hours) * time.Hour}}
	}
	app := func(kills int32, atLeast bool) signals {
		return signals{Name: "app", OOMKills: &kills, OOMKillsAtLeast: atLeast}
	}
	unread := signals{Name: "app"}
	for name, tt := range map[string]struct {
		before *autoscalingv1alpha1.ChangeRecord
		now    signals
		kept   bool
	}{
		"nothing before":             {nil, unread, false},
		"no signals before":          {&autoscalingv1alpha1.ChangeRecord{}, unread, false},
		"not known before either":    {record(1, unread), unread, false},
		"not read now":               {record(1, app(2, false)), unread, true},
		"maybe more now":             {record(1, app(2, false)), app(2, true), true},
		"more now, and maybe others": {record(1, app(2, false)), app(3, true), false},
		"never exact":                {record(1, app(0, true)), app(0, true), false},
		"read now":                   {record(1, app(2, false)), app(0, false), false},
		"another container":          {record(1, signals{Name: "side", OOMKills: new(int32(0))}), app(0, false), true},
	} {
		t.Run(name, func(t *testing.T) {
			c := record(2, tt.now)
			want := c
			if tt.kept {
				want = tt.before
			}
			want = want.DeepCopy()
			KeepKills(c, tt.before)
			assert.Equal(t, want, c)
		})
	}
}

// TestRecordApplied_WatchedAgain has a second change that the agent undoes, so that all pods can
// have the values of the first one again.
func TestRecordApplied_WatchedAgain(t *testing.T) {
	at, later := &metav1.Time{Time: time.Unix(1_800_000_000, 0)}, metav1.Time{Time: time.Unix(1_800_100_000, 0)}
	with := func(cpu string) *autoscalingv1alpha1.AppliedValues {
		return &autoscalingv1alpha1.AppliedValues{CPURequest: new(resource.MustParse(cpu)), MemoryLimit: new(resource.MustParse("1Gi"))}
	}
	container := func(newPods string) autoscalingv1alpha1.AppliedContainer {
		return autoscalingv1alpha1.AppliedContainer{Template: *with("200m"), NewPods: with(newPods)}
	}
	type containers = map[string]autoscalingv1alpha1.AppliedContainer
	observing := autoscalingv1alpha1.VerificationObserving
	for name, tt := range map[string]struct {
		containers containers
		inactive   bool
		unknown    bool
		before     autoscalingv1alpha1.VerificationPhase
		record     func(*autoscalingv1alpha1.ChangeRecord)
		again      bool
	}{
		"the values of the first":           {containers: containers{"app": container("150m")}, before: observing, again: true},
		"its check has ended":               {containers: containers{"app": container("150m")}, before: autoscalingv1alpha1.VerificationInconclusive, again: true},
		"it was good":                       {containers: containers{"app": container("150m")}, before: autoscalingv1alpha1.VerificationVerified},
		"nothing to compare with":           {containers: containers{"app": container("150m")}, before: observing, unknown: true},
		"those of the workload":             {containers: containers{"app": container("150m")}, before: observing, inactive: true},
		"some of both changes":              {containers: containers{"app": container("170m")}, before: observing},
		"it was replaced while pods waited": {containers: containers{"app": container("150m")}, before: autoscalingv1alpha1.VerificationInconclusive, record: replacedEarly, again: true},
		"it was replaced before it began": {containers: containers{"app": container("150m")}, before: autoscalingv1alpha1.VerificationInconclusive, record: func(c *autoscalingv1alpha1.ChangeRecord) {
			replacedEarly(c)
			c.MergedAt = nil
		}},
		"the workload got other values": {containers: containers{"app": container("150m")}, before: autoscalingv1alpha1.VerificationInconclusive, record: func(c *autoscalingv1alpha1.ChangeRecord) {
			replacedEarly(c)
			c.Applied.Reason = "OtherValues"
		}},
		"it was replaced, and is good now": {containers: containers{"app": container("200m")}, before: autoscalingv1alpha1.VerificationInconclusive, record: replacedEarly},
		"another container as before":      {containers: containers{"app": container("150m"), "log": container("200m")}, before: observing, again: true},
		"another container has more":       {containers: containers{"app": container("150m"), "log": container("300m")}, before: observing},
		"its container isn't changed":      {containers: containers{"log": container("200m")}, before: observing},
		"new pods get nothing from it":     {containers: containers{"app": {Template: *with("200m")}}, before: observing},
	} {
		t.Run(name, func(t *testing.T) {
			s := autoscalingv1alpha1.TailoringStatus{Changes: []autoscalingv1alpha1.ChangeRecord{
				{ID: "c2", State: provider.StateMerged, MergedAt: at, Applied: &autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedUndoing}},
				{
					ID: "c1", State: provider.StateMerged, MergedAt: at, RolledOutAt: at, Baseline: []autoscalingv1alpha1.ContainerSignals{{Name: "app"}},
					Written: []autoscalingv1alpha1.ContainerResourcesRecord{
						{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{
							Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse("150m"))},
						}},
					},
					Applied:      &autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedDone, Over: true},
					Verification: &autoscalingv1alpha1.ChangeVerification{Phase: tt.before},
				},
			}}
			second, first := &s.Changes[0], &s.Changes[1]
			if tt.unknown {
				first.Baseline = nil
			}
			if tt.record != nil {
				tt.record(first)
			}
			state := first.State
			entry := &autoscalingv1alpha1.AppliedWorkload{
				Change: "c2", Phase: autoscalingv1alpha1.AppliedUndone, Active: !tt.inactive, ActiveAt: at, Since: later, Containers: tt.containers,
			}
			require.True(t, RecordApplied(&s, entry, false))
			if !tt.again {
				assert.Equal(t, tt.before, first.Verification.Phase)
				assert.Equal(t, state, first.State)
				assert.Nil(t, WatchedAgain(&s, second))
				return
			}
			assert.Equal(t, observing, first.Verification.Phase)
			assert.Equal(t, later.Add(verificationPeriod), first.Verification.ObserveUntil.Time)
			assert.Equal(t, later, *first.RolledOutAt)
			assert.Same(t, first, WatchedAgain(&s, second))
			assert.Equal(t, provider.StateMerged, first.State)
			assert.Equal(t, autoscalingv1alpha1.AppliedDone, first.Applied.Phase)

			first.Verification.Phase = autoscalingv1alpha1.VerificationVerified
			assert.False(t, RecordApplied(&s, entry, false), "it starts only once")
			assert.Equal(t, autoscalingv1alpha1.VerificationVerified, first.Verification.Phase)
		})
	}
}

// replacedEarly ends c, some of whose pods still wait, because of the change after it.
func replacedEarly(c *autoscalingv1alpha1.ChangeRecord) {
	c.RolledOutAt, c.Applied = nil, &autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedWaiting}
	c.Verification.Phase = autoscalingv1alpha1.VerificationAwaitingRollout
	replaced(c)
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

// TestPrepareForAgent_Refused has a rule for the limits of its namespace. One container has none, for
// one it takes away more than the agent does, and one can change.
func TestPrepareForAgent_Refused(t *testing.T) {
	values := func(cpu string) *autoscalingv1alpha1.ResourceValues {
		return &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse(cpu))}
	}
	recommendations := make([]autoscalingv1alpha1.ContainerRecommendation, 0, 3)
	for _, name := range []string{"app", "none", "wide"} {
		recommendations = append(recommendations, autoscalingv1alpha1.ContainerRecommendation{
			Name: name, Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: values("150m")},
		})
	}
	tl := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web"}}
	tl.Status.LastAnalysis = &autoscalingv1alpha1.AnalysisResult{
		Containers:  recommendations,
		Explanation: &autoscalingv1alpha1.RecommendationExplanation{LimitRange: &autoscalingv1alpha1.LimitRangeConstraints{Names: []string{"rules"}, MaxLimitRequestRatio: values("2")}},
	}
	live := map[string]autoscalingv1alpha1.ResourceRequirements{
		"none": {Requests: values("200m")}, "wide": {Requests: values("200m"), Limits: values("4")}, "app": {Requests: values("200m"), Limits: values("300m")},
	}
	kube := fake.NewClientBuilder().Build()
	e := &Engine{Cluster: kube, Store: store.Kubernetes{Client: kube}}
	req, plan := e.prepareForAgent(t.Context(), tl, &autoscalingv1alpha1.Atelier{}, &writeback.AgentTarget{
		Live: live, Template: live, Limits: &podvalues.Limits{MaxDecreasePercent: 50},
	}, func(*writeback.Guard) {}, logr.Discard())
	assert.Contains(t, plan.Skipped["none"], "an agent doesn't add one")
	assert.Contains(t, plan.Skipped["wide"], "the agent would refuse it: the cpu limit 300m is more than 50% below 4")
	require.Len(t, req.Updates, 1)
	assert.Equal(t, "app", req.Updates[0].ContainerName)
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
