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
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// inPlaceValues has cpu request/cpu limit/memory request/memory limit.
func inPlaceValues(text string) autoscalingv1alpha1.ResourceRequirements {
	var q [4]*resource.Quantity
	for i, v := range strings.Split(text, "/") {
		if v != "" {
			q[i] = new(resource.MustParse(v))
		}
	}
	r := autoscalingv1alpha1.ResourceRequirements{}
	if q[0] != nil || q[2] != nil {
		r.Requests = &autoscalingv1alpha1.ResourceValues{CPU: q[0], Memory: q[2]}
	}
	if q[1] != nil || q[3] != nil {
		r.Limits = &autoscalingv1alpha1.ResourceValues{CPU: q[1], Memory: q[3]}
	}
	return r
}

func asList(v *autoscalingv1alpha1.ResourceValues) corev1.ResourceList {
	l := corev1.ResourceList{}
	if v != nil && v.CPU != nil {
		l[corev1.ResourceCPU] = *v.CPU
	}
	if v != nil && v.Memory != nil {
		l[corev1.ResourceMemory] = *v.Memory
	}
	return l
}

// TestOnlyInPlace has what stays of a change for running pods.
func TestOnlyInPlace(t *testing.T) {
	type autoscalers = []autoscalingv1alpha1.DetectedAutoscaler
	hpa := autoscalers{{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "scales", UtilizationResources: []string{"cpu"}}}
	vpa := func(mode string) autoscalers {
		return autoscalers{{Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: "sizes", UpdateMode: mode}}
	}
	for name, tt := range map[string]struct {
		// template is what live has, unless it is set.
		template, live, to string
		automatic, allPods bool
		restarts           corev1.ResourceName
		autoscalers        autoscalers
		// unknown has the signals that the metrics don't have.
		unknown   string
		want, why string
	}{
		"more of both":                     {live: "100m//64Mi/64Mi", to: "200m//96Mi/96Mi", want: "200m//96Mi/96Mi"},
		"less memory":                      {live: "200m//96Mi/96Mi", to: "100m//64Mi/64Mi", want: "100m///", why: "less memory"},
		"only less memory":                 {live: "200m//96Mi/96Mi", to: "200m//64Mi/64Mi", why: "less memory"},
		"less than new pods come with":     {template: "200m//96Mi/96Mi", live: "200m//64Mi/64Mi", to: "200m//80Mi/80Mi", why: "less memory"},
		"less memory of new pods":          {live: "200m//96Mi/96Mi", to: "200m//64Mi/64Mi", allPods: true, automatic: true, want: "200m//64Mi/64Mi"},
		"a restart":                        {live: "100m//64Mi/64Mi", to: "200m//96Mi/96Mi", restarts: corev1.ResourceMemory, want: "200m///", why: "resizePolicy"},
		"only limits":                      {live: "/100m//64Mi", to: "/200m//96Mi", want: "/200m//96Mi"},
		"only requests":                    {live: "100m//64Mi/", to: "200m//96Mi/", want: "200m//96Mi/"},
		"guaranteed stays":                 {live: "100m/100m/64Mi/64Mi", to: "200m/200m/96Mi/96Mi", want: "200m/200m/96Mi/96Mi"},
		"guaranteed would end":             {live: "100m/100m/64Mi/64Mi", to: "50m/100m/64Mi/64Mi", why: "QoS class"},
		"guaranteed would begin":           {live: "50m/100m/64Mi/64Mi", to: "100m/100m/64Mi/64Mi", why: "QoS class"},
		"guaranteed would end for new":     {live: "100m/100m/64Mi/64Mi", to: "50m/100m/64Mi/64Mi", allPods: true, automatic: true, why: "QoS class"},
		"an HPA on cpu":                    {live: "100m//64Mi/64Mi", to: "200m//96Mi/96Mi", automatic: true, allPods: true, autoscalers: hpa, want: "//96Mi/96Mi", why: "scales on the use"},
		"an HPA on cpu, approved":          {live: "100m//64Mi/64Mi", to: "200m//96Mi/96Mi", allPods: true, autoscalers: hpa, want: "200m//96Mi/96Mi"},
		"an HPA on cpu, running pods only": {live: "100m//64Mi/64Mi", to: "200m//64Mi/64Mi", autoscalers: hpa, why: "scales on the use"},
		"a VPA":                            {live: "100m//64Mi/64Mi", to: "200m//96Mi/96Mi", automatic: true, allPods: true, autoscalers: vpa("Auto"), why: "VerticalPodAutoscaler sizes"},
		"throttling unknown":               {live: "200m/400m/96Mi/96Mi", to: "100m/200m/64Mi/64Mi", automatic: true, allPods: true, unknown: "cpu", want: "//64Mi/64Mi", why: "throttled"},
		"throttling unknown, more":         {live: "100m/200m/64Mi/64Mi", to: "200m/400m/96Mi/96Mi", automatic: true, allPods: true, unknown: "cpu memory", want: "200m/400m/96Mi/96Mi"},
		"throttling unknown, approved":     {live: "200m/400m/96Mi/96Mi", to: "100m/200m/64Mi/64Mi", allPods: true, unknown: "cpu memory", want: "100m/200m/64Mi/64Mi"},
		"OOM kills unknown":                {live: "200m//96Mi/96Mi", to: "100m//64Mi/64Mi", automatic: true, allPods: true, unknown: "memory", want: "100m///", why: "ran out of memory"},
		"a VPA that is off":                {live: "100m//64Mi/64Mi", to: "200m//96Mi/96Mi", automatic: true, allPods: true, autoscalers: vpa("Off"), want: "200m//96Mi/96Mi"},
	} {
		t.Run(name, func(t *testing.T) {
			if tt.template == "" {
				tt.template = tt.live
			}
			template, to := inPlaceValues(tt.template), inPlaceValues(tt.to)
			c := corev1.Container{Name: "app", Resources: corev1.ResourceRequirements{Requests: asList(template.Requests), Limits: asList(template.Limits)}}
			if tt.restarts != "" {
				c.ResizePolicy = []corev1.ContainerResizePolicy{{ResourceName: tt.restarts, RestartPolicy: corev1.RestartContainer}}
			}
			target := &writeback.AgentTarget{
				Live: map[string]autoscalingv1alpha1.ResourceRequirements{"app": inPlaceValues(tt.live)}, Pod: &corev1.PodSpec{Containers: []corev1.Container{c}},
				RunningOnly: !tt.allPods, Automatic: tt.automatic,
			}
			update := writer.ResourceUpdate{ContainerName: "app", Requests: writerValues(to.Requests), Limits: writerValues(to.Limits)}
			signals := autoscalingv1alpha1.ContainerSignals{Name: "app"}
			if !strings.Contains(tt.unknown, "cpu") {
				signals.CPUThrottledPercent = new(int32)
			}
			if !strings.Contains(tt.unknown, "memory") {
				signals.OOMKills = new(int32)
			}
			got, why := onlyInPlace([]writer.ResourceUpdate{update}, target, tt.autoscalers, []autoscalingv1alpha1.ContainerSignals{signals})
			if tt.why == "" {
				assert.Empty(t, why)
			} else {
				require.Len(t, why, 1)
				assert.Contains(t, why[0], tt.why)
			}
			if tt.want == "" {
				// What stays the same isn't worth a change either.
				for _, u := range got {
					assert.False(t, newValue(u.Requests, target.Live["app"].Requests) || newValue(u.Limits, target.Live["app"].Limits))
				}
				return
			}
			require.Len(t, got, 1)
			assert.Equal(t, AppliedValuesOf(inPlaceValues(tt.want)), AppliedValuesOf(ValuesOf(got[0])))
		})
	}
}

func TestAutomaticFailed(t *testing.T) {
	change := func(automatic bool, phase autoscalingv1alpha1.AppliedPhase) autoscalingv1alpha1.ChangeRecord {
		return autoscalingv1alpha1.ChangeRecord{Applied: &autoscalingv1alpha1.ChangeApplied{Automatic: automatic, Phase: phase}}
	}
	failed := change(true, autoscalingv1alpha1.AppliedFailed)
	because := func(reason string, tried *metav1.Time) []autoscalingv1alpha1.ChangeRecord {
		c := change(true, autoscalingv1alpha1.AppliedFailed)
		c.Applied.Reason, c.Applied.TriedAt = reason, tried
		return []autoscalingv1alpha1.ChangeRecord{c}
	}
	withWritten := func(c autoscalingv1alpha1.ChangeRecord, cpu string) autoscalingv1alpha1.ChangeRecord {
		c.Written = []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app",
			ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse(cpu))}}}}
		return c
	}
	untried := func(c autoscalingv1alpha1.ChangeRecord) autoscalingv1alpha1.ChangeRecord {
		c.Applied.Untried = true
		return c
	}
	now := metav1.Now()
	for name, tt := range map[string]struct {
		changes []autoscalingv1alpha1.ChangeRecord
		want    bool
	}{
		"none":                   {nil, false},
		"it failed untried":      {[]autoscalingv1alpha1.ChangeRecord{failed}, false},
		"it failed tried":        {because("", &now), true},
		"no pod could try it":    {because("Incomplete", nil), false},
		"no pod stayed":          {because("NoPodStayed", nil), false},
		"the first isn't ready":  {because("NotReady", nil), false},
		"no resize was possible": {because(autoscalingv1alpha1.AppliedResizeNotPossible, nil), true},
		"only some pods have it": {because("Incomplete", &now), true},
		"it couldn't begin":      {because("Expired", nil), false},
		"a final obstacle":       {because("HorizontalPodAutoscaler", nil), false},
		"approved":               {[]autoscalingv1alpha1.ChangeRecord{change(false, autoscalingv1alpha1.AppliedFailed)}, false},
		"done":                   {[]autoscalingv1alpha1.ChangeRecord{change(true, autoscalingv1alpha1.AppliedDone)}, false},
		"undone":                 {[]autoscalingv1alpha1.ChangeRecord{change(true, autoscalingv1alpha1.AppliedUndone)}, false},
		"a pull request since":   {[]autoscalingv1alpha1.ChangeRecord{{PRNumber: 1}, failed}, false},
		"begun trial failed with a final obstacle before": {[]autoscalingv1alpha1.ChangeRecord{
			withWritten(because(autoscalingv1alpha1.AppliedResizeNotPossible, nil)[0], "400m"),
			withWritten(because("HorizontalPodAutoscaler", nil)[0], "400m"),
		}, false},
		"same values expired before": {[]autoscalingv1alpha1.ChangeRecord{
			withWritten(because(autoscalingv1alpha1.AppliedResizeNotPossible, nil)[0], "120m"),
			withWritten(because("Expired", nil)[0], "120m"),
		}, true},
		"approved values did badly before": {[]autoscalingv1alpha1.ChangeRecord{
			withWritten(because(autoscalingv1alpha1.AppliedResizeNotPossible, nil)[0], "120m"),
			withWritten(change(false, autoscalingv1alpha1.AppliedUndone), "120m"),
		}, false},
		"one container of two did badly before": {[]autoscalingv1alpha1.ChangeRecord{
			withWritten(because(autoscalingv1alpha1.AppliedResizeNotPossible, nil)[0], "120m"),
			{ID: "c0", Written: []autoscalingv1alpha1.ContainerResourcesRecord{
				{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse("120m"))}}},
				{Name: "side", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse("50m"))}}},
			}, Applied: &autoscalingv1alpha1.ChangeApplied{Automatic: true, Phase: autoscalingv1alpha1.AppliedUndone}},
		}, false},
		"same values did badly before": {[]autoscalingv1alpha1.ChangeRecord{
			withWritten(because(autoscalingv1alpha1.AppliedResizeNotPossible, nil)[0], "120m"),
			withWritten(change(true, autoscalingv1alpha1.AppliedUndone), "120m"),
		}, false},
		"other values did badly before": {[]autoscalingv1alpha1.ChangeRecord{
			withWritten(because(autoscalingv1alpha1.AppliedResizeNotPossible, nil)[0], "120m"),
			withWritten(change(true, autoscalingv1alpha1.AppliedUndone), "200m"),
		}, true},
		"same values untried before": {[]autoscalingv1alpha1.ChangeRecord{
			withWritten(because(autoscalingv1alpha1.AppliedResizeNotPossible, nil)[0], "120m"),
			withWritten(untried(change(true, autoscalingv1alpha1.AppliedUndone)), "120m"),
		}, true},
		"same values interrupted before": {[]autoscalingv1alpha1.ChangeRecord{
			withWritten(because(autoscalingv1alpha1.AppliedResizeNotPossible, nil)[0], "120m"),
			withWritten(because("Incomplete", nil)[0], "120m"),
		}, false},
		"a trigger for KEDA next": {[]autoscalingv1alpha1.ChangeRecord{{Trigger: &autoscalingv1alpha1.ChangeTrigger{}}, because("", &now)[0]}, true},
	} {
		assert.Equal(t, tt.want, AutomaticFailed(&autoscalingv1alpha1.TailoringStatus{Changes: tt.changes}), name)
	}
}

func TestUntriedWhy(t *testing.T) {
	written := func(cpu string) []autoscalingv1alpha1.ContainerResourcesRecord {
		return []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app",
			ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse(cpu))}}}}
	}
	failed := autoscalingv1alpha1.ChangeRecord{ID: "c1", Written: written("120m"), Applied: &autoscalingv1alpha1.ChangeApplied{
		Automatic: true, Phase: autoscalingv1alpha1.AppliedFailed, Reason: autoscalingv1alpha1.AppliedResizeNotPossible,
		Message: autoscalingv1alpha1.AppliedNoneTried + "The node has no room for more.",
	}}
	updates := func(cpu string) []writer.ResourceUpdate {
		return []writer.ResourceUpdate{{ContainerName: "app", Requests: &writer.ResourceValues{CPU: new(resource.MustParse(cpu))}}}
	}
	for name, tt := range map[string]struct {
		changes []autoscalingv1alpha1.ChangeRecord
		updates []writer.ResourceUpdate
		want    string
	}{
		"same values": {[]autoscalingv1alpha1.ChangeRecord{failed}, updates("120m"), "The node has no room for more."},
		"open PR with drifted values": {[]autoscalingv1alpha1.ChangeRecord{
			{ID: "p1", State: "open"}, failed,
		}, updates("200m"), "The node has no room for more."},
		"drifted values directly after failure": {[]autoscalingv1alpha1.ChangeRecord{failed}, updates("401m"), "The node has no room for more."},
		"other values after closed PR": {[]autoscalingv1alpha1.ChangeRecord{
			{ID: "p1", State: "closed"}, failed,
		}, updates("200m"), ""},
		"limits in PR when written had none": {[]autoscalingv1alpha1.ChangeRecord{
			{ID: "p1", State: "closed"}, failed,
		}, []writer.ResourceUpdate{{ContainerName: "app", Requests: &writer.ResourceValues{CPU: new(resource.MustParse("120m"))}, Limits: &writer.ResourceValues{}}}, "The node has no room for more."},
		"a closed pull request": {[]autoscalingv1alpha1.ChangeRecord{
			{ID: "p1", State: "closed"}, failed,
		}, updates("120m"), "The node has no room for more."},
		"a merged pull request": {[]autoscalingv1alpha1.ChangeRecord{
			{ID: "p1", State: "merged"}, failed,
		}, updates("120m"), ""},
		"done before": {[]autoscalingv1alpha1.ChangeRecord{failed, {ID: "c0", Written: written("120m"), Applied: &autoscalingv1alpha1.ChangeApplied{
			Automatic: true, Phase: autoscalingv1alpha1.AppliedUndone,
		}}}, updates("120m"), ""},
	} {
		assert.Equal(t, tt.want, untriedWhy(&autoscalingv1alpha1.TailoringStatus{Changes: tt.changes}, tt.updates), name)
	}
}

// TestOnlyInPlace_Together has containers that each keep the class of the pod, and not all of them together.
func TestOnlyInPlace_Together(t *testing.T) {
	live := map[string]autoscalingv1alpha1.ResourceRequirements{}
	pod := &corev1.PodSpec{}
	updates := make([]writer.ResourceUpdate, 0, 2)
	for _, name := range []string{"app", "proxy"} {
		has, to := inPlaceValues("50m/100m/64Mi/64Mi"), inPlaceValues("100m/100m//")
		live[name] = has
		pod.Containers = append(pod.Containers, corev1.Container{
			Name: name, Resources: corev1.ResourceRequirements{Requests: asList(has.Requests), Limits: asList(has.Limits)},
		})
		updates = append(updates, writer.ResourceUpdate{ContainerName: name, Requests: writerValues(to.Requests), Limits: writerValues(to.Limits)})
	}
	target := &writeback.AgentTarget{Live: live, Pod: pod, RunningOnly: true}
	kept, why := onlyInPlace(updates[:1], target, nil, nil)
	assert.Len(t, kept, 1)
	assert.Empty(t, why)
	kept, why = onlyInPlace(updates, target, nil, nil)
	assert.Empty(t, kept)
	require.Len(t, why, 1)
	assert.Contains(t, why[0], "all containers together")
}

func TestDecideForGit(t *testing.T) {
	decides := func(d *Decided, err error) func(context.Context) (*Decided, error) {
		return func(context.Context) (*Decided, error) { return d, err }
	}
	automatic := &Decided{Agent: &writeback.AgentTarget{Automatic: true}}
	for name, tt := range map[string]struct {
		has   *Decided
		toGit func(context.Context) (*Decided, error)
		err   error
	}{
		"Git already":               {has: &Decided{}, toGit: decides(&Decided{}, nil)},
		"somebody approves it":      {has: &Decided{Agent: &writeback.AgentTarget{}}, toGit: decides(&Decided{}, nil)},
		"no other way":              {has: automatic},
		"still the agent":           {has: automatic, toGit: decides(automatic, nil)},
		"the decision can't be had": {has: automatic, toGit: decides(nil, assert.AnError), err: assert.AnError},
	} {
		t.Run(name, func(t *testing.T) {
			e := &Engine{ToGit: tt.toGit, decided: tt.has}
			ok, err := e.decideForGit(t.Context(), &autoscalingv1alpha1.Tailoring{})
			assert.ErrorIs(t, err, tt.err)
			assert.False(t, ok)
			assert.Same(t, tt.has, e.decided)
		})
	}
}
