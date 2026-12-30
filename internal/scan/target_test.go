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

package scan

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const ownerBus = "ownerReferences: [{apiVersion: kafka.strimzi.io/v1, kind: Kafka, name: bus, uid: bus}]"

var kindObjects = []string{
	`{apiVersion: rabbitmq.com/v1beta1, kind: RabbitmqCluster, metadata: {name: mq, namespace: apps, uid: mq}, spec: {replicas: 3, resources: {requests: {cpu: 1, memory: 1Gi}}}}`,
	`{apiVersion: apps/v1, kind: StatefulSet, metadata: {name: mq-server, namespace: apps, ownerReferences: [{apiVersion: rabbitmq.com/v1beta1, kind: RabbitmqCluster, name: mq, uid: mq}]},
	  spec: {replicas: 3, template: {spec: {containers: [{name: rabbitmq, resources: {requests: {cpu: 1, memory: 1Gi}}}, {name: added, resources: {requests: {cpu: 1, memory: 1Gi}}}]}}}}`,
	`{apiVersion: kafka.strimzi.io/v1, kind: Kafka, metadata: {name: bus, namespace: apps, uid: bus}, spec: {entityOperator: {topicOperator: {}}, cruiseControl: {}}}`,
	`{apiVersion: apps/v1, kind: Deployment, metadata: {name: bus-entity-operator, namespace: apps, ` + ownerBus + `}, spec: {template: {spec: {containers: [{name: topic-operator, resources: {requests: {cpu: 1, memory: 1Gi}}}]}}}}`,
	`{apiVersion: apps/v1, kind: Deployment, metadata: {name: bus-cruise-control, namespace: apps, ` + ownerBus + `}, spec: {template: {spec: {containers: [{name: cruise-control, resources: {requests: {cpu: 1, memory: 1Gi}}}]}}}}`,
	`{apiVersion: kafka.strimzi.io/v1, kind: KafkaNodePool, metadata: {name: brokers, namespace: apps, uid: brokers, labels: {strimzi.io/cluster: bus}}, spec: {replicas: 1}}`,
	`{apiVersion: core.strimzi.io/v1, kind: StrimziPodSet, metadata: {name: bus-brokers, namespace: apps, ownerReferences: [{apiVersion: kafka.strimzi.io/v1, kind: KafkaNodePool, name: brokers, uid: brokers}]},
	  spec: {pods: [{spec: {containers: [{name: kafka, resources: {requests: {cpu: 2, memory: 4Gi}}}]}}]}}`,
	`{apiVersion: argoproj.io/v1alpha1, kind: Rollout, metadata: {name: shop, namespace: apps, uid: shop}, spec: {replicas: 2, workloadRef: {apiVersion: apps/v1, kind: Deployment, name: shop-template}}}`,
	`{apiVersion: apps/v1, kind: Deployment, metadata: {name: shop-template, namespace: apps}, spec: {replicas: 0, template: {spec: {containers: [{name: app, resources: {requests: {cpu: 1, memory: 1Gi}}}]}}}}`,
	`{apiVersion: apps/v1, kind: Deployment, metadata: {name: managed, namespace: apps, ownerReferences: [{apiVersion: example.com/v1, kind: Example, name: x, uid: x, controller: true}]},
	  spec: {template: {spec: {containers: [{name: app, resources: {requests: {cpu: 1, memory: 1Gi}}}]}}}}`,
	`{apiVersion: apps/v1, kind: Deployment, metadata: {name: web, namespace: apps}, spec: {template: {spec: {containers: [{name: app, resources: {requests: {cpu: 1, memory: 1Gi}}}]}}}}`,
}

// kindsReader has kindObjects behind an API that serves all presets, and only
// allows to list.
func kindsReader(t *testing.T, forbidden ...string) (client.Client, *targetkind.Registry) {
	t.Helper()
	registry, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	kinds := make([]targetkind.Object, 1, 1+len(registry.Definitions()))
	kinds[0] = targetkind.Object{Group: "core.strimzi.io", Kind: "StrimziPodSet", Versions: []string{"v1"}}
	for _, d := range registry.Definitions() {
		kinds = append(kinds, d.Object)
	}
	versions := make([]schema.GroupVersion, 0, len(kinds))
	for _, o := range kinds {
		versions = append(versions, schema.GroupVersion{Group: o.Group, Version: o.Versions[0]})
	}
	mapper := meta.NewDefaultRESTMapper(versions)
	for _, o := range kinds {
		gvk := o.GroupKind().WithVersion(o.Versions[0])
		mapper.Add(gvk, meta.RESTScopeNamespace)
		if !scheme.Recognizes(gvk) {
			scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
			scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(o.Kind+"List"), &unstructured.UnstructuredList{})
		}
	}
	b := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper)
	for _, manifest := range kindObjects {
		b.WithObjects(parseObject(t, scheme, manifest))
	}
	return b.WithInterceptorFuncs(interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return apierrors.NewForbidden(schema.GroupResource{}, key.Name, nil)
		},
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			if u, ok := l.(*unstructured.UnstructuredList); ok {
				for _, kind := range forbidden {
					if u.GetKind() == kind+"List" {
						return apierrors.NewForbidden(schema.GroupResource{Resource: kind}, "", nil)
					}
				}
			}
			return c.List(ctx, l, opts...)
		},
	}).Build(), registry
}

func parseObject(t *testing.T, scheme *runtime.Scheme, manifest string) client.Object {
	t.Helper()
	u := &unstructured.Unstructured{}
	data, err := yaml.YAMLToJSON([]byte(manifest))
	require.NoError(t, err)
	require.NoError(t, u.UnmarshalJSON(data))
	typed, err := scheme.New(u.GroupVersionKind())
	require.NoError(t, err)
	if _, custom := typed.(*unstructured.Unstructured); custom {
		return u
	}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, typed))
	return typed.(client.Object)
}

// kindsSource has usage for the containers of all pods, and records what is
// asked for.
func kindsSource(asked chan<- metricsapi.Workload) *metricstest.Source {
	return &metricstest.Source{
		GetContainerMetricsFunc: func(_ context.Context, _ string, w metricsapi.Workload, _ time.Duration) ([]metricsapi.ContainerMetrics, error) {
			asked <- w
			names := []string{"app", "rabbitmq", "added", "topic-operator", "cruise-control", "kafka"}
			out := make([]metricsapi.ContainerMetrics, 0, len(names))
			for _, name := range names {
				c := usage("200m", "256Mi")[0]
				c.ContainerName = name
				out = append(out, c)
			}
			return out, nil
		},
	}
}

func scanKinds(t *testing.T, forbidden ...string) (*Report, map[metricsapi.Workload]bool) {
	t.Helper()
	c, registry := kindsReader(t, forbidden...)
	asked := make(chan metricsapi.Workload, 1000)
	r, err := Run(t.Context(), c, kindsSource(asked), testPrices(), Options{TargetKinds: registry, Now: func() time.Time { return testNow }})
	require.NoError(t, err)
	close(asked)
	workloads := map[metricsapi.Workload]bool{}
	for w := range asked {
		workloads[w] = true
	}
	return r, workloads
}

func TestRun_TargetKinds(t *testing.T) {
	r, asked := scanKinds(t)
	assert.Empty(t, r.Warnings)
	assert.Empty(t, r.Skipped)
	got := map[string]Workload{}
	for _, w := range r.Workloads {
		key := w.Kind + "/" + w.Name
		if w.Component != "" {
			key += "/" + w.Component
		}
		require.NotContains(t, got, key)
		got[key] = w
	}
	assert.ElementsMatch(t, []string{
		"RabbitmqCluster/mq", "Kafka/bus/entity-operator", "Kafka/bus/cruise-control", "KafkaNodePool/brokers",
		"Rollout/shop", "Deployment/managed", "Deployment/web",
	}, keys(got), "each workload once, and the resource instead of what it generated")
	assert.Equal(t, map[metricsapi.Workload]bool{
		{Kind: "StatefulSet", Name: "mq-server"}:                           true,
		{Kind: "Deployment", Name: "bus-entity-operator"}:                  true,
		{Kind: "Deployment", Name: "bus-cruise-control"}:                   true,
		{Kind: "StrimziPodSet", Name: "bus-brokers", Pods: "Itself"}:       true,
		{Kind: "Rollout", Name: "shop", Pods: metricsapi.PodsByReplicaSet}: true,
		{Kind: "Deployment", Name: "managed"}:                              true,
		{Kind: "Deployment", Name: "web"}:                                  true,
	}, asked)

	mq := got["RabbitmqCluster/mq"]
	assert.Equal(t, "rabbitmq.com", mq.Group)
	assert.EqualValues(t, 3, mq.Replicas)
	require.Len(t, mq.Containers, 1, "the resource can't set the added one")
	assert.Empty(t, got["Deployment/web"].Group, "as before")
	assert.EqualValues(t, 1, got["KafkaNodePool/brokers"].Replicas)
	assert.EqualValues(t, 2, got["Rollout/shop"].Replicas)
	assert.Contains(t, got["Deployment/managed"].Notes, "Example x manages this workload and can revert changes to it.")
	text := write(t, r, FormatTable)
	assert.Contains(t, text, "apps/Kafka/bus/cruise-control")
}

func keys(m map[string]Workload) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A workload whose resource can't be read isn't reported as if it could be
// changed.
func TestRun_TargetKindsForbidden(t *testing.T) {
	r, _ := scanKinds(t, "RabbitmqCluster", "StrimziPodSet")
	reasons := map[string]string{}
	for _, s := range r.Skipped {
		reasons[s.Kind+"/"+s.Name] = s.Reason
		assert.Contains(t, s.Message, "missing permission to get and list")
	}
	assert.Equal(t, map[string]string{"RabbitmqCluster/mq": SkippedNoPermission, "KafkaNodePool/brokers": SkippedNoPermission}, reasons)
	assert.NotContains(t, byName(r), "mq-server")
	assert.Equal(t, []string{"RabbitmqClusters are not part of the report: missing permission to get and list rabbitmqclusters.rabbitmq.com"}, r.Warnings)
	assert.Equal(t, 5, r.Totals.Analyzed)
}

// Without the definitions, a scan is as it was.
func TestRun_WithoutTargetKinds(t *testing.T) {
	c, _ := kindsReader(t)
	asked := make(chan metricsapi.Workload, 1000)
	r, err := Run(t.Context(), c, kindsSource(asked), testPrices(), Options{Now: func() time.Time { return testNow }})
	require.NoError(t, err)
	names := byName(r)
	for _, name := range []string{"mq-server", "bus-entity-operator", "bus-cruise-control", "managed", "web"} {
		assert.Contains(t, names, name)
		assert.Empty(t, names[name].Group)
	}
	assert.Len(t, names, 5)
}
