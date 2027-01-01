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

package writeback

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// others returns what else a write changes, as kind/namespace/name.
func others(t *testing.T, req Request, files map[string]string) (out []string) {
	t.Helper()
	edits, err := previewEdits(context.Background(), fake.New("main", files), req, false)
	require.NoError(t, err)
	require.NotEmpty(t, edits)
	for _, e := range edits {
		assert.Nil(t, e.Outer)
		if o := e.OtherObject; o != nil {
			out = append(out, fmt.Sprintf("%s/%s/%s", o.Kind, o.Namespace, o.Name))
			assert.NotContains(t, e.String(), "secret")
		}
	}
	return out
}

// TestPreview_Others has files where something else uses the values of the workload.
func TestPreview_Others(t *testing.T) {
	shared := strings.Replace(deployment, "cpu: 100m", "cpu: &cpu 100m", 1)
	placed := strings.Replace(shared, "  name: api\n", "  name: api\n  namespace: default\n", 1)
	other := func(metadata string) string {
		return "---\napiVersion: apps/v1\nkind: Deployment\nmetadata: {" + metadata + "}\nspec: {cpu: *cpu}\n"
	}
	flux := func(kind, group, metadata, spec string) string {
		return "---\napiVersion: " + group + "\nkind: " + kind + "\nmetadata: {" + metadata + "}\nspec: {" + spec + "}\n"
	}
	for name, tt := range map[string]struct {
		file string
		want []string
	}{
		"nothing":                          {shared, nil},
		"in another namespace":             {shared + other("name: secret, namespace: billing"), []string{"Deployment/billing/secret"}},
		"in the same one":                  {placed + other("name: secret, namespace: default"), []string{"Deployment/default/secret"}},
		"without any namespace":            {shared + other("name: secret"), []string{"Deployment/default/secret"}},
		"without one, unlike the workload": {placed + other("name: secret"), []string{"Deployment//secret"}},
		"with the same name elsewhere":     {placed + other("name: api, namespace: billing"), []string{"Deployment/billing/api"}},
		"without a name":                   {shared + other("generateName: secret"), []string{"Deployment/default/"}},
		"with a targetNamespace of its own": {
			placed + "---\napiVersion: apps/v1\nkind: Deployment\nmetadata: {name: secret, namespace: billing}\nspec: {targetNamespace: default, destination: {namespace: default}, cpu: *cpu}\n",
			[]string{"Deployment/billing/secret"},
		},
		"with the same name but no namespace": {placed + other("name: api"), []string{"Deployment//api"}},
		"with the same name, before the workload": {
			strings.Replace(deployment, "cpu: 100m", "cpu: 100m # first", 1) + "---\n" + placed, []string{"Deployment//api"},
		},
		"with the same name in a List":          {shared + "---\nkind: List\nitems:\n- {kind: Deployment, metadata: {name: api, namespace: default}, cpu: 1}\n", []string{"Deployment//api"}},
		"in a List":                             {placed + "---\nkind: List\nitems:\n- {kind: Deployment, metadata: {name: secret, namespace: billing}, cpu: *cpu}\n", []string{"Deployment/billing/secret"}},
		"the workload in a List too":            {placed + "---\nkind: List\nitems:\n- {kind: Deployment, metadata: {name: api, namespace: default}, cpu: *cpu}\n", nil},
		"a HelmRelease":                         {shared + flux("HelmRelease", "helm.toolkit.fluxcd.io/v2", "name: secret, namespace: flux-system", "values: {cpu: *cpu}"), []string{"HelmRelease/flux-system/secret"}},
		"a HelmRelease for another namespace":   {shared + flux("HelmRelease", "helm.toolkit.fluxcd.io/v2", "name: secret, namespace: flux-system", "targetNamespace: billing, values: {cpu: *cpu}"), []string{"HelmRelease/billing/secret"}},
		"an Application":                        {shared + flux("Application", "argoproj.io/v1alpha1", "name: secret, namespace: argocd", "destination: {namespace: billing}, cpu: *cpu"), []string{"Application/billing/secret"}},
		"a Kustomization":                       {shared + flux("Kustomization", "kustomize.toolkit.fluxcd.io/v1", "name: secret, namespace: flux-system", "postBuild: {substitute: {cpu: *cpu}}"), []string{"Kustomization//secret"}},
		"its autoscalers, by what they scale":   {placed + scaledObjectForAPI + vpaForAPI, nil},
		"an autoscaler of something else there": {shared + strings.ReplaceAll(strings.Replace(vpaForAPI, "maxAllowed:", "x: *cpu\n        maxAllowed:", 1), "name: api", "name: secret"), []string{"VerticalPodAutoscaler/default/secret"}},
	} {
		t.Run(name, func(t *testing.T) {
			req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
			req.Updates = cpuUpdate("300m")
			assert.Equal(t, tt.want, others(t, req, map[string]string{"a.yaml": tt.file}))
		})
	}
	for name, tt := range everyWriter(t) {
		t.Run("only the workload, "+name, func(t *testing.T) {
			assert.Empty(t, others(t, tt.req, tt.files))
		})
	}
}

// TestPreview_OtherPatches has a Kustomization of Flux with a text that patches two workloads.
func TestPreview_OtherPatches(t *testing.T) {
	const file = `apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: apps, namespace: flux-system}
spec:%s
  patches:
  - patch: |
      apiVersion: apps/v1
      kind: Deployment
      metadata: {name: api}
      spec: {template: {spec: {containers: [{name: api, resources: {requests: {cpu: &cpu 500m}}}]}}}
      ---
      apiVersion: apps/v1
      kind: Deployment
      metadata: {name: secret%s}
      spec: {cpu: *cpu}
`
	for want, fields := range map[string][2]any{
		"Deployment/default/secret": {"", ""},
		"Deployment/billing/secret": {"", ", namespace: billing"},
		"Deployment/shop/secret":    {"\n  targetNamespace: shop", ", namespace: billing"},
	} {
		req := baseRequest(autoscalingv1alpha1.WriteBackTypeFluxKustomization, "a.yaml", "")
		req.Updates = cpuUpdate("300m")
		if strings.Contains(want, "shop") {
			req.Target.Namespace = "shop"
		}
		assert.Equal(t, []string{want}, others(t, req, map[string]string{"a.yaml": fmt.Sprintf(file, fields[0], fields[1])}))
	}
}

// TestPreview_PatchTargets has patches of a Kustomization of Flux whose target says what they are
// for. The patch itself can have any name then.
func TestPreview_PatchTargets(t *testing.T) {
	const strategic = `
      apiVersion: apps/v1
      kind: Deployment
      metadata: {name: not-used, namespace: ignored}
      spec: {template: {spec: {containers: [{name: api, resources: {requests: {cpu: 500m}}}]}}}
`
	const operations = `
      - {op: test, path: /spec/template/spec/containers/0/name, value: api}
      - {op: replace, path: /spec/template/spec/containers/0/resources/requests/cpu, value: 500m}
`
	file := func(spec, target, patch string) string {
		return "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata: {name: apps, namespace: flux-system}\n" +
			"spec:" + spec + "\n  patches:\n  - target: {" + target + "}\n    patch: |" + patch
	}
	for name, tt := range map[string]struct {
		spec, target string
		want         []string
	}{
		"the workload":                      {"", "kind: Deployment, name: api", nil},
		"in its namespace":                  {"", "kind: Deployment, name: api, namespace: default", nil},
		"in the namespace of all":           {"\n  targetNamespace: default", "kind: Deployment, name: api, namespace: any.*", nil},
		"in every namespace of a pattern":   {"", "kind: Deployment, name: api, namespace: default|billing", []string{"Deployment//api"}},
		"another namespace of all, however": {"\n  targetNamespace: billing", "kind: Deployment, name: api, namespace: default", []string{"Deployment/billing/api"}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, patch := range []string{strategic, operations} {
				req := baseRequest(autoscalingv1alpha1.WriteBackTypeFluxKustomization, "a.yaml", "")
				req.Updates = cpuUpdate("300m")
				assert.Equal(t, tt.want, others(t, req, map[string]string{"a.yaml": file(tt.spec, tt.target, patch)}))
			}
		})
	}
	t.Run("a patch that is added", func(t *testing.T) {
		for _, namespace := range []string{"default", "shop"} {
			req := baseRequest(autoscalingv1alpha1.WriteBackTypeFluxKustomization, "a.yaml", "")
			req.Target.Name, req.Target.Namespace, req.Updates = "api.v2", namespace, cpuUpdate("300m")
			assert.Empty(t, others(t, req, map[string]string{"a.yaml": file("", "kind: Deployment, name: web", strategic)}), namespace)
		}
	})
	t.Run("something else", func(t *testing.T) {
		// The writer only changes patches of the workload, so this compares files.
		req := baseRequest(autoscalingv1alpha1.WriteBackTypeFluxKustomization, "a.yaml", "")
		own := strings.Replace(strategic, "not-used, namespace: ignored", "api", 1)
		for target, want := range map[string]OtherObject{
			"kind: Deployment, name: secret":                         {Kind: "Deployment", Name: "secret"},
			"kind: Deployment, name: secret, namespace: billing":     {Kind: "Deployment", Name: "secret", Namespace: "billing"},
			"kind: Deployment, name: secret, namespace: 'default|b'": {Kind: "Deployment", Name: "secret"},
			"kind: Deployment, name: .*":                             {Kind: "Deployment", Name: ".*"},
			"kind: Deployment":                                       {Kind: "Deployment"},
			"labelSelector: a=b":                                     {},
		} {
			// The first patch is for the workload and has no namespace, which says nothing about the other.
			before := file("", "kind: Deployment, name: api", own) + "  - target: {" + target + "}\n    patch: |" + own + "  - patch: |" + own
			edits, err := req.editsOf(map[string][]byte{"a.yaml": []byte(before)},
				[]provider.FileChange{{Path: "a.yaml", Content: []byte(strings.ReplaceAll(before, "500m", "300m"))}})
			require.NoError(t, err)
			require.Len(t, edits, 3)
			assert.Nil(t, edits[0].OtherObject)
			assert.Equal(t, &want, edits[1].OtherObject, target)
			assert.Nil(t, edits[2].OtherObject)
		}
	})
}

// TestRequest_Owns has autoscalers that don't say in Git what they scale.
func TestRequest_Owns(t *testing.T) {
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
	req.VPABounds = map[string]map[string]writer.VPABounds{"bounds": {}}
	req.Autoscaler = &AutoscalerEdit{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "scaler"}
	for s, want := range map[writer.EditedObject]bool{
		{Kind: "VerticalPodAutoscaler", Name: "bounds"}:                         true,
		{Kind: "VerticalPodAutoscaler", Name: "scaler"}:                         false,
		{Kind: "HorizontalPodAutoscaler", Name: "scaler"}:                       true,
		{Kind: "HorizontalPodAutoscaler", Name: "scaler", Namespace: "billing"}: false,
	} {
		assert.Equal(t, want, req.owns(&writer.Subject{EditedObject: s}), s)
	}
}
