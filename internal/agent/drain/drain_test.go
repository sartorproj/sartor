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

package drain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agent/apply"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/nodes/collect"
	"github.com/sartorproj/sartor/internal/podvalues"
)

func init() { _ = autoscalingv1alpha1.AddToScheme(scheme.Scheme) }

const (
	agentNamespace = "sartor-agent"
	uidOfCluster   = "cluster-1"
)

var fast = timing{
	lease: 3 * time.Second, renew: 200 * time.Millisecond, look: 300 * time.Millisecond, poll: 50 * time.Millisecond, retry: 50 * time.Millisecond,
	stop: 3 * time.Second, disconnected: time.Hour, shutdown: 5 * time.Second, read: 20 * time.Second, ready: time.Second, removal: time.Second,
}

// world is a real API server, in which the test does the work of the controllers, the
// scheduler, the kubelet and the autoscaler.
type world struct {
	t     *testing.T
	admin client.Client
	cfg   *rest.Config
	// unready keeps new pods from getting ready, stuck keeps pods from stopping, and lazy
	// keeps the autoscaler from removing empty nodes.
	unready, stuck, lazy atomic.Bool
	number               atomic.Int64
}

func newWorld(t *testing.T) *world {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; envtest binaries unavailable")
	}
	t.Parallel()
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	admin, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	require.NoError(t, err)
	w := &world{t: t, admin: admin, cfg: cfg}
	for _, file := range []string{"namespace.yaml", "rbac.yaml", "nodes_role.yaml", "drain_role.yaml"} {
		w.apply(file)
	}
	w.create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}})
	w.create(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cluster-autoscaler"}, Spec: appsv1.DeploymentSpec{
		Replicas: new(int32), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ca"}},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ca"}}, Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "ca", Image: "registry.k8s.io/autoscaling/cluster-autoscaler:v1.35.0"}},
		}},
	}})
	w.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cluster-autoscaler-status"}, Data: map[string]string{
		"status": fmt.Sprintf("time: %q\nnodeGroups:\n- name: eks-web-0a1b2c3d-1111-2222-3333-444455556666\n  health:\n    cloudProviderTarget: 5\n    minSize: 0\n    maxSize: 10\n",
			time.Now().Format("2006-01-02 15:04:05.999999999 -0700 MST")),
	}})
	for _, name := range []string{"a", "b", "c"} {
		w.node(name)
	}
	w.pod(agentNamespace, "agent", "b", nil)
	go w.controllers(t.Context())
	return w
}

func (w *world) create(o client.Object) {
	w.t.Helper()
	require.NoError(w.t, w.admin.Create(w.t.Context(), o))
}

func (w *world) apply(file string) {
	w.t.Helper()
	f, err := os.Open("../../../config/agent/" + file)
	require.NoError(w.t, err)
	defer func() { _ = f.Close() }()
	for d := yaml.NewYAMLOrJSONDecoder(f, 4096); ; {
		u := &unstructured.Unstructured{}
		err := d.Decode(u)
		if errors.Is(err, io.EOF) {
			return
		}
		require.NoError(w.t, err)
		if u.GetNamespace() == "" && slices.Contains([]string{"ServiceAccount", "Role", "RoleBinding"}, u.GetKind()) {
			u.SetNamespace(agentNamespace)
		}
		w.create(u)
	}
}

func (w *world) node(name string) {
	w.t.Helper()
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelHostname: name, "eks.amazonaws.com/nodegroup": "web"}},
		Spec: corev1.NodeSpec{ProviderID: "aws:///us-east-1a/i-" + name}}
	w.create(n)
	n.Status.Allocatable = corev1.ResourceList{"cpu": resource.MustParse("4"), "memory": resource.MustParse("16Gi"), "pods": resource.MustParse("100")}
	n.Status.Capacity = n.Status.Allocatable
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	require.NoError(w.t, w.admin.Status().Update(w.t.Context(), n))
	n.Spec.Taints = nil
	require.NoError(w.t, w.admin.Update(w.t.Context(), n))
}

func (w *world) pod(namespace, name, node string, owner *appsv1.Deployment) {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{"app": name}},
		Spec: corev1.PodSpec{NodeName: node, TerminationGracePeriodSeconds: new(int64), Containers: []corev1.Container{{Name: "app", Image: "example.com/app:1", Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{"cpu": resource.MustParse("100m"), "memory": resource.MustParse("100Mi")},
		}}}},
	}
	*p.Spec.TerminationGracePeriodSeconds = 1
	rs := name
	if owner != nil {
		p.Labels = map[string]string{"app": owner.Name, "pod-template-hash": "5d9"}
		rs = owner.Name
	}
	yes, no := true, false
	p.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsNonRoot: &yes, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}
	p.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{AllowPrivilegeEscalation: &no, Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
	p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs + "-5d9", UID: types.UID(rs), Controller: &yes}}
	if err := w.admin.Create(w.t.Context(), p); err != nil && w.t.Context().Err() == nil {
		w.t.Log(err)
	}
}

// deployment runs pods on these nodes at first.
func (w *world) deployment(name string, on ...string) {
	w.t.Helper()
	replicas := int32(len(on))
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}, Spec: appsv1.DeploymentSpec{
		Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.com/app:1"}}}},
	}}
	for i, node := range on {
		w.pod("shop", fmt.Sprintf("%s-5d9-first%d", name, i), node, d)
	}
	w.create(d)
	w.eventually(func() bool {
		ready := 0
		for _, p := range w.pods() {
			if p.Labels["app"] == name && isReady(&p) {
				ready++
			}
		}
		return ready == len(on)
	}, "%s isn't ready", name)
}

func (w *world) scaleTo(name string, replicas int32) {
	w.t.Helper()
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}}
	require.NoError(w.t, w.admin.Patch(w.t.Context(), d, client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"spec":{"replicas":%d}}`, replicas))))
}

func (w *world) pdb(app string, least int) {
	w.t.Helper()
	m := intstr.FromInt(least)
	b := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: app}, Spec: policyv1.PodDisruptionBudgetSpec{
		MinAvailable: &m, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}},
	}}
	w.create(b)
	w.eventually(func() bool {
		return w.get(b) && b.Status.ObservedGeneration == b.Generation && b.Status.ExpectedPods > 0
	}, "no status of the budget")
}

func (w *world) get(o client.Object) bool {
	return w.admin.Get(w.t.Context(), client.ObjectKeyFromObject(o), o) == nil
}

func (w *world) eventually(is func() bool, format string, args ...any) {
	w.t.Helper()
	require.Eventually(w.t, is, 25*time.Second, 20*time.Millisecond, append([]any{format}, args...)...)
}

func (w *world) pods() []corev1.Pod {
	var list corev1.PodList
	_ = w.admin.List(w.t.Context(), &list)
	return list.Items
}

func (w *world) getNode(name string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if !w.get(n) {
		return nil
	}
	return n
}

func (w *world) controllers(ctx context.Context) {
	for ; ctx.Err() == nil; time.Sleep(20 * time.Millisecond) {
		pods := w.pods()
		for i := range pods {
			p := &pods[i]
			switch {
			case p.DeletionTimestamp != nil && !w.stuck.Load():
				_ = w.admin.Delete(ctx, p, client.GracePeriodSeconds(0), client.Preconditions{UID: &p.UID})
			case p.DeletionTimestamp == nil && !isReady(p) && (!w.unready.Load() || strings.Contains(p.Name, "-first")):
				p.Status.Phase, p.Status.Conditions = corev1.PodRunning, []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				_ = w.admin.Status().Update(ctx, p)
			}
		}
		w.scale(ctx)
		w.budgets(ctx, pods)
		if !w.lazy.Load() {
			w.autoscale(ctx, pods)
		}
	}
}

func (w *world) scale(ctx context.Context) {
	var deployments appsv1.DeploymentList
	_ = w.admin.List(ctx, &deployments, client.InNamespace("shop"))
	pods := w.pods()
	for i := range deployments.Items {
		d, have := &deployments.Items[i], 0
		for _, p := range pods {
			if p.Labels["app"] == d.Name && p.DeletionTimestamp == nil {
				have++
			}
		}
		for _, name := range []string{"c", "b"} {
			if n := w.getNode(name); have < int(*d.Spec.Replicas) && n != nil && !n.Spec.Unschedulable {
				w.pod("shop", fmt.Sprintf("%s-5d9-%d", d.Name, w.number.Add(1)), name, d)
				break
			}
		}
	}
}

func (w *world) budgets(ctx context.Context, pods []corev1.Pod) {
	var budgets policyv1.PodDisruptionBudgetList
	_ = w.admin.List(ctx, &budgets)
	for i := range budgets.Items {
		b := &budgets.Items[i]
		s := policyv1.PodDisruptionBudgetStatus{ObservedGeneration: b.Generation, DesiredHealthy: b.Spec.MinAvailable.IntVal}
		for _, p := range pods {
			if p.Labels["app"] == b.Name && p.DeletionTimestamp == nil {
				s.ExpectedPods++
				if isReady(&p) {
					s.CurrentHealthy++
				}
			}
		}
		s.DisruptionsAllowed = max(0, s.CurrentHealthy-s.DesiredHealthy)
		if o := b.Status; o.ObservedGeneration != s.ObservedGeneration || o.ExpectedPods != s.ExpectedPods || o.CurrentHealthy != s.CurrentHealthy || o.DisruptionsAllowed != s.DisruptionsAllowed {
			b.Status = s
			_ = w.admin.Status().Update(ctx, b)
		}
	}
}

func (w *world) autoscale(ctx context.Context, pods []corev1.Pod) {
	var list corev1.NodeList
	_ = w.admin.List(ctx, &list)
	for i := range list.Items {
		n := &list.Items[i]
		if n.Spec.Unschedulable && !slices.ContainsFunc(pods, func(p corev1.Pod) bool { return p.Spec.NodeName == n.Name }) {
			_ = w.admin.Delete(ctx, n)
		}
	}
}

// agent is one process with the permissions of the agent and no others.
type agent struct {
	*Drainer
	w *world
	// dead makes every request fail, as if the process or its network was gone.
	dead atomic.Bool
	stop func()
	// before runs before each request that changes something.
	mu     sync.Mutex
	before func(what string) error
}

var errDead = errors.New("the process is gone")

func (a *agent) on(what string) error {
	if a.dead.Load() {
		return errDead
	}
	a.mu.Lock()
	fn := a.before
	a.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(what)
}

func (a *agent) setBefore(fn func(string) error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.before = fn
}

func (w *world) agent(id string, change ...func(*timing)) *agent {
	w.t.Helper()
	cfg := rest.CopyConfig(w.cfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:sartor-agent:sartor-agent", Groups: []string{"system:authenticated"}}
	cfg.QPS = -1
	direct, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
	require.NoError(w.t, err)
	a := &agent{w: w}
	c := interceptor.NewClient(direct, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if err := a.on("get"); err != nil {
				return err
			}
			return c.Get(ctx, key, o, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			if err := a.on("list"); err != nil {
				return err
			}
			return c.List(ctx, l, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if err := a.on("create"); err != nil {
				return err
			}
			return c.Create(ctx, o, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			if err := a.on("update"); err != nil {
				return err
			}
			return c.Update(ctx, o, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			if err := a.on("patch"); err != nil {
				return err
			}
			return c.Patch(ctx, o, p, opts...)
		},
		SubResourceCreate: func(ctx context.Context, c client.Client, sub string, o, s client.Object, opts ...client.SubResourceCreateOption) error {
			if err := a.on("evict"); err != nil {
				return err
			}
			return c.SubResource(sub).Create(ctx, o, s, opts...)
		},
	})
	reader, err := collect.NewReader(cfg)
	require.NoError(w.t, err)
	reader.Identify = true
	t := fast
	for _, fn := range change {
		fn(&t)
	}
	a.Drainer = newDrainer(Options{
		Client: c, Reader: reader, ClusterUID: uidOfCluster, Namespace: agentNamespace, Name: "agent", ID: id, Log: testr.New(w.t).WithName(id),
	}, t)
	ctx, cancel := context.WithCancel(w.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.Start(ctx)
	}()
	a.stop = func() { cancel(); <-done }
	w.t.Cleanup(a.stop)
	return a
}

// order returns the message for a drain of the node a as its plan is now.
func (a *agent) order(id string, change ...func(*agentv1.StartDrain)) *agentv1.StartDrain {
	a.w.t.Helper()
	require.Empty(a.w.t, a.planOf("a").Blockers)
	return a.orderFor("a", id, change...)
}

func (a *agent) orderFor(node, id string, change ...func(*agentv1.StartDrain)) *agentv1.StartDrain {
	a.w.t.Helper()
	m := &agentv1.StartDrain{
		ClusterUid: uidOfCluster, Drain: id, Node: node, SentAt: timestamppb.Now(), StartBefore: timestamppb.New(time.Now().Add(time.Hour)),
		SettledAt: timestamppb.New(time.Now().Add(-time.Hour)), MaxPerDay: 3, ReadyTimeout: durationpb.New(5 * time.Second), RemovalTimeout: durationpb.New(5 * time.Second),
	}
	plan := a.planOf(node)
	m.NodeUid, m.Digest = plan.NodeUID, plan.Digest()
	for _, fn := range change {
		fn(m)
	}
	return m
}

func (a *agent) planOf(node string) *consolidation.DrainPlan {
	a.w.t.Helper()
	drains, err := a.drains(a.w.t.Context(), consolidation.DrainOptions{RemovalTimeout: time.Minute})
	require.NoError(a.w.t, err)
	plan := drains.Plan(node)
	require.NotNil(a.w.t, plan)
	return plan
}

// stored returns a drain as it is in the cluster.
func (w *world) stored(id string) *Record {
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: LeaseName}}
	if !w.get(lease) {
		return nil
	}
	var s state
	if json.Unmarshal([]byte(lease.Annotations[stateAnnotation]), &s) != nil {
		return nil
	}
	if s.Active != nil && s.Active.Drain == id {
		return s.Active
	}
	for i := range s.Results {
		if s.Results[i].Drain == id {
			return &s.Results[i]
		}
	}
	return nil
}

func (w *world) until(id string, phase Phase) *Record {
	w.t.Helper()
	var r *Record
	w.eventually(func() bool { r = w.stored(id); return r != nil && r.Phase == phase }, "the drain never got to %s", phase)
	return r
}

func (w *world) ended(id string, result Result, reason Reason) *Record {
	w.t.Helper()
	r := w.until(id, Ended)
	assert.Equal(w.t, result, r.Result, r.Message)
	assert.Equal(w.t, reason, r.Reason, r.Message)
	return r
}

func (w *world) assertFree() {
	w.t.Helper()
	n := w.getNode("a")
	require.NotNil(w.t, n)
	assert.False(w.t, n.Spec.Unschedulable, "the node is cordoned")
	assert.NotContains(w.t, n.Labels, NodeLabel)
}

func TestDrain(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a", "b")
	w.deployment("api", "a")
	w.pdb("web", 1)
	a := w.agent("one")
	m := a.order("d1")
	require.NoError(t, a.Begin(t.Context(), m))
	r := w.ended("d1", Removed, "")
	assert.NoError(t, a.Begin(t.Context(), m), "the same message again changes nothing")
	assert.Nil(t, w.getNode("a"))
	assert.NotNil(t, r.CordonedAt)
	require.Len(t, r.Pods, 2)
	for _, p := range r.Pods {
		assert.Equal(t, PodReady, p.State)
	}
	require.Len(t, a.Report().GetDrains(), 1)
	back := RecordOf(a.Report().GetDrains()[0])
	assert.Equal(t, r.Pods, back.Pods)
	assert.Equal(t, r.Result, back.Result)
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: LeaseName}}
	require.True(t, w.get(lease))
	assert.Empty(t, *lease.Spec.HolderIdentity, "others can go on")
}

// The agent has no permission to do more than it says.
func TestPermissions(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a")
	a := w.agent("one")
	pod := w.pods()[0]
	assert.ErrorContains(t, a.Client.Delete(t.Context(), &pod), "forbidden")
	assert.ErrorContains(t, a.Client.Delete(t.Context(), w.getNode("a")), "forbidden")
	assert.ErrorContains(t, a.Client.Update(t.Context(), w.getNode("a")), "forbidden")
	other := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "other"}}
	w.create(other)
	assert.ErrorContains(t, a.Client.Update(t.Context(), other), "forbidden")
}

func TestPodsNotReady(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a", "b")
	w.deployment("zoo", "a")
	a := w.agent("one")
	w.unready.Store(true)
	require.NoError(t, a.Begin(t.Context(), a.order("d1")))
	r := w.ended("d1", RolledBack, NotReady)
	w.assertFree()
	assert.Equal(t, []PodState{PodGone, PodWaiting}, []PodState{r.Pods[0].State, r.Pods[1].State}, "the other pod stays")
	w.unready.Store(false)
	w.eventually(func() bool { return len(a.planOf("a").Blockers) == 0 }, "blocked")
	err := a.Begin(t.Context(), a.order("d2"))
	assert.ErrorContains(t, err, "save the settings")
	assert.True(t, apply.Refused(err))
	require.NoError(t, a.Begin(t.Context(), a.order("d3", func(m *agentv1.StartDrain) { m.SettledAt = timestamppb.Now() })))
	w.ended("d3", Removed, "")
}

// The autoscaler can be faster than the pods, which doesn't make the drain a good one.
func TestRemovedWithPodsNotReady(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a")
	w.deployment("api", "b")
	a := w.agent("one")
	w.unready.Store(true)
	require.NoError(t, a.Begin(t.Context(), a.order("d1")))
	r := w.ended("d1", Removed, NotReady)
	assert.Contains(t, r.Message, "as many ready pods as before")
	assert.Nil(t, w.getNode("a"))
	m := a.orderFor("b", "d2", func(*agentv1.StartDrain) {})
	assert.ErrorContains(t, a.Begin(t.Context(), m), "save the settings")
}

// A request without an answer can still evict the pod a moment later.
func TestEvictionWithoutAnAnswer(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a", "b")
	w.deployment("zoo", "a")
	a := w.agent("one")
	w.unready.Store(true)
	var tries atomic.Int32
	var late atomic.Bool
	a.setBefore(func(what string) error {
		switch {
		case what == "evict" && tries.Add(1) == 1:
			late.Store(true)
			return apierrors.NewTimeoutError("slow", 0)
		case what == "update" && late.CompareAndSwap(true, false):
			for _, p := range w.pods() {
				if p.Name == "web-5d9-first0" {
					assert.NoError(t, w.admin.SubResource("eviction").Create(t.Context(), &p, &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name}}))
				}
			}
		}
		return nil
	})
	require.NoError(t, a.Begin(t.Context(), a.order("d1")))
	r := w.ended("d1", RolledBack, NotReady)
	assert.EqualValues(t, 1, tries.Load())
	assert.Equal(t, []PodState{PodGone, PodWaiting}, []PodState{r.Pods[0].State, r.Pods[1].State}, "the other pod stays")
	w.assertFree()
}

// Somebody can delete a pod that waits for its turn.
func TestPodDeletedBySomebody(t *testing.T) {
	for _, recovers := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovers %v", recovers), func(t *testing.T) {
			w := newWorld(t)
			w.deployment("web", "a", "b")
			w.deployment("yak", "a", "b")
			w.deployment("zoo", "a")
			a := w.agent("one")
			w.stuck.Store(true)
			require.NoError(t, a.Begin(t.Context(), a.order("d1")))
			w.eventually(func() bool { s := w.stored("d1"); return len(s.Pods) > 0 && s.Pods[0].State == PodEvicting }, "nothing was evicted")
			w.unready.Store(!recovers)
			for _, p := range w.pods() {
				if p.Name == "yak-5d9-first0" {
					require.NoError(t, w.admin.Delete(t.Context(), &p, client.GracePeriodSeconds(0)))
				}
				if !recovers && p.Name == "web-5d9-first1" {
					w.scaleTo("web", 1) // So that only yak is short.
				}
			}
			w.stuck.Store(false)
			if recovers {
				w.ended("d1", Removed, "")
				return
			}
			r := w.ended("d1", RolledBack, NotReady)
			assert.Contains(t, r.Message, "yak")
			assert.Equal(t, PodWaiting, r.Pods[2].State, "the next pod stays")
			w.assertFree()
		})
	}
}

// Whatever ended a drain, the next one waits until the workload has its pods back.
func TestPodsOwedByTheLastDrain(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a", "b")
	w.deployment("zoo", "a")
	a := w.agent("one")
	w.unready.Store(true)
	require.NoError(t, a.Begin(t.Context(), a.order("d1")))
	w.eventually(func() bool { s := w.stored("d1"); return len(s.Pods) > 0 && s.Pods[0].State == PodGone }, "nothing was evicted")
	a.stop()
	w.ended("d1", RolledBack, Restarted)
	w.assertFree()

	b := w.agent("two")
	for _, node := range []string{"a", "b"} {
		i := slices.IndexFunc(b.planOf(node).Blockers, func(o consolidation.DrainBlocker) bool {
			return o.Code == consolidation.CodePodNotReady && o.Object.Name == "web" && o.Temporary
		})
		assert.GreaterOrEqual(t, i, 0, node)
	}
	w.unready.Store(false)
	w.eventually(func() bool { return len(b.planOf("a").Blockers) == 0 }, "blocked")
	require.NoError(t, b.Begin(t.Context(), b.order("d2")))
	w.ended("d2", Removed, "")
}

// What changes while a node is drained.
func TestChangesMeanwhile(t *testing.T) {
	for _, r := range []struct {
		name string
		// change happens before the second pod is evicted.
		change func(w *world)
		result Result
		reason Reason
		check  func(w *world)
	}{
		{"a budget that allows nothing any more", func(w *world) { w.pdb("zoo", 1) }, RolledBack, Blocked, nil},
		{"a new pod", func(w *world) { w.pod("shop", "late", "a", nil) }, RolledBack, Changed, nil},
		{"an annotation on a pod", func(w *world) {
			for _, p := range w.pods() {
				if p.Labels["app"] == "zoo" {
					p.Annotations = map[string]string{"karpenter.sh/do-not-disrupt": "true"}
					require.NoError(w.t, w.admin.Update(w.t.Context(), &p))
				}
			}
		}, RolledBack, Blocked, nil},
		{"another node is cordoned", func(w *world) { w.cordon("b", true) }, RolledBack, Blocked, nil},
		{"somebody uncordons the node", func(w *world) { w.cordon("a", false) }, Left, TakenOver, nil},
		{"somebody takes over the cordon", func(w *world) { w.cordon("a", false); w.cordon("a", true) }, Left, TakenOver, func(w *world) {
			n := w.getNode("a")
			assert.True(w.t, n.Spec.Unschedulable, "the cordon of somebody else stays")
			assert.NotContains(w.t, n.Labels, NodeLabel)
		}},
		{"the node is gone", func(w *world) {
			for _, p := range w.pods() {
				if p.Spec.NodeName == "a" {
					_ = w.admin.Delete(w.t.Context(), &p, client.GracePeriodSeconds(0))
				}
			}
			require.NoError(w.t, w.admin.Delete(w.t.Context(), w.getNode("a")))
		}, Removed, "", func(w *world) { assert.Nil(w.t, w.getNode("a")) }},
		{"somebody deletes the Lease", func(w *world) {
			require.NoError(w.t, w.admin.Delete(w.t.Context(), &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: LeaseName}}))
		}, Removed, "", func(w *world) { assert.Nil(w.t, w.getNode("a")) }},
	} {
		t.Run(r.name, func(t *testing.T) {
			w := newWorld(t)
			w.deployment("web", "a", "b")
			w.deployment("zoo", "a")
			a := w.agent("one")
			w.stuck.Store(true) // The first pod stops once the change has happened.
			require.NoError(t, a.Begin(t.Context(), a.order("d1")))
			w.eventually(func() bool { s := w.stored("d1"); return len(s.Pods) > 0 && s.Pods[0].State == PodEvicting }, "nothing was evicted")
			r.change(w)
			w.stuck.Store(false)
			w.ended("d1", r.result, r.reason)
			if r.check != nil {
				r.check(w)
			} else {
				w.assertFree()
			}
			if r.result != Removed {
				assert.True(t, slices.ContainsFunc(w.pods(), func(p corev1.Pod) bool { return p.Labels["app"] == "zoo" && p.Spec.NodeName == "a" }), "the second pod stays")
			}
		})
	}
}

// cordon does it as kubectl does.
func (w *world) cordon(name string, on bool) {
	w.t.Helper()
	patch := `{"spec":{"unschedulable":true}}`
	if !on {
		patch = `{"spec":{"unschedulable":null}}`
	}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	require.NoError(w.t, w.admin.Patch(w.t.Context(), n, client.RawPatch(types.StrategicMergePatchType, []byte(patch)), client.FieldOwner("kubectl-cordon")))
}

// Kubernetes has the last word about a budget, also when the plan hasn't seen it yet.
func TestBudgetAtTheLastMoment(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a", "b")
	a := w.agent("one")
	var tries atomic.Int32
	a.setBefore(func(what string) error {
		if what == "evict" && tries.Add(1) == 1 {
			w.pdb("web", 2)
		}
		return nil
	})
	require.NoError(t, a.Begin(t.Context(), a.order("d1")))
	r := w.ended("d1", RolledBack, Blocked)
	assert.Equal(t, PodWaiting, r.Pods[0].State)
	assert.EqualValues(t, 1, tries.Load())
	w.assertFree()
	for _, p := range w.pods() {
		assert.NotContains(t, p.Name, "web-5d9-1", "nothing was evicted")
	}

	// What goes away by itself only holds the drain up.
	require.NoError(t, w.admin.DeleteAllOf(t.Context(), &policyv1.PodDisruptionBudget{}, client.InNamespace("shop")))
	a.setBefore(func(what string) error {
		if what == "evict" && tries.Add(1) < 5 {
			return apierrors.NewTooManyRequests("not now", 0)
		}
		return nil
	})
	require.NoError(t, a.Begin(t.Context(), a.order("d2")))
	w.ended("d2", Removed, "")
	assert.EqualValues(t, 5, tries.Load())
}

func TestNotStarted(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a", "b")
	a := w.agent("one")
	good := a.order("d1")
	for name, r := range map[string]struct {
		change func(*agentv1.StartDrain)
		reason Reason
	}{
		"another plan": {func(m *agentv1.StartDrain) { m.Digest = "sha256:0" }, Changed},
		"another node": {func(m *agentv1.StartDrain) { m.Node = "x" }, Changed},
		"blocked":      {func(*agentv1.StartDrain) { w.cordon("a", true) }, Blocked},
	} {
		m := a.order(strings.ReplaceAll(name, " ", "-"))
		r.change(m)
		require.NoError(t, a.Begin(t.Context(), m))
		w.ended(m.GetDrain(), NotStarted, r.reason)
		if name == "blocked" {
			assert.True(t, w.getNode("a").Spec.Unschedulable, "the cordon of somebody else stays")
			w.cordon("a", false)
		}
		w.assertFree()
	}
	for name, r := range map[string]struct {
		change func(*agentv1.StartDrain)
		text   string
	}{
		"another cluster": {func(m *agentv1.StartDrain) { m.ClusterUid = "x" }, "another cluster"},
		"too old":         {func(m *agentv1.StartDrain) { m.SentAt = timestamppb.New(time.Now().Add(-time.Hour)) }, "too old"},
		"over":            {func(m *agentv1.StartDrain) { m.StartBefore = timestamppb.New(time.Now().Add(-time.Second)) }, "is over"},
		"no digest":       {func(m *agentv1.StartDrain) { m.Digest = "" }, "no digest"},
		"never sent":      {func(m *agentv1.StartDrain) { m.SentAt = nil }, "valid times"},
		"much later":      {func(m *agentv1.StartDrain) { m.StartBefore = timestamppb.New(time.Now().Add(48 * time.Hour)) }, "within 24 hours"},
		"no budget":       {func(m *agentv1.StartDrain) { m.MaxPerDay = 0 }, "nodes per day"},
		"no times":        {func(m *agentv1.StartDrain) { m.ReadyTimeout = nil }, "timeouts"},
		"no label":        {func(m *agentv1.StartDrain) { m.Drain = "-x" }, "valid id"},
	} {
		good.Drain, good.SentAt = "bad", timestamppb.Now()
		m := &agentv1.StartDrain{
			ClusterUid: good.ClusterUid, Drain: good.Drain, Node: good.Node, NodeUid: good.NodeUid, Digest: good.Digest, SentAt: good.SentAt, StartBefore: good.StartBefore,
			SettledAt: good.SettledAt, MaxPerDay: good.MaxPerDay, ReadyTimeout: good.ReadyTimeout, RemovalTimeout: good.RemovalTimeout,
		}
		r.change(m)
		err := a.Begin(t.Context(), m)
		assert.ErrorContains(t, err, r.text, name)
		assert.True(t, apply.Refused(err), name)
		w.assertFree()
	}
}

func TestNotRemovedAndBudget(t *testing.T) {
	w := newWorld(t)
	w.lazy.Store(true)
	w.deployment("web", "a", "b")
	a := w.agent("one")
	require.NoError(t, a.Begin(t.Context(), a.order("d1", func(m *agentv1.StartDrain) { m.RemovalTimeout = durationpb.New(time.Second) })))
	w.ended("d1", RolledBack, NotRemoved)
	w.assertFree()
	w.deployment("api", "a")
	err := a.Begin(t.Context(), a.order("d2", func(m *agentv1.StartDrain) { m.MaxPerDay = 1 }))
	assert.ErrorContains(t, err, "24 hours")
	assert.True(t, apply.Refused(err))
}

// However a process ends, the next one uncordons the node, and only that.
func TestCrash(t *testing.T) {
	for _, phase := range []Phase{Cordoning, Evicting, Waiting} {
		t.Run(string(phase), func(t *testing.T) {
			w := newWorld(t)
			w.lazy.Store(true)
			w.deployment("web", "a", "b")
			a := w.agent("one")
			m := a.order("d1")
			patched := make(chan struct{})
			a.setBefore(func(what string) error {
				if phase == Cordoning && what == "update" && w.getNode("a").Spec.Unschedulable {
					a.dead.Store(true) // The node is cordoned, but that isn't written down.
					select {
					case <-patched:
					default:
						close(patched)
					}
					return errDead
				}
				return nil
			})
			w.stuck.Store(phase == Evicting)
			require.NoError(t, a.Begin(t.Context(), m))
			if phase == Cordoning {
				<-patched
			} else {
				w.until("d1", phase)
			}
			w.eventually(func() bool { return w.getNode("a").Spec.Unschedulable }, "not cordoned")
			a.dead.Store(true)
			w.stuck.Store(false)
			next := w.agent("two")
			w.ended("d1", RolledBack, Restarted)
			w.assertFree()
			w.eventually(func() bool { return len(next.Report().GetDrains()) == 1 }, "the next one doesn't know it")
		})
	}
	t.Run("and somebody else cordons", func(t *testing.T) {
		w := newWorld(t)
		w.lazy.Store(true)
		w.deployment("web", "a", "b")
		a := w.agent("one")
		require.NoError(t, a.Begin(t.Context(), a.order("d1")))
		w.until("d1", Waiting)
		a.dead.Store(true)
		w.cordon("a", false)
		w.cordon("a", true)
		w.agent("two")
		w.ended("d1", Left, Restarted)
		assert.True(t, w.getNode("a").Spec.Unschedulable)
		assert.NotContains(t, w.getNode("a").Labels, NodeLabel)
	})
	t.Run("and the node goes", func(t *testing.T) {
		w := newWorld(t)
		w.lazy.Store(true)
		w.deployment("web", "a", "b")
		a := w.agent("one")
		require.NoError(t, a.Begin(t.Context(), a.order("d1")))
		w.until("d1", Waiting)
		a.dead.Store(true)
		require.NoError(t, w.admin.Delete(t.Context(), w.getNode("a")))
		w.agent("two")
		w.ended("d1", Removed, "")
	})
	t.Run("and the Lease is gone", func(t *testing.T) {
		w := newWorld(t)
		w.lazy.Store(true)
		w.deployment("web", "a", "b")
		a := w.agent("one")
		require.NoError(t, a.Begin(t.Context(), a.order("d1")))
		w.until("d1", Waiting)
		a.dead.Store(true)
		require.NoError(t, w.admin.Delete(t.Context(), &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: LeaseName}}))
		w.agent("two")
		w.eventually(func() bool { return !w.getNode("a").Spec.Unschedulable }, "the node stays cordoned")
		w.assertFree()
	})
	t.Run("and the state can't be read", func(t *testing.T) {
		w := newWorld(t)
		w.lazy.Store(true)
		w.deployment("web", "a", "b")
		a := w.agent("one")
		require.NoError(t, a.Begin(t.Context(), a.order("d1")))
		w.until("d1", Waiting)
		a.dead.Store(true)
		lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: LeaseName}}
		w.eventually(func() bool {
			lease.Annotations = nil
			w.get(lease)
			lease.Annotations[stateAnnotation] = "{"
			return w.admin.Update(t.Context(), lease) == nil
		}, "no change")
		next := w.agent("two")
		w.eventually(func() bool { return !w.getNode("a").Spec.Unschedulable }, "the node stays cordoned")
		w.assertFree()
		w.deployment("api", "a")
		w.eventually(func() bool { return w.stored("unknown") != nil }, "not repaired")
		assert.ErrorContains(t, next.Begin(t.Context(), next.order("d2")), "save the settings")
	})
}

func TestShutdown(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a", "b")
	w.deployment("zoo", "a")
	a := w.agent("one")
	w.stuck.Store(true)
	require.NoError(t, a.Begin(t.Context(), a.order("d1")))
	w.eventually(func() bool { return w.getNode("a").Spec.Unschedulable }, "not cordoned")
	a.stop()
	w.ended("d1", RolledBack, Restarted)
	w.assertFree()
}

func TestStopAndDisconnect(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a", "b")
	w.deployment("zoo", "a")
	a := w.agent("one", func(t *timing) { t.disconnected = 1500 * time.Millisecond })
	w.stuck.Store(true)
	heartbeat := make(chan struct{})
	go func() {
		for {
			select {
			case <-heartbeat:
				return
			case <-time.After(100 * time.Millisecond):
				a.Heard()
			}
		}
	}()
	require.NoError(t, a.Begin(t.Context(), a.order("d1")))
	w.until("d1", Evicting)
	assert.Error(t, a.Stop(t.Context(), &agentv1.StopDrain{ClusterUid: uidOfCluster, Drain: "x"}))
	assert.Error(t, a.Stop(t.Context(), &agentv1.StopDrain{ClusterUid: "x", Drain: "d1"}))
	require.NoError(t, a.Stop(t.Context(), &agentv1.StopDrain{ClusterUid: uidOfCluster, Drain: "d1", Message: "Somebody stopped it."}))
	assert.Equal(t, "Somebody stopped it.", w.ended("d1", RolledBack, Stopped).Message)
	w.assertFree()
	require.NoError(t, a.Stop(t.Context(), &agentv1.StopDrain{ClusterUid: uidOfCluster, Drain: "d1"}))

	w.stuck.Store(false)
	w.eventually(func() bool { return len(a.planOf("a").Blockers) == 0 }, "blocked")
	w.stuck.Store(true)
	require.NoError(t, a.Begin(t.Context(), a.order("d2")))
	w.until("d2", Evicting)
	close(heartbeat)
	w.ended("d2", RolledBack, Disconnected)
	w.assertFree()
}

// Two installations of Sartor on one cluster get one drain at a time.
func TestTwoAgents(t *testing.T) {
	w := newWorld(t)
	w.lazy.Store(true)
	w.deployment("web", "a", "b")
	one, two := w.agent("one"), w.agent("two")
	m1, m2 := one.order("d1"), two.order("d2")
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Go(func() { errs[0] = one.Begin(t.Context(), m1) })
	wg.Go(func() { errs[1] = two.Begin(t.Context(), m2) })
	wg.Wait()
	require.NotEqual(t, errs[0] == nil, errs[1] == nil, "%v, %v", errs[0], errs[1])
	first, id, other, order := one, "d1", two, m2
	if errs[0] != nil {
		first, id, other, order = two, "d2", one, m1
	}
	w.until(id, Waiting)
	assert.True(t, apply.Refused(other.Begin(t.Context(), order)))

	// The first one can't write any more, as with a network that is half broken, and the
	// other takes over. Then the first does nothing about it, also when it can write again.
	first.setBefore(func(what string) error {
		if what == "update" || what == "patch" || what == "evict" {
			return errDead
		}
		return nil
	})
	w.ended(id, RolledBack, Restarted)
	w.assertFree()
	first.setBefore(nil)
	time.Sleep(time.Second)
	assert.Equal(t, RolledBack, w.stored(id).Result)
	w.assertFree()
}

func TestResultsThatStay(t *testing.T) {
	now := time.Now()
	s := &state{Results: []Record{
		{Drain: "cordoned", CordonedAt: &now, EndedAt: &now}, {Drain: "paused", Reason: NotReady, EndedAt: &now},
	}}
	for i := range 2 * keptResults {
		s.end(&Record{Drain: fmt.Sprint(i), UpdatedAt: now, EndedAt: &now, Pods: []Pod{{}}})
	}
	assert.Len(t, s.Results, keptResults)
	assert.Equal(t, 1, s.cordonedSince(now.Add(-time.Hour)))
	assert.Equal(t, now, s.pausedSince())
	assert.Empty(t, s.Results[keptPods].Pods)
}

func TestCordonOf(t *testing.T) {
	entry := func(manager, fields string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, FieldsV1: metav1.NewFieldsV1(fields)}
	}
	ours := entry(manager, `{"f:spec":{"f:unschedulable":{}}}`)
	for name, r := range map[string]struct {
		cordoned bool
		fields   []metav1.ManagedFieldsEntry
		want     cordoned
	}{
		"not cordoned": {false, []metav1.ManagedFieldsEntry{ours}, byNobody},
		"ours":         {true, []metav1.ManagedFieldsEntry{entry("kubelet", `{"f:status":{}}`), ours}, byUs},
		"shared":       {true, []metav1.ManagedFieldsEntry{ours, entry("kubectl", `{"f:spec":{"f:unschedulable":{}}}`)}, byOthers},
		"unknown":      {true, nil, byOthers},
		"unreadable":   {true, []metav1.ManagedFieldsEntry{ours, entry("x", `{`)}, byOthers},
	} {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{ManagedFields: r.fields}, Spec: corev1.NodeSpec{Unschedulable: r.cordoned}}
		assert.Equal(t, r.want, cordonOf(n), name)
	}
}

// The server asks for a plan with a query, whose answer can come in parts.
func TestQuery(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a", "b")
	a := w.agent("one")
	timeout := 20 * time.Second
	ask := func(q *agentv1.DrainPlanQuery) (*consolidation.DrainAnswer, agentv1.QueryError) {
		t.Helper()
		var data []byte
		var last *agentv1.QueryResult
		a.Run(t.Context(), &agentv1.Query{Id: 7, Timeout: durationpb.New(timeout), Query: &agentv1.Query_DrainPlan{DrainPlan: q}}, func(r *agentv1.QueryResult) error {
			assert.EqualValues(t, 7, r.GetId())
			data, last = append(data, r.GetData()...), r
			return nil
		})
		require.NotNil(t, last)
		if last.GetError() != agentv1.QueryError_QUERY_ERROR_UNSPECIFIED {
			return nil, last.GetError()
		}
		require.True(t, last.GetLast())
		var out consolidation.DrainAnswer
		require.NoError(t, json.Unmarshal(data, &out))
		return &out, 0
	}
	got, _ := ask(&agentv1.DrainPlanQuery{Nodes: []string{"a"}, Only: true})
	require.NotNil(t, got.Plan)
	assert.Equal(t, a.planOf("a").Digest(), got.Plan.Digest())
	got, _ = ask(&agentv1.DrainPlanQuery{Skip: []string{"a"}})
	assert.Nil(t, got.Plan, "the agent runs on b, and c is empty")
	assert.Len(t, got.Blocked, 2)

	timeout = time.Nanosecond
	_, failed := ask(&agentv1.DrainPlanQuery{})
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_TIMEOUT, failed)
	timeout = 20 * time.Second
	a.dead.Store(true)
	_, failed = ask(&agentv1.DrainPlanQuery{})
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_UNREACHABLE, failed)
	assert.False(t, w.getNode("a").Spec.Unschedulable, "a question changes nothing")
}

// TestRequestsFail has every request of a drain fail in turn, with all others for a moment. However that
// ends, no node stays cordoned, and no pod goes that wasn't the next one.
func TestRequestsFail(t *testing.T) {
	// Every third one is enough to get all parts of a drain, and all of them take minutes.
	const workers, step = 4, 3
	for worker := range workers {
		t.Run(fmt.Sprint(worker), func(t *testing.T) {
			w := newWorld(t)
			w.lazy.Store(true)
			w.deployment("web", "b")
			a := w.agent("one", func(t *timing) {
				t.look, t.ready, t.removal = 100*time.Millisecond, 200*time.Millisecond, 200*time.Millisecond
			})
			reached := true
			for n := 1 + worker*step; reached; n += workers * step {
				require.NoError(t, client.IgnoreNotFound(w.admin.Delete(t.Context(), &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: LeaseName}})))
				web := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web"}}
				require.True(t, w.get(web))
				name := fmt.Sprintf("web-5d9-first%d", n)
				w.pod("shop", name, "a", web)
				w.scaleTo("web", *web.Spec.Replicas+1)
				before := map[types.UID]bool{}
				w.eventually(func() bool {
					clear(before)
					for _, p := range w.pods() {
						if !isReady(&p) {
							return false
						}
						before[p.UID] = true
					}
					return len(a.planOf("a").Blockers) == 0
				}, "not ready")
				id := fmt.Sprintf("d%d", n)
				m := a.order(id, func(m *agentv1.StartDrain) { m.RemovalTimeout = durationpb.New(200 * time.Millisecond) })
				var requests atomic.Int32
				var since atomic.Pointer[time.Time]
				a.setBefore(func(string) error {
					if int(requests.Add(1)) == n {
						now := time.Now()
						since.Store(&now)
					}
					if at := since.Load(); at != nil && time.Since(*at) < 200*time.Millisecond {
						return errDead
					}
					return nil
				})
				if a.Begin(t.Context(), m) != nil {
					w.eventually(func() bool { return a.Begin(t.Context(), m) == nil }, "it never begins")
				}
				r := w.until(id, Ended)
				assert.NotEqual(t, Removed, r.Result)
				w.eventually(func() bool { return !w.getNode("a").Spec.Unschedulable }, "request %d: the node stays cordoned", n)
				w.assertFree()
				for _, p := range w.pods() {
					delete(before, p.UID)
				}
				assert.LessOrEqual(t, len(before), 1, "request %d: other pods went", n)
				reached = since.Load() != nil
				a.setBefore(nil)
				for _, p := range w.pods() {
					if p.Name == name {
						w.scaleTo("web", *web.Spec.Replicas)
						require.NoError(t, client.IgnoreNotFound(w.admin.Delete(t.Context(), &p, client.GracePeriodSeconds(0))))
					}
				}
			}
		})
	}
}

// The empty node waits for its autoscaler. No other one goes meanwhile, and whoever takes its cordon over keeps it.
func TestTakenOverWhileWaiting(t *testing.T) {
	w := newWorld(t)
	w.lazy.Store(true)
	w.deployment("web", "a", "b")
	a := w.agent("one")
	require.NoError(t, a.Begin(t.Context(), a.order("d1", func(m *agentv1.StartDrain) { m.RemovalTimeout = durationpb.New(time.Minute) })))
	w.until("d1", Waiting)
	err := a.Begin(t.Context(), a.orderFor("b", "d2"))
	require.Error(t, err)
	assert.True(t, apply.Refused(err), err)
	assert.Nil(t, w.stored("d2"))
	w.cordon("a", false)
	w.cordon("a", true)
	w.ended("d1", Left, TakenOver)
	assert.True(t, w.getNode("a").Spec.Unschedulable)
}

// Nobody waits for the pods of a workload that was deleted meanwhile.
func TestWorkloadDeletedMeanwhile(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a", "b")
	a := w.agent("one")
	w.unready.Store(true)
	require.NoError(t, a.Begin(t.Context(), a.order("d1", func(m *agentv1.StartDrain) { m.ReadyTimeout = durationpb.New(20 * time.Second) })))
	w.eventually(func() bool { r := w.stored("d1"); return len(r.Pods) > 0 && r.Pods[0].State == PodGone }, "nothing was evicted")
	require.NoError(t, w.admin.Delete(t.Context(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web"}}))
	w.ended("d1", Removed, "")
}

func TestCut(t *testing.T) {
	assert.Equal(t, "short", cut("short"))
	assert.Len(t, []rune(cut(strings.Repeat("ä", 2*maxMessage))), maxMessage)
}

// TestRequestsRefused has Kubernetes refuse one kind of request, once or for good.
func TestRequestsRefused(t *testing.T) {
	nodes, pods := schema.GroupResource{Resource: "nodes"}, schema.GroupResource{Resource: "pods"}
	for name, r := range map[string]struct {
		request string
		times   int32
		err     error
		result  Result
		reason  Reason
		message string
	}{
		"the cordon":                   {"patch", 1, apierrors.NewForbidden(nodes, "a", nil), NotStarted, Failed, "couldn't be cordoned"},
		"the cordon of a changed node": {"patch", 2, apierrors.NewConflict(nodes, "a", nil), Removed, "", ""},
		"an eviction":                  {"evict", 1, apierrors.NewForbidden(pods, "web", nil), RolledBack, Failed, "couldn't be evicted"},
		"an eviction without the pod":  {"evict", 1, apierrors.NewNotFound(pods, "web"), RolledBack, NotReady, "didn't stop in time"},
		"an eviction for now":          {"evict", 2, apierrors.NewTooManyRequests("a budget", 0), Removed, "", ""},
		"to read pods":                 {"list", 1 << 20, errDead, RolledBack, Blocked, "the process is gone"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.deployment("web", "a", "b")
			a := w.agent("one", func(t *timing) { t.ready = 300 * time.Millisecond })
			m := a.order("d1", func(m *agentv1.StartDrain) { m.ReadyTimeout = durationpb.New(time.Second) })
			var times atomic.Int32
			var cordoned atomic.Bool
			a.setBefore(func(what string) error {
				if what == r.request && (what != "list" || cordoned.Load()) && times.Add(1) <= r.times {
					return r.err
				}
				if what == "patch" {
					cordoned.Store(true)
				}
				return nil
			})
			require.NoError(t, a.Begin(t.Context(), m))
			if r.request == "list" {
				w.until("d1", RollingBack)
				time.Sleep(time.Second)
				assert.True(t, w.getNode("a").Spec.Unschedulable, "nobody can know whose cordon it is, so the agent keeps trying")
				a.setBefore(nil)
			}
			got := w.until("d1", Ended)
			assert.Equal(t, []any{r.result, r.reason}, []any{got.Result, got.Reason}, got.Message)
			assert.Contains(t, got.Message, r.message)
			if r.result != Removed {
				w.assertFree()
			}
		})
	}
}

// An autoscaler that has begun to remove the node gets more time for it.
func TestRemovalTakesLong(t *testing.T) {
	w := newWorld(t)
	w.lazy.Store(true)
	w.deployment("web", "a", "b")
	a := w.agent("one")
	require.NoError(t, a.Begin(t.Context(), a.order("d1", func(m *agentv1.StartDrain) { m.RemovalTimeout = durationpb.New(3 * time.Second) })))
	w.until("d1", Waiting)
	n := w.getNode("a")
	patch := client.MergeFrom(n.DeepCopy())
	n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: "ToBeDeletedByClusterAutoscaler", Effect: corev1.TaintEffectNoSchedule})
	require.NoError(t, w.admin.Patch(t.Context(), n, patch))
	require.Never(t, func() bool { return w.stored("d1").Phase == Ended }, 4*time.Second, 100*time.Millisecond, "it is being removed")
	w.lazy.Store(false)
	w.ended("d1", Removed, "")
}

// The agent also changes the resources of pods. Those on the node that is emptied stay as they are, and
// a change of one that came before doesn't end the drain.
func TestPodsResizedToo(t *testing.T) {
	w := newWorld(t)
	for _, file := range []string{"apply_policy.yaml", "apply_role.yaml"} {
		w.apply(file)
	}
	w.deployment("api", "b")
	w.deployment("web", "a")
	web := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web"}}
	require.True(t, w.get(web))
	web.Status.ObservedGeneration, web.Status.Replicas, web.Status.UpdatedReplicas = web.Generation, 1, 1
	require.NoError(t, w.admin.Status().Update(t.Context(), web))
	a := w.agent("one")
	a.Applies = true
	m := a.order("d1")
	resize := func(name, cpu string) {
		for _, p := range w.pods() {
			if p.Labels["app"] == name {
				patch := fmt.Appendf(nil, `{"spec":{"containers":[{"name":"app","resources":{"requests":{"cpu":%q}}}]}}`, cpu)
				assert.NoError(t, w.admin.SubResource("resize").Patch(t.Context(), &p, client.RawPatch(types.StrategicMergePatchType, patch)))
			}
		}
	}

	evict, tries := make(chan struct{}), atomic.Int64{}
	a.setBefore(func(what string) error {
		if what == "evict" && tries.Add(1) == 1 {
			select {
			case <-evict:
			case <-t.Context().Done():
				return errDead
			}
			resize("web", "120m") // After it was approved, between the last look and the eviction.
		}
		return nil
	})
	m.ReadyTimeout = durationpb.New(30 * time.Second)
	require.NoError(t, a.Begin(t.Context(), m))
	w.eventually(func() bool { return tries.Load() == 1 }, "no eviction")

	disco, err := discovery.NewDiscoveryClientForConfig(w.cfg)
	require.NoError(t, err)
	applier := apply.New(apply.Options{
		Client: a.Client, ClusterUID: uidOfCluster, KubernetesVersion: "v1.37.0", Namespaces: []string{"shop"}, Limits: podvalues.Unlimited,
		Log: testr.New(t), Discovery: disco, Drains: a.Drainer,
	})
	go func() { _ = applier.Start(t.Context()) }()
	change := func(name, from string) error {
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}}
		require.True(t, w.get(d))
		return applier.Apply(t.Context(), &agentv1.ApplyChange{
			Id: 1, ClusterUid: uidOfCluster, Change: "c-" + name, Revision: 1, SentAt: timestamppb.Now(), StartBefore: timestamppb.New(time.Now().Add(time.Hour)),
			Workload: &agentv1.WorkloadRef{Kind: "Deployment", Namespace: "shop", Name: name, Uid: string(d.UID)},
			Containers: []*agentv1.ContainerChange{{
				Name: "app", Template: &agentv1.ResourceValues{}, From: &agentv1.ResourceValues{CpuRequest: from, MemoryRequest: "100Mi"},
				To: &agentv1.ResourceValues{CpuRequest: "150m", MemoryRequest: "100Mi"},
			}},
		})
	}
	entry := func(name string) autoscalingv1alpha1.AppliedWorkload {
		r := &autoscalingv1alpha1.AppliedResources{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "applied"}}
		w.get(r)
		return r.Workloads["Deployment/"+name]
	}
	cpu := func(name string) string {
		for _, p := range w.pods() {
			if p.Labels["app"] == name {
				return p.Spec.Containers[0].Resources.Requests.Cpu().String()
			}
		}
		return ""
	}
	w.eventually(func() bool { return change("web", "100m") == nil }, "refused: %v", change("web", "100m"))
	w.eventually(func() bool {
		return len(entry("web").Notices) > 0 || entry("web").Phase == autoscalingv1alpha1.AppliedFailed
	}, "it doesn't wait: %v", change("web", "100m"))
	assert.Equal(t, "NodeDrained", entry("web").Notices[0].Reason)
	assert.Equal(t, "100m", cpu("web"))

	close(evict)
	r := w.ended("d1", Removed, "")
	assert.Equal(t, PodReady, r.Pods[0].State)
	assert.GreaterOrEqual(t, tries.Load(), int64(2), "the first eviction was for the pod before it was changed")
	w.eventually(func() bool { return cpu("web") == "150m" }, "the pod on the other node didn't get it")
	assert.Equal(t, autoscalingv1alpha1.AppliedFirst, entry("web").Phase)
	assert.Equal(t, "100m", cpu("api"))
}

// A replacement gets ready and fails right after, before the next pod of the same workload goes.
func TestReview_ReplacementFailsAfterReady(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a", "a", "a")
	a := w.agent("one")
	var failed atomic.Bool
	a.setBefore(func(what string) error {
		if what != "list" || failed.Load() {
			return nil
		}
		s := w.stored("d1")
		if s == nil || len(s.Pods) == 0 || s.Pods[0].State != PodReady || !failed.CompareAndSwap(false, true) {
			return nil
		}
		w.unready.Store(true)
		for _, p := range w.pods() {
			if p.Labels["app"] == "web" && !strings.Contains(p.Name, "-first") {
				p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
				assert.NoError(t, w.admin.Status().Update(t.Context(), &p))
			}
		}
		return nil
	})
	require.NoError(t, a.Begin(t.Context(), a.order("d1")))
	w.eventually(func() bool { s := w.stored("d1"); return s != nil && s.Phase == Ended }, "it goes on")
	r := w.stored("d1")
	require.True(t, failed.Load())
	ready := 0
	for _, p := range w.pods() {
		if p.Labels["app"] == "web" && p.DeletionTimestamp == nil && isReady(&p) {
			ready++
		}
	}
	t.Logf("result %s, reason %s, %q, ready %d of 3", r.Result, r.Reason, r.Message, ready)
	assert.Equal(t, PodWaiting, r.Pods[1].State, "the second pod must stay: the first replacement isn't ready")
}

// While a pod is changed, its node can't be cordoned.
func TestSpare(t *testing.T) {
	w := newWorld(t)
	w.deployment("web", "a")
	a := w.agent("one")
	m := a.order("d1")
	require.NoError(t, a.Spare(t.Context(), func(drained map[string]bool) error {
		assert.Empty(t, drained)
		require.NoError(t, a.Begin(t.Context(), m))
		w.eventually(func() bool { s := w.stored("d1"); return s != nil && s.Phase == Cordoning }, "it didn't begin")
		time.Sleep(500 * time.Millisecond)
		assert.False(t, w.getNode("a").Spec.Unschedulable)
		return nil
	}))
	w.eventually(func() bool { n := w.getNode("a"); return n == nil || n.Spec.Unschedulable }, "it isn't cordoned")
	w.ended("d1", Removed, "")
	a.setBefore(func(what string) error {
		if what == "list" {
			return errDead
		}
		return nil
	})
	assert.ErrorIs(t, a.Spare(t.Context(), func(map[string]bool) error { t.Error("it isn't known"); return nil }), errDead)

	// Nor is anything planned while it isn't known what the next pods ask for.
	a.Applies = true
	a.setBefore(func(what string) error {
		if what == "list" {
			return errDead
		}
		return nil
	})
	_, err := a.drains(t.Context(), consolidation.DrainOptions{Running: "d2"})
	assert.ErrorContains(t, err, "what new pods get")
}
