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
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
)

const invalidDurationMessage = "must be a duration in hours, minutes and seconds, such as 168h or 1h30m"

func crdPaths() []string { return []string{filepath.Join("..", "..", "config", "crd", "bases")} }

// withoutDurationValidation installs the CRDs as they were before they
// validated durations.
func withoutDurationValidation(t *testing.T) func(*envtest.Environment) {
	t.Helper()
	options := envtest.CRDInstallOptions{Paths: crdPaths(), ErrorIfPathMissing: true}
	require.NoError(t, envtest.ReadCRDFiles(&options))
	crds := options.CRDs
	spec := func(name string) map[string]apiextensionsv1.JSONSchemaProps {
		for _, crd := range crds {
			if crd.Name == name {
				return crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties
			}
		}
		t.Fatalf("no CRD %s", name)
		return nil
	}
	loosen := func(properties map[string]apiextensionsv1.JSONSchemaProps, name string) {
		p := properties[name]
		require.NotEmpty(t, p.XValidations, name)
		p.XValidations, p.MaxLength = nil, nil
		properties[name] = p
	}
	loosen(spec("tailorings.autoscaling.sartorproj.io"), "analysisWindow")
	loosen(spec("ateliers.autoscaling.sartorproj.io"), "defaultAnalysisWindow")
	loosen(spec("ateliers.autoscaling.sartorproj.io")["prSettings"].Properties, "cooldownPeriod")
	return func(env *envtest.Environment) { env.CRDDirectoryPaths, env.CRDs = nil, crds }
}

// TestEnvtest_UnreadableDurationsSurviveUpgrade stores unreadable durations
// under the old CRDs and then installs the current ones.
func TestEnvtest_UnreadableDurationsSurviveUpgrade(t *testing.T) {
	e := newPREnv(t, withoutDurationValidation(t))
	ctx := t.Context()

	bad := e.stored(t)
	profile := fitProfile(e.key.Namespace, "percentile", "")
	profile.Name = bad.Spec.FitProfileRef.Name
	require.NoError(t, e.client.Create(ctx, profile))
	bad.ObjectMeta = metav1.ObjectMeta{Name: "unreadable", Namespace: e.key.Namespace}
	bad.Spec.AnalysisWindow = ptr.To(autoscalingv1alpha1.Duration("7d"))
	require.NoError(t, e.client.Create(ctx, bad))
	badKey := client.ObjectKeyFromObject(bad)
	var ateliers autoscalingv1alpha1.AtelierList
	require.NoError(t, e.client.List(ctx, &ateliers))
	require.Len(t, ateliers.Items, 1)
	atelier := &ateliers.Items[0]
	atelier.Spec.DefaultAnalysisWindow = ptr.To(autoscalingv1alpha1.Duration("2w"))
	atelier.Spec.PRSettings.CooldownPeriod = ptr.To(autoscalingv1alpha1.Duration("7 days"))
	require.NoError(t, e.client.Update(ctx, atelier))

	_, err := envtest.InstallCRDs(e.cfg, envtest.CRDInstallOptions{Paths: crdPaths(), ErrorIfPathMissing: true})
	require.NoError(t, err)
	probe := bad.DeepCopy()
	probe.ObjectMeta = metav1.ObjectMeta{Name: "probe", Namespace: e.key.Namespace}
	require.Eventually(t, func() bool {
		err = e.client.Create(ctx, probe.DeepCopy(), client.DryRunAll)
		return apierrors.IsInvalid(err)
	}, 20*time.Second, 50*time.Millisecond, "the new CRD is in use")
	assert.ErrorContains(t, err, "spec.analysisWindow: Invalid value")
	assert.ErrorContains(t, err, invalidDurationMessage)

	// The controller's list and watch.
	informers, err := cache.New(e.cfg, cache.Options{Scheme: unitScheme(t)})
	require.NoError(t, err)
	cacheCtx, cancel := context.WithTimeout(ctx, time.Minute)
	t.Cleanup(cancel)
	go func() { _ = informers.Start(cacheCtx) }()
	require.True(t, informers.WaitForCacheSync(cacheCtx))
	var list autoscalingv1alpha1.TailoringList
	require.NoError(t, informers.List(cacheCtx, &list))
	require.Len(t, list.Items, 2)

	now := time.Now()
	analyzer := e.analyzer(func() time.Time { return now })
	analyze := func(key client.ObjectKey) *metav1.Condition {
		t.Helper()
		_, err := analyzer.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
		tl := &autoscalingv1alpha1.Tailoring{}
		require.NoError(t, e.client.Get(ctx, key, tl))
		require.NotNil(t, tl.Status.LastAnalysis, "%+v", tl.Status.Conditions)
		assert.Equal(t, 168*time.Hour, tl.Status.LastAnalysis.AnalysisWindow.Duration)
		c := condition(tl, ConditionTypeAnalyzed)
		require.NotNil(t, c)
		assert.Equal(t, metav1.ConditionTrue, c.Status)
		return c
	}
	got := analyze(badKey)
	assert.Equal(t, ReasonInvalidAnalysisWindow, got.Reason)
	assert.Contains(t, got.Message, `spec.analysisWindow "7d" is not a valid duration`)
	got = analyze(e.key)
	assert.Equal(t, ReasonInvalidAnalysisWindow, got.Reason)
	assert.Contains(t, got.Message, `The Atelier's spec.defaultAnalysisWindow "2w" is not a valid duration`)

	reconcileAtelier := func() *metav1.Condition {
		t.Helper()
		_, err := (&AtelierReconciler{Client: e.client, ControllerNamespace: "example"}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(atelier)})
		require.NoError(t, err)
		require.NoError(t, e.client.Get(ctx, client.ObjectKeyFromObject(atelier), atelier))
		return meta.FindStatusCondition(atelier.Status.Conditions, engine.ConditionTypeDurationsValid)
	}
	invalid := reconcileAtelier()
	require.NotNil(t, invalid)
	assert.Equal(t, metav1.ConditionFalse, invalid.Status)
	assert.Equal(t, `spec.defaultAnalysisWindow "2w" is not a valid duration, so 168h is used instead. `+
		`spec.prSettings.cooldownPeriod "7 days" is not a valid duration, so 168h is used instead.`, invalid.Message)

	// Other fields can still be edited, but not to another unreadable value.
	require.NoError(t, e.client.Get(ctx, badKey, bad))
	bad.Spec.Paused = true
	require.NoError(t, e.client.Update(ctx, bad))
	assert.Equal(t, "7d", string(*bad.Spec.AnalysisWindow))
	require.Eventually(t, func() bool {
		watched := &autoscalingv1alpha1.Tailoring{}
		return informers.Get(cacheCtx, badKey, watched) == nil && watched.Spec.Paused
	}, 10*time.Second, 20*time.Millisecond, "the watch delivers changes")
	bad.Spec.AnalysisWindow = ptr.To(autoscalingv1alpha1.Duration("14d"))
	require.ErrorContains(t, e.client.Update(ctx, bad), invalidDurationMessage)

	bad.Spec.AnalysisWindow = ptr.To(autoscalingv1alpha1.Duration("168h"))
	require.NoError(t, e.client.Update(ctx, bad))
	now = now.Add(24 * time.Hour)
	assert.Equal(t, "AnalysisComplete", analyze(badKey).Reason)
	atelier.Spec.DefaultAnalysisWindow = ptr.To(autoscalingv1alpha1.Duration("168h"))
	atelier.Spec.PRSettings.CooldownPeriod = ptr.To(autoscalingv1alpha1.Duration("0"))
	require.NoError(t, e.client.Update(ctx, atelier))
	assert.Nil(t, reconcileAtelier())
}

// TestReconcile_StatusNotWritable: Kubernetes before 1.33 refuses status
// updates while the spec has an invalid value.
func TestReconcile_StatusNotWritable(t *testing.T) {
	e := newPREnv(t)
	inner, err := client.NewWithWatch(e.cfg, client.Options{Scheme: unitScheme(t)})
	require.NoError(t, err)
	refuse := field.ErrorList{field.Invalid(field.NewPath("spec", "analysisWindow"), "7d", invalidDurationMessage)}
	window := "7d"
	analyzer := e.analyzer(time.Now)
	analyzer.Client = interceptor.NewClient(inner, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, obj, opts...)
			if tl, ok := obj.(*autoscalingv1alpha1.Tailoring); ok {
				tl.Spec.AnalysisWindow = ptr.To(autoscalingv1alpha1.Duration(window))
			}
			return err
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if window == "7d" {
				return apierrors.NewInvalid(autoscalingv1alpha1.GroupVersion.WithKind("Tailoring").GroupKind(), obj.GetName(), refuse)
			}
			return c.SubResource(name).Update(ctx, obj, opts...)
		},
	})
	result, err := analyzer.Reconcile(t.Context(), ctrl.Request{NamespacedName: e.key})
	require.NoError(t, err)
	assert.Equal(t, DefaultAnalysisInterval, result.RequeueAfter)
	assert.Empty(t, e.git.PullRequests())

	window = "168h"
	_, err = analyzer.Reconcile(t.Context(), ctrl.Request{NamespacedName: e.key})
	require.NoError(t, err)
	assert.Len(t, e.git.PullRequests(), 1)
}

// TestEnvtest_WriteBackValidation: the settings for Flux and for several
// containers are only accepted where they have an effect, and Tailorings of
// earlier versions stay valid.
func TestEnvtest_WriteBackValidation(t *testing.T) {
	e := newPREnv(t)
	tailoring := e.stored(t)
	tailoring.ObjectMeta = metav1.ObjectMeta{Name: "probe", Namespace: e.key.Namespace}
	const helm, release, patches = autoscalingv1alpha1.WriteBackTypeHelm, autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, autoscalingv1alpha1.WriteBackTypeFluxKustomization
	flux := &autoscalingv1alpha1.FluxWriteBack{Name: "api"}
	values := &autoscalingv1alpha1.FluxWriteBack{ValuesConfigMap: &autoscalingv1alpha1.FluxValuesConfigMap{Name: "values"}}
	path := func(names ...string) (out []autoscalingv1alpha1.ContainerValuePath) {
		for _, n := range names {
			out = append(out, autoscalingv1alpha1.ContainerValuePath{Name: n, ValuePath: n + ".resources"})
		}
		return out
	}
	for name, tt := range map[string]struct {
		wb   autoscalingv1alpha1.WriteBackConfig
		want string
	}{
		"helm without a path":        {wb: autoscalingv1alpha1.WriteBackConfig{Type: helm}},
		"raw with a path":            {wb: autoscalingv1alpha1.WriteBackConfig{Type: autoscalingv1alpha1.WriteBackTypeRaw, HelmValuePath: "resources"}},
		"helm, containers":           {wb: autoscalingv1alpha1.WriteBackConfig{Type: helm, Containers: path("app", "agent")}},
		"HelmRelease":                {wb: autoscalingv1alpha1.WriteBackConfig{Type: release, HelmValuePath: "resources"}},
		"HelmRelease, everything":    {wb: autoscalingv1alpha1.WriteBackConfig{Type: release, Containers: path("app"), Flux: values}},
		"Kustomization":              {wb: autoscalingv1alpha1.WriteBackConfig{Type: patches}},
		"Kustomization, name":        {wb: autoscalingv1alpha1.WriteBackConfig{Type: patches, Flux: flux}},
		"HelmRelease without a path": {autoscalingv1alpha1.WriteBackConfig{Type: release}, "flux-helmrelease needs helmValuePath or containers"},
		"flux with helm":             {autoscalingv1alpha1.WriteBackConfig{Type: helm, HelmValuePath: "resources", Flux: flux}, "flux is only for the types"},
		"ConfigMap with patches":     {autoscalingv1alpha1.WriteBackConfig{Type: patches, Flux: values}, "flux.valuesConfigMap is only for"},
		"containers with patches":    {autoscalingv1alpha1.WriteBackConfig{Type: patches, Containers: path("app")}, "containers is only for"},
		"path and containers":        {autoscalingv1alpha1.WriteBackConfig{Type: helm, HelmValuePath: "resources", Containers: path("app")}, "not both"},
		"the same container twice":   {autoscalingv1alpha1.WriteBackConfig{Type: helm, Containers: path("app", "app")}, "Duplicate value"},
		"container without a path":   {autoscalingv1alpha1.WriteBackConfig{Type: helm, Containers: []autoscalingv1alpha1.ContainerValuePath{{Name: "app"}}}, "valuePath"},
		"type that is not known":     {autoscalingv1alpha1.WriteBackConfig{Type: "flux"}, "Unsupported value"},
	} {
		tl := tailoring.DeepCopy()
		wb := &tl.Spec.WriteBack
		wb.Type, wb.HelmValuePath, wb.Containers, wb.Flux = tt.wb.Type, tt.wb.HelmValuePath, tt.wb.Containers, tt.wb.Flux.DeepCopy()
		err := e.client.Create(t.Context(), tl, client.DryRunAll)
		if tt.want != "" {
			assert.True(t, apierrors.IsInvalid(err), "%s: %v", name, err)
			assert.ErrorContains(t, err, tt.want, name)
			continue
		}
		if assert.NoError(t, err, name) && wb.Flux != nil && wb.Flux.ValuesConfigMap != nil {
			assert.Equal(t, "values.yaml", wb.Flux.ValuesConfigMap.Key)
		}
	}
}

// TestEnvtest_DurationValidation: the CRDs accept exactly the values that can
// be read.
func TestEnvtest_DurationValidation(t *testing.T) {
	e := newPREnv(t)
	tailoring := e.stored(t)
	tailoring.ObjectMeta = metav1.ObjectMeta{Name: "probe", Namespace: e.key.Namespace}
	for _, v := range []string{
		"168h", "1h30m", "168h0m0s", "1.5h", ".5h", "1.h", "90m", "3600s", "1h1h", "100ms", "1us", "1µs", "1μs", "1ns", "0", "+0", "+1h", "-1h", "0s", "2562046h",
		"7d", "1w", "", "168", "h", ".h", "1 h", " 1h", "1h ", "1h\n", "1H", "1h 30m", "one hour", "P7D", "1h30", "--1h", "1..5h", "9999999999h",
	} {
		_, parseErr := time.ParseDuration(v)
		tl := tailoring.DeepCopy()
		tl.Spec.AnalysisWindow = ptr.To(autoscalingv1alpha1.Duration(v))
		err := e.client.Create(t.Context(), tl, client.DryRunAll)
		if parseErr == nil {
			assert.NoError(t, err, "%q", v)
			continue
		}
		assert.True(t, apierrors.IsInvalid(err), "%q: %v", v, err)
		assert.ErrorContains(t, err, "spec.analysisWindow", "%q", v)
		t.Logf("%q: %v", v, err)
	}

	var ateliers autoscalingv1alpha1.AtelierList
	require.NoError(t, e.client.List(t.Context(), &ateliers))
	for path, set := range map[string]func(*autoscalingv1alpha1.AtelierSpec, *autoscalingv1alpha1.Duration){
		"spec.defaultAnalysisWindow": func(s *autoscalingv1alpha1.AtelierSpec, d *autoscalingv1alpha1.Duration) { s.DefaultAnalysisWindow = d },
		"spec.prSettings.cooldownPeriod": func(s *autoscalingv1alpha1.AtelierSpec, d *autoscalingv1alpha1.Duration) {
			s.PRSettings.CooldownPeriod = d
		},
	} {
		a := ateliers.Items[0].DeepCopy()
		set(&a.Spec, ptr.To(autoscalingv1alpha1.Duration("7d")))
		err := e.client.Update(t.Context(), a, client.DryRunAll)
		assert.ErrorContains(t, err, path)
		assert.ErrorContains(t, err, invalidDurationMessage)
	}
}
