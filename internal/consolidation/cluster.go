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
	"cmp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/packing"
)

// The resources that have a fixed place in a list of amounts. The others follow.
const (
	resCPU = iota
	resMemory
	resPods
	resFixed
)

const (
	labelNodePool     = "karpenter.sh/nodepool"
	kindDaemonSet     = "DaemonSet"
	kindStatefulSet   = "StatefulSet"
	kindJob           = "Job"
	resourceNvidiaGPU = "nvidia.com/gpu"
)

// node is a node while pods are moved.
type node struct {
	*agentv1.Node
	index   int
	object  *corev1.Node
	manager Autoscaler
	pool    string
	group   *agentv1.NodeGroup
	// unmanaged is why no autoscaler removes the node.
	unmanaged string
	// unreadable is true when it can't be said whether one does.
	unreadable bool
	// perPod is true when the provider bills pods and not nodes.
	perPod bool
	spot   bool

	allocatable []int64
	// room is what other pods may still request here.
	room []int64
	// target is false when nothing should be moved here.
	target bool
	gone   bool
	// pods are those on it, with those that were moved here at the end.
	pods    []*pod
	ports   []hostPort
	volumes map[int32]int
}

// pod is a pod with what is known from its messages.
type pod struct {
	*agentv1.NodePod
	index int
	shape *agentv1.PodShape
	// shapeNumber and labels are the numbers of its shape and label group, or 0.
	shapeNumber, labels int32
	owner               *agentv1.PodOwner
	node                *node
	amount              []int64
	// replaced is the amount of the pod that its workload would make in its place, or nil.
	replaced []int64
	// movable pods need another place when the node goes.
	movable bool
	// expendable pods are placeholders that the Cluster Autoscaler ignores.
	expendable bool
	// unsure is why it can't be said where the pod could run.
	unsure string
	// anyNode and anyVolume ignore the rule that pins the pod to its node, as if that
	// was fixed.
	anyNode, anyVolume bool
}

func (p *pod) daemon() bool { return p.owner != nil && p.owner.Kind == kindDaemonSet }
func (p *pod) job() bool    { return p.owner != nil && p.owner.Kind == kindJob }

// workload is what a user would change to change the pod.
func (p *pod) workload() Object {
	if p.owner == nil {
		return Object{Kind: "Pod", Namespace: p.Namespace, Name: p.Name}
	}
	return Object{Group: p.owner.WorkloadGroup, Kind: p.owner.WorkloadKind, Namespace: p.Namespace, Name: p.owner.WorkloadName}
}

type hostPort struct {
	port         int32
	protocol, ip string
}

// cluster is a cluster in which pods can be moved, and moved back.
type cluster struct {
	facts *agentv1.NodeFacts
	names []string // of the resources
	nodes []*node
	pods  []*pod

	counters []*counter
	// byGroup are the counters that count a pod with these labels, byShape those
	// that count a pod because of its own rules, and forbids those of the rules of
	// other pods that keep one with these labels away.
	byGroup, byShape, forbids [][]*counter
	rules                     []podRules // by shape

	shapeFits  map[shapeKey][]int8
	selections map[int32]map[int32]bool
	mounts     []*nodeaffinity.LazyErrorNodeSelector // by claim
	// left is how many nodes of a group can still go.
	left map[*agentv1.NodeGroup]int32

	log []step
}

// step is something that can be undone: a pod that was put on a node, or, without
// a pod, a node that has gone.
type step struct {
	pod  *pod
	node *node
}

func newCluster(f *agentv1.NodeFacts) *cluster {
	c := &cluster{
		facts: f, names: []string{"cpu", "memory", "pods"},
		shapeFits: map[shapeKey][]int8{}, selections: map[int32]map[int32]bool{}, left: map[*agentv1.NodeGroup]int32{},
		mounts: make([]*nodeaffinity.LazyErrorNodeSelector, len(f.Claims)+1),
	}
	resources := map[string]int{"cpu": resCPU, "memory": resMemory, "pods": resPods}
	learn := func(amounts map[string]int64) {
		for name := range amounts {
			if _, ok := resources[name]; !ok {
				resources[name] = len(c.names)
				c.names = append(c.names, name)
			}
		}
	}
	for _, n := range f.Nodes {
		learn(n.Allocatable)
	}
	for _, s := range f.Shapes {
		learn(s.Requests)
	}
	amounts := func(m map[string]int64) []int64 {
		out := make([]int64, len(c.names))
		for name, v := range m {
			out[resources[name]] = v
		}
		return out
	}
	for i, n := range f.Nodes {
		c.nodes = append(c.nodes, &node{
			Node: n, index: i, object: &corev1.Node{}, allocatable: amounts(n.Allocatable), room: amounts(n.Allocatable),
			target: isTarget(n), volumes: map[int32]int{},
		})
		c.nodes[i].object.Name, c.nodes[i].object.Labels = n.Name, n.Labels
		for _, t := range n.Taints {
			c.nodes[i].object.Spec.Taints = append(c.nodes[i].object.Spec.Taints,
				corev1.Taint{Key: t.Key, Value: t.Value, Effect: corev1.TaintEffect(t.Effect)})
		}
	}
	byShape := make([][]int64, len(f.Shapes))
	for i, s := range f.Shapes {
		byShape[i] = amounts(s.Requests)
		byShape[i][resPods] = 1
	}
	for i, p := range f.Pods {
		q := &pod{NodePod: p, index: i, shape: at(f.Shapes, p.Shape), owner: at(f.Owners, p.Owner), node: at(c.nodes, p.Node)}
		q.labels = max(p.LabelGroup, 0)
		if q.shape == nil {
			q.shape, q.amount = &agentv1.PodShape{}, make([]int64, len(c.names))
			q.unsure = "its rules are missing in what the agent sent"
		} else {
			q.amount, q.shapeNumber = byShape[p.Shape-1], p.Shape
			if r := at(byShape, p.Replacement); r != nil {
				q.replaced = make([]int64, len(r))
				for i := range r {
					q.replaced[i] = max(r[i], q.amount[i])
				}
			}
		}
		if q.unsure == "" {
			q.unsure = c.unsure(q)
		}
		c.pods = append(c.pods, q)
	}
	for _, p := range c.pods {
		if n := p.node; n != nil {
			n.pods = append(n.pods, p)
			c.take(n, p)
		}
	}
	for _, n := range c.nodes {
		// Whole things such as GPUs and places for pods don't get lost in between.
		for r, name := range c.names {
			if n.room[r] > 0 && (r == resCPU || r == resMemory || name == string(corev1.ResourceEphemeralStorage)) {
				n.room[r] = int64(packing.RoomShare * float64(n.room[r]))
			}
		}
	}
	c.addCounters()
	return c
}

// at returns the element with a number that starts at 1, or nothing.
func at[T any](list []T, number int32) T {
	var none T
	if number < 1 || int(number) > len(list) {
		return none
	}
	return list[number-1]
}

// Taints of nodes that are about to go.
var leaving = []string{"ToBeDeletedByClusterAutoscaler", "karpenter.sh/disrupted", "karpenter.sh/disruption"}

// Leaving tells whether a node is being removed by its autoscaler.
func Leaving(n *corev1.Node) bool {
	return n.DeletionTimestamp != nil || slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return slices.Contains(leaving, t.Key) })
}

func isTarget(n *agentv1.Node) bool {
	return !n.Unknown && n.Ready && !n.Cordoned && !n.Deleting && !isVirtual(n) &&
		!slices.ContainsFunc(n.Taints, func(t *agentv1.Taint) bool { return slices.Contains(leaving, t.Key) })
}

// isVirtual tells whether each pod gets a machine of its own.
func isVirtual(n *agentv1.Node) bool {
	return n.Labels["eks.amazonaws.com/compute-type"] == "fargate" || n.Labels["type"] == "virtual-kubelet"
}

// unsure returns why it can't be said where a pod could run, or nothing.
func (c *cluster) unsure(p *pod) string {
	s := p.shape
	switch {
	case s.Scheduler != "" && s.Scheduler != corev1.DefaultSchedulerName:
		return "it has the scheduler " + s.Scheduler
	case s.ResourceClaims:
		return "it uses resource claims"
	case s.InlineDisks:
		return "it has a disk without a PersistentVolumeClaim"
	}
	for _, n := range p.Claims {
		if v := at(c.facts.Claims, n); v == nil || v.Unknown {
			return "one of its volumes couldn't be read"
		} else if !v.Bound {
			return "one of its volumes doesn't exist yet"
		}
	}
	terms := slices.Concat(s.PodAffinity, s.PodAntiAffinity)
	if slices.ContainsFunc(terms, func(t *agentv1.PodAffinityTerm) bool { return c.unknownSelector(t.Selector) }) ||
		slices.ContainsFunc(s.Spread, func(t *agentv1.SpreadConstraint) bool { return c.unknownSelector(t.Selector) }) {
		return "it has an affinity to namespaces by their labels"
	}
	return ""
}

func (c *cluster) unknownSelector(n int32) bool {
	s := at(c.facts.Selectors, n)
	return s == nil || s.Unknown
}

// take takes the room of a pod on a node.
func (c *cluster) take(n *node, p *pod) {
	for r, v := range p.amount {
		n.room[r] -= v
	}
	for _, h := range p.shape.HostPorts {
		n.ports = append(n.ports, hostPort{h.Port, cmp.Or(h.Protocol, "TCP"), cmp.Or(h.Ip, "0.0.0.0")})
	}
	for _, v := range p.Claims {
		n.volumes[v]++
	}
}

// giveBack is the reverse of take, for the pod that was put there last.
func (c *cluster) giveBack(n *node, p *pod) {
	for r, v := range p.amount {
		n.room[r] += v
	}
	n.ports = n.ports[:len(n.ports)-len(p.shape.HostPorts)]
	for _, v := range p.Claims {
		if n.volumes[v]--; n.volumes[v] == 0 {
			delete(n.volumes, v)
		}
	}
}

// put moves a pod to a node.
func (c *cluster) put(p *pod, n *node) {
	c.take(n, p)
	n.pods = append(n.pods, p)
	c.count(p, n, 1)
	c.log = append(c.log, step{p, n})
}

// leave takes a node out, with all pods on it.
func (c *cluster) leave(n *node) {
	n.gone = true
	c.left[n.group]--
	c.countNode(n, -1)
	c.log = append(c.log, step{nil, n})
}

// undo goes back to when the log had this length.
func (c *cluster) undo(length int) {
	for len(c.log) > length {
		s := c.log[len(c.log)-1]
		c.log = c.log[:len(c.log)-1]
		if s.pod == nil {
			s.node.gone = false
			c.left[s.node.group]++
			c.countNode(s.node, 1)
			continue
		}
		c.count(s.pod, s.node, -1)
		s.node.pods = s.node.pods[:len(s.node.pods)-1]
		c.giveBack(s.node, s.pod)
	}
}

func size(p *pod) packing.Size {
	return packing.Size{
		MemoryBytes: p.amount[resMemory], CPUCores: float64(p.amount[resCPU]) / 1000, Name: p.Namespace + "/" + p.Name,
	}
}

// move puts pods on the first of the nodes that take them. When one has no place it
// returns that one, and the others have to be moved back.
func (c *cluster) move(pods []*pod, to []*node) *pod {
	pods = packing.LargestFirst(pods, func(p *pod) packing.Size {
		s := size(p)
		for _, v := range p.amount[resFixed:] {
			s.GPUs += min(v, 1) // Rare resources are in few places.
		}
		return s
	})
	i := packing.PlaceAll(pods, packing.Places(len(to)), func(p *pod, i int) bool {
		if !c.canRun(p, to[i]) {
			return false
		}
		c.put(p, to[i])
		return true
	})
	if i < 0 {
		return nil
	}
	return pods[i]
}

// remove takes a node out and moves its pods, or changes nothing and returns the
// pod that has no place.
func (c *cluster) remove(n *node, to []*node) *pod {
	start := len(c.log)
	c.leave(n)
	var moving []*pod
	for _, p := range n.pods {
		if p.node != n || p.movable {
			moving = append(moving, p)
		}
	}
	homeless := c.move(moving, to)
	if homeless != nil {
		c.undo(start)
	}
	return homeless
}

// zones are the labels for the same thing under two names.
var zones = map[string]string{
	corev1.LabelFailureDomainBetaZone: corev1.LabelTopologyZone, corev1.LabelTopologyZone: corev1.LabelFailureDomainBetaZone,
	corev1.LabelFailureDomainBetaRegion: corev1.LabelTopologyRegion, corev1.LabelTopologyRegion: corev1.LabelFailureDomainBetaRegion,
}

// inTopology tells whether a volume with these labels can be mounted on a node. A
// volume of several zones has all of them in its label.
func inTopology(topology, labels map[string]string) bool {
	for name, value := range topology {
		has := cmp.Or(labels[name], labels[zones[name]])
		if has != "" && !slices.Contains(strings.Split(value, "__"), has) {
			return false
		}
	}
	return true
}

func nodeSelector(terms []*agentv1.NodeTerm) *nodeaffinity.LazyErrorNodeSelector {
	requirements := func(list []*agentv1.NodeRequirement) []corev1.NodeSelectorRequirement {
		out := make([]corev1.NodeSelectorRequirement, 0, len(list))
		for _, r := range list {
			out = append(out, corev1.NodeSelectorRequirement{Key: r.Key, Operator: corev1.NodeSelectorOperator(r.Operator), Values: r.Values})
		}
		return out
	}
	s := &corev1.NodeSelector{}
	for _, t := range terms {
		s.NodeSelectorTerms = append(s.NodeSelectorTerms,
			corev1.NodeSelectorTerm{MatchExpressions: requirements(t.Labels), MatchFields: requirements(t.Fields)})
	}
	return nodeaffinity.NewLazyErrorNodeSelector(s)
}
