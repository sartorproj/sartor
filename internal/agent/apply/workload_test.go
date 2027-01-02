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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

var errAway = errors.New("the API server is away")

// reading returns an Applier that sees these objects. fails says which reads don't work.
func reading(t *testing.T, fails func(any) error, objects ...client.Object) *Applier {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))
	vpa := vpas.GroupVersion().WithKind("VerticalPodAutoscaler")
	scheme.AddKnownTypeWithName(vpa, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(vpas, &unstructured.UnstructuredList{})
	b := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...)
	name := func(o client.Object) []string { return []string{o.GetName()} }
	for _, o := range []client.Object{&appsv1.Deployment{}, &appsv1.StatefulSet{}, &appsv1.DaemonSet{}, &corev1.Node{}} {
		b.WithIndex(o, metav1.ObjectNameField, name)
	}
	b.WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} })
	if fails != nil {
		b.WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
				if err := fails(l); err != nil {
					return err
				}
				return c.List(ctx, l, opts...)
			},
			Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
				if err := fails(o); err != nil {
					return err
				}
				return c.Get(ctx, k, o, opts...)
			},
		})
	}
	a := New(Options{Client: b.Build(), KubernetesVersion: "v1.37.0", Namespaces: []string{"shop"}, Log: logr.Discard()})
	a.condition.nodes = true
	return a
}

func namespace() *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}
}

func daemonSet() *appsv1.DaemonSet {
	labels := map[string]string{"app": "logs"}
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "logs", UID: "logs-1", Generation: 2},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}},
		},
		Status: appsv1.DaemonSetStatus{ObservedGeneration: 2, DesiredNumberScheduled: 3, CurrentNumberScheduled: 3, UpdatedNumberScheduled: 3},
	}
}

// podOn returns one of the DaemonSet, which isn't ready.
func podOn(node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "shop", Name: "logs-" + node, UID: "pod-1", Labels: map[string]string{"app": "logs"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: kindDaemonSet, Name: "logs", UID: "logs-1", Controller: new(true)}},
		},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "app"}}},
	}
}

func nodeThat(name string, is corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: is}},
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
		},
	}
}

func autoscalerOf(kind, target, mode string) *unstructured.Unstructured {
	spec := map[string]any{"targetRef": map[string]any{"kind": kind, "name": target}}
	if mode != "" {
		spec["updatePolicy"] = map[string]any{"updateMode": mode}
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(vpas.GroupVersion().WithKind("VerticalPodAutoscaler"))
	u.SetNamespace("shop")
	u.SetName("sizes")
	return u
}

func TestReader_DaemonSet(t *testing.T) {
	for name, tt := range map[string]struct {
		status           func(*appsv1.DaemonSetStatus)
		rolling, missing bool
	}{
		"all there":             {status: func(*appsv1.DaemonSetStatus) {}},
		"a new version":         {status: func(s *appsv1.DaemonSetStatus) { s.ObservedGeneration = 1 }, rolling: true},
		"some have the old one": {status: func(s *appsv1.DaemonSetStatus) { s.UpdatedNumberScheduled = 2 }, rolling: true},
		"a node has none":       {status: func(s *appsv1.DaemonSetStatus) { s.CurrentNumberScheduled = 2 }, missing: true},
	} {
		t.Run(name, func(t *testing.T) {
			d := daemonSet()
			tt.status(&d.Status)
			w, err := reading(t, nil, d).workload(t.Context(), kindDaemonSet, "shop", "logs")
			require.NoError(t, err)
			assert.EqualValues(t, 3, w.wanted)
			assert.Equal(t, tt.rolling, w.rolling)
			assert.Equal(t, tt.missing, w.missing)
		})
	}
}

func TestReader_OtherWorkloads(t *testing.T) {
	a := reading(t, nil, daemonSet())
	for _, kind := range []string{kindDeployment, kindStatefulSet, kindDaemonSet} {
		w, err := a.workload(t.Context(), kind, "shop", "other")
		require.NoError(t, err)
		assert.Nil(t, w, kind)
	}
	_, err := a.workload(t.Context(), "CronJob", "shop", "logs")
	assert.ErrorContains(t, err, "can't be changed")
}

func TestReader_Obstacle(t *testing.T) {
	wholePod := daemonSet()
	wholePod.Spec.Template.Spec.Resources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}
	for name, tt := range map[string]struct {
		workload *appsv1.DaemonSet
		others   []client.Object
		want     string
	}{
		"nothing":                  {workload: daemonSet()},
		"resources for the pod":    {workload: wholePod, want: "PodResources"},
		"an autoscaler":            {workload: daemonSet(), others: []client.Object{autoscalerOf(kindDaemonSet, "logs", "Recreate")}, want: "OtherAutoscaler"},
		"with its usual mode":      {workload: daemonSet(), others: []client.Object{autoscalerOf(kindDaemonSet, "logs", "")}, want: "OtherAutoscaler"},
		"that only recommends":     {workload: daemonSet(), others: []client.Object{autoscalerOf(kindDaemonSet, "logs", "Off")}},
		"of another kind":          {workload: daemonSet(), others: []client.Object{autoscalerOf(kindDeployment, "logs", "Recreate")}},
		"of another with its name": {workload: daemonSet(), others: []client.Object{autoscalerOf(kindDaemonSet, "metrics", "Recreate")}},
	} {
		t.Run(name, func(t *testing.T) {
			a := reading(t, nil, append(tt.others, tt.workload, namespace())...)
			w, err := a.workload(t.Context(), kindDaemonSet, "shop", "logs")
			require.NoError(t, err)
			o, err := a.readObstacle(t.Context(), w, &autoscalingv1alpha1.AppliedWorkload{})
			require.NoError(t, err)
			if tt.want == "" {
				assert.Nil(t, o)
				return
			}
			require.NotNil(t, o)
			assert.Equal(t, tt.want, o.reason)
			assert.True(t, o.final)
		})
	}
}

// TestApplier_FailedReads lets one read fail. Before a change begins, nothing may be decided then.
// Later, the agent must still be able to undo.
func TestApplier_FailedReads(t *testing.T) {
	entry := func(phase autoscalingv1alpha1.AppliedPhase) *autoscalingv1alpha1.AppliedWorkload {
		return &autoscalingv1alpha1.AppliedWorkload{UID: "logs-1", Phase: phase}
	}
	load := func(t *testing.T, fails func(any) error, phase autoscalingv1alpha1.AppliedPhase) (*workload, error) {
		a := reading(t, fails, namespace(), daemonSet(), podOn("a"), nodeThat("a", corev1.ConditionTrue))
		return a.load(t.Context(), "shop", key(kindDaemonSet, "logs"), entry(phase))
	}
	w, err := load(t, nil, autoscalingv1alpha1.AppliedChecking)
	require.NoError(t, err)
	assert.Len(t, w.pods, 1)
	assert.Nil(t, w.obstacle)

	always := []any{&appsv1.DaemonSetList{}, &corev1.LimitRangeList{}, &corev1.PodList{}, &corev1.NodeList{}}
	before := []any{&corev1.ResourceQuotaList{}, &corev1.Namespace{}, &unstructured.UnstructuredList{}}
	for i, what := range append(always, before...) {
		t.Run(fmt.Sprintf("%T", what), func(t *testing.T) {
			fails := func(o any) error {
				if fmt.Sprintf("%T", o) == fmt.Sprintf("%T", what) {
					return errAway
				}
				return nil
			}
			_, err := load(t, fails, autoscalingv1alpha1.AppliedChecking)
			require.ErrorIs(t, err, errAway)
			if i < len(always) {
				return
			}
			w, err := load(t, fails, autoscalingv1alpha1.AppliedUndoing)
			require.NoError(t, err)
			assert.Nil(t, w.obstacle)
			w, err = load(t, fails, autoscalingv1alpha1.AppliedBatches)
			require.NoError(t, err)
			if _, quota := what.(*corev1.ResourceQuotaList); quota {
				assert.Nil(t, w.obstacle, "quotas only count before a change begins")
				return
			}
			require.NotNil(t, w.obstacle)
			assert.Equal(t, reasonUnknown, w.obstacle.reason)
			assert.False(t, w.obstacle.final, "it only waits")
		})
	}
}

func TestReader_NoAutoscalersInstalled(t *testing.T) {
	a := reading(t, func(o any) error {
		if _, ok := o.(*unstructured.UnstructuredList); ok {
			return &meta.NoKindMatchError{GroupKind: vpas.GroupKind()}
		}
		return nil
	}, namespace(), daemonSet())
	w, err := a.workload(t.Context(), kindDaemonSet, "shop", "logs")
	require.NoError(t, err)
	o, err := a.readObstacle(t.Context(), w, &autoscalingv1alpha1.AppliedWorkload{})
	require.NoError(t, err)
	assert.Nil(t, o)
}

func TestApplier_FailingNodes(t *testing.T) {
	a := reading(t, nil, nodeThat("good", corev1.ConditionTrue), nodeThat("bad", corev1.ConditionUnknown))
	w := &workload{pods: []corev1.Pod{*podOn("good"), *podOn("bad"), *podOn("gone"), *podOn("")}}
	require.NoError(t, a.readFailingNodes(t.Context(), w))
	assert.Equal(t, map[string]bool{"good": false, "bad": true, "gone": true}, w.failing)

	a.condition.nodes = false
	w.failing = nil
	require.NoError(t, a.readFailingNodes(t.Context(), w))
	assert.Empty(t, w.failing, "the agent may not see them")
}

func TestApplier_Room_FailedReads(t *testing.T) {
	next := map[string]values{"app": {CPURequest: new(resource.MustParse("500m"))}}
	for name, tt := range map[string]struct {
		node  string
		fails any
		want  string
		err   error
	}{
		"there is room":       {node: "a"},
		"the node is gone":    {node: "gone", want: reasonNodeGone},
		"nodes can't be read": {node: "a", fails: &corev1.NodeList{}, err: errAway},
		"pods can't be read":  {node: "a", fails: &corev1.PodList{}, err: errAway},
	} {
		t.Run(name, func(t *testing.T) {
			a := reading(t, func(o any) error {
				if tt.fails != nil && fmt.Sprintf("%T", o) == fmt.Sprintf("%T", tt.fails) {
					return errAway
				}
				return nil
			}, nodeThat("a", corev1.ConditionTrue))
			reason, _, err := a.room(t.Context(), podOn(tt.node), next)
			assert.ErrorIs(t, err, tt.err)
			assert.Equal(t, tt.want, reason)
		})
	}
}

// TestApplier_RefusedResize has the answers that Kubernetes can give to the change of a pod.
func TestApplier_RefusedResize(t *testing.T) {
	pods := schema.GroupResource{Resource: "pods"}
	next := map[string]values{"app": {CPURequest: new(resource.MustParse("500m"))}}
	for name, tt := range map[string]struct {
		answer    error
		blocked   bool
		askFailed bool
		err       bool
	}{
		"the pod is different now": {answer: apierrors.NewConflict(pods, "logs-a", errAway)},
		"the pod is gone":          {answer: apierrors.NewNotFound(pods, "logs-a")},
		"it isn't allowed":         {answer: apierrors.NewForbidden(pods, "logs-a", errAway), blocked: true},
		"the values are wrong":     {answer: apierrors.NewBadRequest("no"), blocked: true},
		"no answer":                {answer: errAway, blocked: true, askFailed: true},
	} {
		t.Run(name, func(t *testing.T) {
			a := reading(t, nil)
			c := interceptor.NewClient(a.Options.Client.(client.WithWatch), interceptor.Funcs{
				SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
					assert.Equal(t, "resize", sub)
					return tt.answer
				},
			})
			a.Options.Client, a.reader = c, reader{c}
			now := time.Now()
			a.now = func() time.Time { return now }
			p, m := podOn("a"), &memory{}
			err := a.writePod(t.Context(), "DaemonSet/logs", &autoscalingv1alpha1.AppliedWorkload{},
				podWrite{pod: p, next: next}, m)
			assert.Equal(t, tt.err, err != nil)
			b, blocked := m.blocked[p.UID]
			require.Equal(t, tt.blocked, blocked)
			if blocked {
				if tt.askFailed {
					assert.Equal(t, reasonResizeAskFailed, b.reason)
				} else {
					assert.Equal(t, reasonRefused, b.reason)
				}
				assert.Equal(t, now.Add(a.timing.blocked), b.until)
			}
		})
	}
}

func TestApplier_CheckPolicyUnread(t *testing.T) {
	for name, tt := range map[string]struct {
		err    error
		reason string
	}{
		"the API has none": {&meta.NoKindMatchError{GroupKind: schema.GroupKind{Kind: "MutatingAdmissionPolicy"}}, reasonPolicyMissing},
		"not installed":    {apierrors.NewNotFound(schema.GroupResource{}, PolicyName), reasonPolicyMissing},
		"no answer":        {errAway, reasonUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			n := reading(t, func(any) error { return tt.err }).checkPolicy(t.Context())
			require.NotNil(t, n)
			assert.Equal(t, tt.reason, n.Reason)
		})
	}
}
