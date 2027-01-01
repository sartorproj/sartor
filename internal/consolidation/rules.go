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
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

const (
	groupKarpenter    = "karpenter.sh"
	annotationDisrupt = "karpenter.sh/do-not-disrupt"
	annotationEvict   = "karpenter.sh/do-not-evict"
	annotationSafe    = "cluster-autoscaler.kubernetes.io/safe-to-evict"
	annotationVolumes = "cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes"
	annotationScale   = "cluster-autoscaler.kubernetes.io/scale-down-disabled"

	kindPDB = "PodDisruptionBudget"

	// neverRecovers is when a budget that allows nothing at the moment probably
	// won't by itself.
	neverRecovers = 7 * 24 * time.Hour
	// budgetWindow is how far to look for a time at which a NodePool may remove nodes.
	budgetWindow = 7 * 24 * time.Hour
)

var disruptedTaint = []corev1.Taint{{Key: "karpenter.sh/disrupted", Effect: corev1.TaintEffectNoSchedule}}

// finding is one rule that applies to a node.
type finding struct {
	code    Code
	effect  Effect
	object  Object
	related []Object
	// pod is what the rule is about, or nil for settings of nodes and pools.
	pod *pod
	// since is when it began as far as the cluster says, or zero.
	since           time.Time
	message         string
	fix, fixWarning string
}

func (f finding) fixed() *Fix {
	if f.fix == "" {
		return nil
	}
	return &Fix{Text: f.fix, Warning: f.fixWarning, Git: gitFix(f.code, f.pod)}
}

func (o Object) String() string {
	if o.Namespace == "" {
		return o.Kind + " " + o.Name
	}
	return o.Kind + " " + o.Namespace + "/" + o.Name
}

func budgetObject(b *agentv1.DisruptionBudget) Object {
	return Object{Group: "policy", Kind: kindPDB, Namespace: b.Namespace, Name: b.Name}
}

func (p *pod) since() time.Time { return time.Unix(cmp.Or(p.Started, p.Created), 0) }

// findingsOf returns everything that holds a node.
func (a *assessment) findingsOf(n *node) []finding {
	var out []finding
	add := func(f finding) { out = append(out, f) }
	switch n.manager {
	case Karpenter:
		a.karpenterNode(n, add)
		for _, p := range n.pods {
			a.karpenterPod(p, add)
		}
	case ClusterAutoscaler:
		a.caNode(n, add)
		for _, p := range n.pods {
			a.caPod(p, add)
		}
	default:
		return nil
	}
	for _, p := range n.pods {
		a.pinned(p, add)
	}
	return out
}

func (a *assessment) karpenterNode(n *node, add func(finding)) {
	if n.Annotations[annotationDisrupt] == yes {
		add(nodeAnnotation(n, annotationDisrupt))
	}
	p := a.pools[n.pool]
	if p == nil {
		return
	}
	pool := Object{Group: groupKarpenter, Kind: "NodePool", Name: p.Name}
	empty := !slices.ContainsFunc(n.pods, func(p *pod) bool { return p.movable })
	switch {
	case p.Static:
		add(finding{
			code: CodeStaticPool, effect: Blocks, object: pool,
			message:    fmt.Sprintf("%s has a fixed number of nodes, so Karpenter never removes one that isn't needed.", pool),
			fix:        "Lower spec.replicas of the NodePool, or use a NodePool without it.",
			fixWarning: "Lowering it removes nodes at once.",
		})
		return
	case p.ConsolidateAfter == "Never":
		add(finding{
			code: CodeConsolidationOff, effect: Blocks, object: pool,
			message:    fmt.Sprintf("%s has consolidateAfter: Never, so Karpenter doesn't remove nodes that aren't needed.", pool),
			fix:        "Set spec.disruption.consolidateAfter to a duration, such as 5m.",
			fixWarning: "Pods on all nodes of the NodePool can be moved then.",
		})
	case p.ConsolidationPolicy == "WhenEmpty" && !empty:
		add(finding{
			code: CodeOnlyEmptyNodes, effect: Blocks, object: pool,
			message:    fmt.Sprintf("%s has consolidationPolicy: WhenEmpty, so Karpenter only removes nodes without pods.", pool),
			fix:        "Set spec.disruption.consolidationPolicy to WhenEmptyOrUnderutilized.",
			fixWarning: "Pods on all nodes of the NodePool can be moved then.",
		})
	}
	reason := "Underutilized"
	if empty {
		reason = "Empty"
	}
	switch effect, message := budgets(p.Budgets, reason, a.now); effect {
	case Blocks:
		add(finding{
			code: CodeBudgetZero, effect: Blocks, object: pool, message: fmt.Sprintf("%s %s", pool, message),
			fix:        "Allow at least one node in spec.disruption.budgets, or a time without the budget.",
			fixWarning: "Pods on the nodes of the NodePool can be moved then.",
		})
	case Temporary:
		add(finding{code: CodeBudgetZero, effect: Temporary, object: pool, message: fmt.Sprintf("%s %s", pool, message)})
	}
}

// budgets tells whether the budgets of a NodePool let a node go. The message
// follows the name of the pool.
func budgets(list []*agentv1.NodePoolBudget, reason string, now time.Time) (Effect, string) {
	type window struct {
		schedule cron.Schedule
		duration time.Duration
	}
	var closed []window
	for _, b := range list {
		var w window
		if b.Schedule != "" || b.Duration != "" {
			var err error
			if w.schedule, err = cron.ParseStandard("TZ=UTC " + b.Schedule); err == nil {
				w.duration, err = time.ParseDuration(cmp.Or(b.Duration, "0s"))
			}
			// Karpenter then allows nothing, also when the budget is about other reasons.
			if err != nil {
				return Blocks, fmt.Sprintf("has a budget with the schedule %q and the duration %q, which can't be read. Karpenter removes no nodes then.",
					b.Schedule, b.Duration)
			}
		}
		if (b.Nodes == "0" || b.Nodes == "0%") && (len(b.Reasons) == 0 || slices.Contains(b.Reasons, reason)) {
			if w.schedule == nil {
				return Blocks, "has a budget that never allows to remove a node."
			}
			closed = append(closed, w)
		}
	}
	now = now.UTC()
	end := now
	for moved := true; moved; {
		moved = false
		for _, w := range closed {
			if hit := w.schedule.Next(end.Add(-w.duration)); w.duration > 0 && !hit.IsZero() && !hit.After(end) {
				end, moved = hit.Add(w.duration), true
			}
		}
		if end.Sub(now) > budgetWindow {
			return Blocks, "has budgets that don't allow to remove a node at any time in the next 7 days."
		}
	}
	if end.After(now) {
		return Temporary, fmt.Sprintf("has a budget that doesn't allow to remove a node until %s.", clock(end))
	}
	return "", ""
}

func clock(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

const (
	kindNode = "Node"
	// notSet is what an annotation says that is the same as none.
	notSet = "false"
)

func nodeAnnotation(n *node, name string) finding {
	return finding{
		code: CodeNodeAnnotation, effect: Blocks, object: Object{Kind: kindNode, Name: n.Name}, since: time.Unix(n.Created, 0),
		message: fmt.Sprintf(`The node %s has the annotation %s: "true".`, n.Name, name),
		fix:     "Remove the annotation from the node, and from what sets it.", fixWarning: "Its pods can be moved then.",
	}
}

func (a *assessment) karpenterPod(p *pod, add func(finding)) {
	s, w := p.shape, p.workload()
	if s.Annotations[annotationEvict] == yes {
		add(finding{
			code: CodeOutdatedAnnotation, effect: NoEffect, object: w, pod: p, since: p.since(),
			message: fmt.Sprintf("Pods of %s have the annotation %s, which Karpenter ignores since version 1.0.", w, annotationEvict),
			fix:     fmt.Sprintf(`Remove it, or use %s: "true" if the pods must not be moved.`, annotationDisrupt),
		})
	}
	if p.Deleted > 0 {
		return
	}
	switch value := s.Annotations[annotationDisrupt]; {
	case value == yes:
		f := finding{
			code: CodeDoNotDisrupt, effect: Blocks, object: w, pod: p, since: p.since(),
			message:    fmt.Sprintf(`Pods of %s have the annotation %s: "true", so Karpenter doesn't remove their nodes.`, w, annotationDisrupt),
			fix:        "Remove the annotation from the pods.",
			fixWarning: "The pods can be restarted on another node at any time.",
		}
		if a.durations {
			f.fix = "Remove the annotation from the pods, or set it to how long they need after they start, such as 4h."
		}
		add(f)
	case value != "" && a.durations:
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			break // Karpenter ignores it.
		}
		until := time.Unix(p.Started, 0).Add(d)
		if p.Started > 0 && !a.now.Before(until) {
			break
		}
		message := fmt.Sprintf("Pods of %s have the annotation %s: %q, so Karpenter doesn't remove their nodes for that time after they start.",
			w, annotationDisrupt, value)
		add(finding{code: CodeDoNotDisrupt, effect: Temporary, object: w, pod: p, since: p.since(), message: message})
	}
	if taint := hasUntolerated(disruptedTaint, s.Tolerations); p.Static || !taint {
		return // Karpenter doesn't evict it.
	}
	a.evictable(p, add, true)
}

// evictable checks whether the Eviction API lets a pod go. respected is true when
// the autoscaler knows that pods that aren't ready can always go with AlwaysAllow.
func (a *assessment) evictable(p *pod, add func(finding), respected bool) {
	var list []*agentv1.DisruptionBudget
	for _, number := range p.Budgets {
		if b := at(a.facts.Budgets, number); b != nil {
			list = append(list, b)
		}
	}
	if len(list) > 1 {
		slices.SortFunc(list, func(a, b *agentv1.DisruptionBudget) int { return strings.Compare(a.Name, b.Name) })
		f := finding{code: CodeSeveralPDBs, effect: Blocks, object: budgetObject(list[0]), pod: p, since: p.since()}
		names := make([]string, 0, len(list))
		for _, b := range list {
			names = append(names, b.Name)
			if t := time.Unix(b.Created, 0); t.After(f.since) {
				f.since = t
			}
		}
		for _, b := range list[1:] {
			f.related = append(f.related, budgetObject(b))
		}
		f.message = fmt.Sprintf("Pods of %s are in %d PodDisruptionBudgets (%s). Kubernetes can't evict a pod that is in more than one.",
			p.workload(), len(list), strings.Join(names, ", "))
		f.fix = "Change the selectors so that each pod is in only one PodDisruptionBudget, or delete the others."
		add(f)
		return
	}
	for _, b := range list {
		if b.DisruptionsAllowed > 0 || respected && b.AlwaysAllowUnhealthy && !p.Ready {
			continue
		}
		f := finding{pod: p, object: budgetObject(b), effect: Blocks, since: p.since()}
		if t := time.Unix(b.Created, 0); t.After(f.since) {
			f.since = t
		}
		switch {
		case b.SyncFailed:
			f.code = CodePDBSyncFailed
			f.message = fmt.Sprintf("Kubernetes can't work out how many pods %s allows to go, so it allows none.", f.object)
			f.fix = "Fix the PodDisruptionBudget; its condition DisruptionAllowed says why. With pods whose controller has no scale, " +
				"only minAvailable as a number works."
		case !b.Stale && b.ExpectedPods > 0 && b.DesiredHealthy >= b.ExpectedPods:
			f.code = CodePDBNeverAllows
			f.message = fmt.Sprintf("%s needs %d healthy pods and there are %d, so none of them can ever be moved.", f.object, b.DesiredHealthy, b.ExpectedPods)
			if b.ExpectedPods == 1 {
				f.message = fmt.Sprintf("%s needs its only pod to be healthy, so it can never be moved.", f.object)
				f.fix = "Run at least 2 replicas and keep one of them, or set maxUnavailable: 1."
				f.fixWarning = "With one replica and maxUnavailable: 1 there is a short outage each time the pod is moved."
			} else {
				f.fix = "Set maxUnavailable: 1 instead of minAvailable, or lower minAvailable."
				f.fixWarning = "One pod less can be running for a moment."
			}
		default:
			f.code, f.effect = CodePDBNotNow, Temporary
			f.message = fmt.Sprintf("%s allows no pod to go at the moment: it needs %s and has %d.",
				f.object, count(b.DesiredHealthy, "healthy pod"), b.CurrentHealthy)
		}
		add(f)
	}
}

func (a *assessment) caNode(n *node, add func(finding)) {
	if n.Annotations[annotationScale] == yes {
		add(nodeAnnotation(n, annotationScale))
	}
	if r := a.ca.scaleDown; !r.on || !r.sure {
		f := finding{
			code: CodeConsolidationOff, effect: Blocks,
			object:     Object{Group: "apps", Kind: "Deployment", Namespace: a.ca.facts.Namespace, Name: a.ca.facts.Name},
			message:    "The Cluster Autoscaler runs with --scale-down-enabled=false, so it never removes nodes.",
			fix:        "Remove the flag from the Cluster Autoscaler.",
			fixWarning: "It can then remove nodes in all of its node groups.",
		}
		if !r.sure {
			f.effect, f.fix, f.fixWarning = MayBlock, "", ""
			f.message = "The flag --scale-down-enabled of the Cluster Autoscaler can't be read. If it is false, no node is removed."
		}
		add(f)
	}
}

// replicated are the kinds of controllers that the Cluster Autoscaler knows.
var replicated = []string{"ReplicationController", kindJob, "ReplicaSet", kindStatefulSet}

func (a *assessment) caPod(p *pod, add func(finding)) {
	s, w := p.shape, p.workload()
	if p.Static || p.Deleted > 0 || p.expendable || p.daemon() {
		return
	}
	pod := func(code Code, effect Effect, message, fix, warning string) {
		add(finding{code: code, effect: effect, object: w, pod: p, since: p.since(), message: message, fix: fix, fixWarning: warning})
	}
	// effect is that of a rule with a flag.
	effect := func(s setting) Effect {
		if s.sure {
			return Blocks
		}
		return MayBlock
	}
	// unread is for the message of a rule with a flag.
	unread := func(s setting, flag string) string {
		if s.sure {
			return ""
		}
		return fmt.Sprintf(" This only matters if %s of the Cluster Autoscaler is true, which is its default. The flag can't be read.", flag)
	}
	safe := s.Annotations[annotationSafe]
	// It skips all rules, but the Eviction API still counts.
	if safe == yes {
		a.evictable(p, add, true)
		return
	}
	if safe == "on-completion" {
		pod(CodeNotSafeToEvict, Temporary,
			fmt.Sprintf("Pods of %s have the annotation %s: on-completion, so the Cluster Autoscaler waits until they are done.", w, annotationSafe), "", "")
		return
	}
	if p.owner == nil {
		pod(CodePodWithoutController, Blocks, fmt.Sprintf("%s has no controller, so nothing would create it again on another node.", w),
			"Run it with a Deployment, a StatefulSet or a Job, or delete it.", "")
	} else if a.ca.custom.on && !slices.Contains(replicated, p.owner.Kind) {
		pod(CodeCustomController, effect(a.ca.custom),
			fmt.Sprintf("Pods of %s are run by a %s. The Cluster Autoscaler doesn't know whether it creates them again.", w, p.owner.Kind)+
				unread(a.ca.custom, "--skip-nodes-with-custom-controller-pods"),
			fmt.Sprintf(`Set the annotation %s: "true" on the pods if their controller creates them again.`, annotationSafe),
			"The Cluster Autoscaler then skips its other checks for these pods too, such as that for local storage.")
	}
	if p.Namespace == "kube-system" && len(p.Budgets) == 0 && a.ca.system.on {
		message := fmt.Sprintf("Pods of %s run in kube-system without a PodDisruptionBudget.", w)
		fix := "Add a PodDisruptionBudget for them that allows one disruption."
		systemPods := " The Cluster Autoscaler doesn't move such pods."
		if !a.ca.system.sure {
			systemPods = unread(a.ca.system, "--skip-nodes-with-system-pods")
		}
		age := a.now.Sub(time.Unix(p.Created, 0))
		switch {
		case a.ca.minor > 0 && a.ca.minor < 33:
			pod(CodeSystemPod, effect(a.ca.system), message+systemPods, fix, "")
		case age <= a.ca.timeout:
			pod(CodeSystemPod, Temporary, message+fmt.Sprintf(" The Cluster Autoscaler moves such pods only %s after they were created.", a.ca.timeout), "", "")
		case a.ca.minor > 0:
			a.evictable(p, add, true)
			return // The other rules don't count any more.
		default:
			pod(CodeSystemPod, MayBlock, message+" Before version 1.33 the Cluster Autoscaler doesn't move such pods, and its version isn't known.", fix, "")
		}
	}
	if safe == "false" {
		pod(CodeNotSafeToEvict, Blocks,
			fmt.Sprintf(`Pods of %s have the annotation %s: "false", so the Cluster Autoscaler doesn't remove their nodes.`, w, annotationSafe),
			"Remove the annotation from the pods.", "The pods can be restarted on another node at any time.")
	}
	if volumes := localVolumes(s); len(volumes) > 0 && a.ca.local.on {
		message := fmt.Sprintf("Pods of %s keep data on their node (%s)", w, strings.Join(volumes, ", "))
		if a.ca.local.sure {
			message += ", so the Cluster Autoscaler doesn't remove it."
		} else {
			message += "." + unread(a.ca.local, "--skip-nodes-with-local-storage")
		}
		pod(CodeLocalStorage, effect(a.ca.local), message,
			fmt.Sprintf("Set the annotation %s: %q on the pods if the data can be lost.", annotationVolumes, strings.Join(volumes, ",")),
			`What is in these volumes is lost when a pod is moved. Don't use safe-to-evict: "true" for it, which skips all other checks too.`)
	}
	a.evictable(p, add, false)
}

// localVolumes are the volumes on the node that nobody said can be lost.
func localVolumes(s *agentv1.PodShape) []string {
	listed := strings.Split(s.Annotations[annotationVolumes], ",")
	var out []string
	for _, v := range s.LocalVolumes {
		if v.Kind != agentv1.LocalVolumeKind_LOCAL_VOLUME_KIND_MEMORY && !slices.Contains(listed, v.Name) {
			out = append(out, v.Name)
		}
	}
	return out
}

// pinned finds rules that keep a pod on its node whatever room others have. From
// then on, moving the pod ignores that rule, as if it was fixed.
func (a *assessment) pinned(p *pod, add func(finding)) {
	if !p.movable || p.unsure != "" || a.elsewhere(p) {
		return
	}
	w := p.workload()
	node := func() {
		add(finding{
			code: CodePinnedToNode, effect: Blocks, object: w, pod: p, since: p.since(),
			message: fmt.Sprintf("Pods of %s have a node selector or affinity that no other node matches.", w),
			fix:     "Change the node selector or affinity so that other nodes match too.",
		})
	}
	volume := func() {
		f := finding{
			code: CodeVolumeOnNode, effect: Blocks, object: w, pod: p, since: p.since(),
			message:    fmt.Sprintf("Pods of %s use a volume that can't be mounted on any other node there is.", w),
			fix:        "Use storage that other nodes can mount, or run more nodes where the volume is.",
			fixWarning: "The data has to be copied to the new volume.",
		}
		for _, number := range p.Claims {
			v := at(a.facts.Claims, number)
			f.related = append(f.related, Object{Kind: "PersistentVolumeClaim", Namespace: v.Namespace, Name: v.Name})
		}
		add(f)
	}
	p.anyNode = true
	if a.elsewhere(p) {
		node()
		return
	}
	p.anyNode, p.anyVolume = false, true
	if a.elsewhere(p) {
		volume()
		return
	}
	p.anyNode = true
	if a.elsewhere(p) {
		node()
		volume()
		return
	}
	p.anyNode, p.anyVolume = false, false
}

// elsewhere tells whether another node fits a pod if there was room.
func (a *assessment) elsewhere(p *pod) bool {
	if len(p.Claims) == 0 || p.anyVolume {
		key := shapeKey{p.shapeNumber, p.anyNode}
		count, ok := a.fitting[key]
		if !ok {
			for _, n := range a.nodes {
				if n.target && a.shapeAllows(key.shape, key.anyNode, n) {
					count++
				}
			}
			a.fitting[key] = count
		}
		if p.node.target && a.shapeAllows(key.shape, key.anyNode, p.node) {
			count--
		}
		return count > 0
	}
	return slices.ContainsFunc(a.nodes, func(n *node) bool { return n != p.node && n.target && a.allows(p, n) })
}
