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
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

const (
	hpaForAPI = `apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata: {name: api}
spec:
  scaleTargetRef: {kind: Deployment, name: api}
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: 70 # sized by hand
`
	chartWithMetrics = helmValues + `metrics:
  - type: Resource
    resource: {name: cpu, target: {type: Utilization, averageUtilization: 70}}
`
	workloadFile, hpaFile = "apps/api.yaml", "apps/hpa.yaml"
)

func cpuTarget(percent int32, value string) autoscalingv1alpha1.ConversionTarget {
	return autoscalingv1alpha1.ConversionTarget{
		Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "api", Resource: "cpu", RequestBase: q("100m"),
		State:  autoscalingv1alpha1.TargetConverted,
		Before: autoscalingv1alpha1.TargetValue{AverageUtilization: ptr.To(percent)}, After: &autoscalingv1alpha1.TargetValue{AverageValue: q(value)},
	}
}

// converting returns a request that writes the target too.
func converting(req Request, target autoscalingv1alpha1.ConversionTarget) Request {
	req.Updates = cpuUpdate("80m")
	req.Current = map[string]*writer.ResourceValues{"api": {CPU: q("100m")}}
	req.Autoscalers = []autoscalingv1alpha1.DetectedAutoscaler{{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "api", UtilizationResources: []string{"cpu"}}}
	req.Autoscaler = &AutoscalerEdit{
		Kind: target.Kind, Name: target.Name,
		Edits:     []TargetEdit{{From: []writer.ScalingTarget{TargetOf(&target, &target.Before)}, To: TargetOf(&target, target.After)}},
		Converted: &autoscalingv1alpha1.ChangeAutoscaling{Path: req.AutoscalerPath(), Targets: []autoscalingv1alpha1.ConversionTarget{target}},
	}
	return req
}

func inOwnFile() (*fake.Provider, Request) {
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, workloadFile, "")
	req.AutoscalerFile = &autoscalingv1alpha1.AutoscalerWriteBack{Path: hpaFile}
	return fake.New("main", map[string]string{workloadFile: deployment, hpaFile: hpaForAPI}), converting(req, cpuTarget(70, "70m"))
}

// TestApply_ScalingTargets writes the requests and the target in one commit.
func TestApply_ScalingTargets(t *testing.T) {
	_, own := inOwnFile()
	kustomize := own
	kustomize.Type = autoscalingv1alpha1.WriteBackTypeKustomize
	helm := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, workloadFile, "api.resources")
	helm.AutoscalerFile = &autoscalingv1alpha1.AutoscalerWriteBack{HelmValuePath: "metrics"}
	other := helm
	other.AutoscalerFile = &autoscalingv1alpha1.AutoscalerWriteBack{Path: hpaFile}
	release := baseRequest(autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, workloadFile, "api.resources")
	release.Flux = &autoscalingv1alpha1.FluxWriteBack{Name: "api"}
	release.AutoscalerFile = helm.AutoscalerFile
	kustomization := baseRequest(autoscalingv1alpha1.WriteBackTypeFluxKustomization, workloadFile, "")
	kustomization.Flux = &autoscalingv1alpha1.FluxWriteBack{Name: "apps"}
	indented := func(text, by string) string {
		return by + strings.ReplaceAll(strings.TrimSuffix(text, "\n"), "\n", "\n"+by) + "\n"
	}
	target := cpuTarget(70, "70m")
	for name, tt := range map[string]struct {
		req     Request
		files   map[string]string
		in      string
		says    []string
		saysNot string
	}{
		"own file":  {own, map[string]string{workloadFile: deployment, hpaFile: hpaForAPI}, hpaFile, []string{"in `apps/hpa.yaml`"}, "Helm values"},
		"kustomize": {kustomize, map[string]string{workloadFile: deployment, hpaFile: hpaForAPI}, hpaFile, nil, "Helm values"},
		"same file": {
			converting(baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, workloadFile, ""), target),
			map[string]string{workloadFile: deployment + "---\n" + hpaForAPI}, workloadFile, []string{"applied before the target"}, "Helm values",
		},
		"helm values": {converting(helm, target), map[string]string{workloadFile: chartWithMetrics}, workloadFile, []string{"no other workload uses `metrics`"}, "is in `"},
		"release of Flux": {
			converting(release, target), map[string]string{workloadFile: "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {name: api}\nspec:\n  values:\n" + indented(chartWithMetrics, "    ")},
			workloadFile, []string{"no other workload uses `metrics`"}, "is in `",
		},
		"patches of Flux": {
			converting(kustomization, target), map[string]string{workloadFile: "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata: {name: apps}\nspec:\n  patches:\n" +
				"    - patch: |\n" + indented(deployment, "        ") + "    - patch: |\n" + indented(hpaForAPI, "        ")},
			workloadFile, nil, "Helm values",
		},
		"helm values and a manifest": {converting(other, target), map[string]string{workloadFile: helmValues, hpaFile: hpaForAPI}, hpaFile, nil, "Helm values"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			p := fake.New("main", tt.files)
			have, _, err := ReadTargets(ctx, p, tt.req, target.Kind, target.Name)
			require.NoError(t, err)
			require.Len(t, have, 1)
			assert.Equal(t, "70%", have[0].String())

			res, err := Apply(ctx, p, tt.req)
			require.NoError(t, err)
			assert.Equal(t, OutcomeCreated, res.Outcome)
			assert.Equal(t, 1, p.Commits(), "both are in one commit")
			for path, before := range tt.files {
				after, _ := p.File(tt.req.Branch, path)
				if path == workloadFile {
					before = strings.Replace(before, "cpu: 100m", "cpu: 80m", 1)
				}
				if path == tt.in {
					before = strings.Replace(strings.Replace(before, "type: Utilization", "type: AverageValue", 1), "averageUtilization: 70", "averageValue: 70m", 1)
				}
				assert.Equal(t, before, after)
			}
			body := p.Body(res.PR.Number)
			for _, want := range append(tt.says, "### Scaling targets", "| HorizontalPodAutoscaler `api` | cpu | 70% | 70m | 70% of the 100m that", "`utilizationTargets` to `keep`") {
				assert.Contains(t, body, want)
			}
			assert.NotContains(t, body, tt.saysNot)
			assert.NotContains(t, body, "scaling point", "it doesn't move")

			again, err := Apply(ctx, p, tt.req)
			require.NoError(t, err)
			assert.Equal(t, OutcomeUnchanged, again.Outcome)
			assert.Equal(t, 1, p.Commits())
		})
	}
}

// TestApply_ScalingTargetEdited has somebody who edits the target in Git.
func TestApply_ScalingTargetEdited(t *testing.T) {
	ctx := context.Background()
	edited := strings.Replace(hpaForAPI, "averageUtilization: 70", "averageUtilization: 60", 1)

	p, req := inOwnFile()
	p.SetFile("main", hpaFile, edited)
	_, err := Apply(ctx, p, req)
	require.ErrorIs(t, err, ErrTargetEdited)
	assert.ErrorContains(t, err, "60%, and not 70%")
	assert.Zero(t, p.Commits(), "the requests aren't written alone")

	p, req = inOwnFile()
	_, err = Apply(ctx, p, req)
	require.NoError(t, err)
	p.SetFile(req.Branch, hpaFile, edited)
	req.Updates = cpuUpdate("75m")
	_, err = Apply(ctx, p, req)
	require.ErrorIs(t, err, ErrTargetEdited)
	assert.Equal(t, 1, p.Commits())
	assert.NotContains(t, p.Body(1), "75m")
}

// TestApply_ScalingTargetGoesBack takes the target out of an open pull request.
func TestApply_ScalingTargetGoesBack(t *testing.T) {
	ctx := context.Background()
	p, req := inOwnFile()
	res, err := Apply(ctx, p, req)
	require.NoError(t, err)

	to := req.Autoscaler.Edits[0]
	req.Change = &autoscalingv1alpha1.ChangeRecord{PRNumber: res.PR.Number, State: provider.StateOpen, Autoscaling: req.Autoscaler.Converted}
	req.Autoscaler = &AutoscalerEdit{Kind: req.Autoscaler.Kind, Name: "api", Edits: []TargetEdit{{From: []writer.ScalingTarget{to.To}, To: to.From[0]}}}
	req.Updates = nil
	res, err = Apply(ctx, p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeUpdated, res.Outcome)
	hpa, _ := p.File(req.Branch, hpaFile)
	assert.Equal(t, hpaForAPI, hpa)
	workload, _ := p.File(req.Branch, workloadFile)
	assert.Contains(t, workload, "cpu: 80m", "without new values, the requests stay")
	assert.NotContains(t, p.Body(res.PR.Number), "### Scaling targets")
}

// TestCorrectOpen_KeepsScalingTargets corrects a request in an open pull request
// that also converts a target.
func TestCorrectOpen_KeepsScalingTargets(t *testing.T) {
	ctx := context.Background()
	p, req := inOwnFile()
	res, err := Apply(ctx, p, req)
	require.NoError(t, err)
	record := func(cpu string) []autoscalingv1alpha1.ContainerResourcesRecord {
		return []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "api", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Requests: reqs(cpu, "")}}}
	}
	req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": {Requests: reqs("100m", "")}}
	req.NoShrink = map[string]NoShrink{"api": {CPU: "the container was throttled"}}
	req.Change = &autoscalingv1alpha1.ChangeRecord{
		PRNumber: res.PR.Number, PRUrl: res.PR.URL, State: provider.StateOpen, Before: record("100m"), Written: record("80m"), Autoscaling: req.Autoscaler.Converted,
	}
	req.Autoscaler, req.Updates = nil, cpuUpdate("80m")
	res, err = CorrectOpen(ctx, p, req, func(Plan) string { return "" })
	require.NoError(t, err)
	assert.Equal(t, OutcomeUpdated, res.Outcome)
	workload, _ := p.File(req.Branch, workloadFile)
	assert.Equal(t, deployment, workload)
	hpa, _ := p.File(req.Branch, hpaFile)
	assert.Contains(t, hpa, "averageValue: 70m")
	body := p.Body(res.PR.Number)
	assert.Contains(t, body, "### Scaling targets")
	assert.NotContains(t, body, "can be closed", "it still converts the target")
}

func TestReadTargets_Refuses(t *testing.T) {
	helm := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, workloadFile, "api.resources")
	release := baseRequest(autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, workloadFile, "api.resources")
	release.Flux = &autoscalingv1alpha1.FluxWriteBack{Name: "api"}
	missing := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, workloadFile, "")
	missing.AutoscalerFile = &autoscalingv1alpha1.AutoscalerWriteBack{Path: hpaFile}
	for name, tt := range map[string]struct {
		req             Request
		content         string
		reason, message string
	}{
		"no file":               {missing, deployment, writer.ReasonAutoscalerNotInGit, "There is no file apps/hpa.yaml on the branch main."},
		"not in the file":       {baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, workloadFile, ""), deployment, writer.ReasonAutoscalerNotInGit, "no HorizontalPodAutoscaler api"},
		"chart without a place": {helm, helmValues, writer.ReasonAutoscalerNotInGit, "set writeBack.autoscaler.path"},
		"release with percentage": {
			release, "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {name: api}\nspec: {values: {autoscaling: {targetCPU: 70}}}\n",
			writer.ReasonPercentageOnly, "in autoscaling.targetCPU",
		},
		"chart with percentage": {helm, helmValues + "autoscaling: {targetCPUUtilizationPercentage: 70}\n", writer.ReasonPercentageOnly, "in autoscaling.targetCPUUtilizationPercentage"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := ReadTargets(context.Background(), fake.New("main", map[string]string{workloadFile: tt.content}), tt.req, autoscalingv1alpha1.AutoscalerKindHPA, "api")
			var why *writer.TargetsError
			require.ErrorAs(t, err, &why)
			assert.Equal(t, tt.reason, why.Reason)
			assert.Contains(t, why.Message, tt.message)
		})
	}
}
