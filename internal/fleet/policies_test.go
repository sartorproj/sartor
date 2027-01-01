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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/targetkind"
)

func (f *fixture) policy(name, body string) {
	f.t.Helper()
	var c policies.Content
	require.NoError(f.t, json.Unmarshal([]byte(body), &c), body)
	_, _, err := policies.NewStore(f.db).Put(f.t.Context(), access.Everything(), name, policies.Condition{}, c)
	require.NoError(f.t, err)
}

// override saves one for the workload api in the cluster east.
func (f *fixture) override(body string) {
	f.t.Helper()
	f.overrideIn("east", body)
}

func (f *fixture) overrideIn(cluster, body string) {
	f.t.Helper()
	var c policies.OverrideContent
	require.NoError(f.t, json.Unmarshal([]byte(body), &c), body)
	w := policies.Workload{Cluster: cluster, Namespace: appNamespace, Group: groupApps, Kind: "Deployment", Name: "api"}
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

// TestSettle has every setting of a policy, for an Atelier with other values and for
// one without any.
func TestSettle(t *testing.T) {
	var s policies.Settings
	require.NoError(t, json.Unmarshal([]byte(`{
		"analysisWindow": "3d", "autoscaling": {"cpuRequestFloor": "usage", "utilizationTargets": "convert"},
		"cooldownPeriod": "2d", "excludeContainers": ["sidecar"], "fitProfileMinConfidence": 61, "fitProfileMode": "auto",
		"keepHigherGitValues": false, "minChangePercent": 17, "recommendationPolicy": {
			"memoryRequestPercentile": 91,
			"limits": {"cpu": "limit-ratio", "cpuLimitRatio": "1.5", "memory": "request-plus-headroom", "memoryHeadroomPercent": 33},
			"runtimeMemoryCap": {"enabled": false, "minOverhead": "77Mi", "overheadPercent": 12}
		}
	}`), &s))
	want := &autoscalingv1alpha1.RecommendationPolicy{
		MemoryRequestPercentile: new(int32(91)),
		Limits: &autoscalingv1alpha1.LimitPolicy{
			CPU: autoscalingv1alpha1.CPULimitRatio, CPULimitRatio: new(resource.MustParse("1.5")),
			Memory: autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom, MemoryHeadroomPercent: new(int32(33)),
		},
		RuntimeMemoryCap: &autoscalingv1alpha1.RuntimeMemoryCapPolicy{
			Enabled: new(false), MinOverhead: new(resource.MustParse("77Mi")), OverheadPercent: new(int32(12)),
		},
	}
	day := autoscalingv1alpha1.Duration("24h")
	before := autoscalingv1alpha1.AtelierSpec{
		DefaultAnalysisWindow: &day,
		PRSettings:            &autoscalingv1alpha1.PRSettingsConfig{BaseBranch: "main", CooldownPeriod: &day, MinChangePercent: new(int32(1))},
		RecommendationPolicy: &autoscalingv1alpha1.RecommendationPolicy{
			MemoryRequestPercentile: new(int32(50)),
			Limits:                  &autoscalingv1alpha1.LimitPolicy{Memory: autoscalingv1alpha1.MemoryLimitEqualsRequest, CPU: autoscalingv1alpha1.CPUNoLimit},
			RuntimeMemoryCap:        &autoscalingv1alpha1.RuntimeMemoryCapPolicy{Enabled: new(true)},
		},
	}
	for name, spec := range map[string]autoscalingv1alpha1.AtelierSpec{"empty": {}, "with others": before} {
		t.Run(name, func(t *testing.T) {
			d := &engine.Decided{Atelier: &autoscalingv1alpha1.Atelier{Spec: *spec.DeepCopy()}}
			settle(d, s)
			assert.Equal(t, autoscalingv1alpha1.FitProfileModeAuto, d.Spec.FitProfileMode)
			assert.Equal(t, int32(61), *d.Spec.FitProfileMinConfidence)
			assert.Equal(t, []string{"sidecar"}, d.Spec.ExcludeContainers)
			assert.Equal(t, &autoscalingv1alpha1.AutoscalingPolicy{
				UtilizationTargets: autoscalingv1alpha1.UtilizationTargetsConvert, CPURequestFloor: autoscalingv1alpha1.CPURequestFloorUsage,
			}, d.Spec.Autoscaling)
			got := d.Atelier.Spec
			assert.Equal(t, 72*time.Hour, durationOf(t, got.DefaultAnalysisWindow))
			assert.Equal(t, 48*time.Hour, durationOf(t, got.PRSettings.CooldownPeriod))
			assert.Equal(t, int32(17), *got.PRSettings.MinChangePercent)
			assert.False(t, *got.PRSettings.KeepHigherGitValues)
			assert.Equal(t, want, got.RecommendationPolicy)
			assert.Equal(t, "Policies", d.PolicySource)

			// Without a decision nothing changes.
			d = &engine.Decided{Atelier: &autoscalingv1alpha1.Atelier{Spec: *spec.DeepCopy()}}
			settle(d, policies.Settings{})
			assert.Equal(t, spec, d.Atelier.Spec)
			assert.Empty(t, d.PolicySource)
			assert.Empty(t, d.Spec)
		})
	}
	d := &engine.Decided{Atelier: &autoscalingv1alpha1.Atelier{Spec: *before.DeepCopy()}}
	settle(d, policies.Settings{RecommendationPolicy: policies.RecommendationPolicy{Limits: policies.Limits{MemoryHeadroomPercent: new(int32(5))}}})
	limits := *before.RecommendationPolicy.Limits
	limits.MemoryHeadroomPercent = new(int32(5))
	assert.Equal(t, &limits, d.Atelier.Spec.RecommendationPolicy.Limits, "the others stay")
	assert.Equal(t, before.RecommendationPolicy.RuntimeMemoryCap, d.Atelier.Spec.RecommendationPolicy.RuntimeMemoryCap)
	assert.Equal(t, "main", d.Atelier.Spec.PRSettings.BaseBranch)
}

func durationOf(t *testing.T, d *autoscalingv1alpha1.Duration) time.Duration {
	t.Helper()
	require.NotNil(t, d)
	parsed, err := time.ParseDuration(string(*d))
	require.NoError(t, err)
	return parsed
}

// TestWorkloads has a kind with components, and what an operator has created.
func TestWorkloads(t *testing.T) {
	f := newFixture(t)
	registry, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	custom := func(name string, spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "databases.spotahome.com/v1", "kind": "RedisFailover",
			"metadata": map[string]any{"namespace": appNamespace, "name": name}, "spec": spec,
		}}
	}
	replicas := map[string]any{"replicas": int64(3)}
	created := deployment("created")
	created.OwnerReferences = []metav1.OwnerReference{
		{APIVersion: "a/b/c", Kind: "Odd", Name: "x", UID: "1", Controller: new(true)},
		{APIVersion: "databases.spotahome.com/v1", Kind: "RedisFailover", Name: "cache", UID: "2", Controller: new(true)},
	}
	owned := deployment("owned")
	owned.OwnerReferences = []metav1.OwnerReference{{APIVersion: "databases.spotahome.com/v1", Kind: "RedisFailover", Name: "cache", UID: "2"}}
	f.cluster("east", nil, custom("cache", map[string]any{"redis": replicas, "sentinel": replicas}), created, owned,
		annotated(deployment("api"), "disabled"), annotated(namespaceObject(), "enabled"))
	f.cluster("west", nil, deployment("api"))

	names := func(kinds *targetkind.Registry, filter WorkloadFilter) (out []string) {
		t.Helper()
		list, err := Workloads(t.Context(), f.db, kinds, filter)
		require.NoError(t, err)
		for _, w := range list {
			out = append(out, strings.Trim(w.ID.Cluster+"/"+w.ID.Name+"/"+w.ID.Component, "/"))
		}
		return out
	}
	assert.Equal(t, []string{"east/api", "east/owned", "east/cache/redis", "east/cache/sentinel", "west/api"}, names(registry, WorkloadFilter{Scope: access.Everything()}))
	assert.Equal(t, []string{"east/api", "east/created", "east/owned", "west/api"}, names(nil, WorkloadFilter{Scope: access.Everything()}), "nobody sizes the owner")
	assert.Equal(t, []string{"west/api"}, names(registry, WorkloadFilter{Scope: access.Exactly([]string{"west"})}))
	assert.Empty(t, names(registry, WorkloadFilter{}), "a key for no cluster sees nothing")
	assert.Empty(t, names(registry, WorkloadFilter{Scope: access.Everything(), Namespace: "other"}))
	list, err := Workloads(t.Context(), f.db, registry, WorkloadFilter{Scope: access.Exactly([]string{"east"}), Name: "api"})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "disabled", list[0].Annotations[policies.AnnotationWriteBack])
	assert.Equal(t, "enabled", list[0].NamespaceAnnotations[policies.AnnotationWriteBack])
}
