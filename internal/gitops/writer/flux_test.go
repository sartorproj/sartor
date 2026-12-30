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
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const helmRelease = `# Managed by the platform team
apiVersion: v1
kind: Namespace
metadata: {name: apps}
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: api
  namespace: apps
spec:
  interval: 10m   # default
  chart:
    spec: {chart: api, version: "1.x"}
  values:
    image: 'api'

    resources:
      requests:
        cpu: 500m # reviewed
        memory: "1Gi"
    agent:
      enabled: yes
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: web
  namespace: apps
spec:
  interval: 5m
`

const valuesConfigMap = `apiVersion: v1
kind: ConfigMap
metadata:
  name: api-values
  namespace: apps
  labels: {reconcile.fluxcd.io/watch: Enabled}
data:
  # The values of the chart
  values.yaml: |
    image: api
    # Sized by hand
    resources:
      requests:
        cpu: 500m   # reviewed

        memory: 1Gi

    replicas: 2
  other.yaml: |
    resources: {requests: {cpu: 1}}
`

// replaced changes parts of a text that each occur exactly once, so that a test
// shows that everything else is unchanged.
func replaced(t *testing.T, text string, pairs ...string) string {
	t.Helper()
	for i := 0; i < len(pairs); i += 2 {
		require.Equal(t, 1, strings.Count(text, pairs[i]), "%q", pairs[i])
		text = strings.Replace(text, pairs[i], pairs[i+1], 1)
	}
	return text
}

func cpuOf(container, cpu string) []ResourceUpdate {
	return []ResourceUpdate{{ContainerName: container, Requests: &ResourceValues{CPU: qty(cpu)}}}
}

func api(path string) FluxRelease { return FluxRelease{Name: "api", Values: ValuePaths{Path: path}} }

func apiMap() FluxRelease {
	return FluxRelease{ConfigMap: "api-values", Values: ValuePaths{Path: "resources"}}
}

func TestUpdateHelmRelease(t *testing.T) {
	full := []ResourceUpdate{{
		ContainerName: "api",
		Requests:      &ResourceValues{CPU: qty("250m"), Memory: qty("512Mi")},
		Limits:        &ResourceValues{Memory: qty("768Mi")},
	}}
	for name, tt := range map[string]struct {
		file    string
		release FluxRelease
		updates []ResourceUpdate
		// changes are pairs of old and new text.
		changes []string
		note    string
	}{
		"not the first document": {
			file: helmRelease, release: api("resources"), updates: full,
			changes: []string{"cpu: 500m # reviewed", "cpu: 250m # reviewed", "memory: \"1Gi\"\n", "memory: \"512Mi\"\n      limits:\n        memory: 768Mi\n"},
		},
		"windows line ends": {
			file: strings.ReplaceAll(helmRelease, "\n", "\r\n"), release: api("resources"), updates: full,
			changes: []string{"cpu: 500m # reviewed", "cpu: 250m # reviewed", "memory: \"1Gi\"\r\n", "memory: \"512Mi\"\r\n      limits:\r\n        memory: 768Mi\r\n"},
		},
		"old version v2beta1": {
			file: strings.ReplaceAll(helmRelease, "fluxcd.io/v2", "fluxcd.io/v2beta1"), release: api("resources"), updates: cpuOf("api", "250m"),
			changes: []string{"cpu: 500m", "cpu: 250m"},
		},
		"old version v2beta2": {
			file: strings.ReplaceAll(helmRelease, "fluxcd.io/v2", "fluxcd.io/v2beta2"), release: api("resources"), updates: cpuOf("api", "250m"),
			changes: []string{"cpu: 500m", "cpu: 250m"},
		},
		"missing parent": {
			file: helmRelease, release: api("agent.sidecar.resources"), updates: cpuOf("agent", "50m"),
			changes: []string{"      enabled: yes\n", "      enabled: yes\n      sidecar:\n        resources:\n          requests:\n            cpu: 50m\n"},
			note:    "had no `agent.sidecar.resources`",
		},
		"no values": {
			file: helmRelease, release: FluxRelease{Name: "web", Values: ValuePaths{Path: "resources"}}, updates: cpuOf("web", "50m"),
			changes: []string{"  interval: 5m\n", "  interval: 5m\n  values:\n    resources:\n      requests:\n        cpu: 50m\n"},
			note:    "Check that the chart reads this path",
		},
		"variable elsewhere": {
			file: strings.Replace(helmRelease, "'api'", "${IMAGE}", 1), release: api("resources"), updates: cpuOf("api", "250m"),
			changes: []string{"cpu: 500m", "cpu: 250m"},
		},
		"plain valuesFrom": {
			file:    strings.Replace(helmRelease, "  values:\n", "  valuesFrom:\n  - {kind: Secret, name: api}\n  - {kind: ConfigMap, name: api, valuesKey: tag, targetPath: image.tag}\n  values:\n", 1),
			release: api("resources"), updates: cpuOf("api", "250m"),
			changes: []string{"cpu: 500m", "cpu: 250m"},
		},
		"postRenderers": {
			file:    strings.Replace(helmRelease, "  values:\n", "  postRenderers:\n  - kustomize:\n      patches:\n      - patch: '[{op: add, path: /spec/template/spec/containers/0/resources, value: {}}]'\n  values:\n", 1),
			release: api("resources"), updates: cpuOf("api", "250m"),
			changes: []string{"cpu: 500m", "cpu: 250m"},
			note:    "`spec.postRenderers`",
		},
		"several containers": {
			file:    helmRelease,
			release: FluxRelease{Name: "api", Values: ValuePaths{Containers: map[string]string{"api": "resources", "agent": "agent.resources"}}},
			updates: append(cpuOf("agent", "20m"), cpuOf("api", "250m")...),
			changes: []string{"cpu: 500m", "cpu: 250m", "      enabled: yes\n", "      enabled: yes\n      resources:\n        requests:\n          cpu: 20m\n"},
			note:    "container `agent`",
		},
		"ConfigMap": {
			file: valuesConfigMap, release: apiMap(), updates: full,
			changes: []string{"cpu: 500m   # reviewed", "cpu: 250m   # reviewed", "memory: 1Gi\n", "memory: 512Mi\n      limits:\n        memory: 768Mi\n"},
			note:    "is not in the file",
		},
		"ConfigMap, windows line ends": {
			file: strings.ReplaceAll(valuesConfigMap, "\n", "\r\n"), release: apiMap(), updates: full,
			changes: []string{"cpu: 500m   # reviewed", "cpu: 250m   # reviewed", "memory: 1Gi\r\n", "memory: 512Mi\r\n      limits:\r\n        memory: 768Mi\r\n"},
		},
		"ConfigMap, other key, flow style": {
			file: valuesConfigMap, updates: cpuOf("api", "250m"),
			release: FluxRelease{ConfigMap: "api-values", ConfigMapKey: "other.yaml", Values: ValuePaths{Path: "resources"}},
			changes: []string{"{requests: {cpu: 1}}", "{requests: {cpu: 250m}}"},
		},
		"ConfigMap, new last key without a final newline": {
			file: strings.TrimSuffix(valuesConfigMap, "\n"), updates: cpuOf("api", "250m"),
			release: FluxRelease{ConfigMap: "api-values", ConfigMapKey: "other.yaml", Values: ValuePaths{Path: "web.resources"}},
			changes: []string{"{requests: {cpu: 1}}", "{requests: {cpu: 1}}\n    web:\n      resources:\n        requests:\n          cpu: 250m"},
		},
		"ConfigMap, folded text": {
			file:    "kind: ConfigMap\nmetadata: {name: api-values} # name\ndata:\n  values.yaml: >\n    # Sized by hand\n\n    resources: {requests: {cpu: 500m}}\n  a: b # last\n",
			release: apiMap(), updates: cpuOf("api", "250m"),
			changes: []string{"500m", "250m"},
		},
		"ConfigMap, double quotes": {
			file:    "kind: ConfigMap\nmetadata: {name: api-values} # name\ndata:\n  values.yaml: \"# \\\"Sized\\\"\\nresources:\\n  requests:\\n    cpu: 500m\\n\"\n  a: b # last\n",
			release: apiMap(), updates: cpuOf("api", "250m"),
			changes: []string{"500m", "250m"},
		},
		"ConfigMap, single quotes": {
			file:    "kind: ConfigMap\nmetadata: {name: api-values} # name\ndata: {values.yaml: '{\"it''s\": 1, \"resources\": {\"requests\": {\"cpu\": \"500m\"}}}', a: b} # last\n",
			release: apiMap(), updates: cpuOf("api", "250m"),
			changes: []string{"500m", "250m"},
		},
		"ConfigMap used in the same file": {
			file:    valuesConfigMap + "---\n" + strings.Replace(helmRelease, "  values:\n    image: 'api'\n\n    resources:\n      requests:\n        cpu: 500m # reviewed\n        memory: \"1Gi\"\n", "  valuesFrom:\n  - {kind: ConfigMap, name: api-values}\n  values:\n", 1),
			release: apiMap(), updates: cpuOf("api", "250m"),
			changes: []string{"cpu: 500m   # reviewed", "cpu: 250m   # reviewed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := UpdateHelmRelease([]byte(tt.file), tt.release, tt.updates)
			require.NoError(t, err)
			assert.Equal(t, replaced(t, tt.file, tt.changes...), string(res.Content))
			if notes := strings.Join(res.Notes, "\n"); tt.note != "" {
				assert.Contains(t, notes, tt.note)
			} else if tt.release.ConfigMap == "" {
				assert.Empty(t, notes)
			}

			for _, u := range tt.updates {
				got, err := ReadHelmRelease(res.Content, tt.release, u.ContainerName)
				require.NoError(t, err)
				assert.True(t, sameValues(merged(got, u), got), "%s has the values", u.ContainerName)
			}
			again, err := UpdateHelmRelease(res.Content, tt.release, tt.updates)
			require.NoError(t, err)
			assert.Equal(t, string(res.Content), string(again.Content), "a second run changes nothing")
		})
	}
}

func TestUpdateHelmReleaseRefuses(t *testing.T) {
	secret := "kind: Secret\nmetadata: {name: api-values}\nstringData:\n  values.yaml: 'resources: {}'\n"
	sameName := strings.Replace(helmRelease, "  name: web\n  namespace: apps\n", "  name: api\n  namespace: other\n", 1)
	from := func(entries string) string {
		return strings.Replace(helmRelease, "  values:\n", "  valuesFrom:\n"+entries+"  values:\n", 1)
	}
	target := func(path string) string {
		return from("  - {kind: Secret, name: sizes, targetPath: '" + path + "'}\n")
	}
	used := valuesConfigMap + "---\n" + from("  - {kind: ConfigMap, name: api-values}\n")
	later := "---\n" + strings.Replace(strings.ReplaceAll(valuesConfigMap, "api-values", "late"), "memory: 1Gi", "memory: 2Gi", 1)
	inlineGone := strings.NewReplacer("        cpu: 500m # reviewed\n", "", "        memory: \"1Gi\"\n", "")
	for name, tt := range map[string]struct {
		file    string
		release FluxRelease
		want    string
	}{
		"several, no name":           {helmRelease, FluxRelease{Values: ValuePaths{Path: "resources"}}, "HelmRelease apps/api, HelmRelease apps/web"},
		"same name, two namespaces":  {sameName, api("resources"), "spec.writeBack.flux.namespace must select one: Namespace apps, HelmRelease apps/api, HelmRelease other/api"},
		"other name":                 {helmRelease, FluxRelease{Name: "db", Values: ValuePaths{Path: "resources"}}, `HelmRelease "db" of helm.toolkit.fluxcd.io not found in the file; it has Namespace apps, HelmRelease apps/api`},
		"other namespace":            {helmRelease, FluxRelease{Name: "api", Namespace: "dev", Values: ValuePaths{Path: "resources"}}, "not found in the file"},
		"values file":                {"resources:\n  requests: {cpu: 1}\n", api("resources"), "For a values file, use write-back type helm"},
		"HelmRelease of another API": {strings.ReplaceAll(helmRelease, "helm.toolkit.fluxcd.io/v2", "helm.fluxcd.io/v1"), api("resources"), "not found in the file"},
		"unknown version":            {strings.ReplaceAll(helmRelease, "fluxcd.io/v2", "fluxcd.io/v3"), api("resources"), "has the version v3, which is not known; known are v2, v2beta2, v2beta1"},
		"missing list item":          {helmRelease, api("workers[name=a].resources"), "Items of a list are not added"},
		"value is a variable":        {strings.Replace(helmRelease, "500m", "${CPU}", 1), api("resources"), `the value of cpu is "${CPU}": it comes from a variable`},
		"variable with a default":    {strings.Replace(helmRelease, "500m", "${CPU:=500m}", 1), api("resources"), "it comes from a variable"},
		"resources is a variable":    {strings.Replace(helmRelease, "      enabled: yes", "      resources: ${SIZE}", 1), api("agent.resources"), "it comes from a variable"},
		"no path for the container":  {helmRelease, FluxRelease{Name: "api", Values: ValuePaths{Containers: map[string]string{"web": "resources"}}}, "container api has no path in spec.writeBack.containers"},
		"values with an anchor":      {strings.Replace(helmRelease, "    resources:\n", "    copy: *r\n    resources: &r\n", 1), api("resources"), "unknown anchor"},
		"values used elsewhere":      {replaced(t, helmRelease, "    resources:\n", "    resources: &r\n", "      enabled: yes\n", "      resources: *r\n"), api("resources"), "spec.values.resources is used in other places of the file as *r"},
		"values are an alias":        {replaced(t, helmRelease, "    resources:\n", "    resources: &r\n", "      enabled: yes\n", "      resources: *r\n"), api("agent.resources"), "spec.values.agent.resources is the YAML alias *r"},
		"values from a merge key":    {replaced(t, helmRelease, "    resources:\n", "    base: &b {resources: {}}\n    resources:\n", "      enabled: yes\n", "      <<: *b\n"), api("agent.resources"), "comes from a YAML merge key"},

		"targetPath is the path":        {target("resources"), api("resources"), "valuesFrom sets resources from Secret sizes with targetPath, which always wins"},
		"targetPath is a value":         {target("resources.requests.cpu"), api("resources"), "would have no effect"},
		"targetPath is a parent":        {target("agent"), api("agent.resources"), "would have no effect"},
		"targetPath in a list":          {target("workers[0].resources"), api("workers[name=a].resources"), "would have no effect"},
		"targetPath with an escape":     {target(`a\.b.resources`), FluxRelease{Name: "api", Values: ValuePaths{Path: `[name=x]`}}, "invalid"},
		"ConfigMap not there":           {helmRelease, apiMap(), `ConfigMap "api-values" not found in the file; it has Namespace apps`},
		"Secret":                        {secret, apiMap(), "api-values is a Secret, and Sartor doesn't change Secrets. Set the resources in spec.values"},
		"key not there":                 {valuesConfigMap, FluxRelease{ConfigMap: "api-values", ConfigMapKey: "x", Values: ValuePaths{Path: "resources"}}, `has no text "x" in data; it has values.yaml, other.yaml`},
		"immutable":                     {valuesConfigMap + "immutable: true\n", apiMap(), "is immutable"},
		"binaryData":                    {"kind: ConfigMap\nmetadata: {name: api-values}\nbinaryData: {values.yaml: cmVz}\n", apiMap(), "in binaryData"},
		"text is not YAML":              {"kind: ConfigMap\nmetadata: {name: api-values}\ndata: {values.yaml: 'a: b: c'}\n", apiMap(), "key values.yaml: failed to parse YAML"},
		"text with a variable":          {strings.Replace(valuesConfigMap, "500m", "${CPU}", 1), apiMap(), "it comes from a variable"},
		"two ConfigMaps":                {valuesConfigMap + "---\n" + strings.Replace(valuesConfigMap, "namespace: apps", "namespace: dev", 1), apiMap(), "several ConfigMaps"},
		"inline values win":             {used, apiMap(), "spec.values of HelmRelease api also sets resources.requests.cpu and wins"},
		"later ConfigMap wins":          {valuesConfigMap + later + "---\n" + inlineGone.Replace(from("  - {kind: ConfigMap, name: api-values}\n  - {kind: ConfigMap, name: late}\n")), apiMap(), "ConfigMap late, which HelmRelease api reads later also sets resources.requests.cpu"},
		"ConfigMap with targetPath":     {valuesConfigMap + "---\n" + from("  - {kind: ConfigMap, name: api-values, targetPath: raw}\n"), apiMap(), "as the single value raw"},
		"ConfigMap, other targetPath":   {valuesConfigMap + "---\n" + inlineGone.Replace(from("  - {kind: ConfigMap, name: api-values}\n  - {kind: Secret, name: s, targetPath: resources.limits}\n")), apiMap(), "with targetPath, which always wins"},
		"ConfigMap text with an anchor": {"kind: ConfigMap\nmetadata: {name: api-values}\ndata: {values.yaml: &v 'resources: {}', b: *v}\n", apiMap(), "data.values.yaml is used in other places"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := UpdateHelmRelease([]byte(tt.file), tt.release, cpuOf("api", "250m"))
			assert.Nil(t, res)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

// TestConfigMapOverrides: a later entry that can't be read is worth a note only.
func TestConfigMapOverrides(t *testing.T) {
	file := valuesConfigMap + "---\n" + strings.NewReplacer(
		"        cpu: 500m # reviewed\n", "",
		"  values:\n", "  valuesFrom:\n  - {kind: ConfigMap, name: api-values}\n  - {kind: Secret, name: tuning}\n  values:\n",
	).Replace(helmRelease)
	res, err := UpdateHelmRelease([]byte(file), apiMap(), cpuOf("api", "250m"))
	require.NoError(t, err)
	assert.Equal(t, []string{"HelmRelease api reads Secret `tuning` after this ConfigMap. Check that it doesn't set the same values, because those would win."}, res.Notes)
}

func TestOverridingTargetPath(t *testing.T) {
	perContainer := ValuePaths{Path: "ignored", Containers: map[string]string{"app": "app.resources", "proxy": "sidecars[name=proxy].resources"}}
	for _, tt := range []struct {
		values  ValuePaths
		targets []string
		want    string
	}{
		{ValuePaths{Path: "resources"}, nil, ""},
		{ValuePaths{Path: "resources"}, []string{"", "image.tag", "resourcesPreset"}, ""},
		{ValuePaths{Path: "resources"}, []string{"image.tag", "resources.limits.memory"}, "resources.limits.memory"},
		{ValuePaths{Path: "web.resources"}, []string{"web"}, "web"},
		{perContainer, []string{"ignored", "sidecars[1].image"}, ""},
		{perContainer, []string{"sidecars[0].resources.limits"}, "sidecars[0].resources.limits"},
	} {
		assert.Equal(t, tt.want, OverridingTargetPath(tt.values, tt.targets), "%v", tt.targets)
	}
}

func TestTargetPathSteps(t *testing.T) {
	for path, want := range map[string]string{
		"a.b":        ".a.b",
		`a\.b.c`:     ".a.b.c",
		"a[0].b":     ".a[0].b",
		"a[1][2]":    ".a[1][2]",
		"broken[0":   ".broken",
		`"quoted".a`: `."quoted".a`,
		"trailing.":  ".trailing",
		`escaped\`:   ".escaped",
	} {
		var got strings.Builder
		for _, s := range targetPathSteps(path) {
			if s.Item {
				fmt.Fprintf(&got, "[%d]", s.Index)
			} else {
				got.WriteString("." + s.Field)
			}
		}
		assert.Equal(t, want, got.String(), path)
	}
}

// TestUpdateHelmReleaseReformats: a change that can't be made in the text is
// still made, and reviewers are told.
func TestUpdateHelmReleaseReformats(t *testing.T) {
	const file = "kind: ConfigMap\nmetadata:   {name: api-values}\ndata:\n    values.yaml: >2\n      resources: {requests: {cpu: 500m}}\n"
	res, err := UpdateHelmRelease([]byte(file), apiMap(), cpuOf("api", "250m"))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(res.Notes, "\n"), "the whole file was formatted again")
	got, err := ReadHelmRelease(res.Content, apiMap(), "api")
	require.NoError(t, err)
	assert.Equal(t, "250m", got.Requests.CPU.String())
}
