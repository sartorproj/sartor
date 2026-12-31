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

package scheduler

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/dynamic-resource-allocation/resourceslice/tracker"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/scheduler/apis/config/latest"
	"k8s.io/kubernetes/pkg/scheduler/backend/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodevolumelimits"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	"k8s.io/kubernetes/pkg/scheduler/metrics"
	"k8s.io/kubernetes/pkg/scheduler/util/assumecache"

	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/nodes"
	"github.com/sartorproj/sartor/internal/nodes/collect"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
)

func ptr[T any](v T) *T { return &v }

const (
	apps   = 5
	driver = "disk.example.com"
)

type generator struct {
	*rand.Rand
	nodes    []corev1.Node
	pods     []corev1.Pod
	claims   []corev1.PersistentVolumeClaim
	volumes  []corev1.PersistentVolume
	csiNodes []storagev1.CSINode
}

func (g *generator) one(in int) bool { return g.IntN(in) == 0 }

func pick[T any](g *generator, list ...T) T { return list[g.IntN(len(list))] }

func (g *generator) node(i int) {
	name := fmt.Sprintf("n%d", i)
	n := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelHostname: name, "disk": pick(g, "ssd", "hdd"), "size": pick(g, "2", "4", "8")}},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{"cpu": resource.MustParse("6"), "memory": resource.MustParse("64Gi"), "pods": resource.MustParse(pick(g, "3", "6", "20"))},
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	if !g.one(8) {
		n.Labels[corev1.LabelTopologyZone] = pick(g, "a", "b", "c")
	}
	if g.one(4) {
		n.Status.Allocatable["example.com/gpu"] = resource.MustParse("2")
	}
	if g.one(4) {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: "team", Value: pick(g, "x", "y"), Effect: pick(g, corev1.TaintEffectNoSchedule, corev1.TaintEffectNoExecute, corev1.TaintEffectPreferNoSchedule)})
	}
	if g.one(10) {
		n.Spec.Unschedulable = true
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule})
	}
	g.nodes = append(g.nodes, n)
	g.csiNodes = append(g.csiNodes, storagev1.CSINode{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{
		{Name: driver, NodeID: name, Allocatable: &storagev1.VolumeNodeResources{Count: ptr(int32(1 + g.IntN(3)))}},
	}}})
}

func (g *generator) volume(i int) {
	name := fmt.Sprintf("v%d", i)
	v := corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}},
		Spec: corev1.PersistentVolumeSpec{
			AccessModes:            []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: driver, VolumeHandle: name}},
			ClaimRef:               &corev1.ObjectReference{Namespace: "shop", Name: name, UID: "u"},
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
	switch g.IntN(3) {
	case 0:
		v.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: g.selector()}
	case 1:
		v.Labels[corev1.LabelTopologyZone] = pick(g, "a", "b", "a__b")
	}
	g.volumes = append(g.volumes, v)
	g.claims = append(g.claims, corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, UID: "u", Annotations: map[string]string{"pv.kubernetes.io/bind-completed": "yes"}},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: name, AccessModes: v.Spec.AccessModes},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	})
}

func (g *generator) selector() *corev1.NodeSelector {
	s := &corev1.NodeSelector{}
	for range 1 + g.IntN(2) {
		var term corev1.NodeSelectorTerm
		for range 1 + g.IntN(2) {
			term.MatchExpressions = append(term.MatchExpressions, pick(g,
				corev1.NodeSelectorRequirement{Key: "disk", Operator: corev1.NodeSelectorOpIn, Values: []string{"ssd"}},
				corev1.NodeSelectorRequirement{Key: "disk", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"ssd"}},
				corev1.NodeSelectorRequirement{Key: "size", Operator: corev1.NodeSelectorOpGt, Values: []string{"2"}},
				corev1.NodeSelectorRequirement{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpExists},
				corev1.NodeSelectorRequirement{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"a", "b"}},
				corev1.NodeSelectorRequirement{Key: "none", Operator: corev1.NodeSelectorOpDoesNotExist},
			))
		}
		s.NodeSelectorTerms = append(s.NodeSelectorTerms, term)
	}
	return s
}

func (g *generator) labels() *metav1.LabelSelector {
	return pick(g,
		&metav1.LabelSelector{MatchLabels: map[string]string{"app": fmt.Sprint(g.IntN(apps))}},
		&metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"0", "1", "2"}}}},
		&metav1.LabelSelector{MatchLabels: map[string]string{"tier": "x"}},
	)
}

func (g *generator) terms() []corev1.PodAffinityTerm {
	var out []corev1.PodAffinityTerm
	for range 1 + g.IntN(2) {
		t := corev1.PodAffinityTerm{TopologyKey: pick(g, corev1.LabelHostname, corev1.LabelTopologyZone), LabelSelector: g.labels()}
		if g.one(4) {
			t.Namespaces = []string{"shop", "other"}
		}
		out = append(out, t)
	}
	return out
}

func (g *generator) pod(i int, node string) {
	p := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: pick(g, "shop", "shop", "shop", "other"), Name: fmt.Sprintf("p%d", i), UID: "u",
			Labels: map[string]string{"app": fmt.Sprint(g.IntN(apps)), "tier": pick(g, "x", "y")},
		},
		Spec: corev1.PodSpec{NodeName: node, SchedulerName: "default-scheduler", Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{
			// Whole CPUs on nodes and half ones for those that wait, so that it makes no
			// difference that Sartor only uses 90% of the room.
			Requests: corev1.ResourceList{"cpu": resource.MustParse(pick(g, "0", "1", "2"))},
		}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	c := &p.Spec.Containers[0]
	if node == "" {
		c.Resources.Requests["cpu"], p.Status.Phase = resource.MustParse("500m"), corev1.PodPending
	}
	if g.one(8) {
		c.Resources.Requests["example.com/gpu"] = resource.MustParse("1")
		c.Resources.Limits = corev1.ResourceList{"example.com/gpu": resource.MustParse("1")}
	}
	if g.one(4) {
		c.Ports = []corev1.ContainerPort{{HostPort: pick(g, int32(80), int32(81)), Protocol: pick(g, corev1.ProtocolTCP, corev1.ProtocolUDP), HostIP: pick(g, "", "0.0.0.0", "10.0.0.1", "10.0.0.2")}}
	}
	if g.one(3) {
		p.Spec.Tolerations = []corev1.Toleration{pick(g,
			corev1.Toleration{Operator: corev1.TolerationOpExists}, corev1.Toleration{Key: "team", Value: "x"},
			corev1.Toleration{Key: "team", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule})}
	}
	if g.one(6) {
		p.Spec.NodeSelector = map[string]string{"disk": "ssd"}
	}
	if g.one(4) && p.Namespace == "shop" {
		p.Spec.Volumes = []corev1.Volume{{Name: "x", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pick(g, g.claims...).Name}}}}
	}
	a := &corev1.Affinity{}
	if g.one(6) {
		a.NodeAffinity = &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: g.selector()}
	}
	if g.one(5) {
		a.PodAffinity = &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: g.terms()}
	}
	if g.one(5) {
		a.PodAntiAffinity = &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: g.terms()}
	}
	p.Spec.Affinity = a
	if g.one(4) {
		for _, key := range pick(g, []string{corev1.LabelTopologyZone}, []string{corev1.LabelHostname}, []string{corev1.LabelTopologyZone, corev1.LabelHostname}) {
			s := corev1.TopologySpreadConstraint{
				TopologyKey: key, MaxSkew: int32(1 + g.IntN(2)), WhenUnsatisfiable: corev1.DoNotSchedule, LabelSelector: g.labels(),
				NodeAffinityPolicy: pick(g, nil, ptr(corev1.NodeInclusionPolicyIgnore), ptr(corev1.NodeInclusionPolicyHonor)),
				NodeTaintsPolicy:   pick(g, nil, ptr(corev1.NodeInclusionPolicyIgnore), ptr(corev1.NodeInclusionPolicyHonor)),
			}
			if g.one(3) {
				s.MinDomains = ptr(int32(1 + g.IntN(4)))
			}
			p.Spec.TopologySpreadConstraints = append(p.Spec.TopologySpreadConstraints, s)
		}
	}
	g.pods = append(g.pods, p)
}

func (g *generator) sartor(t *testing.T) map[string][]string {
	api := collecttest.New(t)
	api.Nodes(g.nodes...)
	api.Pods(g.pods...)
	api.Serve("persistentvolumeclaims", collecttest.Of(func(l []corev1.PersistentVolumeClaim) runtime.Object {
		return &corev1.PersistentVolumeClaimList{Items: l}
	}, g.claims...))
	api.Serve("persistentvolumes", collecttest.Of(func(l []corev1.PersistentVolume) runtime.Object { return &corev1.PersistentVolumeList{Items: l} }, g.volumes...))
	api.Serve("csinodes", collecttest.Of(func(l []storagev1.CSINode) runtime.Object { return &storagev1.CSINodeList{Items: l} }, g.csiNodes...))
	r, err := collect.NewReader(api.Config())
	require.NoError(t, err)
	s, err := r.Read(t.Context(), r.Check(t.Context()))
	require.NoError(t, err)
	f, err := nodes.Decode(s.Data)
	require.NoError(t, err)
	return consolidation.Fits(f)
}

func (g *generator) scheduler(t *testing.T) (map[string][]string, map[string]string) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var objects []runtime.Object
	for i := range g.claims {
		objects = append(objects, &g.claims[i], &g.volumes[i])
	}
	var placed []*corev1.Pod
	var list []*corev1.Node
	for i := range g.nodes {
		list = append(list, &g.nodes[i])
		objects = append(objects, &g.nodes[i], &g.csiNodes[i])
	}
	for i := range g.pods {
		if g.pods[i].Spec.NodeName != "" {
			placed = append(placed, &g.pods[i])
		}
	}
	client := fake.NewClientset(objects...)
	factory := informers.NewSharedInformerFactory(client, 0)
	cfg, err := latest.Default()
	require.NoError(t, err)
	snapshot := cache.NewSnapshot(placed, list)
	// The scheduler doesn't start without these, although no pod has a resource claim.
	resources := factory.Resource().V1()
	slices, err := tracker.StartTracker(ctx, tracker.Options{SliceInformer: resources.ResourceSlices(), KubeClient: client})
	require.NoError(t, err)
	claims := assumecache.NewAssumeCache(klog.FromContext(ctx), resources.ResourceClaims().Informer(), "ResourceClaim", "", nil)
	fw, err := frameworkruntime.NewFramework(ctx, plugins.NewInTreeRegistry(), &cfg.Profiles[0],
		frameworkruntime.WithClientSet(client), frameworkruntime.WithInformerFactory(factory), frameworkruntime.WithSnapshotSharedLister(snapshot),
		frameworkruntime.WithSharedDRAManager(dynamicresources.NewDRAManager(ctx, claims, slices, factory)),
		frameworkruntime.WithSharedCSIManager(nodevolumelimits.NewCSIManager(factory.Storage().V1().CSINodes().Lister())))
	require.NoError(t, err)
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	infos, err := snapshot.NodeInfos().List()
	require.NoError(t, err)
	out, why := map[string][]string{}, map[string]string{}
	for i := range g.pods {
		p := &g.pods[i]
		if p.Spec.NodeName != "" {
			continue
		}
		out[p.Name] = []string{}
		state := framework.NewCycleState()
		result, status, _ := fw.RunPreFilterPlugins(ctx, state, p)
		for _, n := range infos {
			name := n.Node().Name
			if !status.IsSuccess() {
				why[p.Name+" "+name] = status.Message()
				continue
			}
			if !result.AllNodes() && !result.NodeNames.Has(name) {
				why[p.Name+" "+name] = "PreFilter"
				continue
			}
			if s := fw.RunFilterPlugins(ctx, state, p, n); s.IsSuccess() {
				out[p.Name] = append(out[p.Name], name)
			} else {
				why[p.Name+" "+name] = s.Message()
			}
		}
	}
	return out, why
}

// The clusters are random. What Sartor and kube-scheduler say must be the same for
// each waiting pod and node.
func TestSameAsScheduler(t *testing.T) {
	metrics.Register()
	fits, not := 0, 0
	reasons := map[string]int{}
	for seed := range uint64(400) {
		g := &generator{Rand: rand.New(rand.NewPCG(seed, 7))}
		for i := range 2 + g.IntN(7) {
			g.node(i)
		}
		for i := range 4 {
			g.volume(i)
		}
		count := g.IntN(4 * len(g.nodes))
		for i := range count {
			g.pod(i, pick(g, g.nodes...).Name)
		}
		for i := range 12 {
			g.pod(count+i, "")
		}
		got := g.sartor(t)
		want, why := g.scheduler(t)
		for pod, names := range want {
			for _, n := range g.nodes {
				if n.Spec.Unschedulable {
					assert.NotContains(t, got[pod], n.Name, "Sartor never moves pods to a cordoned node, not even those that tolerate it")
					continue
				}
				a, b := slices.Contains(got[pod], n.Name), slices.Contains(names, n.Name)
				assert.Equal(t, b, a, "seed %d, pod %s, node %s: %s", seed, pod, n.Name, why[pod+" "+n.Name])
				if b {
					fits++
				} else {
					not++
					reasons[why[pod+" "+n.Name]]++
				}
			}
		}
		if t.Failed() {
			break
		}
	}
	t.Logf("%d pairs that fit and %d that don't: %v", fits, not, reasons)
	assert.Greater(t, fits, 1000)
}
