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

package apply

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestReal_NoResize(t *testing.T) {
	r := realCluster(t)
	if r.api.Resize {
		t.Skip("the cluster can resize running pods")
	}
	a := New(Options{Client: r.client(), ClusterUID: uidOfCluster, KubernetesVersion: r.version, Namespaces: []string{"shop"}, Discovery: r.disc})
	a.check(t.Context())
	require.NotNil(t, a.problem("shop"))
	assert.Equal(t, reasonNoResize, a.problem("shop").Reason)
	o := r.start("Deployment", "cart", 1, "50m//64Mi/64Mi", says)
	err := a.Apply(t.Context(), r.change("Deployment", o, "c1", "50m//64Mi/64Mi", "30m//64Mi/64Mi"))
	require.Error(t, err)
	assert.True(t, Refused(err))
	assert.Empty(t, r.record("shop").Workloads)
	r.have("cart", 1, "50m//64Mi/64Mi")
}

// create makes a Deployment of any pod and waits for it.
func (r *real) create(name string, replicas int32, spec corev1.PodSpec) *appsv1.Deployment {
	r.t.Helper()
	labels := map[string]string{"app": name}
	spec.TerminationGracePeriodSeconds = new(int64(1))
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}, Spec: appsv1.DeploymentSpec{
		Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: spec},
	}}
	require.NoError(r.t, r.admin.Create(r.t.Context(), d))
	r.running(name, int(replicas))
	return d
}

func container(name, v string) corev1.Container {
	return corev1.Container{Name: name, Image: "docker.io/library/busybox:1.36", Command: says, Resources: resourcesOf(v)}
}

// ask is a change of some containers, each with template, from and to.
func ask(d *appsv1.Deployment, id string, values map[string][3]string) *agentv1.ApplyChange {
	m := change(&appsv1.Deployment{ObjectMeta: *metaOf(d), Spec: d.Spec}, 1, "///", "///")
	m.Change, m.Containers = id, nil
	for name, v := range values {
		m.Containers = append(m.Containers, &agentv1.ContainerChange{Name: name, Template: message(v[0]), From: message(v[1]), To: message(v[2])})
	}
	return m
}

func (r *real) entryOf(name string) autoscalingv1alpha1.AppliedWorkload {
	return r.record("shop").Workloads["Deployment/"+name]
}

// given is what the kubelet says that a container has.
func given(p *corev1.Pod, name string) string {
	for _, s := range append(p.Status.InitContainerStatuses, p.Status.ContainerStatuses...) {
		if s.Name == name && s.Resources != nil {
			return brief(valuesOf(*s.Resources))
		}
	}
	return ""
}

func restarts(p *corev1.Pod) (n int32) {
	for _, s := range append(p.Status.InitContainerStatuses, p.Status.ContainerStatuses...) {
		n += s.RestartCount
	}
	return n
}

func TestReal_InPlace(t *testing.T) {
	r := realCluster(t)
	r.needs(false)
	if New(Options{KubernetesVersion: r.version}).evicts {
		r.apply("nodes_role.yaml")
	}
	stop := r.runAgent()

	t.Run("containers of all kinds", func(t *testing.T) {
		sidecar := container("proxy", "20m//32Mi/32Mi")
		sidecar.RestartPolicy = new(corev1.ContainerRestartPolicyAlways)
		prepare := container("prepare", "30m//32Mi/32Mi")
		prepare.Command = []string{"true"}
		d := r.create("all", 2, corev1.PodSpec{
			InitContainers: []corev1.Container{prepare, sidecar},
			Containers:     []corev1.Container{container("app", "50m//64Mi/64Mi"), container("limits", "/60m//64Mi"), container("requests", "40m//32Mi/"), container("nothing", "///")},
		})
		require.NoError(t, r.agent.Apply(t.Context(), ask(d, "c1", map[string][3]string{
			"app":      {"50m//64Mi/64Mi", "50m//64Mi/64Mi", "30m//96Mi/96Mi"},
			"limits":   {"/60m//64Mi", "60m/60m/64Mi/64Mi", "80m/80m/80Mi/80Mi"},
			"requests": {"40m//32Mi/", "40m//32Mi/", "30m//48Mi/"},
		})))
		r.reaches("Deployment/all", watching)
		for _, p := range r.running("all", 2) {
			assert.Equal(t, "30m//96Mi/96Mi", given(&p, "app"))
			assert.Equal(t, "80m/80m/80Mi/80Mi", given(&p, "limits"))
			assert.Equal(t, "30m//48Mi/", given(&p, "requests"))
			assert.Equal(t, "20m//32Mi/32Mi", given(&p, "proxy"), "a sidecar is left alone")
			assert.Equal(t, corev1.PodQOSBurstable, p.Status.QOSClass)
			assert.Zero(t, restarts(&p))
		}
		err := r.agent.Apply(t.Context(), ask(d, "c2", map[string][3]string{"proxy": {"20m//32Mi/32Mi", "20m//32Mi/32Mi", "10m//32Mi/32Mi"}}))
		assert.ErrorContains(t, err, "no container")
	})

	t.Run("guaranteed", func(t *testing.T) {
		const git, to = "60m/60m/64Mi/64Mi", "40m/40m/96Mi/96Mi"
		d := r.create("guaranteed", 1, corev1.PodSpec{Containers: []corev1.Container{container("app", git)}})
		require.NoError(t, r.agent.Apply(t.Context(), ask(d, "c1", map[string][3]string{"app": {git, git, to}})))
		r.reaches("Deployment/guaranteed", watching)
		p := r.have("guaranteed", 1, to)[0]
		assert.Equal(t, corev1.PodQOSGuaranteed, p.Status.QOSClass)
		assert.Zero(t, restarts(&p))

		other := r.create("other-class", 1, corev1.PodSpec{Containers: []corev1.Container{container("app", git)}})
		err := r.agent.Apply(t.Context(), ask(other, "c1", map[string][3]string{"app": {git, git, "40m/60m/64Mi/64Mi"}}))
		if !r.api.NewPods {
			assert.ErrorContains(t, err, "QoS")
			return
		}
		require.NoError(t, err)
		r.reaches("Deployment/other-class", waiting)
		assert.Equal(t, reasonNeedsRestart, r.entryOf("other-class").Notices[0].Reason)
		r.have("other-class", 1, git)
	})

	t.Run("only with a restart", func(t *testing.T) {
		const git = "60m//64Mi/64Mi"
		c := container("app", git)
		c.ResizePolicy = []corev1.ContainerResizePolicy{{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.RestartContainer}, {ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.NotRequired}}
		d := r.create("restarts", 1, corev1.PodSpec{Containers: []corev1.Container{c}})
		for to, fits := range map[string]bool{"60m//96Mi/96Mi": false, "60m//48Mi/48Mi": false, "40m//64Mi/64Mi": true} {
			if fits || r.api.NewPods {
				continue
			}
			assert.ErrorContains(t, r.agent.Apply(t.Context(), ask(d, "no", map[string][3]string{"app": {git, git, to}})), "has to change in Git")
		}
		require.NoError(t, r.agent.Apply(t.Context(), ask(d, "c1", map[string][3]string{"app": {git, git, "40m//64Mi/64Mi"}})))
		r.reaches("Deployment/restarts", watching)
		assert.Zero(t, restarts(&r.have("restarts", 1, "40m//64Mi/64Mi")[0]))
	})

	t.Run("another autoscaler", func(t *testing.T) {
		const git, to = "60m//64Mi/64Mi", "40m//64Mi/64Mi"
		d := r.create("scaled", 1, corev1.PodSpec{Containers: []corev1.Container{container("app", git)}})
		hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "scaled"}, Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "scaled"}, MaxReplicas: 2,
			Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
				Name: "cpu", Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: new(int32(70))}}}},
		}}
		require.NoError(t, r.admin.Create(t.Context(), hpa))
		m := ask(d, "c1", map[string][3]string{"app": {git, git, to}})
		m.Automatic = true
		assert.ErrorContains(t, r.agent.Apply(t.Context(), m), "HorizontalPodAutoscaler scaled scales on the cpu")
		require.NoError(t, r.admin.Delete(t.Context(), hpa))

		vpa := r.vpa("scaled")
		assert.ErrorContains(t, r.agent.Apply(t.Context(), m), "VerticalPodAutoscaler scaled changes the pods too")
		require.NoError(t, r.admin.Delete(t.Context(), vpa))
		require.NoError(t, r.agent.Apply(t.Context(), m))
		r.reaches("Deployment/scaled", watching)
		assert.True(t, r.entryOf("scaled").Automatic)
	})

	t.Run("a rollout and a new agent in between", func(t *testing.T) {
		const git, to = "50m//64Mi/64Mi", "30m//80Mi/80Mi"
		d := r.create("rolls", 4, corev1.PodSpec{Containers: []corev1.Container{container("app", git)}})
		require.NoError(t, r.agent.Apply(t.Context(), ask(d, "c1", map[string][3]string{"app": {git, git, to}})))
		r.reaches("Deployment/rolls", first)
		stop() // As in a crash, with one pod changed or about to be.
		stop = r.runAgent()
		require.Eventually(t, func() bool { p := r.entryOf("rolls").Phase; return p == batches || p == watching }, 2*time.Minute, 50*time.Millisecond)
		r.patch(&appsv1.Deployment{ObjectMeta: *metaOf(d)}, `{"spec":{"template":{"metadata":{"annotations":{"version":"2"}}}}}`)
		stop()
		stop = r.runAgent()
		r.reaches("Deployment/rolls", watching)
		for _, p := range r.have("rolls", 4, to) {
			assert.Equal(t, "2", p.Annotations["version"])
			assert.Zero(t, restarts(&p))
		}
		now := &appsv1.Deployment{}
		require.NoError(t, r.admin.Get(t.Context(), client.ObjectKeyFromObject(d), now))
		assert.Equal(t, git, brief(valuesOf(now.Spec.Template.Spec.Containers[0].Resources)))
	})

	// What Argo CD or Flux do: first again and again what Git has, and then the merged values.
	t.Run("a sync from Git", func(t *testing.T) {
		const git, to = "50m//64Mi/64Mi", "30m//80Mi/80Mi"
		d := r.create("synced", 2, corev1.PodSpec{Containers: []corev1.Container{container("app", git)}})
		sync := func(v string) {
			t.Helper()
			c := container("app", v)
			o := &appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "synced"}, Spec: appsv1.DeploymentSpec{
				Replicas: new(int32(2)), Selector: d.Spec.Selector, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "synced"}}, Spec: corev1.PodSpec{TerminationGracePeriodSeconds: new(int64(1)), Containers: []corev1.Container{c}}},
			}}
			u := &unstructured.Unstructured{Object: toMap(t, o)}
			unstructured.RemoveNestedField(u.Object, "status")
			require.NoError(t, r.admin.Patch(t.Context(), u, client.Apply, client.FieldOwner("sync"), client.ForceOwnership)) //nolint:staticcheck // It is what these tools do.
		}
		sync(git)
		require.NoError(t, r.agent.Apply(t.Context(), ask(d, "c1", map[string][3]string{"app": {git, git, to}})))
		for range 15 {
			sync(git)
			time.Sleep(time.Second)
		}
		r.reaches("Deployment/synced", watching)
		changed := map[string]int64{}
		for _, p := range r.have("synced", 2, to) {
			changed[p.Name] = p.Generation
		}
		for range 5 {
			sync(git)
			time.Sleep(time.Second)
		}
		for _, p := range r.have("synced", 2, to) {
			assert.Equal(t, changed[p.Name], p.Generation, "the pod was resized again, or replaced")
		}
		sync(to)
		r.reaches("Deployment/synced", superseded)
		require.Eventually(t, func() bool {
			return !slices.ContainsFunc(r.running("synced", 2), func(p corev1.Pod) bool { return changed[p.Name] != 0 })
		}, time.Minute, 200*time.Millisecond, "the merge rolls out")
		for _, p := range r.have("synced", 2, to) {
			own, _ := resizedAt(&p)
			assert.Zero(t, own, "and nothing has to be resized any more")
		}
	})

	t.Run("more than the node has", func(t *testing.T) {
		const git, to = "50m//64Mi/64Mi", "500//64Mi/64Mi"
		d := r.create("huge", 1, corev1.PodSpec{Containers: []corev1.Container{container("app", git)}})
		stop()
		stop = r.runAgentWith(func(x *timing) { x.firstMost = 20 * time.Second })
		m := ask(d, "c1", map[string][3]string{"app": {git, git, to}})
		m.Automatic = true
		require.NoError(t, r.agent.Apply(t.Context(), m))
		r.reaches("Deployment/huge", failed)
		e := r.entryOf("huge")
		t.Log(e.Reason, e.Message)
		assert.Equal(t, autoscalingv1alpha1.AppliedResizeNotPossible, e.Reason)
		assert.False(t, e.Active, "no pod has shown that the values are good, so new ones don't get them")
		p := r.have("huge", 1, git)[0]
		assert.Zero(t, restarts(&p))
	})
	stop()
}

func toMap(t *testing.T, o any) map[string]any {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	require.NoError(t, err)
	return m
}

// vpa creates a VerticalPodAutoscaler for a Deployment. Its kind doesn't come with Kubernetes, so
// that is there only for the test, and nothing acts on it.
func (r *real) vpa(target string) *unstructured.Unstructured {
	r.t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "verticalpodautoscalers.autoscaling.k8s.io", Annotations: map[string]string{
		"api-approved.kubernetes.io": "https://github.com/kubernetes/kubernetes/pull/63797"}},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "autoscaling.k8s.io", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "verticalpodautoscalers", Singular: "verticalpodautoscaler", Kind: "VerticalPodAutoscaler", ListKind: "VerticalPodAutoscalerList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true, Schema: &apiextensionsv1.CustomResourceValidation{
				OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: new(true)}}}},
		}}
	require.NoError(r.t, client.IgnoreAlreadyExists(r.admin.Create(r.t.Context(), crd)))
	r.t.Cleanup(func() { _ = r.admin.Delete(context.Background(), crd) })
	v := autoscalerOf("Deployment", target, "Recreate")
	v.SetName(target)
	require.Eventually(r.t, func() bool { return client.IgnoreAlreadyExists(r.admin.Create(r.t.Context(), v)) == nil }, time.Minute, 500*time.Millisecond)
	return v
}
