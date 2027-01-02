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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

// The blockers that only count when Sartor drains a node itself. They are stricter than what the
// autoscalers do, and the same for all of them: what isn't known keeps a node.
const (
	// CodeNotReadable: something that matters couldn't be read.
	CodeNotReadable Code = "notReadable"
	// CodeNotManaged: no autoscaler would remove the empty node.
	CodeNotManaged Code = "notManaged"
	// CodeNodeState: the node isn't ready, was cordoned by somebody or is going already.
	CodeNodeState Code = "nodeState"
	// CodeOtherNode: another node is cordoned, going or not ready.
	CodeOtherNode Code = "otherNode"
	// CodePoolMinimum: the pool can't get smaller, or this is its last node.
	CodePoolMinimum Code = "poolMinimum"
	// CodeTooBusy: what stays on the node keeps the Cluster Autoscaler from removing it.
	CodeTooBusy Code = "tooBusy"
	// CodeNothingToMove: the node has no pods that have to go.
	CodeNothingToMove Code = "nothingToMove"
	CodeJob           Code = "job"
	CodeLocalVolume   Code = "localVolume"
	CodeGPU           Code = "gpu"
	CodePodNotReady   Code = "podNotReady"
	CodePodLeaving    Code = "podLeaving"
	// CodeToleratesCordon: the pod could come back to the cordoned node.
	CodeToleratesCordon Code = "toleratesCordon"
	// CodeAgent: the agent itself runs there, or it isn't known where it runs.
	CodeAgent  Code = "agent"
	CodeNoRoom Code = "noRoom"
	// CodeNotSure: it can't be said where a pod could run.
	CodeNotSure Code = "notSure"
)

// DrainCodes are all codes that a DrainBlocker can have besides Codes.
var DrainCodes = []Code{
	CodeNotReadable, CodeNotManaged, CodeNodeState, CodeOtherNode, CodePoolMinimum, CodeTooBusy, CodeNothingToMove, CodeJob, CodeLocalVolume,
	CodeGPU, CodePodNotReady, CodePodLeaving, CodeToleratesCordon, CodeAgent, CodeNoRoom, CodeNotSure,
}

// oldStatusForDrain is when a Cluster Autoscaler probably doesn't run any more.
const oldStatusForDrain = 15 * time.Minute

// DrainPlan is what happens to a node that is drained. It can only be executed without Blockers.
type DrainPlan struct {
	Node       string     `json:"node"`
	NodeUID    string     `json:"nodeUID"`
	Autoscaler Autoscaler `json:"autoscaler,omitempty"`
	Pool       string     `json:"pool,omitempty"`
	// CollectedAt is when the cluster was read for it.
	CollectedAt time.Time `json:"collectedAt"`
	// Evict are the pods in the order in which they are evicted, one after the other.
	Evict []DrainPod `json:"evict"`
	// Stay are those of DaemonSets and of the kubelet, which go with the node.
	Stay     []DrainPod     `json:"stay"`
	Blockers []DrainBlocker `json:"blockers"`

	nodeVersion string
}

// DrainPod is a pod of a DrainPlan.
type DrainPod struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
	Workload  Object `json:"workload"`
	// FitsOn is a node that has room for it. The scheduler can choose another one.
	FitsOn string `json:"fitsOn,omitempty"`
	// DataLost are the volumes whose content is gone with the pod, which its annotations allow.
	DataLost []string `json:"dataLost,omitempty"`

	// Version is the resourceVersion that was checked.
	Version string `json:"-"`
}

// DrainBlocker is why a node isn't drained.
type DrainBlocker struct {
	Code   Code   `json:"code"`
	Object Object `json:"object"`
	// Workload is the one whose pod it is about, or nil.
	Workload *Object `json:"workload,omitempty"`
	Message  string  `json:"message"`
	Fix      *Fix    `json:"fix,omitempty"`
	// Temporary blockers can go by themselves. A drain that has begun waits for that for a while.
	Temporary bool `json:"temporary"`
}

// Digest stands for what somebody approves: the node, the pods that are evicted, and what is lost.
// It leaves out where the pods may go, because the scheduler decides that.
func (p *DrainPlan) Digest() string {
	type evicted struct {
		Namespace, Name, UID string
		Workload             Object
		DataLost             []string
	}
	content := struct {
		Node, UID string
		Evict     []evicted
	}{Node: p.Node, UID: p.NodeUID, Evict: []evicted{}}
	for _, e := range p.Evict {
		content.Evict = append(content.Evict, evicted{e.Namespace, e.Name, e.UID, e.Workload, append([]string{}, e.DataLost...)})
	}
	encoded, err := json.Marshal(content)
	if err != nil {
		panic(err) // It has only strings.
	}
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// NodeVersion is the resourceVersion of the node that was checked.
func (p *DrainPlan) NodeVersion() string { return p.nodeVersion }

// DrainAnswer is what an agent answers when it is asked for a plan.
type DrainAnswer struct {
	// Plan is that of the first node that nothing keeps, or nil.
	Plan *DrainPlan `json:"plan,omitempty"`
	// Blocked are the nodes that were tried before, without their pods. Not all are there.
	Blocked []*DrainPlan `json:"blocked"`
	// Nodes is how many nodes were looked at.
	Nodes int `json:"nodes"`
}

// maxBlocked and maxBlockers limit an answer.
const maxBlocked, maxBlockers = 50, 10

// Answer plans for the first of these nodes that can go. Without only, it tries the others
// afterwards, except for those in skip.
func (d *Drains) Answer(names, skip []string, only bool) *DrainAnswer {
	a := &DrainAnswer{Blocked: []*DrainPlan{}}
	if !only {
		names = append(slices.Clone(names), d.Nodes()...)
	}
	tried := map[string]bool{}
	for _, name := range skip {
		tried[name] = true
	}
	for _, name := range names {
		if tried[name] {
			continue
		}
		tried[name] = true
		plan := d.Plan(name)
		if plan == nil {
			continue // It is gone.
		}
		a.Nodes++
		if len(plan.Blockers) == 0 {
			a.Plan = plan
			break
		}
		plan.Blockers = plan.Blockers[:min(len(plan.Blockers), maxBlockers)]
		if !only {
			plan.Evict, plan.Stay = []DrainPod{}, []DrainPod{}
		}
		if len(a.Blocked) < maxBlocked {
			a.Blocked = append(a.Blocked, plan)
		}
	}
	return a
}

// DrainOptions are what the facts don't say.
type DrainOptions struct {
	CollectedAt time.Time
	// AgentNamespace and AgentName are those of the pod that drains.
	AgentNamespace, AgentName string
	// Running is the node that Sartor is draining, and Evicted are the UIDs of the pods it has
	// already asked to go.
	Running string
	Evicted map[string]bool
	// RemovalTimeout is how long Sartor waits for an empty node to be removed.
	RemovalTimeout time.Duration
	// General are blockers of every node that the facts don't show.
	General []DrainBlocker
}

// Drains makes plans for the nodes of a cluster as it was read.
type Drains struct {
	*assessment
	opts    DrainOptions
	general []DrainBlocker
}

// NewDrains needs facts with the UIDs of the nodes and pods.
func NewDrains(facts *agentv1.NodeFacts, opts DrainOptions) *Drains {
	d := &Drains{assessment: newAssessment(facts, Options{CollectedAt: opts.CollectedAt}), opts: opts, general: slices.Clone(opts.General)}
	for _, kind := range facts.Missing {
		d.general = append(d.general, DrainBlocker{
			Code: CodeNotReadable, Object: Object{Kind: kind}, Message: fmt.Sprintf("The objects of the kind %s couldn't be read.", kind),
		})
	}
	to := d.others(nil)
	for _, p := range d.pods {
		if p.node == nil && !p.Gated && p.Deleted == 0 && !p.daemon() {
			d.move([]*pod{p}, to) // It gets its place before those that are moved.
		}
	}
	return d
}

// Nodes returns the names of all nodes.
func (d *Drains) Nodes() []string {
	names := make([]string, 0, len(d.nodes))
	for _, n := range d.nodes {
		if !n.Unknown {
			names = append(names, n.Name)
		}
	}
	slices.Sort(names)
	return names
}

// others returns where pods of a node can go.
func (d *Drains) others(n *node) []*node {
	to := slices.DeleteFunc(slices.Clone(d.nodes), func(o *node) bool { return o == n || !o.target })
	slices.SortFunc(to, func(a, b *node) int { return strings.Compare(a.Name, b.Name) })
	return to
}

// Plan returns what draining a node does, or nil if there is no such node.
func (d *Drains) Plan(name string) *DrainPlan {
	i := slices.IndexFunc(d.nodes, func(n *node) bool { return n.Name == name })
	if i < 0 {
		return nil
	}
	n := d.nodes[i]
	plan := &DrainPlan{
		Node: n.Name, NodeUID: n.Uid, Autoscaler: n.manager, Pool: n.pool, CollectedAt: d.opts.CollectedAt.UTC(),
		Evict: []DrainPod{}, Stay: []DrainPod{}, Blockers: []DrainBlocker{}, nodeVersion: n.ResourceVersion,
	}
	c := &drainCheck{Drains: d, node: n, plan: plan, running: d.opts.Running == n.Name}
	c.plan.Blockers = append(c.plan.Blockers, d.general...)
	c.checkNode()
	c.checkPods()
	c.checkRoom()
	slices.SortStableFunc(plan.Blockers, func(a, b DrainBlocker) int {
		switch {
		case a.Temporary == b.Temporary:
			return 0
		case a.Temporary:
			return 1
		}
		return -1
	})
	return plan
}

type drainCheck struct {
	*Drains
	node    *node
	plan    *DrainPlan
	running bool
}

// block adds a blocker, unless there is one for the same reason and object.
func (c *drainCheck) block(b DrainBlocker) {
	i := slices.IndexFunc(c.plan.Blockers, func(o DrainBlocker) bool { return o.Code == b.Code && o.Object == b.Object })
	switch {
	case i < 0:
		c.plan.Blockers = append(c.plan.Blockers, b)
	case c.plan.Blockers[i].Temporary && !b.Temporary:
		c.plan.Blockers[i] = b
	}
}

func (c *drainCheck) blockNode(code Code, temporary bool, format string, args ...any) {
	c.block(DrainBlocker{Code: code, Object: Object{Kind: kindNode, Name: c.node.Name}, Temporary: temporary, Message: fmt.Sprintf(format, args...)})
}

func (c *drainCheck) blockPod(p *pod, code Code, temporary bool, message, fix, warning string) {
	w := p.workload()
	b := DrainBlocker{Code: code, Object: w, Workload: &w, Temporary: temporary, Message: message}
	if fix != "" {
		b.Fix = &Fix{Text: fix, Warning: warning, Git: gitFix(code, p)}
	}
	c.block(b)
}

func (c *drainCheck) checkNode() {
	n := c.node
	switch {
	case n.Unknown || n.Uid == "" || n.ResourceVersion == "":
		c.blockNode(CodeNotReadable, false, "The node couldn't be read.")
		return
	case n.unreadable:
		c.blockNode(CodeNotManaged, false, "It couldn't be read whether there is a Cluster Autoscaler.")
	case n.manager == "":
		c.blockNode(CodeNotManaged, false, "Nothing would remove the empty node. %s", n.unmanaged)
	}
	switch {
	case c.leaving(n):
		c.blockNode(CodeNodeState, false, "The node is being removed already.")
	case n.Cordoned && !c.running:
		c.blockNode(CodeNodeState, false, "Somebody has cordoned the node.")
	case !n.Ready:
		c.blockNode(CodeNodeState, true, "The node isn't ready.")
	}
	for _, name := range []string{annotationDisrupt, annotationScale} {
		if v := n.Annotations[name]; v != "" && v != notSet {
			c.block(DrainBlocker{
				Code: CodeNodeAnnotation, Object: Object{Kind: kindNode, Name: n.Name}, Message: fmt.Sprintf("The node %s has the annotation %s: %q.", n.Name, name, v),
				Fix: &Fix{Text: "Remove the annotation from the node, and from what sets it.", Warning: "Its pods can be moved then."},
			})
		}
	}
	for _, o := range c.nodes {
		if o == n || isVirtual(o.Node) {
			continue
		}
		if why := c.disturbed(o); why != "" {
			c.block(DrainBlocker{
				Code: CodeOtherNode, Object: Object{Kind: kindNode, Name: o.Name}, Temporary: true,
				Message: fmt.Sprintf("The node %s %s. Only one node of a cluster goes at a time.", o.Name, why),
			})
			break
		}
	}
	c.checkPool()
}

// disturbed says what is wrong with another node, or nothing.
func (c *drainCheck) disturbed(n *node) string {
	switch {
	case n.Unknown:
		return "couldn't be read"
	case c.leaving(n):
		return "is being removed"
	case n.Cordoned:
		return "is cordoned"
	case !n.Ready:
		return "isn't ready"
	}
	return ""
}

func (c *drainCheck) checkPool() {
	n := c.node
	if n.manager == "" {
		return
	}
	pool := cmp.Or(n.pool, "it is in")
	if !slices.ContainsFunc(c.nodes, func(o *node) bool { return o != n && o.manager == n.manager && o.pool == n.pool && o.target }) {
		c.blockNode(CodePoolMinimum, false, "It is the last node of the pool %s that pods can run on.", pool)
	}
	if n.manager == Karpenter {
		c.checkNodePool(c.pools[n.pool])
		return
	}
	switch at := c.ca.facts.StatusAt; {
	case at == 0:
		c.blockNode(CodeNotReadable, false, "The Cluster Autoscaler has no status, so it isn't known whether it runs.")
	case c.now.Sub(time.Unix(at, 0)) > oldStatusForDrain:
		c.blockNode(CodeNotManaged, false, "The status of the Cluster Autoscaler is from %s, so it doesn't seem to run.", clock(time.Unix(at, 0)))
	}
	switch {
	case n.group == nil:
		c.blockNode(CodePoolMinimum, false, "The minimum size of its node group isn't known, so it may have to stay.")
	case c.left[n.group] <= 0:
		c.blockNode(CodePoolMinimum, false, "Its node group %s can't get smaller than %s.", n.group.Name, count(n.group.MinSize, "node"))
	}
	if m := c.ca.facts.GetMinReplicaCount(); m > 0 {
		c.blockNode(CodeNotSure, false, "The Cluster Autoscaler runs with --min-replica-count=%d. Sartor can't tell which nodes that keeps.", m)
	}
	if !c.ca.thresholdSure {
		c.blockNode(CodeNotReadable, false, "The utilization threshold of the Cluster Autoscaler can't be read.")
		return
	}
	all := n.pods
	n.pods = slices.DeleteFunc(slices.Clone(all), func(p *pod) bool { return !p.daemon() && !p.Static })
	part, busy := c.busy(n)
	n.pods = all
	if busy {
		c.blockNode(CodeTooBusy, false, "The pods that stay request %.0f%% of the node, and the Cluster Autoscaler only removes nodes below its threshold.", 100*part)
	}
}

// checkNodePool finds out whether Karpenter would remove the node once it is empty.
func (c *drainCheck) checkNodePool(p *agentv1.NodePool) {
	if p == nil {
		c.blockNode(CodeNotReadable, false, "There is no NodePool %s.", c.node.pool)
		return
	}
	pool := Object{Group: groupKarpenter, Kind: "NodePool", Name: p.Name}
	if effect, message := budgets(p.Budgets, "Empty", c.now); effect != "" {
		c.block(DrainBlocker{Code: CodeBudgetZero, Object: pool, Temporary: effect == Temporary, Message: fmt.Sprintf("%s %s", pool, message)})
	}
	if after, err := time.ParseDuration(p.ConsolidateAfter); err == nil && c.opts.RemovalTimeout > 0 && after >= c.opts.RemovalTimeout {
		c.block(DrainBlocker{
			Code: CodeConsolidationOff, Object: pool,
			Message: fmt.Sprintf("%s has consolidateAfter: %s, and Sartor only waits %s until an empty node is removed.", pool, p.ConsolidateAfter, c.opts.RemovalTimeout),
		})
	}
}

func (c *drainCheck) checkPods() {
	n := c.node
	if c.opts.AgentName == "" || !slices.ContainsFunc(c.pods, func(p *pod) bool { return c.isAgent(p) && p.node != nil }) {
		c.blockNode(CodeAgent, false, "It isn't known on which node the agent itself runs.")
	}
	for _, f := range c.findingsOf(n) {
		if f.effect != NoEffect {
			c.found(f)
		}
	}
	for _, p := range n.pods {
		if p.node != n {
			continue // It is waiting, and was only put there to keep its place.
		}
		out := DrainPod{Namespace: p.Namespace, Name: p.Name, UID: p.Uid, Workload: p.workload(), Version: p.ResourceVersion}
		switch {
		case c.isAgent(p):
			c.blockPod(p, CodeAgent, false, "The agent itself runs on the node.", "", "")
		case p.daemon() || p.Static:
			c.plan.Stay = append(c.plan.Stay, out)
			continue
		case p.Deleted > 0:
			if !c.opts.Evicted[p.Uid] {
				c.blockPod(p, CodePodLeaving, true, fmt.Sprintf("The pod %s/%s is stopping already.", p.Namespace, p.Name), "", "")
			}
			continue
		}
		p.movable = true // Also what an autoscaler doesn't wait for.
		for _, v := range p.shape.LocalVolumes {
			out.DataLost = append(out.DataLost, v.Name) // What a hostPath has goes with the node.
		}
		slices.Sort(out.DataLost)
		c.checkPod(p)
		c.plan.Evict = append(c.plan.Evict, out)
	}
	for _, list := range [][]DrainPod{c.plan.Evict, c.plan.Stay} {
		slices.SortFunc(list, func(a, b DrainPod) int {
			return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
		})
	}
	if len(c.plan.Evict) == 0 && !c.running {
		c.blockNode(CodeNothingToMove, true, "No pod has to be moved from the node, so its autoscaler removes it by itself if it may.")
	}
}

func (c *drainCheck) isAgent(p *pod) bool {
	return p.Namespace == c.opts.AgentNamespace && p.Name == c.opts.AgentName
}

// found adds what also keeps an autoscaler from removing the node.
func (c *drainCheck) found(f finding) {
	b := DrainBlocker{Code: f.code, Object: f.object, Message: f.message, Fix: f.fixed(), Temporary: f.effect == Temporary}
	if f.pod != nil {
		w := f.pod.workload()
		b.Workload = &w
	}
	c.block(b)
}

func (c *drainCheck) checkPod(p *pod) {
	s, w := p.shape, p.workload()
	if p.Uid == "" || p.ResourceVersion == "" {
		c.blockPod(p, CodeNotReadable, false, fmt.Sprintf("The pod %s/%s couldn't be read.", p.Namespace, p.Name), "", "")
	}
	safe := s.Annotations[annotationSafe]
	switch safe {
	case "", yes:
	case "on-completion":
		c.blockPod(p, CodeNotSafeToEvict, true, fmt.Sprintf("Pods of %s have the annotation %s: on-completion.", w, annotationSafe), "", "")
	default:
		c.blockPod(p, CodeNotSafeToEvict, false, fmt.Sprintf("Pods of %s have the annotation %s: %q.", w, annotationSafe, safe),
			"Remove the annotation from the pods.", "The pods can be restarted on another node at any time.")
	}
	c.checkDoNotDisrupt(p)
	switch {
	case p.owner == nil:
		c.blockPod(p, CodePodWithoutController, false, fmt.Sprintf("%s has no controller, so nothing would create it again on another node.", w),
			"Run it with a Deployment or a StatefulSet, or delete it.", "")
	case p.job():
		c.blockPod(p, CodeJob, true, fmt.Sprintf("The pod %s/%s belongs to a Job, whose work would be lost.", p.Namespace, p.Name), "", "")
	case safe != yes && !slices.Contains(replicated, p.owner.Kind):
		c.blockPod(p, CodeCustomController, false,
			fmt.Sprintf("Pods of %s are run by a %s. It isn't known whether it creates them again.", w, p.owner.Kind),
			fmt.Sprintf(`Set the annotation %s: "true" on the pods if their controller creates them again.`, annotationSafe),
			"Sartor and the Cluster Autoscaler then skip their checks for local storage and system pods too.")
	}
	if safe != yes {
		c.checkUnsafe(p)
	}
	if slices.ContainsFunc(p.Claims, func(v int32) bool { return at(c.facts.Claims, v).GetLocal() }) {
		c.blockPod(p, CodeLocalVolume, false, fmt.Sprintf("Pods of %s use a PersistentVolume on a node, so they can't start anywhere else with their data.", w),
			"Use storage that other nodes can mount.", "The data has to be copied to the new volume.")
	}
	if p.unsure != "" {
		c.blockPod(p, CodeNotSure, false, fmt.Sprintf("It can't be said where the pod %s/%s could run: %s.", p.Namespace, p.Name, p.unsure), "", "")
	}
	if !hasUntolerated([]corev1.Taint{{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}}, s.Tolerations) {
		c.blockPod(p, CodeToleratesCordon, false, fmt.Sprintf("Pods of %s tolerate the taint %s, so they can come back to the cordoned node.", w, corev1.TaintNodeUnschedulable),
			"Name the taints that the pods have to tolerate instead of all.", "")
	}
	if !p.Ready {
		c.blockPod(p, CodePodNotReady, true, fmt.Sprintf("The pod %s/%s isn't ready.", p.Namespace, p.Name), "", "")
	}
	c.evictable(p, c.found, false)
}

// checkUnsafe has the rules that the annotation safe-to-evict: "true" turns off.
func (c *drainCheck) checkUnsafe(p *pod) {
	s, w := p.shape, p.workload()
	if volumes := localVolumes(s); len(volumes) > 0 {
		c.blockPod(p, CodeLocalStorage, false, fmt.Sprintf("Pods of %s keep data on their node (%s).", w, strings.Join(volumes, ", ")),
			fmt.Sprintf("Set the annotation %s: %q on the pods if the data can be lost.", annotationVolumes, strings.Join(volumes, ",")),
			"What is in these volumes is lost when a pod is moved.")
	}
	if p.Namespace == "kube-system" && len(p.Budgets) == 0 {
		c.blockPod(p, CodeSystemPod, false, fmt.Sprintf("Pods of %s run in kube-system without a PodDisruptionBudget.", w),
			"Add a PodDisruptionBudget for them that allows one disruption.", "")
	}
	for name := range s.Requests {
		if isGPU(name) {
			c.blockPod(p, CodeGPU, false, fmt.Sprintf("Pods of %s use a GPU (%s). They can take long to start, and may lose their work.", w, name),
				fmt.Sprintf(`Set the annotation %s: "true" on the pods if they can be moved at any time.`, annotationSafe),
				"Sartor and the Cluster Autoscaler then skip their checks for local storage and system pods too.")
		}
	}
}

// checkDoNotDisrupt counts on every node, whatever removes it.
func (c *drainCheck) checkDoNotDisrupt(p *pod) {
	value, w := p.shape.Annotations[annotationDisrupt], p.workload()
	if value == "" || value == notSet {
		return
	}
	if d, err := time.ParseDuration(value); err == nil && d > 0 && p.Started > 0 {
		if c.now.Before(time.Unix(p.Started, 0).Add(d)) {
			c.blockPod(p, CodeDoNotDisrupt, true, fmt.Sprintf("Pods of %s have the annotation %s: %q, and haven't run for that long.", w, annotationDisrupt, value), "", "")
		}
		return
	}
	c.blockPod(p, CodeDoNotDisrupt, false, fmt.Sprintf("Pods of %s have the annotation %s: %q.", w, annotationDisrupt, value),
		"Remove the annotation from the pods.", "The pods can be restarted on another node at any time.")
}

// isGPU tells whether a resource is a GPU, or a part of one.
func isGPU(name string) bool {
	return strings.HasPrefix(name, "nvidia.com/") || strings.Contains(name, "gpu")
}

func (c *drainCheck) checkRoom() {
	if len(c.plan.Evict) == 0 {
		return
	}
	for _, p := range c.node.pods {
		if p.replaced != nil && p.movable {
			before := p.amount
			p.amount = p.replaced // The room that it takes now doesn't matter, because nothing goes to this node.
			defer func() { p.amount = before }()
		}
	}
	start := len(c.log)
	defer c.undo(start)
	if p := c.remove(c.node, c.others(c.node)); p != nil {
		// With another blocker, the pod can be one that fits nowhere because of that.
		c.blockPod(p, CodeNoRoom, true, fmt.Sprintf("The pod %s/%s fits on no other node.", p.Namespace, p.Name), "", "")
		return
	}
	for _, s := range c.log[start:] {
		if s.pod == nil {
			continue
		}
		for i := range c.plan.Evict {
			if e := &c.plan.Evict[i]; e.Namespace == s.pod.Namespace && e.Name == s.pod.Name {
				e.FitsOn = s.node.Name
			}
		}
	}
}
