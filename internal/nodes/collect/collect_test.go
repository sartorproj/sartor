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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/nodes"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
)

var created = metav1.NewTime(time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC))

const secret = "hunter2"

func ptr[T any](v T) *T { return &v }

// pod returns a running pod of the Deployment web on the node a, with a secret
// wherever one can be.
func pod(name string, change ...func(*corev1.Pod)) corev1.Pod {
	p := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "shop", Name: name, CreationTimestamp: created,
			Labels:      map[string]string{"app": "web", "pod-template-hash": "5d9", "note": secret},
			Annotations: map[string]string{"example.com/password": secret, "kubectl.kubernetes.io/last-applied-configuration": secret},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-5d9", Controller: ptr(true),
			}},
		},
		Spec: corev1.PodSpec{
			NodeName: "a", SchedulerName: "default-scheduler", Priority: ptr(int32(0)),
			Containers: []corev1.Container{{
				Name: "app", Image: "registry.example.com/" + secret, Command: []string{secret}, Args: []string{"--password=" + secret},
				Env: []corev1.EnvVar{{Name: "PASSWORD", Value: secret}}, WorkingDir: secret,
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{"cpu": resource.MustParse("250m"), "memory": resource.MustParse("1Gi")}},
			}},
			Volumes: []corev1.Volume{
				{Name: "config", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret}}},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, StartTime: &created, Message: secret,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	for _, fn := range change {
		fn(&p)
	}
	return p
}

func node(name string, change ...func(*corev1.Node)) corev1.Node {
	n := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, CreationTimestamp: created,
			Labels:      map[string]string{corev1.LabelHostname: name, corev1.LabelInstanceTypeStable: "m7i.xlarge", "example.com/owner": secret},
			Annotations: map[string]string{"example.com/password": secret},
		},
		Spec: corev1.NodeSpec{ProviderID: "aws:///eu-west-1a/i-" + secret},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{"cpu": resource.MustParse("3920m"), "memory": resource.MustParse("14Gi"), "pods": resource.MustParse("58")},
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	for _, fn := range change {
		fn(&n)
	}
	return n
}

func reader(t testing.TB, api *collecttest.API) *Reader {
	t.Helper()
	r, err := NewReader(api.Config())
	require.NoError(t, err)
	return r
}

// read returns what the agent sends about the cluster.
func read(t testing.TB, api *collecttest.API) (*agentv1.NodeFacts, *nodes.Snapshot) {
	t.Helper()
	r := reader(t, api)
	s, err := r.Read(t.Context(), r.Check(t.Context()))
	require.NoError(t, err)
	require.NotNil(t, s)
	f, err := nodes.Decode(s.Data)
	require.NoError(t, err)
	assert.NotContains(t, fmt.Sprint(f), secret)
	return f, s
}

func byName(t testing.TB, f *agentv1.NodeFacts, name string) (*agentv1.NodePod, *agentv1.PodShape) {
	t.Helper()
	for _, p := range f.GetPods() {
		if p.GetName() == name {
			return p, f.GetShapes()[p.GetShape()-1]
		}
	}
	require.Fail(t, "no pod", name)
	return nil, nil
}

func serveBudgets(api *collecttest.API, items ...policyv1.PodDisruptionBudget) {
	api.Serve("poddisruptionbudgets", collecttest.Of(func(l []policyv1.PodDisruptionBudget) runtime.Object {
		return &policyv1.PodDisruptionBudgetList{Items: l}
	}, items...))
}

func serveDeployments(api *collecttest.API, items ...appsv1.Deployment) {
	api.Serve("deployments", collecttest.Of(func(l []appsv1.Deployment) runtime.Object { return &appsv1.DeploymentList{Items: l} }, items...))
}

func TestRead(t *testing.T) {
	api := collecttest.New(t)
	api.Nodes(node("b"), node("a", func(n *corev1.Node) {
		n.Annotations["karpenter.sh/do-not-disrupt"] = "true"
		n.Spec.Unschedulable = true
		n.Spec.Taints = []corev1.Taint{{Key: "team", Value: "x", Effect: corev1.TaintEffectNoSchedule}}
	}))
	api.Pods(pod("web-1"), pod("web-2", func(p *corev1.Pod) { p.Spec.NodeName = "gone" }),
		pod("waiting", func(p *corev1.Pod) { p.Spec.NodeName, p.Status = "", corev1.PodStatus{Phase: corev1.PodPending} }),
		pod("gated", func(p *corev1.Pod) {
			p.Spec.NodeName, p.Status = "", corev1.PodStatus{Phase: corev1.PodPending}
			p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "x"}}
		}),
		pod("stopping", func(p *corev1.Pod) { p.DeletionTimestamp = &created }),
		pod("done", func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded }),
		pod("evicted", func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }),
	)
	began := time.Now()
	f, s := read(t, api)
	assert.False(t, s.Partial)
	assert.WithinRange(t, s.CollectedAt, began, time.Now())
	assert.Empty(t, f.GetMissing())
	require.Len(t, f.GetNodes(), 3)
	require.Len(t, f.GetPods(), 5, "those that have finished hold nothing up")
	assert.Len(t, f.GetShapes(), 1, "all are the same")

	one, shape := byName(t, f, "web-1")
	a := f.GetNodes()[one.GetNode()-1]
	assert.Equal(t, "a", a.GetName())
	assert.Equal(t, map[string]string{corev1.LabelHostname: "a", corev1.LabelInstanceTypeStable: "m7i.xlarge"}, a.GetLabels())
	assert.Equal(t, map[string]int64{"cpu": 3920, "memory": 14 << 30, "pods": 58}, a.GetAllocatable())
	assert.Equal(t, map[string]string{"karpenter.sh/do-not-disrupt": "true"}, a.GetAnnotations())
	assert.Equal(t, "aws", a.GetProvider())
	assert.True(t, a.GetReady() && a.GetCordoned() && !a.GetUnknown() && !a.GetDeleting())
	assert.Equal(t, "team", a.GetTaints()[0].GetKey())
	assert.Equal(t, created.Unix(), a.GetCreated())

	assert.Equal(t, agentv1.PodPhase_POD_PHASE_RUNNING, one.GetPhase())
	assert.True(t, one.GetReady() && !one.GetStatic() && !one.GetGated())
	assert.Equal(t, []int64{created.Unix(), created.Unix(), 0}, []int64{one.GetStarted(), one.GetCreated(), one.GetDeleted()})
	assert.Equal(t, map[string]int64{"cpu": 250, "memory": 1 << 30}, shape.GetRequests())
	assert.Empty(t, shape.GetAnnotations())
	owner := f.GetOwners()[one.GetOwner()-1]
	assert.Equal(t, []string{"ReplicaSet", "web-5d9", "Deployment", "web"},
		[]string{owner.GetKind(), owner.GetName(), owner.GetWorkloadKind(), owner.GetWorkloadName()})

	two, _ := byName(t, f, "web-2")
	assert.Equal(t, "gone", f.GetNodes()[two.GetNode()-1].GetName())
	assert.True(t, f.GetNodes()[two.GetNode()-1].GetUnknown(), "its node wasn't in the list")
	waiting, _ := byName(t, f, "waiting")
	assert.Zero(t, waiting.GetNode())
	assert.Zero(t, waiting.GetStarted())
	assert.Equal(t, agentv1.PodPhase_POD_PHASE_PENDING, waiting.GetPhase())
	gated, _ := byName(t, f, "gated")
	assert.True(t, gated.GetGated())
	stopping, _ := byName(t, f, "stopping")
	assert.Equal(t, created.Unix(), stopping.GetDeleted())
}

func TestRead_Shapes(t *testing.T) {
	api := collecttest.New(t)
	api.Nodes(node("a", func(n *corev1.Node) {
		for _, k := range []string{"selected", "required", "preferred", "rack", "type"} {
			n.Labels[k] = "1"
		}
	}), node("virtual", func(n *corev1.Node) { n.Labels["type"] = "virtual-kubelet" }))
	always := corev1.ContainerRestartPolicyAlways
	daemon := func(name string) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.OwnerReferences[0].Kind, p.OwnerReferences[0].Name = "DaemonSet", "logs"
			p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: "In", Values: []string{name}}}}},
			}}}
		}
	}
	api.Pods(
		pod("daemon-a", daemon("a")), pod("daemon-b", daemon("b")),
		pod("annotated", func(p *corev1.Pod) {
			p.Annotations["karpenter.sh/do-not-disrupt"] = "4h"
			p.Annotations["karpenter.sh/do-not-evict"] = "true"
			p.Annotations["cluster-autoscaler.kubernetes.io/safe-to-evict"] = "on-completion"
			p.Annotations["cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes"] = strings.Repeat("x", 2*maxAnnotation)
		}),
		pod("placed", func(p *corev1.Pod) {
			p.Spec.NodeSelector = map[string]string{"selected": "1"}
			p.Spec.Tolerations = []corev1.Toleration{{Key: "team", Operator: "Exists", Effect: "NoSchedule"}}
			p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "required", Operator: "NotIn", Values: []string{"2"}}}},
				}},
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: 1, Preference: corev1.NodeSelectorTerm{
					MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "preferred", Operator: "Exists"}},
				}}},
			}}
		}),
		pod("spread", func(p *corev1.Pod) {
			p.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{
				{MaxSkew: 1, TopologyKey: "rack", WhenUnsatisfiable: corev1.DoNotSchedule, MinDomains: ptr(int32(3)),
					LabelSelector:    &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
					MatchLabelKeys:   []string{"pod-template-hash", "missing"},
					NodeTaintsPolicy: ptr(corev1.NodeInclusionPolicyHonor), NodeAffinityPolicy: ptr(corev1.NodeInclusionPolicyIgnore)},
				{MaxSkew: 1, TopologyKey: "preferred", WhenUnsatisfiable: corev1.ScheduleAnyway},
			}
		}),
		pod("other-version", func(p *corev1.Pod) { p.Labels["pod-template-hash"] = "777" }),
		pod("special", func(p *corev1.Pod) {
			p.Spec.Priority, p.Spec.RuntimeClassName, p.Spec.SchedulerName = ptr(int32(-20)), ptr("gvisor"), "other"
			p.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu"}}
			p.Spec.Overhead = corev1.ResourceList{"cpu": resource.MustParse("50m")}
			p.Spec.InitContainers = []corev1.Container{
				{Name: "sidecar", RestartPolicy: &always, Ports: []corev1.ContainerPort{{HostPort: 9000, Protocol: "TCP"}},
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{"cpu": resource.MustParse("100m")}}},
				{Name: "setup", Ports: []corev1.ContainerPort{{HostPort: 9001}},
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{"cpu": resource.MustParse("1")}}},
			}
			p.Spec.Containers[0].Ports = []corev1.ContainerPort{{HostPort: 80, Protocol: "TCP", HostIP: "127.0.0.1"}, {ContainerPort: 8080}}
			p.Spec.Volumes = append(p.Spec.Volumes,
				corev1.Volume{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				corev1.Volume{Name: "shm", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
				corev1.Volume{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/" + secret}}},
				corev1.Volume{Name: "disk", VolumeSource: corev1.VolumeSource{GCEPersistentDisk: &corev1.GCEPersistentDiskVolumeSource{PDName: secret}}},
			)
		}),
		pod("static", func(p *corev1.Pod) {
			p.Annotations[corev1.MirrorPodAnnotationKey] = secret
			p.OwnerReferences[0].Kind, p.OwnerReferences[0].Name = "Node", "a"
		}),
	)
	f, _ := read(t, api)

	a, shape := byName(t, f, "daemon-a")
	b, _ := byName(t, f, "daemon-b")
	assert.Equal(t, a.GetShape(), b.GetShape(), "the node of each one doesn't make it different")
	assert.Empty(t, shape.GetNodeAffinity())

	_, shape = byName(t, f, "annotated")
	assert.Equal(t, "4h", shape.GetAnnotations()["karpenter.sh/do-not-disrupt"])
	assert.Equal(t, "true", shape.GetAnnotations()["karpenter.sh/do-not-evict"])
	assert.Equal(t, "on-completion", shape.GetAnnotations()["cluster-autoscaler.kubernetes.io/safe-to-evict"])
	assert.Len(t, shape.GetAnnotations()["cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes"], maxAnnotation)

	_, shape = byName(t, f, "placed")
	assert.Equal(t, map[string]string{"selected": "1"}, shape.GetNodeSelector())
	assert.Equal(t, "NotIn", shape.GetNodeAffinity()[0].GetLabels()[0].GetOperator())
	assert.Equal(t, "Exists", shape.GetTolerations()[0].GetOperator())
	assert.True(t, shape.GetPreferences())
	labels := f.GetNodes()[a.GetNode()-1].GetLabels()
	for k, want := range map[string]bool{"selected": true, "required": true, "rack": true, "preferred": false, "type": false} {
		assert.Equal(t, want, labels[k] != "", k)
	}
	for _, n := range f.GetNodes() {
		if n.GetName() == "virtual" {
			assert.Equal(t, "virtual-kubelet", n.GetLabels()["type"])
		}
	}

	spread, shape := byName(t, f, "spread")
	require.Len(t, shape.GetSpread(), 1)
	s := shape.GetSpread()[0]
	assert.True(t, shape.GetPreferences() && s.GetIgnoreNodeAffinity() && s.GetHonorNodeTaints())
	assert.Equal(t, int32(3), s.GetMinDomains())
	assert.Equal(t, []int32{spread.GetLabelGroup()}, f.GetSelectors()[s.GetSelector()-1].GetLabelGroups(), "not those of the other version")

	special, shape := byName(t, f, "special")
	assert.NotNil(t, special)
	assert.Equal(t, int64(1150), shape.GetRequests()["cpu"], "the init container with the sidecar, and the overhead")
	assert.Equal(t, int32(-20), shape.GetPriority())
	assert.Equal(t, []string{"gvisor", "other"}, []string{shape.GetRuntimeClass(), shape.GetScheduler()})
	assert.True(t, shape.GetResourceClaims() && shape.GetInlineDisks())
	require.Len(t, shape.GetHostPorts(), 2)
	assert.Equal(t, []int32{9000, 80}, []int32{shape.GetHostPorts()[0].GetPort(), shape.GetHostPorts()[1].GetPort()})
	kinds := map[string]agentv1.LocalVolumeKind{}
	for _, v := range shape.GetLocalVolumes() {
		kinds[v.GetName()] = v.GetKind()
	}
	assert.Equal(t, map[string]agentv1.LocalVolumeKind{
		"cache": agentv1.LocalVolumeKind_LOCAL_VOLUME_KIND_EMPTY_DIR, "shm": agentv1.LocalVolumeKind_LOCAL_VOLUME_KIND_MEMORY,
		"host": agentv1.LocalVolumeKind_LOCAL_VOLUME_KIND_HOST_PATH,
	}, kinds)

	static, _ := byName(t, f, "static")
	assert.True(t, static.GetStatic())
	assert.Zero(t, static.GetOwner())
}

func TestRead_PodAffinity(t *testing.T) {
	api := collecttest.New(t)
	api.Nodes(node("a"))
	term := func(selector *metav1.LabelSelector, namespaceSelector *metav1.LabelSelector, namespaces ...string) corev1.PodAffinityTerm {
		return corev1.PodAffinityTerm{LabelSelector: selector, NamespaceSelector: namespaceSelector, Namespaces: namespaces, TopologyKey: corev1.LabelHostname}
	}
	web, all := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}, &metav1.LabelSelector{}
	in := func(namespace string) func(*corev1.Pod) { return func(p *corev1.Pod) { p.Namespace = namespace } }
	named := &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: "bank"}}
	api.Pods(pod("shop", func(p *corev1.Pod) {
		p.Spec.Affinity = &corev1.Affinity{
			PodAffinity: &corev1.PodAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{Weight: 1, PodAffinityTerm: term(all, nil)}}},
			PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
				term(web, nil), term(web, nil, "bank"), term(web, all), term(web, named, "shop"), term(all, nil), term(nil, all),
				term(web, &metav1.LabelSelector{MatchLabels: map[string]string{"team": "x"}}, "bank"),
				term(web, nil), // the same as the first
			}},
		}
	}), pod("bank", in("bank")), pod("other", in("other")), pod("db", func(p *corev1.Pod) { p.Labels = nil }))
	f, _ := read(t, api)
	group := func(name string) int32 {
		p, _ := byName(t, f, name)
		return p.GetLabelGroup()
	}
	_, shape := byName(t, f, "shop")
	assert.True(t, shape.GetPreferences())
	assert.Empty(t, shape.GetPodAffinity())
	require.Len(t, shape.GetPodAntiAffinity(), 8)
	assert.Equal(t, shape.GetPodAntiAffinity()[0].GetSelector(), shape.GetPodAntiAffinity()[7].GetSelector())
	require.Len(t, f.GetSelectors(), 7)
	for i, want := range [][]int32{
		{group("shop")}, {group("bank")}, {group("shop"), group("bank"), group("other")}, {group("shop"), group("bank")},
		{group("shop"), group("db")}, {}, {group("bank")},
	} {
		s := f.GetSelectors()[shape.GetPodAntiAffinity()[i].GetSelector()-1]
		assert.ElementsMatch(t, want, s.GetLabelGroups(), i)
		assert.Equal(t, i == 6, s.GetUnknown(), "the agent doesn't know the labels of namespaces: %d", i)
	}
}

func TestRead_Budgets(t *testing.T) {
	budget := func(name string, change func(*policyv1.PodDisruptionBudget)) policyv1.PodDisruptionBudget {
		b := policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, Generation: 2, CreationTimestamp: created},
			Spec:       policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}},
			Status:     policyv1.PodDisruptionBudgetStatus{ObservedGeneration: 2, ExpectedPods: 2, DesiredHealthy: 2, CurrentHealthy: 2},
		}
		change(&b)
		return b
	}
	api := collecttest.New(t)
	api.Nodes(node("a"))
	api.Pods(pod("web"), pod("api", func(p *corev1.Pod) { p.Labels = map[string]string{"app": "api"} }), pod("bank", func(p *corev1.Pod) { p.Namespace = "bank" }))
	serveBudgets(api,
		budget("web", func(b *policyv1.PodDisruptionBudget) { b.Spec.MinAvailable = ptr(intstr.FromString("100%")) }),
		budget("all", func(b *policyv1.PodDisruptionBudget) {
			b.Spec.Selector, b.Spec.UnhealthyPodEvictionPolicy = &metav1.LabelSelector{}, ptr(policyv1.AlwaysAllow)
		}),
		budget("nothing", func(b *policyv1.PodDisruptionBudget) { b.Spec.Selector = nil }),
		budget("stale", func(b *policyv1.PodDisruptionBudget) {
			b.Spec.Selector.MatchLabels["app"], b.Status.ObservedGeneration = "none", 1
		}),
		budget("broken", func(b *policyv1.PodDisruptionBudget) {
			b.Spec.Selector.MatchLabels["app"] = "api"
			b.Status.Conditions = []metav1.Condition{{Type: policyv1.DisruptionAllowedCondition, Status: metav1.ConditionFalse, Reason: policyv1.SyncFailedReason, Message: secret}}
		}),
		budget("invalid", func(b *policyv1.PodDisruptionBudget) {
			b.Spec.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "?"}}}
		}),
	)
	f, _ := read(t, api)
	names := func(pod string) (out []string) {
		p, _ := byName(t, f, pod)
		for _, n := range p.GetBudgets() {
			out = append(out, f.GetBudgets()[n-1].GetName())
		}
		return out
	}
	assert.Equal(t, []string{"web", "all"}, names("web"))
	assert.Equal(t, []string{"all", "broken"}, names("api"))
	assert.Empty(t, names("bank"))
	require.Len(t, f.GetBudgets(), 6)
	assert.Equal(t, []int32{0, 2, 2, 2}, []int32{
		f.GetBudgets()[0].GetDisruptionsAllowed(), f.GetBudgets()[0].GetCurrentHealthy(), f.GetBudgets()[0].GetDesiredHealthy(), f.GetBudgets()[0].GetExpectedPods(),
	})
	for i, b := range f.GetBudgets() {
		assert.Equal(t, []bool{i == 1, i == 3, i == 4}, []bool{b.GetAlwaysAllowUnhealthy(), b.GetStale(), b.GetSyncFailed()}, b.GetName())
	}
}

func TestRead_Volumes(t *testing.T) {
	api := collecttest.New(t)
	api.Nodes(node("a", func(n *corev1.Node) { n.Labels["topology.example.com/zone"] = "1" }))
	mounts := func(p *corev1.Pod) {
		for _, name := range []string{"csi", "local", "old", "waiting", "gone", "lost"} {
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name},
			}})
		}
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "scratch", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{}}})
	}
	api.Pods(pod("web", mounts), pod("web-2", mounts))
	claim := func(name string) corev1.PersistentVolumeClaim {
		return corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, Annotations: map[string]string{"a": secret}},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-" + name}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
	}
	waiting := claim("waiting")
	waiting.Spec.VolumeName, waiting.Status.Phase = "", corev1.ClaimPending
	api.Serve("persistentvolumeclaims", collecttest.Of(func(l []corev1.PersistentVolumeClaim) runtime.Object {
		return &corev1.PersistentVolumeClaimList{Items: l}
	}, claim("unused"), claim("csi"), claim("local"), claim("old"), waiting, claim("lost"), claim("web-scratch")))
	volume := func(name string, source corev1.PersistentVolumeSource, affinity string) corev1.PersistentVolume {
		v := corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-" + name, Labels: map[string]string{corev1.LabelTopologyZone: "eu-west-1a", "x": secret}},
			Spec:       corev1.PersistentVolumeSpec{PersistentVolumeSource: source},
		}
		if affinity != "" {
			v.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: affinity, Operator: "In", Values: []string{"1"}}},
			}}}}
		}
		return v
	}
	api.Serve("persistentvolumes", collecttest.Of(func(l []corev1.PersistentVolume) runtime.Object { return &corev1.PersistentVolumeList{Items: l} },
		volume("unused", corev1.PersistentVolumeSource{}, "unused"),
		volume("csi", corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "ebs.csi.aws.com", VolumeHandle: secret}}, "topology.example.com/zone"),
		volume("local", corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/" + secret}}, corev1.LabelHostname),
		volume("old", corev1.PersistentVolumeSource{GCEPersistentDisk: &corev1.GCEPersistentDiskVolumeSource{PDName: secret}}, ""),
		volume("web-scratch", corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: secret}}, ""),
	))
	api.Serve("csinodes", collecttest.Of(func(l []storagev1.CSINode) runtime.Object { return &storagev1.CSINodeList{Items: l} }, storagev1.CSINode{
		ObjectMeta: metav1.ObjectMeta{Name: "a"},
		Spec: storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{
			{Name: "ebs.csi.aws.com", NodeID: secret, Allocatable: &storagev1.VolumeNodeResources{Count: ptr(int32(25))}}, {Name: "efs.csi.aws.com"},
		}},
	}))
	f, _ := read(t, api)
	p, _ := byName(t, f, "web")
	got := map[string]*agentv1.VolumeClaim{}
	for _, n := range p.GetClaims() {
		got[f.GetClaims()[n-1].GetName()] = f.GetClaims()[n-1]
	}
	require.Len(t, got, 7)
	assert.Len(t, f.GetClaims(), 8, "both pods have the same ones but for their own, and nobody has the other one")
	assert.True(t, got["csi"].GetBound() && !got["csi"].GetLocal() && !got["csi"].GetUnknown())
	assert.Equal(t, "ebs.csi.aws.com", got["csi"].GetDriver())
	assert.Equal(t, map[string]string{corev1.LabelTopologyZone: "eu-west-1a"}, got["csi"].GetTopology())
	assert.Equal(t, "topology.example.com/zone", got["csi"].GetNodeAffinity()[0].GetLabels()[0].GetKey())
	assert.True(t, got["local"].GetLocal() && got["web-scratch"].GetLocal())
	assert.Equal(t, "pd.csi.storage.gke.io", got["old"].GetDriver())
	assert.True(t, !got["waiting"].GetBound() && !got["waiting"].GetUnknown())
	assert.True(t, got["gone"].GetUnknown() && got["lost"].GetUnknown() && got["lost"].GetBound())
	assert.Equal(t, map[string]int32{"ebs.csi.aws.com": 25}, f.GetNodes()[0].GetVolumeLimits())
	assert.Equal(t, "1", f.GetNodes()[0].GetLabels()["topology.example.com/zone"])
	assert.NotContains(t, f.GetNodes()[0].GetLabels(), "unused")
}

func TestRead_Owners(t *testing.T) {
	minute := created.Unix() / 60
	owned := func(apiVersion, kind, name string, labels map[string]string) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Labels = labels
			p.OwnerReferences[0].APIVersion, p.OwnerReferences[0].Kind, p.OwnerReferences[0].Name = apiVersion, kind, name
		}
	}
	for name, tt := range map[string]struct {
		change func(*corev1.Pod)
		want   string
	}{
		"rollout":         {owned("apps/v1", "ReplicaSet", "web-abc", map[string]string{"rollouts-pod-template-hash": "abc"}), "argoproj.io/Rollout/web"},
		"own replica set": {owned("apps/v1", "ReplicaSet", "web-abc", nil), "apps/ReplicaSet/web-abc"},
		"stateful set":    {owned("apps/v1", "StatefulSet", "db", nil), "apps/StatefulSet/db"},
		"cron job":        {owned("batch/v1", "Job", fmt.Sprintf("report-%d", minute), nil), "batch/CronJob/report"},
		"job with a date": {owned("batch/v1", "Job", "report-20260504", nil), "batch/Job/report-20260504"},
		"job":             {owned("batch/v1", "Job", "migrate", nil), "batch/Job/migrate"},
		"old core kind":   {owned("v1", "ReplicationController", "web", nil), "/ReplicationController/web"},
		"operator":        {owned("example.com/v1", "Cache", "x", nil), "example.com/Cache/x"},
		"nobody":          {func(p *corev1.Pod) { p.OwnerReferences = nil }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBuilder()
			p := pod("x", tt.change)
			b.addPod(&p)
			got := ""
			if n := b.piece.GetPods()[0].GetOwner(); n > 0 {
				o := b.piece.GetOwners()[n-1]
				got = o.GetWorkloadGroup() + "/" + o.GetWorkloadKind() + "/" + o.GetWorkloadName()
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func autoscalerDeployment(change func(*corev1.Container)) appsv1.Deployment {
	c := corev1.Container{
		Name: "x", Image: "registry.k8s.io/autoscaling/cluster-autoscaler:v1.32.1@sha256:abc", Command: []string{"./cluster-autoscaler"},
		Env: []corev1.EnvVar{{Name: "TOKEN", Value: secret}},
	}
	change(&c)
	return appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "autoscaler"},
		Spec:       appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "other"}, c}}}},
	}
}

func TestNewAutoscaler(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*corev1.Container)
		want   *agentv1.ClusterAutoscaler
	}{
		"defaults": {func(*corev1.Container) {}, &agentv1.ClusterAutoscaler{}},
		"flags": {func(c *corev1.Container) {
			c.Args = []string{
				"--cloud-provider=aws", "--skip-nodes-with-local-storage=false", "--skip-nodes-with-system-pods", "--scale_down_utilization_threshold=0.7",
				"--scale-down-gpu-utilization-threshold", "0.4", "-ignore-daemonsets-utilization=TRUE", "--min-replica-count=2",
				"--blocking-system-pod-distruption-timeout=90m", "--expendable-pods-priority-cutoff=-5", "--scale-down-enabled=true",
				"--skip-nodes-with-custom-controller-pods=false", "--nodes=1:10:" + secret,
			}
		}, &agentv1.ClusterAutoscaler{
			CloudProvider: "aws", SkipNodesWithLocalStorage: ptr(false), SkipNodesWithSystemPods: ptr(true), UtilizationThreshold: ptr(0.7),
			GpuUtilizationThreshold: ptr(0.4), IgnoreDaemonsetsUtilization: ptr(true), MinReplicaCount: ptr(int32(2)), SystemPodTimeoutSeconds: ptr(int64(5400)),
			ExpendablePriorityCutoff: ptr(int32(-5)), ScaleDownEnabled: ptr(true), SkipNodesWithCustomControllerPods: ptr(false),
		}},
		"shell": {func(c *corev1.Container) {
			c.Command = []string{"/bin/sh", "-c", "exec ./cluster-autoscaler --cloud-provider=gce \\\n --skip-nodes-with-local-storage='false' --password=" + secret + " 2>&1"}
			c.Image = "example.com/mirror/autoscaler"
		}, &agentv1.ClusterAutoscaler{CloudProvider: "gce", SkipNodesWithLocalStorage: ptr(false)}},
		"unreadable": {func(c *corev1.Container) {
			c.Args = []string{"--scale-down-utilization-threshold=$(THRESHOLD)", "--min-replica-count=many", "--blocking-system-pod-distruption-timeout"}
		}, &agentv1.ClusterAutoscaler{Unreadable: []string{
			"scale-down-utilization-threshold", "min-replica-count", "blocking-system-pod-distruption-timeout",
		}}},
		"twice": {func(c *corev1.Container) {
			c.Args = []string{
				"--scale-down-enabled=$(ENABLED)", "--scale-down-enabled=false", "--min-replica-count=2", "--min-replica-count=$(COUNT)",
				"--cloud-provider=aws", "--cloud-provider=$(PROVIDER)",
			}
		}, &agentv1.ClusterAutoscaler{ScaleDownEnabled: ptr(false), Unreadable: []string{"min-replica-count", "cloud-provider"}}},
	} {
		t.Run(name, func(t *testing.T) {
			d := autoscalerDeployment(tt.change)
			got := newAutoscaler(&d)
			require.NotNil(t, got)
			assert.Equal(t, "autoscaler", got.facts.GetName())
			assert.NotContains(t, got.facts.String(), secret)
			if name != "shell" {
				assert.Equal(t, "1.32.1", got.facts.GetVersion())
			}
			got.facts.Namespace, got.facts.Name, got.facts.Version = "", "", ""
			assert.Equal(t, tt.want.String(), got.facts.String())
		})
	}
	d := autoscalerDeployment(func(*corev1.Container) {})
	d.Spec.Replicas = ptr(int32(0))
	assert.Nil(t, newAutoscaler(&d), "it is off")
	d = autoscalerDeployment(func(c *corev1.Container) {
		c.Command, c.Image = nil, "registry.k8s.io/cpa/cluster-proportional-autoscaler:1.8"
	})
	assert.Nil(t, newAutoscaler(&d))
}

const newStatus = `time: 2026-05-04 12:00:00.123456789 +0000 UTC
autoscalerStatus: Running
clusterWide: {health: {status: Healthy}}
nodeGroups:
- name: https://www.googleapis.com/compute/v1/projects/hunter2/zones/europe-west1-b/instanceGroups/gke-shop-batch-1-grp
  health:
    status: Healthy
    nodeCounts: {registered: {total: 3, ready: 3, notStarted: 0}, longUnregistered: 0, unregistered: 0}
    cloudProviderTarget: 3
    minSize: 1
    maxSize: 10
`

const oldStatus = `Cluster-autoscaler status at 2026-05-04 12:00:00.123456789 +0000 UTC:
Cluster-wide:
  Health:      Healthy (ready=5 unready=0 notStarted=0 longNotStarted=0 registered=5 longUnregistered=0)
  ScaleUp:     NoActivity (ready=5 registered=5)

NodeGroups:
  Name:        eks-general-1
  Health:      Healthy (ready=3 unready=0 notStarted=0 longNotStarted=0 registered=3 longUnregistered=0 cloudProviderTarget=3 (minSize=2, maxSize=9))
               LastProbeTime:      2026-05-04 12:00:00
  ScaleUp:     NoActivity (ready=3 cloudProviderTarget=3)

  Name:        eks-batch-1
  Health:      Healthy (ready=0 unready=0 notStarted=0 longNotStarted=0 registered=0 longUnregistered=0 cloudProviderTarget=0 (minSize=0, maxSize=4))
`

func TestAddStatus(t *testing.T) {
	at := time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC).Unix()
	for name, tt := range map[string]struct {
		status string
		at     int64
		want   []*agentv1.NodeGroup
	}{
		"new":      {newStatus, at, []*agentv1.NodeGroup{{Name: "gke-shop-batch-1-grp", MinSize: 1, MaxSize: 10, TargetSize: 3}}},
		"old":      {oldStatus, at, []*agentv1.NodeGroup{{Name: "eks-general-1", MinSize: 2, MaxSize: 9, TargetSize: 3}, {Name: "eks-batch-1", MaxSize: 4}}},
		"starting": {"time: 2026-05-04 12:00:00 +0000 UTC\nautoscalerStatus: Initializing\n", at, nil},
		"broken":   {"{", 0, nil},
		"empty":    {"", 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got := &agentv1.ClusterAutoscaler{}
			addStatus(got, &corev1.ConfigMap{Data: map[string]string{"status": tt.status}})
			assert.Equal(t, (&agentv1.ClusterAutoscaler{StatusAt: tt.at, NodeGroups: tt.want}).String(), got.String())
		})
	}
	got := &agentv1.ClusterAutoscaler{}
	addStatus(got, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{lastUpdated: "2026-05-04 12:00:00 +0000 UTC"}}})
	assert.Equal(t, at, got.GetStatusAt())
}

func TestRead_Autoscalers(t *testing.T) {
	api := collecttest.New(t)
	api.Nodes(node("a"))
	f, _ := read(t, api)
	assert.Nil(t, f.GetClusterAutoscaler())
	assert.Nil(t, f.GetKarpenter())

	status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cluster-autoscaler-status"}, Data: map[string]string{"status": newStatus}}
	api.Status(status)
	f, _ = read(t, api)
	assert.Empty(t, f.GetClusterAutoscaler().GetName(), "the provider runs it")
	assert.Len(t, f.GetClusterAutoscaler().GetNodeGroups(), 1)

	karpenter := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "karpenter", Name: "karpenter"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "controller", Image: "public.ecr.aws/karpenter/controller:1.12.0@sha256:abc", Env: []corev1.EnvVar{{Name: "A", Value: secret}}},
		}}}},
	}
	serveDeployments(api, karpenter, autoscalerDeployment(func(c *corev1.Container) { c.Args = []string{"--status-config-map-name=mine"} }))
	status.Name = "mine"
	pool := func(name string, spec map[string]any) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "karpenter.sh/v1", "kind": "NodePool", "metadata": map[string]any{"name": name, "annotations": map[string]any{"x": secret}}, "spec": spec,
		}}
	}
	api.NodePools(pool("general", map[string]any{"disruption": map[string]any{
		"consolidateAfter": "30s", "consolidationPolicy": "WhenEmpty",
		"budgets": []any{map[string]any{"nodes": "0", "schedule": "0 9 * * *", "duration": "8h", "reasons": []any{"Underutilized"}}, map[string]any{"nodes": "10%"}},
	}}), pool("fixed", map[string]any{"replicas": int64(3)}), pool("empty", nil))
	f, s := read(t, api)
	assert.False(t, s.Partial)
	assert.Equal(t, "autoscaler", f.GetClusterAutoscaler().GetName())
	assert.Len(t, f.GetClusterAutoscaler().GetNodeGroups(), 1, "the status has another name")
	assert.Equal(t, "1.12.0", f.GetKarpenter().GetVersion())
	require.Len(t, f.GetNodePools(), 3)
	general := f.GetNodePools()[0]
	assert.Equal(t, []string{"general", "30s", "WhenEmpty"}, []string{general.GetName(), general.GetConsolidateAfter(), general.GetConsolidationPolicy()})
	require.Len(t, general.GetBudgets(), 2)
	assert.Equal(t, []string{"0", "0 9 * * *", "8h", "Underutilized"}, []string{
		general.GetBudgets()[0].GetNodes(), general.GetBudgets()[0].GetSchedule(), general.GetBudgets()[0].GetDuration(), general.GetBudgets()[0].GetReasons()[0],
	})
	assert.True(t, f.GetNodePools()[1].GetStatic() && !general.GetStatic())
}

func stateOf(kinds []Kind) map[string]agentv1.CollectorState {
	out := map[string]agentv1.CollectorState{}
	for _, k := range kinds {
		out[k.Kind] = k.State
	}
	return out
}

func TestRead_Permissions(t *testing.T) {
	api := collecttest.New(t)
	api.Nodes(node("a"))
	api.Pods(pod("web", func(p *corev1.Pod) {
		p.Spec.Volumes = []corev1.Volume{{Name: "a", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "a"}}}}
	}))
	r := reader(t, api)
	for _, tt := range []struct {
		without []string
		missing []string
	}{
		{nil, nil},
		{[]string{"poddisruptionbudgets"}, []string{"PodDisruptionBudget"}},
		{[]string{"persistentvolumeclaims", "persistentvolumes", "csinodes", "configmaps"}, []string{"PersistentVolumeClaim", "PersistentVolume", "CSINode", "ConfigMap"}},
		{[]string{"deployments"}, []string{"Deployment"}},
	} {
		// With the permission gone before the check, and between it and the list.
		for _, late := range []bool{false, true} {
			api.Forbid(tt.without...)
			if late {
				api.Forbid()
			}
			kinds := r.Check(t.Context())
			api.Forbid(tt.without...)
			s, err := r.Read(t.Context(), kinds)
			require.NoError(t, err)
			require.NotNil(t, s)
			f, err := nodes.Decode(s.Data)
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.missing, f.GetMissing())
			assert.Equal(t, len(tt.missing) > 0, s.Partial)
			assert.Len(t, f.GetPods(), 1)
			for _, k := range kinds {
				if k.State == forbidden {
					assert.Contains(t, tt.missing, k.Kind)
					assert.Contains(t, k.Message, "missing permission")
				}
			}
		}
	}
	for _, kind := range []string{"pods", "nodes"} {
		api.Forbid()
		kinds := r.Check(t.Context())
		api.Forbid(kind)
		s, err := r.Read(t.Context(), kinds)
		require.NoError(t, err)
		assert.Nil(t, s, "it would say nothing")
		assert.False(t, ready(r.Check(t.Context())))
	}
}

func TestCheck_Fails(t *testing.T) {
	api := collecttest.New(t)
	api.Before(func(resource, _ string) error {
		if resource == "review:csinodes" {
			return errors.New("away")
		}
		return nil
	})
	kinds := reader(t, api).Check(t.Context())
	states := stateOf(kinds)
	assert.Equal(t, failed, states["CSINode"])
	assert.Equal(t, active, states["Pod"])
	assert.Equal(t, notInstalled, states["NodePool"])
}

func TestCheck_CanBeStopped(t *testing.T) {
	api := collecttest.New(t)
	asked, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	api.Before(func(resource, _ string) error {
		if resource == "discovery" {
			close(asked)
			<-release
		}
		return nil
	})
	r := reader(t, api)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); r.Check(ctx) }()
	<-asked
	cancel()
	select {
	case <-done:
	case <-time.After(checkTime / 2):
		t.Fatal("it waits for the answer")
	}
}

func TestCollector_FailureStaysUntilTheNextRead(t *testing.T) {
	api := collecttest.New(t)
	api.Nodes(node("a"))
	api.Pods(pod("web"))
	c := NewCollector(reader(t, api), logr.Discard())
	var answer error
	during := map[string]agentv1.CollectorState{}
	api.Before(func(resource, _ string) error {
		if resource != "nodes" {
			return nil
		}
		during = stateOf(c.Kinds())
		return answer
	})
	for _, step := range []struct {
		answer       error
		during, then agentv1.CollectorState
	}{
		{errors.New("away"), active, failed}, {errors.New("away"), failed, failed}, {nil, failed, active}, {nil, active, active},
	} {
		answer = step.answer
		c.once(t.Context())
		assert.Equal(t, step.during, during["Node"])
		assert.Equal(t, step.then, stateOf(c.Kinds())["Node"])
	}
	assert.Equal(t, 1, c.Kinds()[nodeList].Count)
}

func many(count int) []corev1.Pod {
	out := make([]corev1.Pod, 0, count)
	for i := range count {
		out = append(out, pod(fmt.Sprintf("web-%04d", i)))
	}
	return out
}

func TestRead_Pages(t *testing.T) {
	api := collecttest.New(t)
	api.Nodes(node("a"))
	api.Pods(many(25)...)
	r := reader(t, api)
	r.page = 10
	read := func() (*nodes.Snapshot, error) { return r.Read(t.Context(), r.Check(t.Context())) }
	expired := func(token string) error {
		err := apierrors.NewResourceExpired("too old")
		err.ErrStatus.Continue = token
		return err
	}
	s, err := read()
	require.NoError(t, err)
	f, err := nodes.Decode(s.Data)
	require.NoError(t, err)
	assert.Len(t, f.GetPods(), 25)

	// The list expires after the first page, and goes on with another token.
	api.Before(func(resource, token string) error {
		if resource == "pods" && token != "" && !strings.HasPrefix(token, "again-") && token != "20" {
			return expired("again-" + token)
		}
		return nil
	})
	s, err = read()
	require.NoError(t, err)
	f, err = nodes.Decode(s.Data)
	require.NoError(t, err)
	names := map[string]bool{}
	for _, p := range f.GetPods() {
		names[p.GetName()] = true
	}
	assert.Len(t, names, 25)
	assert.Len(t, f.GetPods(), 25, "none is there twice")
	assert.Contains(t, api.Requests(), "pods?again-10")

	for name, answer := range map[string]error{
		"without another token": expired(""), "forever": expired("again-10"), "broken": apierrors.NewGenericServerResponse(http.StatusBadGateway, "get", corev1.Resource("pods"), "", "", 0, true),
	} {
		api.Before(func(resource, token string) error {
			if resource == "pods" && token != "" {
				return answer
			}
			return nil
		})
		s, err := read()
		require.Error(t, err, name)
		assert.Nil(t, s, "%s: a part is worse than the last one", name)
	}
	api.Before(func(resource, token string) error {
		if resource == "pods" && token != "" {
			return apierrors.NewForbidden(corev1.Resource("pods"), "", nil)
		}
		return nil
	})
	s, err = read()
	require.NoError(t, err)
	assert.Nil(t, s)
}

func TestCollector(t *testing.T) {
	api := collecttest.New(t)
	api.Nodes(node("a"))
	api.Pods(pod("web"))
	api.Forbid("pods")
	c := NewCollector(reader(t, api), logr.Discard())
	c.Interval, c.Recheck, c.Retry = 20*time.Millisecond, 10*time.Millisecond, 5*time.Millisecond
	assert.Empty(t, c.Kinds())
	start := func() (stop func()) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); c.Run(ctx) }()
		return func() { cancel(); <-done }
	}
	eventually := func(check func() bool) {
		t.Helper()
		require.Eventually(t, check, 10*time.Second, time.Millisecond)
	}
	stop := start()
	defer func() { stop() }()
	eventually(func() bool { return stateOf(c.Kinds())["Pod"] == forbidden })
	assert.Nil(t, c.Snapshot())
	api.Forbid()
	eventually(func() bool { return c.Snapshot() != nil })

	// It keeps the last one when something goes wrong, and says so.
	var broken atomic.Bool
	broken.Store(true)
	api.Before(func(resource, _ string) error {
		if resource == "nodes" && broken.Load() {
			return errors.New("away")
		}
		return nil
	})
	eventually(func() bool { return stateOf(c.Kinds())["Node"] == failed })
	last := c.Snapshot()
	require.NotNil(t, last)
	broken.Store(false)
	eventually(func() bool { return c.Snapshot() != last })
	stop()

	// Another connection doesn't read everything again before it is time.
	c.due = time.Now().Add(time.Hour)
	last = c.Snapshot()
	before := len(api.Requests())
	stop = start()
	time.Sleep(50 * time.Millisecond)
	assert.Same(t, last, c.Snapshot())
	assert.Len(t, api.Requests(), before)
}

// untilRead ends as soon as there is a snapshot.
type untilRead struct {
	context.Context
	c *Collector
}

func (u untilRead) Err() error {
	if u.c.Snapshot() != nil {
		return context.Canceled
	}
	return u.Context.Err()
}

func TestCollector_EndsAfterTheRead(t *testing.T) {
	api := collecttest.New(t)
	api.Nodes(node("a"))
	api.Pods(pod("web"))
	c := NewCollector(reader(t, api), logr.Discard())
	c.Interval = time.Hour
	c.Run(untilRead{t.Context(), c})
	require.NotNil(t, c.Snapshot())
	assert.Greater(t, time.Until(c.due), 50*time.Minute, "the next connection reads everything again")
}
