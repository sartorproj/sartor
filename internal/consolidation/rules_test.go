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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/pricing"
)

const (
	doNotDisrupt = "karpenter.sh/do-not-disrupt"
	safeToEvict  = "cluster-autoscaler.kubernetes.io/safe-to-evict"
	safeVolumes  = "cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes"
)

func unitPrices() Prices {
	return Prices{Source: PriceOwn, Units: pricing.Prices{CPUPricePerCoreHour: ptr(0.04), MemPricePerGiBHour: ptr(0.005)}}
}

func labels(k, v string) func(*corev1.Pod) { return func(p *corev1.Pod) { p.Labels[k] = v } }

var hostPath = corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/x"}}
var emptyDir = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
var inMemory = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}

func tolerates(key string) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		p.Spec.Tolerations = append(p.Spec.Tolerations, corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists})
	}
}

// rule is a cluster in which something is on node a, and what that does.
type rule struct {
	name    string
	pods    []corev1.Pod
	pdbs    []policyv1.PodDisruptionBudget
	change  func(*world)
	codes   []string
	outcome Outcome
}

func (r rule) run(t *testing.T, w *world) {
	t.Run(r.name, func(t *testing.T) {
		w.pods, w.pdbs = r.pods, r.pdbs
		if r.change != nil {
			r.change(w)
		}
		n := w.assess(t).node(t, "a")
		if r.codes == nil {
			r.codes = []string{}
		}
		assert.Equal(t, r.codes, n.codes(), n.Message)
		assert.Equal(t, r.outcome, n.Outcome, n.Message)
	})
}

var alwaysAllow = func(b *policyv1.PodDisruptionBudget) {
	b.Spec.UnhealthyPodEvictionPolicy = ptr(policyv1.AlwaysAllow)
}

func disruption(d map[string]any, spec ...map[string]any) func(*world) {
	return func(w *world) { w.pools = []unstructured.Unstructured{aPool("batch", d, spec...)} }
}

func karpenterVersion(v string) func(*world) {
	return func(w *world) { w.deployments = []appsv1.Deployment{karpenterDeployment(v)} }
}

func budget(fields ...string) map[string]any {
	m := map[string]any{}
	for i := 0; i < len(fields); i += 2 {
		m[fields[i]] = fields[i+1]
	}
	return map[string]any{"budgets": []any{m}}
}

func TestKarpenterRules(t *testing.T) {
	blocked := []string{"doNotDisrupt blocks"}
	for _, r := range []rule{
		{name: "nothing", pods: []corev1.Pod{aPod("web", "a")}, outcome: OutcomeGoesAnyway},
		{name: "no pods", outcome: OutcomeGoesAnyway},
		{name: "do-not-disrupt", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "true"))}, codes: blocked, outcome: OutcomeRemovable},
		{name: "do-not-disrupt on a DaemonSet", pods: []corev1.Pod{aPod("log", "a", owned("apps/v1", "DaemonSet", "log"), note(doNotDisrupt, "true"))},
			codes: blocked, outcome: OutcomeRemovable},
		{name: "do-not-disrupt on a static pod", pods: []corev1.Pod{aPod("proxy", "a", static, note(doNotDisrupt, "true"))}, codes: blocked, outcome: OutcomeRemovable},
		{name: "do-not-disrupt on a pod that stops", pods: []corev1.Pod{aPod("web", "a", stopping, note(doNotDisrupt, "true"))}, outcome: OutcomeGoesAnyway},
		{name: "do-not-disrupt with another value", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "yes"))}, outcome: OutcomeGoesAnyway},
		{name: "do-not-disrupt: false", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "false"))}, outcome: OutcomeGoesAnyway},
		{name: "do-not-disrupt for a time", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "72h"))},
			codes: []string{"doNotDisrupt temporary"}, outcome: OutcomeTemporary},
		{name: "do-not-disrupt for a time that is over", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "48h"))}, outcome: OutcomeGoesAnyway},
		{name: "do-not-disrupt for no time", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "-1h"))}, outcome: OutcomeGoesAnyway},
		{name: "do-not-disrupt for a time, not started", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "1h"), func(p *corev1.Pod) { p.Status.StartTime = nil })},
			codes: []string{"doNotDisrupt temporary"}, outcome: OutcomeTemporary},
		{name: "do-not-disrupt for a time before 1.12", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "72h"))},
			change: karpenterVersion("1.11.3"), outcome: OutcomeGoesAnyway},
		{name: "do-not-disrupt before 1.12", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "true"))},
			change: karpenterVersion("1.11.3"), codes: blocked, outcome: OutcomeRemovable},
		{name: "do-not-evict", pods: []corev1.Pod{aPod("web", "a", note("karpenter.sh/do-not-evict", "true"))},
			codes: []string{"outdatedAnnotation none"}, outcome: OutcomeGoesAnyway},
		{name: "a job", pods: []corev1.Pod{aPod("job", "a", owned("batch/v1", "Job", "job"), note(doNotDisrupt, "true"))}, codes: blocked, outcome: OutcomeJob},

		{name: "a PDB that never allows", pods: []corev1.Pod{aPod("web", "a")}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 1, 1, 1)},
			codes: []string{"pdbNeverAllows blocks"}, outcome: OutcomeRemovable},
		{name: "a PDB that allows one", pods: []corev1.Pod{aPod("web", "a")}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 3, 2, 3)}, outcome: OutcomeGoesAnyway},
		{name: "a PDB with pods that aren't healthy", pods: []corev1.Pod{aPod("web", "a")}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 3, 2, 2)},
			codes: []string{"pdbNotNow temporary"}, outcome: OutcomeTemporary},
		{name: "a PDB that Kubernetes didn't look at yet", pods: []corev1.Pod{aPod("web", "a")},
			pdbs:  []policyv1.PodDisruptionBudget{aPDB("web", 1, 1, 1, func(b *policyv1.PodDisruptionBudget) { b.Generation = 2; b.Status.ObservedGeneration = 1 })},
			codes: []string{"pdbNotNow temporary"}, outcome: OutcomeTemporary},
		{name: "a PDB that can't be synced", pods: []corev1.Pod{aPod("web", "a")},
			pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 0, 0, 0, func(b *policyv1.PodDisruptionBudget) {
				b.Status.Conditions = []metav1.Condition{{Type: policyv1.DisruptionAllowedCondition, Status: metav1.ConditionFalse, Reason: policyv1.SyncFailedReason}}
			})},
			codes: []string{"pdbSyncFailed blocks"}, outcome: OutcomeRemovable},
		{name: "two PDBs that allow", pods: []corev1.Pod{aPod("web", "a", labels("tier", "x"))},
			pdbs:  []policyv1.PodDisruptionBudget{aPDB("web", 3, 1, 3), aPDB("web", 3, 1, 3, func(b *policyv1.PodDisruptionBudget) { b.Name = "other" })},
			codes: []string{"severalPDBs blocks"}, outcome: OutcomeRemovable},
		{name: "a PDB of another namespace", pods: []corev1.Pod{aPod("web", "a", in("other"))}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 1, 1, 1)}, outcome: OutcomeGoesAnyway},
		{name: "AlwaysAllow, not ready", pods: []corev1.Pod{aPod("web", "a", notReady)}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 1, 1, 0, alwaysAllow)}, outcome: OutcomeGoesAnyway},
		{name: "AlwaysAllow, ready", pods: []corev1.Pod{aPod("web", "a")}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 1, 1, 1, alwaysAllow)},
			codes: []string{"pdbNeverAllows blocks"}, outcome: OutcomeRemovable},
		{name: "a PDB for a DaemonSet", pods: []corev1.Pod{aPod("log", "a", owned("apps/v1", "DaemonSet", "log"))}, pdbs: []policyv1.PodDisruptionBudget{aPDB("log", 1, 1, 1)},
			codes: []string{"pdbNeverAllows blocks"}, outcome: OutcomeRemovable},
		{name: "a PDB for a pod that tolerates everything", pods: []corev1.Pod{aPod("log", "a", tolerates(""))}, pdbs: []policyv1.PodDisruptionBudget{aPDB("log", 1, 1, 1)}, outcome: OutcomeGoesAnyway},
		{name: "a PDB for a static pod", pods: []corev1.Pod{aPod("proxy", "a", static)}, pdbs: []policyv1.PodDisruptionBudget{aPDB("proxy", 1, 1, 1)}, outcome: OutcomeGoesAnyway},
		{name: "a PDB and do-not-disrupt", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "true"))}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 1, 1, 1)},
			codes: []string{"doNotDisrupt blocks", "pdbNeverAllows blocks"}, outcome: OutcomeRemovable},

		{name: "what only holds the Cluster Autoscaler", pods: []corev1.Pod{
			aPod("bare", "a", bare, in("kube-system"), volume("data", emptyDir), volume("host", hostPath), note(safeToEvict, "false")),
			aPod("operator", "a", owned("example.com/v1", "Database", "db")),
		}, outcome: OutcomeGoesAnyway},

		{name: "the node", change: func(w *world) { w.nodes[0].Annotations[doNotDisrupt] = "true" }, codes: []string{"nodeAnnotation blocks"}, outcome: OutcomeRemovable},
		{name: "the node for a time", change: func(w *world) { w.nodes[0].Annotations[doNotDisrupt] = "1000h" }, outcome: OutcomeGoesAnyway},
		{name: "the node with the annotation of the other", change: func(w *world) {
			w.nodes[0].Annotations["cluster-autoscaler.kubernetes.io/scale-down-disabled"] = "true"
		}, outcome: OutcomeGoesAnyway},

		{name: "static pool", pods: []corev1.Pod{aPod("web", "a")}, change: disruption(map[string]any{}, map[string]any{"replicas": int64(2)}),
			codes: []string{"staticPool blocks"}, outcome: OutcomeRemovable},
		{name: "consolidateAfter: Never", change: disruption(map[string]any{"consolidateAfter": "Never", "consolidationPolicy": "WhenEmpty"}),
			codes: []string{"consolidationOff blocks"}, outcome: OutcomeRemovable},
		{name: "WhenEmpty with a pod", pods: []corev1.Pod{aPod("web", "a")}, change: disruption(map[string]any{"consolidationPolicy": "WhenEmpty"}),
			codes: []string{"onlyEmptyNodes blocks"}, outcome: OutcomeRemovable},
		{name: "WhenEmpty with a DaemonSet", pods: []corev1.Pod{aPod("log", "a", owned("apps/v1", "DaemonSet", "log"))},
			change: disruption(map[string]any{"consolidationPolicy": "WhenEmpty"}), outcome: OutcomeGoesAnyway},
		{name: "WhenEmpty with a pod that stops", pods: []corev1.Pod{aPod("web", "a", stopping)}, change: disruption(map[string]any{"consolidationPolicy": "WhenEmpty"}), outcome: OutcomeGoesAnyway},
		{name: "WhenEmpty with a pod of a StatefulSet that stops", pods: []corev1.Pod{aPod("db-0", "a", stopping, owned("apps/v1", "StatefulSet", "db"))},
			change: disruption(map[string]any{"consolidationPolicy": "WhenEmpty"}), codes: []string{"onlyEmptyNodes blocks"}, outcome: OutcomeRemovable},
		{name: "Balanced", pods: []corev1.Pod{aPod("web", "a")}, change: disruption(map[string]any{"consolidationPolicy": "Balanced"}), outcome: OutcomeGoesAnyway},
		{name: "budget 0", pods: []corev1.Pod{aPod("web", "a")}, change: disruption(budget("nodes", "0")), codes: []string{"budgetZero blocks"}, outcome: OutcomeRemovable},
		{name: "budget 0%", pods: []corev1.Pod{aPod("web", "a")}, change: disruption(budget("nodes", "0%")), codes: []string{"budgetZero blocks"}, outcome: OutcomeRemovable},
		{name: "budget 1%", pods: []corev1.Pod{aPod("web", "a")}, change: disruption(budget("nodes", "1%")), outcome: OutcomeGoesAnyway},
		{name: "budget at another time", pods: []corev1.Pod{aPod("web", "a")}, change: disruption(budget("nodes", "0", "schedule", "0 20 * * *", "duration", "8h")), outcome: OutcomeGoesAnyway},
		{name: "budget now", pods: []corev1.Pod{aPod("web", "a")}, change: disruption(budget("nodes", "0", "schedule", "0 8 * * *", "duration", "8h")),
			codes: []string{"budgetZero temporary"}, outcome: OutcomeTemporary},
		{name: "budget all day", pods: []corev1.Pod{aPod("web", "a")}, change: disruption(budget("nodes", "0", "schedule", "0 0 * * *", "duration", "24h")),
			codes: []string{"budgetZero blocks"}, outcome: OutcomeRemovable},
		{name: "no NodePool", change: func(w *world) { w.nodes[0].Labels["karpenter.sh/nodepool"] = "old" }, outcome: OutcomeNotSure},
		{name: "NodePools forbidden", change: func(w *world) { w.forbidden = []string{"nodepools"} }, outcome: OutcomeNotSure},
		{name: "PDBs forbidden", change: func(w *world) { w.forbidden = []string{"poddisruptionbudgets"} }, outcome: OutcomeNotSure},
	} {
		r.run(t, karpenterWorld())
	}
}

func TestBudgets(t *testing.T) {
	b := func(nodes, schedule, duration string, reasons ...string) *agentv1.NodePoolBudget {
		return &agentv1.NodePoolBudget{Nodes: nodes, Schedule: schedule, Duration: duration, Reasons: reasons}
	}
	for name, tt := range map[string]struct {
		list []*agentv1.NodePoolBudget
		want Effect
	}{
		"none":                       {nil, ""},
		"10%":                        {[]*agentv1.NodePoolBudget{b("10%", "", "")}, ""},
		"for another reason":         {[]*agentv1.NodePoolBudget{b("0", "", "", "Drifted", "Empty")}, ""},
		"for this reason":            {[]*agentv1.NodePoolBudget{b("0", "", "", "Drifted", "Underutilized")}, Blocks},
		"one of two":                 {[]*agentv1.NodePoolBudget{b("50%", "", ""), b("0", "", "")}, Blocks},
		"the wrong schedule":         {[]*agentv1.NodePoolBudget{b("5", "every day", "1h", "Drifted")}, Blocks},
		"no duration":                {[]*agentv1.NodePoolBudget{b("0", "0 0 * * *", "")}, ""},
		"no schedule":                {[]*agentv1.NodePoolBudget{b("0", "", "1h")}, Blocks},
		"ends right now":             {[]*agentv1.NodePoolBudget{b("0", "0 4 * * *", "8h")}, ""},
		"starts right now":           {[]*agentv1.NodePoolBudget{b("0", "0 12 * * *", "8h")}, Temporary},
		"two that take turns":        {[]*agentv1.NodePoolBudget{b("0", "0 0 * * *", "12h"), b("0", "0 12 * * *", "12h")}, Blocks},
		"two with a gap":             {[]*agentv1.NodePoolBudget{b("0", "0 0 * * *", "13h"), b("0", "0 13 * * *", "10h")}, Temporary},
		"free only on Sundays":       {[]*agentv1.NodePoolBudget{b("0", "0 0 * * 1", "144h")}, Temporary},
		"free only once in a month":  {[]*agentv1.NodePoolBudget{b("0", "0 0 1 * *", "672h")}, Blocks},
		"every minute":               {[]*agentv1.NodePoolBudget{b("0", "* * * * *", "1m")}, Blocks},
		"a day that is never there":  {[]*agentv1.NodePoolBudget{b("0", "0 0 30 2 *", "1h")}, ""},
		"the short names of a month": {[]*agentv1.NodePoolBudget{b("0", "@monthly", "1h")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			effect, message := budgets(tt.list, "Underutilized", now)
			assert.Equal(t, tt.want, effect, message)
			assert.Equal(t, tt.want == "", message == "")
		})
	}
	_, message := budgets([]*agentv1.NodePoolBudget{b("0", "0 0 * * *", "13h"), b("0", "0 13 * * *", "10h")}, "Empty", now.In(time.FixedZone("", 7200)))
	assert.Contains(t, message, "2026-06-10 23:00 UTC")
}

func ca(version string, args ...string) func(*world) {
	return func(w *world) { w.deployments = []appsv1.Deployment{caDeployment(version, args...)} }
}

// managed is a Cluster Autoscaler that the provider runs.
func managed(provider string) func(*world) {
	return func(w *world) {
		w.deployments, w.status = nil, webGroup()
		for i := range w.nodes {
			w.nodes[i].Spec.ProviderID = provider + "://x"
		}
	}
}

func TestClusterAutoscalerRules(t *testing.T) {
	system := func(change ...func(*corev1.Pod)) []corev1.Pod {
		return []corev1.Pod{aPod("dns", "a", append([]func(*corev1.Pod){in("kube-system")}, change...)...)}
	}
	local := []corev1.Pod{aPod("web", "a", volume("cache", emptyDir), volume("host", hostPath))}
	custom := []corev1.Pod{aPod("db", "a", owned("example.com/v1", "Database", "db"))}
	daemon := owned("apps/v1", "DaemonSet", "log")
	for _, r := range []rule{
		{name: "nothing", pods: []corev1.Pod{aPod("web", "a")}, outcome: OutcomeGoesAnyway},
		{name: "what only holds Karpenter", pods: []corev1.Pod{aPod("web", "a", note(doNotDisrupt, "true"))}, outcome: OutcomeGoesAnyway},
		{name: "without a controller", pods: []corev1.Pod{aPod("web", "a", bare)}, codes: []string{"podWithoutController blocks"}, outcome: OutcomeRemovable},
		{name: "static", pods: []corev1.Pod{aPod("proxy", "a", static, volume("host", hostPath))}, outcome: OutcomeGoesAnyway},
		{name: "another controller", pods: custom, codes: []string{"customController blocks"}, outcome: OutcomeRemovable},
		{name: "another controller, flag off", pods: custom, change: ca("1.35.0", "--skip-nodes-with-custom-controller-pods=false"), outcome: OutcomeGoesAnyway},
		{name: "another controller, flag unreadable", pods: custom, change: ca("1.35.0", "--skip-nodes-with-custom-controller-pods=$(X)"),
			codes: []string{"customController mayBlock"}, outcome: OutcomeNotSure},
		{name: "without a controller, flag off", pods: []corev1.Pod{aPod("web", "a", bare)}, change: ca("1.35.0", "--skip-nodes-with-custom-controller-pods=false"),
			codes: []string{"podWithoutController blocks"}, outcome: OutcomeRemovable},
		{name: "a Job", pods: []corev1.Pod{aPod("job", "a", owned("batch/v1", "Job", "job"))}, outcome: OutcomeGoesAnyway},
		{name: "a Job with local storage", pods: []corev1.Pod{aPod("job", "a", owned("batch/v1", "Job", "job"), volume("x", emptyDir))},
			codes: []string{"localStorage blocks"}, outcome: OutcomeJob},

		{name: "system pod, old version", pods: system(), change: ca("1.32.1"), codes: []string{"systemPod blocks"}, outcome: OutcomeRemovable},
		{name: "system pod", pods: system(), change: ca("1.33.0"), outcome: OutcomeGoesAnyway},
		{name: "young system pod", pods: system(started(30 * time.Minute)), change: ca("1.33.0"), codes: []string{"systemPod temporary"}, outcome: OutcomeTemporary},
		{name: "system pod with another timeout", pods: system(), change: ca("1.33.0", "--blocking-system-pod-distruption-timeout=72h"),
			codes: []string{"systemPod temporary"}, outcome: OutcomeTemporary},
		{name: "system pod after the timeout skips the later rules", pods: system(volume("x", emptyDir), note(safeToEvict, "false")), change: ca("1.33.0"), outcome: OutcomeGoesAnyway},
		{name: "system pod after the timeout, but without a controller", pods: system(bare), change: ca("1.33.0"), codes: []string{"podWithoutController blocks"}, outcome: OutcomeRemovable},
		{name: "system pod, unknown version", pods: system(), change: ca("latest"), codes: []string{"systemPod mayBlock"}, outcome: OutcomeNotSure},
		{name: "system pod, flag off", pods: system(), change: ca("1.32.1", "--skip-nodes-with-system-pods=false"), outcome: OutcomeGoesAnyway},
		{name: "system pod with a PDB", pods: system(), change: func(w *world) {
			ca("1.32.1")(w)
			w.pdbs = []policyv1.PodDisruptionBudget{aPDB("dns", 2, 1, 2, func(b *policyv1.PodDisruptionBudget) { b.Namespace = "kube-system" })}
		}, outcome: OutcomeGoesAnyway},
		{name: "system pod of a DaemonSet", pods: system(daemon), change: ca("1.32.1"), outcome: OutcomeGoesAnyway},

		{name: "safe-to-evict: false", pods: []corev1.Pod{aPod("web", "a", note(safeToEvict, "false"))}, codes: []string{"notSafeToEvict blocks"}, outcome: OutcomeRemovable},
		{name: "safe-to-evict: on-completion", pods: []corev1.Pod{aPod("web", "a", bare, note(safeToEvict, "on-completion"))},
			codes: []string{"notSafeToEvict temporary"}, outcome: OutcomeTemporary},
		{name: "safe-to-evict: true skips the rules", pods: system(bare, volume("x", emptyDir), note(safeToEvict, "true")), change: ca("1.32.1"), outcome: OutcomeGoesAnyway},
		{name: "safe-to-evict: true, but a PDB", pods: []corev1.Pod{aPod("web", "a", note(safeToEvict, "true"))}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 1, 1, 1)},
			codes: []string{"pdbNeverAllows blocks"}, outcome: OutcomeRemovable},
		{name: "DaemonSet with all of it", pods: []corev1.Pod{aPod("log", "a", daemon, volume("x", hostPath), note(safeToEvict, "false"))},
			pdbs: []policyv1.PodDisruptionBudget{aPDB("log", 1, 1, 1)}, outcome: OutcomeGoesAnyway},

		{name: "local storage", pods: local, codes: []string{"localStorage blocks"}, outcome: OutcomeRemovable},
		{name: "local storage, all named", pods: []corev1.Pod{aPod("web", "a", volume("cache", emptyDir), volume("host", hostPath), note(safeVolumes, "cache,host"))}, outcome: OutcomeGoesAnyway},
		{name: "local storage, one named", pods: []corev1.Pod{aPod("web", "a", volume("cache", emptyDir), volume("host", hostPath), note(safeVolumes, "cache"))},
			codes: []string{"localStorage blocks"}, outcome: OutcomeRemovable},
		{name: "in memory", pods: []corev1.Pod{aPod("web", "a", volume("cache", inMemory))}, outcome: OutcomeGoesAnyway},
		{name: "local storage, flag off", pods: local, change: ca("1.35.0", "--skip-nodes-with-local-storage=false"), outcome: OutcomeGoesAnyway},

		{name: "a PDB", pods: []corev1.Pod{aPod("web", "a")}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 1, 1, 1)}, codes: []string{"pdbNeverAllows blocks"}, outcome: OutcomeRemovable},
		{name: "AlwaysAllow, not ready", pods: []corev1.Pod{aPod("web", "a", notReady)}, pdbs: []policyv1.PodDisruptionBudget{aPDB("web", 1, 1, 0, alwaysAllow)},
			codes: []string{"pdbNeverAllows blocks"}, outcome: OutcomeRemovable},
		{name: "a placeholder", pods: []corev1.Pod{aPod("pause", "a", bare, func(p *corev1.Pod) { p.Spec.Priority = ptr(int32(-11)) })}, outcome: OutcomeGoesAnyway},
		{name: "priority -10", pods: []corev1.Pod{aPod("pause", "a", bare, func(p *corev1.Pod) { p.Spec.Priority = ptr(int32(-10)) })},
			codes: []string{"podWithoutController blocks"}, outcome: OutcomeRemovable},

		{name: "the node", change: func(w *world) {
			w.nodes[0].Annotations["cluster-autoscaler.kubernetes.io/scale-down-disabled"] = "true"
		},
			codes: []string{"nodeAnnotation blocks"}, outcome: OutcomeRemovable},
		{name: "scale-down off", change: ca("1.35.0", "--scale-down-enabled=false"), codes: []string{"consolidationOff blocks"}, outcome: OutcomeRemovable},
		{name: "scale-down unreadable", change: ca("1.35.0", "--scale-down-enabled=$(X)"), codes: []string{"consolidationOff mayBlock"}, outcome: OutcomeNotSure},

		{name: "half of it requested", pods: []corev1.Pod{aPod("web", "a", requests("cpu", "2"))}, outcome: OutcomeGoesAnyway},
		{name: "more than half requested", pods: []corev1.Pod{aPod("web", "a", requests("cpu", "2001m"))}, outcome: OutcomeTooBusy},
		{name: "more than half of the memory", pods: []corev1.Pod{aPod("web", "a", requests("memory", "9Gi"))}, outcome: OutcomeTooBusy},
		{name: "another threshold", pods: []corev1.Pod{aPod("web", "a", requests("cpu", "2500m"))}, change: ca("1.35.0", "--scale-down-utilization-threshold=0.7"), outcome: OutcomeGoesAnyway},
		{name: "unreadable threshold", change: ca("1.35.0", "--scale-down-utilization-threshold=$(X)"), outcome: OutcomeNotSure},
		{name: "a DaemonSet counts", pods: []corev1.Pod{aPod("log", "a", daemon, requests("cpu", "2500m"))}, outcome: OutcomeTooBusy},
		{name: "a DaemonSet doesn't count", pods: []corev1.Pod{aPod("log", "a", daemon, requests("cpu", "2500m"))}, change: ca("1.35.0", "--ignore-daemonsets-utilization"), outcome: OutcomeGoesAnyway},
		{name: "blocked and busy", pods: []corev1.Pod{aPod("web", "a", bare, requests("cpu", "3"))}, codes: []string{"podWithoutController blocks"}, outcome: OutcomeTooBusy},
		{name: "a GPU node only counts GPUs", pods: []corev1.Pod{aPod("web", "a", requests("cpu", "3"))}, change: func(w *world) {
			nodeLabel("k8s.amazonaws.com/accelerator", "nvidia-l4")(&w.nodes[0])
			allocatable("nvidia.com/gpu", "4")(&w.nodes[0])
		}, outcome: OutcomeGoesAnyway},
		{name: "a GPU node with most GPUs used", pods: []corev1.Pod{aPod("web", "a", requests("nvidia.com/gpu", "3"))}, change: func(w *world) {
			nodeLabel("k8s.amazonaws.com/accelerator", "nvidia-l4")(&w.nodes[0])
			allocatable("nvidia.com/gpu", "4")(&w.nodes[0])
		}, outcome: OutcomeTooBusy},

		{name: "GKE: local storage", pods: local, change: managed("gce"), outcome: OutcomeGoesAnyway},
		{name: "GKE: another controller", pods: custom, change: managed("gce"), codes: []string{"customController mayBlock"}, outcome: OutcomeNotSure},
		{name: "GKE: without a controller", pods: []corev1.Pod{aPod("web", "a", bare)}, change: managed("gce"), codes: []string{"podWithoutController blocks"}, outcome: OutcomeRemovable},
		{name: "AKS: local storage", pods: local, change: managed("azure"), outcome: OutcomeGoesAnyway},
		{name: "another provider: local storage", pods: local, change: managed("other"), codes: []string{"localStorage mayBlock"}, outcome: OutcomeNotSure},
		{name: "no autoscaler", change: func(w *world) { w.deployments, w.status = nil, nil }, outcome: OutcomeNotManaged},
		{name: "no permission for the status", change: func(w *world) { w.deployments, w.forbidden = nil, []string{"configmaps"} }, outcome: OutcomeNotSure},
		{name: "a status that is old", change: func(w *world) { managed("gce")(w); w.opts.CollectedAt = now.Add(2 * time.Hour) }, outcome: OutcomeNotManaged},
	} {
		r.run(t, caWorld())
	}
}

func TestNotReadyAndLeaving(t *testing.T) {
	for _, r := range []rule{
		{name: "not ready", change: func(w *world) { w.nodes[0].Status.Conditions[0].Status = corev1.ConditionFalse }, outcome: OutcomeNotSure},
		{name: "deleting", pods: []corev1.Pod{aPod("web", "a", bare)}, change: func(w *world) { w.nodes[0].DeletionTimestamp = ptr(ago(0)) }, outcome: OutcomeGoesAnyway},
		{name: "tainted for removal", change: func(w *world) { taint("ToBeDeletedByClusterAutoscaler")(&w.nodes[0]) }, outcome: OutcomeGoesAnyway},
		{name: "cordoned", pods: []corev1.Pod{aPod("web", "a")}, change: func(w *world) { w.nodes[0].Spec.Unschedulable = true }, outcome: OutcomeGoesAnyway},
		{name: "Fargate", change: func(w *world) { nodeLabel("eks.amazonaws.com/compute-type", "fargate")(&w.nodes[0]) }, outcome: OutcomeNotManaged},
	} {
		r.run(t, caWorld())
	}
	w := caWorld(aPod("web", "a"), aPod("lost", "gone"))
	r := w.assess(t)
	assert.Equal(t, OutcomeNotSure, r.node(t, "gone").Outcome)
}

// Each rule has a text for its fix that names what to change.
func TestTexts(t *testing.T) {
	w := caWorld(aPod("web", "a", labels("pod-template-hash", "5d9"), volume("cache", emptyDir), volume("host", hostPath)), aPod("cart", "a"))
	w.pdbs = []policyv1.PodDisruptionBudget{aPDB("cart", 1, 1, 1)}
	r := w.assess(t)
	b := r.blocker(t, CodeLocalStorage)
	assert.Contains(t, b.Message, "Deployment shop/web")
	assert.Contains(t, b.Fix.Text, `"cache,host"`)
	assert.Equal(t, []Object{{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "web"}}, b.Workloads)
	assert.Equal(t, 1, b.WorkloadCount)
	b = r.blocker(t, CodePDBNeverAllows)
	assert.Equal(t, Object{Group: "policy", Kind: "PodDisruptionBudget", Namespace: "shop", Name: "cart"}, b.Object)
	assert.Contains(t, b.Fix.Text, "2 replicas")
	assert.Equal(t, ReasonOtherBlockers, b.Reason)
	require.Len(t, b.OtherBlockers, 1)
	assert.Equal(t, CodeLocalStorage, b.OtherBlockers[0].Code)
	assert.Equal(t, Saving{}, b.Alone)
	assert.Equal(t, 1, b.Together.Nodes)
}

// When a flag can't be read, the message says so instead of what the flag would do.
func TestUnreadableFlags(t *testing.T) {
	pods := []corev1.Pod{
		aPod("web", "a", volume("cache", emptyDir)), aPod("db", "a", owned("example.com/v1", "Database", "db")), aPod("dns", "a", in("kube-system")),
	}
	flags := map[Code]string{
		CodeLocalStorage: "--skip-nodes-with-local-storage", CodeCustomController: "--skip-nodes-with-custom-controller-pods", CodeSystemPod: "--skip-nodes-with-system-pods",
	}
	for code, flag := range flags {
		w := caWorld(pods...)
		ca("1.32.1", flag+"=$(X)")(w)
		b := w.assess(t).blocker(t, code)
		assert.Equal(t, MayBlock, b.Effect)
		assert.Contains(t, b.Message, "This only matters if "+flag+" of the Cluster Autoscaler is true, which is its default. The flag can't be read.")
		assert.NotContains(t, b.Message, "doesn't remove it")
		assert.NotContains(t, b.Message, "doesn't move such pods")

		w = caWorld(pods...)
		ca("1.32.1")(w)
		b = w.assess(t).blocker(t, code)
		assert.Equal(t, Blocks, b.Effect)
		assert.NotContains(t, b.Message, "can't be read")
	}
}
