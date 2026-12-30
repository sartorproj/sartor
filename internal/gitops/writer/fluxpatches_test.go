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
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/sartorproj/sartor/internal/targetkind"
)

const kustomizationHead = `apiVersion: v1
kind: Namespace
metadata: {name: apps}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: apps
  namespace: flux-system
spec:
  interval: 10m   # default
  path: ./apps
`

// The base has two containers in api, and web, which broad targets select too.
const kustomizeBase = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  labels: {tier: back}
spec:
  template:
    spec:
      initContainers:
      - name: proxy
        image: proxy
        restartPolicy: Always
      containers:
      - name: app
        image: app
        resources:
          requests: {cpu: "1", memory: 1Gi}
          limits: {memory: 1Gi}
      - name: agent
        image: agent
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  labels: {tier: back}
spec:
  template:
    spec:
      containers:
      - name: app
        image: app
        resources:
          requests: {cpu: "1", memory: 1Gi}
---
apiVersion: batch/v1
kind: CronJob
metadata:
  name: report
spec:
  jobTemplate:
    spec:
      template:
        spec:
          containers:
          - name: app
            image: app
          - name: agent
            image: agent
---
apiVersion: rabbitmq.com/v1beta1
kind: RabbitmqCluster
metadata:
  name: queue
spec:
  replicas: 3
`

// kustomizeBuild applies the patches of a Kustomization with kustomize, as Flux
// does, and returns the resources by kind and name. It is nil without kustomize.
func kustomizeBuild(t *testing.T, content []byte) map[string]map[string]any {
	t.Helper()
	bin, err := exec.LookPath("kustomize")
	if err != nil {
		if bin, err = filepath.Abs("../../../bin/kustomize"); err == nil {
			_, err = os.Stat(bin)
		}
	}
	if err != nil {
		if os.Getenv("SARTOR_REQUIRE_KUSTOMIZE") != "" {
			t.Fatal(err)
		}
		t.Log("kustomize is not in PATH or bin, so the patches are not built")
		return nil
	}
	f, err := parseYAMLFile(content)
	require.NoError(t, err)
	doc, err := findFluxObject(f, kindKustomization, groupKustomization, "", "")
	require.NoError(t, err)
	var flux struct {
		Spec struct {
			TargetNamespace string `yaml:"targetNamespace"`
			Patches         []any  `yaml:"patches"`
		} `yaml:"spec"`
	}
	require.NoError(t, doc.Decode(&flux))
	out, err := yaml.Marshal(map[string]any{
		"resources": []string{"base.yaml"}, "patches": flux.Spec.Patches, "namespace": flux.Spec.TargetNamespace,
	})
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "base.yaml"), []byte(kustomizeBase), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kustomization.yaml"), out, 0o600))
	built, err := exec.CommandContext(t.Context(), bin, "build", dir).CombinedOutput()
	require.NoError(t, err, "%s", built)

	objects := map[string]map[string]any{}
	dec := yaml.NewDecoder(bytes.NewReader(built))
	for {
		var o map[string]any
		if err := dec.Decode(&o); errors.Is(err, io.EOF) {
			return objects
		} else {
			require.NoError(t, err)
		}
		objects[o["kind"].(string)+"/"+o["metadata"].(map[string]any)["name"].(string)] = o
	}
}

// builtContainers returns the values of the containers in a built workload.
func builtContainers(t *testing.T, o map[string]any) map[string]ResourceUpdate {
	t.Helper()
	var n yaml.Node
	require.NoError(t, n.Encode(o))
	spec := findKey(&n, "spec")
	if job := findKey(findKey(spec, "jobTemplate"), "spec"); job != nil {
		spec = job
	}
	return readPodSpec(findKey(findKey(spec, "template"), "spec"))
}

const (
	strategicPatch = `  patches:
  # Set by the platform team
  - patch: |
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: api
      spec:
        replicas: 3   # reviewed
        template:
          spec:
            containers:
            - name: app # main
              resources:
                requests:
                  cpu: 500m   # measured
`
	placeholderPatch = `  patches:
  - target: {kind: Deployment, name: api}
    patch: |-
      apiVersion: apps/v1
      kind: Deployment
      metadata: {name: any}
      spec: {template: {spec: {containers: [{name: app, resources: {requests: {cpu: 500m}}}]}}}
`
	jsonPatch = `  patches:
  - patch: |
      # tuned
      - op: test
        path: /spec/template/spec/containers/0/name
        value: app
      - op: replace
        path: /spec/template/spec/containers/0/resources/requests/cpu
        value: 500m # by hand
      - {op: add, path: /spec/template/spec/containers/0/resources/limits, value: {memory: 2Gi}}
    target:
      kind: Deployment
      name: api
`
	broadPatch = `  patches:
  - patch: |
      - {op: add, path: /spec/template/spec/containers/0/resources, value: {requests: {cpu: 300m}}}
    target: {kind: Deployment, labelSelector: tier=back}
`
	replicasPatch = `  patches:
  - target: {kind: Deployment, name: api}
    patch: |
      - {op: add, path: /spec/replicas, value: 2}
`
)

func addedPatch(name, target, list, values string) string {
	return `  - patch: |
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: ` + name + `
      spec:
        template:
          spec:
            ` + list + `:
              - name: ` + values + `    target:
      kind: Deployment
      name: ` + name + target
}

const (
	appCPU = `app
                resources:
                  requests:
                    cpu: 250m
`
	orDefault = "\n      namespace: apps|default\n"
)

func TestUpdateFluxKustomization(t *testing.T) {
	apiTarget := ManifestTarget{Kind: "Deployment", Name: "api", Namespace: "apps"}
	single := FluxKustomization{Name: "apps", OnlyContainer: "app"}
	added := addedPatch("api", orDefault, "containers", appCPU)
	second := strings.TrimPrefix(broadPatch, "  patches:\n")
	for name, tt := range map[string]struct {
		file    string
		flux    FluxKustomization
		target  *ManifestTarget
		updates []ResourceUpdate
		// changes are pairs of old and new text, and added is new at the end.
		changes []string
		added   string
		skipped []string
	}{
		"strategic merge": {
			file: strategicPatch, updates: cpuOf("app", "250m"),
			changes: []string{"cpu: 500m", "cpu: 250m"},
		},
		"strategic merge, windows line ends": {
			file:    strings.ReplaceAll(strategicPatch, "\n", "\r\n"),
			updates: []ResourceUpdate{{ContainerName: "app", Requests: &ResourceValues{CPU: qty("250m"), Memory: qty("1Gi")}}},
			changes: []string{"cpu: 500m   # measured\r\n", "cpu: 250m   # measured\r\n                  memory: 1Gi\r\n"},
		},
		"strategic merge, container added": {
			file: strategicPatch, updates: cpuOf("agent", "20m"),
			added: "            - name: agent\n              resources:\n                requests:\n                  cpu: 20m\n",
		},
		"native sidecar": {
			file: strategicPatch, updates: []ResourceUpdate{{ContainerName: "proxy", Init: true, Requests: &ResourceValues{CPU: qty("20m")}}},
			added: "            initContainers:\n            - name: proxy\n              resources:\n                requests:\n                  cpu: 20m\n",
		},
		"placeholder name, flow style": {
			file: placeholderPatch, updates: cpuOf("app", "250m"),
			changes: []string{"cpu: 500m", "cpu: 250m"},
		},
		"json patch": {
			file: jsonPatch, updates: []ResourceUpdate{{ContainerName: "app", Requests: &ResourceValues{CPU: qty("250m")}, Limits: &ResourceValues{Memory: qty("1Gi")}}},
			changes: []string{"value: 500m # by hand", "value: 250m # by hand", "memory: 2Gi", "memory: 1Gi"},
		},
		"json patch without a value that is needed": {
			file: jsonPatch, updates: []ResourceUpdate{{ContainerName: "app", Requests: &ResourceValues{Memory: qty("1Gi")}}},
			added: addedPatch("api", orDefault, "containers", strings.Replace(appCPU, "cpu: 250m", "memory: 1Gi", 1)),
		},
		"json patch, other container": {
			file: jsonPatch, updates: cpuOf("agent", "20m"),
			added: addedPatch("api", orDefault, "containers", strings.NewReplacer("app", "agent", "250m", "20m").Replace(appCPU)),
		},
		"json patch, container only known by index": {
			file: strings.Replace(jsonPatch, "op: test", "op: add", 1), updates: cpuOf("app", "250m"), added: added,
		},
		"json patch, only one container": {
			file: "  patches:\n  - target: {kind: Deployment, name: api}\n    patch: '[{\"op\": \"add\", \"path\": \"/spec/template/spec/containers/0/resources\", \"value\": {\"requests\": {\"cpu\": \"500m\"}}}]'\n",
			flux: single, updates: cpuOf("app", "250m"),
			changes: []string{"500m", "250m"},
		},
		"no patches": {
			updates: cpuOf("app", "250m"), added: "  patches:\n" + strings.ReplaceAll("\n"+added, "\n  ", "\n    ")[1:],
		},
		"none of them for resources": {
			file: replicasPatch, updates: cpuOf("app", "250m"), added: added,
		},
		"broad target": {
			file: broadPatch, updates: cpuOf("app", "250m"), added: added,
		},
		"pattern that selects several": {
			file: strings.Replace(strategicPatch, "  - patch: |\n", "  - target: {kind: Deployment, name: \"api|web\"}\n    patch: |\n", 1), updates: cpuOf("app", "250m"), added: added,
		},
		"pattern for others": {
			file: strings.Replace(broadPatch, "labelSelector: tier=back", "name: web.*", 1), updates: cpuOf("app", "250m"), added: added,
		},
		"broad target after the exact one": {
			file: strategicPatch + second, updates: cpuOf("app", "250m"), added: added,
		},
		"exact one after the broad target": {
			file: broadPatch + strings.TrimPrefix(strategicPatch, "  patches:\n"), updates: cpuOf("app", "250m"),
			changes: []string{"cpu: 500m", "cpu: 250m"},
		},
		"the last of two wins": {
			file: strategicPatch + strings.Replace(strings.TrimPrefix(strategicPatch, "  patches:\n"), "500m", "700m", 1), updates: cpuOf("app", "250m"),
			changes: []string{"cpu: 700m", "cpu: 250m"},
		},
		"patch of another workload": {
			file: strings.Replace(strategicPatch, "name: api", "name: web", 1), updates: cpuOf("app", "250m"), added: added,
		},
		"container that is in no patch, from pods": {
			file: strategicPatch, flux: FluxKustomization{SkipMissingContainers: true}, updates: append(cpuOf("app", "250m"), cpuOf("agent", "20m")...),
			changes: []string{"cpu: 500m", "cpu: 250m"}, skipped: []string{"agent"},
		},
		"json patch that replaces the list": {
			file:    strings.Replace(replicasPatch, "path: /spec/replicas, value: 2", "path: /spec/template/spec/containers, value: [{name: app, image: app}]", 1),
			updates: cpuOf("app", "250m"), added: added,
		},
		"json patch that replaces the pod spec": {
			file:    strings.Replace(replicasPatch, "path: /spec/replicas, value: 2", "path: /spec/template/spec, value: {containers: [{name: app, image: app}]}", 1),
			updates: cpuOf("app", "250m"), added: added,
		},
		"json patch that removes the value": {
			file: strategicPatch + "  - target: {kind: Deployment, name: api}\n    patch: '[{\"op\": \"remove\", \"path\": \"/spec/template/spec/containers/0/resources/requests/cpu\"}]'\n",
			flux: single, updates: cpuOf("app", "250m"), added: added,
		},
		"strategic merge that removes the resources": {
			file:    strings.Replace(strategicPatch, "resources:\n                requests:\n                  cpu: 500m   # measured", "resources: null", 1),
			updates: cpuOf("app", "250m"),
			changes: []string{"resources: null", "resources:\n                requests:\n                  cpu: 250m"},
		},
		"json patch with escapes": {
			file:    strings.Replace(replicasPatch, "path: /spec/replicas, value: 2", "path: /metadata/annotations, value: {a~b/c: x}}\n      - {op: replace, path: /metadata/annotations/a~0b~1c, value: y", 1),
			updates: cpuOf("app", "250m"), added: added,
		},
		"target namespace": {
			file: "  targetNamespace: apps\n" + broadPatch, updates: cpuOf("app", "250m"),
			added: addedPatch("api", "\n", "containers", appCPU),
		},
		"namespace default": {
			file: broadPatch, target: &ManifestTarget{Kind: "Deployment", Name: "api", Namespace: "default"}, updates: cpuOf("app", "250m"),
			added: addedPatch("api", "\n      namespace: default\n", "containers", appCPU),
		},
	} {
		t.Run(name, func(t *testing.T) {
			target := apiTarget
			if tt.target != nil {
				target = *tt.target
			}
			head := kustomizationHead
			if strings.Contains(tt.file, "\r\n") {
				head = strings.ReplaceAll(head, "\n", "\r\n")
			}
			file := head + tt.file
			res, err := UpdateFluxKustomization([]byte(file), tt.flux, target, tt.updates)
			require.NoError(t, err)
			assert.Equal(t, replaced(t, file, tt.changes...)+tt.added, string(res.Content))
			assert.Equal(t, tt.skipped, res.Skipped)
			assert.Equal(t, strings.Contains(tt.added, "- patch"), len(res.Notes) > 0, "a new patch is explained: %v", res.Notes)

			got, err := ReadFluxKustomization(res.Content, tt.flux, target)
			require.NoError(t, err)
			before, after := kustomizeBuild(t, []byte(file)), kustomizeBuild(t, res.Content)
			for _, u := range tt.updates {
				if tt.skipped != nil && u.ContainerName == tt.skipped[0] {
					continue
				}
				assert.True(t, sameValues(merged(got[u.ContainerName], u), got[u.ContainerName]), "the patches set %s", u.ContainerName)
				if after != nil {
					built := builtContainers(t, after["Deployment/api"])[u.ContainerName]
					assert.True(t, sameValues(merged(built, u), built), "kustomize gives %s the values", u.ContainerName)
				}
			}
			assert.Equal(t, before["Deployment/web"], after["Deployment/web"], "other workloads don't change")
			assert.Equal(t, before["CronJob/report"], after["CronJob/report"])

			again, err := UpdateFluxKustomization(res.Content, tt.flux, target, tt.updates)
			require.NoError(t, err)
			assert.Equal(t, string(res.Content), string(again.Content), "a second run changes nothing")
			assert.Empty(t, again.Notes)
		})
	}
}

func definition(t *testing.T, group, kind string) *targetkind.Definition {
	t.Helper()
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	d := kinds.Lookup(schema.GroupKind{Group: group, Kind: kind})
	require.NotNil(t, d)
	return d
}

func TestUpdateFluxKustomizationOtherKinds(t *testing.T) {
	report := ManifestTarget{Kind: "CronJob", Name: "report", Namespace: "apps", Definition: definition(t, "batch", "CronJob")}
	queue := ManifestTarget{Kind: "RabbitmqCluster", Name: "queue", Namespace: "apps", Definition: definition(t, "rabbitmq.com", "RabbitmqCluster")}

	t.Run("CronJob", func(t *testing.T) {
		res, err := UpdateFluxKustomization([]byte(kustomizationHead), FluxKustomization{}, report, cpuOf("app", "250m"))
		require.NoError(t, err)
		if built := kustomizeBuild(t, res.Content); built != nil {
			got := builtContainers(t, built["CronJob/report"])
			require.Len(t, got, 2, "the other container stays")
			assert.Equal(t, "250m", got["app"].Requests.CPU.String())
		}
		res, err = UpdateFluxKustomization(res.Content, FluxKustomization{}, report, cpuOf("app", "200m"))
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(res.Content), "- patch"))
		assert.Contains(t, string(res.Content), "cpu: 200m")
	})
	t.Run("custom resource", func(t *testing.T) {
		live := map[string]ResourceUpdate{"rabbitmq": {Limits: &ResourceValues{Memory: qty("2Gi")}}}
		flux := FluxKustomization{Live: live}
		res, err := UpdateFluxKustomization([]byte(kustomizationHead), flux, queue, cpuOf("rabbitmq", "250m"))
		require.NoError(t, err)
		assert.Equal(t, kustomizationHead+`  patches:
    - patch: |
        apiVersion: rabbitmq.com/v1beta1
        kind: RabbitmqCluster
        metadata:
          name: queue
        spec:
          resources:
            requests:
              cpu: 250m
            limits:
              memory: 2Gi
      target:
        group: rabbitmq\.com
        kind: RabbitmqCluster
        name: queue
        namespace: apps|default
`, string(res.Content))
		assert.Contains(t, strings.Join(res.Notes, "\n"), "keeps `limits.memory: 2Gi`")
		if built := kustomizeBuild(t, res.Content); built != nil {
			assert.Equal(t, map[string]any{
				"replicas":  3,
				"resources": map[string]any{"requests": map[string]any{"cpu": "250m"}, "limits": map[string]any{"memory": "2Gi"}},
			}, built["RabbitmqCluster/queue"]["spec"])
		}
		again, err := UpdateFluxKustomization(res.Content, flux, queue, cpuOf("rabbitmq", "300m"))
		require.NoError(t, err)
		assert.Equal(t, replaced(t, string(res.Content), "250m", "300m"), string(again.Content))
	})
	t.Run("custom resource with a list", func(t *testing.T) {
		search := ManifestTarget{Kind: "Elasticsearch", Name: "search", Component: "hot", Definition: definition(t, "elasticsearch.k8s.elastic.co", "Elasticsearch")}
		_, err := UpdateFluxKustomization([]byte(kustomizationHead), FluxKustomization{}, search, cpuOf("elasticsearch", "250m"))
		assert.ErrorContains(t, err, `has no component "hot"`)
	})
}

func TestUpdateFluxKustomizationRefuses(t *testing.T) {
	target := ManifestTarget{Kind: "Deployment", Name: "api", Namespace: "apps"}
	kustomize := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [a.yaml]\n"
	aliased := strings.Replace(strategicPatch, "- patch: |", "- patch: &p |", 1) + "  - {patch: *p, target: {kind: Deployment, name: web}}\n"
	for name, tt := range map[string]struct{ file, want string }{
		"file of kustomize":     {kustomize, "is the configuration of kustomize itself. Use write-back type kustomize"},
		"no Flux resource":      {helmRelease, "Kustomization of kustomize.toolkit.fluxcd.io not found in the file; it has Namespace apps, HelmRelease apps/api"},
		"two Kustomizations":    {kustomizationHead + "---\n" + kustomizationHead, "so spec.writeBack.flux.name must name one"},
		"unreadable patch":      {kustomizationHead + "  patches:\n  - patch: 'a: b: c'\n", "spec.patches[0]: it can't be read, so it is not known what it changes"},
		"invalid pattern":       {kustomizationHead + "  patches:\n  - {patch: '[]', target: {name: 'a('}}\n", "spec.patches[0]: target.name \"a(\" is not a regular expression"},
		"json without a target": {kustomizationHead + "  patches:\n  - patch: '[{op: remove, path: /spec}]'\n", "it is a JSON patch without a target"},
		"no patch":              {kustomizationHead + "  patches:\n  - path: patch.yaml\n", "spec.patches[0]: it has no patch"},
		"not a list":            {kustomizationHead + "  patches: {}\n", "is not a list"},
		"variable":              {kustomizationHead + strings.Replace(strategicPatch, "500m", "${CPU}", 1), "it comes from a variable"},
		"shared patch":          {kustomizationHead + aliased, "spec.patches[0].patch is used in other places of the file as *p"},
		"legacy patches win": {
			kustomizationHead + "  patchesJson6902:\n  - patch:\n    - {op: add, path: /spec/template/spec/containers/0/resources, value: {}}\n    target: {name: api}\n",
			"spec.patchesJson6902 of the Kustomization changes resources, and it is applied after spec.patches",
		},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := UpdateFluxKustomization([]byte(tt.file), FluxKustomization{}, target, cpuOf("app", "250m"))
			assert.Nil(t, res)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

func TestFluxKustomizationV1beta2(t *testing.T) {
	file := strings.Replace(kustomizationHead, "fluxcd.io/v1", "fluxcd.io/v1beta2", 1) + strategicPatch +
		"  patchesJson6902:\n  - {patch: [{op: add, path: /spec/replicas, value: 1}], target: {name: api}}\n"
	res, err := UpdateFluxKustomization([]byte(file), FluxKustomization{}, ManifestTarget{Kind: "Deployment", Name: "api"}, cpuOf("app", "250m"))
	require.NoError(t, err)
	assert.Equal(t, replaced(t, file, "500m", "250m"), string(res.Content))
}
