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
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// others returns what else a write changes, as kind/namespace/name.
func others(t *testing.T, req Request, files map[string]string) (out []string) {
	t.Helper()
	edits, err := Preview(context.Background(), fake.New("main", files), req, false)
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
		"nothing":                               {shared, nil},
		"in another namespace":                  {shared + other("name: secret, namespace: billing"), []string{"Deployment/billing/secret"}},
		"in the same one":                       {placed + other("name: secret, namespace: default"), []string{"Deployment/default/secret"}},
		"without any namespace":                 {shared + other("name: secret"), []string{"Deployment/default/secret"}},
		"without one, unlike the workload":      {placed + other("name: secret"), []string{"Deployment//secret"}},
		"with the same name elsewhere":          {placed + other("name: api, namespace: billing"), []string{"Deployment/billing/api"}},
		"without a name":                        {shared + other("generateName: secret"), []string{"Deployment/default/"}},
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
