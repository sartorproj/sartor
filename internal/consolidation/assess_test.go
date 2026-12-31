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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sartorproj/sartor/internal/pricing"
)

// month is what a node of the tests costs: 4 CPUs and 16 GiB.
const month = (4*0.04 + 16*0.005) * 730

func held(p *corev1.Pod) { p.Annotations[doNotDisrupt] = "true" }

// Two nodes whose pods fit in one free place: only one of them counts.
func TestRoomCountsOnce(t *testing.T) {
	w := karpenterWorld(aPod("one", "a", held, requests("cpu", "2")), aPod("two", "c", held, requests("cpu", "2")), aPod("there", "b", requests("cpu", "1")))
	w.nodes = append(w.nodes, aNode("c", inPool))
	r := w.assess(t)
	assert.Equal(t, 1, r.Totals.Removable.Nodes)
	assert.Equal(t, 2, r.Totals.Blocked)
	assert.InDelta(t, month, r.Totals.Removable.PerMonth, 1e-6)
	// Either of them alone could go, so both have an amount.
	for _, b := range r.Blockers {
		if b.Code == CodeDoNotDisrupt {
			assert.Equal(t, 1, b.Alone.Nodes, b.Object)
			assert.InDelta(t, month, b.Alone.PerMonth, 1e-6)
			assert.Empty(t, b.Reason)
		}
	}
}

// A node whose pods go to another one that is then kept can't be used for two.
func TestTargetsStay(t *testing.T) {
	w := karpenterWorld(aPod("one", "a", held), aPod("two", "b", held))
	inPool(&w.nodes[1])
	r := w.assess(t)
	assert.Equal(t, 1, r.Totals.Removable.Nodes, "one of two nodes has to stay")
	assert.Equal(t, 1, r.Totals.Outcomes[OutcomeNoRoom])
}

func TestSharedAndOtherBlockers(t *testing.T) {
	// The PDB of cart holds a and c. On c, do-not-disrupt holds too.
	w := karpenterWorld(
		aPod("cart-1", "a", app("cart")), aPod("cart-2", "c", app("cart")), aPod("web", "c", held),
	)
	w.nodes = append(w.nodes, aNode("c", inPool))
	w.pdbs = []policyv1.PodDisruptionBudget{aPDB("cart", 2, 2, 2)}
	r := w.assess(t)
	pdb, web := r.blocker(t, CodePDBNeverAllows), r.blocker(t, CodeDoNotDisrupt)
	assert.Equal(t, 2, pdb.Nodes)
	assert.Equal(t, 2, pdb.Pods)
	assert.Equal(t, 2, pdb.WorkloadCount)
	assert.Equal(t, 1, pdb.Alone.Nodes)
	assert.Equal(t, 2, pdb.Together.Nodes)
	assert.Equal(t, 0, web.Alone.Nodes)
	assert.Equal(t, ReasonOtherBlockers, web.Reason)
	require.Len(t, web.OtherBlockers, 1)
	assert.Equal(t, BlockerRef{ID: pdb.ID, Code: pdb.Code, Effect: Blocks, Object: pdb.Object}, web.OtherBlockers[0])
	assert.Equal(t, 2, r.Totals.Removable.Nodes)
	assert.Equal(t, pdb.ID, r.Blockers[0].ID, "the largest amount first")
}

func TestLasting(t *testing.T) {
	young := func(w *world) *Report { return w.assess(t) }
	w := karpenterWorld(aPod("web", "a", held, started(23*time.Hour)))
	r := young(w)
	assert.Equal(t, OutcomeRecent, r.node(t, "a").Outcome)
	b := r.blocker(t, CodeDoNotDisrupt)
	assert.Equal(t, ReasonRecent, b.Reason)
	assert.True(t, b.Since.Equal(now.Add(-23*time.Hour)))
	assert.Zero(t, r.Totals.Removable.Nodes)

	w = karpenterWorld(aPod("web", "a", held, started(24*time.Hour)))
	assert.Equal(t, OutcomeRemovable, young(w).node(t, "a").Outcome, "exactly a day")

	w = karpenterWorld(aPod("web-1", "a", held, app("web"), labels("pod-template-hash", "x"), started(time.Hour), owned("apps/v1", "ReplicaSet", "web-x")),
		aPod("web-2", "c", held, app("web"), labels("pod-template-hash", "x"), owned("apps/v1", "ReplicaSet", "web-x")))
	w.nodes = append(w.nodes, aNode("c", inPool))
	assert.Equal(t, OutcomeRemovable, young(w).node(t, "a").Outcome, "the oldest pod counts")

	w = karpenterWorld(aPod("web", "a", held))
	w.nodes[0].CreationTimestamp = ago(time.Hour)
	r = young(w)
	assert.Equal(t, OutcomeRecent, r.node(t, "a").Outcome, "the node is young")
	assert.Equal(t, ReasonRecent, r.blocker(t, CodeDoNotDisrupt).Reason)

	w = karpenterWorld(aPod("web", "a"))
	w.pdbs = []policyv1.PodDisruptionBudget{aPDB("web", 1, 1, 1, func(b *policyv1.PodDisruptionBudget) { b.CreationTimestamp = ago(time.Hour) })}
	assert.Equal(t, OutcomeRecent, young(w).node(t, "a").Outcome, "the PDB is younger than the pod")

	// A young node without room has no amount for another reason.
	w = karpenterWorld(aPod("web", "a", held, started(time.Hour), requests("cpu", "3900m")))
	assert.Equal(t, OutcomeNoRoom, young(w).node(t, "a").Outcome)

	// Nothing says since when a pool has a setting, so a scan counts it at once.
	w = karpenterWorld(aPod("web", "a"))
	disruption(budget("nodes", "0"))(w)
	r = young(w)
	assert.Equal(t, OutcomeRemovable, r.node(t, "a").Outcome)
	b = r.blocker(t, CodeBudgetZero)
	assert.Contains(t, b.Message, "Since when isn't known")

	// The server knows it, and then only that counts.
	w.opts.Since = map[string]time.Time{b.ID: now.Add(-time.Hour)}
	r = young(w)
	assert.Equal(t, OutcomeRecent, r.node(t, "a").Outcome)
	assert.NotContains(t, r.blocker(t, CodeBudgetZero).Message, "Since when")
	w.opts.Since = map[string]time.Time{}
	assert.Equal(t, OutcomeRecent, young(w).node(t, "a").Outcome, "never seen before")
	w.opts.Since = map[string]time.Time{b.ID: now.Add(-25 * time.Hour)}
	r = young(w)
	assert.Equal(t, OutcomeRemovable, r.node(t, "a").Outcome)
	assert.True(t, r.blocker(t, CodeBudgetZero).Since.Equal(now.Add(-25*time.Hour)))
}

func TestNeverRecovers(t *testing.T) {
	w := karpenterWorld(aPod("web", "a", started(8*24*time.Hour)))
	w.pdbs = []policyv1.PodDisruptionBudget{aPDB("web", 3, 2, 2, func(b *policyv1.PodDisruptionBudget) { b.CreationTimestamp = ago(8 * 24 * time.Hour) })}
	b := w.assess(t).blocker(t, CodePDBNotNow)
	assert.Contains(t, b.Message, "more than 7 days")
	assert.NotNil(t, b.Fix)
	assert.Equal(t, ReasonTemporary, b.Reason)
}

func TestManyWorkloads(t *testing.T) {
	w := karpenterWorld()
	disruption(map[string]any{"consolidationPolicy": "WhenEmpty"})(w)
	for i := range 25 {
		w.pods = append(w.pods, aPod(fmt.Sprintf("web-%02d", i), "a", labels("tier", "web"), requests("cpu", "10m"), requests("memory", "10Mi")))
	}
	w.pdbs = []policyv1.PodDisruptionBudget{aPDB("web", 25, 25, 25, func(b *policyv1.PodDisruptionBudget) {
		b.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "web"}}
	})}
	result := Assess(context.Background(), w.facts(t), Options{CollectedAt: now})
	check(t, result.Report)
	b := result.Report.blocker(t, CodePDBNeverAllows)
	assert.Equal(t, 25, b.WorkloadCount)
	assert.Len(t, b.Workloads, MaxListed)
	assert.Len(t, result.Workloads[b.ID], 25)
	pool := result.Report.blocker(t, CodeOnlyEmptyNodes)
	assert.Zero(t, pool.WorkloadCount)
	assert.Empty(t, pool.Workloads)
}

const uid = "-12c0a1b2-aaaa-bbbb-cccc-0123456789ab"

func TestNodeGroups(t *testing.T) {
	eks := func(name string) func(*corev1.Node) { return nodeLabel("eks.amazonaws.com/nodegroup", name) }
	provider := func(id string) func(*corev1.Node) { return func(n *corev1.Node) { n.Spec.ProviderID = id } }
	for _, tt := range []struct {
		name   string
		nodes  []corev1.Node
		groups []string
		want   []Outcome
	}{
		{name: "EKS, one above the minimum", nodes: []corev1.Node{aNode("a", eks("web")), aNode("b", eks("web")), aNode("c", eks("web"))},
			groups: []string{aGroup("eks-web"+uid, 2, 3)}, want: []Outcome{OutcomeGoesAnyway, OutcomePoolMinimum, OutcomePoolMinimum}},
		{name: "EKS, a group whose name begins the same", nodes: []corev1.Node{aNode("a", eks("web")), aNode("b", eks("web-large"))},
			groups: []string{aGroup("eks-web-large"+uid, 0, 1)}, want: []Outcome{OutcomeNotManaged, OutcomeGoesAnyway}},
		{name: "GKE", nodes: []corev1.Node{aNode("gke-prod-default-pool-1a2b3c4d-x7k2", provider("gce://p/z/a")), aNode("gke-prod-other-5e6f7a8b-0abc", provider("gce://p/z/b"))},
			groups: []string{aGroup("https://www.googleapis.com/compute/v1/projects/p/zones/z/instanceGroups/gke-prod-default-pool-1a2b3c4d-grp", 1, 1)},
			want:   []Outcome{OutcomePoolMinimum, OutcomeNotManaged}},
		{name: "AKS", nodes: []corev1.Node{
			aNode("aks-pool1-12345678-vmss00000a", provider("azure:///x"), nodeLabel("kubernetes.azure.com/agentpool", "pool1")),
			aNode("aks-system-12345678-vmss000001", provider("azure:///x"), nodeLabel("kubernetes.azure.com/agentpool", "system"))},
			groups: []string{aGroup("aks-pool1-12345678-vmss", 0, 1)}, want: []Outcome{OutcomeGoesAnyway, OutcomeNotManaged}},
		{name: "names that say nothing", nodes: []corev1.Node{aNode("a"), aNode("b")}, groups: []string{aGroup("my-asg", 1, 2)},
			want: []Outcome{OutcomeNotSure, OutcomeNoRoom}},
		{name: "no groups in the status", nodes: []corev1.Node{aNode("a"), aNode("b")}, want: []Outcome{OutcomeNotSure, OutcomeNoRoom}},
		{name: "a node outside of all groups", nodes: []corev1.Node{aNode("a", eks("web")), aNode("self")},
			groups: []string{aGroup("eks-web"+uid, 0, 1)}, want: []Outcome{OutcomeGoesAnyway, OutcomeNotManaged}},
		{name: "a group we can't match", nodes: []corev1.Node{aNode("a", eks("web")), aNode("self")},
			groups: []string{aGroup("eks-web"+uid, 1, 1), aGroup("my-asg", 0, 1)}, want: []Outcome{OutcomePoolMinimum, OutcomeNotSure}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := caWorld()
			w.nodes, w.status = tt.nodes, caStatus(tt.groups...)
			for _, n := range tt.nodes {
				w.pods = append(w.pods, aPod("p-"+n.Name, n.Name))
			}
			r := w.assess(t)
			for i, n := range tt.nodes {
				got := r.node(t, n.Name)
				assert.Equal(t, tt.want[i], got.Outcome, "%s: %s", n.Name, got.Message)
				assert.Equal(t, got.Outcome == OutcomeNotSure, strings.Contains(got.Message, "the minimum size of its node group isn't known"), got.Message)
			}
		})
	}
}

// A node whose group isn't known has no amount, whatever holds it.
func TestGroupUnknown(t *testing.T) {
	// The budget holds a, whose group is known, and c and d.
	w := caWorld(aPod("web-a", "a", app("web")), aPod("web-c", "c", app("web")), aPod("web-d", "d", app("web")), aPod("bare", "e", bare), aPod("stays", "b", requests("cpu", "9")))
	allocatable("cpu", "16")(&w.nodes[1])
	w.nodes = append(w.nodes, aNode("c"), aNode("d"), aNode("e"))
	w.status = caStatus(aGroup("eks-web"+uid, 0, 5), aGroup("my-asg", 0, 5))
	w.pdbs = []policyv1.PodDisruptionBudget{aPDB("web", 3, 3, 3)}
	r := w.assess(t)
	assert.Equal(t, OutcomeRemovable, r.node(t, "a").Outcome)
	for _, name := range []string{"c", "d", "e"} {
		n := r.node(t, name)
		assert.Equal(t, OutcomeNotSure, n.Outcome, n.Message)
		assert.Zero(t, n.SavingPerMonth)
		assert.NotNil(t, n.Price)
	}
	assert.Equal(t, 1, r.Totals.Removable.Nodes)
	budget := r.blocker(t, CodePDBNeverAllows)
	assert.Equal(t, 1, budget.Alone.Nodes)
	assert.InDelta(t, month, budget.Alone.PerMonth, 1e-6)
	assert.Contains(t, budget.Message, "2 nodes that it holds have no amount, because the minimum size of their node groups isn't known.")
	alone := r.blocker(t, CodePodWithoutController)
	assert.Equal(t, ReasonNotSure, alone.Reason)
	assert.Zero(t, alone.Alone.Nodes+alone.Together.Nodes)
	assert.Contains(t, alone.Message, "1 node that it holds has no amount, because the minimum size of its node group isn't known.")

	// With room for only one of them, the one with an amount gets it.
	w = caWorld(aPod("one", "a", bare, requests("cpu", "1400m")), aPod("two", "0", bare, requests("cpu", "1400m")), aPod("stays", "b", requests("cpu", "2100m")))
	w.nodes = append(w.nodes, aNode("0"))
	w.status = caStatus(aGroup("eks-web"+uid, 0, 5), aGroup("my-asg", 0, 5))
	r = w.assess(t)
	assert.Equal(t, OutcomeRemovable, r.node(t, "a").Outcome, r.node(t, "a").Message)
	assert.NotEqual(t, OutcomeNotSure, r.node(t, "0").Outcome, r.node(t, "0").Message)
}

// The minimum counts over all steps: what goes by itself uses it up.
func TestPoolMinimumAcrossSteps(t *testing.T) {
	w := caWorld(aPod("one", "a"), aPod("two", "c", bare))
	eks := nodeLabel("eks.amazonaws.com/nodegroup", "web")
	eks(&w.nodes[0])
	w.nodes = append(w.nodes, aNode("c", eks))
	w.status = caStatus(aGroup("eks-web"+uid, 1, 2), aGroup("other", 1, 1))
	r := w.assess(t)
	assert.Equal(t, OutcomeGoesAnyway, r.node(t, "a").Outcome)
	assert.Equal(t, OutcomePoolMinimum, r.node(t, "c").Outcome)
	assert.Equal(t, "Its node group eks-web"+uid+" can't get smaller than 1 node.", r.node(t, "c").Message)
	assert.Equal(t, ReasonPoolMinimum, r.blocker(t, CodePodWithoutController).Reason)
}

// A node that takes the pods of another can get too busy to go itself.
func TestBusyAfterMoves(t *testing.T) {
	w := caWorld(aPod("one", "a", requests("cpu", "1900m")), aPod("two", "b", requests("cpu", "1500m")))
	w.nodes[1].Annotations = nil
	r := w.assess(t)
	assert.Equal(t, OutcomeGoesAnyway, r.node(t, "a").Outcome)
	assert.Equal(t, OutcomeTooBusy, r.node(t, "b").Outcome)
}

func TestTwoAutoscalers(t *testing.T) {
	w := karpenterWorld(aPod("one", "a", volume("x", emptyDir)), aPod("two", "c", volume("x", emptyDir)))
	inPool(&w.nodes[1])
	w.nodes = append(w.nodes, aNode("c"))
	w.deployments = append(w.deployments, caDeployment("1.35.0"))
	r := w.assess(t)
	assert.Equal(t, OutcomeGoesAnyway, r.node(t, "a").Outcome)
	assert.Equal(t, []string{"localStorage blocks"}, r.node(t, "c").codes())
	assert.Equal(t, []AutoscalerInfo{{Name: Karpenter, Version: "1.16.0", Nodes: 2}, {Name: ClusterAutoscaler, Version: "1.35.0", Nodes: 1}}, r.Autoscalers)
}

func TestNodePrices(t *testing.T) {
	list := Prices{Source: PriceList}
	spot := nodeLabel("karpenter.sh/capacity-type", "spot")
	gpus := func(n *corev1.Node) {
		nodeLabel("nvidia.com/gpu.product", "NVIDIA-L4")(n)
		allocatable("nvidia.com/gpu", "2")(n)
	}
	withGPUs := unitPrices()
	withGPUs.GPUs = pricing.GPUPrices{"l4": 0.5}
	for _, tt := range []struct {
		name   string
		node   corev1.Node
		prices Prices
		want   float64
		basis  PriceBasis
		reason NoPriceReason
	}{
		{name: "own prices", node: aNode("a"), prices: unitPrices(), want: month, basis: BasisUnits},
		{name: "own prices and spot", node: aNode("a", spot), prices: unitPrices(), want: month, basis: BasisUnits},
		{name: "own prices without one for the GPUs", node: aNode("a", gpus), prices: unitPrices(), reason: NoPriceUnknown},
		{name: "own prices with GPUs", node: aNode("a", gpus), prices: withGPUs, want: month + 730, basis: BasisUnits},
		{name: "own prices of only CPUs", node: aNode("a"), prices: Prices{Source: PriceOwn, Units: pricing.Prices{CPUPricePerCoreHour: ptr(1.)}}, reason: NoPriceUnknown},
		{name: "list price of spot", node: aNode("a", spot), prices: list, reason: NoPriceSpot},
		{name: "list price of a machine type", node: aNode("a"), prices: list, want: 0.2016 * 730, basis: BasisMachineType},
		{name: "a machine type without a price", node: aNode("a", nodeLabel(corev1.LabelInstanceTypeStable, "x99.large")), prices: list, basis: BasisEstimated},
		{name: "a GPU machine type without a price", node: aNode("a", gpus, nodeLabel(corev1.LabelInstanceTypeStable, "x99.large")), prices: list, reason: NoPriceUnknown},
		{name: "an unknown region", node: aNode("a", nodeLabel(corev1.LabelTopologyRegion, "moon-1")), prices: list, reason: NoPriceUnknown},
		{name: "another provider", node: aNode("a", func(n *corev1.Node) { n.Spec.ProviderID = "metal://a" }), prices: list, reason: NoPriceUnknown},
		{name: "Fargate", node: aNode("a", nodeLabel("eks.amazonaws.com/compute-type", "fargate")), prices: unitPrices(), reason: NoPricePerPod},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := &world{nodes: []corev1.Node{tt.node}, deployments: []appsv1.Deployment{karpenterDeployment("1.16.0")}, opts: Options{Prices: tt.prices}}
			r := w.assess(t)
			n := r.node(t, "a")
			assert.Equal(t, tt.reason, n.NoPrice)
			if tt.reason != "" {
				assert.Nil(t, n.Price)
				return
			}
			require.NotNil(t, n.Price)
			assert.Equal(t, tt.basis, n.Price.Basis)
			if tt.want > 0 {
				assert.InDelta(t, tt.want, n.Price.PerMonth, 1e-6)
			}
			assert.Equal(t, tt.prices.Source, r.Pricing.Source)
			if tt.prices.Source == PriceList {
				assert.Equal(t, "USD", r.Pricing.Currency)
				assert.NotEmpty(t, r.Pricing.AsOf)
			}
		})
	}
}

// A spot node can go, but has no amount.
func TestSpotIsRemovableWithoutAmount(t *testing.T) {
	w := karpenterWorld(aPod("web", "a", held))
	nodeLabel("karpenter.sh/capacity-type", "spot")(&w.nodes[0])
	w.opts.Prices = Prices{Source: PriceList}
	r := w.assess(t)
	assert.Equal(t, Saving{Nodes: 1, WithoutPrice: 1}, r.Totals.Removable)
	assert.Equal(t, ReasonNoPrice, r.blocker(t, CodeDoNotDisrupt).Reason)
}
