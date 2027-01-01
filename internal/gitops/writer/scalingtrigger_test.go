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
)

const (
	forecastName = "sartor-forecast"
	forecastURL  = "http://sartor-forecast.agent.svc:8082/v1/apps/web"
)

const cpuObject = `# Scales the shop
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata: {name: web}
spec:
  scaleTargetRef: {name: web}
  triggers:
  - type: cpu
    metricType: Utilization
    metadata: {value: "70"} # by hand
  # Nothing else for now.
  minReplicaCount: 2
---
kind: Other
`

const kedaPatch = `apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: apps}
spec:
  path: ./apps
  patches:
    - target: {kind: ScaledObject, name: web}
      patch: |
        apiVersion: keda.sh/v1alpha1
        kind: ScaledObject
        metadata: {name: web}
        spec:
          triggers:
            - type: cpu
              metadata: {type: Utilization, value: "70"}
  prune: true
`

func forecastLines(indent string) string {
	return indent + strings.Join([]string{
		"- type: metrics-api", "  name: sartor-forecast", "  metricType: AverageValue", "  metadata:", `    url: "` + forecastURL + `"`,
		"    valueLocation: pods", `    targetValue: "1"`,
	}, "\n"+indent) + "\n"
}

func TestSetTrigger(t *testing.T) {
	configMap := inValuesAt(kedaPlace(), "keda.triggers")
	configMap.Release = &FluxRelease{ConfigMap: "api-values"}
	patch := kedaPlace()
	patch.Kustomization = &FluxKustomization{Name: "apps"}
	const fallback = "  fallback:\n    failureThreshold: 3\n    replicas: 2\n"
	for name, tt := range map[string]struct {
		file     string
		place    AutoscalerPlace
		fallback *int32
		only     bool
		// changes are pairs of old and new text.
		changes []string
	}{
		"manifest": {cpuObject, kedaPlace(), new(int32(2)), true, []string{
			"  # Nothing else for now.\n", forecastLines("  ") + "  # Nothing else for now.\n", "minReplicaCount: 2\n", "minReplicaCount: 2\n" + fallback,
		}},
		"manifest with other triggers": {kedaDoc, kedaPlace(), nil, false, []string{
			"desiredReplicas: \"3\"}\n", "desiredReplicas: \"3\"}\n" + forecastLines("    "),
		}},
		"no new line at the end": {strings.TrimSuffix(kedaDoc, "\n"), kedaPlace(), nil, false, []string{
			"desiredReplicas: \"3\"}", "desiredReplicas: \"3\"}\n" + strings.TrimSuffix(forecastLines("    "), "\n"),
		}},
		"windows line ends": {strings.ReplaceAll(kedaDoc, "\n", "\r\n"), kedaPlace(), nil, false, []string{
			"desiredReplicas: \"3\"}\r\n", "desiredReplicas: \"3\"}\r\n" + strings.ReplaceAll(forecastLines("    "), "\n", "\r\n"),
		}},
		"config map of a helm release": {kedaValues, configMap, nil, true, []string{
			"metadata: {value: \"70\"}\n", "metadata: {value: \"70\"}\n" + forecastLines("        "),
		}},
		"patch of a kustomization": {kedaPatch, patch, new(int32(2)), true, []string{
			"value: \"70\"}\n", "value: \"70\"}\n" + forecastLines("            ") +
				"          fallback:\n            failureThreshold: 3\n            replicas: 2\n",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			have, err := ReadTrigger([]byte(tt.file), tt.place, forecastName)
			require.NoError(t, err)
			assert.Equal(t, TriggerState{Only: tt.only}, have)
			change := TriggerChange{URL: forecastURL, Fallback: tt.fallback}
			res, err := SetTrigger([]byte(tt.file), tt.place, forecastName, change)
			require.NoError(t, err)
			assert.Equal(t, replaced(t, tt.file, tt.changes...), string(res.Content))
			assert.NotContains(t, strings.Join(res.Notes, ""), "formatted")
			have, err = ReadTrigger(res.Content, tt.place, forecastName)
			require.NoError(t, err)
			assert.Equal(t, TriggerState{
				Found: true, URL: forecastURL, Only: tt.only, HasFallback: tt.fallback != nil, Fallback: tt.fallback,
			}, have)
			targets, err := ReadScalingTargets(res.Content, tt.place)
			require.NoError(t, err)
			assert.NotEmpty(t, targets)

			again, err := SetTrigger(res.Content, tt.place, forecastName, change)
			require.NoError(t, err)
			assert.Equal(t, string(res.Content), string(again.Content), "a second time changes nothing")
			moved := TriggerChange{URL: strings.Replace(forecastURL, "agent", "other", 1)}
			other, err := SetTrigger(res.Content, tt.place, forecastName, moved)
			require.NoError(t, err)
			assert.Equal(t, strings.ReplaceAll(string(res.Content), forecastURL, moved.URL), string(other.Content))
			back, err := SetTrigger(res.Content, tt.place, forecastName, TriggerChange{RemoveFallback: tt.fallback != nil})
			require.NoError(t, err)
			assert.Equal(t, strings.TrimSuffix(tt.file, "\n"), strings.TrimSuffix(string(back.Content), "\n"))
		})
	}
}

func TestSetTrigger_InFlowStyle(t *testing.T) {
	file := `{"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject", "metadata": {"name": "web"}, "spec": {"scaleTargetRef": {"name": "web"}, "triggers": [{"type": "cpu", "metadata": {"type": "Utilization", "value": "70"}}]}}`
	res, err := SetTrigger([]byte(file), kedaPlace(), forecastName, TriggerChange{URL: forecastURL, Fallback: new(int32(1))})
	require.NoError(t, err)
	assert.Contains(t, string(res.Content), `{"type": "metrics-api", "name": "sartor-forecast"`)
	assert.Empty(t, res.Notes)
	res, err = SetTrigger(res.Content, kedaPlace(), forecastName, TriggerChange{RemoveFallback: true})
	require.NoError(t, err)
	assert.NotContains(t, string(res.Content), "metrics-api")
	assert.NotContains(t, string(res.Content), "fallback")
	assert.Len(t, res.Notes, 1, "the file was formatted again")
}

func TestSetTrigger_Fallback(t *testing.T) {
	own := strings.Replace(cpuObject, "minReplicaCount: 2\n", "minReplicaCount: 2\n  fallback: {failureThreshold: 5, replicas: 6}\n", 1)
	have, err := ReadTrigger([]byte(own), kedaPlace(), forecastName)
	require.NoError(t, err)
	assert.True(t, have.HasFallback)
	assert.Nil(t, have.Fallback, "somebody else's")

	ours := strings.Replace(own, "failureThreshold: 5", "failureThreshold: 3", 1)
	res, err := SetTrigger([]byte(ours), kedaPlace(), forecastName, TriggerChange{URL: forecastURL, Fallback: new(int32(4))})
	require.NoError(t, err)
	assert.Contains(t, string(res.Content), "fallback: {failureThreshold: 3, replicas: 4}\n")
}

func TestSetTrigger_Refuses(t *testing.T) {
	one := strings.Replace(cpuObject, "  - type: cpu\n    metricType: Utilization\n    metadata: {value: \"70\"} # by hand\n", forecastLines("  "), 1)
	anchor := strings.Replace(cpuObject, "  # Nothing", "  - &a\n    type: metrics-api\n    name: sartor-forecast\n  - *a\n  # Nothing", 1)
	variable := strings.Replace(cpuObject, "  # Nothing", strings.Replace(forecastLines("  "), forecastURL, "${url}", 1)+"  # Nothing", 1)
	for name, tt := range map[string]struct{ file, url, reason string }{
		"no scaled object": {hpaDoc, forecastURL, ReasonAutoscalerNotInGit},
		"no triggers":      {strings.Replace(cpuObject, "triggers", "others", 1), forecastURL, ReasonListNotInFile},
		"last trigger":     {one, "", ReasonNotEditable},
		"twice":            {strings.Replace(one, "  # Nothing", forecastLines("  ")+"  # Nothing", 1), "", ReasonNotEditable},
		"anchors":          {anchor, "", ReasonNotEditable},
		"variable":         {variable, forecastURL, ReasonNotEditable},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := SetTrigger([]byte(tt.file), kedaPlace(), forecastName, TriggerChange{URL: tt.url})
			var reason *TargetsError
			require.ErrorAs(t, err, &reason)
			assert.Equal(t, tt.reason, reason.Reason, "%s", err)
		})
	}
}

func TestSetTrigger_FallbackRefused(t *testing.T) {
	for name, tt := range map[string]struct{ file, want string }{
		"empty fallback": {strings.Replace(cpuObject, "  triggers:", "  fallback:\n  triggers:", 1), "The fallback in the file is empty"},
		"not YAML":       {"a: [", ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := SetTrigger([]byte(tt.file), kedaPlace(), forecastName, TriggerChange{URL: forecastURL, Fallback: new(int32(2))})
			require.ErrorContains(t, err, tt.want)
			_, err = ReadTrigger([]byte("a: ["), kedaPlace(), forecastName)
			require.Error(t, err)
		})
	}
}

// Taking the trigger out works in any style of the file, and leaves the rest.
func TestSetTrigger_RemovesFromOtherStyles(t *testing.T) {
	for name, file := range map[string]string{
		"flow": "apiVersion: keda.sh/v1alpha1\nkind: ScaledObject\nmetadata: {name: web}\nspec: {scaleTargetRef: {name: web}, " +
			"fallback: {failureThreshold: 3, replicas: 2}, triggers: [{type: cpu, metricType: Utilization, metadata: {value: \"70\"}}, {type: metrics-api, name: sartor-forecast, metadata: {url: u}}]}\n",
		"dash on its own line": strings.Replace(cpuObject, "  # Nothing", "  -\n    type: metrics-api\n    name: sartor-forecast\n    metadata: {url: u}\n  # Nothing", 1),
	} {
		t.Run(name, func(t *testing.T) {
			res, err := SetTrigger([]byte(file), kedaPlace(), forecastName, TriggerChange{RemoveFallback: true})
			require.NoError(t, err)
			state, err := ReadTrigger(res.Content, kedaPlace(), forecastName)
			require.NoError(t, err)
			assert.Equal(t, TriggerState{Only: true}, state)
			assert.Contains(t, string(res.Content), `"70"`)
			assert.NotContains(t, string(res.Content), "metrics-api")
		})
	}
}
