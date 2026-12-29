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
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// parse reads a resource. Like the API server's JSON, it has int64 numbers.
func parse(t *testing.T, manifest string) *unstructured.Unstructured {
	t.Helper()
	data, err := yaml.YAMLToJSON([]byte(manifest))
	require.NoError(t, err)
	u := &unstructured.Unstructured{}
	require.NoError(t, u.UnmarshalJSON(data))
	return u
}

func samples(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	data, err := os.ReadFile("testdata/samples.yaml")
	require.NoError(t, err)
	docs := splitDocuments(data)
	out := make([]*unstructured.Unstructured, 0, len(docs))
	for _, doc := range docs {
		out = append(out, parse(t, doc))
	}
	return out
}

// containerSummary is a container as "requests/limits", each as "cpu memory".
func containerSummary(c ContainerView) string {
	list := func(l corev1.ResourceList) string {
		value := func(name corev1.ResourceName) string {
			if q, ok := l[name]; ok {
				return q.String()
			}
			return "-"
		}
		return value(corev1.ResourceCPU) + " " + value(corev1.ResourceMemory)
	}
	s := list(c.Resources.Requests) + " / " + list(c.Resources.Limits)
	if c.Init {
		s += " init"
	}
	if c.Sidecar {
		s += " sidecar"
	}
	return s
}

type wantComponent struct {
	createdBy, creator string
	replicas           int64 // -1 when not known
	template           string
	containers         map[string]string
}

// wantSamples are the components of testdata/samples.yaml by kind and name, as
// the manifests say. RabbitMQ's CRD adds defaults on the API server.
var wantSamples = map[string]map[string]wantComponent{
	"Rollout/example": {"pods": {"ReplicaSet", "", 3, "", map[string]string{
		"app": "500m 1Gi / - 2Gi", "agent": "- - / - -", "migrate": "50m - / - - init", "proxy": "- 32Mi / - - sidecar",
	}}},
	"Rollout/by-reference": {"pods": {"ReplicaSet", "", 2, "Deployment/example", nil}},
	"CronJob/example":      {"pods": {"Job", "", -1, "", map[string]string{"report": "1 1Gi / - -"}}},
	"Job/example":          {"pods": {"", "", -1, "", map[string]string{"import": "- - / - 512Mi"}}},
	"ScaledJob/example":    {"pods": {"Job", "", -1, "", map[string]string{"worker": "250m - / - -"}}},
	"Cluster/example":      {"instances": {"", "", 3, "", map[string]string{"postgres": "1 2Gi / - 2Gi"}}},
	"Cluster/no-resources": {"instances": {"", "", 1, "", map[string]string{"postgres": "- - / - -"}}},
	"Pooler/example-pooler": {"pooler": {"Deployment", "example-pooler", 2, "", map[string]string{
		"pgbouncer": "100m 64Mi / - -",
	}}},
	"Pooler/no-template":    {"pooler": {"Deployment", "no-template", -1, "", map[string]string{"pgbouncer": "- - / - -"}}},
	"KafkaNodePool/brokers": {"kafka": {"StrimziPodSet", "example-brokers", 3, "", map[string]string{"kafka": "2 8Gi / - 8Gi"}}},
	"Kafka/example": {
		"entity-operator": {"Deployment", "example-entity-operator", -1, "", map[string]string{
			"topic-operator": "100m 256Mi / - -", "user-operator": "- - / - -",
		}},
		"cruise-control": {"Deployment", "example-cruise-control", -1, "", map[string]string{"cruise-control": "- - / - -"}},
	},
	"Kafka/only-topics": {
		"entity-operator": {"Deployment", "only-topics-entity-operator", -1, "", map[string]string{"topic-operator": "- - / - -"}},
		"extra-metrics":   {"Deployment", "only-topics-extra-metrics", -1, "", map[string]string{"only-topics-extra-metrics": "50m - / - -"}},
		"kafka-exporter": {"Deployment", "only-topics-kafka-exporter", -1, "", map[string]string{
			"only-topics-kafka-exporter": "- - / - 128Mi",
		}},
	},
	"KafkaConnect/example": {"connect": {"StrimziPodSet", "example-connect", 2, "", map[string]string{"example-connect": "- 2Gi / - -"}}},
	"ClickHouseInstallation/example": {"default": {"StatefulSet", "chi-example-*", -1, "", map[string]string{
		"clickhouse": "4 16Gi / - -", "backup": "- - / - -",
	}}},
	"ClickHouseInstallation/no-template": {},
	"ClickHouseKeeperInstallation/example": {"default": {"StatefulSet", "chk-example-*", -1, "", map[string]string{
		"clickhouse-keeper": "- 512Mi / - -",
	}}},
	"Redis/example": {"redis": {"StatefulSet", "example", -1, "", map[string]string{
		"example": "100m - / - -", "redis-exporter": "10m - / - -",
	}}},
	// The leader's own resources replace the common ones as a whole, so its
	// memory is not set.
	"RedisCluster/example": {
		"leader":   {"StatefulSet", "example-leader", 3, "", map[string]string{"example-leader": "200m - / - -"}},
		"follower": {"StatefulSet", "example-follower", -1, "", map[string]string{"example-follower": "100m 128Mi / - 256Mi"}},
	},
	"RedisReplication/example-replication": {
		"redis":    {"StatefulSet", "example-replication", 2, "", map[string]string{"example-replication": "- - / - -"}},
		"sentinel": {"StatefulSet", "example-replication-s", 3, "", map[string]string{"sentinel": "- 64Mi / - -"}},
	},
	"RedisSentinel/example": {"sentinel": {"StatefulSet", "example-sentinel", 3, "", map[string]string{"example-sentinel": "- 64Mi / - -"}}},
	"RedisFailover/example": {
		"redis":    {"StatefulSet", "rfr-example", 3, "", map[string]string{"redis": "100m 100Mi / - -", "redis-exporter": "- - / - -"}},
		"sentinel": {"Deployment", "rfs-example", 3, "", map[string]string{"sentinel": "- - / - -"}},
	},
	"RabbitmqCluster/defaults": {"server": {"StatefulSet", "defaults-server", -1, "", map[string]string{"rabbitmq": "- - / - -"}}},
	"RabbitmqCluster/overridden": {"server": {"StatefulSet", "overridden-server", 3, "", map[string]string{
		"rabbitmq": "1 4Gi / 2 6Gi", "shovel": "50m - / - -",
	}}},
	// ECK's nodeSets[].resources wins value by value.
	"Elasticsearch/example": {
		"masters": {"StatefulSet", "example-es-masters", 3, "", map[string]string{"elasticsearch": "- - / - -"}},
		"data":    {"StatefulSet", "example-es-data", 4, "", map[string]string{"elasticsearch": "3 8Gi / - 8Gi", "exporter": "20m - / - -"}},
	},
}

func assertComponents(t *testing.T, want map[string]wantComponent, views []ComponentView) {
	t.Helper()
	got := map[string]wantComponent{}
	for _, v := range views {
		c := wantComponent{createdBy: v.CreatedBy, creator: v.CreatorName, replicas: -1}
		if v.Replicas != nil {
			c.replicas = *v.Replicas
		}
		if v.Template != nil {
			c.template = v.Template.Kind + "/" + v.Template.Name
		}
		for _, ct := range v.Containers {
			if c.containers == nil {
				c.containers = map[string]string{}
			}
			c.containers[ct.Name] = containerSummary(ct)
		}
		got[v.Name] = c
	}
	assert.Equal(t, want, got)
}

func TestView_Samples(t *testing.T) {
	r := newRegistry(t, "")
	sampled := map[string]bool{}
	for _, obj := range samples(t) {
		id := obj.GetKind() + "/" + obj.GetName()
		t.Run(id, func(t *testing.T) {
			d := r.Lookup(obj.GroupVersionKind().GroupKind())
			require.NotNil(t, d)
			sampled[d.GroupKind().String()] = true
			views, err := d.View(obj)
			if id == "ClickHouseInstallation/two-templates" {
				assert.ErrorIs(t, err, ErrSeveralItems)
				return
			}
			require.NoError(t, err)
			want, ok := wantSamples[id]
			require.True(t, ok)
			assertComponents(t, want, views)
		})
	}
	for _, d := range r.Definitions() {
		assert.True(t, sampled[d.GroupKind().String()], "%s has no sample", d.GroupKind())
	}
}

// View must not change the resource it reads, which can come from a cache.
func TestView_LeavesResourceAlone(t *testing.T) {
	r := newRegistry(t, "")
	for _, obj := range samples(t) {
		before := obj.DeepCopy()
		_, _ = r.Lookup(obj.GroupVersionKind().GroupKind()).View(obj)
		assert.Equal(t, before, obj)
	}
}

func TestView_Errors(t *testing.T) {
	const elastic = "apiVersion: elasticsearch.k8s.elastic.co/v1\nkind: Elasticsearch\nmetadata: {name: es}\n"
	const cnpg = "apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata: {name: pg}\n"
	const rollout = "apiVersion: argoproj.io/v1alpha1\nkind: Rollout\nmetadata: {name: r}\n"
	const pool = "apiVersion: kafka.strimzi.io/v1\nkind: KafkaNodePool\nmetadata: {name: p}\n"
	tests := []struct{ name, manifest, want string }{
		{"list is an object", elastic + "spec: {nodeSets: {name: a}}", "spec.nodeSets: unexpected type: want a list"},
		{"item is text", elastic + "spec: {nodeSets: [a]}", "item 0 is not an object"},
		{"item without name", elastic + "spec: {nodeSets: [{count: 1}]}", "item.name is not set"},
		{"two items with one name", elastic + "spec: {nodeSets: [{name: a}, {name: a}]}", `several components called "a"`},
		{"parent is text", cnpg + "spec: text", `"spec" is not an object`},
		{"resources is a list", cnpg + "spec: {resources: []}", "spec.resources: unexpected type: want an object"},
		{"not a quantity", cnpg + "spec: {resources: {requests: {cpu: lots}}}", "spec.resources: "},
		{"fraction of a replica", cnpg + "spec: {instances: 1.5}", "want a whole number"},
		{"containers is an object", rollout + "spec: {template: {spec: {containers: {}}}}", "spec.template.spec.containers: unexpected type: want a list"},
		{"container without name", rollout + "spec: {template: {spec: {containers: [{image: a}]}}}", "item 0 has no name"},
		{"reference without name", rollout + "spec: {workloadRef: {kind: Deployment}}", "want a reference with kind and name"},
		{"label is missing", pool + "spec: {}", "label strimzi.io/cluster is not set"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := parse(t, tt.manifest)
			_, err := newRegistry(t, "").Lookup(obj.GroupVersionKind().GroupKind()).View(obj)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			assert.Contains(t, err.Error(), obj.GetKind()+" "+obj.GetName())
		})
	}
}

// A manifest can lack the label that the names of the pods need.
func TestViewManifest(t *testing.T) {
	obj := parse(t, "apiVersion: kafka.strimzi.io/v1\nkind: KafkaNodePool\nmetadata: {name: p}\nspec: {replicas: \"${REPLICAS}\"}\n")
	d := newRegistry(t, "").Lookup(nodePoolKind)
	_, err := d.View(obj)
	require.Error(t, err)
	views, err := d.ViewManifest(obj)
	require.NoError(t, err)
	require.Len(t, views, 1)
	assert.Empty(t, views[0].CreatorName)
	assert.Equal(t, "spec.resources", views[0].Containers[0].Fields.Resources.String())
}

func TestFields(t *testing.T) {
	r := newRegistry(t, "")
	got := map[string]Fields{}
	for _, obj := range samples(t) {
		views, _ := r.Lookup(obj.GroupVersionKind().GroupKind()).View(obj)
		for _, v := range views {
			for _, c := range v.Containers {
				got[obj.GetKind()+"/"+obj.GetName()+"/"+v.Name+"/"+c.Name] = c.Fields
			}
		}
	}
	es := got["Elasticsearch/example/data/elasticsearch"]
	assert.Equal(t, "spec.nodeSets[1].podTemplate.spec.containers[name=elasticsearch].resources", es.Resources.String())
	assert.Equal(t, "spec.nodeSets[1].resources", es.OverriddenBy.String())
	assert.True(t, es.AddToList && es.Operator)
	exporter := got["Elasticsearch/example/data/exporter"]
	assert.Equal(t, "spec.nodeSets[1].podTemplate.spec.containers[name=exporter].resources", exporter.Resources.String())
	assert.False(t, exporter.AddToList || exporter.Operator)
	assert.Equal(t, "spec.kubernetesConfig.resources", got["RedisCluster/example/follower/example-follower"].InheritsFrom.String())
	assert.Equal(t, "spec.template.spec.initContainers[name=proxy].resources", got["Rollout/example/pods/proxy"].Resources.String())
	assert.False(t, got["ClickHouseInstallation/example/default/clickhouse"].AddToList, "its operator refuses a container without an image")
}

func TestParsePlace(t *testing.T) {
	p, err := ParsePlace("a.b[name=x.y].c")
	require.NoError(t, err)
	assert.Equal(t, Place{{Field: "a"}, {Field: "b"}, {Item: true, Name: "x.y"}, {Field: "c"}}, p)
	assert.Equal(t, "a.b[name=x.y].c", p.String())
	_, err = ParsePlace("a[0]")
	assert.Error(t, err)
}

// null and an absent field mean the same to the API server. An empty object
// doesn't: with it, a RedisCluster leader no longer inherits.
func TestView_NullAndEmpty(t *testing.T) {
	const manifest = `
apiVersion: redis.redis.opstreelabs.in/v1beta2
kind: RedisCluster
metadata: {name: example}
spec:
  kubernetesConfig: {resources: {requests: {cpu: 100m}}}
  redisLeader: {resources: null}
  redisFollower: {resources: {}}
`
	obj := parse(t, manifest)
	views, err := newRegistry(t, "").Lookup(obj.GroupVersionKind().GroupKind()).View(obj)
	require.NoError(t, err)
	require.Len(t, views, 2)
	assert.Equal(t, "100m - / - -", containerSummary(views[0].Containers[0]))
	assert.Equal(t, "- - / - -", containerSummary(views[1].Containers[0]))
}

// A legacy layout with several places for resources, defined by the user.
func TestView_UserDefinition(t *testing.T) {
	obj := parse(t, `
apiVersion: kafka.strimzi.io/v1beta2
kind: Kafka
metadata: {name: old}
spec:
  zookeeper: {replicas: 3, resources: {requests: {memory: 1Gi}}}
`)
	views, err := newRegistry(t, userKafka).Lookup(kafkaKind).View(obj)
	require.NoError(t, err)
	assertComponents(t, map[string]wantComponent{
		"zookeeper": {"StatefulSet", "old-zookeeper", -1, "", map[string]string{"zookeeper": "- 1Gi / - -"}},
	}, views)
}

// No resource, however broken, makes the reading of it panic.
func FuzzView(f *testing.F) {
	data, err := os.ReadFile("testdata/samples.yaml")
	if err != nil {
		f.Fatal(err)
	}
	for _, doc := range splitDocuments(data) {
		j, err := yaml.YAMLToJSON([]byte(doc))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(j)
	}
	r, err := New(Config{})
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(_ *testing.T, data []byte) {
		u := &unstructured.Unstructured{}
		if u.UnmarshalJSON(data) != nil {
			return
		}
		for _, d := range r.Definitions() {
			_, _ = d.View(u)
		}
	})
}
