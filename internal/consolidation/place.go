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
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	schedulinghelpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

// counter counts pods for one rule by the value of a label of their nodes, such as
// how many pods of a workload are in each zone.
type counter struct {
	domain []int32 // of each node, or -1 when nothing counts there
	pods   []int32 // by domain
	nodes  []int32 // by domain
	total  int32
	// least and count are the answer of fewest, while known is true.
	least int32
	count int
	known bool
}

type spreadRule struct {
	*agentv1.SpreadConstraint
	counter *counter
	// self are the label groups that the rule counts.
	self map[int32]bool
}

// podRules are the rules of a shape between pods.
type podRules struct {
	nodes        *nodeaffinity.LazyErrorNodeSelector
	affinity     []*counter
	affinitySelf map[int32]bool // the label groups that meet all terms themselves
	anti         []*counter
	spread       []spreadRule
}

type shapeKey struct {
	shape   int32
	anyNode bool
}

func (c *cluster) selects(selector int32) map[int32]bool {
	set, ok := c.selections[selector]
	if !ok {
		set = map[int32]bool{}
		if s := at(c.facts.Selectors, selector); s != nil {
			for _, g := range s.LabelGroups {
				if g > 0 {
					set[g] = true
				}
			}
		}
		c.selections[selector] = set
	}
	return set
}

// addCounters prepares the rules between pods, and counts the pods as they are.
func (c *cluster) addCounters() {
	groups := 0
	for _, p := range c.pods {
		groups = max(groups, int(p.labels))
	}
	for _, s := range c.facts.Selectors {
		for _, g := range s.LabelGroups {
			groups = max(groups, int(g))
		}
	}
	c.byGroup, c.forbids = make([][]*counter, groups+1), make([][]*counter, groups+1)
	c.byShape, c.rules = make([][]*counter, len(c.facts.Shapes)+1), make([]podRules, len(c.facts.Shapes)+1)

	set := &counterSet{cluster: c, domains: map[string][]int32{}, known: map[string]*counter{}}
	for i, s := range c.facts.Shapes {
		number := int32(i + 1)
		set.affinity(number, s)
		set.antiAffinity(number, s)
		set.spread(number, s)
	}
	for _, n := range c.nodes {
		c.countNode(n, 1)
	}
}

// counterSet makes counters, one for all rules that count the same.
type counterSet struct {
	*cluster
	domains map[string][]int32 // of each node, by label
	known   map[string]*counter
}

// domainsOf numbers the values of a label, and returns that of each node.
func (c *counterSet) domainsOf(label string) []int32 {
	if out, ok := c.domains[label]; ok {
		return out
	}
	out := make([]int32, 0, len(c.nodes))
	values := map[string]int32{}
	for _, n := range c.nodes {
		v, ok := n.Labels[label]
		if !ok || n.Unknown {
			out = append(out, -1)
			continue
		}
		if _, ok := values[v]; !ok {
			values[v] = int32(len(values))
		}
		out = append(out, values[v])
	}
	c.domains[label] = out
	return out
}

// get returns the counter with this key, and whether it is new. Only nodes for which
// eligible returns true count, or all without it.
func (c *counterSet) get(key, label string, eligible func(*node) bool) (*counter, bool) {
	if old := c.known[key]; old != nil {
		return old, false
	}
	out := &counter{domain: c.domainsOf(label)}
	if eligible != nil {
		out.domain = slices.Clone(out.domain)
		for i, n := range c.nodes {
			if !eligible(n) {
				out.domain[i] = -1
			}
		}
	}
	size := 0
	for _, d := range out.domain {
		size = max(size, int(d)+1)
	}
	out.pods, out.nodes = make([]int32, size), make([]int32, size)
	c.known[key] = out
	c.counters = append(c.counters, out)
	return out, true
}

// counting returns a counter of the pods with these labels.
func (c *counterSet) counting(key, label string, groups map[int32]bool, eligible func(*node) bool) *counter {
	out, isNew := c.get(key, label, eligible)
	if isNew {
		for g := range groups {
			c.byGroup[g] = append(c.byGroup[g], out)
		}
	}
	return out
}

func (c *counterSet) affinity(number int32, s *agentv1.PodShape) {
	if len(s.PodAffinity) == 0 {
		return
	}
	// A pod only counts when it meets all of the terms.
	all := maps.Clone(c.selects(s.PodAffinity[0].Selector))
	key := "all"
	for _, t := range s.PodAffinity {
		key += fmt.Sprintf(" %d", t.Selector)
		one := c.selects(t.Selector)
		maps.DeleteFunc(all, func(g int32, _ bool) bool { return !one[g] })
	}
	r := &c.rules[number]
	for _, t := range s.PodAffinity {
		r.affinity = append(r.affinity, c.counting(key+"/"+t.TopologyKey, t.TopologyKey, all, nil))
	}
	r.affinitySelf = all
}

func (c *counterSet) antiAffinity(number int32, s *agentv1.PodShape) {
	r := &c.rules[number]
	for _, t := range s.PodAntiAffinity {
		groups := c.selects(t.Selector)
		r.anti = append(r.anti, c.counting(fmt.Sprintf("all %d/%s", t.Selector, t.TopologyKey), t.TopologyKey, groups, nil))
		holders, isNew := c.get(fmt.Sprintf("holders %d/%s", t.Selector, t.TopologyKey), t.TopologyKey, nil)
		if isNew {
			for g := range groups {
				c.forbids[g] = append(c.forbids[g], holders)
			}
		}
		if !slices.Contains(c.byShape[number], holders) {
			c.byShape[number] = append(c.byShape[number], holders)
		}
	}
}

func (c *counterSet) spread(number int32, s *agentv1.PodShape) {
	r := &c.rules[number]
	for _, t := range s.Spread {
		eligible := func(n *node) bool {
			for _, other := range s.Spread {
				if _, ok := n.Labels[other.TopologyKey]; !ok {
					return false
				}
			}
			return (t.IgnoreNodeAffinity || c.matchesNode(number, n)) && (!t.HonorNodeTaints || c.tolerates(s, n))
		}
		groups := c.selects(t.Selector)
		key := fmt.Sprintf("spread %d/%s of %d %t %t", t.Selector, t.TopologyKey, number, t.IgnoreNodeAffinity, t.HonorNodeTaints)
		r.spread = append(r.spread, spreadRule{t, c.counting(key, t.TopologyKey, groups, eligible), groups})
	}
}

func (k *counter) add(n *node, by int32) {
	if d := k.domain[n.index]; d >= 0 {
		k.pods[d] += by
		k.total += by
		k.known = false
	}
}

// count adds a pod on a node to the counters, or takes it out.
func (c *cluster) count(p *pod, n *node, by int32) {
	for _, k := range c.byGroup[p.labels] {
		k.add(n, by)
	}
	for _, k := range c.byShape[p.shapeNumber] {
		k.add(n, by)
	}
}

// countNode does it for a node and all of its pods.
func (c *cluster) countNode(n *node, by int32) {
	for _, k := range c.counters {
		if d := k.domain[n.index]; d >= 0 {
			k.nodes[d] += by
			k.known = false
		}
	}
	for _, p := range n.pods {
		c.count(p, n, by)
	}
}

// here is how many pods count in the domain of a node, and false without one.
func (k *counter) here(n *node) (int32, bool) {
	d := k.domain[n.index]
	if d < 0 {
		return 0, false
	}
	return k.pods[d], true
}

// fewest is how many pods the domain with the fewest has, and how many domains
// there are.
func (k *counter) fewest() (int32, int) {
	if k.known {
		return k.least, k.count
	}
	least, n := int32(math.MaxInt32), 0
	for d, nodes := range k.nodes {
		if nodes > 0 {
			least = min(least, k.pods[d])
			n++
		}
	}
	if n == 0 {
		least = 0
	}
	k.least, k.count, k.known = least, n, true
	return least, n
}

// canRun tells whether the scheduler could put a pod on a node. It says no when it
// isn't sure.
func (c *cluster) canRun(p *pod, n *node) bool {
	if !n.target || n.gone || p.unsure != "" {
		return false
	}
	for r, v := range p.amount {
		if v > 0 && v > n.room[r] {
			return false
		}
	}
	return c.allows(p, n) && freePorts(p, n) && c.freeVolumes(p, n) && c.betweenPods(p, n)
}

// allows checks what depends only on the pod and the node.
func (c *cluster) allows(p *pod, n *node) bool {
	if !c.shapeAllows(p.shapeNumber, p.anyNode, n) {
		return false
	}
	for _, v := range p.Claims {
		// Karpenter ignores on which node a local volume is.
		if !p.anyVolume && !c.canMount(v, n, p.node != nil && p.node.manager == Karpenter) {
			return false
		}
	}
	return true
}

// remembered keeps the answers for each node.
func remembered(answers []int8, n *node, find func() bool) bool {
	if answers[n.index] == 0 {
		answers[n.index] = -1
		if find() {
			answers[n.index] = 1
		}
	}
	return answers[n.index] > 0
}

func (c *cluster) shapeAllows(number int32, anyNode bool, n *node) bool {
	key := shapeKey{number, anyNode}
	if c.shapeFits[key] == nil {
		c.shapeFits[key] = make([]int8, len(c.nodes))
	}
	return remembered(c.shapeFits[key], n, func() bool {
		return c.tolerates(at(c.facts.Shapes, number), n) && (anyNode || c.matchesNode(number, n))
	})
}

// matchesNode checks the node selector and the affinity to nodes.
func (c *cluster) matchesNode(number int32, n *node) bool {
	s := at(c.facts.Shapes, number)
	for k, v := range s.GetNodeSelector() {
		if has, ok := n.Labels[k]; !ok || has != v {
			return false
		}
	}
	if len(s.GetNodeAffinity()) == 0 {
		return true
	}
	r := &c.rules[number]
	if r.nodes == nil {
		r.nodes = nodeSelector(s.NodeAffinity)
	}
	return matches(r.nodes, n)
}

func matches(s *nodeaffinity.LazyErrorNodeSelector, n *node) bool {
	ok, err := s.Match(n.object)
	return ok && err == nil
}

func (c *cluster) tolerates(s *agentv1.PodShape, n *node) bool {
	return !hasUntolerated(n.object.Spec.Taints, s.GetTolerations())
}

// hasUntolerated tells whether a taint keeps a pod with these tolerations away.
func hasUntolerated(taints []corev1.Taint, tolerations []*agentv1.Toleration) bool {
	if len(taints) == 0 {
		return false
	}
	list := make([]corev1.Toleration, 0, len(tolerations))
	for _, t := range tolerations {
		list = append(list, corev1.Toleration{
			Key: t.Key, Operator: corev1.TolerationOperator(t.Operator), Value: t.Value, Effect: corev1.TaintEffect(t.Effect),
		})
	}
	_, found := schedulinghelpers.FindMatchingUntoleratedTaint(logr.Discard(), taints, list, func(t *corev1.Taint) bool {
		return t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute
	}, false)
	return found
}

func (c *cluster) canMount(claim int32, n *node, anyHost bool) bool {
	v := at(c.facts.Claims, claim)
	if !inTopology(v.GetTopology(), n.Labels) {
		return false
	}
	if len(v.GetNodeAffinity()) == 0 {
		return true
	}
	if v.Local && anyHost {
		return len(withoutHost(v.NodeAffinity)) == 0 || matches(nodeSelector(withoutHost(v.NodeAffinity)), n)
	}
	if c.mounts[claim] == nil {
		c.mounts[claim] = nodeSelector(v.NodeAffinity)
	}
	return matches(c.mounts[claim], n)
}

// withoutHost leaves out the requirements for the name of the node. It returns
// nothing when a term has no others.
func withoutHost(terms []*agentv1.NodeTerm) []*agentv1.NodeTerm {
	var out []*agentv1.NodeTerm
	for _, t := range terms {
		rest := slices.DeleteFunc(slices.Clone(t.Labels), func(r *agentv1.NodeRequirement) bool { return r.Key == corev1.LabelHostname })
		if len(rest) == 0 && len(t.Fields) == 0 {
			return nil
		}
		out = append(out, &agentv1.NodeTerm{Labels: rest, Fields: t.Fields})
	}
	return out
}

func freePorts(p *pod, n *node) bool {
	const anyIP = "0.0.0.0"
	for _, h := range p.shape.HostPorts {
		want := hostPort{h.Port, h.Protocol, h.Ip}
		if want.protocol == "" {
			want.protocol = "TCP"
		}
		if want.ip == "" {
			want.ip = anyIP
		}
		for _, used := range n.ports {
			if used.port == want.port && used.protocol == want.protocol && (used.ip == want.ip || used.ip == anyIP || want.ip == anyIP) {
				return false
			}
		}
	}
	return true
}

// freeVolumes checks how many volumes of each driver a node can have.
func (c *cluster) freeVolumes(p *pod, n *node) bool {
	if len(n.VolumeLimits) == 0 || len(p.Claims) == 0 {
		return true
	}
	more := map[string]int32{}
	for i, v := range p.Claims {
		if driver := at(c.facts.Claims, v).GetDriver(); driver != "" && n.volumes[v] == 0 && !slices.Contains(p.Claims[:i], v) {
			more[driver]++
		}
	}
	for driver, count := range more {
		limit, ok := n.VolumeLimits[driver]
		if !ok {
			continue
		}
		for v := range n.volumes {
			if at(c.facts.Claims, v).GetDriver() == driver {
				count++
			}
		}
		if count > limit {
			return false
		}
	}
	return true
}

// betweenPods checks the rules of the pod about others, and those of others about it.
func (c *cluster) betweenPods(p *pod, n *node) bool {
	for _, k := range c.forbids[p.labels] {
		if count, ok := k.here(n); ok && count > 0 {
			return false
		}
	}
	r := &c.rules[p.shapeNumber]
	for _, k := range r.anti {
		if count, ok := k.here(n); ok && count > 0 {
			return false
		}
	}
	met, none := true, true
	for _, k := range r.affinity {
		count, ok := k.here(n)
		if !ok {
			return false
		}
		met = met && count > 0
		// The first of a group of pods that want to be together can run anywhere.
		none = none && k.total == 0
	}
	if !met && (!none || !r.affinitySelf[p.labels]) {
		return false
	}
	for _, s := range r.spread {
		count, ok := s.counter.here(n)
		if !ok {
			return false
		}
		least, domains := s.counter.fewest()
		if int32(domains) < s.MinDomains {
			least = 0
		}
		if s.self[p.labels] {
			count++
		}
		if count-least > s.MaxSkew {
			return false
		}
	}
	return true
}
