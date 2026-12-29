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
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/sartorproj/sartor/internal/targetkind"
)

func presets(t testing.TB) *targetkind.Registry {
	t.Helper()
	r, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	return r
}

// definedTarget returns the target for a "kind.group/name", in namespace apps.
func definedTarget(t testing.TB, r *targetkind.Registry, id, component string) ManifestTarget {
	t.Helper()
	gk, name, _ := strings.Cut(id, "/")
	d := r.Lookup(schema.ParseGroupKind(gk))
	require.NotNil(t, d, gk)
	return ManifestTarget{Kind: d.Kind.Kind, Name: name, Definition: d, Namespace: "apps", Component: component}
}

// rv reads "cpu memory", where - is no value.
func rv(s string) *ResourceValues {
	parse := func(s string) *resource.Quantity {
		if s == "-" {
			return nil
		}
		q := resource.MustParse(s)
		return &q
	}
	cpu, memory, _ := strings.Cut(s, " ")
	return &ResourceValues{CPU: parse(cpu), Memory: parse(memory)}
}

func update(container, requests, limits string) ResourceUpdate {
	return ResourceUpdate{ContainerName: container, Requests: rv(requests), Limits: rv(limits)}
}

const (
	pgCluster  = "Cluster.postgresql.cnpg.io/pg"
	pgPooler   = "Pooler.postgresql.cnpg.io/pg"
	esCluster  = "Elasticsearch.elasticsearch.k8s.elastic.co/es"
	kafka      = "Kafka.kafka.strimzi.io/bus"
	nodePool   = "KafkaNodePool.kafka.strimzi.io/brokers"
	redis      = "RedisCluster.redis.redis.opstreelabs.in/cache"
	rabbit     = "RabbitmqCluster.rabbitmq.com/mq"
	clickhouse = "ClickHouseInstallation.clickhouse.altinity.com/ch"
	rollout    = "Rollout.argoproj.io/shop"
	cronJob    = "CronJob.batch/report"
)

type definedCase struct {
	name, target, component string
	patch                   bool
	update                  ResourceUpdate
	live                    ResourceUpdate
	in                      string
	// want is the result, or a part of the error when refused is true.
	want    string
	refused bool
	note    string
}

func (c *definedCase) run(t *testing.T, content string) (*RawResult, error) {
	return UpdateDefined([]byte(content), definedTarget(t, presets(t), c.target, c.component), []ResourceUpdate{c.update},
		DefinedOptions{Patch: c.patch, Live: map[string]ResourceUpdate{c.update.ContainerName: c.live}})
}

func runDefined(t *testing.T, cases []definedCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := c.run(t, c.in)
			if c.refused {
				require.Error(t, err)
				assert.Contains(t, err.Error(), c.want)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.want, string(res.Content))
			if c.note == "" {
				assert.Empty(t, res.Notes)
			} else {
				assert.Contains(t, strings.Join(res.Notes, "\n"), c.note)
			}

			again, err := c.run(t, string(res.Content))
			require.NoError(t, err)
			assert.Equal(t, c.want, string(again.Content), "writing the same values again changes nothing")
			assert.Empty(t, again.Notes)
		})
	}
}

func pg(spec string) string {
	return "apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata:\n  name: pg\nspec:\n" + spec
}

func es(nodeSets string) string {
	return "apiVersion: elasticsearch.k8s.elastic.co/v1\nkind: Elasticsearch\nmetadata:\n  name: es\nspec:\n  nodeSets:\n" + nodeSets
}

func redisCluster(spec string) string {
	return "apiVersion: redis.redis.opstreelabs.in/v1beta2\nkind: RedisCluster\nmetadata:\n  name: cache\nspec:\n" + spec
}

// Files without resources get them, and nothing else in the file changes.
func TestUpdateDefined_AbsentResources(t *testing.T) {
	u := update("postgres", "250m 1Gi", "- -")
	runDefined(t, []definedCase{
		{name: "no field, comments and blank lines", target: pgCluster, update: u,
			in: "# The main database.\n" + pg("  instances: 3   # one per zone\n\n  storage:\n    size: \"1Gi\"\n\n  # keep this comment\n") + "---\nkind: Other\nlist: [a,   b]\n",
			want: "# The main database.\n" + pg("  instances: 3   # one per zone\n\n  storage:\n    size: \"1Gi\"\n  resources:\n    requests:\n      cpu: 250m\n      memory: 1Gi\n\n  # keep this comment\n") +
				"---\nkind: Other\nlist: [a,   b]\n"},
		{name: "no value", target: pgCluster, update: u,
			in:   pg("  resources:\n    # to be sized\n  instances: 3\n"),
			want: pg("  resources:\n    requests:\n      cpu: 250m\n      memory: 1Gi\n    # to be sized\n  instances: 3\n")},
		{name: "null", target: pgCluster, update: u,
			in:   pg("  resources: null # later\n  instances: 3\n"),
			want: pg("  resources: # later\n    requests:\n      cpu: 250m\n      memory: 1Gi\n  instances: 3\n")},
		{name: "empty braces", target: pgCluster, update: u,
			in:   pg("  resources: {}\n  instances: 3\n"),
			want: pg("  resources:\n    requests:\n      cpu: 250m\n      memory: 1Gi\n  instances: 3\n")},
		{name: "empty value inside", target: pgCluster, update: u,
			in:   pg("  resources:\n    requests:\n      cpu:\n      memory: ~\n"),
			want: pg("  resources:\n    requests:\n      cpu: 250m\n      memory: 1Gi\n")},
		{name: "no line end at the end", target: pgCluster, update: u,
			in:   pg("  instances: 3"),
			want: pg("  instances: 3\n  resources:\n    requests:\n      cpu: 250m\n      memory: 1Gi")},
		{name: "windows line ends", target: pgCluster, update: u,
			in:   strings.ReplaceAll(pg("  instances: 3\n  storage: {}\n"), "\n", "\r\n"),
			want: strings.ReplaceAll(pg("  instances: 3\n  storage: {}\n  resources:\n    requests:\n      cpu: 250m\n      memory: 1Gi\n"), "\n", "\r\n")},
		{name: "after a text of several lines", target: pgCluster, update: u,
			in:   pg("  description: |\n    first\n\n     second: line\n  # next\n"),
			want: pg("  description: |\n    first\n\n     second: line\n  resources:\n    requests:\n      cpu: 250m\n      memory: 1Gi\n  # next\n")},
		{name: "on one line", target: pgCluster, update: u,
			in:   pg("  {instances: 3, note: \"a } b\"}\n"),
			want: pg("  {instances: 3, note: \"a } b\", resources: {requests: {cpu: 250m, memory: 1Gi}}}\n")},
		{name: "JSON", target: pgCluster, update: u,
			in:   "{\"apiVersion\": \"postgresql.cnpg.io/v1\", \"kind\": \"Cluster\",\n \"metadata\": {\"name\": \"pg\"}, \"spec\": {\"instances\": 3}}\n",
			want: "{\"apiVersion\": \"postgresql.cnpg.io/v1\", \"kind\": \"Cluster\",\n \"metadata\": {\"name\": \"pg\"}, \"spec\": {\"instances\": 3, \"resources\": {\"requests\": {\"cpu\": \"250m\", \"memory\": \"1Gi\"}}}}\n"},
		{name: "no spec", target: pgPooler, update: update("pgbouncer", "100m -", "- -"),
			in:   "apiVersion: postgresql.cnpg.io/v1\nkind: Pooler\nmetadata:\n  name: pg\n",
			want: "apiVersion: postgresql.cnpg.io/v1\nkind: Pooler\nmetadata:\n  name: pg\nspec:\n  template:\n    spec:\n      containers:\n        - name: pgbouncer\n          resources:\n            requests:\n              cpu: 100m\n"},
	})
}

// An operator's defaults and inherited values apply only until the container
// has values of its own, so these must not be lost.
func TestUpdateDefined_KeepsWhatAppliesNow(t *testing.T) {
	runDefined(t, []definedCase{
		{name: "defaults of the operator", target: esCluster, component: "data", update: update("elasticsearch", "500m -", "- -"), live: update("", "- 2Gi", "- 2Gi"),
			in: es("  - name: masters\n    count: 3\n  - name: data\n    count: 2 # more in winter\n"),
			want: es("  - name: masters\n    count: 3\n  - name: data\n    count: 2 # more in winter\n    podTemplate:\n      spec:\n        containers:\n" +
				"        - name: elasticsearch\n          resources:\n            requests:\n              cpu: 500m\n              memory: 2Gi\n            limits:\n              memory: 2Gi\n"),
			note: "keeps `requests.memory: 2Gi`, `limits.memory: 2Gi`, which it runs with now"},
		{name: "values in the file are the user's choice", target: esCluster, component: "data", update: update("elasticsearch", "500m -", "- -"), live: update("", "- 2Gi", "- 2Gi"),
			in:   es("  - name: data\n    podTemplate:\n      spec:\n        containers:\n        - name: elasticsearch\n          resources: {requests: {memory: 1Gi}}\n"),
			want: es("  - name: data\n    podTemplate:\n      spec:\n        containers:\n        - name: elasticsearch\n          resources: {requests: {memory: 1Gi, cpu: 500m}}\n")},
		{name: "inherited", target: redis, component: "leader", update: update("cache-leader", "250m -", "- -"),
			in: redisCluster("  kubernetesConfig:\n    resources: # shared\n      requests:\n        cpu: 100m\n      limits:\n        memory: 1Gi\n  redisLeader:\n    replicas: 3\n"),
			want: redisCluster("  kubernetesConfig:\n    resources: # shared\n      requests:\n        cpu: 100m\n      limits:\n        memory: 1Gi\n  redisLeader:\n    replicas: 3\n" +
				"    resources:\n      limits:\n        memory: 1Gi\n      requests:\n        cpu: 250m\n"),
			note: "used the resources in `spec.kubernetesConfig.resources`"},
		{name: "inherited from an alias", target: redis, component: "leader", update: update("cache-leader", "250m -", "- -"),
			in: "x-small: &small {limits: {memory: 1Gi}}\n" + redisCluster("  kubernetesConfig: {resources: *small}\n  redisLeader:\n    replicas: 3\n"),
			want: "x-small: &small {limits: {memory: 1Gi}}\n" + redisCluster("  kubernetesConfig: {resources: *small}\n  redisLeader:\n    replicas: 3\n"+
				"    resources:\n      limits:\n        memory: 1Gi\n      requests:\n        cpu: 250m\n"),
			note: "used the resources in"},
		{name: "own values don't inherit", target: redis, component: "leader", update: update("cache-leader", "250m -", "- -"),
			in:   redisCluster("  kubernetesConfig:\n    resources:\n      limits: {memory: 1Gi}\n  redisLeader:\n    resources:\n      requests: {cpu: 1}\n"),
			want: redisCluster("  kubernetesConfig:\n    resources:\n      limits: {memory: 1Gi}\n  redisLeader:\n    resources:\n      requests: {cpu: 250m}\n")},
		{name: "a pod template has no defaults", target: rollout, update: update("app", "250m -", "- -"), live: update("", "- -", "- 1Gi"),
			in:   "apiVersion: argoproj.io/v1alpha1\nkind: Rollout\nmetadata: {name: shop}\nspec:\n  template:\n    spec:\n      containers:\n      - name: app\n        image: example\n",
			want: "apiVersion: argoproj.io/v1alpha1\nkind: Rollout\nmetadata: {name: shop}\nspec:\n  template:\n    spec:\n      containers:\n      - name: app\n        image: example\n        resources:\n          requests:\n            cpu: 250m\n"},
	})
}

// Each value goes where it applies, when an operator reads two places.
func TestUpdateDefined_OverriddenValues(t *testing.T) {
	runDefined(t, []definedCase{
		{name: "value by value", target: esCluster, component: "data", update: update("elasticsearch", "2 8Gi", "- 8Gi"),
			in: es("  - name: data\n    resources:\n      requests:\n        cpu: 3 # wins\n    podTemplate:\n      spec:\n        containers:\n        - name: elasticsearch\n" +
				"          resources:\n            requests:\n              cpu: 1 # unused\n              memory: 4Gi\n            limits:\n              memory: 4Gi\n"),
			want: es("  - name: data\n    resources:\n      requests:\n        cpu: 2 # wins\n    podTemplate:\n      spec:\n        containers:\n        - name: elasticsearch\n" +
				"          resources:\n            requests:\n              cpu: 1 # unused\n              memory: 8Gi\n            limits:\n              memory: 8Gi\n")},
		{name: "override of a StatefulSet", target: rabbit, update: update("rabbitmq", "500m 3Gi", "- 3Gi"),
			in: "apiVersion: rabbitmq.com/v1beta1\nkind: RabbitmqCluster\nmetadata: {name: mq}\nspec:\n  resources:\n    requests: {cpu: 1, memory: 4Gi}\n    limits: {memory: 4Gi}\n" +
				"  override:\n    statefulSet:\n      spec:\n        template:\n          spec:\n            containers:\n            - name: rabbitmq\n              resources:\n                limits: {memory: 6Gi}\n",
			want: "apiVersion: rabbitmq.com/v1beta1\nkind: RabbitmqCluster\nmetadata: {name: mq}\nspec:\n  resources:\n    requests: {cpu: 500m, memory: 3Gi}\n    limits: {memory: 4Gi}\n" +
				"  override:\n    statefulSet:\n      spec:\n        template:\n          spec:\n            containers:\n            - name: rabbitmq\n              resources:\n                limits: {memory: 3Gi}\n"},
	})
}

func TestUpdateDefined_Refuses(t *testing.T) {
	u := update("postgres", "250m 1Gi", "- -")
	entity := "apiVersion: kafka.strimzi.io/v1\nkind: Kafka\nmetadata: {name: bus}\nspec: {entityOperator: {topicOperator: {}}}\n"
	runDefined(t, []definedCase{
		{name: "not in the file", target: pgCluster, update: u, in: "kind: Deployment\nmetadata: {name: pg}\n", refused: true, want: `Cluster "pg" of postgresql.cnpg.io not found`},
		{name: "same kind of another group", target: pgCluster, update: u, refused: true, want: "not found in the file (only one of cluster.x-k8s.io/v1beta1)",
			in: "apiVersion: cluster.x-k8s.io/v1beta1\nkind: Cluster\nmetadata: {name: pg}\nspec: {}\n"},
		{name: "other namespace", target: pgCluster, update: u, refused: true, want: "only one of namespace other",
			in: "apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata: {name: pg, namespace: other}\nspec: {}\n"},
		{name: "two documents", target: pgCluster, update: u, refused: true, want: "several documents", in: pg("  a: 1\n") + "---\n" + pg("  a: 1\n")},
		{name: "unknown version", target: pgCluster, update: u, refused: true, want: "has the version v2, but its definition is for v1",
			in: "apiVersion: postgresql.cnpg.io/v2\nkind: Cluster\nmetadata: {name: pg}\nspec: {}\n"},
		{name: "component is missing", target: kafka, component: "cruise-control", update: update("cruise-control", "1 -", "- -"), refused: true,
			want: `has no component "cruise-control": it has entity-operator`, in: entity},
		{name: "component not named", target: kafka, update: update("topic-operator", "1 -", "- -"), refused: true, want: "the target must name one: it has entity-operator", in: entity},
		{name: "component of a kind without", target: pgCluster, component: "x", update: u, refused: true, want: "has only one component", in: pg("  a: 1\n")},
		{name: "container the resource doesn't run", target: kafka, component: "entity-operator", update: update("user-operator", "1 -", "- -"), refused: true,
			want: "container user-operator has no place in Kafka bus; those with one are: topic-operator", in: entity},
		{name: "several pod templates", target: clickhouse, component: "a", update: update("clickhouse", "1 -", "- -"), refused: true, want: "can't tell which pods belong to which item",
			in: "apiVersion: clickhouse.altinity.com/v1\nkind: ClickHouseInstallation\nmetadata: {name: ch}\nspec: {templates: {podTemplates: [{name: a}, {name: b}]}}\n"},
		{name: "container can't be added", target: clickhouse, component: "a", update: update("clickhouse", "1 -", "- -"), refused: true,
			want: "spec.templates.podTemplates[0].spec.containers has no entry for it, and one with only a name and resources would not be valid",
			in:   "apiVersion: clickhouse.altinity.com/v1\nkind: ClickHouseInstallation\nmetadata: {name: ch}\nspec: {templates: {podTemplates: [{name: a}]}}\n"},
		{name: "init container", target: rollout, update: update("proxy", "1 -", "- -"), refused: true, want: "proxy is an init container",
			in: "apiVersion: argoproj.io/v1alpha1\nkind: Rollout\nmetadata: {name: shop}\nspec: {template: {spec: {initContainers: [{name: proxy, restartPolicy: Always}], containers: [{name: app}]}}}\n"},
		{name: "placeholder", target: pgCluster, update: u, refused: true, want: "spec.resources: ", in: pg("  resources: {requests: {cpu: \"${CPU}\"}}\n")},
		{name: "text for resources", target: pgCluster, update: u, refused: true, want: "want an object", in: pg("  resources: small\n")},
		{name: "template of Helm", target: pgCluster, update: u, refused: true, want: "failed to parse YAML", in: pg("  resources:\n    {{- toYaml .Values.resources | nindent 4 }}\n")},
		{name: "duplicate key", target: pgCluster, update: u, refused: true, want: "already defined", in: pg("  resources: {}\n  resources: {}\n")},
		{name: "request above the limit of the file", target: pgCluster, update: u, refused: true, want: "would request 1Gi memory, but the file limits it to 512Mi",
			in: pg("  resources: {limits: {memory: 512Mi}}\n")},

		{name: "value with an anchor", target: pgCluster, update: u, refused: true, want: "spec.resources is used in other places of the file as *r", in: pg("  resources: &r {requests: {cpu: 1}}\n  other: *r\n")},
		{name: "part of an anchor", target: pgCluster, update: u, refused: true, want: "spec.resources.requests is used in other places", in: pg("  resources:\n    requests: &r {cpu: 1}\n    limits: *r\n")},
		{name: "quantity with an anchor", target: pgCluster, update: u, refused: true, want: "spec.resources.requests.memory is used in other places",
			in: pg("  resources:\n    requests: {memory: &m 1Gi}\n    limits: {memory: *m}\n")},
		{name: "alias", target: pgCluster, update: u, refused: true, want: "spec.resources is the YAML alias *r", in: "x: &r {requests: {cpu: 1}}\n" + pg("  resources: *r\n")},
		{name: "merge key", target: pgCluster, update: u, refused: true, want: "spec.resources.requests comes from a YAML merge key",
			in: "x: &r {requests: {memory: 1Gi}}\n" + pg("  resources:\n    <<: *r\n    limits: {memory: 1Gi}\n")},
		{name: "merge key above", target: pgCluster, update: u, refused: true, want: "spec.resources comes from a YAML merge key",
			in: "x: &a {resources: {requests: {memory: 1Gi}}}\ny: &b {<<: *a}\n" + pg("  <<: [*b]\n")},
		{name: "item of a list is an alias", target: esCluster, component: "data", update: update("elasticsearch", "1 -", "- -"), refused: true, want: "is the YAML alias *c",
			in: "x: &c {name: elasticsearch}\n" + es("  - name: data\n    podTemplate: {spec: {containers: [*c]}}\n")},
	})
}

// An anchor that nothing refers to, or in another part of the file, is fine.
func TestUpdateDefined_UnrelatedAnchors(t *testing.T) {
	runDefined(t, []definedCase{{name: "anchors", target: pgCluster, update: update("postgres", "250m -", "- -"),
		in:   pg("  resources: &unused\n    requests:\n      cpu: 100m\n  storage: &s\n    size: 1Gi\n  walStorage: *s\n"),
		want: pg("  resources: &unused\n    requests:\n      cpu: 250m\n  storage: &s\n    size: 1Gi\n  walStorage: *s\n")}})
}

func TestUpdateDefined_KustomizePatch(t *testing.T) {
	pool := func(spec string) string {
		return "apiVersion: kafka.strimzi.io/v1\nkind: KafkaNodePool\nmetadata:\n  name: brokers\nspec:\n" + spec
	}
	runDefined(t, []definedCase{
		{name: "field with a value", target: nodePool, patch: true, update: update("kafka", "2 -", "- -"), live: update("", "1 4Gi", "- 4Gi"),
			in: pool("  resources:\n    requests:\n      cpu: 1\n"), want: pool("  resources:\n    requests:\n      cpu: 2\n")},
		{name: "the base can have what the patch lacks", target: nodePool, patch: true, update: update("kafka", "2 -", "- -"), live: update("", "1 4Gi", "- 4Gi"),
			in:   pool("  replicas: 5\n"),
			want: pool("  replicas: 5\n  resources:\n    requests:\n      cpu: 2\n      memory: 4Gi\n    limits:\n      memory: 4Gi\n"),
			note: "The patch sets no resources for it"},
		{name: "without version", target: nodePool, patch: true, update: update("kafka", "2 -", "- -"),
			in: "kind: KafkaNodePool\nmetadata: {name: brokers}\nspec: {}\n", want: "kind: KafkaNodePool\nmetadata: {name: brokers}\nspec:\n  resources:\n    requests:\n      cpu: 2\n"},
		{name: "inherited values may not be in the patch", target: redis, component: "leader", patch: true, update: update("cache-leader", "250m -", "- -"), live: update("", "100m 1Gi", "- 1Gi"),
			in:   redisCluster("  kubernetesConfig: {resources: {requests: {cpu: 100m}}}\n  redisLeader: {replicas: 3}\n"),
			want: redisCluster("  kubernetesConfig: {resources: {requests: {cpu: 100m}}}\n  redisLeader: {replicas: 3, resources: {requests: {cpu: 250m, memory: 1Gi}, limits: {memory: 1Gi}}}\n"),
			note: "keeps `requests.memory: 1Gi`, `limits.memory: 1Gi`"},
		{name: "list in the patch is complete", target: esCluster, component: "data", patch: true, update: update("elasticsearch", "1 -", "- -"),
			in:   es("  - name: data\n    count: 2\n"),
			want: es("  - name: data\n    count: 2\n    podTemplate:\n      spec:\n        containers:\n        - name: elasticsearch\n          resources:\n            requests:\n              cpu: 1\n")},
		{name: "list is not in the patch", target: pgPooler, patch: true, update: update("pgbouncer", "1 -", "- -"), refused: true,
			want: "Kustomize replaces the lists of a custom resource, so adding one would remove the others",
			in:   "apiVersion: postgresql.cnpg.io/v1\nkind: Pooler\nmetadata: {name: pg}\nspec: {instances: 3}\n"},
		{name: "container is not in the list", target: pgPooler, patch: true, update: update("pgbouncer", "1 -", "- -"), refused: true,
			want: "the patch has no entry for it in spec.template.spec.containers",
			in:   "apiVersion: postgresql.cnpg.io/v1\nkind: Pooler\nmetadata: {name: pg}\nspec: {template: {spec: {containers: [{name: other}]}}}\n"},
		{name: "component is not in the patch", target: kafka, component: "cruise-control", patch: true, update: update("cruise-control", "1 -", "- -"), refused: true,
			want: `in the patch has no component "cruise-control": it has none`, in: "apiVersion: kafka.strimzi.io/v1\nkind: Kafka\nmetadata: {name: bus}\nspec: {}\n"},
		{name: "container is not in the patch", target: rollout, patch: true, update: update("app", "1 -", "- -"), refused: true,
			want: "Add the field of its resources to the patch", in: "apiVersion: argoproj.io/v1alpha1\nkind: Rollout\nmetadata: {name: shop}\nspec: {replicas: 3}\n"},
	})
}

// RabbitMQ's override wins, but the patch doesn't show whether there is one.
func TestUpdateDefined_PatchWarnsOfOverride(t *testing.T) {
	c := definedCase{target: rabbit, patch: true, update: update("rabbitmq", "1 -", "- -")}
	res, err := c.run(t, "apiVersion: rabbitmq.com/v1beta1\nkind: RabbitmqCluster\nmetadata: {name: mq}\nspec: {resources: {requests: {cpu: 2}}}\n")
	require.NoError(t, err)
	assert.Contains(t, strings.Join(res.Notes, "\n"), "win over the ones written here")
}

// A Rollout can take its pod template from a Deployment, which has to be changed.
func TestUpdateDefined_TemplateOfAnotherWorkload(t *testing.T) {
	const ref = "apiVersion: argoproj.io/v1alpha1\nkind: Rollout\nmetadata: {name: shop}\nspec:\n  workloadRef: {apiVersion: apps/v1, kind: Deployment, name: shop-app}\n"
	deployment := func(cpu string) string {
		return "---\napiVersion: apps/v1\nkind: Deployment\nmetadata: {name: shop-app}\nspec:\n  replicas: 0\n  template:\n    spec:\n      containers:\n      - name: app # main\n        resources: {requests: {cpu: " + cpu + "}}\n"
	}
	runDefined(t, []definedCase{
		{name: "same file", target: rollout, update: update("app", "250m -", "- -"), in: ref + deployment("1"), want: ref + deployment("250m")},
		{name: "other file", target: rollout, update: update("app", "250m -", "- -"), in: ref, refused: true, want: "is in Deployment shop-app, which is not in the same file"},
	})
}

func TestUpdateDefined_Autoscalers(t *testing.T) {
	res, err := UpdateDefined([]byte(`apiVersion: argoproj.io/v1alpha1
kind: Rollout
metadata: {name: shop}
spec:
  template:
    spec:
      initContainers:
      - {name: proxy, restartPolicy: Always, resources: {requests: {cpu: 100m}}}
      containers:
      - {name: app, resources: {requests: {cpu: 1}}}
---
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata: {name: shop}
spec:
  scaleTargetRef: {apiVersion: argoproj.io/v1alpha1, kind: Rollout, name: shop}
  triggers:
  - {type: cpu, metricType: Utilization, metadata: {value: "40"}}
---
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata: {name: other-group}
spec:
  targetRef: {apiVersion: example.com/v1, kind: Rollout, name: shop}
`), definedTarget(t, presets(t), rollout, ""), []ResourceUpdate{update("app", "500m -", "- -")}, DefinedOptions{})
	require.NoError(t, err)
	require.Len(t, res.Autoscalers, 1, "the VPA is for a Rollout of another API group")
	assert.True(t, res.Autoscalers[0].KeepsScalingPoint)
	assert.Contains(t, string(res.Content), `value: "80"`)
}

// Kubernetes reads yes and no as booleans, unlike yaml.v3.
func TestUpdateDefined_YAML11Booleans(t *testing.T) {
	redisWith := func(enabled string) string {
		return "apiVersion: redis.redis.opstreelabs.in/v1beta2\nkind: Redis\nmetadata: {name: cache}\nspec:\n  redisExporter:\n    enabled: " + enabled + "\n"
	}
	c := definedCase{target: "Redis.redis.redis.opstreelabs.in/cache", update: update("redis-exporter", "10m -", "- -")}
	_, err := c.run(t, redisWith("no"))
	assert.ErrorContains(t, err, "container redis-exporter has no place")
	res, err := c.run(t, redisWith("yes"))
	require.NoError(t, err)
	assert.Equal(t, redisWith("yes")+"    resources:\n      requests:\n        cpu: 10m\n", string(res.Content))
}

// Definitions of users can combine what no preset does.
func TestUpdateDefined_UserDefinition(t *testing.T) {
	c, err := targetkind.ParseConfig([]byte(`
definitions:
- name: mine
  kinds:
  - group: example.com
    kind: App
    resource: apps
    versions: [v1]
    components:
    - name: "{item.name}"
      forEach: spec.parts
      pods: {createdBy: Deployment, name: "{name}-{item.name}"}
      containers:
      - {name: main, resources: item.resources, inheritsFrom: item.common}
      - {name: helper, resources: "item.helpers[name=helper].resources", inheritsFrom: "item.helpers[name=base].resources", addToList: true}
      - {name: twin, resources: spec.shared}
      - {name: twin-2, resources: spec.shared}
`))
	require.NoError(t, err)
	r, err := targetkind.New(c)
	require.NoError(t, err)
	target := definedTarget(t, r, "App.example.com/a", "b")
	const file = "apiVersion: example.com/v1\nkind: App\nmetadata: {name: a}\nspec:\n  parts:\n  - name: x\n  - name: b\n    common: {limits: {memory: 1Gi}}\n    helpers:\n    - {name: base, resources: {limits: {cpu: 1}}}\n"

	res, err := UpdateDefined([]byte(file), target, []ResourceUpdate{update("main", "100m -", "- -"), update("helper", "50m -", "- -")}, DefinedOptions{})
	require.NoError(t, err)
	assert.Equal(t, strings.Replace(file, "{limits: {cpu: 1}}}\n", "{limits: {cpu: 1}}}\n    - name: helper\n      resources:\n        limits:\n          cpu: 1\n        requests:\n          cpu: 50m\n"+
		"    resources:\n      limits:\n        memory: 1Gi\n      requests:\n        cpu: 100m\n", 1), string(res.Content))

	_, err = UpdateDefined([]byte(file), target, []ResourceUpdate{update("twin", "50m -", "- -")}, DefinedOptions{})
	assert.ErrorContains(t, err, "would not leave container twin of x with the intended values", "two components share the field")
}

func TestReadContainers_Defined(t *testing.T) {
	got, err := ReadContainers([]byte(redisCluster("  kubernetesConfig: {resources: {requests: {cpu: 100m}}}\n  redisLeader: {resources: {limits: {memory: 1Gi}}}\n")),
		definedTarget(t, presets(t), redis, "follower"))
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "100m", got["cache-follower"].Requests.CPU.String())
	assert.Nil(t, got["cache-follower"].Limits.Memory, "that is the leader's")
}

var documentSeparator = regexp.MustCompile(`(?m)^---\s*$`)

// samples returns a manifest of every kind with a preset, as it is in the file
// and with each field on a line of its own.
func samples(t testing.TB) []string {
	t.Helper()
	data, err := os.ReadFile("../../targetkind/testdata/samples.yaml")
	require.NoError(t, err)
	docs := documentSeparator.Split(string(data), -1)
	out := make([]string, 0, 2*len(docs))
	for _, doc := range docs {
		var value any
		require.NoError(t, yaml.Unmarshal([]byte(doc), &value))
		block, err := yaml.Marshal(value)
		require.NoError(t, err)
		out = append(out, doc, string(block))
	}
	return out
}

// sampleUpdate is one container of a sample to change.
type sampleUpdate struct {
	doc    string
	target ManifestTarget
	update ResourceUpdate
	fields targetkind.Fields
}

func sampleUpdates(t testing.TB) []sampleUpdate {
	t.Helper()
	r := presets(t)
	var out []sampleUpdate
	for _, doc := range samples(t) {
		f, err := parseYAMLFile([]byte(doc))
		require.NoError(t, err)
		root, err := f.rootMapping(0)
		require.NoError(t, err)
		obj, err := toObject(root)
		require.NoError(t, err)
		d := r.Lookup(obj.GroupVersionKind().GroupKind())
		views, err := d.ViewManifest(obj)
		if obj.GetName() == "two-templates" {
			require.ErrorIs(t, err, targetkind.ErrSeveralItems)
			continue
		}
		require.NoError(t, err)
		for _, v := range views {
			target := ManifestTarget{Kind: obj.GetKind(), Name: obj.GetName(), Definition: d}
			if d.NeedsComponent() {
				target.Component = v.Name
			}
			for _, c := range v.Containers {
				u := update(c.Name, "123m 456Mi", "2 789Mi")
				u.Init = c.Init || c.Sidecar
				out = append(out, sampleUpdate{doc, target, u, c.Fields})
			}
		}
	}
	return out
}

// Every container of every preset can be written. The lines of the file stay,
// except for the values, and no other container changes.
func TestUpdateDefined_EveryPreset(t *testing.T) {
	kinds := map[string]bool{}
	for _, s := range sampleUpdates(t) {
		id := s.target.Kind + "/" + s.target.Name + "/" + s.target.Component + "/" + s.update.ContainerName
		kinds[s.target.Kind] = true
		before, err := ReadContainers([]byte(s.doc), s.target)
		require.NoError(t, err, id)

		res, err := UpdateDefined([]byte(s.doc), s.target, []ResourceUpdate{s.update}, DefinedOptions{})
		require.NoError(t, err, id)
		after, err := ReadContainers(res.Content, s.target)
		require.NoError(t, err, id)
		assert.True(t, sameValues(s.update, after[s.update.ContainerName]), "%s\n%s", id, res.Content)
		delete(before, s.update.ContainerName)
		for name, b := range before {
			assert.True(t, sameValues(b, after[name]), "%s changed %s", id, name)
		}
		assertLinesKept(t, id, s.doc, string(res.Content))

		again, err := UpdateDefined(res.Content, s.target, []ResourceUpdate{s.update}, DefinedOptions{})
		require.NoError(t, err, id)
		assert.Equal(t, string(res.Content), string(again.Content), id)
	}
	for _, d := range presets(t).Definitions() {
		assert.True(t, kinds[d.Kind.Kind], "%s was not written", d.GroupKind())
	}
}

var valuesRE = regexp.MustCompile(`(cpu|memory): *"?[0-9.]+[a-zA-Z]*"?`)

// assertLinesKept checks that the lines of the file are in the result in the
// same order, apart from quantities and what was added within a line.
func assertLinesKept(t *testing.T, id, before, after string) {
	t.Helper()
	lines := strings.Split(valuesRE.ReplaceAllString(after, "$1: X"), "\n")
	at := 0
	for _, line := range strings.Split(valuesRE.ReplaceAllString(before, "$1: X"), "\n") {
		i := slices.IndexFunc(lines[at:], func(l string) bool { return keepsLine(line, l) })
		if !assert.GreaterOrEqual(t, i, 0, "%s: lost line %q\n%s", id, line, after) {
			return
		}
		at += i + 1
	}
}

// keepsLine reports whether after is before, without an empty value or, in flow
// style, with text added.
func keepsLine(before, after string) bool {
	before, after = strings.TrimSuffix(before, "\r"), strings.TrimSuffix(after, "\r")
	if before == after || emptyRE.ReplaceAllString(before, "$1:$3") == after {
		return true
	}
	if !strings.Contains(before, "{") {
		return false
	}
	for word := range strings.FieldsSeq(emptyRE.ReplaceAllString(before, "$1:$3")) {
		word = strings.Trim(word, "{},[]")
		_, rest, ok := strings.Cut(after, word)
		if !ok {
			return false
		}
		after = rest
	}
	return true
}

// Whatever the file holds, a change that isn't refused has exactly the intended
// effect, and doing it again changes nothing.
func FuzzUpdateDefined(f *testing.F) {
	targets := map[string]ManifestTarget{}
	for _, s := range sampleUpdates(f) {
		f.Add([]byte(s.doc), s.target.Kind+"/"+s.target.Name+"/"+s.target.Component, s.update.ContainerName, false)
		targets[s.target.Kind+"/"+s.target.Name+"/"+s.target.Component] = s.target
	}
	f.Add([]byte(pg("  <<: &a {resources: {}}\n  x: *a\n")), "Cluster/example/", "postgres", true)
	f.Fuzz(func(t *testing.T, doc []byte, id, container string, patch bool) {
		target, ok := targets[id]
		if !ok {
			return
		}
		u := update(container, "123m 456Mi", "2 789Mi")
		res, err := UpdateDefined(doc, target, []ResourceUpdate{u}, DefinedOptions{Patch: patch})
		if err != nil {
			return
		}
		got, err := ReadContainers(res.Content, target)
		if err != nil || !sameValues(u, got[container]) {
			t.Fatalf("not written: %v\n%s\n---\n%s", err, doc, res.Content)
		}
		again, err := UpdateDefined(res.Content, target, []ResourceUpdate{u}, DefinedOptions{Patch: patch})
		if err != nil {
			t.Fatalf("refused its own result: %v\n%s", err, res.Content)
		}
		if string(again.Content) != string(res.Content) {
			t.Fatalf("not stable\n%s\n---\n%s", res.Content, again.Content)
		}
	})
}

func TestUpdateOf(t *testing.T) {
	u := updateOf("a", corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi"), corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")}})
	assert.True(t, sameValues(update("a", "- -", "- 1Gi"), u))
	assert.False(t, u.Empty())
	assert.True(t, updateOf("a", corev1.ResourceRequirements{}).Empty())
}

// roughUp rewrites a manifest the way people do: with or without resources,
// other indentation, comments, blank lines and line ends.
func roughUp(t *testing.T, rnd *rand.Rand, s sampleUpdate) string {
	t.Helper()
	var doc yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(s.doc), &doc))
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Style = 0; n.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(n.Content); i += 2 {
				switch key, r := n.Content[i].Value, rnd.IntN(8); {
				case key != resourcesKey && key != "requests" && key != "limits":
				case r == 0:
					n.Content = slices.Delete(n.Content, i, i+2)
					i -= 2
				case r == 1:
					n.Content[i+1] = &yaml.Node{Kind: yaml.MappingNode, Tag: tagMap}
				case r == 2:
					n.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: []string{"null", "~"}[rnd.IntN(2)]}
				}
			}
			if len(n.Content) > 0 && rnd.IntN(12) == 0 {
				n.Style = yaml.FlowStyle
			}
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(&doc)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent([]int{2, 4}[rnd.IntN(2)])
	require.NoError(t, enc.Encode(&doc))

	var out []string
	flow := 0
	for _, line := range strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n") {
		indent := line[:len(line)-len(strings.TrimLeft(line, " "))]
		if rnd.IntN(2) == 0 {
			line = strings.TrimSuffix(line, " null")
		}
		if flow == 0 {
			switch rnd.IntN(6) {
			case 0:
				out = append(out, indent+"# note "+strconv.Itoa(len(out)))
			case 1:
				out = append(out, "")
			case 2:
				line += " # why " + strconv.Itoa(len(out))
			}
		}
		flow += strings.Count(line, "{") - strings.Count(line, "}")
		out = append(out, line)
	}
	text := strings.Join(out, []string{"\n", "\r\n"}[rnd.IntN(2)])
	if rnd.IntN(2) == 0 {
		text += "\n# the end\n"
	}
	return text
}

func TestUpdateDefined_RoughFiles(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	all := sampleUpdates(t)
	written := 0
	for i := range 6000 {
		s := all[i%len(all)]
		doc := roughUp(t, rnd, s)
		res, err := UpdateDefined([]byte(doc), s.target, []ResourceUpdate{s.update}, DefinedOptions{})
		require.NoError(t, err, "%s\n%s", s.target.Kind, doc)
		got, err := ReadContainers(res.Content, s.target)
		require.NoError(t, err)
		require.True(t, sameValues(s.update, got[s.update.ContainerName]), "%s\n---\n%s", doc, res.Content)
		assertLinesKept(t, s.target.Kind, doc, string(res.Content))
		again, err := UpdateDefined(res.Content, s.target, []ResourceUpdate{s.update}, DefinedOptions{})
		require.NoError(t, err)
		require.Equal(t, string(res.Content), string(again.Content))
		if t.Failed() {
			t.Logf("file:\n%s", doc)
			return
		}
		written++
	}
	assert.Equal(t, 6000, written)
}

// emptyRE finds empty values, which are replaced.
var emptyRE = regexp.MustCompile(`(?m)(\w):( \{\}| null| ~)( |,|\}|\r|$)`)
