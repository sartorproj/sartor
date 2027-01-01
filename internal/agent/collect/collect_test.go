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

package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	discoveryfake "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
	"github.com/sartorproj/sartor/internal/targetkind"
)

func registry(t *testing.T) *targetkind.Registry {
	t.Helper()
	r, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	return r
}

func find(t *testing.T, group, kind string) *Collector {
	t.Helper()
	for _, c := range All(registry(t)) {
		if c.Group == group && c.Kind == kind {
			return c
		}
	}
	t.Fatalf("no collector for %s", kind)
	return nil
}

func parse(t *testing.T, manifest string) *unstructured.Unstructured {
	t.Helper()
	data, err := yaml.YAMLToJSON([]byte(manifest))
	require.NoError(t, err)
	u := &unstructured.Unstructured{}
	require.NoError(t, u.UnmarshalJSON(data), manifest)
	return u
}

func collected(t *testing.T, manifest string) *Item {
	t.Helper()
	u := parse(t, manifest)
	i, err := find(t, u.GroupVersionKind().Group, u.GetKind()).item(u)
	require.NoError(t, err)
	return i
}

func content(t *testing.T, i *Item) string {
	t.Helper()
	require.NotNil(t, i.Object)
	require.True(t, json.Valid(i.Object.GetContent()))
	return string(i.Object.GetContent())
}

const metadata = `
metadata:
  name: web
  namespace: shop
  uid: u1
  generation: 3
  resourceVersion: "77"
  labels: {app: web}
  managedFields: [{manager: secret}]
  annotations:
    kubectl.kubernetes.io/last-applied-configuration: secret
    sartor.sartorproj.io/oom-patched: "true"
    argocd.argoproj.io/tracking-id: "a:apps/Deployment:shop/web"
`

func TestWorkload(t *testing.T) {
	deployment := func(replicas, updated string) string {
		return "apiVersion: apps/v1\nkind: Deployment" + metadata + `
spec:
  replicas: 3
  template:
    metadata: {annotations: {a: secret}}
    spec:
      serviceAccountName: secret
      initContainers: [{name: init, args: [secret]}]
      containers:
      - name: app
        image: secret
        command: [java, -Dpassword=secret, -Xmx512m]
        env: [{name: PASSWORD, value: secret}, {name: KAFKA_HEAP_OPTS, value: -Xmx1g}]
        resources: {requests: {cpu: 100m}, limits: {memory: 1Gi}}
status: {observedGeneration: 3, replicas: ` + replicas + `, updatedReplicas: ` + updated + `, conditions: [{message: secret}]}
`
	}
	i := collected(t, deployment("3", "3"))
	assert.JSONEq(t, `{"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": {"name": "web", "namespace": "shop", "uid": "u1", "generation": 3, "labels": {"app": "web"},
			"annotations": {"sartor.sartorproj.io/oom-patched": "true", "argocd.argoproj.io/tracking-id": "a:apps/Deployment:shop/web"}},
		"spec": {"replicas": 3, "template": {"spec": {"initContainers": [{"name": "init"}],
			"containers": [{"name": "app", "resources": {"requests": {"cpu": "100m"}, "limits": {"memory": "1Gi"}}}]}}},
		"status": {"observedGeneration": 3, "replicas": 3, "updatedReplicas": 3}}`, content(t, i))
	require.Len(t, i.Object.GetMemory(), 1)
	m := i.Object.GetMemory()[0]
	assert.Equal(t, "spec.template.spec.containers[name=app]", m.GetPath())
	assert.Equal(t, int64(512<<20), m.GetEffective()[0].GetBytes())
	assert.Empty(t, m.GetVariables(), "only an operator reads KAFKA_HEAP_OPTS")
	assert.NotContains(t, i.Object.String(), "secret")

	scaled, rolling := collected(t, deployment("5", "5")), collected(t, deployment("5", "2"))
	assert.NotEqual(t, i.Object.GetHash(), scaled.Object.GetHash())
	assert.Equal(t, i.Stable, scaled.Stable)
	assert.NotEqual(t, i.Stable, rolling.Stable)

	owned := parse(t, deployment("3", "3"))
	controller := true
	owned.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "kafka.strimzi.io/v1", Kind: "Kafka", Name: "k", UID: "1", Controller: &controller}})
	o, err := find(t, "apps", "Deployment").item(owned)
	require.NoError(t, err)
	assert.Equal(t, "env KAFKA_HEAP_OPTS", o.Object.GetMemory()[0].GetVariables()[0].GetSource())
	assert.Contains(t, content(t, o), "ownerReferences")
}

func TestHPA(t *testing.T) {
	i := collected(t, "apiVersion: autoscaling/v2\nkind: HorizontalPodAutoscaler"+metadata+`
spec:
  scaleTargetRef: {apiVersion: apps/v1, kind: Deployment, name: web}
  minReplicas: 2
  maxReplicas: 9
  metrics:
  - {type: ContainerResource, containerResource: {name: cpu, container: app, target: {type: AverageValue, averageValue: 300m}}}
  behavior: {scaleUp: {tolerance: 50m}}
status:
  desiredReplicas: 4
  currentReplicas: 3
  conditions: [{type: ScalingActive, status: "True"}]
  currentMetrics: [{type: ContainerResource, containerResource: {name: cpu, container: app, current: {averageValue: 250m}}}]
`)
	for _, want := range []string{
		`"averageValue":"300m"`, `"container":"app"`, `"scaleTargetRef":{"apiVersion":"apps/v1"`, `"tolerance":"50m"`,
		`"currentMetrics"`, `"desiredReplicas":4`, `"ScalingActive"`,
	} {
		assert.Contains(t, content(t, i), want)
	}
}

func TestScaledObject(t *testing.T) {
	i := collected(t, `
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: web
  namespace: shop
  annotations: {autoscaling.keda.sh/paused: "true", autoscaling.keda.sh/paused-replicas: "3", autoscaling.keda.sh/paused-scale-in: "true", autoscaling.keda.sh/paused-scale-out: "true", other: secret}
spec:
  scaleTargetRef: {name: web, apiVersion: apps/v1, kind: Deployment}
  minReplicaCount: 1
  idleReplicaCount: 0
  maxReplicaCount: 20
  fallback: {failureThreshold: 3, replicas: 6}
  advanced:
    horizontalPodAutoscalerConfig: {name: custom, behavior: {scaleDown: {tolerance: 10m}}}
    scalingModifiers: {formula: "a + b", target: "5"}
  triggers:
  - {type: cpu, name: a, metricType: Utilization, metadata: {value: "60", containerName: app, other: secret}}
  - {type: memory, metadata: {type: AverageValue, value: 1Gi}}
  - {type: postgresql, name: b, metricType: AverageValue, metadata: {connection: "postgres://secret@db", value: secret}, authenticationRef: {name: secret}}
status: {hpaName: custom, conditions: [{type: Ready, status: "True"}], externalMetricNames: [secret]}
`)
	got := content(t, i)
	assert.NotContains(t, got, "secret")
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(got), &out))
	spec := out["spec"].(map[string]any)
	for _, f := range []string{"minReplicaCount", "idleReplicaCount", "maxReplicaCount", "fallback", "scaleTargetRef"} {
		assert.Contains(t, spec, f)
	}
	assert.Len(t, out["metadata"].(map[string]any)["annotations"], 4)
	assert.Equal(t, []any{
		map[string]any{"type": "cpu", "name": "a", "metricType": "Utilization", "metadata": map[string]any{"value": "60", "containerName": "app"}},
		map[string]any{"type": "memory", "metadata": map[string]any{"type": "AverageValue", "value": "1Gi"}},
		map[string]any{"type": "postgresql", "name": "b", "metricType": "AverageValue"},
	}, spec["triggers"])
	assert.Contains(t, got, `"scalingModifiers":{"formula":"a + b","target":"5"}`)
	assert.Contains(t, got, `"hpaName":"custom"`)
}

func TestFlux(t *testing.T) {
	i := collected(t, "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease"+metadata+`
spec:
  suspend: true
  kubeConfig: {secretRef: {name: secret}}
  values: {password: secret}
  valuesFrom: [{kind: Secret, name: secret, targetPath: resources.limits}, {kind: ConfigMap, name: secret}]
status:
  conditions: [{type: Released, status: "True"}, {type: Ready, status: "False", reason: InstallFailed, message: secret}]
`)
	got := content(t, i)
	assert.NotContains(t, got, "secret")
	assert.Contains(t, got, `"spec":{"kubeConfig":{},"suspend":true,"valuesFrom":[{"targetPath":"resources.limits"},{}]}`)
	assert.Contains(t, got, `"conditions":[{"reason":"InstallFailed","status":"False","type":"Ready"}]`)
}

func TestTargetKinds(t *testing.T) {
	data, err := os.ReadFile("../../targetkind/testdata/samples.yaml")
	require.NoError(t, err)
	collectors := map[schema.GroupKind]*Collector{}
	for _, c := range All(registry(t)) {
		assert.NotContains(t, collectors, c.GroupKind(), "twice")
		assert.NotEmpty(t, c.Resource)
		assert.Contains(t, Capabilities(), c.Capability)
		collectors[c.GroupKind()] = c
	}
	for doc := range strings.SplitSeq(string(data), "\n---\n") {
		u := parse(t, doc)
		if u.GetKind() == "" {
			continue
		}
		c := collectors[u.GroupVersionKind().GroupKind()]
		if c == nil {
			continue
		}
		i, err := c.item(u)
		require.NoError(t, err)
		assert.NotContains(t, content(t, i), `"env"`)
		assert.Less(t, len(content(t, i)), 4000)
	}
	pods := parse(t, `
apiVersion: core.strimzi.io/v1
kind: StrimziPodSet
metadata: {name: brokers, namespace: kafka, ownerReferences: [{apiVersion: kafka.strimzi.io/v1, kind: Kafka, name: k, uid: a}]}
spec:
  pods:
  - spec: {containers: [{name: kafka, env: [{name: KAFKA_HEAP_OPTS, value: -Xmx2g}, {name: P, value: secret}], resources: {limits: {memory: 4Gi}}}]}
  - spec: {containers: [{name: kafka}]}
`)
	i, err := collectors[pods.GroupVersionKind().GroupKind()].item(pods)
	require.NoError(t, err)
	assert.NotContains(t, i.Object.String(), "secret")
	require.Len(t, i.Object.GetMemory(), 1)
	assert.Equal(t, "spec.pods[0].spec.containers[name=kafka]", i.Object.GetMemory()[0].GetPath())
	assert.Equal(t, int64(2<<30), i.Object.GetMemory()[0].GetVariables()[0].GetBytes())
}

func TestItem_TooLargeAndNUL(t *testing.T) {
	c := find(t, groupSartor, "Tailoring")
	big := parse(t, "apiVersion: autoscaling.sartorproj.io/v1alpha1\nkind: Tailoring\nmetadata: {name: big, namespace: a}\nspec: {}")
	big.Object["spec"] = map[string]any{"x": strings.Repeat("x", agentlink.MaxObject)}
	small := parse(t, "apiVersion: autoscaling.sartorproj.io/v1alpha1\nkind: Tailoring\nmetadata: {name: small, namespace: a}\nspec: {}")
	small.Object["spec"] = map[string]any{"a\x00": []any{"b\x00", int64(1), `\u0000`}}
	s := store{c}
	require.NoError(t, s.Replace([]any{big, small}, "1"))
	status := c.Status()
	assert.Equal(t, 2, status.Count)
	assert.Equal(t, 1, status.Omitted)
	c.Items(func(i *Item) {
		assert.Equal(t, "small", i.Key.Name)
		assert.Contains(t, content(t, i), `{"a�":["b�",1,"\\u0000"]}`)
	})
	require.NoError(t, s.Delete(big))
	assert.Zero(t, c.Status().Omitted)
	require.NoError(t, s.Update(small))
	assert.Equal(t, 1, c.Status().Count)
	require.Error(t, s.Delete("x"))
	require.NoError(t, s.Resync())
}

func TestJobsOfCronJobs(t *testing.T) {
	c := find(t, "batch", "Job")
	job := parse(t, "apiVersion: batch/v1\nkind: Job\nmetadata: {name: a, namespace: b, ownerReferences: [{apiVersion: batch/v1, kind: CronJob, name: c, uid: d, controller: true}]}\nspec: {}")
	require.NoError(t, store{c}.Add(job))
	assert.Zero(t, c.Status().Count)
	owned := job.DeepCopy()
	job.SetOwnerReferences(nil)
	require.NoError(t, store{c}.Add(job))
	assert.Equal(t, 1, c.Status().Count)
	require.NoError(t, store{c}.Update(owned))
	assert.Zero(t, c.Status().Count, "a CronJob has adopted it")
	require.NoError(t, store{c}.Replace([]any{owned}, "1"))
	assert.Zero(t, c.Status().Omitted)
}

// What a warning quotes can come from any other variable.
func TestWorkload_WarningsHaveNoValues(t *testing.T) {
	i := collected(t, `
apiVersion: apps/v1
kind: Deployment
metadata: {name: a, namespace: b}
spec:
  template:
    spec:
      containers:
      - name: app
        args: [--max-old-space-size=$(PASSWORD)]
        env:
        - {name: PASSWORD, value: hunter2}
        - {name: JAVA_TOOL_OPTIONS, value: -Xmx$(PASSWORD)}
        - {name: GOMEMLIMIT, value: $(PASSWORD)}
`)
	assert.NotContains(t, i.Object.String(), "hunter2")
	require.Len(t, i.Object.GetMemory(), 1)
	assert.Len(t, i.Object.GetMemory()[0].GetWarnings(), 3)
	assert.Contains(t, i.Object.GetMemory()[0].GetWarnings()[1], "malformed -Xmx in env JAVA_TOOL_OPTIONS")
}

func TestVariableOfTwoRuntimes(t *testing.T) {
	v := variables{"MEMORY": {runtimecap.JVM, runtimecap.PostgreSQL}}
	read := func(value string) *agentv1.ContainerMemory {
		return v.memory(corev1.Container{Env: []corev1.EnvVar{{Name: "MEMORY", Value: value}}}, "p", true)
	}
	got := read("1024").GetVariables()
	require.Len(t, got, 2)
	assert.Equal(t, int64(1024), got[0].GetBytes())
	assert.Equal(t, int64(8<<20), got[1].GetBytes())
	one := read("-Xmx1g")
	assert.Len(t, one.GetVariables(), 1)
	assert.Empty(t, one.GetWarnings(), "it isn't meant for the other")
	assert.NotContains(t, read("hunter2").String(), "hunter2")
	assert.NotEmpty(t, read("hunter2").GetWarnings())
}

type cluster struct {
	client    *dynamicfake.FakeDynamicClient
	discovery *discoveryfake.FakeDiscovery
	runner    *Runner
}

func fakeCluster(t *testing.T, objects ...runtime.Object) *cluster {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}:                                         "ConfigMapList",
		{Group: "keda.sh", Version: "v1alpha1", Resource: "scaledobjects"}:              "ScaledObjectList",
		{Group: "helm.toolkit.fluxcd.io", Version: "v2beta2", Resource: "helmreleases"}: "HelmReleaseList",
	}, objects...)
	disco := &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{}}
	r := NewRunner(client, disco, logr.Discard())
	r.Recheck, r.Retry = 30*time.Millisecond, 5*time.Millisecond
	return &cluster{client: client, discovery: disco, runner: r}
}

func (c *cluster) serve(groupVersion, resource string) {
	c.discovery.Lock()
	defer c.discovery.Unlock()
	c.discovery.Resources = append(c.discovery.Resources, &metav1.APIResourceList{
		GroupVersion: groupVersion, APIResources: []metav1.APIResource{{Name: resource}},
	})
}

func (c *cluster) start(t *testing.T, collectors ...*Collector) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.runner.Run(ctx, collectors) }()
	t.Cleanup(func() { cancel(); <-done })
}

const scaledObjectManifest = "apiVersion: keda.sh/v1alpha1\nkind: ScaledObject\nmetadata: {name: a, namespace: b}\nspec: {}"

func eventually(t *testing.T, fn func() bool) {
	t.Helper()
	require.Eventually(t, fn, 10*time.Second, 2*time.Millisecond)
}

func TestRunner(t *testing.T) {
	k := fakeCluster(t, parse(t, scaledObjectManifest))
	c := find(t, "keda.sh", "ScaledObject")
	var fail atomic.Pointer[error]
	k.client.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		if err := fail.Load(); err != nil {
			return true, nil, *err
		}
		return false, nil, nil
	})
	answer := func(err error) { fail.Store(&err) }
	var down atomic.Bool
	k.discovery.PrependReactor("get", "resource", func(k8stesting.Action) (bool, runtime.Object, error) {
		return down.Load(), nil, errors.New("away")
	})
	k.start(t, c)

	eventually(t, func() bool { return c.Status().State == notInstalled })
	assert.True(t, c.Status().Settled)

	answer(apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "", errors.New("no")))
	k.serve("keda.sh/v1alpha1", "scaledobjects")
	eventually(t, func() bool { return c.Status().State == forbidden })
	assert.Equal(t, "missing permission to list and watch scaledobjects.keda.sh", c.Status().Message)

	answer(errors.New("broken"))
	eventually(t, func() bool { return c.Status().State == failed })
	assert.Contains(t, c.Status().Message, "broken")

	down.Store(true)
	eventually(t, func() bool {
		return strings.Contains(c.Status().Message, "whether scaledobjects.keda.sh is installed: away")
	})
	down.Store(false)
	fail.Store(nil)
	eventually(t, func() bool { return c.Status().State == active })
	s := c.Status()
	assert.Equal(t, 1, s.Count)
	assert.Equal(t, "v1alpha1", s.Version)
	assert.Empty(t, s.Message)

	resource := k.client.Resource(schema.GroupVersionResource{Group: "keda.sh", Version: "v1alpha1", Resource: "scaledobjects"}).Namespace("b")
	second := parse(t, scaledObjectManifest)
	second.SetName("c")
	// The fake client loses what is created before the watch has begun.
	eventually(t, func() bool {
		_ = resource.Delete(t.Context(), "c", metav1.DeleteOptions{})
		_, err := resource.Create(t.Context(), second, metav1.CreateOptions{})
		require.NoError(t, err)
		time.Sleep(5 * time.Millisecond)
		return c.Status().Count == 2
	})
	require.NoError(t, resource.Delete(t.Context(), "a", metav1.DeleteOptions{}))
	eventually(t, func() bool { return c.Status().Count == 1 })
}

func TestRunner_Versions(t *testing.T) {
	k := fakeCluster(t)
	k.serve("helm.toolkit.fluxcd.io/v2beta2", "helmreleases")
	k.serve("keda.sh/v9", "scaledobjects")
	helm, keda := find(t, "helm.toolkit.fluxcd.io", "HelmRelease"), find(t, "keda.sh", "ScaledObject")
	k.start(t, helm, keda)
	eventually(t, func() bool { return helm.Status().State == active && keda.Status().Settled })
	assert.Equal(t, "v2beta2", helm.Status().Version)
	assert.Equal(t, notInstalled, keda.Status().State)
	assert.Equal(t, "the cluster serves scaledobjects.keda.sh in v9, but this agent reads v1alpha1", keda.Status().Message)
}

func TestStop_KeepsObjectsOnlyWhenUnknown(t *testing.T) {
	c := find(t, "keda.sh", "ScaledObject")
	r := NewRunner(nil, nil, logr.Discard())
	require.NoError(t, store{c}.Add(parse(t, scaledObjectManifest)))
	r.stop(c, failed, "v1", "x")
	assert.Equal(t, 1, c.Status().Count)
	r.stop(c, forbidden, "v1", "x")
	assert.Zero(t, c.Status().Count)
}

// What the agent has changed is sent with the phase of each change, and without what
// others put into the object.
func TestApplied(t *testing.T) {
	c := Applied()
	assert.NotContains(t, Capabilities(), c.Capability, "only an agent that makes changes has it")
	u := parse(t, `
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: AppliedResources`+metadata+`
stopped: true
notices: [{reason: NodesNotReadable, message: no}]
other: secret
workloads:
  Deployment/cart: {uid: u2, change: c1, phase: Watching, active: true}
`)
	i, err := c.item(u)
	require.NoError(t, err)
	got := content(t, i)
	for _, want := range []string{`"stopped":true`, `NodesNotReadable`, `"phase":"Watching"`, `"change":"c1"`} {
		assert.Contains(t, got, want)
	}
	assert.NotContains(t, got, "secret")
	for field := range reflect.TypeFor[autoscalingv1alpha1.AppliedResources]().Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" || name == "metadata" {
			continue
		}
		u.Object[name] = "sent"
		i, err := c.item(u)
		require.NoError(t, err)
		assert.Contains(t, content(t, i), `"`+name+`":"sent"`)
	}
}

// notes is what an observer was told.
type notes struct {
	mu   sync.Mutex
	list []string
}

func (n *notes) add(s string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.list = append(n.list, s)
}

func (n *notes) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.list)
}

func (n *notes) Seen(o *unstructured.Unstructured) { n.add("seen " + o.GetName()) }
func (n *notes) Deleted(k agentlink.Key)           { n.add("deleted " + k.Name) }
func (n *notes) Listed(there map[agentlink.Key]bool) {
	n.add(fmt.Sprint("listed ", len(there)))
}
func (n *notes) Watching(ok bool) { n.add(fmt.Sprint("watching ", ok)) }

// lister answers lists itself, because the fake client knows no pages.
type lister struct {
	*dynamicfake.FakeDynamicClient
	list func(metav1.ListOptions) (*unstructured.UnstructuredList, error)
}

type listed struct {
	dynamic.NamespaceableResourceInterface
	list func(metav1.ListOptions) (*unstructured.UnstructuredList, error)
}

func (l lister) Resource(r schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return listed{l.FakeDynamicClient.Resource(r), l.list}
}

func (l listed) List(_ context.Context, o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return l.list(o)
}

// What is only observed is read in pages, also from an API server that ignores their size
// when it can answer from its cache.
func TestRunner_Pages(t *testing.T) {
	k := fakeCluster(t)
	k.serve("v1", "configmaps")
	var asked notes
	var expired atomic.Bool
	k.runner.Client = lister{k.client, func(o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
		asked.add(fmt.Sprintf("%d %q %q", o.Limit, o.ResourceVersion, o.Continue))
		list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMapList"}}
		list.SetResourceVersion("7")
		names := []string{"a", "b"}
		switch {
		case o.Continue == "":
			list.SetContinue("more")
		case !expired.Swap(true):
			return nil, apierrors.NewResourceExpired("too old")
		default:
			names = []string{"c"}
		}
		for _, name := range names {
			list.Items = append(list.Items, *parse(t, "{apiVersion: v1, kind: ConfigMap, metadata: {namespace: shop, name: "+name+"}, data: {a: b}}"))
		}
		return list, nil
	}}
	var told notes
	c := Observed(targetkind.Object{Kind: "ConfigMap", Resource: "configmaps", Versions: []string{"v1"}}, "x", "", 2, &told)
	k.runner.Quiet = time.Millisecond
	k.start(t, c)
	eventually(t, func() bool { return slices.Contains(told.all(), "watching true") })
	page := []string{`2 "" ""`, `2 "" "more"`}
	assert.Equal(t, slices.Concat(page, page), asked.all()[:4], "again from the start when the list is too old")
	seen := slices.DeleteFunc(told.all(), func(s string) bool { return strings.HasPrefix(s, "watching") })
	assert.Equal(t, []string{"seen a", "seen b", "seen a", "seen b", "seen c", "listed 3"}, seen)
	assert.Zero(t, c.Status().Count, "nothing is kept")
}

// An API server accepts a watch before it finds out that its version is too old.
func TestProve(t *testing.T) {
	start := func(quiet time.Duration) (from *watch.FakeWatcher, w watch.Interface, works *atomic.Int32) {
		from, works = watch.NewFakeWithChanSize(10, false), &atomic.Int32{}
		return from, prove(from, quiet, func() { works.Add(1) }), works
	}
	from, w, works := start(time.Hour)
	from.Error(&metav1.Status{Reason: metav1.StatusReasonExpired})
	from.Add(&corev1.Pod{})
	assert.Equal(t, watch.Error, (<-w.ResultChan()).Type)
	assert.Zero(t, works.Load())
	w.Stop()
	_, open := <-w.ResultChan()
	assert.False(t, open)

	from, w, works = start(time.Hour)
	from.Add(&corev1.Pod{})
	from.Add(&corev1.Pod{})
	<-w.ResultChan()
	assert.EqualValues(t, 1, works.Load(), "before the event is passed on")
	<-w.ResultChan()
	from.Stop()
	_, open = <-w.ResultChan()
	assert.False(t, open)
	w.Stop()
	assert.EqualValues(t, 1, works.Load())

	from, w, works = start(time.Millisecond)
	eventually(t, func() bool { return works.Load() == 1 })
	from.Add(&corev1.Pod{}) // nobody reads it
	time.Sleep(5 * time.Millisecond)
	w.Stop()
	assert.EqualValues(t, 1, works.Load())
}

// The API server ends every watch after some minutes. The next one can take long to begin,
// and then find out that it can't go on.
func TestRunner_WatchThatDoesNotBegin(t *testing.T) {
	k := fakeCluster(t)
	k.serve("v1", "configmaps")
	first, begin := watch.NewFake(), make(chan struct{})
	var watches atomic.Int32
	k.client.PrependWatchReactor("configmaps", func(k8stesting.Action) (bool, watch.Interface, error) {
		if watches.Add(1) == 1 {
			return true, first, nil
		}
		<-begin
		return true, nil, apierrors.NewResourceExpired("too old")
	})
	k.runner.Client = lister{k.client, func(metav1.ListOptions) (*unstructured.UnstructuredList, error) {
		list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMapList"}}
		list.SetResourceVersion("7")
		return list, nil
	}}
	k.runner.Quiet = time.Millisecond
	var told notes
	k.start(t, Observed(targetkind.Object{Kind: "ConfigMap", Resource: "configmaps", Versions: []string{"v1"}}, "x", "", 2, &told))
	last := func(s string) func() bool {
		return func() bool { all := told.all(); return len(all) > 0 && all[len(all)-1] == s }
	}
	eventually(t, last("watching true"))
	time.Sleep(1100 * time.Millisecond) // client-go takes a shorter one for an error
	first.Add(parse(t, "{apiVersion: v1, kind: ConfigMap, metadata: {namespace: shop, name: a, resourceVersion: \"8\"}}"))
	first.Stop()
	eventually(t, func() bool { return watches.Load() == 2 })
	assert.True(t, last("watching false")(), "it is noted before the next one is there: %v", told.all())
	close(begin)
}
