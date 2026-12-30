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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// The values of these files are those of rawExample and helmExample.
const (
	releaseExample = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: api
spec:
  values:
    api:
      resources:
        requests:
          cpu: 500m # keep me
          memory: 1Gi
        limits:
          memory: 1Gi
    agent:
      resources: {}
`
	valuesExample = `apiVersion: v1
kind: ConfigMap
metadata:
  name: api-values
data:
  values.yaml: |
    # Sized by hand
    api:
      resources:
        requests:
          cpu: 500m # keep me
          memory: 1Gi
        limits:
          memory: 1Gi
`
	patchesExample = `apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: apps
spec:
  patches:
  - patch: |
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: api
      spec:
        template:
          spec:
            containers:
            - name: api
              resources:
                requests:
                  cpu: 500m # keep me
                  memory: 1Gi
                limits:
                  memory: 1Gi
`
)

type fluxCase struct {
	typ       autoscalingv1alpha1.WriteBackType
	file      string
	configMap *autoscalingv1alpha1.FluxValuesConfigMap
	paths     map[string]string
}

func (c fluxCase) apply(r *Request) {
	if c.configMap != nil {
		r.Flux = &autoscalingv1alpha1.FluxWriteBack{ValuesConfigMap: c.configMap}
	}
	if c.paths != nil {
		r.HelmValuePath, r.ContainerPaths, r.Containers = "", c.paths, []string{"api", "agent"}
	}
}

var fluxCases = map[string]fluxCase{
	"HelmRelease": {typ: autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, file: releaseExample},
	"HelmRelease, several containers": {typ: autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, file: releaseExample,
		paths: map[string]string{"api": "api.resources", "agent": "agent.resources"}},
	"ConfigMap": {typ: autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, file: valuesExample,
		configMap: &autoscalingv1alpha1.FluxValuesConfigMap{Name: "api-values"}},
	"Kustomization": {typ: autoscalingv1alpha1.WriteBackTypeFluxKustomization, file: patchesExample},
	"helm, several containers": {typ: autoscalingv1alpha1.WriteBackTypeHelm, file: helmExample,
		paths: map[string]string{"api": "api.resources", "agent": "agent.resources"}},
}

func TestApplyFlux(t *testing.T) {
	for name, tt := range fluxCases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			p := fake.New("main", map[string]string{correctionPath: tt.file})
			req := baseRequest(tt.typ, correctionPath, "api.resources")
			tt.apply(&req)
			for i, cpu := range []string{"150m", "150m", "180m"} {
				req.Updates = cpuUpdate(cpu)
				res, err := Apply(ctx, p, req)
				require.NoError(t, err)
				assert.Equal(t, []Outcome{OutcomeCreated, OutcomeUnchanged, OutcomeUpdated}[i], res.Outcome)
				got, _ := p.File(req.Branch, correctionPath)
				assert.Equal(t, strings.Replace(tt.file, "500m", cpu, 1), got)
			}
			assert.Len(t, p.PullRequests(), 1)
		})
	}
}

// TestCorrectOpenFlux: an open pull request that takes memory from a container
// that ran out of it is corrected, as for the other types.
func TestCorrectOpenFlux(t *testing.T) {
	for name, tt := range fluxCases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			p, req := openShrinking(t, tt.typ, tt.file, tt.apply)
			shrunk, _ := p.File(req.Branch, correctionPath)
			assert.Equal(t, strings.NewReplacer("500m", "250m", "1Gi", "512Mi").Replace(tt.file), shrunk)
			require.True(t, OpenLowers(req))

			res, err := CorrectOpen(ctx, p, req, describe)
			require.NoError(t, err)
			assert.Equal(t, OutcomeUpdated, res.Outcome)
			assert.Len(t, res.Shortfall.Corrected, 2)
			assert.Empty(t, res.Shortfall.Kept)
			got, _ := p.File(req.Branch, correctionPath)
			assert.Equal(t, strings.Replace(tt.file, "500m", "250m", 1), got, "only the memory is set back")

			// A new analysis of another value doesn't lower it again.
			req.Updates = nil
			res, err = Apply(ctx, p, req)
			require.NoError(t, err)
			assert.Equal(t, OutcomeUnchanged, res.Outcome)
		})
	}
}

// TestCorrectOpenOtherContainer: with a path for each container, a shortfall of
// one says nothing about the values of another.
func TestCorrectOpenOtherContainer(t *testing.T) {
	c := fluxCases["HelmRelease, several containers"]
	p, req := openShrinking(t, c.typ, c.file, c.apply)
	req.Live["agent"] = resources("1", "4Gi", "4Gi")
	req.Live["other"] = resources("1", "4Gi", "4Gi")
	req.NoShrink = map[string]NoShrink{"agent": {Memory: "it was OOM-killed"}, "other": {Memory: "it was OOM-killed"}}
	assert.False(t, OpenLowers(req))
	res, err := CorrectOpen(context.Background(), p, req, describe)
	require.NoError(t, err)
	assert.Equal(t, OutcomeUnchanged, res.Outcome)
}

func TestContainerPaths(t *testing.T) {
	agent := writer.ResourceUpdate{ContainerName: "agent", Requests: &writer.ResourceValues{CPU: q("10m")}}
	for name, tt := range map[string]struct {
		mutate func(*Request)
		want   string
	}{
		"container without a path": {func(r *Request) { r.Updates = append(r.Updates, agent) },
			"spec.writeBack.containers has no path for agent; add one, or list the container in spec.excludeContainers"},
		"container without an update": {mutate: func(r *Request) { r.Containers = append(r.Containers, "agent") }},
		"both":                        {func(r *Request) { r.HelmValuePath = "resources" }, "not both"},
		"same path":                   {func(r *Request) { r.ContainerPaths["agent"] = "api.resources" }, "the containers agent and api have the same path api.resources"},
		"neither":                     {func(r *Request) { r.ContainerPaths = nil }, "helmValuePath is required for"},
		"path for several": {func(r *Request) {
			r.ContainerPaths, r.HelmValuePath, r.Containers = nil, "api.resources", []string{"api", "agent"}
		}, "set spec.writeBack.containers with a path for each"},
	} {
		for typ, file := range map[autoscalingv1alpha1.WriteBackType]string{
			autoscalingv1alpha1.WriteBackTypeHelm: helmExample, autoscalingv1alpha1.WriteBackTypeFluxHelmRelease: releaseExample,
		} {
			t.Run(string(typ)+"/"+name, func(t *testing.T) {
				p := fake.New("main", map[string]string{correctionPath: file})
				req := baseRequest(typ, correctionPath, "")
				req.ContainerPaths, req.Updates = map[string]string{"api": "api.resources"}, cpuUpdate("150m")
				tt.mutate(&req)
				_, err := Apply(context.Background(), p, req)
				if tt.want == "" {
					require.NoError(t, err)
					return
				}
				require.ErrorContains(t, err, tt.want)
				assert.Empty(t, p.Calls, "no Git call may happen")
			})
		}
	}
}

// TestFluxKeepsLiveValues: a container of an operator keeps the values it runs
// with, because the first value replaces the operator's defaults.
func TestFluxKeepsLiveValues(t *testing.T) {
	const file = "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: search\nspec:\n  values:\n    nodeSets:\n    - name: hot\n"
	p := fake.New("main", map[string]string{definedPath: file})
	req := definedRequest(t, autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, "nodeSets[name=hot].resources")
	res, err := Apply(context.Background(), p, req)
	require.NoError(t, err)
	got, _ := p.File(req.Branch, definedPath)
	assert.Equal(t, file+"      resources:\n        requests:\n          cpu: 500m\n          memory: 2Gi\n        limits:\n          memory: 2Gi\n", got)
	assert.Contains(t, res.PR.Body, "### About this file")
	assert.Contains(t, res.PR.Body, "keeps `requests.memory: 2Gi`, `limits.memory: 2Gi`")
}
