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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

// Lasting is how long a blocker and its node must be there before it has an amount.
const Lasting = 24 * time.Hour

// Options are what the facts don't say.
type Options struct {
	Cluster     string
	CollectedAt time.Time
	// Since is when each blocker was first seen, by its ID. Without it, as in a
	// scan, the age of the pods and budgets counts.
	Since map[string]time.Time
	// Prices has a price for each node.
	Prices Prices
}

// Result is a report with what it leaves out.
type Result struct {
	Report *Report `json:"report"`
	// Workloads are all workloads of the blockers, by ID.
	Workloads map[string][]Object `json:"workloads"`
}

type assessment struct {
	*cluster
	opts    Options
	now     time.Time
	ca      *caRules
	pools   map[string]*agentv1.NodePool
	missing map[string]bool
	// durations is true when Karpenter knows do-not-disrupt with a duration.
	durations bool
	fitting   map[shapeKey]int

	states   []*state
	blockers map[string]*blocker
	partial  bool
	notes    []string
}

// state is what was found out about a node.
type state struct {
	*node
	price    *NodePrice
	noPrice  NoPriceReason
	held     []hold
	outcome  Outcome
	message  string
	removed  bool // together with all others
	warnings []string
}

// hold is a blocker with its effect on one node.
type hold struct {
	*blocker
	effect Effect
	job    bool
}

type blocker struct {
	Blocker
	lasting   bool
	states    []*state
	workloads map[Object]bool
	related   map[Object]bool
	jobsOnly  bool
	// kept is why nodes can't go although only this blocker holds them.
	kept map[Reason]int
	// sizeUnknown is how many nodes have no amount for that reason.
	sizeUnknown int
}

// Assess works out what keeps the nodes of a cluster. When ctx ends before it is
// done, the report is partial.
func Assess(ctx context.Context, facts *agentv1.NodeFacts, opts Options) *Result {
	a := newAssessment(facts, opts)
	for _, n := range a.nodes {
		s := &state{node: n}
		s.price, s.noPrice = a.opts.Prices.of(n)
		a.states = append(a.states, s)
	}
	for _, s := range a.states {
		a.hold(s)
	}
	for _, b := range a.blockers {
		a.finishBlocker(b)
	}
	for _, s := range a.states {
		a.judge(s)
	}
	a.simulate(ctx)
	return a.report()
}

// newAssessment works out what removes each node, and nothing else yet.
func newAssessment(facts *agentv1.NodeFacts, opts Options) *assessment {
	a := &assessment{
		cluster: newCluster(facts), opts: opts, now: opts.CollectedAt, ca: newCARules(facts, opts.CollectedAt),
		pools: map[string]*agentv1.NodePool{}, missing: map[string]bool{}, durations: true,
		fitting: map[shapeKey]int{}, blockers: map[string]*blocker{},
	}
	for _, p := range facts.NodePools {
		a.pools[p.Name] = p
	}
	for _, kind := range facts.Missing {
		a.missing[kind] = true
	}
	if major, minor, ok := version(facts.Karpenter.GetVersion()); ok {
		a.durations = major > 1 || major == 1 && minor >= 12
	}
	a.manage()
	return a
}

// id includes the cluster, so that clients can use it as a key in lists of several.
func id(cluster string, autoscaler Autoscaler, f finding) string {
	h := sha256.New()
	_, _ = fmt.Fprintln(h, cluster)
	for _, o := range append([]Object{f.object}, f.related...) {
		_, _ = fmt.Fprintf(h, "%s|%s|%s|%s|%s|%s\n", autoscaler, f.code, o.Group, o.Kind, o.Namespace, o.Name)
		if f.code == CodeVolumeOnNode {
			break // The volumes differ from pod to pod.
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:20]
}

var strength = map[Effect]int{Blocks: 4, MayBlock: 3, Temporary: 2, NoEffect: 1}

// hold adds the blockers of a node.
func (a *assessment) hold(s *state) {
	if s.Unknown || a.leaving(s.node) {
		return
	}
	for _, f := range a.findingsOf(s.node) {
		key := id(a.opts.Cluster, s.manager, f)
		b := a.blockers[key]
		if b == nil {
			b = &blocker{
				Blocker: Blocker{
					Cluster: a.opts.Cluster, ID: key, Code: f.code, Autoscaler: s.manager, Object: f.object,
					Since: f.since,
				},
				workloads: map[Object]bool{}, related: map[Object]bool{}, jobsOnly: true, kept: map[Reason]int{},
			}
			a.blockers[key] = b
		}
		if strength[f.effect] > strength[b.Effect] {
			b.Effect, b.Message, b.Fix = f.effect, f.message, f.fixed()
		}
		if f.since.Before(b.Since) {
			b.Since = f.since
		}
		for _, o := range f.related {
			b.related[o] = true
		}
		job := false
		if f.pod != nil {
			b.Pods++
			b.workloads[f.pod.workload()] = true
			job = f.pod.job()
		}
		b.jobsOnly = b.jobsOnly && job
		i := slices.IndexFunc(s.held, func(h hold) bool { return h.blocker == b })
		if i < 0 {
			b.states = append(b.states, s)
			s.held = append(s.held, hold{b, f.effect, job})
			continue
		}
		h := &s.held[i]
		h.job = h.job || job
		if strength[f.effect] > strength[h.effect] {
			h.effect = f.effect
		}
	}
	slices.SortFunc(s.held, func(a, b hold) int {
		return cmp.Or(cmp.Compare(strength[b.effect], strength[a.effect]), strings.Compare(string(a.Code), string(b.Code)), strings.Compare(a.ID, b.ID))
	})
}

func (a *assessment) finishBlocker(b *blocker) {
	b.Nodes = len(b.states)
	unknown := b.Since.IsZero() // Nothing says since when a pool has a setting.
	if unknown {
		b.Since = a.now
	}
	if a.opts.Since != nil {
		first, ok := a.opts.Since[b.ID]
		if !ok || first.After(a.now) {
			first = a.now
		}
		b.Since, unknown = first, false
	}
	b.lasting = unknown || a.now.Sub(b.Since) >= Lasting
	if unknown && b.Effect == Blocks {
		b.Message += " Since when isn't known."
	}
	if b.Code == CodePDBNotNow && a.now.Sub(b.Since) > neverRecovers {
		b.Message += " It has been like this for more than 7 days, so it probably won't recover by itself."
		b.Fix = &Fix{Text: "Find out why pods of it aren't ready."}
	}
}

func (a *assessment) leaving(n *node) bool {
	return n.Deleting || slices.ContainsFunc(n.Taints, func(t *agentv1.Taint) bool { return slices.Contains(leaving, t.Key) })
}

// judge sets the outcome of nodes for which the room of others doesn't matter.
func (a *assessment) judge(s *state) {
	set := func(o Outcome, message string) { s.outcome, s.message = o, message }
	has := func(is func(hold) bool) bool { return slices.ContainsFunc(s.held, is) }
	switch {
	case s.Unknown:
		set(OutcomeNotSure, "It was not in the list of nodes, but pods are on it.")
	case s.unmanaged != "":
		set(OutcomeNotManaged, s.unmanaged)
	case s.unreadable:
		set(OutcomeNotSure, "It couldn't be read whether there is a Cluster Autoscaler.")
	case a.leaving(s.node):
		set(OutcomeGoesAnyway, "It is being removed already.")
	case a.missing[kindPDB]:
		set(OutcomeNotSure, "The PodDisruptionBudgets couldn't be read.")
	case s.manager == Karpenter && a.missing["NodePool"]:
		set(OutcomeNotSure, "The NodePools of Karpenter couldn't be read.")
	case s.manager == Karpenter && a.pools[s.pool] == nil:
		set(OutcomeNotSure, fmt.Sprintf("There is no NodePool %s.", s.pool))
	case !s.Ready:
		set(OutcomeNotSure, "It isn't ready.")
	case s.manager == ClusterAutoscaler && !a.ca.thresholdSure:
		set(OutcomeNotSure, "The utilization threshold of the Cluster Autoscaler can't be read.")
	case has(func(h hold) bool { return h.effect == MayBlock }):
		set(OutcomeNotSure, "It depends on settings of the autoscaler that can't be read.")
	case has(func(h hold) bool { return h.job && (h.effect == Blocks || h.effect == Temporary) }):
		set(OutcomeJob, "It becomes free when a job is done.")
	case has(func(h hold) bool { return h.effect == Temporary }):
		set(OutcomeTemporary, "What holds it goes by itself.")
	default:
		if i := slices.IndexFunc(s.pods, func(p *pod) bool { return p.movable && p.unsure != "" }); i >= 0 {
			p := s.pods[i]
			set(OutcomeNotSure, fmt.Sprintf("It can't be said where the pod %s/%s could run: %s.", p.Namespace, p.Name, p.unsure))
		}
	}
	if s.manager == "" || s.Unknown {
		return
	}
	warn := func(is func(*pod) bool, text string) {
		if slices.ContainsFunc(s.pods, func(p *pod) bool { return p.movable && is(p) }) {
			s.warnings = append(s.warnings, text)
		}
	}
	if s.manager == Karpenter {
		warn(func(p *pod) bool {
			return slices.ContainsFunc(p.Claims, func(v int32) bool { return at(a.facts.Claims, v).GetLocal() })
		}, "Pods on it use local volumes. Karpenter doesn't take them into account, and the pods can't start anywhere else.")
		warn(func(p *pod) bool { return p.shape.Preferences },
			"Pods on it have preferred rules for where they run. Karpenter can keep the node because of them.")
	}
}

// sizeUnknown tells whether the node may have to stay because its node group can't get
// smaller, which can't be said when its group wasn't found.
func (s *state) sizeUnknown() bool { return s.manager == ClusterAutoscaler && s.group == nil }

// blocked tells whether something has to be fixed before the node can go.
func (s *state) blocked() bool {
	return slices.ContainsFunc(s.held, func(h hold) bool { return h.effect == Blocks })
}

// young tells whether the node or something that blocks it isn't there for a day.
func (a *assessment) young(s *state) bool {
	return a.now.Sub(time.Unix(s.Created, 0)) < Lasting ||
		slices.ContainsFunc(s.held, func(h hold) bool { return h.effect == Blocks && !h.lasting })
}

func (s *state) perMonth() float64 {
	if s.price == nil {
		return 0
	}
	return s.price.PerMonth
}

func expensiveFirst(x, y *state) int {
	return cmp.Or(cmp.Compare(y.perMonth(), x.perMonth()), strings.Compare(x.Name, y.Name))
}

// sureFirst is so that nodes that may have to stay don't take the room of the others.
func sureFirst(x, y *state) int {
	switch {
	case x.sizeUnknown() == y.sizeUnknown():
		return expensiveFirst(x, y)
	case x.sizeUnknown():
		return 1
	}
	return -1
}

// simulate finds out which nodes could go, so that no room is used twice.
func (a *assessment) simulate(ctx context.Context) {
	var free, blocked, recent []*state
	for _, s := range a.states {
		switch {
		case s.outcome != "":
		case !s.blocked():
			free = append(free, s)
		case a.young(s):
			recent = append(recent, s)
		default:
			blocked = append(blocked, s)
		}
	}
	for _, list := range [][]*state{free, blocked, recent} {
		slices.SortFunc(list, sureFirst)
	}
	to := a.targets(recent, blocked, free)
	try := func(s *state) (Outcome, string) {
		if ctx.Err() != nil {
			a.partial = true
			return OutcomeNotSure, "There was no time left to check it."
		}
		return a.try(s, to)
	}
	for _, s := range a.states {
		if s.outcome == OutcomeGoesAnyway {
			a.remove(s.node, to)
		}
	}
	for _, p := range a.pods {
		if p.node == nil && !p.Gated && !p.expendable && p.Deleted == 0 && !p.daemon() && ctx.Err() == nil {
			a.move([]*pod{p}, to)
		}
	}
	for _, s := range free {
		if s.outcome, s.message = try(s); s.outcome == "" && s.sizeUnknown() {
			s.outcome, s.message = OutcomeNotSure, "Nothing holds it, but the minimum size of its node group isn't known, so it may have to stay."
		} else if s.outcome == "" {
			s.outcome, s.message = OutcomeGoesAnyway, "Nothing holds it, so the autoscaler can remove it by itself."
		}
	}
	start := len(a.log)
	for _, s := range blocked {
		if s.outcome, s.message = try(s); s.outcome == "" && s.sizeUnknown() {
			s.outcome, s.message = OutcomeNotSure, "Its pods fit on other nodes, but the minimum size of its node group isn't known, so it may have to stay."
			for _, h := range s.held {
				if h.effect == Blocks {
					h.sizeUnknown++
				}
			}
		} else if s.outcome == "" {
			s.outcome, s.message, s.removed = OutcomeRemovable, "Its pods fit on other nodes, so it can go when what blocks it is fixed.", true
		}
	}
	for _, s := range recent {
		if s.outcome, s.message = try(s); s.outcome == "" {
			s.outcome, s.message = OutcomeRecent, "It or what blocks it isn't there for a day yet."
		}
	}
	a.undo(start)

	a.fixOne(blocked, try, start)
	if a.partial {
		a.notes = append(a.notes, "The cluster is too large to check all nodes in time. The nodes with the highest price came first.")
	}
}

// fixOne finds out for each blocker which nodes could go if only that were fixed.
func (a *assessment) fixOne(blocked []*state, try func(*state) (Outcome, string), start int) {
	alone := map[*blocker][]*state{}
	var blockers []*blocker // in the order of their most expensive node
	for _, s := range blocked {
		if s.held[0].effect != Blocks || len(s.held) > 1 && s.held[1].effect == Blocks {
			continue // The strongest effects come first.
		}
		only := s.held[0].blocker
		if alone[only] == nil {
			blockers = append(blockers, only)
		}
		alone[only] = append(alone[only], s)
	}
	for _, b := range blockers {
		for _, s := range alone[b] {
			switch outcome, _ := try(s); {
			case outcome != "":
				b.kept[reasonOf[outcome]]++
			case s.sizeUnknown():
				b.kept[ReasonNotSure]++
			default:
				b.Alone.add(s)
			}
		}
		a.undo(start)
	}
}

// targets returns the nodes that can take pods. Those that stay in any case come
// first, and last those that are tried first.
func (a *assessment) targets(recent, blocked, free []*state) []*node {
	class := map[*node]int{}
	for i, list := range [][]*state{recent, blocked, free} {
		for _, s := range list {
			class[s.node] = i + 1
		}
	}
	order := slices.Clone(a.states)
	slices.SortStableFunc(order, func(x, y *state) int {
		return cmp.Or(cmp.Compare(class[x.node], class[y.node]), expensiveFirst(y, x))
	})
	var to []*node
	for _, s := range order {
		if s.target {
			to = append(to, s.node)
		}
	}
	return to
}

// try takes a node out if it can go. It returns nothing if so, or why not.
func (a *assessment) try(s *state, to []*node) (Outcome, string) {
	if s.manager == ClusterAutoscaler {
		if part, busy := a.busy(s.node); busy {
			return OutcomeTooBusy, fmt.Sprintf("Its pods request %.0f%% of it. The Cluster Autoscaler only removes nodes below its threshold.", 100*part)
		}
		if s.group != nil && a.left[s.group] <= 0 {
			return OutcomePoolMinimum, fmt.Sprintf("Its node group %s can't get smaller than %s.", s.group.Name, count(s.group.MinSize, "node"))
		}
	}
	if p := a.remove(s.node, to); p != nil {
		return OutcomeNoRoom, fmt.Sprintf("The pod %s/%s fits on no other node.", p.Namespace, p.Name)
	}
	return "", ""
}

func (v *Saving) add(s *state) {
	v.Nodes++
	if s.price == nil {
		v.WithoutPrice++
	} else {
		v.PerMonth += s.price.PerMonth
	}
}

var reasonOf = map[Outcome]Reason{
	OutcomeNoRoom: ReasonNoRoom, OutcomeTooBusy: ReasonTooBusy, OutcomePoolMinimum: ReasonPoolMinimum, OutcomeTemporary: ReasonTemporary,
	OutcomeRecent: ReasonRecent, OutcomeJob: ReasonJob, OutcomeNotSure: ReasonNotSure,
}

// reason says why fixing only this blocker brings nothing.
func (b *blocker) reason() Reason {
	switch {
	case b.Effect == NoEffect:
		return ReasonNoEffect
	case b.jobsOnly && b.Effect != MayBlock:
		return ReasonJob
	case b.Effect == Temporary:
		return ReasonTemporary
	case b.Effect == MayBlock:
		return ReasonNotSure
	case b.Alone.Nodes > 0 && b.Alone.WithoutPrice == b.Alone.Nodes:
		return ReasonNoPrice
	case b.Alone.Nodes > 0:
		return ""
	case !b.lasting:
		return ReasonRecent
	}
	counts := maps.Clone(b.kept)
	for _, s := range b.states {
		others := slices.ContainsFunc(s.held, func(h hold) bool { return h.blocker != b && h.effect != NoEffect })
		switch {
		case others && (s.removed || s.outcome == OutcomeTemporary || s.outcome == OutcomeJob):
			return ReasonOtherBlockers
		case !s.removed:
			counts[reasonOf[s.outcome]]++
		}
	}
	best := ReasonNotSure
	for _, r := range []Reason{ReasonNoRoom, ReasonTooBusy, ReasonPoolMinimum, ReasonRecent, ReasonTemporary, ReasonJob} {
		if counts[r] > counts[best] {
			best = r
		}
	}
	return best
}

func count(n int32, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func compareObjects(a, b Object) int {
	return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name), strings.Compare(a.Kind, b.Kind), strings.Compare(a.Group, b.Group))
}

func (h hold) ref() BlockerRef {
	return BlockerRef{ID: h.ID, Code: h.Code, Effect: h.effect, Object: h.Object}
}

func (a *assessment) report() *Result {
	r := &Report{
		CollectedAt: a.opts.CollectedAt, Missing: a.facts.Missing, Autoscalers: a.autoscalers(), Pricing: a.opts.Prices.describe(a.states),
		Totals: Totals{Outcomes: map[Outcome]int{}}, Blockers: []Blocker{}, Nodes: []Node{}, Partial: a.partial || len(a.facts.Missing) > 0,
	}
	if len(a.facts.Missing) > 0 {
		a.notes = append(a.notes, fmt.Sprintf("These kinds couldn't be read: %s. Nodes for which they matter are left out of the amounts.",
			strings.Join(a.facts.Missing, ", ")))
	}
	if a.ca != nil && a.ca.managed {
		a.notes = append(a.notes, "The provider runs the Cluster Autoscaler, so its settings can't be read. The documented defaults count.")
	}
	if a.ca != nil && a.ca.facts.GetMinReplicaCount() > 0 {
		a.notes = append(a.notes, fmt.Sprintf("The Cluster Autoscaler runs with --min-replica-count=%d. This isn't checked.", *a.ca.facts.MinReplicaCount))
	}
	r.Notes = a.notes
	slices.SortStableFunc(a.states, func(x, y *state) int {
		saved := func(s *state) float64 {
			if s.removed {
				return s.perMonth()
			}
			return -1
		}
		return cmp.Or(cmp.Compare(saved(y), saved(x)), strings.Compare(x.Name, y.Name))
	})
	for _, s := range a.states {
		r.Nodes = append(r.Nodes, a.node(s))
		r.Totals.Nodes++
		r.Totals.Outcomes[s.outcome]++
		if slices.ContainsFunc(s.held, func(h hold) bool { return h.effect != NoEffect }) {
			r.Totals.Blocked++
		}
		if s.removed {
			r.Totals.Removable.add(s)
		}
	}
	out := &Result{Report: r, Workloads: map[string][]Object{}}
	for _, b := range a.blockers {
		for _, s := range b.states {
			if s.removed {
				b.Together.add(s)
			}
		}
		b.Reason, b.Currency = b.reason(), a.opts.Prices.Currency
		switch {
		case b.sizeUnknown == 1:
			b.Message += " 1 node that it holds has no amount, because the minimum size of its node group isn't known."
		case b.sizeUnknown > 1:
			b.Message += fmt.Sprintf(" %d nodes that it holds have no amount, because the minimum size of their node groups isn't known.", b.sizeUnknown)
		}
		if b.Reason == ReasonOtherBlockers {
			b.addOthers()
		}
		workloads := slices.SortedFunc(maps.Keys(b.workloads), compareObjects)
		out.Workloads[b.ID] = workloads
		b.WorkloadCount, b.Workloads = len(workloads), workloads[:min(len(workloads), MaxListed)]
		b.Related = slices.SortedFunc(maps.Keys(b.related), compareObjects)
		b.Related = b.Related[:min(len(b.Related), MaxListed)]
		r.Blockers = append(r.Blockers, b.Blocker)
	}
	slices.SortFunc(r.Blockers, func(x, y Blocker) int {
		return cmp.Or(
			cmp.Compare(y.Alone.PerMonth, x.Alone.PerMonth), cmp.Compare(y.Together.PerMonth, x.Together.PerMonth),
			cmp.Compare(y.Together.Nodes, x.Together.Nodes), cmp.Compare(strength[y.Effect], strength[x.Effect]),
			cmp.Compare(y.Nodes, x.Nodes), strings.Compare(string(x.Code), string(y.Code)), compareObjects(x.Object, y.Object), strings.Compare(x.ID, y.ID))
	})
	return out
}

func (b *blocker) addOthers() {
	others := map[string]BlockerRef{}
	for _, s := range b.states {
		for _, h := range s.held {
			if h.blocker != b && h.effect != NoEffect {
				ref := h.ref()
				ref.Effect = h.Effect
				others[h.ID] = ref
			}
		}
	}
	list := slices.SortedFunc(maps.Values(others), func(x, y BlockerRef) int {
		return cmp.Or(cmp.Compare(strength[y.Effect], strength[x.Effect]), strings.Compare(string(x.Code), string(y.Code)), strings.Compare(x.ID, y.ID))
	})
	b.OtherBlockerCount, b.OtherBlockers = len(list), list[:min(len(list), MaxListed)]
}

func (a *assessment) node(s *state) Node {
	n := Node{
		Cluster: a.opts.Cluster, Name: s.Name, Autoscaler: s.manager, Pool: s.pool,
		InstanceType: label(s.Labels, corev1.LabelInstanceTypeStable, corev1.LabelInstanceType),
		Region:       label(s.Labels, corev1.LabelTopologyRegion, corev1.LabelFailureDomainBetaRegion),
		Zone:         label(s.Labels, corev1.LabelTopologyZone, corev1.LabelFailureDomainBetaZone),
		Spot:         s.spot, CreatedAt: time.Unix(s.Created, 0).UTC(), Outcome: s.outcome, Message: s.message, Warnings: s.warnings,
		Blockers: []BlockerRef{}, Price: s.price, NoPrice: s.noPrice,
	}
	var used [resPods]int64
	for _, p := range s.pods {
		if p.node != s.node {
			continue // It was put there in the simulation.
		}
		if !p.daemon() && !p.Static {
			n.Pods++
		}
		for r := range used {
			used[r] += p.amount[r]
		}
	}
	part := func(r int) float64 {
		if s.allocatable[r] <= 0 {
			return 0
		}
		return float64(used[r]) / float64(s.allocatable[r])
	}
	n.CPURequested, n.MemoryRequested = part(resCPU), part(resMemory)
	for _, h := range s.held {
		n.Blockers = append(n.Blockers, h.ref())
	}
	if s.removed {
		n.SavingPerMonth = s.perMonth()
	}
	return n
}

func label(labels map[string]string, names ...string) string {
	for _, name := range names {
		if v := labels[name]; v != "" {
			return v
		}
	}
	return ""
}

func (a *assessment) autoscalers() []AutoscalerInfo {
	count := map[Autoscaler]int{}
	for _, n := range a.nodes {
		count[n.manager]++
	}
	out := []AutoscalerInfo{}
	if count[Karpenter] > 0 || a.facts.Karpenter != nil || len(a.facts.NodePools) > 0 {
		out = append(out, AutoscalerInfo{
			Name: Karpenter, Version: a.facts.Karpenter.GetVersion(), Managed: a.facts.Karpenter == nil, Nodes: count[Karpenter],
		})
	}
	if a.ca != nil {
		out = append(out, AutoscalerInfo{
			Name: ClusterAutoscaler, Version: a.ca.facts.Version, Managed: a.ca.managed, Nodes: count[ClusterAutoscaler],
		})
	}
	return out
}
