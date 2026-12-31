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

package writer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

const hpaDoc = `# Reviewed by the platform team
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
---
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: web
spec:
  scaleTargetRef: {apiVersion: apps/v1, kind: Deployment, name: web}
  minReplicas: 2   # one per zone
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: 70 # sized by hand

    - type: ContainerResource
      containerResource:
        name: memory
        container: app
        target: {type: "Utilization", averageUtilization: 80}
    - type: Pods
      pods:
        metric: {name: queue}
        target: {type: AverageValue, averageValue: "30"}
`

const kedaDoc = `apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: web
spec:
  scaleTargetRef:
    name: web
  triggers:
    - type: cpu
      metricType: Utilization # of the request
      metadata:
        value: "70"
    - type: memory
      metadata:
        type: Utilization
        value: "80"
        containerName: app
    - type: cron
      metadata: {timezone: UTC, start: 0 8 * * *, end: 0 18 * * *, desiredReplicas: "3"}
`

const metricValues = `image: web
autoscaling:
  enabled: true
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: 70
resources:
  requests: {cpu: 500m}
`

const kedaValues = `apiVersion: v1
kind: ConfigMap
metadata: {name: api-values}
data:
  values.yaml: |
    # Values of the chart
    keda:
      triggers:
        - type: cpu
          metricType: Utilization
          metadata: {value: "70"}
`

const hpaRelease = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: api}
spec:
  values:
    metrics:
      - type: Resource
        resource:
          name: cpu
          target:
            type: Utilization
            averageUtilization: 70
`

const hpaPatches = `apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: apps}
spec:
  path: ./apps
  patches:
    - target: {kind: HorizontalPodAutoscaler, name: web}
      patch: |
        apiVersion: autoscaling/v2
        kind: HorizontalPodAutoscaler
        metadata: {name: web}
        spec:
          metrics:
            - type: Resource
              resource:
                name: cpu
                target:
                  type: Utilization
                  averageUtilization: 70
`

func hpaPlace() AutoscalerPlace {
	return AutoscalerPlace{Kind: KindHorizontalPodAutoscaler, Name: "web", Namespace: "apps", Workload: ManifestTarget{Kind: "Deployment", Name: "web"}}
}

func kedaPlace() AutoscalerPlace {
	p := hpaPlace()
	p.Kind = KindScaledObject
	return p
}

func inValuesAt(p AutoscalerPlace, path string) AutoscalerPlace {
	p.ValuePath = path
	return p
}

func percentOf(resource, container string, percent int32) ScalingTarget {
	return ScalingTarget{Resource: resource, Container: container, Utilization: percent}
}

func valueOf(resource, container, value string) ScalingTarget {
	return ScalingTarget{Resource: resource, Container: container, Value: qty(value)}
}

func TestSetScalingTargets(t *testing.T) {
	release := inValuesAt(hpaPlace(), "metrics")
	release.Release = ptr.To(FluxRelease{Name: "api"})
	configMap := inValuesAt(kedaPlace(), "keda.triggers")
	configMap.Release = ptr.To(FluxRelease{ConfigMap: "api-values"})
	kustomization := hpaPlace()
	kustomization.Kustomization = &FluxKustomization{Name: "apps"}
	named, unnamed := hpaPlace(), hpaPlace()
	named.Workload.Name = "other"
	unnamed.Name = "prod-web"

	cpu := []ScalingTarget{percentOf("cpu", "", 70)}
	both := []ScalingTarget{percentOf("cpu", "", 70), percentOf("memory", "app", 80)}
	toCPU := []ScalingTarget{valueOf("cpu", "", "350m")}
	hpaCPU := []string{"type: Utilization\n", "type: AverageValue\n", "averageUtilization: 70", "averageValue: 350m"}
	for name, tt := range map[string]struct {
		file   string
		place  AutoscalerPlace
		before []ScalingTarget
		after  []ScalingTarget
		// changes are pairs of old and new text.
		changes []string
	}{
		"hpa": {hpaDoc, hpaPlace(), both, toCPU, hpaCPU},
		"hpa with windows line ends": {
			strings.ReplaceAll(hpaDoc, "\n", "\r\n"), hpaPlace(), both, toCPU,
			[]string{"type: Utilization\r\n", "type: AverageValue\r\n", "averageUtilization: 70", "averageValue: 350m"},
		},
		"hpa found by its name":     {hpaDoc, named, both, toCPU, hpaCPU},
		"hpa found by its workload": {hpaDoc, unnamed, both, toCPU, hpaCPU},
		"one container": {
			hpaDoc, hpaPlace(), both, []ScalingTarget{valueOf("memory", "app", "820Mi")},
			[]string{`{type: "Utilization", averageUtilization: 80}`, `{type: "AverageValue", averageValue: 820Mi}`},
		},
		"whole cores": {
			hpaDoc, hpaPlace(), both, []ScalingTarget{valueOf("cpu", "", "2")},
			[]string{"type: Utilization\n", "type: AverageValue\n", "averageUtilization: 70", "averageValue: 2000m"},
		},
		"scaled object": {
			kedaDoc, kedaPlace(), both, []ScalingTarget{valueOf("cpu", "", "1"), valueOf("memory", "app", "1Gi")},
			[]string{"metricType: Utilization", "metricType: AverageValue", `"70"`, `"1000m"`, "type: Utilization\n        value: \"80\"", "type: AverageValue\n        value: \"1Gi\""},
		},
		"helm values": {metricValues, inValuesAt(hpaPlace(), "autoscaling.metrics"), cpu, toCPU, hpaCPU},
		"helm release": {
			hpaRelease, release, cpu, toCPU, hpaCPU,
		},
		"config map of a helm release": {
			kedaValues, configMap, cpu, toCPU, []string{"metricType: Utilization", "metricType: AverageValue", `"70"`, `"350m"`},
		},
		"patch of a kustomization": {hpaPatches, kustomization, cpu, toCPU, hpaCPU},
	} {
		t.Run(name, func(t *testing.T) {
			have, err := ReadScalingTargets([]byte(tt.file), tt.place)
			require.NoError(t, err)
			require.Len(t, have, len(tt.before))
			for i := range have {
				assert.True(t, have[i].Equal(tt.before[i]), "%s", have[i])
			}
			res, err := SetScalingTargets([]byte(tt.file), tt.place, tt.after)
			require.NoError(t, err)
			assert.Equal(t, replaced(t, tt.file, tt.changes...), string(res.Content))

			again, err := SetScalingTargets(res.Content, tt.place, tt.after)
			require.NoError(t, err)
			assert.Equal(t, string(res.Content), string(again.Content), "a second time changes nothing")
			back, err := SetScalingTargets(res.Content, tt.place, tt.before)
			require.NoError(t, err)
			assert.Equal(t, tt.file, string(back.Content), "the percentage comes back as it was")
		})
	}
}

func TestReadScalingTargets_Refuses(t *testing.T) {
	json6902 := strings.Replace(hpaPatches, hpaPatches[strings.Index(hpaPatches, "        apiVersion"):], `        - op: replace
          path: /spec/metrics/0/resource/target/averageUtilization
          value: 60
`, 1)
	shared := strings.Replace(hpaPatches, "{kind: HorizontalPodAutoscaler, name: web}", "{kind: HorizontalPodAutoscaler}", 1)
	kustomization := hpaPlace()
	kustomization.Kustomization = &FluxKustomization{Name: "apps"}
	release := inValuesAt(hpaPlace(), "metrics")
	release.Release = &FluxRelease{Name: "other"}
	metrics := func(list string) string {
		return "apiVersion: autoscaling/v2\nkind: HorizontalPodAutoscaler\nmetadata: {name: web}\nspec:\n  metrics:\n" + list
	}
	const target = "    - {type: Resource, resource: {name: cpu, target: {type: Utilization, averageUtilization: %s}}}\n"
	cpu := func(value string) string { return strings.Replace(target, "%s", value, 1) }
	for name, tt := range map[string]struct {
		file    string
		place   AutoscalerPlace
		reason  string
		message string
	}{
		"no autoscaler":        {"apiVersion: v1\nkind: Service\nmetadata: {name: web}\n", hpaPlace(), ReasonAutoscalerNotInGit, "it has Service"},
		"another kind":         {hpaDoc, kedaPlace(), ReasonAutoscalerNotInGit, "no ScaledObject web"},
		"another namespace":    {strings.Replace(hpaDoc, "  name: web\nspec", "  name: web\n  namespace: other\nspec", 1), hpaPlace(), ReasonAutoscalerNotInGit, ""},
		"two of them":          {hpaDoc + "---\n" + hpaDoc, hpaPlace(), ReasonAutoscalerNotInGit, "several"},
		"old version":          {strings.Replace(hpaDoc, "autoscaling/v2", "autoscaling/v1", 1), hpaPlace(), ReasonOldAPIVersion, "autoscaling/v2."},
		"no list":              {strings.Split(hpaDoc, "  metrics:")[0], hpaPlace(), ReasonListNotInFile, "spec.metrics"},
		"no value":             {"image: web\n", inValuesAt(hpaPlace(), "autoscaling.metrics"), ReasonListNotInFile, "autoscaling.metrics"},
		"only a percentage":    {"autoscaling: {cpu: 70}\n", inValuesAt(hpaPlace(), "autoscaling.cpu"), ReasonPercentageOnly, "single value"},
		"json patch":           {json6902, kustomization, ReasonListNotInFile, "JSON patch"},
		"patch for all":        {shared, kustomization, ReasonSharedFile, "other autoscalers"},
		"variable":             {metrics(cpu(`"${CPU_TARGET}"`)), hpaPlace(), ReasonNotEditable, "variable"},
		"not a number":         {metrics(cpu("many")), hpaPlace(), ReasonNotEditable, "not a whole number"},
		"two for a resource":   {metrics(cpu("70") + cpu("80")), hpaPlace(), ReasonNotEditable, "two cpu targets"},
		"anchor":               {metrics(strings.Replace(cpu("70"), "target: {", "target: &t {", 1) + "    - {type: ContainerResource, containerResource: {name: cpu, container: app, target: *t}}\n"), hpaPlace(), ReasonNotEditable, "as *t"},
		"value and percent":    {metrics(cpu("70, averageValue: 1")), hpaPlace(), ReasonNotEditable, "and also averageValue"},
		"unknown metric type":  {metrics("    - {type: Odd}\n"), hpaPlace(), ReasonNotEditable, "unknown type"},
		"no resource":          {metrics("    - {type: Resource}\n"), hpaPlace(), ReasonNotEditable, "which resource"},
		"resource variable":    {metrics("    - {type: Resource, resource: {name: \"${R}\"}}\n"), hpaPlace(), ReasonNotEditable, "which resource"},
		"unknown target type":  {metrics("    - {type: Resource, resource: {name: cpu, target: {type: Value, value: 1}}}\n"), hpaPlace(), ReasonNotEditable, `target type "Value"`},
		"not a quantity":       {metrics("    - {type: Resource, resource: {name: cpu, target: {type: AverageValue, averageValue: much}}}\n"), hpaPlace(), ReasonNotEditable, "not a quantity"},
		"list is a mapping":    {metrics("    cpu: 70\n"), hpaPlace(), ReasonListNotInFile, "not a list"},
		"not yaml":             {"a: [\n", hpaPlace(), ReasonNotEditable, ""},
		"values are a list":    {"- a\n", inValuesAt(hpaPlace(), "metrics"), ReasonNotEditable, ""},
		"invalid value path":   {metricValues, inValuesAt(hpaPlace(), "a["), ReasonNotEditable, ""},
		"no release":           {hpaRelease, release, ReasonNotEditable, "other"},
		"trigger without type": {strings.Replace(kedaDoc, "type: cron", "kind: cron", 1), kedaPlace(), ReasonNotEditable, "which type"},
		"no kustomization":     {strings.Replace(hpaPatches, "{name: apps}", "{name: infra}", 1), kustomization, ReasonAutoscalerNotInGit, "apps"},
		"json6902 is later": {
			hpaPatches + "  patchesJson6902:\n    - {target: {kind: HorizontalPodAutoscaler}, patch: [{op: replace, path: /spec/metrics/0, value: {}}]}\n",
			kustomization, ReasonNotEditable, "patchesJson6902",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ReadScalingTargets([]byte(tt.file), tt.place)
			var why *TargetsError
			require.ErrorAs(t, err, &why)
			assert.Equal(t, tt.reason, why.Reason, why.Message)
			assert.Contains(t, why.Message, tt.message)
			_, err = SetScalingTargets([]byte(tt.file), tt.place, []ScalingTarget{valueOf("cpu", "", "350m")})
			require.ErrorAs(t, err, &why)
		})
	}

	_, err := SetScalingTargets([]byte(metricValues), inValuesAt(hpaPlace(), "autoscaling.metrics"), []ScalingTarget{valueOf("memory", "", "1Gi")})
	var why *TargetsError
	require.ErrorAs(t, err, &why)
	assert.Equal(t, ReasonListNotInFile, why.Reason)

	// Other metrics have nothing to do with requests.
	got, err := ReadScalingTargets([]byte(metrics("    - {type: External, external: {}}\n    - {type: Resource, resource: {name: example.com/gpu}}\n"+cpu("70"))), hpaPlace())
	require.NoError(t, err)
	assert.Len(t, got, 1)
}

func TestPercentageValue(t *testing.T) {
	for file, want := range map[string]string{
		"autoscaling: {enabled: true, targetCPUUtilizationPercentage: 80}\n": "autoscaling.targetCPUUtilizationPercentage",
		"web: {hpa: {cpuTargetUtilization: 80}}\n":                           "web.hpa.cpuTargetUtilization",
		"hpa: {targetCPU: 80}\n":                                             "hpa.targetCPU",
		"hpa: {targetCPU: high}\n":                                           "",
		"resources: {cpu: 1}\n":                                              "",
		"- a\n":                                                              "",
	} {
		assert.Equal(t, want, PercentageValue([]byte(file), nil), file)
	}
	assert.Equal(t, "hpa.targetMemory", PercentageValue([]byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {name: api}\nspec: {values: {hpa: {targetMemory: 80}}}\n"),
		&FluxRelease{Name: "api"}))
	assert.Empty(t, PercentageValue([]byte(hpaRelease), &FluxRelease{Name: "other"}))
	assert.Empty(t, PercentageValue([]byte("a: ["), nil))
}
