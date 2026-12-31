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
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

func affinity(a *corev1.Affinity) func(*corev1.Pod) {
	return func(p *corev1.Pod) { p.Spec.Affinity = a }
}

func terms(key string, apps ...string) []corev1.PodAffinityTerm {
	out := make([]corev1.PodAffinityTerm, 0, len(apps))
	for _, a := range apps {
		out = append(out, corev1.PodAffinityTerm{TopologyKey: key, LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": a}}})
	}
	return out
}

func near(key string, apps ...string) func(*corev1.Pod) {
	return affinity(&corev1.Affinity{PodAffinity: &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: terms(key, apps...)}})
}

func apart(apps ...string) func(*corev1.Pod) {
	return affinity(&corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: terms(corev1.LabelHostname, apps...)}})
}

func spread(key string, change ...func(*corev1.TopologySpreadConstraint)) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		c := corev1.TopologySpreadConstraint{
			TopologyKey: key, MaxSkew: 1, WhenUnsatisfiable: corev1.DoNotSchedule, LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
		}
		for _, fn := range change {
			fn(&c)
		}
		p.Spec.TopologySpreadConstraints = append(p.Spec.TopologySpreadConstraints, c)
	}
}

func onPort(ip string) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		p.Spec.Containers[0].Ports = append(p.Spec.Containers[0].Ports, corev1.ContainerPort{HostPort: 80, HostIP: ip})
	}
}

func claim(name string, change ...func(*corev1.PersistentVolume)) func(*world) {
	return func(w *world) {
		v := corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-" + name, Labels: map[string]string{}}, Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "ebs.csi.aws.com"}},
		}}
		for _, fn := range change {
			fn(&v)
		}
		w.volumes = append(w.volumes, v)
		w.claims = append(w.claims, corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: v.Name}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		})
	}
}

func onlyWhere(key, value string) func(*corev1.PersistentVolume) {
	return func(v *corev1.PersistentVolume) {
		v.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
			{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: key, Operator: corev1.NodeSelectorOpIn, Values: []string{value}}}},
		}}}
	}
}

func isLocal(v *corev1.PersistentVolume) {
	v.Spec.CSI, v.Spec.Local = nil, &corev1.LocalVolumeSource{Path: "/mnt"}
}

func both(changes ...func(*world)) func(*world) {
	return func(w *world) {
		for _, c := range changes {
			c(w)
		}
	}
}

func onB(change func(*corev1.Node)) func(*world) { return func(w *world) { change(&w.nodes[1]) } }

func TestPlacement(t *testing.T) {
	goes, noRoom, notSure := OutcomeGoesAnyway, OutcomeNoRoom, OutcomeNotSure
	pinned, volumeOnNode := []string{"pinnedToNode blocks"}, []string{"volumeOnNode blocks"}
	limit := func(n int32) func(*world) {
		return func(w *world) {
			w.csiNodes = []storagev1.CSINode{{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{
				{Name: "ebs.csi.aws.com", NodeID: "b", Allocatable: &storagev1.VolumeNodeResources{Count: ptr(n)}},
			}}}}
		}
	}
	for _, r := range []rule{
		{name: "90% of the room", pods: []corev1.Pod{aPod("web", "a", requests("cpu", "3600m"))}, outcome: goes},
		{name: "more than 90% of the room", pods: []corev1.Pod{aPod("web", "a", requests("cpu", "3601m"))}, outcome: noRoom},
		{name: "memory", pods: []corev1.Pod{aPod("web", "a", requests("memory", "15Gi"))}, outcome: noRoom},
		{name: "one whole GPU", pods: []corev1.Pod{aPod("web", "a", requests("nvidia.com/gpu", "1"))}, change: onB(allocatable("nvidia.com/gpu", "1")), outcome: goes},
		{name: "a GPU that isn't there", pods: []corev1.Pod{aPod("web", "a", requests("nvidia.com/gpu", "1"))}, outcome: noRoom},
		{name: "a full node by pods", pods: []corev1.Pod{aPod("web", "a"), aPod("cart", "b")}, change: onB(allocatable("pods", "1")), outcome: noRoom},
		{name: "room for one more pod", pods: []corev1.Pod{aPod("web", "a"), aPod("cart", "b")}, change: onB(allocatable("pods", "2")), outcome: goes},
		{name: "taint", pods: []corev1.Pod{aPod("web", "a")}, change: onB(taint("team")), outcome: noRoom},
		{name: "tolerated taint", pods: []corev1.Pod{aPod("web", "a", tolerates("team"))}, change: onB(taint("team")), outcome: goes},
		{name: "the other node isn't ready", pods: []corev1.Pod{aPod("web", "a")}, change: onB(func(n *corev1.Node) { n.Status.Conditions = nil }), outcome: noRoom},
		{name: "the other node is cordoned", pods: []corev1.Pod{aPod("web", "a")}, change: onB(func(n *corev1.Node) { n.Spec.Unschedulable = true }), outcome: noRoom},
		{name: "a selector for this node", pods: []corev1.Pod{aPod("web", "a", selects(corev1.LabelHostname, "a"))}, codes: pinned, outcome: OutcomeRemovable},
		{name: "a selector that both match", pods: []corev1.Pod{aPod("web", "a", selects(corev1.LabelTopologyZone, "us-east-1a"))}, outcome: goes},
		{name: "a selector for this node and no room", pods: []corev1.Pod{aPod("web", "a", selects(corev1.LabelHostname, "a"), requests("cpu", "3700m"))}, codes: pinned, outcome: noRoom},
		{name: "a DaemonSet with a selector for this node", pods: []corev1.Pod{aPod("web", "a", owned("apps/v1", "DaemonSet", "x"), selects(corev1.LabelHostname, "a"))}, outcome: goes},

		{name: "a volume of another zone", pods: []corev1.Pod{aPod("db", "a", mounts("data"))},
			change: both(claim("data", onlyWhere(corev1.LabelTopologyZone, "us-east-1a")), onB(nodeLabel(corev1.LabelTopologyZone, "us-east-1b"))), codes: volumeOnNode, outcome: OutcomeRemovable},
		{name: "a volume of the same zone", pods: []corev1.Pod{aPod("db", "a", mounts("data"))}, change: claim("data", onlyWhere(corev1.LabelTopologyZone, "us-east-1a")), outcome: goes},
		{name: "a volume with zones in its labels", pods: []corev1.Pod{aPod("db", "a", mounts("data"))}, change: both(
			claim("data", func(v *corev1.PersistentVolume) {
				v.Labels[corev1.LabelFailureDomainBetaZone] = "us-east-1a__us-east-1b"
			}), onB(nodeLabel(corev1.LabelTopologyZone, "us-east-1b"))), outcome: goes},
		{name: "a volume with another zone in its labels", pods: []corev1.Pod{aPod("db", "a", mounts("data"))}, change: both(
			claim("data", func(v *corev1.PersistentVolume) { v.Labels[corev1.LabelTopologyZone] = "us-east-1a" }), onB(nodeLabel(corev1.LabelTopologyZone, "us-east-1b"))), codes: volumeOnNode, outcome: OutcomeRemovable},
		{name: "a selector and a volume", pods: []corev1.Pod{aPod("db", "a", mounts("data"), selects(corev1.LabelHostname, "a"))}, change: claim("data", isLocal, onlyWhere(corev1.LabelHostname, "a")),
			codes: []string{"pinnedToNode blocks", "volumeOnNode blocks"}, outcome: OutcomeRemovable},
		{name: "a volume that doesn't exist", pods: []corev1.Pod{aPod("db", "a", mounts("data"))}, outcome: notSure},
		{name: "volumes that can't be read", pods: []corev1.Pod{aPod("db", "a", mounts("data"))}, change: both(claim("data"), func(w *world) { w.forbidden = []string{"persistentvolumes"} }), outcome: notSure},
		{name: "one volume more", pods: []corev1.Pod{aPod("db", "a", mounts("data")), aPod("other", "b", mounts("there"))}, change: both(claim("data"), claim("there"), limit(2)), outcome: goes},
		{name: "too many volumes", pods: []corev1.Pod{aPod("db", "a", mounts("data")), aPod("other", "b", mounts("there"))}, change: both(claim("data"), claim("there"), limit(1)), outcome: noRoom},
		{name: "a volume that is there already", pods: []corev1.Pod{aPod("db", "a", mounts("data")), aPod("other", "b", mounts("data"))}, change: both(claim("data"), limit(1)), outcome: goes},

		{name: "the same port", pods: []corev1.Pod{aPod("web", "a", onPort("")), aPod("other", "b", onPort("10.0.0.1"))}, outcome: noRoom},
		{name: "the same port of another address", pods: []corev1.Pod{aPod("web", "a", onPort("10.0.0.2")), aPod("other", "b", onPort("10.0.0.1"))}, outcome: goes},

		{name: "near another pod", pods: []corev1.Pod{aPod("web", "a", near(corev1.LabelHostname, "cache")), aPod("cache", "b")}, outcome: goes},
		{name: "near a pod that is nowhere", pods: []corev1.Pod{aPod("web", "a", near(corev1.LabelHostname, "cache"))}, outcome: noRoom},
		{name: "near a pod that moves too", pods: []corev1.Pod{aPod("web", "a", near(corev1.LabelTopologyZone, "cache")), aPod("cache", "a", requests("memory", "2Gi"))}, outcome: goes},
		{name: "near itself, the first of them", pods: []corev1.Pod{aPod("web", "a", near(corev1.LabelHostname, "web"))}, outcome: goes},
		{name: "near itself and another that is nowhere", pods: []corev1.Pod{aPod("web", "a", near(corev1.LabelHostname, "web", "cache"))}, outcome: noRoom},
		{name: "near without the label", pods: []corev1.Pod{aPod("web", "a", near("rack", "web"))}, outcome: noRoom},
		{name: "apart from a pod", pods: []corev1.Pod{aPod("web", "a", apart("db")), aPod("db", "b")}, outcome: noRoom},
		{name: "apart by another pod", pods: []corev1.Pod{aPod("db", "a"), aPod("web", "b", apart("db"))}, outcome: noRoom},
		{name: "apart from nothing that is there", pods: []corev1.Pod{aPod("web", "a", apart("db")), aPod("x", "b")}, outcome: goes},
		{name: "two that keep apart", pods: []corev1.Pod{aPod("web-1", "a", app("web"), apart("web")), aPod("web-2", "a", app("web"), apart("web"))}, outcome: noRoom},

		{name: "spread over zones", pods: []corev1.Pod{aPod("web-1", "a", app("web"), spread(corev1.LabelTopologyZone)), aPod("web-2", "b", app("web"))},
			change: onB(nodeLabel(corev1.LabelTopologyZone, "us-east-1b")), outcome: goes},
		{name: "spread over nodes that must be 2", pods: []corev1.Pod{aPod("web-1", "a", app("web"), spread(corev1.LabelHostname, func(c *corev1.TopologySpreadConstraint) { c.MinDomains = ptr(int32(2)) })), aPod("web-2", "b", app("web"))}, outcome: noRoom},
		{name: "spread without the label", pods: []corev1.Pod{aPod("web", "a", spread("rack"))}, outcome: noRoom},
		{name: "spread that doesn't have to be", pods: []corev1.Pod{aPod("web", "a", spread("rack", func(c *corev1.TopologySpreadConstraint) { c.WhenUnsatisfiable = corev1.ScheduleAnyway }))}, outcome: goes},

		{name: "another scheduler", pods: []corev1.Pod{aPod("web", "a", func(p *corev1.Pod) { p.Spec.SchedulerName = "volcano" })}, outcome: notSure},
		{name: "resource claims", pods: []corev1.Pod{aPod("web", "a", func(p *corev1.Pod) { p.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "x"}} })}, outcome: notSure},
		{name: "a DaemonSet with another scheduler", pods: []corev1.Pod{aPod("web", "a", owned("apps/v1", "DaemonSet", "x"), func(p *corev1.Pod) { p.Spec.SchedulerName = "volcano" })}, outcome: goes},

		{name: "a waiting pod takes the room", pods: []corev1.Pod{aPod("web", "a", requests("cpu", "2")), aPod("new", "", requests("cpu", "2"), selects(corev1.LabelHostname, "b"))}, outcome: noRoom},
		{name: "a waiting pod that is held back", pods: []corev1.Pod{aPod("web", "a", requests("cpu", "2")), aPod("new", "", requests("cpu", "2"), selects(corev1.LabelHostname, "b"), func(p *corev1.Pod) {
			p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "x"}}
		})}, outcome: goes},
	} {
		change := r.change
		r.change = func(w *world) {
			w.pools = karpenterWorld().pools
			for i := range w.nodes {
				w.nodes[i].Annotations = map[string]string{}
			}
			// Local volumes only matter for the Cluster Autoscaler, which here takes any node.
			ca("1.35.0", "--scale-down-utilization-threshold=1", "--skip-nodes-with-custom-controller-pods=false")(w)
			w.nodes[1].Annotations["cluster-autoscaler.kubernetes.io/scale-down-disabled"] = "true"
			if change != nil {
				change(w)
			}
		}
		r.run(t, caWorld())
	}
}

// Karpenter doesn't look at the node of a local volume, so it removes the node.
func TestLocalVolumeWithKarpenter(t *testing.T) {
	w := karpenterWorld(aPod("db", "a", mounts("data")))
	claim("data", isLocal, onlyWhere(corev1.LabelHostname, "a"))(w)
	n := w.assess(t).node(t, "a")
	assert.Equal(t, OutcomeGoesAnyway, n.Outcome)
	require.Len(t, n.Warnings, 1)
	assert.Contains(t, n.Warnings[0], "local volumes")
}

// Undoing brings back everything, so that no attempt leaves a trace.
func TestUndo(t *testing.T) {
	c := newCluster(randomFacts(rand.New(rand.NewPCG(1, 2)), 12, 80))
	state := func() string {
		s := ""
		for _, n := range c.nodes {
			s += fmt.Sprintln(n.Name, n.gone, n.room, n.ports, n.volumes, len(n.pods))
		}
		for _, k := range c.counters {
			least, count := k.fewest()
			s += fmt.Sprintln(k.pods, k.nodes, k.total, least, count)
		}
		return s
	}
	for _, p := range c.pods {
		p.movable = !p.daemon()
	}
	before := state()
	moved := 0
	for _, n := range c.nodes {
		if c.remove(n, c.nodes) == nil {
			moved++
		}
	}
	require.Positive(t, moved)
	require.NotEqual(t, before, state())
	c.undo(0)
	assert.Equal(t, before, state())
}

// randomFacts makes facts with all kinds of rules, without going through Kubernetes.
func randomFacts(r *rand.Rand, nodes, pods int) *agentv1.NodeFacts {
	f := &agentv1.NodeFacts{ClusterAutoscaler: &agentv1.ClusterAutoscaler{Name: "ca", Version: "1.35.0"}}
	old := now.Add(-72 * time.Hour).Unix()
	const groups = 200
	for i := range nodes {
		f.Nodes = append(f.Nodes, &agentv1.Node{
			Name: fmt.Sprintf("node-%d", i), Ready: true, Created: old, Provider: "aws", Allocatable: map[string]int64{"cpu": 8000, "memory": 32 << 30, "pods": 58},
			Labels: map[string]string{corev1.LabelHostname: fmt.Sprintf("node-%d", i), corev1.LabelTopologyZone: fmt.Sprintf("z%d", i%3), corev1.LabelTopologyRegion: "us-east-1", corev1.LabelInstanceTypeStable: "m7i.2xlarge"},
		})
	}
	for g := range groups {
		f.Selectors = append(f.Selectors, &agentv1.PodSelector{LabelGroups: []int32{int32(g + 1)}})
		s := &agentv1.PodShape{Requests: map[string]int64{"cpu": 50 + r.Int64N(500), "memory": (64 + r.Int64N(1000)) << 20}}
		self := int32(g + 1)
		switch g % 8 {
		case 0:
			s.PodAntiAffinity = []*agentv1.PodAffinityTerm{{Selector: self, TopologyKey: corev1.LabelHostname}}
		case 1:
			s.Spread = []*agentv1.SpreadConstraint{{Selector: self, TopologyKey: corev1.LabelTopologyZone, MaxSkew: 1}}
		case 2:
			s.Spread = []*agentv1.SpreadConstraint{{Selector: self, TopologyKey: corev1.LabelHostname, MaxSkew: 2}}
		case 3:
			s.PodAffinity = []*agentv1.PodAffinityTerm{{Selector: self, TopologyKey: corev1.LabelTopologyZone}}
		case 4:
			s.NodeSelector = map[string]string{corev1.LabelTopologyZone: fmt.Sprintf("z%d", g%3)}
		case 5:
			s.HostPorts = []*agentv1.HostPort{{Port: int32(8000 + g)}}
		case 6:
			s.LocalVolumes = []*agentv1.LocalVolume{{Name: "x", Kind: agentv1.LocalVolumeKind_LOCAL_VOLUME_KIND_EMPTY_DIR}}
		}
		f.Shapes = append(f.Shapes, s)
		name := fmt.Sprintf("app-%d", g)
		f.Owners = append(f.Owners, &agentv1.PodOwner{Group: "apps", Kind: "ReplicaSet", Name: name + "-x", WorkloadGroup: "apps", WorkloadKind: "Deployment", WorkloadName: name})
		f.Budgets = append(f.Budgets, &agentv1.DisruptionBudget{Namespace: "shop", Name: name, Created: old, ExpectedPods: 3, DesiredHealthy: 2, CurrentHealthy: 3, DisruptionsAllowed: 1})
		if g%5 == 0 {
			f.Budgets[g].DesiredHealthy, f.Budgets[g].DisruptionsAllowed = 3, 0
		}
	}
	for i := range pods {
		g := int32(r.IntN(groups) + 1)
		f.Pods = append(f.Pods, &agentv1.NodePod{
			Namespace: "shop", Name: fmt.Sprintf("pod-%d", i), Owner: g, Shape: g, LabelGroup: g, Budgets: []int32{g}, Node: int32(r.IntN(nodes) + 1),
			Ready: true, Started: old, Created: old, Phase: agentv1.PodPhase_POD_PHASE_RUNNING,
		})
	}
	return f
}

// What a client sends can be wrong, and must not stop the server.
func TestWrongFacts(t *testing.T) {
	f := &agentv1.NodeFacts{
		Nodes:             []*agentv1.Node{{Name: "a"}, {}},
		Pods:              []*agentv1.NodePod{{Node: 7, Shape: -1, Owner: 9, LabelGroup: -4, Budgets: []int32{0, 5}, Claims: []int32{3, -3}}, {Node: 1, Shape: 1, LabelGroup: 9, Claims: []int32{3}}},
		Shapes:            []*agentv1.PodShape{{PodAffinity: []*agentv1.PodAffinityTerm{{Selector: 8}}, Spread: []*agentv1.SpreadConstraint{{Selector: 1}}}},
		Selectors:         []*agentv1.PodSelector{{LabelGroups: []int32{-1, 0, 40}}},
		ClusterAutoscaler: &agentv1.ClusterAutoscaler{Version: "1"},
	}
	check(t, Assess(context.Background(), f, Options{CollectedAt: now}).Report)
	check(t, Assess(context.Background(), &agentv1.NodeFacts{}, Options{CollectedAt: now}).Report)
}

func TestRandomClusters(t *testing.T) {
	for seed := range uint64(60) {
		r := rand.New(rand.NewPCG(seed, 1))
		nodes := 2 + r.IntN(12)
		f := randomFacts(r, nodes, r.IntN(nodes*12))
		if seed%2 == 0 {
			f.ClusterAutoscaler = nil
			f.NodePools = []*agentv1.NodePool{{Name: "x"}}
			for _, n := range f.Nodes {
				n.Labels[labelNodePool] = "x"
			}
		}
		one := Assess(context.Background(), f, Options{CollectedAt: now, Prices: unitPrices()}).Report
		check(t, one)
		assert.Equal(t, one, Assess(context.Background(), f, Options{CollectedAt: now, Prices: unitPrices()}).Report, "the same every time")
	}
}

func TestOutOfTime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := Assess(ctx, randomFacts(rand.New(rand.NewPCG(1, 1)), 10, 50), Options{CollectedAt: now}).Report
	check(t, r)
	assert.True(t, r.Partial)
	assert.NotEmpty(t, r.Notes)
	assert.Zero(t, r.Totals.Removable.Nodes)
}

func BenchmarkAssess(b *testing.B) {
	f := randomFacts(rand.New(rand.NewPCG(1, 1)), 5000, 100000)
	f.ClusterAutoscaler = nil
	f.NodePools = []*agentv1.NodePool{{Name: "x"}}
	for _, n := range f.Nodes {
		n.Labels[labelNodePool] = "x"
	}
	b.ReportAllocs()
	for b.Loop() {
		r := Assess(context.Background(), f, Options{CollectedAt: now, Prices: unitPrices()}).Report
		b.ReportMetric(float64(r.Totals.Removable.Nodes), "removable")
		b.ReportMetric(float64(r.Totals.Outcomes[OutcomeGoesAnyway]), "goes")
	}
}

// Only waiting pods are asked about, and what runs already takes room.
func TestFits(t *testing.T) {
	cpu := func(m int64) *agentv1.PodShape { return &agentv1.PodShape{Requests: map[string]int64{"cpu": m}} }
	node := func(name string) *agentv1.Node {
		return &agentv1.Node{Name: name, Ready: true, Allocatable: map[string]int64{"cpu": 1000, "pods": 10}}
	}
	f := &agentv1.NodeFacts{
		Nodes:  []*agentv1.Node{node("full"), node("empty")},
		Shapes: []*agentv1.PodShape{cpu(800), cpu(100), cpu(2000)},
		Pods: []*agentv1.NodePod{
			{Name: "runs", Node: 1, Shape: 1}, {Name: "large", Shape: 1}, {Name: "small", Shape: 2}, {Name: "too large", Shape: 3},
		},
	}
	assert.Equal(t, map[string][]string{"large": {"empty"}, "small": {"full", "empty"}, "too large": {}}, Fits(f))
}
