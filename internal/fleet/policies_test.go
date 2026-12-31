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
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/policies"
)

func (f *fixture) policy(name, body string) {
	f.t.Helper()
	var c policies.Content
	require.NoError(f.t, json.Unmarshal([]byte(body), &c), body)
	_, _, err := policies.NewStore(f.db).Put(f.t.Context(), nil, name, policies.Condition{}, c)
	require.NoError(f.t, err)
}

// override saves one for the workload api in the cluster east.
func (f *fixture) override(body string) {
	f.t.Helper()
	var c policies.OverrideContent
	require.NoError(f.t, json.Unmarshal([]byte(body), &c), body)
	w := policies.Workload{Cluster: "east", Namespace: appNamespace, Group: groupApps, Kind: "Deployment", Name: "api"}
	_, _, err := policies.NewStore(f.db).PutOverride(f.t.Context(), w, policies.Condition{}, c)
	require.NoError(f.t, err)
}

func readyCondition(t *testing.T, s *autoscalingv1alpha1.TailoringStatus) metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(s.Conditions, engine.ConditionTypeReady)
	require.NotNil(t, c, "%+v", s.Conditions)
	return *c
}

func annotated[T client.Object](o T, value string) T {
	o.SetAnnotations(map[string]string{policies.AnnotationWriteBack: value})
	return o
}

func namespaceObject() *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: appNamespace}}
}

// analyzedOnce returns the result of the Tailoring api in the cluster east.
func (f *fixture) analyzedOnce(objects ...client.Object) *autoscalingv1alpha1.TailoringStatus {
	f.t.Helper()
	east := f.cluster("east", usage(0.1), objects...)
	server := f.server(f.db)
	f.sync(server)
	f.analyze(server)
	return f.waitFor(east, "api")
}

func TestPolicies_Settings(t *testing.T) {
	cap25 := `{"priority": 5, "guardrails": {"maxChangePercent": 25}}`
	window := func(d string) *autoscalingv1alpha1.Duration { return new(autoscalingv1alpha1.Duration(d)) }
	for name, tt := range map[string]struct {
		policies map[string]string
		override string
		change   func(*autoscalingv1alpha1.Tailoring)
		profile  *autoscalingv1alpha1.FitProfile
		cpu      string
		window   time.Duration
		names    []string
	}{
		"none": {cpu: "120m", window: 7 * 24 * time.Hour},
		"another cluster": {
			policies: map[string]string{"west": `{"priority": 5, "scope": {"include": [{"clusters": ["west"]}]}, "guardrails": {"minCPU": "1"}}`},
			cpu:      "120m", window: 7 * 24 * time.Hour,
		},
		"fills in": {
			policies: map[string]string{"low": `{"priority": 1, "settings": {"analysisWindow": "2d"}}`, "high": `{"priority": 2, "settings": {"analysisWindow": "3d"}}`},
			cpu:      "120m", window: 72 * time.Hour, names: []string{"high", "low"},
		},
		"override": {
			policies: map[string]string{"high": `{"priority": 2, "settings": {"analysisWindow": "3d"}}`},
			override: `{"settings": {"analysisWindow": "4d"}}`,
			cpu:      "120m", window: 96 * time.Hour, names: []string{"high"},
		},
		"the Tailoring wins": {
			policies: map[string]string{"high": `{"priority": 2, "settings": {"analysisWindow": "3d"}}`},
			override: `{"settings": {"analysisWindow": "4d"}}`,
			change:   func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.AnalysisWindow = window("24h") },
			cpu:      "120m", window: 24 * time.Hour, names: []string{"high"},
		},
		"a minimum": {
			policies: map[string]string{"all": `{"priority": 1, "guardrails": {"minCPU": "180m"}}`},
			cpu:      "180m", window: 7 * 24 * time.Hour, names: []string{"all"},
		},
		"a contradiction ends at the minimum": {
			policies: map[string]string{"a": `{"priority": 1, "guardrails": {"minCPU": "180m"}}`, "b": `{"priority": 2, "guardrails": {"maxCPU": "50m"}}`},
			cpu:      "180m", window: 7 * 24 * time.Hour, names: []string{"b", "a"},
		},
		"a step": {policies: map[string]string{"all": cap25}, cpu: "150m", window: 7 * 24 * time.Hour, names: []string{"all"}},
		"the Fit Profile can't loosen it": {
			policies: map[string]string{"all": cap25},
			change:   func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.FitProfileRef.Name = "loose" },
			profile: &autoscalingv1alpha1.FitProfile{
				ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "loose"},
				Spec: autoscalingv1alpha1.FitProfileSpec{
					Strategy: "percentile", Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": 90}`)},
				},
			},
			cpu: "150m", window: 7 * 24 * time.Hour, names: []string{"all"},
		},
		"the Fit Profile is stricter": {
			policies: map[string]string{"all": cap25},
			change:   func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.FitProfileRef.Name = "strict" },
			profile: &autoscalingv1alpha1.FitProfile{
				ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "strict"},
				Spec: autoscalingv1alpha1.FitProfileSpec{
					Strategy: "percentile", Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": 12.5}`)},
				},
			},
			cpu: "175m", window: 7 * 24 * time.Hour, names: []string{"all"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			for name, body := range tt.policies {
				f.policy(name, body)
			}
			tl := tailoring("api")
			if tt.change != nil {
				tt.change(tl)
			}
			objects := []client.Object{tl, deployment("api")}
			if tt.profile != nil {
				objects = append(objects, tt.profile)
			}
			if tt.override != "" {
				f.override(tt.override)
			}
			s := f.analyzedOnce(objects...)
			assert.Equal(t, tt.cpu, cpuRequest(t, s))
			assert.Equal(t, tt.window, s.LastAnalysis.AnalysisWindow.Duration)
			assert.Equal(t, tt.names, s.Policies)
		})
	}
}

func TestPolicies_Blocks(t *testing.T) {
	for name, tt := range map[string]struct {
		objects  []client.Object
		policies map[string]string
		override string
		reason   string
		message  string
	}{
		"nothing":        {objects: []client.Object{deployment("api")}, reason: "Ready"},
		"opted out":      {objects: []client.Object{annotated(deployment("api"), "disabled")}, reason: "OptedOut", message: "of the workload"},
		"any value":      {objects: []client.Object{annotated(deployment("api"), "")}, reason: "OptedOut"},
		"not opted out":  {objects: []client.Object{annotated(deployment("api"), "enabled")}, reason: "Ready"},
		"namespace":      {objects: []client.Object{deployment("api"), annotated(namespaceObject(), "disabled")}, reason: "OptedOut", message: "namespace payments"},
		"namespace wins": {objects: []client.Object{annotated(deployment("api"), "enabled"), annotated(namespaceObject(), "disabled")}, reason: "OptedOut"},
		"override":       {objects: []client.Object{deployment("api")}, override: `{"paused": true}`, reason: "Paused"},
		"recommend only": {objects: []client.Object{deployment("api")}, policies: map[string]string{"all": `{"priority": 1, "mode": "recommend"}`}, reason: "RecommendOnly"},
		"a higher policy": {
			objects:  []client.Object{deployment("api")},
			policies: map[string]string{"all": `{"priority": 1, "mode": "recommend"}`, "some": `{"priority": 2, "mode": "write"}`}, reason: "Ready",
		},
		"contradiction": {
			objects:  []client.Object{deployment("api")},
			policies: map[string]string{"a": `{"priority": 1, "guardrails": {"minCPU": "1"}}`, "b": `{"priority": 2, "guardrails": {"maxCPU": "500m"}}`},
			reason:   "GuardrailConflict", message: "minCPU is 1 (policy a)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			for name, body := range tt.policies {
				f.policy(name, body)
			}
			if tt.override != "" {
				f.override(tt.override)
			}
			s := f.analyzedOnce(append(tt.objects, tailoring("api"))...)
			c := readyCondition(t, s)
			assert.Equal(t, metav1.ConditionTrue, c.Status)
			assert.Equal(t, tt.reason, c.Reason, c.Message)
			assert.Contains(t, c.Message, tt.message)
			assert.NotNil(t, s.LastAnalysis)
		})
	}
}

// TestPolicies_TwoTailorings has several Tailorings for one workload.
func TestPolicies_TwoTailorings(t *testing.T) {
	f := newFixture(t)
	at := func(name string, hour int) *autoscalingv1alpha1.Tailoring {
		tl := tailoring(name)
		tl.Spec.Target.Name = "api"
		tl.CreationTimestamp = metav1.NewTime(time.Date(2026, 1, 1, hour, 0, 0, 0, time.UTC))
		return tl
	}
	remote := at("remote", 1)
	remote.Spec.Target.Cluster = "east"
	east := f.cluster("east", usage(0.1), at("older", 2), at("newer", 3), deployment("api"))
	west := f.cluster("west", usage(0.1), remote)
	server := f.server(f.db)
	f.sync(server)
	stop := f.analyze(server)
	assert.Equal(t, "Ready", readyCondition(t, f.waitFor(east, "older")).Reason)
	assert.Nil(t, meta.FindStatusCondition(f.status(east, "older").Conditions, engine.ConditionTypeSuperseded))
	for _, s := range []*autoscalingv1alpha1.TailoringStatus{f.waitFor(east, "newer"), f.waitFor(west, "remote")} {
		assert.Equal(t, engine.ReasonSuperseded, readyCondition(t, s).Reason)
		assert.Contains(t, readyCondition(t, s).Message, "payments/older in the cluster east")
		assert.True(t, meta.IsStatusConditionTrue(s.Conditions, engine.ConditionTypeSuperseded))
		assert.Equal(t, "120m", cpuRequest(t, s))
	}
	stop()

	east.Send(t, at("newer", 3), deployment("api"))
	f.exec("UPDATE jobs SET run_at = now()")
	server = f.server(f.db)
	server.Now = func() time.Time { return time.Now().Add(48 * time.Hour) }
	f.sync(server)
	f.analyze(server)
	f.eventually(func() bool { return readyCondition(t, f.status(east, "newer")).Reason == "Ready" }, "it is the only one there")
	assert.Nil(t, meta.FindStatusCondition(f.status(east, "newer").Conditions, engine.ConditionTypeSuperseded))
}
