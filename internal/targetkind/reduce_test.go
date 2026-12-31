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

package targetkind

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
)

// reduced returns what View reads of a reduced resource after a round trip.
func reduced(t *testing.T, d *Definition, obj *unstructured.Unstructured) (*unstructured.Unstructured, string) {
	t.Helper()
	small := d.Reduce(obj)
	small["apiVersion"], small["kind"] = obj.GetAPIVersion(), obj.GetKind()
	small["metadata"] = map[string]any{"name": obj.GetName(), "namespace": obj.GetNamespace()}
	data, err := json.Marshal(small)
	require.NoError(t, err)
	out := &unstructured.Unstructured{}
	require.NoError(t, out.UnmarshalJSON(data))
	out.SetLabels(obj.GetLabels())
	return out, string(data)
}

// withoutSecrets returns the views with only those fields of the containers that
// Reduce keeps, and with memory settings as Parse sees them.
func withoutSecrets(views []ComponentView) []ComponentView {
	for i := range views {
		for j := range views[i].Containers {
			c := &views[i].Containers[j]
			c.Container = corev1.Container{Name: c.Name, Resources: c.Resources, RestartPolicy: c.RestartPolicy, ResizePolicy: c.ResizePolicy}
			for k := range c.Memory {
				m := &c.Memory[k]
				m.Value = runtimecap.Relevant(runtimecap.Runtime(m.Runtime), m.Value)
			}
		}
	}
	return views
}

func TestReduce_ViewIsTheSame(t *testing.T) {
	r, err := New(Config{})
	require.NoError(t, err)
	seen := 0
	for _, obj := range samples(t) {
		d := r.Lookup(obj.GroupVersionKind().GroupKind())
		if d == nil {
			continue
		}
		seen++
		before := obj.DeepCopy()
		small, data := reduced(t, d, obj)
		assert.Equal(t, before, obj, "the original isn't changed")
		want, wantErr := d.View(obj)
		got, gotErr := d.View(small)
		assert.Equal(t, wantErr, gotErr, obj.GetName())
		assert.Equal(t, withoutSecrets(want), withoutSecrets(got), "%s %s: %s", obj.GetKind(), obj.GetName(), data)
		for _, field := range []string{"env", "image", "command", "args", "storage", "volumes"} {
			assert.NotContains(t, data, `"`+field+`"`, obj.GetName())
		}
	}
	assert.Greater(t, seen, 20)
}

const reduceDefinition = `
definitions:
- name: test
  intermediates:
  - {group: test.io, kind: PodGroup, resource: podgroups, versions: [v1], pods: spec.pods}
  kinds:
  - group: test.io
    kind: Thing
    resource: things
    versions: [v1]
    components:
    - name: "{item.name}"
      forEach: spec.sets
      when: item.enabled
      pods: {createdBy: StatefulSet, name: "{name}-{item.suffix}"}
      replicas: item.count
      podSpec: item.template.spec
      containers:
      - name: main
        when: item.config
        resources: item.template.spec.containers[name=main].resources
        overriddenBy: item.config.resources
        inheritsFrom: spec.defaults
        memorySettings:
        - {runtime: jvm, field: item.config.java}
        - {runtime: jvm, variable: THING_OPTS}
        - {runtime: postgresql, field: spec.parameters.shared_buffers}
    - name: fixed
      pods: {createdBy: Deployment, name: "{name}"}
      templateRef: spec.ref
      podSpec: spec.template
`

func reduceKind(t *testing.T) (*Registry, *Definition) {
	t.Helper()
	c, err := ParseConfig([]byte(reduceDefinition))
	require.NoError(t, err)
	r, err := New(c)
	require.NoError(t, err)
	return r, r.LookupKind("Thing")[0]
}

func TestReduce_KeepsNothingElse(t *testing.T) {
	r, d := reduceKind(t)
	obj := parse(t, `
apiVersion: test.io/v1
kind: Thing
metadata: {name: a, namespace: b, annotations: {secret: secret}}
spec:
  secret: secret
  defaults: {requests: {cpu: 1}, secret: secret}
  parameters: {shared_buffers: 1GB, secret: secret}
  template: {containers: [{name: x, env: [{name: SECRET, value: secret}]}]}
  sets:
  - name: one
    suffix: s1
    enabled: secret
    count: 3
    secret: secret
    config: {java: "-Dpassword=secret -Xmx2g", resources: {limits: {memory: 3Gi}, secret: secret}}
    template:
      secret: secret
      spec:
        serviceAccountName: secret
        initContainers: [{name: init, args: [secret], restartPolicy: Always}]
        containers:
        - {name: side, command: [secret], resources: {claims: [{name: gpu, secret: secret}]}}
        - {name: main, image: secret, resizePolicy: [{resourceName: cpu, restartPolicy: NotRequired, secret: secret}],
           resources: {requests: {cpu: 500m, memory: 1Gi}}}
  - {name: two, suffix: s2, enabled: false, config: {java: 5g}}
  - {name: three, suffix: s3, enabled: {secret: secret}}
`)
	small, data := reduced(t, d, obj)
	assert.NotContains(t, strings.ToLower(data), "secret", data)
	want, err := d.View(obj)
	require.NoError(t, err)
	require.Len(t, want, 3)
	assert.Equal(t, "-Dpassword=secret -Xmx2g", want[0].Containers[1].Memory[0].Value)
	got, err := d.View(small)
	require.NoError(t, err)
	assert.Equal(t, withoutSecrets(want), withoutSecrets(got), data)
	assert.Equal(t, "-Xmx2g", got[0].Containers[1].Memory[0].Value)

	assert.Equal(t, map[string][]runtimecap.Runtime{
		"THING_OPTS": {runtimecap.JVM}, "KAFKA_HEAP_OPTS": {runtimecap.JVM}, "STRIMZI_JAVA_OPTS": {runtimecap.JVM},
	}, r.Variables())
	kinds := make([]string, 0, 2)
	for _, i := range r.Intermediates() {
		kinds = append(kinds, i.Kind)
	}
	assert.Equal(t, []string{"PodGroup", "StrimziPodSet"}, kinds)
}

// A resource that View can't read is one that it can't read afterwards either.
func TestReduce_WrongTypes(t *testing.T) {
	_, d := reduceKind(t)
	for name, spec := range map[string]string{
		"list":            `{sets: secret}`,
		"item":            `{sets: [secret]}`,
		"name":            `{sets: [{name: [secret], suffix: a, enabled: true}]}`,
		"no name":         `{sets: [{suffix: a, enabled: true}]}`,
		"replicas":        `{sets: [{name: a, suffix: a, enabled: true, count: secret}]}`,
		"container list":  `{sets: [{name: a, suffix: a, enabled: true, template: {spec: {containers: secret}}}]}`,
		"container":       `{sets: [{name: a, suffix: a, enabled: true, template: {spec: {containers: [secret]}}}]}`,
		"container name":  `{sets: [{name: a, suffix: a, enabled: true, template: {spec: {containers: [{image: secret}]}}}]}`,
		"object":          `{sets: [{name: a, suffix: a, enabled: true, config: secret}]}`,
		"true":            `{sets: [{name: a, suffix: a, enabled: true, config: true}]}`,
		"resources":       `{defaults: secret, sets: [{name: a, suffix: a, enabled: true, config: {x: 1}}]}`,
		"requests":        `{defaults: {requests: [secret]}, sets: [{name: a, suffix: a, enabled: true, config: {x: 1}}]}`,
		"pod spec":        `{sets: [], template: secret}`,
		"reference":       `{ref: secret}`,
		"empty reference": `{ref: {secret: secret}}`,
	} {
		t.Run(name, func(t *testing.T) {
			obj := parse(t, "apiVersion: test.io/v1\nkind: Thing\nmetadata: {name: a}\nspec: "+spec)
			small, data := reduced(t, d, obj)
			assert.NotContains(t, data, "secret")
			_, wantErr := d.View(obj)
			require.Error(t, wantErr)
			_, gotErr := d.View(small)
			require.Error(t, gotErr, data)
		})
	}
	small, _ := reduced(t, d, parse(t, "apiVersion: test.io/v1\nkind: Thing\nmetadata: {name: a}"))
	assert.NotContains(t, small.Object, "spec")
}

func TestIntermediate_Reduce(t *testing.T) {
	r, _ := reduceKind(t)
	kind, ok := r.Intermediate("PodGroup")
	require.True(t, ok)
	small := kind.Reduce(parse(t, `
apiVersion: test.io/v1
kind: PodGroup
metadata: {name: a}
spec:
  pods:
  - {metadata: {name: secret}, spec: {containers: [{name: a, env: [{name: A, value: secret}], resources: {limits: {cpu: 1}}}]}}
  - {spec: {containers: [{name: a, env: [{name: A, value: secret}]}]}}
`))
	assert.Equal(t, map[string]any{"spec": map[string]any{"pods": []any{
		map[string]any{"spec": map[string]any{"containers": []any{
			map[string]any{"name": "a", "resources": map[string]any{"limits": map[string]any{"cpu": int64(1)}}},
		}}},
		map[string]any{},
	}}}, small)
	specs, err := kind.PodSpecs(&unstructured.Unstructured{Object: small})
	require.NoError(t, err)
	assert.Len(t, specs, 2)
	assert.Equal(t, map[string]any{"spec": map[string]any{"pods": ""}}, kind.Reduce(parse(t, "kind: PodGroup\nspec: {pods: x}")))
	assert.Equal(t, map[string]any{"spec": map[string]any{"pods": []any{}}}, kind.Reduce(parse(t, "kind: PodGroup\nspec: {pods: []}")))
}

func TestVariables_TwoRuntimes(t *testing.T) {
	c, err := ParseConfig([]byte(strings.Replace(reduceDefinition, "{runtime: jvm, variable: THING_OPTS}",
		"{runtime: postgresql, variable: MEMORY}\n        - {runtime: jvm, variable: MEMORY}\n        - {runtime: jvm, variable: MEMORY}", 1)))
	require.NoError(t, err)
	r, err := New(c)
	require.NoError(t, err)
	assert.Equal(t, []runtimecap.Runtime{runtimecap.JVM, runtimecap.PostgreSQL}, r.Variables()["MEMORY"])
}

func TestReducePodSpec_KeepsRequestsOfThePod(t *testing.T) {
	pod := map[string]any{"requests": map[string]any{"cpu": "2"}}
	got := ReducePodSpec(map[string]any{"resources": pod, "hostname": "web", "containers": []any{map[string]any{"name": "app", "image": "web"}}})
	assert.Equal(t, map[string]any{"resources": pod, "containers": []any{map[string]any{"name": "app"}}}, got)
}
