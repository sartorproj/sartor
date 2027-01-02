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

package consolidation

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/nodes"
	"github.com/sartorproj/sartor/internal/nodes/collect"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
)

var now = time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) metav1.Time { return metav1.NewTime(now.Add(-d)) }

func ptr[T any](v T) *T { return &v }

// world is a cluster as Kubernetes has it. The tests read it as the agent does.
type world struct {
	nodes       []corev1.Node
	pods        []corev1.Pod
	pdbs        []policyv1.PodDisruptionBudget
	claims      []corev1.PersistentVolumeClaim
	volumes     []corev1.PersistentVolume
	csiNodes    []storagev1.CSINode
	pools       []unstructured.Unstructured
	deployments []appsv1.Deployment
	status      *corev1.ConfigMap
	forbidden   []string
	opts        Options
	// identify reads the UIDs too, as for a drain.
	identify bool
	replaced func(*corev1.Pod) *corev1.Pod
}

func (w *world) facts(t testing.TB) *agentv1.NodeFacts {
	t.Helper()
	api := collecttest.New(t)
	api.Nodes(w.nodes...)
	api.Pods(w.pods...)
	api.Serve("poddisruptionbudgets", collecttest.Of(func(l []policyv1.PodDisruptionBudget) runtime.Object {
		return &policyv1.PodDisruptionBudgetList{Items: l}
	}, w.pdbs...))
	api.Serve("persistentvolumeclaims", collecttest.Of(func(l []corev1.PersistentVolumeClaim) runtime.Object {
		return &corev1.PersistentVolumeClaimList{Items: l}
	}, w.claims...))
	api.Serve("persistentvolumes", collecttest.Of(func(l []corev1.PersistentVolume) runtime.Object { return &corev1.PersistentVolumeList{Items: l} }, w.volumes...))
	api.Serve("csinodes", collecttest.Of(func(l []storagev1.CSINode) runtime.Object { return &storagev1.CSINodeList{Items: l} }, w.csiNodes...))
	api.Serve("deployments", collecttest.Of(func(l []appsv1.Deployment) runtime.Object { return &appsv1.DeploymentList{Items: l} }, w.deployments...))
	if len(w.pools) > 0 {
		api.NodePools(w.pools...)
	}
	if w.status != nil {
		api.Status(w.status)
	}
	api.Forbid(w.forbidden...)
	r, err := collect.NewReader(api.Config())
	require.NoError(t, err)
	r.Identify, r.Replaced = w.identify, w.replaced
	s, err := r.Read(t.Context(), r.Check(t.Context()))
	require.NoError(t, err)
	f, err := nodes.Decode(s.Data)
	require.NoError(t, err)
	return f
}

func (w *world) assess(t testing.TB) *Report {
	t.Helper()
	if w.opts.CollectedAt.IsZero() {
		w.opts.CollectedAt = now
	}
	r := Assess(context.Background(), w.facts(t), w.opts).Report
	check(t, r)
	return r
}

// check tests what is true for every report.
func check(t testing.TB, r *Report) {
	t.Helper()
	var saved float64
	removable, outcomes := 0, 0
	for _, n := range r.Nodes {
		assert.True(t, n.Outcome.Valid(), "%s: %q", n.Name, n.Outcome)
		assert.NotEmpty(t, n.Message, n.Name)
		saved += n.SavingPerMonth
		if n.Outcome == OutcomeRemovable {
			removable++
		}
		if n.Price == nil {
			assert.NotEmpty(t, n.NoPrice, n.Name)
		}
	}
	for _, count := range r.Totals.Outcomes {
		outcomes += count
	}
	assert.Equal(t, len(r.Nodes), outcomes)
	assert.Equal(t, removable, r.Totals.Removable.Nodes)
	assert.InDelta(t, saved, r.Totals.Removable.PerMonth, 1e-6, "each node counts once")
	ids := map[string]bool{}
	for _, b := range r.Blockers {
		assert.False(t, ids[b.ID], "two blockers with one ID")
		ids[b.ID] = true
		assert.NotEmpty(t, b.Message)
		assert.LessOrEqual(t, b.Alone.Nodes, b.Nodes)
		assert.LessOrEqual(t, b.Together.Nodes, b.Nodes)
		assert.Equal(t, b.Reason == "", b.Alone.Nodes > b.Alone.WithoutPrice, "%s: %s", b.Object, b.Reason)
		assert.Equal(t, b.Reason == ReasonOtherBlockers, b.OtherBlockerCount > 0)
		if b.Effect != Blocks {
			assert.Zero(t, b.Alone.Nodes, "%s", b.Object)
		} else {
			assert.NotNil(t, b.Fix, "%s", b.Object)
		}
	}
	for _, n := range r.Nodes {
		for _, ref := range n.Blockers {
			assert.True(t, ids[ref.ID])
		}
	}
}

func (r *Report) node(t testing.TB, name string) Node {
	t.Helper()
	for _, n := range r.Nodes {
		if n.Name == name {
			return n
		}
	}
	require.Fail(t, "no node "+name)
	return Node{}
}

// codes are the blockers of a node with their effects, such as "localStorage blocks".
func (n Node) codes() []string {
	out := make([]string, 0, len(n.Blockers))
	for _, b := range n.Blockers {
		out = append(out, string(b.Code)+" "+string(b.Effect))
	}
	return out
}

func (r *Report) blocker(t testing.TB, code Code) Blocker {
	t.Helper()
	for _, b := range r.Blockers {
		if b.Code == code {
			return b
		}
	}
	require.Fail(t, "no blocker "+string(code))
	return Blocker{}
}

func aNode(name string, change ...func(*corev1.Node)) corev1.Node {
	n := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: ago(72 * time.Hour), Annotations: map[string]string{}, Labels: map[string]string{
			corev1.LabelHostname: name, corev1.LabelInstanceTypeStable: "m7i.xlarge", corev1.LabelTopologyRegion: "us-east-1", corev1.LabelTopologyZone: "us-east-1a",
		}},
		Spec: corev1.NodeSpec{ProviderID: "aws:///us-east-1a/i-" + name},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{"cpu": resource.MustParse("4"), "memory": resource.MustParse("16Gi"), "pods": resource.MustParse("58")},
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	for _, fn := range change {
		fn(&n)
	}
	return n
}

func inPool(n *corev1.Node) { n.Labels["karpenter.sh/nodepool"] = "batch" }

func nodeLabel(k, v string) func(*corev1.Node) {
	return func(n *corev1.Node) { n.Labels[k] = v }
}

func nodeNote(k, v string) func(*corev1.Node) {
	return func(n *corev1.Node) { n.Annotations[k] = v }
}

func taint(key string) func(*corev1.Node) {
	return func(n *corev1.Node) {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: key, Effect: corev1.TaintEffectNoSchedule})
	}
}

func allocatable(name corev1.ResourceName, amount string) func(*corev1.Node) {
	return func(n *corev1.Node) { n.Status.Allocatable[name] = resource.MustParse(amount) }
}

// aPod is a pod of a Deployment with the name of the pod.
func aPod(name, node string, change ...func(*corev1.Pod)) corev1.Pod {
	p := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "shop", Name: name, CreationTimestamp: ago(48 * time.Hour), Annotations: map[string]string{}, Labels: map[string]string{"app": name},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: name + "-5d9", Controller: ptr(true)}},
		},
		Spec: corev1.PodSpec{
			NodeName: node, SchedulerName: "default-scheduler", Priority: ptr(int32(0)),
			Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("1Gi")},
			}}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, StartTime: ptr(ago(48 * time.Hour)),
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	for _, fn := range change {
		fn(&p)
	}
	return p
}

func note(k, v string) func(*corev1.Pod) { return func(p *corev1.Pod) { p.Annotations[k] = v } }

func app(name string) func(*corev1.Pod) { return func(p *corev1.Pod) { p.Labels["app"] = name } }

func requests(name corev1.ResourceName, amount string) func(*corev1.Pod) {
	return func(p *corev1.Pod) { p.Spec.Containers[0].Resources.Requests[name] = resource.MustParse(amount) }
}

func owned(apiVersion, kind, name string) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		p.OwnerReferences = []metav1.OwnerReference{{APIVersion: apiVersion, Kind: kind, Name: name, Controller: ptr(true)}}
	}
}

func bare(p *corev1.Pod)   { p.OwnerReferences = nil }
func static(p *corev1.Pod) { bare(p); p.Annotations[corev1.MirrorPodAnnotationKey] = "x" }

func started(d time.Duration) func(*corev1.Pod) {
	return func(p *corev1.Pod) { p.CreationTimestamp, p.Status.StartTime = ago(d), ptr(ago(d)) }
}

func in(namespace string) func(*corev1.Pod) { return func(p *corev1.Pod) { p.Namespace = namespace } }

func notReady(p *corev1.Pod) { p.Status.Conditions[0].Status = corev1.ConditionFalse }

func stopping(p *corev1.Pod) { p.DeletionTimestamp = ptr(metav1.NewTime(now.Add(20 * time.Second))) }

func selects(k, v string) func(*corev1.Pod) {
	return func(p *corev1.Pod) { p.Spec.NodeSelector = map[string]string{k: v} }
}

func volume(name string, source corev1.VolumeSource) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: name, VolumeSource: source})
	}
}

func mounts(claim string) func(*corev1.Pod) {
	return volume(claim, corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}})
}

// aPDB is a budget for the pods with this app that allows no disruption.
func aPDB(app string, expected, desired, healthy int32, change ...func(*policyv1.PodDisruptionBudget)) policyv1.PodDisruptionBudget {
	b := policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: app, CreationTimestamp: ago(48 * time.Hour)},
		Spec:       policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}}, MinAvailable: ptr(intstr.FromInt32(desired))},
		Status:     policyv1.PodDisruptionBudgetStatus{ExpectedPods: expected, DesiredHealthy: desired, CurrentHealthy: healthy, DisruptionsAllowed: max(0, healthy-desired)},
	}
	for _, fn := range change {
		fn(&b)
	}
	return b
}

func aPool(name string, disruption map[string]any, spec ...map[string]any) unstructured.Unstructured {
	all := map[string]any{"disruption": disruption}
	for _, m := range spec {
		for k, v := range m {
			all[k] = v
		}
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "karpenter.sh/v1", "kind": "NodePool", "metadata": map[string]any{"name": name}, "spec": all,
	}}
}

func karpenterDeployment(version string) appsv1.Deployment {
	return deployment("karpenter", "public.ecr.aws/karpenter/controller:"+version)
}

func caDeployment(version string, args ...string) appsv1.Deployment {
	return deployment("cluster-autoscaler", "registry.k8s.io/autoscaling/cluster-autoscaler:v"+version, args...)
}

func deployment(name, image string, args ...string) appsv1.Deployment {
	return appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: name},
		Spec:       appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: name, Image: image, Args: args}}}}},
	}
}

func caStatus(groups ...string) *corev1.ConfigMap {
	text := fmt.Sprintf("time: %q\nnodeGroups:\n", now.Format("2006-01-02 15:04:05.999999999 -0700 MST"))
	for _, g := range groups {
		text += g
	}
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cluster-autoscaler-status"}, Data: map[string]string{"status": text}}
}

func aGroup(name string, minimum, target int) string {
	return fmt.Sprintf("- name: %s\n  health:\n    cloudProviderTarget: %d\n    minSize: %d\n    maxSize: 10\n", name, target, minimum)
}

// karpenterWorld has the node a, on which the pods are, and b with room, which no
// autoscaler removes.
func karpenterWorld(pods ...corev1.Pod) *world {
	return &world{
		nodes: []corev1.Node{aNode("a", inPool), aNode("b")},
		pods:  pods, pools: []unstructured.Unstructured{aPool("batch", map[string]any{"consolidateAfter": "1m", "consolidationPolicy": "WhenEmptyOrUnderutilized"})},
		deployments: []appsv1.Deployment{karpenterDeployment("1.16.0")},
		opts:        Options{Prices: unitPrices()},
	}
}

// inGroup puts a node in the group of webGroup, which can get smaller.
func inGroup(n *corev1.Node) { nodeLabel("eks.amazonaws.com/nodegroup", "web")(n) }

func webGroup() *corev1.ConfigMap { return caStatus(aGroup("eks-web"+uid, 0, 5)) }

// caWorld is the same for the Cluster Autoscaler, which doesn't remove b.
func caWorld(pods ...corev1.Pod) *world {
	return &world{
		nodes: []corev1.Node{aNode("a", inGroup), aNode("b", inGroup, nodeNote("cluster-autoscaler.kubernetes.io/scale-down-disabled", "true"))},
		pods:  pods, deployments: []appsv1.Deployment{caDeployment("1.35.0")}, status: webGroup(), opts: Options{Prices: unitPrices()},
	}
}
