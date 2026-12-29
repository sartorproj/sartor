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

package workload

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// operatorObjects are resources and what their operators create for them.
var operatorObjects = []string{`
apiVersion: rabbitmq.com/v1beta1
kind: RabbitmqCluster
metadata: {name: mq, namespace: apps, uid: mq}
spec: {replicas: 3, resources: {requests: {cpu: 300m}, limits: {memory: 2Gi}}}
`, `
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: mq-server, namespace: apps, uid: mq-server, ownerReferences: [{apiVersion: rabbitmq.com/v1beta1, kind: RabbitmqCluster, name: mq, uid: mq, controller: true}]}
spec:
  replicas: 3
  template:
    spec:
      containers:
      - {name: rabbitmq, resources: {requests: {cpu: 300m, memory: 1Gi}, limits: {memory: 2Gi}}}
      - {name: injected}
      initContainers: [{name: setup-container}]
`, `
apiVersion: kafka.strimzi.io/v1
kind: Kafka
metadata: {name: bus, namespace: apps, uid: bus}
spec: {entityOperator: {topicOperator: {}, userOperator: {resources: {requests: {cpu: 100m}}}}, cruiseControl: {}}
`, `
apiVersion: apps/v1
kind: Deployment
metadata: {name: bus-entity-operator, namespace: apps, uid: eo, ownerReferences: [{apiVersion: kafka.strimzi.io/v1, kind: Kafka, name: bus, uid: bus, controller: false}]}
spec: {template: {spec: {containers: [{name: topic-operator}, {name: user-operator, resources: {requests: {cpu: 100m}}}]}}}
`, `
apiVersion: kafka.strimzi.io/v1
kind: KafkaNodePool
metadata: {name: brokers, namespace: apps, uid: brokers, labels: {strimzi.io/cluster: bus}}
spec: {replicas: 3, resources: {requests: {memory: 4Gi}}}
`, `
apiVersion: core.strimzi.io/v1
kind: StrimziPodSet
metadata: {name: bus-brokers, namespace: apps, ownerReferences: [{apiVersion: kafka.strimzi.io/v1, kind: KafkaNodePool, name: brokers, uid: brokers, controller: false}]}
spec:
  pods:
  - {metadata: {name: bus-brokers-0}, spec: {containers: [{name: kafka, resources: {requests: {memory: 4Gi}, limits: {memory: 6Gi}}, env: [{name: KAFKA_HEAP_OPTS, value: "-Xms2g -Xmx3g"}]}]}}
  - {metadata: {name: bus-brokers-1}, spec: {containers: [{name: kafka, resources: {requests: {memory: 4Gi}, limits: {memory: 6Gi}}}]}}
  - {metadata: {name: bus-brokers-2}, spec: {containers: [{name: kafka, resources: {requests: {memory: 4Gi}, limits: {memory: 6Gi}}}]}}
`, `
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: pg, namespace: apps, uid: pg}
spec: {instances: 2, postgresql: {parameters: {shared_buffers: 2GB}}}
`, `
apiVersion: argoproj.io/v1alpha1
kind: Rollout
metadata: {name: shop, namespace: apps, uid: shop}
spec:
  template:
    spec:
      containers: [{name: app, resources: {requests: {cpu: 1}}}]
      initContainers: [{name: migrate}, {name: proxy, restartPolicy: Always, resources: {requests: {cpu: 50m}}}]
status: {replicas: 3, updatedReplicas: 1}
`, `
apiVersion: argoproj.io/v1alpha1
kind: Rollout
metadata: {name: checkout, namespace: apps, uid: checkout}
spec: {replicas: 4, workloadRef: {apiVersion: apps/v1, kind: Deployment, name: checkout-template}}
`, `
apiVersion: apps/v1
kind: Deployment
metadata: {name: checkout-template, namespace: apps, uid: checkout-template}
spec: {replicas: 0, template: {spec: {containers: [{name: checkout, resources: {requests: {cpu: 2}}}]}}}
`, `
apiVersion: argoproj.io/v1alpha1
kind: Rollout
metadata: {name: lost, namespace: apps, uid: lost}
spec: {workloadRef: {apiVersion: apps/v1, kind: Deployment, name: gone}}
`, `
apiVersion: clickhouse.altinity.com/v1
kind: ClickHouseInstallation
metadata: {name: ch, namespace: apps, uid: ch}
spec: {templates: {podTemplates: [{name: default, spec: {containers: [{name: clickhouse, resources: {requests: {cpu: 2}}}]}}]}}
`, `
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: chi-ch-main-0-0, namespace: apps, ownerReferences: [{apiVersion: clickhouse.altinity.com/v1, kind: ClickHouseInstallation, name: ch, uid: ch, controller: true}]}
spec: {replicas: 1, template: {spec: {containers: [{name: clickhouse, resources: {requests: {cpu: 2}}}]}}}
`, `
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: chi-ch-main-1-0, namespace: apps, ownerReferences: [{apiVersion: clickhouse.altinity.com/v1, kind: ClickHouseInstallation, name: ch, uid: ch, controller: true}]}
spec: {replicas: 1, template: {spec: {containers: [{name: clickhouse, resources: {requests: {cpu: 1}}}]}}}
`, `
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: chi-ch-tools-0, namespace: apps, uid: tools}
spec: {template: {spec: {containers: [{name: clickhouse}]}}}
`, `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: apps, uid: web}
spec: {template: {spec: {containers: [{name: app}]}}}
`, `
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata: {name: shop, namespace: apps}
spec: {scaleTargetRef: {apiVersion: argoproj.io/v1alpha1, kind: Rollout, name: shop}, maxReplicas: 9, metrics: [{type: Resource, resource: {name: cpu, target: {type: Utilization, averageUtilization: 70}}}]}
`}

func operatorScheme(t *testing.T) *fake.ClientBuilder {
	t.Helper()
	s := autoscalerScheme(t, false)
	registry, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	kinds := []targetkind.Object{{Group: "core.strimzi.io", Kind: "StrimziPodSet", Versions: []string{"v1"}}}
	for _, d := range registry.Definitions() {
		if !s.Recognizes(d.GroupKind().WithVersion(d.Versions[0])) {
			kinds = append(kinds, d.Object)
		}
	}
	for _, o := range kinds {
		gvk := o.GroupKind().WithVersion(o.Versions[0])
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(o.Kind+"List"), &unstructured.UnstructuredList{})
	}
	b := fake.NewClientBuilder().WithScheme(s)
	for _, manifest := range operatorObjects {
		u := &unstructured.Unstructured{}
		data, err := yaml.YAMLToJSON([]byte(manifest))
		require.NoError(t, err)
		require.NoError(t, u.UnmarshalJSON(data))
		typed, err := s.New(u.GroupVersionKind())
		require.NoError(t, err)
		if _, custom := typed.(*unstructured.Unstructured); custom {
			b.WithObjects(u)
			continue
		}
		require.NoError(t, yaml.Unmarshal([]byte(manifest), typed))
		b.WithObjects(typed.(client.Object))
	}
	return b
}

func operatorReader(t *testing.T, config string, funcs ...interceptor.Funcs) Reader {
	t.Helper()
	c, err := targetkind.ParseConfig([]byte(config))
	require.NoError(t, err)
	registry, err := targetkind.New(c)
	require.NoError(t, err)
	b := operatorScheme(t)
	for _, f := range funcs {
		b.WithInterceptorFuncs(f)
	}
	return Reader{Reader: b.Build(), TargetKinds: registry}
}

func identity(group, kind, name, component string) autoscalingv1alpha1.TargetIdentity {
	return autoscalingv1alpha1.TargetIdentity{Group: group, Kind: kind, Namespace: "apps", Name: name, Component: component, Cluster: "east"}
}

func resolve(t *testing.T, r Reader, id autoscalingv1alpha1.TargetIdentity) *Target {
	t.Helper()
	target, err := r.Resolve(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, id, target.ID)
	assert.Equal(t, "east", target.Metrics.Cluster)
	return target
}

func TestResolve_Generated(t *testing.T) {
	r := operatorReader(t, "")
	target := resolve(t, r, identity("rabbitmq.com", "RabbitmqCluster", "mq", ""))
	assert.Equal(t, metricsapi.Workload{Kind: "StatefulSet", Name: "mq-server", Cluster: "east"}, target.Metrics)
	assert.Equal(t, &autoscalingv1alpha1.PodSource{Kind: "StatefulSet", Names: []string{"mq-server"}}, target.PodSource())
	assert.Equal(t, []string{"injected"}, target.NotSized)
	assert.Equal(t, []string{"rabbitmq"}, target.SizedContainers())
	assert.Empty(t, target.Overridden, "a default of the operator overrides nothing")

	view, err := r.ReadTarget(t.Context(), nil, target, logr.Discard())
	require.NoError(t, err)
	assert.Equal(t, "1Gi", view.Current["rabbitmq"].Requests.Memory.String(), "with the default of the operator")
	assert.Equal(t, "2Gi", view.Current["rabbitmq"].Limits.Memory.String())
	assert.EqualValues(t, 3, *view.Replicas)
	assert.Empty(t, view.InitContainers, "the resource can't set the init container")

	target = resolve(t, r, identity("kafka.strimzi.io", "Kafka", "bus", "entity-operator"))
	assert.Equal(t, "Deployment/bus-entity-operator", target.Metrics.Kind+"/"+target.Metrics.Name)
	assert.Equal(t, []string{"topic-operator", "user-operator"}, target.SizedContainers())
}

func TestResolve_NotGenerated(t *testing.T) {
	r := operatorReader(t, "")
	target := resolve(t, r, identity("kafka.strimzi.io", "KafkaNodePool", "brokers", ""))
	assert.Equal(t, &autoscalingv1alpha1.PodSource{Kind: "StrimziPodSet", Names: []string{"bus-brokers"}, Through: "Itself"}, target.PodSource())
	assert.EqualValues(t, 3, *target.Replicas)
	assert.Equal(t, "6Gi", target.Containers[0].Resources.Limits.Memory().String(), "as in the pods")
	assert.Equal(t, []runtimecap.Cap{{Runtime: runtimecap.JVM, Setting: "-Xmx3g", Source: "env KAFKA_HEAP_OPTS", Bytes: 3 << 30}},
		target.MemorySettings["kafka"].Caps)

	target = resolve(t, r, identity("postgresql.cnpg.io", "Cluster", "pg", ""))
	assert.Equal(t, metricsapi.Workload{Kind: "Cluster", Name: "pg", Cluster: "east", Pods: metricsapi.PodsByItself}, target.Metrics)
	assert.EqualValues(t, 2, *target.Replicas)
	assert.Equal(t, []runtimecap.Cap{{
		Runtime: runtimecap.PostgreSQL, Setting: "shared_buffers=2GB", Source: "spec.postgresql.parameters.shared_buffers", Bytes: 2 << 30,
	}}, target.MemorySettings["postgres"].Caps)

	target = resolve(t, r, identity("argoproj.io", "Rollout", "shop", ""))
	view, err := r.ReadTarget(t.Context(), nil, target, logr.Discard())
	require.NoError(t, err)
	assert.EqualValues(t, 1, *view.Replicas, "the default of the API")
	assert.True(t, view.RollingOut)
	assert.Len(t, view.Current, 1)
	require.Len(t, view.InitContainers, 2)
	assert.Equal(t, "proxy", view.InitContainers[1].Name)
	require.Len(t, view.Autoscalers, 1, "the HPA of the Rollout")
	assert.EqualValues(t, 70, view.Autoscalers[0].UtilizationTargets[0].AverageUtilization)

	target = resolve(t, r, identity("argoproj.io", "Rollout", "checkout", ""))
	assert.Equal(t, "Rollout/checkout", target.Metrics.Kind+"/"+target.Metrics.Name, "its pods, not those of the Deployment")
	assert.Equal(t, "2", target.Containers[0].Resources.Requests.Cpu().String(), "from the Deployment")
	assert.EqualValues(t, 4, *target.Replicas)
}

func TestResolve_SeveralGenerated(t *testing.T) {
	target := resolve(t, operatorReader(t, ""), identity("clickhouse.altinity.com", "ClickHouseInstallation", "ch", "default"))
	assert.Equal(t, []string{"chi-ch-main-0-0", "chi-ch-main-1-0"}, target.Metrics.Names(), "not one that has a matching name but no owner")
	assert.EqualValues(t, 2, *target.Replicas)
	assert.Equal(t, []string{"clickhouse"}, target.Disagreeing)
}

func TestResolve_Overridden(t *testing.T) {
	r := operatorReader(t, "", interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		err := c.Get(ctx, key, obj, opts...)
		if u, ok := obj.(*unstructured.Unstructured); ok && err == nil && u.GetKind() == "RabbitmqCluster" {
			return unstructured.SetNestedField(u.Object, "3Gi", "spec", "resources", "requests", "memory")
		}
		return err
	}})
	target := resolve(t, r, identity("rabbitmq.com", "RabbitmqCluster", "mq", ""))
	assert.Equal(t, []string{"the memory request of container rabbitmq is 3Gi in the RabbitmqCluster, but 1Gi in StatefulSet mq-server"}, target.Overridden)
}

func TestResolve_Errors(t *testing.T) {
	tests := []struct {
		name   string
		config string
		id     autoscalingv1alpha1.TargetIdentity
		is     error
		want   string
	}{
		{"no API version", "", identity("apps", "Rollout", "shop", ""), ErrInvalidTarget, "set spec.target.apiVersion to argoproj.io/v1alpha1"},
		{"kind of several groups", "definitions: [{name: x, kinds: [{group: example.com, kind: Cluster, resource: clusters, versions: [v1], components: [{name: a, podSpec: spec}]}]}]",
			identity("apps", "Cluster", "pg", ""), ErrInvalidTarget, "example.com/v1 or postgresql.cnpg.io/v1"},
		{"no definition", "", identity("example.com", "App", "a", ""), ErrInvalidTarget, "no target kind definition for App.example.com"},
		{"disabled preset", "presets: {rabbitmq: {enabled: false}}", identity("rabbitmq.com", "RabbitmqCluster", "mq", ""), ErrInvalidTarget, "the preset rabbitmq, which defines RabbitmqCluster.rabbitmq.com, is turned off"},
		{"no component", "", identity("kafka.strimzi.io", "Kafka", "bus", ""), ErrInvalidTarget, "spec.target.component is required: it has entity-operator, cruise-control"},
		{"unknown component", "", identity("kafka.strimzi.io", "Kafka", "bus", "zookeeper"), ErrNotFound, "has no component zookeeper: it has entity-operator, cruise-control"},
		{"component of a kind without", "", identity("postgresql.cnpg.io", "Cluster", "pg", "instances"), ErrInvalidTarget, "spec.target.component must be empty"},
		{"component of a Deployment", "", identity("apps", "Deployment", "web", "app"), ErrInvalidTarget, "spec.target.component must be empty"},
		{"missing resource", "", identity("rabbitmq.com", "RabbitmqCluster", "none", ""), ErrNotFound, `"none" not found`},
		{"not created yet", "", identity("kafka.strimzi.io", "Kafka", "bus", "cruise-control"), ErrNotFound, "Kafka apps/bus has no Deployment bus-cruise-control"},
		{"missing pod template", "", identity("argoproj.io", "Rollout", "lost", ""), ErrNotFound, "its pod template is in Deployment apps/gone, which does not exist"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := operatorReader(t, tt.config).Resolve(t.Context(), tt.id)
			require.ErrorIs(t, err, tt.is)
			assert.Contains(t, err.Error(), tt.want)
		})
	}

	_, err := Reader{}.Resolve(t.Context(), identity("argoproj.io", "Rollout", "shop", ""))
	assert.ErrorIs(t, err, ErrInvalidTarget, "without definitions")
	target, err := Reader{}.Resolve(t.Context(), identity("extensions", "Deployment", "web", ""))
	require.NoError(t, err, "the API group of these kinds never mattered")
	assert.Nil(t, target.Definition)
	assert.Nil(t, target.PodSource())
}

// failGet makes reads of a kind fail.
func failGet(kind string, err error) interceptor.Funcs {
	return interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if obj.GetObjectKind().GroupVersionKind().Kind == kind {
			return err
		}
		return c.Get(ctx, key, obj, opts...)
	}}
}

func TestResolve_ReadFailures(t *testing.T) {
	id := identity("rabbitmq.com", "RabbitmqCluster", "mq", "")
	forbidden := apierrors.NewForbidden(schema.GroupResource{}, "mq", nil)
	_, err := operatorReader(t, "", failGet("RabbitmqCluster", forbidden)).Resolve(t.Context(), id)
	require.ErrorIs(t, err, ErrForbidden)
	assert.NotErrorIs(t, err, ErrNotFound)
	assert.Contains(t, err.Error(), "missing permission to get and list rabbitmqclusters.rabbitmq.com")

	_, err = operatorReader(t, "", failGet("RabbitmqCluster", errors.New("timeout"))).Resolve(t.Context(), id)
	for _, wrong := range []error{ErrForbidden, ErrNotFound, ErrInvalidTarget} {
		assert.NotErrorIs(t, err, wrong)
	}
	assert.Error(t, err)
}

func TestFindOwner(t *testing.T) {
	r := operatorReader(t, "")
	find := func(r Reader, kind, name string) *Owner {
		t.Helper()
		o, err := r.FindOwner(t.Context(), identity("apps", kind, name, ""))
		require.NoError(t, err)
		return o
	}
	assert.Equal(t, &Owner{ID: identity("rabbitmq.com", "RabbitmqCluster", "mq", "")}, find(r, "StatefulSet", "mq-server"))
	assert.Equal(t, &Owner{ID: identity("kafka.strimzi.io", "Kafka", "bus", "entity-operator")}, find(r, "Deployment", "bus-entity-operator"))
	assert.Equal(t, &Owner{ID: identity("argoproj.io", "Rollout", "checkout", ""), UsesTemplate: true}, find(r, "Deployment", "checkout-template"))
	assert.Nil(t, find(r, "Deployment", "web"))
	assert.Nil(t, find(r, "Deployment", "gone"))
	assert.Nil(t, find(operatorReader(t, "presets: {rabbitmq: {enabled: false}}"), "StatefulSet", "mq-server"))
	assert.Nil(t, find(Reader{Reader: r.Reader}, "StatefulSet", "mq-server"), "without definitions")

	o := find(operatorReader(t, "", failGet("Kafka", apierrors.NewForbidden(schema.GroupResource{}, "bus", nil))), "Deployment", "bus-entity-operator")
	assert.Equal(t, "bus", o.ID.Name)
	assert.True(t, o.ComponentUnknown)
	assert.Error(t, o.Unreadable)
}

func TestOwner_Targets(t *testing.T) {
	eo := identity("kafka.strimzi.io", "Kafka", "bus", "entity-operator")
	cc := identity("kafka.strimzi.io", "Kafka", "bus", "cruise-control")
	known := &Owner{ID: eo}
	assert.True(t, known.Targets(eo))
	assert.False(t, known.Targets(cc), "it has other pods")
	unknown := &Owner{ID: identity("kafka.strimzi.io", "Kafka", "bus", ""), ComponentUnknown: true}
	assert.True(t, unknown.Targets(eo))
	assert.True(t, unknown.Targets(cc))
	single := &Owner{ID: identity("rabbitmq.com", "RabbitmqCluster", "mq", "")}
	assert.False(t, single.Targets(identity("rabbitmq.com", "RabbitmqCluster", "mq", "server")), "that target is invalid and sizes nothing")
}

func TestMetricsOf(t *testing.T) {
	tl := &autoscalingv1alpha1.Tailoring{}
	tl.Namespace = "apps"
	tl.Spec.Target = autoscalingv1alpha1.TargetRef{APIVersion: "rabbitmq.com/v1beta1", Kind: "RabbitmqCluster", Name: "mq", Cluster: "east"}
	_, err := metricsapi.PodNameRegex(MetricsOf(tl))
	assert.Error(t, err, "its pods are not known before an analysis")

	id := tl.TargetIdentity()
	tl.Status.ObservedTarget = &id
	tl.Status.PodSource = &autoscalingv1alpha1.PodSource{Kind: "StatefulSet", Names: []string{"mq-server"}}
	assert.Equal(t, metricsapi.Workload{Kind: "StatefulSet", Name: "mq-server", Cluster: "east"}, MetricsOf(tl))
	tl.Spec.Target.Name = "other"
	assert.Equal(t, "other", MetricsOf(tl).Name, "the source is that of the target before")
}
