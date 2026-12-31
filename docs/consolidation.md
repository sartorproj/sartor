# Nodes that can't be removed

Lower requests only lower the bill when nodes go away. Karpenter and the Cluster Autoscaler remove a node when its pods fit elsewhere, unless something keeps it: a PodDisruptionBudget, an annotation, local storage or a setting. Sartor finds out what that is, how to fix it, and what the nodes cost. It only reports this and never changes anything in a cluster.

It is off by default for clusters with an [agent](agent.md): start the agent with [`--collect-nodes`](agent.md#nodes-and-pods). The server needs `--enable-analysis`. [`sartor scan`](scan.md#nodes-that-cant-be-removed) has it without an agent.

| Where | What |
|-------|------|
| `GET /api/v2/consolidation` | The state of each cluster, and the totals |
| `GET /api/v2/consolidation/blockers` | What to fix, the largest saving first |
| `GET /api/v2/consolidation/nodes` | Each node, what holds it, and its price |
| [MCP](../README.md#connecting-an-mcp-client) | The tool `get_consolidation_blockers` |
| `sartor scan` | A part of the report |

An empty list of blockers is only good news when the `state` of the cluster is `ready`. Otherwise `message` says what to do.

## Amounts

An amount is the price of whole nodes. A blocker only has one when all of this is true:

- It has lasted for a day, and so has the node. The server counts from when it first saw the blocker. A scan, which sees the cluster once, goes by the age of the pods, budgets and nodes, and can't tell how old a setting is.
- The node could really go without it: nothing else holds the node, and all its pods fit on the other nodes. The free room of the other nodes is only used once.
- The autoscaler would remove it. The Cluster Autoscaler leaves nodes alone whose pods request more than its threshold, and doesn't make a node group smaller than its minimum. When that minimum isn't known, there is no amount, see [below](#which-autoscaler-removes-a-node).

Otherwise `reason` says why there is none. `alone` is what fixing only this blocker brings, and `together` what fixing all blockers of its nodes brings. Several blockers can hold the same node, so never add them up: `totals.removable` counts each node once.

Don't add the amounts to the savings for CPU, memory or [GPUs](gpu.md) either. They can be about the same nodes.

Sartor doesn't work out whether Karpenter could replace a node by a cheaper one. It only counts nodes that go without a replacement.

## What keeps a node

| `code` | Karpenter | Cluster Autoscaler |
|--------|-----------|--------------------|
| `pdbNeverAllows` | A PodDisruptionBudget needs all of its pods | The same |
| `pdbNotNow` | It allows nothing at the moment. Temporary | The same |
| `pdbSyncFailed` | Kubernetes can't work out what it allows | The same |
| `severalPDBs` | A pod is in more than one budget, so Kubernetes can't evict it | The same |
| `doNotDisrupt` | `karpenter.sh/do-not-disrupt: "true"` on pods. With a duration it is temporary | Ignored |
| `notSafeToEvict` | Ignored | `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` on pods |
| `localStorage` | Ignored | An `emptyDir` that isn't in memory, or a `hostPath` |
| `podWithoutController` | Ignored: Karpenter deletes the pod, and nothing creates it again | Nothing would create the pod again |
| `customController` | Ignored | The pods belong directly to an operator |
| `systemPod` | Ignored | A pod in `kube-system` without a PodDisruptionBudget. From version 1.33 only in the first hour |
| `nodeAnnotation` | `karpenter.sh/do-not-disrupt: "true"` on the node | `cluster-autoscaler.kubernetes.io/scale-down-disabled: "true"` on the node |
| `consolidationOff` | `consolidateAfter: Never` | `--scale-down-enabled=false` |
| `onlyEmptyNodes` | `consolidationPolicy: WhenEmpty` | |
| `budgetZero` | A disruption budget of the NodePool that allows no node | |
| `staticPool` | The NodePool has `spec.replicas` | |
| `pinnedToNode` | A node selector or affinity only fits this node | The same |
| `volumeOnNode` | A volume can only be mounted on this node | The same |
| `outdatedAnnotation` | `karpenter.sh/do-not-evict` has no effect since version 1.0. Only a hint | |

Some blockers are there on purpose. `fix.warning` says what can go wrong when it is removed.

`effect` is `mayBlock` when it depends on a setting that can't be read, because the cloud provider runs the autoscaler or a flag comes from a variable. Such nodes have no amount. The documented defaults of the provider count for a managed autoscaler.

## Which autoscaler removes a node

A node with the label `karpenter.sh/nodepool` belongs to Karpenter. For all others, Sartor looks for the Cluster Autoscaler and its node groups, which it reads from its status ConfigMap. The groups are matched by how the providers name them:

| Provider | A node belongs to the group |
|----------|-----------------------------|
| EKS | `eks-<label eks.amazonaws.com/nodegroup>-<UUID>` |
| GKE | `<name of the node without its last part>-grp` |
| AKS | `<name of the node without its last 6 characters>`, in upper or lower case |

A node whose group isn't found that way, such as one of a self-managed Auto Scaling group, still counts as managed by the Cluster Autoscaler, but the minimum size of its group isn't known then. The group may not be able to get smaller, so when nothing else keeps such a node, its outcome is `notSure` and it has no amount. It counts as not managed when other nodes of the same kind have a group and this one doesn't, or when all groups belong to other nodes.

## Whether pods fit elsewhere

Sartor checks this like the Kubernetes scheduler: requests, node selectors, affinity, taints, spread constraints, host ports, and where volumes can be mounted and how many. Pods that wait for a node come first. It gives up on a node, with the outcome `notSure`, for pods with another scheduler, claims to devices (DRA), a disk without a PersistentVolumeClaim, an affinity that selects namespaces by labels, or volumes that couldn't be read or don't exist yet.

The autoscalers simulate this again, with what they know at that time, so a node can stay although its blockers are gone.

## Prices

The first of these that is there counts for a cluster. When the prices in the Atelier change, the server works out the amounts of all clusters again, also of those whose agent isn't connected.

1. Your own prices for CPU and memory in the Atelier ([`spec.pricing`](configuration.md#pricingconfig)). Nodes with GPUs also need your price of the GPU.
2. The prices of [OpenCost](configuration.md#pricingconfig), if the Atelier uses them. Nodes with GPUs need your price of the GPU here too.
3. The built-in [list price of the machine type](api-reference.md#node-machines) in its region. When the machine type isn't in the table, the price is estimated from the CPU and memory prices of the region, and `basis` is `estimated`.

Spot nodes have no amount with list prices, because their price changes all the time. They are still counted, as `withoutPrice`. Nodes for which the provider bills the pods have none either. `sartor scan` always uses list prices.
