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

package owner

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/targetkind"
)

type (
	gitOpsOwner = autoscalingv1alpha1.GitOpsOwner
	stringMap   = map[string]string
)

var deployment = schema.GroupKind{Group: "apps", Kind: "Deployment"}

func helmLabels() stringMap {
	return stringMap{"helm.toolkit.fluxcd.io/name": "web", "helm.toolkit.fluxcd.io/namespace": "apps"}
}

func kustomizeLabels() stringMap {
	return stringMap{"kustomize.toolkit.fluxcd.io/name": "base", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"}
}

func merged(all ...stringMap) stringMap {
	out := stringMap{}
	for _, m := range all {
		maps.Copy(out, m)
	}
	return out
}

func object(labels, annotations stringMap) *metav1.ObjectMeta {
	return &metav1.ObjectMeta{Namespace: "apps", Name: "web", Labels: labels, Annotations: annotations}
}

func tracking(id string) stringMap { return stringMap{"argocd.argoproj.io/tracking-id": id} }

func argoLabel(app string) stringMap { return stringMap{"argocd.argoproj.io/instance": app} }

func flux(kind, namespace, name string) gitOpsOwner {
	return gitOpsOwner{Tool: autoscalingv1alpha1.GitOpsToolFlux, Kind: kind, Namespace: namespace, Name: name}
}

func argo(namespace, name string) gitOpsOwner {
	return gitOpsOwner{Tool: autoscalingv1alpha1.GitOpsToolArgoCD, Kind: "Application", Namespace: namespace, Name: name}
}

func TestDetect(t *testing.T) {
	release, base := flux("HelmRelease", "apps", "web"), flux("Kustomization", "flux-system", "base")
	for name, tt := range map[string]struct {
		labels, annotations stringMap
		gk                  schema.GroupKind
		want                []gitOpsOwner
	}{
		"nothing":                        {},
		"HelmRelease":                    {labels: helmLabels(), want: []gitOpsOwner{release}},
		"Kustomization":                  {labels: kustomizeLabels(), want: []gitOpsOwner{base}},
		"both of Flux":                   {labels: merged(helmLabels(), kustomizeLabels()), want: []gitOpsOwner{release}},
		"one of the labels of Flux":      {labels: stringMap{"helm.toolkit.fluxcd.io/name": "web", "kustomize.toolkit.fluxcd.io/namespace": "x"}},
		"Helm":                           {labels: stringMap{"app.kubernetes.io/instance": "web", "app.kubernetes.io/managed-by": "Helm"}},
		"Argo CD label":                  {labels: argoLabel("web"), want: []gitOpsOwner{argo("", "web")}},
		"Argo CD annotation":             {annotations: tracking("web:apps/Deployment:apps/web"), want: []gitOpsOwner{argo("", "web")}},
		"Application in another place":   {annotations: tracking("team_web:apps/Deployment:apps/web"), want: []gitOpsOwner{argo("team", "web")}},
		"annotation of another name":     {annotations: tracking("web:apps/Deployment:apps/other"), labels: argoLabel("web")},
		"annotation of another kind":     {annotations: tracking("web:apps/StatefulSet:apps/web")},
		"annotation of a namespace":      {annotations: tracking("web:apps/Deployment:other/web")},
		"annotation in another format":   {annotations: tracking("web"), labels: argoLabel("web"), want: []gitOpsOwner{argo("", "web")}},
		"annotation with any text":       {annotations: tracking("**web** @all:apps/Deployment:apps/web")},
		"annotation without a name":      {annotations: tracking(":apps/Deployment:apps/web")},
		"namespace that can't be one":    {annotations: tracking("_web:apps/Deployment:apps/web")},
		"custom resource":                {gk: schema.GroupKind{Group: "keda.sh", Kind: "ScaledJob"}, annotations: tracking("web:keda.sh/ScaledJob:apps/web"), want: []gitOpsOwner{argo("", "web")}},
		"several tools":                  {labels: merged(helmLabels(), argoLabel("web")), want: []gitOpsOwner{release, argo("", "web")}},
		"Flux, with a copied Argo CD":    {labels: helmLabels(), annotations: tracking("web:helm.toolkit.fluxcd.io/HelmRelease:apps/web"), want: []gitOpsOwner{release}},
		"the long name of an Argo app":   {labels: argoLabel("a.b-c"), want: []gitOpsOwner{argo("", "a.b-c")}},
		"label values Argo CD can't use": {labels: argoLabel("Web")},
	} {
		t.Run(name, func(t *testing.T) {
			if tt.gk.Kind == "" {
				tt.gk = deployment
			}
			got := Detect(tt.gk, object(tt.labels, tt.annotations))
			assert.NotNil(t, got, "null isn't valid in the status")
			assert.ElementsMatch(t, tt.want, got)
		})
	}
}

// Operators copy the labels of their resource to what they create.
func TestCheck_Generated(t *testing.T) {
	obj := object(merged(helmLabels(), argoLabel("web")), nil)
	obj.OwnerReferences = []metav1.OwnerReference{{Kind: "Example", Name: "main"}}
	assert.Len(t, Check(t.Context(), deployment, obj, Options{}).Owners, 2, "not the controller")

	obj.OwnerReferences[0].Controller = ptr.To(true)
	s := Check(t.Context(), deployment, obj, Options{LivePatches: true})
	assert.Empty(t, s.Owners)
	assert.Equal(t, map[string]string{"Generated": "Example main created this workload, so its labels don't tell which GitOps tool applies the file. Check that something does."}, warnings(t, s))
}

func warnings(t *testing.T, s *autoscalingv1alpha1.GitOpsStatus) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, w := range s.Warnings {
		assert.NotContains(t, out, w.Reason)
		out[w.Reason] = w.Message
	}
	return out
}

func writeBack(kind autoscalingv1alpha1.WriteBackType, name, namespace string) autoscalingv1alpha1.WriteBackConfig {
	return autoscalingv1alpha1.WriteBackConfig{Type: kind, HelmValuePath: "api.resources", Flux: &autoscalingv1alpha1.FluxWriteBack{Name: name, Namespace: namespace}}
}

func TestCheck_WithoutAccess(t *testing.T) {
	const (
		toRelease       = autoscalingv1alpha1.WriteBackTypeFluxHelmRelease
		toKustomization = autoscalingv1alpha1.WriteBackTypeFluxKustomization
	)
	for name, tt := range map[string]struct {
		labels, annotations stringMap
		options             Options
		want                map[string]string
	}{
		"one owner": {labels: helmLabels()},
		"none": {want: map[string]string{
			"NoOwner": "Sartor found no GitOps tool for this workload. Check that something applies this file."}},
		"none for a type of Flux": {options: Options{WriteBack: writeBack(toRelease, "web", "")}, want: map[string]string{
			"NoOwner": "Sartor found no GitOps tool for this workload. Check that something applies this file."}},
		"both": {labels: merged(kustomizeLabels(), argoLabel("web")), want: map[string]string{
			"SeveralOwners": "Both the Flux Kustomization flux-system/base and the Argo CD Application web claim this workload and can undo each other's changes. " +
				"Remove one of them, or its labels and annotations if it is gone."}},

		"the changed HelmRelease":          {labels: helmLabels(), options: Options{WriteBack: writeBack(toRelease, "web", "apps")}},
		"the only HelmRelease of the file": {labels: helmLabels(), options: Options{WriteBack: writeBack(toRelease, "", "")}},
		"the file has no selector":         {labels: helmLabels(), options: Options{WriteBack: autoscalingv1alpha1.WriteBackConfig{Type: toRelease}}},
		"the changed Kustomization":        {labels: kustomizeLabels(), options: Options{WriteBack: writeBack(toKustomization, "base", "")}},
		"another tool besides the changed": {labels: merged(helmLabels(), argoLabel("web")), options: Options{WriteBack: writeBack(toRelease, "web", "")}, want: map[string]string{"SeveralOwners": ""}},
		"another HelmRelease": {labels: helmLabels(), options: Options{WriteBack: writeBack(toRelease, "other", "")}, want: map[string]string{
			"OtherOwner": "The change is in the Flux HelmRelease other, but the Flux HelmRelease apps/web deploys this workload. Check spec.writeBack."}},
		"a HelmRelease of another namespace": {labels: helmLabels(), options: Options{WriteBack: writeBack(toRelease, "web", "other")}, want: map[string]string{
			"OtherOwner": "The change is in the Flux HelmRelease other/web, but the Flux HelmRelease apps/web deploys this workload. Check spec.writeBack."}},
		"Argo CD instead of Flux": {labels: argoLabel("web"), options: Options{WriteBack: writeBack(toKustomization, "", "")}, want: map[string]string{
			"OtherOwner": "The change is in a Flux Kustomization, but the Argo CD Application web deploys this workload. Check spec.writeBack."}},
		"a HelmRelease instead of a Kustomization": {labels: helmLabels(), options: Options{WriteBack: writeBack(toKustomization, "web", "")}, want: map[string]string{
			"OtherOwner": "The change is in the Flux Kustomization web, but the Flux HelmRelease apps/web deploys this workload. Check spec.writeBack."}},

		"not reconciled": {labels: kustomizeLabels(), annotations: stringMap{"kustomize.toolkit.fluxcd.io/reconcile": "Disabled"}, want: map[string]string{
			"ReconcileDisabled": "Flux doesn't update this object, because it has kustomize.toolkit.fluxcd.io/reconcile: disabled. A merge has no effect until that is removed."}},
		"ignored, with a label": {labels: merged(kustomizeLabels(), stringMap{"kustomize.toolkit.fluxcd.io/ssa": "ignore"}), want: map[string]string{"ReconcileDisabled": ""}},
		"only created":          {labels: kustomizeLabels(), annotations: stringMap{"kustomize.toolkit.fluxcd.io/ssa": "IfNotPresent"}, want: map[string]string{"ReconcileDisabled": ""}},
		"merged":                {labels: kustomizeLabels(), annotations: stringMap{"kustomize.toolkit.fluxcd.io/ssa": "Merge"}},
		"Helm ignores that":     {labels: helmLabels(), annotations: stringMap{"kustomize.toolkit.fluxcd.io/reconcile": "disabled"}},

		"live patches": {labels: helmLabels(), options: Options{LivePatches: true}, want: map[string]string{
			"LivePatches": "Sartor raises the memory limit of this workload after an OOM kill (--enable-oom-patching). Git doesn't have that value, so the Flux HelmRelease apps/web can undo it."}},
		"live patches that nothing undoes": {options: Options{LivePatches: true}, want: map[string]string{"NoOwner": ""}},
	} {
		t.Run(name, func(t *testing.T) {
			s := Check(t.Context(), deployment, object(tt.labels, tt.annotations), tt.options)
			got := warnings(t, s)
			for reason, message := range tt.want {
				if message == "" && got[reason] != "" {
					tt.want[reason] = got[reason]
				}
			}
			if tt.want == nil {
				tt.want = map[string]string{}
			}
			assert.Equal(t, tt.want, got)
			assert.Empty(t, s.Note)
			for _, o := range s.Owners {
				assert.Nil(t, o.Suspended)
				assert.Nil(t, o.Ready)
			}
		})
	}
}

func TestWriteBackWarnings(t *testing.T) {
	assert.Empty(t, WriteBackWarnings(nil), "not checked")
	obj := object(merged(helmLabels(), argoLabel("web")), nil)
	s := Check(t.Context(), deployment, obj, Options{LivePatches: true})
	require.Len(t, s.Warnings, 2)
	assert.Equal(t, []string{s.Warnings[0].Message}, WriteBackWarnings(s), "live patches say nothing about the change")
}

// cluster has the resources of Flux by kind and name. The value is an object or
// an error.
type cluster map[string]any

func (c cluster) get(_ context.Context, gvk schema.GroupVersionKind, key types.NamespacedName) (*unstructured.Unstructured, error) {
	switch v := c[gvk.Kind+" "+key.String()].(type) {
	case error:
		return nil, v
	case map[string]any:
		return &unstructured.Unstructured{Object: v}, nil
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, key.Name)
}

func resource(suspend bool, ready string, spec map[string]any, labels stringMap) map[string]any {
	all := map[string]any{"suspend": suspend}
	maps.Copy(all, spec)
	u := &unstructured.Unstructured{Object: map[string]any{"spec": all}}
	u.SetName("web")
	u.SetLabels(labels)
	if ready != "" {
		u.Object["status"] = map[string]any{"conditions": []any{
			"invalid", map[string]any{"type": "Released", "status": "True"},
			map[string]any{"type": "Ready", "status": ready, "reason": "UpgradeFailed", "message": "password=example"},
		}}
	}
	return u.Object
}

func TestCheck_WithAccess(t *testing.T) {
	const release, base = "HelmRelease apps/web", "Kustomization flux-system/base"
	toRelease := writeBack(autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, "web", "")
	toConfigMap := writeBack(autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, "web", "")
	toConfigMap.Flux.ValuesConfigMap = &autoscalingv1alpha1.FluxValuesConfigMap{Name: "values"}
	toHelm := autoscalingv1alpha1.WriteBackConfig{Type: autoscalingv1alpha1.WriteBackTypeHelm, Containers: []autoscalingv1alpha1.ContainerValuePath{
		{Name: "app", ValuePath: "app.resources"}, {Name: "proxy", ValuePath: "proxy.resources"},
	}}
	from := func(targets ...string) map[string]any {
		entries := append(make([]any, 0, 2+len(targets)), "invalid", map[string]any{"kind": "ConfigMap", "name": "values"})
		for _, target := range targets {
			entries = append(entries, map[string]any{"kind": "Secret", "name": "example", "targetPath": target})
		}
		return map[string]any{"valuesFrom": entries}
	}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "helmreleases"}, "web", errors.New("example"))
	noKind := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Kind: "HelmRelease"}}

	for name, tt := range map[string]struct {
		cluster          cluster
		writeBack        autoscalingv1alpha1.WriteBackConfig
		labels           stringMap
		suspended, ready *bool
		want             map[string]string
		note             string
	}{
		"ready":       {cluster: cluster{release: resource(false, "True", nil, nil)}, suspended: ptr.To(false), ready: ptr.To(true)},
		"in progress": {cluster: cluster{release: resource(false, "Unknown", nil, nil)}, suspended: ptr.To(false)},
		"new":         {cluster: cluster{release: resource(false, "", nil, nil)}, suspended: ptr.To(false)},
		"suspended": {cluster: cluster{release: resource(true, "True", nil, nil)}, suspended: ptr.To(true), ready: ptr.To(true), want: map[string]string{
			"Suspended": "The Flux HelmRelease apps/web is suspended. A merge has no effect until it is resumed."}},
		"suspended after a failure": {cluster: cluster{release: resource(true, "False", nil, nil)}, suspended: ptr.To(true), ready: ptr.To(false), want: map[string]string{"Suspended": ""}},
		"failed": {cluster: cluster{release: resource(false, "False", nil, nil)}, suspended: ptr.To(false), ready: ptr.To(false), want: map[string]string{
			"NotReady": "The Flux HelmRelease apps/web is not ready (UpgradeFailed), so it may not apply a merge."}},
		"suspended Kustomization": {cluster: cluster{base: resource(true, "", nil, nil)}, labels: kustomizeLabels(), suspended: ptr.To(true), want: map[string]string{
			"Suspended": "The Flux Kustomization flux-system/base is suspended. A merge has no effect until it is resumed."}},

		"missing": {cluster: cluster{}, note: "The Flux HelmRelease apps/web doesn't exist in this cluster: it is in another one, or the labels are out of date."},
		"forbidden": {cluster: cluster{release: forbidden},
			note: "Sartor needs the permission to get helmreleases.helm.toolkit.fluxcd.io to tell whether the Flux HelmRelease apps/web is suspended."},
		"without Flux": {cluster: cluster{release: noKind}, note: "This cluster has no kind HelmRelease of Flux: it is in another cluster, or the labels are out of date."},
		"broken":       {cluster: cluster{release: errors.New("timeout")}, note: "The Flux HelmRelease apps/web could not be read: timeout."},
		"for another cluster": {cluster: cluster{release: resource(false, "True", map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "x"}}}, nil)},
			suspended: ptr.To(false), ready: ptr.To(true),
			note: "The Flux HelmRelease apps/web deploys to the cluster of its spec.kubeConfig, so its labels on this workload may be out of date."},
		"Argo CD is not read": {cluster: cluster{}, labels: argoLabel("web")},

		"targetPath over a values file": {cluster: cluster{release: resource(false, "", from("other", "proxy.resources.limits.cpu"), nil)}, writeBack: toHelm, suspended: ptr.To(false), want: map[string]string{
			"Overridden": "spec.valuesFrom of the Flux HelmRelease apps/web sets proxy.resources.limits.cpu with targetPath, which wins over the value in this file."}},
		"targetPath over a ConfigMap": {cluster: cluster{release: resource(false, "", from("api"), nil)}, writeBack: toConfigMap, suspended: ptr.To(false), want: map[string]string{"Overridden": ""}},
		"other targetPath":            {cluster: cluster{release: resource(false, "", from("", "api.image"), nil)}, writeBack: toConfigMap, suspended: ptr.To(false)},
		"targetPath in the file":      {cluster: cluster{release: resource(false, "", from("api.resources"), nil)}, writeBack: toRelease, suspended: ptr.To(false)},

		"applied by a suspended Kustomization": {
			cluster:   cluster{release: resource(false, "True", nil, kustomizeLabels()), base: resource(true, "", nil, nil)},
			writeBack: toRelease, suspended: ptr.To(false), ready: ptr.To(true), want: map[string]string{
				"Suspended": "The Flux Kustomization flux-system/base, which applies the Flux HelmRelease apps/web, is suspended. A merge has no effect until it is resumed."}},
		"applied by a Kustomization": {
			cluster:   cluster{release: resource(false, "", nil, kustomizeLabels()), base: resource(false, "", nil, nil)},
			writeBack: toRelease, suspended: ptr.To(false)},
		"the values are elsewhere": {
			cluster:   cluster{release: resource(false, "", nil, kustomizeLabels()), base: resource(true, "", nil, nil)},
			writeBack: toHelm, suspended: ptr.To(false)},
		"a Kustomization that applies itself": {
			cluster: cluster{base: resource(true, "", nil, kustomizeLabels())}, labels: kustomizeLabels(),
			writeBack: writeBack(autoscalingv1alpha1.WriteBackTypeFluxKustomization, "base", ""), suspended: ptr.To(true), want: map[string]string{"Suspended": ""}},
	} {
		t.Run(name, func(t *testing.T) {
			if tt.labels == nil {
				tt.labels = helmLabels()
			}
			s := Check(t.Context(), deployment, object(tt.labels, nil), Options{WriteBack: tt.writeBack, Flux: targetkind.Getter(tt.cluster.get)})
			got := warnings(t, s)
			for reason, message := range tt.want {
				if message == "" && got[reason] != "" {
					tt.want[reason] = got[reason]
				}
			}
			if tt.want == nil {
				tt.want = map[string]string{}
			}
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.note, s.Note)
			require.Len(t, s.Owners, 1)
			assert.Equal(t, tt.suspended, s.Owners[0].Suspended)
			assert.Equal(t, tt.ready, s.Owners[0].Ready)
		})
	}
}
