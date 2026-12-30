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
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

const userKafka = `
definitions:
- name: my-kafka
  kinds:
  - group: kafka.strimzi.io
    kind: Kafka
    resource: kafkas
    versions: [v1beta2]
    components:
    - name: zookeeper
      when: spec.zookeeper
      pods: {createdBy: StatefulSet, name: "{name}-zookeeper"}
      containers:
      - {name: zookeeper, resources: spec.zookeeper.resources}
`

var (
	kafkaKind    = schema.GroupKind{Group: "kafka.strimzi.io", Kind: "Kafka"}
	nodePoolKind = schema.GroupKind{Group: "kafka.strimzi.io", Kind: "KafkaNodePool"}
	rabbitKind   = schema.GroupKind{Group: "rabbitmq.com", Kind: "RabbitmqCluster"}
)

func newRegistry(t *testing.T, config string) *Registry {
	t.Helper()
	c, err := ParseConfig([]byte(config))
	require.NoError(t, err)
	r, err := New(c)
	require.NoError(t, err)
	return r
}

func TestPresets(t *testing.T) {
	seen := map[schema.GroupKind]string{}
	for _, s := range Presets() {
		assert.NotEmpty(t, s.Description, s.Name)
		for _, k := range s.Kinds {
			assert.Empty(t, seen[k.GroupKind()], "%s is in two presets", k.GroupKind())
			seen[k.GroupKind()] = s.Name
		}
	}
	assert.Len(t, newRegistry(t, "").Definitions(), len(seen), "every preset is on by default")
}

// Users can copy a preset into their configuration, so it must survive a round trip.
func TestPresets_SameFormatAsDefinitions(t *testing.T) {
	data, err := yaml.Marshal(Config{Definitions: Presets()})
	require.NoError(t, err)
	c, err := ParseConfig(data)
	require.NoError(t, err)
	assert.Equal(t, Presets(), c.Definitions)
	r, err := New(c)
	require.NoError(t, err)
	assert.False(t, r.Lookup(rabbitKind).Preset)
}

func TestRegistry_Override(t *testing.T) {
	r := newRegistry(t, userKafka)
	d := r.Lookup(kafkaKind)
	assert.Equal(t, "my-kafka", d.Set)
	assert.False(t, d.Preset)
	require.Len(t, d.Components, 1, "a definition replaces the preset's as a whole")
	assert.Equal(t, "strimzi", r.Lookup(nodePoolKind).Set, "the other kinds of the preset stay")
}

func TestRegistry_Disable(t *testing.T) {
	r := newRegistry(t, "presets: {strimzi: {enabled: false}, rabbitmq: {enabled: true}, keda: {}}")
	assert.Nil(t, r.Lookup(kafkaKind))
	assert.Nil(t, r.Lookup(nodePoolKind))
	assert.NotNil(t, r.Lookup(rabbitKind))
	assert.NotNil(t, r.Lookup(schema.GroupKind{Group: "keda.sh", Kind: "ScaledJob"}))

	r = newRegistry(t, "presets: {strimzi: {enabled: false}}\n"+userKafka)
	assert.Equal(t, "my-kafka", r.Lookup(kafkaKind).Set, "a definition also works for the kind of a disabled preset")
	assert.Nil(t, r.Lookup(nodePoolKind))
}

func TestRegistry_LookupKind(t *testing.T) {
	r := newRegistry(t, `
definitions:
- name: other
  kinds:
  - {group: example.com, kind: Cluster, resource: clusters, versions: [v1], components: [{name: pods, podSpec: spec.template.spec}]}
`)
	clusters := r.LookupKind("Cluster")
	require.Len(t, clusters, 2)
	assert.Equal(t, "example.com", clusters[0].Group)
	assert.Equal(t, "postgresql.cnpg.io", clusters[1].Group)
	assert.Empty(t, r.LookupKind("Deployment"))
}

func TestConfig_Errors(t *testing.T) {
	// definition returns a configuration with the given fields of a kind.
	definition := func(kind string) string {
		return "definitions:\n- name: mine\n  kinds:\n  - {" + kind + "}\n"
	}
	const valid = "group: example.com, kind: App, resource: apps, versions: [v1]"
	component := func(c string) string { return definition(valid + ", components: [{" + c + "}]") }

	tests := []struct {
		name, config, want string
	}{
		{"unknown preset", "presets: {kafka: {enabled: false}}", "presets.kafka: there is no such preset; the presets are altinity-clickhouse, "},
		{"unknown field", "preset: {}", `unknown field "preset"`},
		{"unknown field of a component", component("name: a, podspec: spec"), `unknown field "definitions[0].kinds[0].components[0].podspec"`},
		{"no name", "definitions:\n- kinds: []", "definitions[0].name: "},
		{"no kinds", "definitions:\n- name: mine\n  kinds: []", "definitions[0].kinds: at least one is required"},
		{"built-in kind", definition("group: apps, kind: Deployment, resource: deployments, versions: [v1], components: [{name: a, podSpec: spec}]"),
			"definitions[0].kinds[0]: Deployment.apps is built in"},
		{"no version", definition("group: example.com, kind: App, resource: apps, components: [{name: a, podSpec: spec}]"), "kinds[0]: versions: at least one"},
		{"group in version", definition("group: example.com, kind: App, resource: apps, versions: [example.com/v1], components: [{name: a, podSpec: spec}]"), "is not an API version"},
		{"resource is a kind", definition("group: example.com, kind: App, resource: App, versions: [v1], components: [{name: a, podSpec: spec}]"), "is not the plural name"},
		{"no components", definition(valid), "kinds[0].components: at least one is required"},
		{"nothing to size", component("name: a"), "kinds[0].components[0].containers: podSpec or containers is required"},
		{"index in a path", component("name: a, podSpec: 'spec.templates[0].spec'"), "components[0].podSpec: invalid path"},
		{"empty step", component("name: a, podSpec: spec..template"), "invalid path"},
		{"leading dot", component("name: a, podSpec: .spec"), "invalid path"},
		{"item without forEach", component("name: a, podSpec: item.spec"), `podSpec: "item.spec" needs forEach`},
		{"item name without forEach", component("name: '{item.name}', podSpec: spec"), "name: {item.…} needs forEach"},
		{"same name for every item", component("name: a, forEach: spec.sets, podSpec: item.spec"), "must have a placeholder such as {item.name}"},
		{"forEach in an item", component("name: '{item.name}', forEach: item.sets, podSpec: item.spec"), `forEach: "item.sets" needs forEach`},
		{"single without forEach", component("name: a, single: true, podSpec: spec"), "single: needs forEach"},
		{"unknown placeholder", component("name: '{nane}', podSpec: spec"), "unknown placeholder {nane}"},
		{"wildcard in a component", component("name: 'a*', podSpec: spec"), "* is only allowed in pods.name"},
		{"wildcard in a container", component("name: a, containers: [{name: '*', resources: spec.resources}]"), "containers[0].name: * is only allowed in pods.name"},
		{"container without field", component("name: a, containers: [{name: b}]"), "containers[0].resources: is required"},
		{"add without a list", component("name: a, containers: [{name: b, resources: spec.b, addToList: true}]"), "containers[0].addToList: needs resources with a list"},
		{"container twice", component("name: a, containers: [{name: b, resources: spec.b}, {name: b, resources: spec.c}]"), `containers[1].name: "b" is used twice`},
		{"component twice", definition(valid + ", components: [{name: a, podSpec: spec.a}, {name: a, podSpec: spec.b}]"), `the name "a" is used twice`},
		{"unknown creator", component("name: a, podSpec: spec, pods: {createdBy: PodSet, name: x}"), `pods.createdBy: "PodSet" must be`},
		{"creator without name", component("name: a, podSpec: spec, pods: {createdBy: StatefulSet}"), "pods.name: is required, the name of the StatefulSet"},
		{"name for a generated one", component("name: a, podSpec: spec, pods: {createdBy: ReplicaSet, name: x}"), "pods.name: only allowed for"},
		{"bad creator name", component("name: a, podSpec: spec, pods: {createdBy: StatefulSet, name: 'A_b'}"), "can't be part of a Kubernetes name"},
		{"jobs without runs", component("name: a, podSpec: spec, pods: {createdBy: Job}"), "runs must be true"},
		{"runs without jobs", definition(valid + ", runs: true, components: [{name: a, podSpec: spec}]"), "runs must be true"},
		{"last runs without runs", definition(valid + ", lastRuns: 5, components: [{name: a, podSpec: spec}]"), "kinds[0].lastRuns: only allowed if runs is true"},
		{"too few last runs", definition(valid + ", runs: true, lastRuns: 2, components: [{name: a, podSpec: spec, pods: {createdBy: Job}}]"), "lastRuns: must be from 3 to 100"},
		{"too many last runs", definition(valid + ", runs: true, lastRuns: 101, components: [{name: a, podSpec: spec, pods: {createdBy: Job}}]"), "lastRuns: must be from 3 to 100"},
		{"unknown runtime", component("name: a, containers: [{name: b, resources: spec.b, memorySettings: [{runtime: ruby, field: spec.c}]}]"), `memorySettings[0].runtime: "ruby" must be jvm or postgresql`},
		{"memory setting without a place", component("name: a, containers: [{name: b, resources: spec.b, memorySettings: [{runtime: jvm}]}]"), "memorySettings[0].field: either field or variable is required"},
		{"memory setting with two places", component("name: a, containers: [{name: b, resources: spec.b, memorySettings: [{runtime: jvm, field: spec.c, variable: C}]}]"), "either field or variable is required"},
		{"bad list of pods", "definitions:\n- name: mine\n  intermediates: [{group: a.b, kind: C, resource: cs, versions: [v1], pods: 'spec[0]'}]\n  kinds: []", "intermediates[0].pods: invalid path"},
		{"kind twice in a definition", "definitions:\n- name: mine\n  kinds:\n" + strings.Repeat("  - {"+valid+", components: [{name: a, podSpec: spec}]}\n", 2), "App.example.com is defined twice"},
		{"kind in two definitions", component("name: a, podSpec: spec") + "- name: other\n  kinds:\n  - {" + valid + ", components: [{name: a, podSpec: spec}]}\n",
			"definitions[1]: App.example.com is already defined in definitions[0]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := ParseConfig([]byte(tt.config))
			if err == nil {
				_, err = New(c)
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

// Every problem is reported at once.
func TestConfig_AllErrors(t *testing.T) {
	c, err := ParseConfig([]byte("presets: {a: {}, b: {}}\ndefinitions:\n- name: mine\n  kinds:\n  - {kind: x}\n"))
	require.NoError(t, err)
	_, err = New(c)
	require.Error(t, err)
	for _, want := range []string{"presets.a", "presets.b", "definitions[0].kinds[0]: kind", "definitions[0].kinds[0].components"} {
		assert.Contains(t, err.Error(), want)
	}
}

func TestNeedsComponent(t *testing.T) {
	r := newRegistry(t, "")
	var needs []string
	for _, d := range r.Definitions() {
		if d.NeedsComponent() {
			needs = append(needs, d.Kind.Kind)
		}
	}
	assert.ElementsMatch(t, []string{"Kafka", "RedisCluster", "RedisReplication", "RedisFailover", "Elasticsearch", "ClickHouseInstallation", "ClickHouseKeeperInstallation"}, needs)
	assert.False(t, r.LookupKind("Rollout")[0].HasOperatorContainers())
	assert.True(t, r.LookupKind("RabbitmqCluster")[0].HasOperatorContainers())
	assert.True(t, Builtin("DaemonSet"))
	assert.False(t, Builtin("Rollout"))
}

func TestMatchName(t *testing.T) {
	tests := []struct {
		pattern, name string
		want          bool
	}{
		{"example-server", "example-server", true},
		{"example-server", "example-server-0", false},
		{"example-server", "my-example-server", false},
		{"chi-example-*", "chi-example-main-0-0", true},
		{"chi-example-*", "chi-example-", false},
		{"chi-example-*", "chi-example2-main-0-0", false},
		{"a.b", "axb", false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, matchName(tt.pattern, tt.name), "%s %s", tt.pattern, tt.name)
	}
}

func TestLoad(t *testing.T) {
	all, err := Load("")
	require.NoError(t, err)
	assert.Len(t, all.Definitions(), len(newRegistry(t, "").Definitions()))

	file := filepath.Join(t.TempDir(), "config.yaml")
	for content, want := range map[string]string{
		"":                                     "",
		"presets: {strimzi: {enabled: false}}": "",
		"presets: {strimzy: {enabled: false}}": "config.yaml: target kinds: ",
		"preset: {}":                           "config.yaml: target kinds: ",
		"presets: [":                           "config.yaml: target kinds: ",
	} {
		require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
		_, err := Load(file)
		if want == "" {
			assert.NoError(t, err, content)
			continue
		}
		assert.ErrorContains(t, err, want, content)
	}
	_, err = Load(file + ".missing")
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.ErrorContains(t, err, "config.yaml.missing")
}

// The installer's role has the permissions for every preset, and only those that
// are read-only.
func TestPresets_Permissions(t *testing.T) {
	data, err := os.ReadFile("../../config/rbac/role.yaml")
	require.NoError(t, err)
	var role rbacv1.ClusterRole
	require.NoError(t, yaml.Unmarshal(data, &role))
	r := newRegistry(t, "")
	want := map[string]bool{}
	for _, d := range slices.Concat(r.Definitions(), slices.Collect(maps.Values(r.intermediates))) {
		want[d.Resource+"."+d.Group] = true
	}
	for _, rule := range role.Rules {
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				if want[resource+"."+group] {
					assert.Equal(t, []string{"get", "list"}, rule.Verbs, resource)
					delete(want, resource+"."+group)
				}
			}
		}
	}
	assert.Empty(t, want, "no permission in internal/controller/target_kinds.go")
}

func TestKind_NeedsComponent(t *testing.T) {
	got := map[string]bool{}
	for _, d := range newRegistry(t, "").Definitions() {
		if d.NeedsComponent() {
			got[d.GroupKind().String()] = true
		}
	}
	assert.Equal(t, map[string]bool{
		"Kafka.kafka.strimzi.io": true, "Elasticsearch.elasticsearch.k8s.elastic.co": true, "RedisCluster.redis.redis.opstreelabs.in": true,
		"RedisFailover.databases.spotahome.com": true, "ClickHouseInstallation.clickhouse.altinity.com": true,
		"ClickHouseKeeperInstallation.clickhouse-keeper.altinity.com": true,
		"RedisReplication.redis.redis.opstreelabs.in":                 true,
	}, got, "a change makes existing Tailorings invalid")
}

func TestIntermediate_PodSpecs(t *testing.T) {
	r := newRegistry(t, "")
	kind, ok := r.Intermediate("StrimziPodSet")
	require.True(t, ok)
	specs, err := kind.PodSpecs(parse(t, "kind: StrimziPodSet\nspec: {pods: [{spec: {containers: [{name: kafka}]}}, {spec: {containers: [{name: kafka}]}}]}"))
	require.NoError(t, err)
	require.Len(t, specs, 2)
	assert.Equal(t, "kafka", specs[0].Containers[0].Name)
	specs, err = kind.PodSpecs(parse(t, "kind: StrimziPodSet\nspec: {}"))
	require.NoError(t, err)
	assert.Empty(t, specs)
	for _, spec := range []string{"spec: {pods: x}", "spec: {pods: [x]}", "spec: {pods: [{spec: {containers: x}}]}"} {
		_, err = kind.PodSpecs(parse(t, "kind: StrimziPodSet\n"+spec))
		assert.Error(t, err, spec)
	}
	_, ok = r.Intermediate("Other")
	assert.False(t, ok)
}

func TestKind_RunsToSize(t *testing.T) {
	for want, k := range map[int]Kind{0: {}, 10: {Runs: true}, 25: {Runs: true, LastRuns: 25}} {
		assert.Equal(t, want, k.RunsToSize())
	}
	r := newRegistry(t, "definitions: [{name: mine, kinds: [{group: example.com, kind: App, resource: apps, versions: [v1], runs: true, lastRuns: 25, "+
		"components: [{name: a, podSpec: spec, pods: {createdBy: Job}}]}]}]")
	assert.Equal(t, 25, r.Lookup(schema.GroupKind{Group: "example.com", Kind: "App"}).RunsToSize())
}
