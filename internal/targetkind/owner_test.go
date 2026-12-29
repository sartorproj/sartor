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
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

// fakeCluster has objects by "Kind/name". Their UID is their ID.
type fakeCluster struct {
	objects map[string]*unstructured.Unstructured
	// fail has errors by ID or by "group/version".
	fail map[string]error
	gets []string
}

func (c *fakeCluster) get(_ context.Context, gvk schema.GroupVersionKind, key types.NamespacedName) (*unstructured.Unstructured, error) {
	id := gvk.Kind + "/" + key.Name
	c.gets = append(c.gets, id)
	if err := errors.Join(c.fail[id], c.fail[gvk.GroupVersion().String()]); err != nil {
		return nil, err
	}
	obj := c.objects[id]
	if obj == nil || obj.GroupVersionKind().Group != gvk.Group || obj.GetNamespace() != key.Namespace {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, key.Name)
	}
	return obj, nil
}

// add adds an object. Owners are IDs of objects; a "?" in front leaves out that
// the owner is the controller.
func (c *fakeCluster) add(t *testing.T, apiVersion, id, spec string, owners ...string) *unstructured.Unstructured {
	t.Helper()
	kind, name, _ := strings.Cut(id, "/")
	obj := parse(t, fmt.Sprintf("apiVersion: %s\nkind: %s\nmetadata: {name: %s, namespace: apps, uid: %q}\nspec: {%s}", apiVersion, kind, name, id, spec))
	refs := make([]metav1.OwnerReference, 0, len(owners))
	for _, o := range owners {
		o, notController := strings.CutPrefix(o, "?")
		owner := c.objects[o]
		require.NotNil(t, owner, o)
		ref := metav1.OwnerReference{APIVersion: owner.GetAPIVersion(), Kind: owner.GetKind(), Name: owner.GetName(), UID: owner.GetUID()}
		if !notController {
			ref.Controller = ptr.To(true)
		}
		refs = append(refs, ref)
	}
	if len(refs) > 0 {
		obj.SetOwnerReferences(refs)
	}
	if c.objects == nil {
		c.objects = map[string]*unstructured.Unstructured{}
	}
	c.objects[id] = obj
	return obj
}

func (c *fakeCluster) resolve(t *testing.T, config, id string) *Owner {
	t.Helper()
	r := &Resolver{Registry: newRegistry(t, config), Get: c.get}
	o, err := r.Resolve(t.Context(), c.objects[id])
	require.NoError(t, err)
	return o
}

func target(o *Owner) string {
	if o.Target == nil {
		return ""
	}
	return o.Target.Kind + "/" + o.Target.Name
}

var forbidden = apierrors.NewForbidden(schema.GroupResource{}, "", nil)

const (
	appsV1    = "apps/v1"
	strimziV1 = "kafka.strimzi.io/v1"
	rabbitV1  = "rabbitmq.com/v1beta1"
	redisV1   = "redis.redis.opstreelabs.in/v1beta2"
)

// newCluster has the objects that Kubernetes and the operators create, with the
// owner references they set.
func newCluster(t *testing.T) *fakeCluster {
	c := &fakeCluster{fail: map[string]error{}}
	c.add(t, appsV1, "Deployment/web", "")
	c.add(t, appsV1, "ReplicaSet/web-1", "", "Deployment/web")
	c.add(t, "v1", "Pod/web-1-a", "", "ReplicaSet/web-1")
	c.add(t, appsV1, "DaemonSet/agent", "")
	c.add(t, "v1", "Pod/agent-a", "", "DaemonSet/agent")
	c.add(t, "v1", "Pod/alone", "")

	c.add(t, "argoproj.io/v1alpha1", "Rollout/shop", "")
	c.add(t, appsV1, "ReplicaSet/shop-1", "", "Rollout/shop")
	c.add(t, "v1", "Pod/shop-1-a", "", "ReplicaSet/shop-1")

	c.add(t, "batch/v1", "CronJob/report", "")
	c.add(t, "batch/v1", "Job/report-1", "", "CronJob/report")
	c.add(t, "v1", "Pod/report-1-a", "", "Job/report-1")
	c.add(t, "batch/v1", "Job/import", "")
	c.add(t, "v1", "Pod/import-a", "", "Job/import")
	c.add(t, "keda.sh/v1alpha1", "ScaledJob/worker", "")
	c.add(t, "batch/v1", "Job/worker-x", "", "ScaledJob/worker")

	c.add(t, "postgresql.cnpg.io/v1", "Cluster/pg", "")
	c.add(t, "v1", "Pod/pg-1", "", "Cluster/pg")
	c.add(t, "batch/v1", "Job/pg-1-initdb", "", "Cluster/pg")
	c.add(t, "v1", "Pod/pg-1-initdb-a", "", "Job/pg-1-initdb")

	c.add(t, strimziV1, "Kafka/bus", "entityOperator: {topicOperator: {}}")
	c.add(t, strimziV1, "KafkaNodePool/brokers", "").SetLabels(map[string]string{"strimzi.io/cluster": "bus"})
	c.add(t, "core.strimzi.io/v1", "StrimziPodSet/bus-brokers", "", "?KafkaNodePool/brokers")
	c.add(t, "v1", "Pod/bus-brokers-0", "", "StrimziPodSet/bus-brokers")
	c.add(t, appsV1, "Deployment/bus-entity-operator", "", "?Kafka/bus")
	c.add(t, appsV1, "Deployment/bus-other", "", "Kafka/bus")

	c.add(t, rabbitV1, "RabbitmqCluster/mq", "")
	c.add(t, appsV1, "StatefulSet/mq-server", "", "RabbitmqCluster/mq")
	c.add(t, "v1", "Pod/mq-server-0", "", "StatefulSet/mq-server")

	c.add(t, redisV1, "RedisCluster/cache", "")
	c.add(t, appsV1, "StatefulSet/cache-leader", "", "RedisCluster/cache")
	c.add(t, appsV1, "StatefulSet/cache-follower", "", "RedisCluster/cache")

	c.add(t, "clickhouse.altinity.com/v1", "ClickHouseInstallation/ch", "templates: {podTemplates: [{name: default, spec: {}}]}")
	c.add(t, appsV1, "StatefulSet/chi-ch-main-0-1", "", "ClickHouseInstallation/ch")

	c.add(t, "elasticsearch.k8s.elastic.co/v1", "Elasticsearch/es", "nodeSets: [{name: hot}, {name: hot-2}]")
	c.add(t, appsV1, "StatefulSet/es-es-hot", "", "Elasticsearch/es")
	c.add(t, appsV1, "StatefulSet/es-es-hot-2", "", "Elasticsearch/es")
	return c
}

func TestResolve(t *testing.T) {
	c := newCluster(t)
	tests := []struct{ id, target, component string }{
		{"Pod/web-1-a", "Deployment/web", ""},
		{"Pod/agent-a", "DaemonSet/agent", ""},
		{"Pod/alone", "", ""},
		{"Pod/shop-1-a", "Rollout/shop", "pods"},
		{"Pod/report-1-a", "CronJob/report", "pods"},
		{"Job/report-1", "CronJob/report", "pods"},
		{"Pod/import-a", "Job/import", "pods"},
		{"Job/worker-x", "ScaledJob/worker", "pods"},
		{"Pod/pg-1", "Cluster/pg", "instances"},
		// Its pod isn't an instance, though the Cluster owns it.
		{"Pod/pg-1-initdb-a", "Cluster/pg", ""},
		{"Pod/bus-brokers-0", "KafkaNodePool/brokers", "kafka"},
		{"Deployment/bus-entity-operator", "Kafka/bus", "entity-operator"},
		{"Deployment/bus-other", "Kafka/bus", ""},
		{"StatefulSet/mq-server", "RabbitmqCluster/mq", "server"},
		{"Pod/mq-server-0", "RabbitmqCluster/mq", "server"},
		{"StatefulSet/cache-leader", "RedisCluster/cache", "leader"},
		{"StatefulSet/cache-follower", "RedisCluster/cache", "follower"},
		{"StatefulSet/chi-ch-main-0-1", "ClickHouseInstallation/ch", "default"},
		{"StatefulSet/es-es-hot", "Elasticsearch/es", "hot"},
		{"StatefulSet/es-es-hot-2", "Elasticsearch/es", "hot-2"},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			o := c.resolve(t, "", tt.id)
			assert.Equal(t, tt.target, target(o))
			assert.Equal(t, tt.component, o.Component)
			assert.Equal(t, tt.target != "", o.Generated)
			assert.Nil(t, o.Unknown)
			assert.NoError(t, o.Unreadable)
		})
	}
}

func TestResolve_ObjectWithoutOwner(t *testing.T) {
	c := newCluster(t)
	o := c.resolve(t, "", "Deployment/web")
	assert.Equal(t, &Owner{Target: &Ref{schema.GroupKind{Group: "apps", Kind: "Deployment"}, "apps", "web"}}, o)
	assert.Empty(t, c.gets, "nothing to read")

	o = c.resolve(t, "", "RabbitmqCluster/mq")
	assert.Equal(t, "RabbitmqCluster/mq", target(o))
	assert.Equal(t, "server", o.Component)
	assert.False(t, o.Generated)
}

// Without the preset, everything is as before: the StatefulSet is the target.
func TestResolve_DisabledPreset(t *testing.T) {
	c := newCluster(t)
	o := c.resolve(t, "presets: {rabbitmq: {enabled: false}}", "Pod/mq-server-0")
	assert.Equal(t, "StatefulSet/mq-server", target(o))
	assert.Equal(t, "RabbitmqCluster", o.Unknown.Kind, "but the caller can tell that an operator manages it")
}

func TestResolve_UnknownOwner(t *testing.T) {
	c := newCluster(t)
	c.add(t, "example.com/v1", "App/a", "")
	c.add(t, appsV1, "Deployment/a", "", "App/a")
	o := c.resolve(t, "", "Deployment/a")
	assert.Equal(t, "Deployment/a", target(o))
	assert.False(t, o.Generated)
	assert.Equal(t, &Ref{schema.GroupKind{Group: "example.com", Kind: "App"}, "apps", "a"}, o.Unknown)

	// The same kind in another API group is another kind.
	c.add(t, "cluster.x-k8s.io/v1beta1", "Cluster/infra", "")
	c.add(t, "v1", "Pod/infra-1", "", "Cluster/infra")
	o = c.resolve(t, "", "Pod/infra-1")
	assert.Nil(t, o.Target)
	assert.Equal(t, "cluster.x-k8s.io", o.Unknown.Group)
}

// References that only tie the life of two objects together say nothing about
// who manages them.
func TestResolve_NotTheController(t *testing.T) {
	c := newCluster(t)
	c.add(t, appsV1, "Deployment/side", "", "?Deployment/web")
	assert.Equal(t, "Deployment/side", target(c.resolve(t, "", "Deployment/side")))

	c.add(t, appsV1, "Deployment/ui", "", "?Kafka/bus", "?RabbitmqCluster/mq")
	o := c.resolve(t, "", "Deployment/ui")
	assert.Equal(t, "Deployment/ui", target(o), "Kafka creates Deployments, but not one of this name")
	assert.Nil(t, o.Unknown)

	// The controller wins over other owners.
	c.add(t, appsV1, "StatefulSet/bus-entity-operator", "", "?Kafka/bus", "RabbitmqCluster/mq")
	assert.Equal(t, "RabbitmqCluster/mq", target(c.resolve(t, "", "StatefulSet/bus-entity-operator")))
}

func TestResolve_Ambiguous(t *testing.T) {
	c := newCluster(t)
	c.add(t, redisV1, "Redis/both", "")
	c.add(t, redisV1, "RedisReplication/both", "")
	c.add(t, appsV1, "StatefulSet/both", "", "?Redis/both", "?RedisReplication/both")
	o := c.resolve(t, "", "StatefulSet/both")
	assert.Equal(t, "StatefulSet/both", target(o))
	assert.Len(t, o.Ambiguous, 2)
}

func TestResolve_StaleReferences(t *testing.T) {
	c := newCluster(t)
	delete(c.objects, "RabbitmqCluster/mq")
	assert.Equal(t, "StatefulSet/mq-server", target(c.resolve(t, "", "Pod/mq-server-0")), "the owner is gone")

	c.add(t, rabbitV1, "RabbitmqCluster/mq", "").SetUID("another")
	assert.Equal(t, "StatefulSet/mq-server", target(c.resolve(t, "", "Pod/mq-server-0")), "a new one has its name")
}

func TestResolve_MissingPermission(t *testing.T) {
	c := newCluster(t)
	c.fail["RabbitmqCluster/mq"] = forbidden
	o := c.resolve(t, "", "StatefulSet/mq-server")
	assert.Equal(t, "RabbitmqCluster/mq", target(o), "a change of the StatefulSet would be reverted")
	assert.True(t, apierrors.IsForbidden(o.Unreadable))
	assert.Empty(t, o.Component)

	// Kafka isn't marked as the controller.
	c.fail["Kafka/bus"] = forbidden
	o = c.resolve(t, "", "Deployment/bus-entity-operator")
	assert.Equal(t, "Kafka/bus", target(o))
	assert.True(t, apierrors.IsForbidden(o.Unreadable))

	c.fail["KafkaNodePool/brokers"] = forbidden
	o = c.resolve(t, "", "Pod/bus-brokers-0")
	assert.Equal(t, "KafkaNodePool/brokers", target(o))

	// Kafka doesn't create this one, which its name tells without reading it.
	c.add(t, appsV1, "Deployment/ui", "", "?Kafka/bus")
	o = c.resolve(t, "", "Deployment/ui")
	assert.Equal(t, "Deployment/ui", target(o))
	assert.NoError(t, o.Unreadable)

	// Without the ReplicaSet nothing is known, and a guess would be wrong.
	c.fail["ReplicaSet/shop-1"] = forbidden
	_, err := (&Resolver{Registry: newRegistry(t, ""), Get: c.get}).Resolve(t.Context(), c.objects["Pod/shop-1-a"])
	require.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err))
	assert.Contains(t, err.Error(), "read ReplicaSet apps/shop-1, which owns Pod apps/shop-1-a")
}

// A failure that can pass must not change the target.
func TestResolve_OtherFailures(t *testing.T) {
	c := newCluster(t)
	c.fail["RabbitmqCluster/mq"] = apierrors.NewTimeoutError("slow", 1)
	_, err := (&Resolver{Registry: newRegistry(t, ""), Get: c.get}).Resolve(t.Context(), c.objects["StatefulSet/mq-server"])
	require.Error(t, err)
	assert.Contains(t, err.Error(), "find the owner of StatefulSet apps/mq-server")
}

// An old reference can have a version that isn't served any more, and an old
// cluster doesn't serve the newest one.
func TestResolve_Versions(t *testing.T) {
	c := newCluster(t)
	noV1 := &meta.NoKindMatchError{GroupKind: kafkaKind, SearchedVersions: []string{"v1"}}
	refs := c.objects["Deployment/bus-entity-operator"].GetOwnerReferences()
	refs[0].APIVersion = "kafka.strimzi.io/v1beta1"
	c.objects["Deployment/bus-entity-operator"].SetOwnerReferences(refs)
	assert.Equal(t, "Kafka/bus", target(c.resolve(t, "", "Deployment/bus-entity-operator")))

	c.fail[strimziV1] = noV1
	o := c.resolve(t, "", "Deployment/bus-entity-operator")
	assert.Equal(t, "entity-operator", o.Component, "read as v1beta2")
	assert.NoError(t, o.Unreadable)

	c.fail["kafka.strimzi.io/v1beta2"] = noV1
	o = c.resolve(t, "", "Deployment/bus-entity-operator")
	assert.Equal(t, "Kafka/bus", target(o))
	assert.ErrorContains(t, o.Unreadable, "no matches for kind")
}

func TestResolve_BrokenChains(t *testing.T) {
	c := newCluster(t)
	a := c.add(t, rabbitV1, "RabbitmqCluster/a", "")
	b := c.add(t, rabbitV1, "RabbitmqCluster/b", "", "RabbitmqCluster/a")
	a.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: rabbitV1, Kind: b.GetKind(), Name: "b", UID: b.GetUID(), Controller: ptr.To(true)}})
	r := &Resolver{Registry: newRegistry(t, ""), Get: c.get}
	_, err := r.Resolve(t.Context(), a)
	assert.ErrorContains(t, err, "form a loop")

	last := "RabbitmqCluster/mq"
	for i := range maxOwners + 1 {
		id := fmt.Sprintf("RabbitmqCluster/deep-%d", i)
		c.add(t, rabbitV1, id, "", last)
		last = id
	}
	_, err = r.Resolve(t.Context(), c.objects[last])
	assert.ErrorContains(t, err, "more than 10 levels")
}
