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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

const agentPod = "sartor-agent"

// drains reads the cluster as the agent does before a drain. The agent runs on node b.
func (w *world) drains(t *testing.T, change ...func(*DrainOptions)) *Drains {
	t.Helper()
	for i := range w.nodes {
		n := &w.nodes[i]
		n.UID, n.ResourceVersion = types.UID("uid-"+n.Name), "1"
	}
	w.pods = append(slices.Clone(w.pods), aPod(agentPod, "b", in("sartor")))
	for i := range w.pods {
		p := &w.pods[i]
		p.UID, p.ResourceVersion = types.UID("uid-"+p.Name), "1"
	}
	w.identify = true
	o := DrainOptions{CollectedAt: now, AgentNamespace: "sartor", AgentName: agentPod, RemovalTimeout: 30 * time.Minute}
	for _, fn := range change {
		fn(&o)
	}
	return NewDrains(w.facts(t), o)
}

func (p *DrainPlan) codes() []string {
	out := make([]string, 0, len(p.Blockers))
	for _, b := range p.Blockers {
		text := string(b.Code)
		if b.Temporary {
			text += " temporary"
		}
		out = append(out, text)
	}
	return out
}

// drainWorlds are a cluster with Karpenter and one with the Cluster Autoscaler. Both can do
// without the node a.
func drainWorlds(pods []corev1.Pod, pdbs []policyv1.PodDisruptionBudget) map[string]*world {
	k := karpenterWorld(pods...)
	k.nodes = []corev1.Node{aNode("a", inPool), aNode("b"), aNode("c", inPool)}
	c := caWorld(pods...)
	c.nodes = []corev1.Node{aNode("a", inGroup), aNode("b", inGroup), aNode("c", inGroup)}
	k.pdbs, c.pdbs = pdbs, pdbs
	return map[string]*world{"karpenter": k, "cluster autoscaler": c}
}

func untolerating(p *corev1.Pod) {
	p.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
}

// What must keep a node, whatever its autoscaler does about it.
func TestDrainBlockers(t *testing.T) {
	daemon := func(p *corev1.Pod) { owned("apps/v1", "DaemonSet", "log")(p); untolerating(p) }
	web := aPod("web", "a")
	for _, r := range []struct {
		name   string
		pods   []corev1.Pod
		pdbs   []policyv1.PodDisruptionBudget
		change func(*world)
		codes  []string
	}{
		{name: "nothing", pods: []corev1.Pod{web}},
		{name: "DaemonSet pods stay", pods: []corev1.Pod{web, aPod("log", "a", daemon, volume("x", hostPath), volume("y", emptyDir))}},
		{name: "static pods stay", pods: []corev1.Pod{web, aPod("proxy", "a", static)}},
		{name: "only a DaemonSet", pods: []corev1.Pod{aPod("log", "a", daemon)}, codes: []string{"nothingToMove temporary"}},
		{name: "a StatefulSet", pods: []corev1.Pod{aPod("db-0", "a", owned("apps/v1", "StatefulSet", "db"))}},
		{name: "emptyDir", pods: []corev1.Pod{aPod("web", "a", volume("tmp", emptyDir))}, codes: []string{"localStorage"}},
		{name: "emptyDir that can be lost", pods: []corev1.Pod{aPod("web", "a", volume("tmp", emptyDir), note(safeVolumes, "tmp"))}},
		{name: "only one of two can be lost", pods: []corev1.Pod{aPod("web", "a", volume("tmp", emptyDir), volume("data", emptyDir), note(safeVolumes, "tmp"))},
			codes: []string{"localStorage"}},
		{name: "emptyDir in memory", pods: []corev1.Pod{aPod("web", "a", volume("tmp", inMemory))}},
		{name: "hostPath", pods: []corev1.Pod{aPod("web", "a", volume("x", hostPath))}, codes: []string{"localStorage"}},
		{name: "a bare pod", pods: []corev1.Pod{aPod("once", "a", bare)}, codes: []string{"podWithoutController"}},
		{name: "a bare pod that is safe to evict", pods: []corev1.Pod{aPod("once", "a", bare, note(safeToEvict, "true"))}, codes: []string{"podWithoutController"}},
		{name: "a Job", pods: []corev1.Pod{aPod("sum", "a", owned("batch/v1", "Job", "sum"))}, codes: []string{"job temporary"}},
		{name: "another controller", pods: []corev1.Pod{aPod("x", "a", owned("example.com/v1", "Thing", "x"))}, codes: []string{"customController"}},
		{name: "another controller that is safe", pods: []corev1.Pod{aPod("x", "a", owned("example.com/v1", "Thing", "x"), note(safeToEvict, "true"))}},
		{name: "safe-to-evict false", pods: []corev1.Pod{aPod("web", "a", note(safeToEvict, "false"))}, codes: []string{"notSafeToEvict"}},
		{name: "safe-to-evict with another value", pods: []corev1.Pod{aPod("web", "a", note(safeToEvict, "maybe"))}, codes: []string{"notSafeToEvict"}},
		{name: "do-not-disrupt", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "true"))}, codes: []string{"doNotDisrupt"}},
		{name: "do-not-disrupt that nobody can read", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "yes"))}, codes: []string{"doNotDisrupt"}},
		{name: "do-not-disrupt for a time", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "72h"))}, codes: []string{"doNotDisrupt temporary"}},
		{name: "do-not-disrupt on the node", pods: []corev1.Pod{web}, change: func(w *world) { nodeNote(doNotDisrupt, "true")(&w.nodes[0]) }, codes: []string{"nodeAnnotation"}},
		{name: "scale-down-disabled", pods: []corev1.Pod{web}, change: func(w *world) {
			nodeNote("cluster-autoscaler.kubernetes.io/scale-down-disabled", "true")(&w.nodes[0])
		}, codes: []string{"nodeAnnotation"}},
		{name: "a PDB that allows one", pods: []corev1.Pod{web}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 2, 1, 2)}},
		{name: "a PDB with minAvailable = replicas", pods: []corev1.Pod{web}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 2, 2, 2)}, codes: []string{"pdbNeverAllows"}},
		{name: "a PDB that allows nothing now", pods: []corev1.Pod{web}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 2, 1, 1)}, codes: []string{"pdbNotNow temporary"}},
		{name: "two PDBs", pods: []corev1.Pod{web}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 2, 1, 2), aPDB("web", 2, 1, 2, func(b *policyv1.PodDisruptionBudget) { b.Name = "web2" })},
			codes: []string{"severalPDBs"}},
		{name: "pinned by a node selector", pods: []corev1.Pod{aPod("web", "a", selects(corev1.LabelHostname, "a"))}, codes: []string{"pinnedToNode"}},
		{name: "pinned by affinity", pods: []corev1.Pod{aPod("web", "a", func(p *corev1.Pod) {
			p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelHostname, Operator: "In", Values: []string{"a"}}}}},
			}}}
		})}, codes: []string{"pinnedToNode"}},
		{name: "taints on all others", pods: []corev1.Pod{web}, change: func(w *world) { taint("only")(&w.nodes[1]); taint("only")(&w.nodes[2]) },
			codes: []string{"noRoom temporary"}},
		{name: "a pod that can come back", pods: []corev1.Pod{aPod("web", "a", untolerating)}, codes: []string{"toleratesCordon"}},
		{name: "a pod that isn't ready", pods: []corev1.Pod{aPod("web", "a", notReady)}, codes: []string{"podNotReady temporary"}},
		{name: "a pod that is stopping", pods: []corev1.Pod{web, aPod("old", "a", stopping)}, codes: []string{"podLeaving temporary"}},
		{name: "another scheduler", pods: []corev1.Pod{aPod("web", "a", func(p *corev1.Pod) { p.Spec.SchedulerName = "mine" })}, codes: []string{"notSure", "noRoom temporary"}},
		{name: "a system pod", pods: []corev1.Pod{aPod("dns", "a", in("kube-system"))}, codes: []string{"systemPod"}},
		{name: "a GPU", pods: []corev1.Pod{aPod("train", "a", requests("nvidia.com/gpu", "1"))}, change: func(w *world) {
			for i := range w.nodes {
				allocatable("nvidia.com/gpu", "2")(&w.nodes[i])
			}
		}, codes: []string{"gpu"}},
		{name: "a GPU node without a pod that uses it", pods: []corev1.Pod{web}, change: func(w *world) { allocatable("nvidia.com/gpu", "2")(&w.nodes[0]) }},
		{name: "a GPU pod that is safe to evict", pods: []corev1.Pod{aPod("train", "a", requests("nvidia.com/gpu", "1"), note(safeToEvict, "true"))}, change: func(w *world) {
			for i := range w.nodes {
				allocatable("nvidia.com/gpu", "2")(&w.nodes[i])
			}
		}},
		{name: "no room", pods: []corev1.Pod{aPod("big", "a", requests("cpu", "3")), aPod("b1", "b", requests("cpu", "2")), aPod("c1", "c", requests("cpu", "2"))},
			codes: []string{"noRoom temporary"}},
		{name: "a waiting pod takes the room", pods: []corev1.Pod{
			aPod("one", "a", requests("cpu", "1500m")), aPod("c1", "c", requests("cpu", "2")), aPod("b1", "b", requests("cpu", "2500m")),
			aPod("waiting", "", requests("cpu", "1500m")),
		}, change: func(w *world) { taint("none")(&w.nodes[1]) }, codes: []string{"noRoom temporary"}},
		{name: "the node isn't ready", pods: []corev1.Pod{web}, change: func(w *world) { w.nodes[0].Status.Conditions[0].Status = "Unknown" }, codes: []string{"nodeState temporary"}},
		{name: "somebody has cordoned the node", pods: []corev1.Pod{web}, change: func(w *world) { w.nodes[0].Spec.Unschedulable = true }, codes: []string{"nodeState"}},
		{name: "the node is going", pods: []corev1.Pod{web}, change: func(w *world) { taint("ToBeDeletedByClusterAutoscaler")(&w.nodes[0]) }, codes: []string{"nodeState"}},
		{name: "another node is cordoned", pods: []corev1.Pod{web}, change: func(w *world) { w.nodes[1].Spec.Unschedulable = true }, codes: []string{"otherNode temporary"}},
		{name: "another node isn't ready", pods: []corev1.Pod{web}, change: func(w *world) { w.nodes[1].Status.Conditions[0].Status = "False" }, codes: []string{"otherNode temporary"}},
		{name: "safe once it is complete", pods: []corev1.Pod{aPod("web", "a", note(safeToEvict, "on-completion"))}, codes: []string{"notSafeToEvict temporary"}},
		{name: "another node is being removed", pods: []corev1.Pod{web}, change: func(w *world) { taint("ToBeDeletedByClusterAutoscaler")(&w.nodes[1]) }, codes: []string{"otherNode temporary"}},
		{name: "a local volume", pods: []corev1.Pod{aPod("web", "a", mounts("data"))}, change: claim("data", isLocal), codes: []string{"localVolume"}},
		{name: "the last node of its pool", pods: []corev1.Pod{web}, change: func(w *world) {
			delete(w.nodes[2].Labels, "karpenter.sh/nodepool")
			nodeLabel("eks.amazonaws.com/nodegroup", "other")(&w.nodes[2])
			if w.status != nil {
				w.nodes[1].Labels["eks.amazonaws.com/nodegroup"] = "other"
			}
		}, codes: []string{"poolMinimum"}},
		{name: "budgets can't be read", pods: []corev1.Pod{web}, change: func(w *world) { w.forbidden = []string{"poddisruptionbudgets"} }, codes: []string{"notReadable"}},
		{name: "the agent is there", pods: []corev1.Pod{aPod(agentPod, "a", in("sartor"))}, codes: []string{"agent"}},
	} {
		t.Run(r.name, func(t *testing.T) {
			for name, w := range drainWorlds(r.pods, r.pdbs) {
				t.Run(name, func(t *testing.T) {
					if r.change != nil {
						r.change(w)
					}
					plan := w.drains(t).Plan("a")
					require.NotNil(t, plan)
					if r.codes == nil {
						r.codes = []string{}
					}
					assert.Equal(t, r.codes, plan.codes(), "%+v", plan.Blockers)
					for _, b := range plan.Blockers {
						assert.NotEmpty(t, b.Message)
						assert.NotEmpty(t, b.Object.Kind)
					}
				})
			}
		})
	}
}

// The settings of the autoscaler decide whether the empty node would go.
func TestDrainAutoscalers(t *testing.T) {
	web := []corev1.Pod{aPod("web", "a")}
	for _, r := range []struct {
		name, world string
		change      func(*world)
		codes       []string
	}{
		{"a budget for empty nodes", "karpenter", disruption(map[string]any{"budgets": []any{map[string]any{"nodes": "0", "reasons": []any{"Empty"}}}}), []string{"budgetZero"}},
		{"a budget for everything", "karpenter", disruption(budget("nodes", "0")), []string{"budgetZero"}},
		{"only empty nodes", "karpenter", disruption(map[string]any{"consolidationPolicy": "WhenEmpty"}), []string{"onlyEmptyNodes"}},
		{"never", "karpenter", disruption(map[string]any{"consolidateAfter": "Never"}), []string{"consolidationOff"}},
		{"later than Sartor waits", "karpenter", disruption(map[string]any{"consolidateAfter": "1h"}), []string{"consolidationOff"}},
		{"no NodePool", "karpenter", func(w *world) { w.pools = []unstructured.Unstructured{aPool("other", map[string]any{})} }, []string{"notReadable"}},
		{"no autoscaler", "karpenter", func(w *world) { delete(w.nodes[0].Labels, "karpenter.sh/nodepool") }, []string{"notManaged"}},
		{"the minimum of the group", "cluster autoscaler", func(w *world) { w.status = caStatus(aGroup("eks-web"+uid, 5, 5)) }, []string{"poolMinimum"}},
		{"an unknown group", "cluster autoscaler", func(w *world) { w.status = caStatus() }, []string{"poolMinimum"}},
		{"no status", "cluster autoscaler", func(w *world) { w.status = nil }, []string{"notReadable", "poolMinimum"}},
		{"scale-down is off", "cluster autoscaler", func(w *world) {
			w.deployments = []appsv1.Deployment{caDeployment("1.35.0", "--scale-down-enabled=false")}
		}, []string{"consolidationOff"}},
		{"a busy node gets empty", "cluster autoscaler", func(w *world) { requests("cpu", "3")(&w.pods[0]) }, nil},
		{"DaemonSets keep it busy", "cluster autoscaler", func(w *world) {
			w.pods = append(w.pods, aPod("log", "a", owned("apps/v1", "DaemonSet", "log"), requests("cpu", "3")))
		}, []string{"tooBusy"}},
		{"an old status", "cluster autoscaler", func(w *world) {
			w.status.Data["status"] = strings.Replace(w.status.Data["status"], now.Format("2006-01-02"), now.AddDate(0, 0, -1).Format("2006-01-02"), 1)
		}, []string{"notManaged"}},
		{"its threshold is from a variable", "cluster autoscaler", func(w *world) {
			w.deployments = []appsv1.Deployment{caDeployment("1.35.0", "--scale-down-utilization-threshold=$(LIMIT)")}
		}, []string{"notReadable"}},
		{"min-replica-count", "cluster autoscaler", func(w *world) {
			w.deployments = []appsv1.Deployment{caDeployment("1.35.0", "--min-replica-count=2")}
		}, []string{"notSure"}},
	} {
		t.Run(r.name, func(t *testing.T) {
			w := drainWorlds(web, nil)[r.world]
			r.change(w)
			if r.codes == nil {
				r.codes = []string{}
			}
			plan := w.drains(t).Plan("a")
			assert.Equal(t, r.codes, plan.codes(), "%+v", plan.Blockers)
		})
	}
}

func TestDrainPlan(t *testing.T) {
	pods := []corev1.Pod{
		aPod("web", "a", volume("tmp", emptyDir), note(safeVolumes, "tmp")), aPod("api", "a"), aPod("log", "a", owned("apps/v1", "DaemonSet", "log")), aPod("other", "c"),
	}
	w := drainWorlds(pods, nil)["karpenter"]
	d := w.drains(t)
	plan := d.Plan("a")
	require.Empty(t, plan.Blockers)
	assert.Equal(t, []string{"a", "b", "c"}, d.Nodes())
	assert.Equal(t, "uid-a", plan.NodeUID)
	require.Len(t, plan.Evict, 2)
	assert.Equal(t, DrainPod{
		Namespace: "shop", Name: "api", UID: "uid-api", Workload: Object{Group: "apps", Kind: "ReplicaSet", Namespace: "shop", Name: "api-5d9"}, FitsOn: "b", Version: "1",
	}, plan.Evict[0])
	assert.Equal(t, []string{"tmp"}, plan.Evict[1].DataLost)
	require.Len(t, plan.Stay, 1)
	assert.Nil(t, d.Plan("x"))
	assert.Equal(t, plan, d.Plan("a"), "a plan changes nothing for the next one")

	same := *plan
	same.Evict = slices.Clone(plan.Evict)
	same.Evict[0].FitsOn, same.CollectedAt = "c", now.Add(time.Hour)
	assert.Equal(t, plan.Digest(), same.Digest(), "where the pods go isn't what is approved")
	same.Evict[0].UID = "another"
	assert.NotEqual(t, plan.Digest(), same.Digest())
}

func TestDrainAnswer(t *testing.T) {
	w := drainWorlds([]corev1.Pod{aPod("once", "a", bare), aPod("web", "b"), aPod("api", "c")}, nil)["cluster autoscaler"]
	w.nodes = append(w.nodes, aNode("d", inGroup))
	w.pods = append(w.pods, aPod("x", "d"))
	d := w.drains(t)
	a := d.Answer([]string{"gone", "a", "d"}, nil, false)
	require.NotNil(t, a.Plan)
	assert.Equal(t, "d", a.Plan.Node)
	assert.Equal(t, 2, a.Nodes)
	require.Len(t, a.Blocked, 1)
	assert.Equal(t, "a", a.Blocked[0].Node)
	assert.Empty(t, a.Blocked[0].Evict)
	assert.Equal(t, "c", d.Answer(nil, []string{"d"}, false).Plan.Node, "b has the agent")
	assert.Nil(t, d.Answer([]string{"a"}, nil, true).Plan)
}

// While Sartor drains a node, its own cordon and the pods that it evicted hold nothing up.
func TestRunningDrain(t *testing.T) {
	pods := []corev1.Pod{aPod("web", "a", stopping), aPod("api", "a")}
	w := drainWorlds(pods, nil)["karpenter"]
	w.nodes[0].Spec.Unschedulable = true
	ours := func(o *DrainOptions) { o.Running, o.Evicted = "a", map[string]bool{"uid-web": true} }
	plan := w.drains(t, ours).Plan("a")
	assert.Empty(t, plan.Blockers)
	require.Len(t, plan.Evict, 1)
	assert.Equal(t, "api", plan.Evict[0].Name)

	w = drainWorlds(nil, nil)["karpenter"]
	w.nodes[0].Spec.Unschedulable = true
	assert.Empty(t, w.drains(t, ours).Plan("a").Blockers, "the empty node")
	assert.Equal(t, []string{"otherNode temporary"}, w.drains(t, ours).Plan("c").codes()[1:2])
}

// Facts from the usual collection have no UIDs, so nothing can be drained with them.
func TestDrainNeedsUIDs(t *testing.T) {
	w := drainWorlds([]corev1.Pod{aPod("web", "a")}, nil)["karpenter"]
	d := NewDrains(w.facts(t), DrainOptions{CollectedAt: now, AgentNamespace: "shop", AgentName: "web"})
	assert.Contains(t, d.Plan("a").codes(), "notReadable")
}

// The node of the agent itself has to stay, so it has to be known.
func TestDrainNeedsTheAgent(t *testing.T) {
	d := drainWorlds([]corev1.Pod{aPod("web", "a")}, nil)["karpenter"].drains(t, func(o *DrainOptions) { o.AgentName = "another" })
	assert.Equal(t, []string{"agent"}, d.Plan("a").codes())
}

// What a pull request can change is offered with the fix, and nothing else is.
func TestGitFix(t *testing.T) {
	thing := owned("example.com/v1", "Thing", "x")
	for name, r := range map[string]struct {
		pod  corev1.Pod
		code Code
		want *GitFix
	}{
		"safe-to-evict":  {aPod("web", "a", note(safeToEvict, "false")), CodeNotSafeToEvict, &GitFix{Annotation: safeToEvict}},
		"do-not-disrupt": {aPod("web", "a", note(doNotDisrupt, "true")), CodeDoNotDisrupt, &GitFix{Annotation: doNotDisrupt}},
		"volumes": {aPod("web", "a", volume("tmp", emptyDir), volume("data", emptyDir), note(safeVolumes, "tmp")), CodeLocalStorage,
			&GitFix{Annotation: safeVolumes, Value: "tmp,data"}},
		"another controller":        {aPod("x", "a", thing), CodeCustomController, &GitFix{Annotation: safeToEvict, Value: "true"}},
		"a bare pod":                {aPod("once", "a", bare, note(safeToEvict, "false")), CodeNotSafeToEvict, nil},
		"no controller":             {aPod("once", "a", bare), CodePodWithoutController, nil},
		"do-not-disrupt for a time": {aPod("web", "a", note(doNotDisrupt, "72h")), CodeDoNotDisrupt, nil},
	} {
		t.Run(name, func(t *testing.T) {
			plan := drainWorlds([]corev1.Pod{r.pod}, nil)["karpenter"].drains(t).Plan("a")
			i := slices.IndexFunc(plan.Blockers, func(b DrainBlocker) bool { return b.Code == r.code })
			require.GreaterOrEqual(t, i, 0, "%+v", plan.Blockers)
			var got *GitFix
			if f := plan.Blockers[i].Fix; f != nil {
				got = f.Git
			}
			assert.Equal(t, r.want, got)
		})
	}
	assert.Equal(t, &GitFix{OneAtATime: true}, gitFix(CodePDBNeverAllows, &pod{owner: &agentv1.PodOwner{Kind: "ReplicaSet"}}))
	assert.Nil(t, gitFix(CodePDBNeverAllows, &pod{owner: &agentv1.PodOwner{Kind: "Thing"}}), "Kubernetes refuses maxUnavailable there")
}

// A pod that runs with less than its workload says needs room for what the next one asks for.
func TestDrainRoomForReplacement(t *testing.T) {
	for name, w := range drainWorlds([]corev1.Pod{aPod("web", "a"), aPod("zoo", "a")}, nil) {
		assert.Empty(t, w.drains(t).Plan("a").Blockers, name)
		w.pods = w.pods[:2]
		w.replaced = func(p *corev1.Pod) *corev1.Pod {
			if p.Name != "web" {
				return nil
			}
			p = p.DeepCopy()
			requests("cpu", "5")(p)
			return p
		}
		d := w.drains(t)
		for range 2 {
			plan := d.Plan("a")
			assert.Equal(t, []string{"noRoom temporary"}, plan.codes(), name)
			assert.Equal(t, "web-5d9", plan.Blockers[0].Object.Name)
		}
		w.pods = w.pods[:2]
		w.replaced = func(p *corev1.Pod) *corev1.Pod { return p }
		assert.Empty(t, w.drains(t).Plan("a").Blockers, name)
	}
}
