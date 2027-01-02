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

package main

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/server/auth"
)

const (
	groupLabel = "eks.amazonaws.com/nodegroup"
	poolLabel  = "karpenter.sh/nodepool"
	drainLabel = "sartor.sartorproj.io/drain"
	// slowStart is how long the pods of "slow" need until they are ready, so that there is time to
	// break something.
	slowStart = 25
)

// emptying is a cluster with several nodes, and a server and an agent that empty them. The scheduler,
// the kubelets, the controllers and the Eviction API are real. The Cluster Autoscaler isn't: the
// test writes its status, and removes cordoned nodes without pods like it does.
type emptying struct {
	*whole
	// workers are the nodes that can be emptied. The tests empty the first.
	workers []string
	// groups are the node groups in the status of the autoscaler, with their minimum.
	groups map[string]int
	// controlPlane is the node with the pods that stand in for the agents.
	controlPlane string
}

func newEmptying(t *testing.T) (e *emptying, startServer, startAgent func()) {
	t.Helper()
	w, _, _ := newWhole(t)
	e = &emptying{whole: w, groups: map[string]int{"web": 0}}
	w.apply("drain_role.yaml")
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "sartor-consolidation"}}
	require.NoError(t, client.IgnoreNotFound(w.kube.Delete(t.Context(), lease)))
	for _, n := range e.nodes() {
		if _, master := n.Labels["node-role.kubernetes.io/control-plane"]; master {
			e.controlPlane = n.Name
			// Where the agent is. It runs outside of the cluster, so a pod stands in for it.
			e.create(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: agentIn, Name: "agent"}, Spec: corev1.PodSpec{NodeName: n.Name, TerminationGracePeriodSeconds: new(int64(1)), Containers: []corev1.Container{busybox(0)}}})
			continue
		}
		e.workers = append(e.workers, n.Name)
		e.reset(n.Name)
	}
	slices.Sort(e.workers)
	require.GreaterOrEqual(t, len(e.workers), 3, "the cluster needs at least 3 nodes besides the control plane")
	autoscaler := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cluster-autoscaler"}, Spec: appsv1.DeploymentSpec{
		Replicas: new(int32), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ca"}},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ca"}}, Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "ca", Image: "registry.k8s.io/autoscaling/cluster-autoscaler:v1.35.0"}},
		}},
	}}
	require.NoError(t, client.IgnoreAlreadyExists(w.kube.Create(t.Context(), autoscaler)))
	w.agentEnv, w.agentArgs = []string{"POD_NAME=agent"}, []string{"--drain-nodes"}
	path := os.Getenv(kubeconfigEnv)
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	require.NoError(t, err)
	runServer, runAgent := w.programs(cfg, path, "sartor-agent-token")
	e.status()
	// They go on after the part of the test that starts them again.
	longer := func(start func()) func() {
		return func() {
			part := e.T
			e.T = t
			defer func() { e.T = part }()
			start()
		}
	}
	return e, longer(runServer), longer(runAgent)
}

func (e *emptying) signIn() {
	e.alice = e.as(admins)
	e.rule(e.alice, "approvers", `{"role": "approver", "subject": {"type": "group", "provider": "main", "id": "approvers"}}`)
	e.approver = e.as(map[string]any{"sub": "approvers", "name": "approvers", "groups": []string{"approvers"}})
}

func (e *emptying) create(o client.Object) {
	e.Helper()
	require.NoError(e, e.kube.Create(e.Context(), o))
}

func (e *emptying) nodes() []corev1.Node {
	e.Helper()
	var list corev1.NodeList
	require.NoError(e, e.kube.List(e.Context(), &list))
	return list.Items
}

func (e *emptying) node(name string) *corev1.Node {
	e.Helper()
	n := &corev1.Node{}
	if err := e.kube.Get(e.Context(), client.ObjectKey{Name: name}, n); err != nil {
		require.NoError(e, client.IgnoreNotFound(err))
		return nil
	}
	return n
}

func (e *emptying) edit(name string, change func(*corev1.Node)) {
	e.Helper()
	n := e.node(name)
	require.NotNil(e, n, name)
	before := n.DeepCopy()
	change(n)
	require.NoError(e, e.kube.Patch(e.Context(), n, client.MergeFrom(before)))
}

// reset makes a node one that can be emptied.
func (e *emptying) reset(name string) {
	e.Helper()
	e.edit(name, func(n *corev1.Node) {
		n.Labels[groupLabel] = "web"
		delete(n.Labels, poolLabel)
		delete(n.Labels, drainLabel)
		delete(n.Annotations, "cluster-autoscaler.kubernetes.io/scale-down-disabled")
		n.Spec.Unschedulable = false
		n.Spec.Taints = slices.DeleteFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == "dedicated" })
	})
}

// status is what the Cluster Autoscaler writes. Sartor doesn't trust an old one.
func (e *emptying) status() {
	e.Helper()
	text := fmt.Sprintf("time: %q\nnodeGroups:\n", time.Now().Format("2006-01-02 15:04:05.999999999 -0700 MST"))
	for _, name := range slices.Sorted(maps.Keys(e.groups)) {
		text += fmt.Sprintf("- name: eks-%s-0a1b2c3d-1111-2222-3333-444455556666\n  health:\n    cloudProviderTarget: %d\n    minSize: %d\n    maxSize: 10\n", name, len(e.workers), e.groups[name])
	}
	m := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cluster-autoscaler-status"}}
	require.NoError(e, client.IgnoreNotFound(e.kube.Delete(e.Context(), m)))
	m.Data = map[string]string{"status": text}
	m.ResourceVersion = ""
	e.create(m)
}

// scaleDown removes a cordoned node without pods, as the autoscaler does, and lets it come back as a new one.
func (e *emptying) scaleDown(name string) {
	e.Helper()
	e.waits(name+" isn't empty", func() bool {
		n := e.node(name)
		return n.Spec.Unschedulable && !slices.ContainsFunc(e.on(name), func(p corev1.Pod) bool {
			return !slices.ContainsFunc(p.OwnerReferences, func(o metav1.OwnerReference) bool { return o.Kind == "DaemonSet" })
		})
	})
	n := e.node(name)
	require.NoError(e, e.kube.Delete(e.Context(), n.DeepCopy()))
	e.say("the autoscaler removed %s", name)
	e.Cleanup(func() {
		again := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: n.Labels, Annotations: n.Annotations}, Spec: corev1.NodeSpec{ProviderID: n.Spec.ProviderID, PodCIDR: n.Spec.PodCIDR, PodCIDRs: n.Spec.PodCIDRs}}
		delete(again.Labels, drainLabel)
		if err := e.kube.Create(context.WithoutCancel(e.Context()), again); err != nil {
			e.Log(err)
		}
	})
}

func (e *emptying) on(node string) []corev1.Pod {
	e.Helper()
	var list corev1.PodList
	require.NoError(e, e.kube.List(e.Context(), &list))
	return slices.DeleteFunc(list.Items, func(p corev1.Pod) bool { return p.Spec.NodeName != node })
}

// fresh empties the namespace with the workloads.
func (e *emptying) fresh() {
	e.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}
	require.NoError(e, client.IgnoreNotFound(e.kube.Delete(e.Context(), ns)))
	e.waits("the namespace is still there", func() bool {
		return client.IgnoreNotFound(e.kube.Get(e.Context(), client.ObjectKeyFromObject(ns), ns)) == nil &&
			e.kube.Get(e.Context(), client.ObjectKeyFromObject(ns), ns) != nil
	})
	e.create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}})
	for _, w := range e.workers {
		if e.node(w) != nil {
			e.reset(w)
		}
	}
	e.status()
}

func busybox(ready int32) corev1.Container {
	return corev1.Container{
		Name: "app", Image: "docker.io/library/busybox:1.36", Command: []string{"sleep", "100000"},
		Resources:      corev1.ResourceRequirements{Requests: corev1.ResourceList{"cpu": resource.MustParse("20m"), "memory": resource.MustParse("16Mi")}},
		ReadinessProbe: &corev1.Probe{InitialDelaySeconds: ready, PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}},
	}
}

func inShop(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: "shop", Name: name} }

func template(name string, ready int32, change func(*corev1.PodTemplateSpec)) corev1.PodTemplateSpec {
	t := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}, Annotations: map[string]string{}},
		Spec:       corev1.PodSpec{TerminationGracePeriodSeconds: new(int64(1)), Containers: []corev1.Container{busybox(ready)}},
	}
	if change != nil {
		change(&t)
	}
	return t
}

func deployed(name string, ready int32, change func(*corev1.PodTemplateSpec)) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: inShop(name), Spec: appsv1.DeploymentSpec{
		Replicas: new(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}, Template: template(name, ready, change),
	}}
}

func stateful(name string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{ObjectMeta: inShop(name), Spec: appsv1.StatefulSetSpec{
		ServiceName: name, Replicas: new(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}, Template: template(name, 0, nil),
	}}
}

func budgetFor(name string, least int) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{ObjectMeta: inShop(name), Spec: policyv1.PodDisruptionBudgetSpec{
		MinAvailable: new(intstr.FromInt(least)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
	}}
}

// place creates workloads while the scheduler can only use one node.
func (e *emptying) place(node string, objects ...client.Object) {
	e.Helper()
	for _, w := range e.workers {
		if w != node && e.node(w) != nil {
			e.edit(w, func(n *corev1.Node) { n.Spec.Unschedulable = true })
		}
	}
	for _, o := range objects {
		e.create(o)
	}
	wanted := 0
	for _, o := range objects {
		if _, budget := o.(*policyv1.PodDisruptionBudget); !budget {
			wanted++
		}
	}
	e.waits("the pods aren't ready on "+node, func() bool {
		n := 0
		for _, p := range e.on(node) {
			if p.Namespace == "shop" && p.DeletionTimestamp == nil && slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool { return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue }) {
				n++
			}
		}
		return n == wanted
	})
	for _, w := range e.workers {
		if w != node && e.node(w) != nil {
			e.edit(w, func(n *corev1.Node) { n.Spec.Unschedulable = false })
		}
	}
}

func (e *emptying) draining() (d apiv2.ClusterDraining) {
	e.Helper()
	return (&drainRig{asking: e.asking}).read(e.alice)
}

func (e *emptying) set(mode string) {
	e.Helper()
	body := fmt.Sprintf(`{"mode": %q, "maxNodesPerDay": 20, "readyTimeoutSeconds": 60, "removalTimeoutSeconds": 300, "allowSelfApproval": false}`, mode)
	rec := e.alice.Send(http.MethodPut, draining, body)
	require.Equal(e, http.StatusOK, rec.Code, rec.Body.String())
}

// ask asks for the plan of a node, and returns that, or what keeps the node.
func (e *emptying) ask(node string) apiv2.NodeDrain {
	e.Helper()
	before := map[string]bool{}
	plans := func() []apiv2.NodeDrain {
		d := e.draining()
		return append([]apiv2.NodeDrain{deref(d.Current)}, d.Last...)
	}
	for _, n := range plans() {
		before[n.ID] = true
	}
	e.waits("nobody can ask for a plan", func() bool {
		rec := e.alice.Send(http.MethodPost, drainsPath, fmt.Sprintf(`{"node": %q}`, node))
		return rec.Code == http.StatusAccepted
	})
	var out *apiv2.NodeDrain
	e.waits("there is no plan for "+node, func() bool {
		for _, n := range plans() {
			if n.Node == node && !before[n.ID] && n.RequestedBy != nil && (n.State == "planned" || deref(n.Result) == "blocked") {
				out = &n
				return true
			}
		}
		return false
	})
	return *out
}

func deref[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}
	return v
}

func (e *emptying) blockers(node string) map[string][]string {
	e.Helper()
	found := map[string][]string{}
	for _, b := range e.ask(node).Plan.Blockers {
		found[string(b.Code)] = append(found[string(b.Code)], b.Object.Name)
	}
	e.say("keeps %s: %v", node, found)
	return found
}

// begin asks for the plan of a node, approves exactly that, and waits until the node is cordoned.
func (e *emptying) begin(node string) apiv2.NodeDrain {
	e.Helper()
	d := e.ask(node)
	require.Empty(e, d.Plan.Blockers)
	rec := e.approver.Send(http.MethodPost, drainsPath+"/"+d.ID+"/approve", fmt.Sprintf(`{"digest": %q}`, d.Approval.Digest))
	require.Equal(e, http.StatusOK, rec.Code, rec.Body.String())
	e.waits("the node isn't cordoned", func() bool { return e.node(node).Spec.Unschedulable })
	e.say("%s is cordoned, evicts %d pods", node, len(d.Plan.Evict))
	return d
}

// evicted waits until a pod of the workload isn't on the node any more.
func (e *emptying) evicted(name, node string) {
	e.Helper()
	e.waits(name+" isn't evicted", func() bool {
		return !slices.ContainsFunc(e.on(node), func(p corev1.Pod) bool { return p.Labels["app"] == name })
	})
	e.say("%s is gone", name)
}

func (e *emptying) ended(id string) (d apiv2.NodeDrain) {
	e.Helper()
	e.waits("the drain doesn't end", func() bool {
		for _, n := range e.draining().Last {
			if n.ID == id {
				d = n
				return true
			}
		}
		return false
	})
	e.say("it ended: %s %s: %s", deref(d.Result), deref(d.Reason), deref(d.Message))
	return d
}

func (e *emptying) assertBack(node string) {
	e.Helper()
	n := e.node(node)
	require.NotNil(e, n)
	assert.False(e, n.Spec.Unschedulable, "%s is uncordoned", node)
	assert.NotContains(e, n.Labels, drainLabel)
}

// TestReal_Drain empties nodes with the released programs, their usual times and the permissions in
// config/agent, and breaks it on the way. What needs several minutes is left out with -short.
func TestReal_Drain(t *testing.T) { //nolint:gocyclo // One step after the other.
	e, startServer, startAgent := newEmptying(t)
	startServer()
	startAgent()
	e.signIn()
	a := e.workers[0]
	e.waits("the agent can't empty nodes", func() bool {
		rec := e.alice.Send(http.MethodGet, draining, "")
		return rec.Code == http.StatusOK && e.draining().CanDrain
	})
	e.say("the agent can empty nodes")
	assert.Equal(t, auth.CodeDrainingOff, codeOf(e.alice.Send(http.MethodPost, drainsPath, fmt.Sprintf(`{"node": %q}`, a))))
	step := func(name string, slow bool, test func(*testing.T)) {
		outer := e.T
		t.Run(name, func(t *testing.T) {
			if slow && testing.Short() {
				t.Skip("only on main, because it needs minutes. The tests of the agent have it too")
			}
			e.T = t
			defer func() { e.T = outer }()
			e.fresh()
			test(t)
		})
	}

	e.set("dryRun")
	step("what keeps a node", false, func(t *testing.T) {
		path := corev1.HostPathDirectoryOrCreate
		e.place(a,
			&corev1.Pod{ObjectMeta: inShop("bare"), Spec: corev1.PodSpec{Containers: []corev1.Container{busybox(0)}}},
			deployed("scratch", 0, func(p *corev1.PodTemplateSpec) {
				p.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
			}),
			deployed("on-host", 0, func(p *corev1.PodTemplateSpec) {
				p.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/tmp/sartor-test", Type: &path}}}}
			}),
			deployed("full-budget", 0, nil), budgetFor("full-budget", 1),
			deployed("selector", 0, func(p *corev1.PodTemplateSpec) { p.Spec.NodeSelector = map[string]string{corev1.LabelHostname: a} }),
			deployed("affinity", 0, func(p *corev1.PodTemplateSpec) {
				p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{a}}}}},
				}}}
			}),
			deployed("marked", 0, func(p *corev1.PodTemplateSpec) { p.Annotations["karpenter.sh/do-not-disrupt"] = "true" }),
			deployed("unsafe", 0, func(p *corev1.PodTemplateSpec) {
				p.Annotations["cluster-autoscaler.kubernetes.io/safe-to-evict"] = "false"
			}),
			&batchv1.Job{ObjectMeta: inShop("import"), Spec: batchv1.JobSpec{Template: template("import", 0, func(p *corev1.PodTemplateSpec) { p.Spec.RestartPolicy = corev1.RestartPolicyNever })}},
		)
		found := e.blockers(a)
		assert.Equal(t, []string{"bare"}, found["podWithoutController"])
		assert.ElementsMatch(t, []string{"scratch", "on-host"}, found["localStorage"])
		assert.Equal(t, []string{"full-budget"}, found["pdbNeverAllows"])
		assert.ElementsMatch(t, []string{"selector", "affinity"}, found["pinnedToNode"])
		assert.Equal(t, []string{"marked"}, found["doNotDisrupt"])
		assert.Equal(t, []string{"unsafe"}, found["notSafeToEvict"])
		assert.Equal(t, []string{"import"}, found["job"])
		e.assertBack(a)
	})

	step("what keeps a node besides its pods", false, func(t *testing.T) {
		// A node of kind has no GPU. This is what the plugin of its vendor does.
		gpu := e.node(a)
		before := gpu.DeepCopy()
		gpu.Status.Capacity["nvidia.com/gpu"] = resource.MustParse("1")
		require.NoError(t, e.kube.Status().Patch(t.Context(), gpu, client.MergeFrom(before)))
		e.waits("the node has no GPU", func() bool { return e.node(a).Status.Allocatable["nvidia.com/gpu"] == resource.MustParse("1") })
		e.place(a, deployed("web", 0, nil), deployed("model", 0, func(p *corev1.PodTemplateSpec) {
			p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
		}))
		assert.Equal(t, []string{"model"}, e.blockers(a)["gpu"])
		require.NoError(t, e.kube.Delete(t.Context(), deployed("model", 0, nil)))
		e.evicted("model", a)
		e.edit(a, func(n *corev1.Node) {
			n.Annotations["cluster-autoscaler.kubernetes.io/scale-down-disabled"] = "true"
		})
		assert.Contains(t, e.blockers(a), "nodeAnnotation")
		e.reset(a)
		e.edit(e.workers[1], func(n *corev1.Node) { n.Spec.Unschedulable = true })
		assert.Equal(t, []string{e.workers[1]}, e.blockers(a)["otherNode"], "somebody works on another node")
		e.reset(e.workers[1])
		for _, w := range e.workers[1:] {
			e.edit(w, func(n *corev1.Node) {
				n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: "dedicated", Value: "other", Effect: corev1.TaintEffectNoSchedule})
			})
		}
		assert.Equal(t, []string{"web"}, e.blockers(a)["noRoom"], "the other nodes are for others")
		for _, w := range e.workers[1:] {
			e.reset(w)
		}
		e.groups = map[string]int{"web": 0, "single": 0}
		e.edit(a, func(n *corev1.Node) { n.Labels[groupLabel] = "single" })
		e.status()
		assert.Contains(t, e.blockers(a), "poolMinimum", "the last node of its group")
		e.reset(a)
		e.groups = map[string]int{"web": len(e.workers)}
		e.status()
		assert.Contains(t, e.blockers(a), "poolMinimum", "the group is at its minimum")
		e.groups = map[string]int{"web": 0}
		e.status()
	})

	step("a dry run, and then the same plan for real", false, func(t *testing.T) {
		e.place(a, deployed("web", 0, func(p *corev1.PodTemplateSpec) {
			p.Spec.Volumes = []corev1.Volume{{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
			p.Annotations["cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes"] = "cache"
		}), stateful("store"), deployed("api", 0, nil), &policyv1.PodDisruptionBudget{ObjectMeta: inShop("api"), Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: new(intstr.FromInt32(1)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
		}})
		dry := e.ask(a)
		require.Empty(t, dry.Plan.Blockers)
		assert.True(t, dry.DryRun)
		assert.Nil(t, dry.Approval)
		assert.Len(t, dry.Plan.Evict, 3)
		assert.GreaterOrEqual(t, len(dry.Plan.Stay), 2, "the pods of DaemonSets")
		e.say("the dry run evicts %d pods", len(dry.Plan.Evict))
		time.Sleep(10 * time.Second)
		e.assertBack(a)

		e.set("on")
		d := e.ask(a)
		assert.Equal(t, dry.Plan.Evict, d.Plan.Evict, "exactly what the dry run has shown")
		time.Sleep(10 * time.Second)
		e.assertBack(a)
		before := map[string]bool{}
		for _, p := range e.on(a) {
			before[p.Namespace+"/"+p.Name] = true
		}
		rec := e.approver.Send(http.MethodPost, drainsPath+"/"+d.ID+"/approve", fmt.Sprintf(`{"digest": %q}`, d.Approval.Digest))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		e.scaleDown(a)
		got := e.ended(d.ID)
		assert.Equal(t, "removed", deref(got.Result))
		for _, p := range d.Plan.Evict {
			assert.True(t, before[p.Namespace+"/"+p.Name])
			if p.Workload.Name == "web" {
				assert.Equal(t, []string{"cache"}, p.DataLost)
			}
		}
		events := e.events(audit.Query{Object: a})
		for _, action := range []audit.Action{audit.DrainRequest, audit.DrainStarting, audit.DrainStarted, audit.DrainEnded} {
			assert.True(t, slices.ContainsFunc(events, func(ev audit.Event) bool { return ev.Action == action }), action)
		}
	})
	back := func() {
		e.waits("the node isn't back", func() bool {
			n := e.node(a)
			return n != nil && slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
				return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
			}) &&
				!slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return strings.HasPrefix(t.Key, "node.kubernetes.io/") })
		})
	}
	back()
	e.set("on")

	slow := func() {
		e.place(a, deployed("a-slow", slowStart, nil), deployed("later", 0, nil), deployed("more", 0, nil))
	}

	step("the resources of its pods are changed too", true, func(t *testing.T) {
		e.apply("apply_role.yaml") // The RoleBinding was in the namespace.
		slow()
		applied := &autoscalingv1alpha1.AppliedResources{ObjectMeta: inShop("applied")}
		read := func() error { return e.kube.Get(t.Context(), client.ObjectKeyFromObject(applied), applied) }
		e.waits("the agent may not change pods", func() bool { return read() == nil })
		d := e.begin(a)
		e.evicted("a-slow", a)
		later := deployed("later", 0, nil)
		require.NoError(t, e.kube.Get(t.Context(), client.ObjectKeyFromObject(later), later))
		of := func(cpu string) autoscalingv1alpha1.AppliedValues {
			return autoscalingv1alpha1.AppliedValues{CPURequest: new(resource.MustParse(cpu)), MemoryRequest: new(resource.MustParse("16Mi"))}
		}
		changes := map[string]autoscalingv1alpha1.AppliedWorkload{"Deployment/later": {
			UID: string(later.UID), Change: "chg_test", Revision: 1, Phase: autoscalingv1alpha1.AppliedChecking, Since: metav1.Now(), StartBefore: metav1.NewTime(time.Now().Add(time.Hour)),
			Containers: map[string]autoscalingv1alpha1.AppliedContainer{"app": {Template: of("20m"), From: of("20m"), To: of("30m")}},
		}}
		require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
			require.NoError(t, read())
			applied.Workloads = changes
			return e.kube.Update(t.Context(), applied)
		}))
		pod := func() corev1.Pod {
			var list corev1.PodList
			require.NoError(t, e.kube.List(t.Context(), &list, client.InNamespace("shop"), client.MatchingLabels{"app": "later"}))
			list.Items = slices.DeleteFunc(list.Items, func(p corev1.Pod) bool { return p.DeletionTimestamp != nil })
			if len(list.Items) == 0 {
				return corev1.Pod{}
			}
			return list.Items[0]
		}
		cpu := func(p corev1.Pod) string {
			if len(p.Spec.Containers) == 0 {
				return ""
			}
			return p.Spec.Containers[0].Resources.Requests.Cpu().String()
		}
		told := false
		e.waits("the other pods aren't evicted", func() bool {
			p := pod()
			require.NoError(t, read())
			w := applied.Workloads["Deployment/later"]
			require.NotEqual(t, autoscalingv1alpha1.AppliedFailed, w.Phase, w.Message)
			told = told || slices.ContainsFunc(w.Notices, func(n autoscalingv1alpha1.AppliedNotice) bool { return n.Reason == "NodeDrained" })
			if p.Spec.NodeName == a {
				assert.Equal(t, "20m", cpu(p), "it was changed on the node that is emptied")
			}
			return p.Spec.NodeName != "" && p.Spec.NodeName != a
		})
		assert.True(t, told, "the change says why it waits")
		e.scaleDown(a)
		assert.Equal(t, "removed", deref(e.ended(d.ID).Result))
		e.waits("its new pod doesn't get the values", func() bool { return cpu(pod()) == "30m" })
	})
	back()

	step("a new pod keeps enough memory during a drain", true, func(t *testing.T) {
		for _, file := range []string{"nodes_role.yaml", "apply_policy.yaml", "apply_role.yaml"} {
			e.apply(file)
		}
		e.agent.kill()
		e.agentArgs = []string{"--drain-nodes", "--apply-namespaces=shop", "--collect-nodes"}
		startAgent()
		e.waits("the agent may apply changes", func() bool {
			applied := &autoscalingv1alpha1.AppliedResources{ObjectMeta: inShop("applied")}
			return e.kube.Get(t.Context(), client.ObjectKeyFromObject(applied), applied) == nil
		})
		name := "memlift"
		e.place(a, deployed(name, 0, func(p *corev1.PodTemplateSpec) {
			p.Spec.Containers[0].Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{"cpu": resource.MustParse("20m"), "memory": resource.MustParse("64Mi")},
				Limits:   corev1.ResourceList{"memory": resource.MustParse("64Mi")},
			}
		}))
		dep := &appsv1.Deployment{ObjectMeta: inShop(name)}
		require.NoError(t, e.kube.Get(t.Context(), client.ObjectKeyFromObject(dep), dep))
		applied := &autoscalingv1alpha1.AppliedResources{ObjectMeta: inShop("applied")}
		read := func() error { return e.kube.Get(t.Context(), client.ObjectKeyFromObject(applied), applied) }
		small := autoscalingv1alpha1.AppliedValues{CPURequest: new(resource.MustParse("20m")), MemoryRequest: new(resource.MustParse("64Mi")), MemoryLimit: new(resource.MustParse("64Mi"))}
		large := autoscalingv1alpha1.AppliedValues{CPURequest: new(resource.MustParse("20m")), MemoryRequest: new(resource.MustParse("128Mi")), MemoryLimit: new(resource.MustParse("128Mi"))}
		now := metav1.Now()
		require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
			err := read()
			work := map[string]autoscalingv1alpha1.AppliedWorkload{"Deployment/" + name: {
				UID: string(dep.UID), Change: "chg_mem", Revision: 1, Active: true, Phase: autoscalingv1alpha1.AppliedDone, Since: now, StartBefore: metav1.NewTime(time.Now().Add(time.Hour)),
				StartedAt: &now, Containers: map[string]autoscalingv1alpha1.AppliedContainer{"app": {Template: small, From: small, To: large, NewPods: &large}},
			}}
			switch {
			case apierrors.IsNotFound(err):
				applied.Workloads = work
				return e.kube.Create(t.Context(), applied)
			case err != nil:
				return err
			default:
				applied.Workloads = work
				return e.kube.Update(t.Context(), applied)
			}
		}))
		mem := func(p corev1.Pod) string {
			if len(p.Spec.Containers) == 0 {
				return ""
			}
			return p.Spec.Containers[0].Resources.Requests.Memory().String()
		}
		podOnOther := func() corev1.Pod {
			var list corev1.PodList
			require.NoError(t, e.kube.List(t.Context(), &list, client.InNamespace("shop"), client.MatchingLabels{"app": name}))
			list.Items = slices.DeleteFunc(list.Items, func(p corev1.Pod) bool { return p.DeletionTimestamp != nil })
			for _, p := range list.Items {
				if p.Spec.NodeName != "" && p.Spec.NodeName != a {
					return p
				}
			}
			return corev1.Pod{}
		}
		d := e.begin(a)
		e.evicted(name, a)
		e.waits("the replacement keeps enough memory during the drain", func() bool {
			p := podOnOther()
			return p.Name != "" && mem(p) == "128Mi"
		})
		assert.True(t, e.node(a).Spec.Unschedulable, "the drain is still going")
		e.scaleDown(a)
		assert.Equal(t, "removed", deref(e.ended(d.ID).Result))
		e.agent.kill()
		e.agentArgs = []string{"--drain-nodes"}
		startAgent()
		e.waits("the agent can empty nodes again", func() bool {
			rec := e.alice.Send(http.MethodGet, draining, "")
			return rec.Code == http.StatusOK && e.draining().CanDrain
		})
	})

	step("the agent is killed while it empties a node", false, func(t *testing.T) {
		slow()
		d := e.begin(a)
		e.evicted("a-slow", a)
		e.agent.kill()
		e.say("the agent was killed")
		assert.True(t, e.node(a).Spec.Unschedulable)
		startAgent()
		got := e.ended(d.ID)
		assert.Equal(t, "rolledBack", deref(got.Result))
		assert.Equal(t, "restarted", deref(got.Reason))
		e.assertBack(a)
		left := e.on(a)
		for _, name := range []string{"later", "more"} {
			assert.True(t, slices.ContainsFunc(left, func(p corev1.Pod) bool { return p.Labels["app"] == name }), "%s wasn't evicted", name)
		}
		assert.False(t, slices.ContainsFunc(left, func(p corev1.Pod) bool { return p.Labels["app"] == "a-slow" }), "an evicted pod isn't put back")
	})

	step("somebody cordons the node while the agent is away", true, func(t *testing.T) {
		slow()
		d := e.begin(a)
		e.agent.kill()
		for _, off := range []bool{false, true} {
			e.edit(a, func(n *corev1.Node) { n.Spec.Unschedulable = off })
		}
		e.say("somebody uncordoned the node and cordoned it again")
		startAgent()
		got := e.ended(d.ID)
		assert.Equal(t, "left", deref(got.Result))
		assert.True(t, e.node(a).Spec.Unschedulable, "the cordon of somebody else stays")
	})

	step("the server is killed while a node is emptied", true, func(t *testing.T) {
		// Together they need longer than the agent waits for a server.
		pods := make([]client.Object, 5)
		for i := range pods {
			pods[i] = deployed(fmt.Sprintf("slow%d", i), slowStart+20, nil)
		}
		e.place(a, pods...)
		d := e.begin(a)
		e.server.kill()
		e.say("the server was killed")
		e.waits("the agent goes on without a server", func() bool { return !e.node(a).Spec.Unschedulable })
		e.say("the agent gave up")
		startServer()
		got := e.ended(d.ID)
		assert.Equal(t, "rolledBack", deref(got.Result))
		assert.Equal(t, "disconnected", deref(got.Reason))
		e.assertBack(a)
	})

	step("a pod comes to the node meanwhile", true, func(t *testing.T) {
		slow()
		d := e.begin(a)
		e.evicted("a-slow", a)
		e.create(deployed("uninvited", 0, func(p *corev1.PodTemplateSpec) { p.Spec.NodeName = a })) // Without the scheduler.
		got := e.ended(d.ID)
		assert.Equal(t, "rolledBack", deref(got.Result))
		assert.Equal(t, "changed", deref(got.Reason))
		e.assertBack(a)
		assert.True(t, slices.ContainsFunc(e.on(a), func(p corev1.Pod) bool { return p.Labels["app"] == "later" }))
	})

	step("a budget allows nothing any more", true, func(t *testing.T) {
		slow()
		d := e.begin(a)
		e.evicted("a-slow", a)
		e.create(budgetFor("later", 1))
		got := e.ended(d.ID)
		assert.Equal(t, "rolledBack", deref(got.Result))
		assert.Equal(t, "blocked", deref(got.Reason))
		e.assertBack(a)
		assert.True(t, slices.ContainsFunc(e.on(a), func(p corev1.Pod) bool { return p.Labels["app"] == "later" }), "nothing was forced")
	})

	step("pods don't get ready, so all stops until somebody has looked", true, func(t *testing.T) {
		slow()
		d := e.begin(a)
		// Nothing can start in place of an evicted pod.
		e.create(&corev1.ResourceQuota{ObjectMeta: inShop("none"), Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("0")}}})
		got := e.ended(d.ID)
		assert.Equal(t, "rolledBack", deref(got.Result))
		assert.Equal(t, "notReady", deref(got.Reason))
		e.assertBack(a)
		require.NotNil(t, e.draining().Hold)
		assert.Equal(t, "notReady", e.draining().Hold.Code)
		e.set("on")
		assert.Nil(t, e.draining().Hold)
	})

	step("somebody stops it", true, func(t *testing.T) {
		slow()
		d := e.begin(a)
		e.evicted("a-slow", a)
		rec := e.approver.Send(http.MethodPost, drainsPath+"/"+d.ID+"/stop", `{"message": "a test"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "stopped", deref(e.ended(d.ID).Reason))
		e.assertBack(a)
	})

	step("the nodes of Karpenter", false, func(t *testing.T) {
		// There is no Karpenter, only what Sartor reads of it.
		crd := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "metadata": map[string]any{"name": "nodepools.karpenter.sh"},
			"spec": map[string]any{
				"group": "karpenter.sh", "scope": "Cluster", "names": map[string]any{"plural": "nodepools", "kind": "NodePool"},
				"versions": []any{map[string]any{"name": "v1", "served": true, "storage": true, "schema": map[string]any{
					"openAPIV3Schema": map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true},
				}}},
			},
		}}
		e.create(crd)
		defer func() { assert.NoError(t, e.kube.Delete(context.WithoutCancel(t.Context()), crd)) }()
		pool := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "karpenter.sh/v1", "kind": "NodePool", "metadata": map[string]any{"name": "general"},
			"spec": map[string]any{"disruption": map[string]any{
				"consolidationPolicy": "WhenEmptyOrUnderutilized", "consolidateAfter": "1m", "budgets": []any{map[string]any{"nodes": "0"}},
			}},
		}}
		e.waits("there are no NodePools", func() bool { return e.kube.Create(t.Context(), pool) == nil })
		for _, w := range e.workers[:2] {
			e.edit(w, func(n *corev1.Node) {
				delete(n.Labels, groupLabel)
				n.Labels[poolLabel] = "general"
			})
		}
		e.place(a, deployed("web", 0, nil))
		e.waits("the budget of the pool isn't seen", func() bool { return len(e.blockers(a)["budgetZero"]) == 1 })
		e.edit(a, func(n *corev1.Node) { n.Annotations["karpenter.sh/do-not-disrupt"] = "true" })
		assert.Contains(t, e.blockers(a), "nodeAnnotation")
		e.edit(a, func(n *corev1.Node) { delete(n.Annotations, "karpenter.sh/do-not-disrupt") })
		before := pool.DeepCopy()
		require.NoError(t, unstructured.SetNestedSlice(pool.Object, []any{map[string]any{"nodes": "1"}}, "spec", "disruption", "budgets"))
		require.NoError(t, e.kube.Patch(t.Context(), pool, client.MergeFrom(before)))
		d := e.begin(a)
		assert.Equal(t, "karpenter", string(d.Plan.Autoscaler))
		assert.Equal(t, "general", d.Plan.Pool)
		e.evicted("web", a)
		rec := e.approver.Send(http.MethodPost, drainsPath+"/"+d.ID+"/stop", `{"message": "a test"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		e.ended(d.ID)
		e.assertBack(a)
	})

	step("another server with another agent", false, func(t *testing.T) {
		second := &emptying{whole: &whole{asking: &asking{signedIn: &signedIn{guarded: &guarded{T: t}}}, kube: e.kube, binaries: e.binaries, started: e.started, agentEnv: append(slices.Clone(e.agentEnv), "POD_NAMESPACE="+other), agentArgs: e.agentArgs}, workers: e.workers, groups: e.groups}
		path := os.Getenv(kubeconfigEnv)
		cfg, err := clientcmd.BuildConfigFromFlags("", path)
		require.NoError(t, err)
		// It is another installation, in a namespace of its own.
		e.create(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: other, Name: "agent"}, Spec: corev1.PodSpec{NodeName: e.controlPlane, TerminationGracePeriodSeconds: new(int64(1)), Containers: []corev1.Container{busybox(0)}}})
		e.create(&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: other, Name: agentIn}, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"get", "create", "update", "patch"}},
			{APIGroups: []string{""}, Resources: []string{"secrets", "events"}, Verbs: []string{"get", "create", "update", "patch"}},
		}})
		e.create(&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: other, Name: agentIn},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: agentIn},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: agentIn, Name: agentIn}},
		})
		startServer, startAgent := second.programs(cfg, path, "sartor-agent-token-2")
		startServer()
		startAgent()
		second.signIn()
		second.waits("the other agent can't empty nodes", func() bool {
			rec := second.alice.Send(http.MethodGet, draining, "")
			return rec.Code == http.StatusOK && second.draining().CanDrain
		})
		second.set("on")
		e.place(a, deployed("a-slow", slowStart, nil), deployed("later", 0, nil))
		b := e.workers[1]
		e.place(b, deployed("z-slow", slowStart, nil))

		theirs := second.ask(b)
		require.Empty(t, theirs.Plan.Blockers)
		mine := e.begin(a)
		rec := second.approver.Send(http.MethodPost, drainsPath+"/"+theirs.ID+"/approve", fmt.Sprintf(`{"digest": %q}`, theirs.Approval.Digest))
		e.say("the other server: %d", rec.Code)
		both := false
		e.waits("the first drain doesn't end", func() bool {
			if e.node(a) == nil {
				return true
			}
			both = both || e.node(a).Spec.Unschedulable && e.node(b).Spec.Unschedulable
			if e.draining().Current != nil && deref(e.draining().Current.Progress).Phase == "waiting" {
				e.scaleDown(a)
			}
			return false
		})
		assert.Equal(t, "removed", deref(e.ended(mine.ID).Result))
		assert.False(t, both, "never two nodes at once")
		second.agent.kill()
		second.server.kill()
		if n := e.node(b); n != nil && n.Spec.Unschedulable {
			e.reset(b)
		}
	})
}
