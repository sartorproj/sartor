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
	"bytes"
	"context"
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

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/podvalues"
	"github.com/sartorproj/sartor/internal/policies"
)

const (
	agentNamespace = "sartor-agent"
	agentAccount   = "system:serviceaccount:sartor-agent:sartor-agent"
	uidOfCluster   = "cluster-1"
)

// fast lets a change end within seconds.
var fast = timing{
	first: time.Second, firstMost: time.Minute, batch: time.Second, watch: 2 * time.Second, deferred: time.Second,
	blocked: 5 * time.Second, unready: 2 * time.Second, starting: 4 * time.Second, stuck: time.Hour, missing: 2 * time.Second, healthy: 0, keep: time.Hour,
	busy: 50 * time.Millisecond, idle: 100 * time.Millisecond, check: 300 * time.Millisecond,
}

// world is a real API server, in which a test does the work of the controllers and of the
// kubelet.
type world struct {
	t     *testing.T
	admin client.Client
	cfg   *rest.Config
	// deaf stops the kubelet.
	deaf atomic.Bool
	logs lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) add(prefix, args string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.b.WriteString(prefix + args + "\n")
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newWorld(t *testing.T, files ...string) *world {
	t.Helper()
	cfg, admin := apiServer(t)
	w := &world{t: t, admin: admin, cfg: cfg}
	namespaceNamed(t, admin, "shop")
	for _, file := range append([]string{"namespace.yaml", "rbac.yaml", "apply_policy.yaml", "apply_role.yaml"}, files...) {
		w.apply(file)
	}
	w.node("100")
	go w.kubelet(t.Context())
	return w
}

// node creates or changes the only node.
func (w *world) node(cpu string) {
	w.t.Helper()
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}}
	require.NoError(w.t, client.IgnoreAlreadyExists(w.admin.Create(w.t.Context(), n)))
	require.NoError(w.t, w.admin.Get(w.t.Context(), client.ObjectKeyFromObject(n), n))
	n.Status.Allocatable = resourcesOf(cpu + "//400Gi/").Requests
	n.Status.Capacity = n.Status.Allocatable
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	require.NoError(w.t, w.admin.Status().Update(w.t.Context(), n))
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
		require.NoError(w.t, w.admin.Create(w.t.Context(), u))
	}
}

// client returns one with the permissions of the agent and no others.
func (w *world) client() client.WithWatch {
	w.t.Helper()
	cfg := rest.CopyConfig(w.cfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: agentAccount, Groups: []string{"system:authenticated", "system:serviceaccounts"}}
	cfg.QPS = -1
	c, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(w.t, err)
	return c
}

func (w *world) applier(c client.Client, namespaces ...string) *Applier {
	if len(namespaces) == 0 {
		namespaces = []string{"shop"}
	}
	floor, _ := podvalues.ParseResources("cpu=10m,memory=32Mi")
	ceiling, _ := podvalues.ParseResources("cpu=4,memory=8Gi")
	a := New(Options{
		Client: c, ClusterUID: uidOfCluster, KubernetesVersion: "v1.37.0", Namespaces: namespaces,
		Limits: podvalues.Limits{MaxDecreasePercent: 50, Floor: floor, Ceiling: ceiling}, Log: funcr.New(w.logs.add, funcr.Options{}),
	})
	a.timing = fast
	return a
}

// run starts an agent. The function that it returns stops it, as in a crash.
func (w *world) run(a *Applier) (stop func()) {
	ctx, cancel := context.WithCancel(w.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.Start(ctx)
	}()
	stop = func() { cancel(); <-done }
	w.t.Cleanup(stop)
	assert.Eventually(w.t, func() bool { return a.problem("shop") == nil }, 10*time.Second, 20*time.Millisecond)
	return stop
}

// kubelet makes pods ready, and gives them what they ask for.
func (w *world) kubelet(ctx context.Context) {
	for ; ctx.Err() == nil; time.Sleep(30 * time.Millisecond) {
		var pods corev1.PodList
		if w.deaf.Load() || w.admin.List(ctx, &pods) != nil {
			continue
		}
		for i := range pods.Items {
			p := &pods.Items[i]
			before := p.DeepCopy()
			p.Status.Phase, p.Status.ObservedGeneration = corev1.PodRunning, p.Generation
			if p.Status.ContainerStatuses == nil {
				for _, c := range p.Spec.Containers {
					p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{Name: c.Name})
				}
				setCondition(p, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()})
			}
			for j := range p.Status.ContainerStatuses {
				r := p.Spec.Containers[j].Resources
				p.Status.ContainerStatuses[j].Resources, p.Status.ContainerStatuses[j].AllocatedResources = &r, r.Requests
			}
			_ = w.admin.Status().Patch(ctx, p, client.MergeFrom(before))
		}
	}
}

const before = "200m//256Mi/256Mi"

// deploy creates a Deployment with its pods.
func (w *world) deploy(namespace, name string, replicas int32, v string) *appsv1.Deployment {
	w.t.Helper()
	labels := map[string]string{"app": name}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: podOf(namespace, "Deployment", name, "app="+v).Spec},
		},
	}
	require.NoError(w.t, w.admin.Create(w.t.Context(), d))
	w.observe(d)
	for range replicas {
		w.pod(d)
	}
	w.settled()
	return d
}

// observe is the controller of Deployments. All pods have the newest version.
func (w *world) observe(d *appsv1.Deployment) {
	w.t.Helper()
	n := ptr.Deref(d.Spec.Replicas, 1)
	d.Status.ObservedGeneration, d.Status.Replicas, d.Status.UpdatedReplicas = d.Generation, n, n
	require.NoError(w.t, w.admin.Status().Update(w.t.Context(), d))
}

func (w *world) newPod(d *appsv1.Deployment) *corev1.Pod {
	const hash = "5d4f8c7b9"
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: d.Namespace, GenerateName: d.Name + "-" + hash + "-", Labels: map[string]string{"app": d.Name, "pod-template-hash": hash},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: d.Name + "-" + hash, UID: "rs-" + d.UID, Controller: ptr.To(true)}},
		},
		Spec: *func() *corev1.PodSpec { s := d.Spec.Template.Spec.DeepCopy(); s.NodeName = "n"; return s }(),
	}
}

func (w *world) pod(d *appsv1.Deployment) *corev1.Pod {
	w.t.Helper()
	p := w.newPod(d)
	require.NoError(w.t, w.admin.Create(w.t.Context(), p))
	return p
}

// settled waits for the kubelet.
func (w *world) settled() {
	w.t.Helper()
	require.Eventually(w.t, func() bool {
		var pods corev1.PodList
		return w.admin.List(w.t.Context(), &pods) == nil && !slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool { return !ready(&p) })
	}, 10*time.Second, 20*time.Millisecond)
}

func (w *world) pods(namespace, name string) []corev1.Pod {
	w.t.Helper()
	var pods corev1.PodList
	require.NoError(w.t, w.admin.List(w.t.Context(), &pods, client.InNamespace(namespace), client.MatchingLabels{"app": name}))
	return pods.Items
}

func (w *world) values(name string) []string {
	w.t.Helper()
	pods := w.pods("shop", name)
	out := make([]string, 0, len(pods))
	for _, p := range pods {
		out = append(out, brief(valuesOf(p.Spec.Containers[0].Resources)))
	}
	return out
}

func (w *world) record(namespace string) *autoscalingv1alpha1.AppliedResources {
	w.t.Helper()
	r := &autoscalingv1alpha1.AppliedResources{}
	require.NoError(w.t, client.IgnoreNotFound(w.admin.Get(w.t.Context(), client.ObjectKey{Namespace: namespace, Name: "applied"}, r)))
	return r
}

func (w *world) entry(name string) autoscalingv1alpha1.AppliedWorkload {
	return w.record("shop").Workloads["Deployment/"+name]
}

func (w *world) until(name string, phase autoscalingv1alpha1.AppliedPhase) {
	w.t.Helper()
	if !assert.Eventually(w.t, func() bool { return w.entry(name).Phase == phase }, 30*time.Second, 20*time.Millisecond, phase) {
		w.t.Fatalf("%+v\n%s", w.entry(name), &w.logs)
	}
}

func (w *world) patch(o client.Object, patch string) {
	w.t.Helper()
	require.NoError(w.t, w.admin.Patch(w.t.Context(), o, client.RawPatch(types.MergePatchType, []byte(patch))))
}

func theRecord() *autoscalingv1alpha1.AppliedResources {
	return &autoscalingv1alpha1.AppliedResources{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "applied"}}
}

// stop is the command in the documentation.
func (w *world) stop() { w.t.Helper(); w.patch(theRecord(), `{"stopped":true,"stoppedBy":null}`) }

func (w *world) kill(p *corev1.Pod) {
	w.t.Helper()
	require.NoError(w.t, client.IgnoreNotFound(w.admin.Delete(w.t.Context(), p, client.GracePeriodSeconds(0))))
}

// restart is what the kubelet reports about a container that ended.
func (w *world) restart(p *corev1.Pod, reason string) {
	w.t.Helper()
	require.NoError(w.t, w.admin.Get(w.t.Context(), client.ObjectKeyFromObject(p), p))
	old := p.DeepCopy()
	p.Status.ContainerStatuses[0].RestartCount++
	p.Status.ContainerStatuses[0].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: reason, FinishedAt: metav1.NewTime(time.Now().Add(time.Second))}
	require.NoError(w.t, w.admin.Status().Patch(w.t.Context(), p, client.MergeFrom(old)))
}

func message(v string) *agentv1.ResourceValues {
	p := strings.Split(v, "/")
	return &agentv1.ResourceValues{CpuRequest: p[0], CpuLimit: p[1], MemoryRequest: p[2], MemoryLimit: p[3]}
}

// change is the message of a server for a Deployment.
func change(d *appsv1.Deployment, revision int64, from, to string) *agentv1.ApplyChange {
	return &agentv1.ApplyChange{
		Id: 1, ClusterUid: uidOfCluster, Change: fmt.Sprint("c", revision), Revision: revision,
		Workload:   &agentv1.WorkloadRef{Kind: "Deployment", Namespace: d.Namespace, Name: d.Name, Uid: string(d.UID)},
		Containers: []*agentv1.ContainerChange{{Name: "app", Template: message(brief(valuesOf(d.Spec.Template.Spec.Containers[0].Resources))), From: message(from), To: message(to)}},
		SentAt:     timestamppb.Now(), StartBefore: timestamppb.New(time.Now().Add(time.Hour)),
	}
}

func undoOf(d *appsv1.Deployment, id string) *agentv1.UndoChange {
	return &agentv1.UndoChange{ClusterUid: uidOfCluster, Change: id, Workload: &agentv1.WorkloadRef{Kind: "Deployment", Namespace: d.Namespace, Name: d.Name, Uid: string(d.UID)}}
}

func brake(b agentv1.Brake, id string) *agentv1.SetBrake {
	return &agentv1.SetBrake{ClusterUid: uidOfCluster, Brake: b, BrakeId: id}
}

func TestApplier(t *testing.T) {
	w := newWorld(t)
	a := w.applier(w.client())
	w.run(a)
	const after = "120m//160Mi/160Mi"
	d := w.deploy("shop", "cart", 5, before)
	require.NoError(t, a.Apply(t.Context(), change(d, 1, before, after)))
	require.NoError(t, a.Apply(t.Context(), change(d, 1, before, after)), "the same again")
	w.until("cart", waiting)
	assert.Equal(t, slices.Repeat([]string{"120m//256Mi/256Mi"}, 5), w.values("cart"))
	for _, p := range w.pods("shop", "cart") {
		w.kill(&p)
		n := w.pod(d)
		assert.Equal(t, after, brief(valuesOf(n.Spec.Containers[0].Resources)))
		assert.Equal(t, "c1", n.Annotations[AnnotationChange])
	}
	w.until("cart", done)
	e := w.entry("cart")
	assert.EqualValues(t, 5, e.Live)
	assert.EqualValues(t, 5, e.Wanted)
	assert.NotNil(t, e.RolledOutAt)

	// The workload itself never changed.
	now := &appsv1.Deployment{}
	require.NoError(t, w.admin.Get(t.Context(), client.ObjectKeyFromObject(d), now))
	assert.Equal(t, d.Generation, now.Generation)
	assert.Equal(t, d.Spec, now.Spec)

	// It runs out of memory much later. Everything it needs comes back at once.
	ps := w.pods("shop", "cart")
	began := time.Now()
	w.restart(&ps[0], "OOMKilled")
	w.until("cart", undoneP)
	assert.Equal(t, slices.Repeat([]string{before}, 5), w.values("cart"))
	assert.Equal(t, before, brief(valuesOf(w.pod(d).Spec.Containers[0].Resources)))
	t.Logf("given back after %s", time.Since(began).Round(time.Millisecond))
	assert.Len(t, w.record("shop").UndoneAt, 1)
}

// What a server that somebody else controls could send. None of it may do anything.
func TestApplier_ForgedMessages(t *testing.T) {
	w := newWorld(t)
	namespaceNamed(t, w.admin, "other")
	a := w.applier(w.client())
	w.run(a)
	d := w.deploy("shop", "cart", 1, before)
	other := w.deploy("other", "cart", 1, before)
	long := strings.Repeat("x", 100_000)
	for name, tt := range map[string]struct {
		forge func(m *agentv1.ApplyChange)
		want  string
	}{
		"other cluster":    {func(m *agentv1.ApplyChange) { m.ClusterUid = "cluster-2" }, "another cluster"},
		"no cluster":       {func(m *agentv1.ApplyChange) { m.ClusterUid = "" }, "another cluster"},
		"other namespace":  {func(m *agentv1.ApplyChange) { m.Workload.Namespace, m.Workload.Uid = "other", string(other.UID) }, "doesn't change pods in the namespace"},
		"kube-system":      {func(m *agentv1.ApplyChange) { m.Workload.Namespace = "kube-system" }, "doesn't change pods in the namespace"},
		"own namespace":    {func(m *agentv1.ApplyChange) { m.Workload.Namespace = agentNamespace }, "doesn't change pods in the namespace"},
		"no workload":      {func(m *agentv1.ApplyChange) { m.Workload = nil }, "doesn't change pods in the namespace"},
		"kind":             {func(m *agentv1.ApplyChange) { m.Workload.Kind = "Job" }, "kind"},
		"long kind":        {func(m *agentv1.ApplyChange) { m.Workload.Kind = long }, "kind"},
		"name":             {func(m *agentv1.ApplyChange) { m.Workload.Name = "../cart" }, "name"},
		"long name":        {func(m *agentv1.ApplyChange) { m.Workload.Name = strings.Repeat("a", 250) }, "name"},
		"unknown workload": {func(m *agentv1.ApplyChange) { m.Workload.Name = "none" }, "doesn't exist"},
		"old uid":          {func(m *agentv1.ApplyChange) { m.Workload.Uid = "1" }, "doesn't exist"},
		"no uid":           {func(m *agentv1.ApplyChange) { m.Workload.Uid = "" }, "uid"},
		"change id":        {func(m *agentv1.ApplyChange) { m.Change = "a\nb" }, "valid id"},
		"no change id":     {func(m *agentv1.ApplyChange) { m.Change = "" }, "valid id"},
		"revision":         {func(m *agentv1.ApplyChange) { m.Revision = 0 }, "revision"},
		"no containers":    {func(m *agentv1.ApplyChange) { m.Containers = nil }, "containers"},
		"10000 containers": {func(m *agentv1.ApplyChange) { m.Containers = slices.Repeat(m.Containers, 10_000) }, "containers"},
		"twice":            {func(m *agentv1.ApplyChange) { m.Containers = slices.Repeat(m.Containers, 2) }, "twice"},
		"other container":  {func(m *agentv1.ApplyChange) { m.Containers[0].Name = "init" }, "no container"},
		"old template":     {func(m *agentv1.ApplyChange) { m.Containers[0].Template = message("1//256Mi/256Mi") }, "other values now"},
		"1m cpu":           {func(m *agentv1.ApplyChange) { m.Containers[0].To.CpuRequest = "1m" }, "the least this agent gives"},
		"60% less":         {func(m *agentv1.ApplyChange) { m.Containers[0].To.CpuRequest = "80m" }, "more than 50% below"},
		"negative":         {func(m *agentv1.ApplyChange) { m.Containers[0].To.CpuRequest = "-1" }, "more than zero"},
		"zero":             {func(m *agentv1.ApplyChange) { m.Containers[0].To.CpuRequest = "0" }, "more than zero"},
		"huge":             {func(m *agentv1.ApplyChange) { m.Containers[0].To.CpuRequest = "1000" }, "the most this agent gives"},
		"larger than any":  {func(m *agentv1.ApplyChange) { m.Containers[0].To.CpuRequest = "9E" }, "too large"},
		"no quantity":      {func(m *agentv1.ApplyChange) { m.Containers[0].To.CpuRequest = "a lot" }, "no quantity"},
		"long quantity":    {func(m *agentv1.ApplyChange) { m.Containers[0].To.CpuRequest = strings.Repeat("0", 100_000) + "1" }, "no quantity"},
		"new cpu limit":    {func(m *agentv1.ApplyChange) { m.Containers[0].To.CpuLimit = "200m" }, "has no cpu limit now"},
		"no limit":         {func(m *agentv1.ApplyChange) { m.Containers[0].To.MemoryLimit = "" }, "doesn't name: memory limit"},
		"above limit":      {func(m *agentv1.ApplyChange) { m.Containers[0].To.MemoryRequest = "300Mi" }, "above the limit"},
		"old message":      {func(m *agentv1.ApplyChange) { m.SentAt = timestamppb.New(time.Now().Add(-6 * time.Minute)) }, "too old"},
		"from the future":  {func(m *agentv1.ApplyChange) { m.SentAt = timestamppb.New(time.Now().Add(6 * time.Minute)) }, "too old"},
		"no time":          {func(m *agentv1.ApplyChange) { m.SentAt = nil }, "valid times"},
		"approval over":    {func(m *agentv1.ApplyChange) { m.StartBefore = timestamppb.New(time.Now().Add(-time.Second)) }, "is over"},
		"approval forever": {func(m *agentv1.ApplyChange) { m.StartBefore = timestamppb.New(time.Now().Add(48 * time.Hour)) }, "within 24h"},
	} {
		t.Run(name, func(t *testing.T) {
			m := proto.CloneOf(change(d, 1, before, "150m//256Mi/256Mi"))
			tt.forge(m)
			err := a.Apply(t.Context(), m)
			require.ErrorContains(t, err, tt.want)
			assert.True(t, Refused(err), "nothing was done, and asking again doesn't help")
			assert.Less(t, len(err.Error()), 2000, "the message must not come back as it was")
		})
	}
	assert.Error(t, a.Apply(t.Context(), nil))
	assert.Error(t, a.Undo(t.Context(), nil))
	assert.Error(t, a.Brake(t.Context(), nil))
	assert.ErrorContains(t, a.Undo(t.Context(), undoOf(d, "c1")), "no such change")
	assert.ErrorContains(t, a.Undo(t.Context(), undoOf(other, "c1")), "doesn't change pods")
	assert.ErrorContains(t, a.Brake(t.Context(), &agentv1.SetBrake{ClusterUid: "2", Brake: agentv1.Brake_BRAKE_STOP, BrakeId: "b"}), "another cluster")
	assert.ErrorContains(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_STOP, "")), "valid id")
	assert.ErrorContains(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_STOP, "agent")), "valid id")
	assert.ErrorContains(t, a.Brake(t.Context(), brake(9, "b")), "what to do")
	assert.Empty(t, w.record("shop").Workloads)
	assert.Empty(t, w.record("other").Name)
	assert.Equal(t, []string{before}, w.values("cart"))
}

func TestApplier_Revisions(t *testing.T) {
	w := newWorld(t)
	a := w.applier(w.client())
	w.run(a)
	d := w.deploy("shop", "cart", 1, before)
	require.NoError(t, a.Apply(t.Context(), change(d, 5, before, "150m//256Mi/256Mi")))
	other := change(d, 5, before, "140m//256Mi/256Mi")
	assert.ErrorContains(t, a.Apply(t.Context(), other), "with other values")
	other.Change = "c9"
	assert.ErrorContains(t, a.Apply(t.Context(), other), "revision 5 already")
	assert.ErrorContains(t, a.Apply(t.Context(), change(d, 4, before, "140m//256Mi/256Mi")), "revision 5 already")
	assert.ErrorContains(t, a.Apply(t.Context(), change(d, 6, before, "140m//256Mi/256Mi")), "isn't finished")
	w.until("cart", done)
	assert.Equal(t, []string{"150m//256Mi/256Mi"}, w.values("cart"))
	require.NoError(t, a.Apply(t.Context(), change(d, 5, before, "150m//256Mi/256Mi")), "again, long after")
	require.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_STOP, "b1")))
	late := change(d, 5, before, "150m//256Mi/256Mi")
	late.StartBefore = timestamppb.New(time.Now().Add(-time.Minute))
	assert.NoError(t, a.Apply(t.Context(), late), "the server has to know that the agent has the change, although it wouldn't take it now")
	assert.ErrorContains(t, a.Apply(t.Context(), change(d, 6, before, "150m//256Mi/256Mi")), "stopped")
	require.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_NONE, "b2")))
	w.until("cart", done)
	assert.Equal(t, done, w.entry("cart").Phase)

	assert.NoError(t, a.Apply(t.Context(), change(d, 6, "150m//256Mi/256Mi", "100m//256Mi/256Mi")))
	require.Eventually(t, func() bool { e := w.entry("cart"); return e.Change == "c6" && e.Phase == done }, 30*time.Second, 50*time.Millisecond)
	assert.Equal(t, []string{"100m//256Mi/256Mi"}, w.values("cart"))
	assert.NoError(t, a.Undo(t.Context(), undoOf(d, "c6")))
	w.until("cart", undoneP)
	assert.Equal(t, []string{before}, w.values("cart"))
	assert.False(t, w.entry("cart").Active)
	assert.ErrorContains(t, a.Undo(t.Context(), undoOf(d, "c5")), "no such change")
}

// Many changes at once: only one is made at a time, and all of them are made.
func TestApplier_Many(t *testing.T) {
	w := newWorld(t)
	a := w.applier(w.client())
	w.run(a)
	const n = 6
	for i := range n {
		d := w.deploy("shop", fmt.Sprint("a", i), 2, before)
		require.NoError(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")))
	}
	assert.Eventually(t, func() bool {
		busy, ended := 0, 0
		for _, e := range w.record("shop").Workloads {
			if working(e.Phase) {
				busy++
			}
			if e.Phase == done {
				ended++
			}
		}
		assert.LessOrEqual(t, busy, maxWorkingPerNamespace)
		return ended == n
	}, 60*time.Second, 30*time.Millisecond)
	many := &autoscalingv1alpha1.AppliedResources{Workloads: map[string]autoscalingv1alpha1.AppliedWorkload{}}
	for i := range maxWorkloads {
		many.Workloads[fmt.Sprint("Deployment/b", i)] = entryOf("c", nil)
	}
	r := w.record("shop")
	r.Workloads = many.Workloads
	require.NoError(t, w.admin.Update(t.Context(), r))
	d := w.deploy("shop", "z", 1, before)
	// Those that don't exist are superseded, which doesn't make room at once.
	assert.ErrorContains(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")), "already has 200")
}

// The agent can do what is written in config/agent, and nothing else.
func TestPermissions(t *testing.T) {
	w := newWorld(t)
	namespaceNamed(t, w.admin, "other")
	c := w.client()
	may := func(namespace string) map[string][]string {
		review := &authorizationv1.SelfSubjectRulesReview{Spec: authorizationv1.SelfSubjectRulesReviewSpec{Namespace: namespace}}
		require.NoError(t, c.Create(t.Context(), review))
		require.False(t, review.Status.Incomplete)
		out := map[string][]string{}
		for _, r := range review.Status.ResourceRules {
			for _, resource := range r.Resources {
				out[resource] = append(out[resource], r.Verbs...)
			}
		}
		return out
	}
	writes := func(rules map[string][]string) map[string][]string {
		out := map[string][]string{}
		for resource, verbs := range rules {
			for _, v := range verbs {
				if !slices.Contains([]string{"get", "list", "watch"}, v) && !strings.HasPrefix(resource, "selfsubject") {
					out[resource] = append(out[resource], v)
				}
			}
			assert.NotContains(t, []string{"*", "secrets", "configmaps"}, resource)
		}
		return out
	}
	everywhere := map[string][]string{"tailorings/status": {"patch"}, "tokenreviews": {"create"}, "subjectaccessreviews": {"create"}}
	assert.Equal(t, everywhere, writes(may("other")))
	assert.NotContains(t, may("other"), "pods")
	in := writes(may("shop"))
	slices.Sort(in["appliedresources"])
	everywhere["pods/resize"], everywhere["appliedresources"] = []string{"patch"}, []string{"create", "update"}
	assert.Equal(t, everywhere, in)

	t.Run("try it", func(t *testing.T) {
		d := w.deploy("shop", "cart", 1, before)
		o := w.deploy("other", "cart", 1, before)
		p := w.pods("shop", "cart")[0]
		merge := func(s string) client.Patch { return client.RawPatch(types.StrategicMergePatchType, []byte(s)) }
		const cpu = `{"spec":{"containers":[{"name":"app","resources":{"requests":{"cpu":"150m"}}}]}}`
		record := theRecord()
		require.NoError(t, c.Create(t.Context(), record))
		for name, err := range map[string]error{
			"patch workload":    c.Patch(t.Context(), d.DeepCopy(), merge(`{"spec":{"replicas":0}}`)),
			"update workload":   c.Update(t.Context(), d.DeepCopy()),
			"delete workload":   c.Delete(t.Context(), d.DeepCopy()),
			"scale workload":    c.SubResource("scale").Patch(t.Context(), d.DeepCopy(), merge(`{"spec":{"replicas":0}}`)),
			"patch pod":         c.Patch(t.Context(), p.DeepCopy(), merge(`{"metadata":{"labels":{"a":"b"}}}`)),
			"delete pod":        c.Delete(t.Context(), p.DeepCopy()),
			"create pod":        c.Create(t.Context(), w.newPod(d)),
			"evict pod":         c.SubResource("eviction").Create(t.Context(), p.DeepCopy(), &corev1.Pod{}),
			"pod status":        c.Status().Patch(t.Context(), p.DeepCopy(), merge(`{"status":{"phase":"Failed"}}`)),
			"other pod":         c.SubResource("resize").Patch(t.Context(), w.pods("other", "cart")[0].DeepCopy(), merge(cpu)),
			"other record":      c.Create(t.Context(), &autoscalingv1alpha1.AppliedResources{ObjectMeta: metav1.ObjectMeta{Namespace: o.Namespace, Name: "applied"}}),
			"delete the record": c.Delete(t.Context(), record.DeepCopy()),
			"read secrets":      c.List(t.Context(), &corev1.SecretList{}, client.InNamespace("shop")),
		} {
			assert.True(t, apierrors.IsForbidden(err), "%s: %v", name, err)
		}
		policy, err := Policy()
		require.NoError(t, err)
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(policy), policy))
		assert.True(t, apierrors.IsForbidden(c.Update(t.Context(), policy)))
		assert.True(t, apierrors.IsForbidden(c.Delete(t.Context(), Binding(nil))))

		// Through the one door that is open only cpu and memory fit.
		require.NoError(t, c.SubResource("resize").Patch(t.Context(), p.DeepCopy(), merge(cpu)))
		for name, patch := range map[string]string{
			"image":     `{"spec":{"containers":[{"name":"app","image":"other"}]}}`,
			"command":   `{"spec":{"containers":[{"name":"app","command":["sh"]}]}}`,
			"env":       `{"spec":{"containers":[{"name":"app","env":[{"name":"A","value":"b"}]}]}}`,
			"container": `{"spec":{"containers":[{"name":"new","image":"other"}]}}`,
			"volume":    `{"spec":{"volumes":[{"name":"v","hostPath":{"path":"/"}}]}}`,
			"policy":    `{"spec":{"containers":[{"name":"app","resizePolicy":[{"resourceName":"cpu","restartPolicy":"RestartContainer"}]}]}}`,
			"gpu":       `{"spec":{"containers":[{"name":"app","resources":{"limits":{"example.com/gpu":"1"}}}]}}`,
			"storage":   `{"spec":{"containers":[{"name":"app","resources":{"requests":{"ephemeral-storage":"1Gi"}}}]}}`,
			"account":   `{"spec":{"serviceAccountName":"admin"}}`,
			"labels":    `{"metadata":{"labels":{"a":"b"},"annotations":{"a":"b"}}}`,
			"owner":     `{"metadata":{"ownerReferences":null}}`,
			"status":    `{"status":{"phase":"Failed"}}`,
		} {
			_ = c.SubResource("resize").Patch(t.Context(), p.DeepCopy(), merge(patch))
			now := &corev1.Pod{}
			require.NoError(t, w.admin.Get(t.Context(), client.ObjectKeyFromObject(&p), now))
			want := p.Spec.DeepCopy()
			want.Containers[0].Resources.Requests[corev1.ResourceCPU] = *quantityOf("150m")
			assert.Equal(t, want, &now.Spec, name)
			assert.Equal(t, p.Labels, now.Labels, name)
			assert.Equal(t, p.Annotations, now.Annotations, name)
			assert.Equal(t, p.OwnerReferences, now.OwnerReferences, name)
			assert.Equal(t, corev1.PodRunning, now.Status.Phase, name)
		}
	})
	t.Run("others", func(t *testing.T) {
		// Whoever may edit everything else in the namespace can't approve values.
		for _, role := range []string{"edit", "view", "admin"} {
			require.NoError(t, w.admin.Create(t.Context(), &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: role}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
				Subjects: []rbacv1.Subject{{Kind: "User", Name: role}},
			}))
			for _, verb := range []string{"create", "update", "patch", "delete", "deletecollection"} {
				review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: role, ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace: "shop", Verb: verb, Group: autoscalingv1alpha1.GroupVersion.Group, Resource: "appliedresources", Name: "applied",
				}}}
				require.NoError(t, w.admin.Create(t.Context(), review))
				assert.False(t, review.Status.Allowed, "%s can %s", role, verb)
			}
		}
	})
}

// crash is a client whose nth write goes wrong, before or after Kubernetes has it.
func crash(c client.WithWatch, nth int64, after bool, stop func()) (client.Client, *atomic.Int64) {
	var writes atomic.Int64
	do := func(write func() error) error {
		n := writes.Add(1)
		if n < nth {
			return write()
		}
		if n == nth && after {
			_ = write()
		}
		stop()
		return errors.New("the agent was killed")
	}
	return interceptor.NewClient(c, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			return do(func() error { return c.Update(ctx, o, opts...) })
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			return do(func() error { return c.SubResource(sub).Patch(ctx, o, p, opts...) })
		},
	}), &writes
}

// resizes counts how often a pod was changed.
func resizes(p *corev1.Pod) int64 { return p.Generation - 1 }

// The agent is killed before and after each write it makes. The next one goes on, and
// changes no pod twice.
func TestApplier_Crash(t *testing.T) {
	w := newWorld(t)
	short := fast
	short.first, short.batch, short.watch, short.idle = 100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond, 0
	for _, after := range []bool{false, true} {
		for nth := int64(1); ; nth++ {
			name := fmt.Sprintf("n%d-%t", nth, after)
			d := w.deploy("shop", name, 3, before)
			ctx, cancel := context.WithCancel(t.Context())
			c, writes := crash(w.client(), nth, after, cancel)
			a := w.applier(c)
			a.timing = short
			a.check(t.Context())
			_ = a.Apply(ctx, change(d, 1, before, "150m//256Mi/256Mi"))
			for ctx.Err() == nil && !final(w.entry(name).Phase) {
				a.tick(ctx)
				time.Sleep(20 * time.Millisecond)
			}
			cancel()
			n := writes.Load()

			b := w.applier(w.client())
			b.timing = short
			b.check(t.Context())
			require.NoError(t, b.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")), "the server sends it again")
			require.Eventually(t, func() bool { b.tick(t.Context()); return w.entry(name).Phase == done }, 30*time.Second, 20*time.Millisecond, name)
			for _, p := range w.pods("shop", name) {
				assert.Equal(t, "150m//256Mi/256Mi", brief(valuesOf(p.Spec.Containers[0].Resources)))
				assert.EqualValues(t, 1, resizes(&p), "%s: a pod was changed more than once", name)
				w.kill(&p)
			}
			if n < nth {
				t.Logf("%d writes", n)
				require.Greater(t, n, int64(5))
				break
			}
		}
	}
}

// Two agents that both think they are the only one.
func TestApplier_TwoAtOnce(t *testing.T) {
	w := newWorld(t)
	a, b := w.applier(w.client()), w.applier(w.client())
	w.run(a)
	w.run(b)
	d := w.deploy("shop", "cart", 8, before)
	require.NoError(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")))
	w.until("cart", done)
	for _, p := range w.pods("shop", "cart") {
		assert.EqualValues(t, 1, resizes(&p))
	}
	require.NoError(t, b.Undo(t.Context(), undoOf(d, "c1")))
	w.until("cart", undoneP)
	assert.Equal(t, slices.Repeat([]string{before}, 8), w.values("cart"))
}

func TestApplier_Stop(t *testing.T) {
	w := newWorld(t)
	a := w.applier(w.client())
	stop := w.run(a)
	d := w.deploy("shop", "cart", 12, before)
	require.NoError(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")))
	w.until("cart", batches)

	// With kubectl, while the agent is in the middle.
	w.stop()
	changed := func() (n int) {
		for _, v := range w.values("cart") {
			if v != before {
				n++
			}
		}
		return n
	}
	time.Sleep(100 * time.Millisecond) // One write can be on its way.
	n := changed()
	require.Less(t, n, 12)
	time.Sleep(3 * time.Second)
	assert.Equal(t, n, changed())
	created(t, w.admin, w.newPod(d), []string{before}, "")

	// Nothing of this ends it.
	assert.ErrorContains(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_NONE, "b1")), "somebody has stopped")
	assert.ErrorContains(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_PAUSE, "b1")), "somebody has stopped")
	assert.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_STOP, "b1")))
	assert.ErrorContains(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_NONE, "b1")), "somebody has stopped")
	assert.ErrorContains(t, a.Apply(t.Context(), change(w.deploy("shop", "new", 1, before), 1, before, "150m//256Mi/256Mi")), "stopped")
	stop()
	a = w.applier(w.client())
	stop = w.run(a)
	time.Sleep(2 * time.Second)
	assert.True(t, w.record("shop").Stopped)
	assert.Equal(t, n, changed())
	assert.NotNil(t, w.entry("cart").HeldSince, "the time of the stop counts towards the trial")

	// While both the agent and the server are down.
	w.patch(theRecord(), `{"stopped":false,"paused":false}`)
	require.Eventually(t, func() bool { return changed() > n }, 10*time.Second, 20*time.Millisecond)
	stop()
	w.stop()
	n = changed()
	a = w.applier(w.client())
	w.run(a)
	time.Sleep(2 * time.Second)
	assert.Equal(t, n, changed())
	w.patch(theRecord(), `{"stopped":false}`)
	w.until("cart", done)
	assert.Equal(t, 12, changed())
	created(t, w.admin, w.newPod(d), []string{"150m//256Mi/256Mi"}, "c1")
	assert.Nil(t, w.entry("cart").HeldSince)
	assert.NotZero(t, w.entry("cart").HeldSeconds)

	// The server can end what it began.
	assert.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_STOP, "b2")))
	assert.Equal(t, "b2", w.record("shop").StoppedBy)
	created(t, w.admin, w.newPod(d), []string{before}, "")
	assert.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_NONE, "b3")))
	assert.False(t, w.record("shop").Stopped)
	created(t, w.admin, w.newPod(d), []string{"150m//256Mi/256Mi"}, "c1")

	// Somebody makes the stop of the server their own.
	assert.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_STOP, "b4")))
	w.stop()
	assert.ErrorContains(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_NONE, "b5")), "somebody has stopped")
	assert.True(t, w.record("shop").Stopped)
}

// Pressed together, twice, and in the middle.
func TestApplier_StopAndUndoTogether(t *testing.T) {
	w := newWorld(t)
	a := w.applier(w.client())
	w.run(a)
	for i, phase := range []autoscalingv1alpha1.AppliedPhase{first, batches} {
		d := w.deploy("shop", fmt.Sprint("a", i), 6, before)
		require.NoError(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")))
		w.until(d.Name, phase)
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() { assert.NoError(t, a.Undo(t.Context(), undoOf(d, "c1"))) })
			wg.Go(func() { assert.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_STOP, "b"))) })
		}
		wg.Wait()
		assert.True(t, w.record("shop").Stopped)
		assert.False(t, w.entry(d.Name).Active)
		require.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_PAUSE, "b")))
		assert.True(t, w.record("shop").Paused)
		w.until(d.Name, undoneP)
		assert.Equal(t, slices.Repeat([]string{before}, 6), w.values(d.Name))
		require.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_NONE, "b")))
	}
}

// Without the policy, new pods wouldn't get the values, so running ones don't either.
func TestApplier_PolicyIsWrong(t *testing.T) {
	w := newWorld(t)
	a := w.applier(w.client())
	w.run(a)
	d := w.deploy("shop", "cart", 1, before)
	wrong := func(reason, message string) {
		t.Helper()
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			r := &autoscalingv1alpha1.AppliedResources{}
			assert.NoError(t, w.admin.Get(context.Background(), client.ObjectKey{Namespace: "shop", Name: "applied"}, r))
			assert.True(t, slices.ContainsFunc(r.Notices, func(n autoscalingv1alpha1.AppliedNotice) bool {
				return n.Reason == reason && strings.Contains(n.Message, message)
			}), r.Notices)
		}, 10*time.Second, 50*time.Millisecond)
		assert.ErrorContains(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")), message)
	}
	binding := Binding([]string{"shop"})
	w.patch(binding, `{"spec":{"matchResources":{"namespaceSelector":{"matchExpressions":[{"key":"kubernetes.io/metadata.name","operator":"In","values":["shop","other"]}]}}}}`)
	wrong(reasonPolicyDiffers, "--apply-namespaces")
	require.NoError(t, w.admin.Delete(t.Context(), binding))
	wrong(reasonPolicyMissing, "isn't installed")
	require.NoError(t, w.admin.Create(t.Context(), Binding([]string{"shop"})))
	policy, err := Policy()
	require.NoError(t, err)
	w.patch(policy, `{"spec":{"failurePolicy":"Fail"}}`)
	wrong(reasonPolicyDiffers, "isn't the one")
	w.patch(policy, `{"spec":{"failurePolicy":"Ignore"}}`)
	require.Eventually(t, func() bool { return a.problem("shop") == nil }, 10*time.Second, 50*time.Millisecond)

	// What does harm is undone all the same.
	require.NoError(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")))
	w.until("cart", watching)
	w.patch(policy, `{"spec":{"failurePolicy":"Fail"}}`)
	require.Eventually(t, func() bool { return a.problem("shop") != nil }, 10*time.Second, 50*time.Millisecond)
	w.restart(&w.pods("shop", "cart")[0], "Error")
	w.until("cart", undoneP)
	assert.Equal(t, []string{before}, w.values("cart"))
	w.patch(policy, `{"spec":{"failurePolicy":"Ignore"}}`)
	require.Eventually(t, func() bool { return a.problem("shop") == nil }, 10*time.Second, 50*time.Millisecond)

	role := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "sartor-agent-apply"}}
	require.NoError(t, w.admin.Delete(t.Context(), role))
	require.Eventually(t, func() bool { return a.problem("shop") != nil }, 10*time.Second, 50*time.Millisecond)
	assert.ErrorContains(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")), "apply_role.yaml")
}

// The namespace was given out twice, or the agent can't see the nodes: whoever looks at
// the record has to find out why nothing gets more.
func TestApplier_Room(t *testing.T) {
	setUp := func(t *testing.T, evicts bool, cpu string, files ...string) (*world, *Applier, *appsv1.Deployment) {
		w := newWorld(t, files...)
		w.node(cpu)
		namespaceNamed(t, w.admin, "other")
		w.deploy("other", "big", 1, "1//1Gi/")
		a := w.applier(w.client())
		a.evicts = evicts
		w.run(a)
		return w, a, w.deploy("shop", "cart", 2, before)
	}
	noted := func(w *world, reason string) string {
		for _, n := range w.entry("cart").Notices {
			if n.Reason == reason && n.Count == 2 {
				assert.Len(w.t, n.Pods, 2)
				return n.Message
			}
		}
		return ""
	}
	t.Run("no permission", func(t *testing.T) {
		w, a, d := setUp(t, true, "4")
		require.Eventually(t, func() bool { return len(w.record("shop").Notices) == 1 }, 10*time.Second, 50*time.Millisecond, "it says so before there is any change")
		assert.Equal(t, reasonNodesHidden, w.record("shop").Notices[0].Reason)
		require.NoError(t, a.Apply(t.Context(), change(d, 1, before, "300m//256Mi/256Mi")))
		w.until("cart", first)
		require.Eventually(t, func() bool { return noted(w, reasonNodesHidden) != "" }, 10*time.Second, 50*time.Millisecond)
		assert.Equal(t, []string{before, before}, w.values("cart"))
		assert.False(t, w.entry("cart").Active)
		assert.Contains(t, noted(w, reasonNodesHidden), "config/agent/nodes_role.yaml")
		assert.Equal(t, before, brief(valuesOf(w.pod(d).Spec.Containers[0].Resources)), "new pods don't get untried values")

		w.apply("nodes_role.yaml")
		require.Eventually(t, func() bool { return len(w.record("shop").Notices) == 0 }, 10*time.Second, 50*time.Millisecond)
		w.until("cart", watching)
	})
	t.Run("no permission before 1.38", func(t *testing.T) {
		w, a, d := setUp(t, false, "4")
		require.NoError(t, a.Apply(t.Context(), change(d, 1, before, "300m//256Mi/256Mi")))
		w.until("cart", watching)
		assert.Contains(t, w.record("shop").Notices[0].Message, "takes the values back")
	})
	t.Run("full", func(t *testing.T) {
		w, a, d := setUp(t, true, "1450m", "nodes_role.yaml")
		require.NoError(t, a.Apply(t.Context(), change(d, 1, before, "300m//256Mi/256Mi")))
		w.until("cart", first)
		require.Eventually(t, func() bool { return noted(w, reasonNoRoom) != "" }, 10*time.Second, 50*time.Millisecond)
		assert.Equal(t, []string{before, before}, w.values("cart"))
		assert.False(t, w.entry("cart").Active)
		for _, p := range w.pods("other", "big") {
			w.kill(&p)
		}
		w.until("cart", watching)
		assert.Equal(t, []string{"300m//256Mi/256Mi", "300m//256Mi/256Mi"}, w.values("cart"))
	})
}

// Nobody has approved a value that the message doesn't name, so the agent doesn't add it.
func TestApplier_UnnamedValues(t *testing.T) {
	w := newWorld(t)
	a := w.applier(w.client())
	w.run(a)
	limit := &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "rules"},
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type: corev1.LimitTypeContainer, Default: resourcesOf("/800m//512Mi").Limits, DefaultRequest: resourcesOf("50m//64Mi/").Requests,
		}}}}
	require.NoError(t, w.admin.Create(t.Context(), limit))
	for name, c := range map[string]struct{ template, from, to, missing string }{
		"limits of a range":    {"100m//128Mi/", "100m/800m/128Mi/512Mi", "200m//256Mi/", "cpu limit, memory limit"},
		"requests of a range":  {"///", "50m/800m/64Mi/512Mi", "/800m//512Mi", "cpu request, memory request"},
		"requests from limits": {"/500m//256Mi", "500m/500m/256Mi/256Mi", "400m/500m//256Mi", "memory request"},
		"template":             {"100m/800m/128Mi/512Mi", "100m/800m/128Mi/512Mi", "200m/800m/256Mi/", "memory limit"},
	} {
		t.Run(name, func(t *testing.T) {
			d := w.deploy("shop", strings.ReplaceAll(name, " ", "-"), 1, c.template)
			m := change(d, 1, c.template, c.to)
			m.Containers[0].From = message(c.from)
			require.ErrorContains(t, a.Apply(t.Context(), m), "a value that the change doesn't name: "+c.missing)
			_, there := w.record("shop").Workloads["Deployment/"+d.Name]
			assert.False(t, there)
		})
	}

	d := w.deploy("shop", "all", 2, "100m//128Mi/")
	const all = "200m/800m/256Mi/512Mi"
	m := change(d, 1, "100m//128Mi/", all)
	m.Containers[0].From = message("100m/800m/128Mi/512Mi")
	require.NoError(t, a.Apply(t.Context(), m))
	w.until("all", watching)
	assert.Equal(t, []string{all, all}, w.values("all"))
}

// A rule of the cluster that doesn't accept the values, before, while and after they are
// applied.
func TestApplier_Rejected(t *testing.T) {
	w := newWorld(t)
	a := w.applier(w.client())
	w.run(a)
	limit := &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "rules"},
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{Type: corev1.LimitTypeContainer, Max: resourcesOf("///300Mi").Limits}}}}
	const after = "200m//400Mi/400Mi"

	d := w.deploy("shop", "early", 2, before)
	require.NoError(t, w.admin.Create(t.Context(), limit.DeepCopy()))
	require.NoError(t, a.Apply(t.Context(), change(d, 1, before, after)))
	w.until("early", failed)
	assert.Equal(t, reasonLimitRange, w.entry("early").Reason)
	require.NoError(t, w.admin.Delete(t.Context(), limit.DeepCopy()))

	d = w.deploy("shop", "middle", 8, before)
	require.NoError(t, a.Apply(t.Context(), change(d, 1, before, after)))
	w.until("middle", batches)
	require.NoError(t, w.admin.Create(t.Context(), limit.DeepCopy()))
	w.until("middle", undoneP)
	e := w.entry("middle")
	assert.Equal(t, reasonLimitRange, e.Reason)
	assert.False(t, e.Active)
	require.NoError(t, w.admin.Create(t.Context(), w.newPod(d)))
	require.NoError(t, w.admin.Delete(t.Context(), limit.DeepCopy()))

	// Of any other rule only the workload says that a new pod can't start.
	d = w.deploy("shop", "late", 2, before)
	require.NoError(t, a.Apply(t.Context(), change(d, 1, before, after)))
	w.until("late", done)
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Message: "more than the rule allows", LastTransitionTime: metav1.Now()}}
	require.NoError(t, w.admin.Status().Update(t.Context(), d))
	w.until("late", undoneP)
	e = w.entry("late")
	assert.Equal(t, reasonRejected, e.Reason)
	assert.Contains(t, e.Message, "more than the rule allows")
	assert.False(t, e.Active)
}

// Why a StatefulSet lacks a pod is only in the events. When others are the reason, the values stay.
func TestApplier_RejectedStatefulSet(t *testing.T) {
	const quota = `create Pod cart-1 in StatefulSet cart failed error: pods "cart-1" is forbidden: exceeded quota: all`
	const rule = `create Pod cart-1 in StatefulSet cart failed error: pods "cart-1" is forbidden: minimum cpu usage per Container is 150m`
	type event struct {
		ago     time.Duration
		reason  string
		message string
		other   bool
	}
	for name, tt := range map[string]struct {
		to     string
		events []event
		hidden bool
		undone string
	}{
		"a full quota":              {to: "120m//256Mi/256Mi", events: []event{{reason: "FailedCreate", message: quota}}},
		"a full quota and more":     {to: "300m//256Mi/256Mi", events: []event{{reason: "FailedCreate", message: quota}}, undone: "exceeded quota"},
		"a rule":                    {to: "120m//256Mi/256Mi", events: []event{{reason: "FailedCreate", message: rule}}, undone: "minimum cpu"},
		"first a quota, now a rule": {to: "120m//256Mi/256Mi", events: []event{{reason: "FailedCreate", message: rule}, {ago: time.Minute, reason: "FailedCreate", message: quota}}, undone: "minimum cpu"},
		"first a rule, now a quota": {to: "120m//256Mi/256Mi", events: []event{{ago: time.Minute, reason: "FailedCreate", message: rule}, {reason: "FailedCreate", message: quota}}},
		"others have a rule":        {to: "120m//256Mi/256Mi", events: []event{{reason: "FailedCreate", message: rule, other: true}, {reason: "FailedDelete", message: rule}}},
		"nothing known":             {to: "120m//256Mi/256Mi"},
		"nothing known and more":    {to: "300m//256Mi/256Mi", undone: "doesn't create new ones"},
		"events can't be read":      {to: "120m//256Mi/256Mi", events: []event{{reason: "FailedCreate", message: quota}}, hidden: true, undone: "can't find out why"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			c := w.client()
			if tt.hidden {
				c = interceptor.NewClient(c, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
					if _, ok := l.(*corev1.EventList); ok {
						return apierrors.NewForbidden(schema.GroupResource{Resource: "events"}, "", nil)
					}
					return c.List(ctx, l, opts...)
				}})
			}
			a := w.applier(c)
			w.run(a)

			p := podOf("shop", kindStatefulSet, "cart", "app="+before)
			o := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "cart"}, Spec: appsv1.StatefulSetSpec{
				Replicas: new(int32(2)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "cart"}},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "cart"}}, Spec: p.Spec},
			}}
			require.NoError(t, w.admin.Create(t.Context(), o))
			have := func(n int32) {
				o.Status = appsv1.StatefulSetStatus{ObservedGeneration: o.Generation, Replicas: n, ReadyReplicas: n, CurrentRevision: "a", UpdateRevision: "a"}
				require.NoError(t, w.admin.Status().Update(t.Context(), o))
			}
			have(2)
			p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: kindStatefulSet, Name: "cart", UID: o.UID, Controller: new(true)}}
			p.Spec.NodeName = "n"
			second := p.DeepCopy()
			second.Name, second.Labels["statefulset.kubernetes.io/pod-name"] = "cart-1", "cart-1"
			require.NoError(t, w.admin.Create(t.Context(), p))
			require.NoError(t, w.admin.Create(t.Context(), second))
			w.settled()

			m := change(&appsv1.Deployment{ObjectMeta: o.ObjectMeta, Spec: appsv1.DeploymentSpec{Template: o.Spec.Template}}, 1, before, tt.to)
			m.Workload.Kind = kindStatefulSet
			require.NoError(t, a.Apply(t.Context(), m))
			entry := func() autoscalingv1alpha1.AppliedWorkload { return w.record("shop").Workloads["StatefulSet/cart"] }
			require.Eventually(t, func() bool { return entry().Phase == done }, 30*time.Second, 20*time.Millisecond)

			for i, e := range tt.events {
				uid := o.UID
				if e.other {
					uid = "another"
				}
				require.NoError(t, w.admin.Create(t.Context(), &corev1.Event{
					ObjectMeta:     metav1.ObjectMeta{Namespace: "shop", Name: fmt.Sprint("cart.", i)},
					InvolvedObject: corev1.ObjectReference{Kind: kindStatefulSet, Namespace: "shop", Name: "cart", UID: uid},
					Reason:         e.reason, Message: e.message, LastTimestamp: metav1.NewTime(time.Now().Add(-e.ago)),
				}))
			}
			w.kill(second)
			have(1)
			if tt.undone == "" {
				time.Sleep(a.timing.missing + 3*time.Second)
				assert.Equal(t, done, entry().Phase, entry().Message)
				assert.True(t, entry().Active)
				return
			}
			require.Eventually(t, func() bool { return entry().Phase == undoneP }, 30*time.Second, 20*time.Millisecond)
			assert.Equal(t, reasonRejected, entry().Reason)
			assert.Contains(t, entry().Message, tt.undone)
			assert.False(t, entry().Active)
		})
	}
}

// Whoever starts the agent again with stricter limits means the changes that wait too. One that
// has begun goes on, because half of the pods would have other values otherwise.
func TestApplier_StricterLimits(t *testing.T) {
	const after = "120m//256Mi/256Mi"
	w := newWorld(t)
	a := w.applier(w.client())
	stop := w.run(a)
	begun := w.deploy("shop", "begun", 8, before)
	require.NoError(t, a.Apply(t.Context(), change(begun, 1, before, after)))
	w.until("begun", batches)
	stop()
	waits := w.deploy("shop", "waits", 2, before)
	require.NoError(t, a.Apply(t.Context(), change(waits, 1, before, after)))

	b := w.applier(w.client())
	b.Limits.Floor, _ = podvalues.ParseResources("cpu=150m")
	w.run(b)
	w.until("waits", failed)
	e := w.entry("waits")
	assert.Equal(t, reasonLimits, e.Reason)
	assert.Contains(t, e.Message, "150m")
	assert.False(t, e.Active)
	assert.Equal(t, []string{before, before}, w.values("waits"))
	w.until("begun", done)
	assert.Equal(t, slices.Repeat([]string{after}, 8), w.values("begun"))
}

// A second change while the first one waits for new pods, and then a pod that runs out of
// memory with the values of the first.
func TestApplier_SecondChange(t *testing.T) {
	const one, two = "200m//160Mi/160Mi", "150m//160Mi/160Mi"
	w := newWorld(t)
	a := w.applier(w.client())
	stop := w.run(a)
	d := w.deploy("shop", "cart", 3, before)
	require.NoError(t, a.Apply(t.Context(), change(d, 1, before, one)))
	w.until("cart", waiting)
	require.NoError(t, a.Apply(t.Context(), change(d, 2, one, two)))
	require.Eventually(t, func() bool { e := w.entry("cart"); return e.Change == "c2" && e.Phase == waiting }, 30*time.Second, 20*time.Millisecond)
	pods := w.pods("shop", "cart")
	w.kill(&pods[0])
	p := w.pod(d)
	assert.Equal(t, two, brief(valuesOf(p.Spec.Containers[0].Resources)))
	w.settled()

	// The agent starts again in between.
	stop()
	w.run(w.applier(w.client()))
	w.restart(p, "OOMKilled")
	w.until("cart", undoneP)
	assert.Equal(t, slices.Repeat([]string{before}, 3), w.values("cart"))
	created(t, w.admin, w.newPod(d), []string{before}, "")
	assert.False(t, w.entry("cart").Active)
}

// The values from before can be undone by the name of their change, as long as new pods get
// them.
func TestApplier_UndoEarlier(t *testing.T) {
	const one = "150m//256Mi/256Mi"
	w := newWorld(t)
	a := w.applier(w.client())
	w.run(a)
	d := w.deploy("shop", "cart", 2, before)
	require.NoError(t, a.Apply(t.Context(), change(d, 1, before, one)))
	w.until("cart", done)
	require.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_PAUSE, "b1")))
	require.NoError(t, w.admin.Get(t.Context(), client.ObjectKeyFromObject(d), d))
	second := change(d, 2, one, "100m//256Mi/256Mi")
	assert.ErrorContains(t, a.Apply(t.Context(), second), "paused")
	require.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_NONE, "b2")))
	d.Status.UpdatedReplicas-- // So that the second change has to wait.
	require.NoError(t, w.admin.Status().Update(t.Context(), d))
	require.NoError(t, a.Apply(t.Context(), second))
	assert.Equal(t, "c1", w.entry("cart").EarlierChange)
	m := undoOf(d, "c1")
	m.OnlyMore = true
	require.NoError(t, a.Undo(t.Context(), m))
	w.until("cart", undoneP)
	assert.Equal(t, []string{before, before}, w.values("cart"))
	assert.Equal(t, reasonServerUndo, w.entry("cart").Reason)
	require.NoError(t, a.Undo(t.Context(), undoOf(d, "c2")), "a person can always")
	assert.True(t, Refused(a.Undo(t.Context(), undoOf(d, "c1"))))
}

// What comes late from the server doesn't change what came after it.
func TestApplier_BrakeOrder(t *testing.T) {
	w := newWorld(t)
	held, open := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a := w.applier(interceptor.NewClient(w.client(), interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
		if r, ok := o.(*autoscalingv1alpha1.AppliedResources); ok && !r.Paused && !r.Stopped {
			once.Do(func() {
				close(held)
				select {
				case <-open:
				case <-ctx.Done():
				}
			})
		}
		return c.Update(ctx, o, opts...)
	}}))
	send := func(b agentv1.Brake, revision int64) error {
		m := brake(b, fmt.Sprint("b", revision))
		m.Revision = revision
		return a.Brake(t.Context(), m)
	}
	require.NoError(t, send(agentv1.Brake_BRAKE_PAUSE, 1))
	late := make(chan error, 1)
	go func() { late <- send(agentv1.Brake_BRAKE_NONE, 2) }()
	limit := time.After(30 * time.Second)
	select {
	case <-held:
	case err := <-late:
		t.Fatal("it wasn't held up: ", err)
	case <-limit:
		t.Fatal("it doesn't get to the record")
	}
	require.NoError(t, send(agentv1.Brake_BRAKE_STOP, 3))
	close(open)
	var err error
	select {
	case err = <-late:
	case <-limit:
		t.Fatal("the late one doesn't end")
	}
	assert.ErrorContains(t, err, "decided something else since")
	assert.True(t, Refused(err))
	assert.True(t, w.record("shop").Stopped)
	assert.NoError(t, send(agentv1.Brake_BRAKE_STOP, 3), "the same again")
	assert.Error(t, send(agentv1.Brake_BRAKE_NONE, 2))
	assert.NoError(t, send(agentv1.Brake_BRAKE_NONE, 4))
	assert.False(t, w.record("shop").Stopped)
}

// The API server has the change, but the agent doesn't hear of it. Then it must not say that
// it has refused it.
func TestApplier_StoredWithoutAnswer(t *testing.T) {
	w := newWorld(t)
	down := false
	lost := errors.New("connection reset by peer")
	a := w.applier(interceptor.NewClient(w.client(), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			err := c.Update(ctx, o, opts...)
			if r, ok := o.(*autoscalingv1alpha1.AppliedResources); ok && len(r.Workloads) > 0 && err == nil {
				down = true
				return lost
			}
			return err
		},
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if _, ok := o.(*autoscalingv1alpha1.AppliedResources); ok && down {
				return lost
			}
			return c.Get(ctx, k, o, opts...)
		},
	}))
	a.check(t.Context())
	d := w.deploy("shop", "cart", 1, before)
	err := a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi"))
	require.ErrorIs(t, err, lost)
	assert.False(t, Refused(err))
	assert.Equal(t, "c1", w.entry("cart").Change)

	// It can have the change from before, also when it wouldn't take it now.
	late := change(d, 1, before, "150m//256Mi/256Mi")
	late.StartBefore = timestamppb.New(time.Now().Add(-time.Minute))
	assert.False(t, Refused(a.Apply(t.Context(), late)))
	down = false
	assert.NoError(t, a.Apply(t.Context(), late))
}

func TestRefused(t *testing.T) {
	yes, no := Refuse("no"), errors.New("timeout")
	assert.True(t, Refused(yes))
	assert.True(t, Refused(fmt.Errorf("shop: %w", yes)))
	assert.True(t, Refused(errors.Join(yes, fmt.Errorf("blog: %w", yes))))
	assert.False(t, Refused(no))
	assert.False(t, Refused(errors.Join(yes, no)), "a part of it can have been done")
}

// After the third change that did harm, the agent stops to make any.
func TestApplier_PausesAfterHarm(t *testing.T) {
	w := newWorld(t)
	namespaceNamed(t, w.admin, "blog")
	w.patch(Binding(nil), `{"spec":{"matchResources":{"namespaceSelector":{"matchExpressions":[{"key":"kubernetes.io/metadata.name","operator":"In","values":["shop","blog"]}]}}}}`)
	require.NoError(t, w.admin.Create(t.Context(), &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: "blog", Name: "sartor-agent-apply"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "sartor-agent-apply"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: agentNamespace, Name: "sartor-agent"}},
	}))
	a := w.applier(w.client(), "shop", "blog")
	w.run(a)
	for i := range maxUndone {
		assert.False(t, w.record("shop").Paused)
		d := w.deploy("shop", fmt.Sprint("a", i), 1, before)
		require.NoError(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")))
		w.until(d.Name, watching)
		w.restart(&w.pods("shop", d.Name)[0], "Error")
		w.until(d.Name, undoneP)
	}
	for _, namespace := range []string{"shop", "blog"} {
		require.Eventually(t, func() bool { return w.record(namespace).Paused }, 10*time.Second, 50*time.Millisecond)
		assert.Equal(t, "agent", w.record(namespace).PausedBy)
		assert.True(t, w.record(namespace).AgentPaused)
	}
	require.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_PAUSE, "a")))
	assert.Equal(t, "a", w.record("blog").PausedBy)
	assert.True(t, w.record("blog").AgentPaused, "both go on")
	d := w.deploy("blog", "cart", 1, before)
	assert.ErrorContains(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")), "paused")
	require.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_NONE, "b")))
	assert.False(t, w.record("blog").AgentPaused)
	assert.NoError(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")))

	// Somebody can end it in the cluster. A pause after that isn't the one of the agent.
	w.patch(w.record("blog"), `{"paused":true,"pausedBy":"agent","agentPaused":true}`)
	w.patch(w.record("blog"), `{"paused":false,"pausedBy":null}`)
	require.NoError(t, a.Brake(t.Context(), brake(agentv1.Brake_BRAKE_PAUSE, "c")))
	assert.False(t, w.record("blog").AgentPaused)
}

// What somebody has turned off for a workload, or gave to another tool, stays that way.
func TestApplier_NotForThis(t *testing.T) {
	assert.Equal(t, policies.AnnotationWriteBack, annotationWriteBack)
	w := newWorld(t)
	a := w.applier(w.client())
	w.run(a)
	d := w.deploy("shop", "cart", 1, before)
	w.patch(d, `{"metadata":{"annotations":{"sartor.sartorproj.io/write-back":"disabled"}}}`)
	assert.ErrorContains(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")), "annotation")
	w.patch(d, `{"metadata":{"annotations":{"sartor.sartorproj.io/write-back":"enabled"}}}`)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}
	w.patch(ns, `{"metadata":{"annotations":{"sartor.sartorproj.io/write-back":"no"}}}`)
	assert.ErrorContains(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")), "namespace has the annotation")
	w.patch(ns, `{"metadata":{"annotations":null}}`)
	w.observe(d) // Its generation grows with its annotations.
	assert.NoError(t, a.Apply(t.Context(), change(d, 1, before, "150m//256Mi/256Mi")))
	held, err := a.Holds(t.Context(), "shop", "Deployment", "cart")
	require.NoError(t, err)
	assert.False(t, held, "it hasn't begun")
	w.until("cart", done)
	held, err = a.Holds(t.Context(), "shop", "Deployment", "cart")
	require.NoError(t, err)
	assert.True(t, held)
	held, err = a.Holds(t.Context(), "other", "Deployment", "cart")
	require.NoError(t, err)
	assert.False(t, held)

	// While a change is made, it is held up.
	many := w.deploy("shop", "many", 8, before)
	require.NoError(t, a.Apply(t.Context(), change(many, 1, before, "150m//256Mi/256Mi")))
	changed := func() int {
		return len(slices.DeleteFunc(w.values("many"), func(v string) bool { return v == before }))
	}
	require.Eventually(t, func() bool { return changed() == 1 }, 10*time.Second, 20*time.Millisecond)
	w.patch(many, `{"metadata":{"annotations":{"sartor.sartorproj.io/write-back":"disabled"}}}`)
	w.observe(many)
	require.Eventually(t, func() bool { return w.entry("many").Reason == "OptedOut" }, 10*time.Second, 20*time.Millisecond)
	time.Sleep(3 * time.Second)
	assert.Less(t, changed(), 8)
	n := changed()
	time.Sleep(2 * time.Second)
	assert.Equal(t, n, changed())
	w.patch(many, `{"metadata":{"annotations":null}}`)
	w.observe(many)
	w.until("many", done)
	assert.Equal(t, slices.Repeat([]string{"150m//256Mi/256Mi"}, 8), w.values("many"))

	windows := w.deploy("shop", "windows", 1, before)
	windows.Spec.Template.Spec.OS = &corev1.PodOS{Name: corev1.Windows}
	require.NoError(t, w.admin.Update(t.Context(), windows))
	assert.ErrorContains(t, a.Apply(t.Context(), change(windows, 1, before, "150m//256Mi/256Mi")), "Windows")
}
