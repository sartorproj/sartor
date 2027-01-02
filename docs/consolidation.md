# Nodes that can't be removed

Lower requests only lower the bill when nodes go away. Karpenter and the Cluster Autoscaler remove a node when its pods fit elsewhere, unless something keeps it: a PodDisruptionBudget, an annotation, local storage or a setting. Sartor finds out what that is, how to fix it, and what the nodes cost. It only reports this, unless you let it [empty nodes](#emptying-nodes) in a cluster.

It is off by default for clusters with an [agent](agent.md): start the agent with [`--collect-nodes`](agent.md#nodes-and-pods). The server needs `--enable-analysis`. [`sartor scan`](scan.md#nodes-that-cant-be-removed) has it without an agent.

| Where | What |
|-------|------|
| `GET /api/v2/consolidation` | The state of each cluster, and the totals |
| `GET /api/v2/consolidation/blockers` | What to fix, the largest saving first |
| `GET /api/v2/consolidation/nodes` | Each node, what holds it, and its price |
| [MCP](mcp.md) | The tool `get_consolidation_blockers` |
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

## Emptying nodes

Karpenter and the Cluster Autoscaler leave some nodes alone that they could remove, for example because their use is above a threshold or because of a cooldown. Sartor can empty such a node, so that its autoscaler removes it: it cordons the node, and asks Kubernetes to evict its pods, one after the other. It never deletes a pod or a node, and never forces an eviction that a PodDisruptionBudget refuses.

It is off by default, and needs two switches: the agent needs [`--drain-nodes`](agent.md#emptying-nodes) and its permissions, and an admin has to turn it on for the cluster, in the UI under *Nodes, Emptying* or with the API.

| `mode` | |
|--------|---|
| `off` | Nothing is planned. The default |
| `dryRun` | Sartor shows the exact plan: the node, its pods in the order in which they are evicted, where each one fits, and what data is lost. It changes nothing |
| `on` | The same plan waits for an [approval](policies.md#approvals) by somebody who can sign in. Only then is it executed |

```bash
curl -X PUT -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" https://sartor.example.com/api/v2/clusters/example-cluster/draining \
  -d '{"mode": "dryRun", "maxNodesPerDay": 3, "readyTimeoutSeconds": 300, "removalTimeoutSeconds": 1800, "allowSelfApproval": false}'
```

| Setting | Default | |
|---------|---------|---|
| `maxNodesPerDay` | `3` | How many nodes are emptied in 24 hours, `1` to `20`. It is always one after the other |
| `readyTimeoutSeconds` | `300` | How long a workload can need until it has as many ready pods as before, 1 minute to 1 hour |
| `removalTimeoutSeconds` | `1800` | How long the autoscaler can need until the empty node is gone, 5 minutes to 2 hours |
| `allowSelfApproval` | `false` | Whether somebody can approve a plan that they have asked for |

Saving the settings withdraws a plan that waits. With another mode than `on`, it also stops what runs.

| Operation | Role | |
|-----------|------|---|
| `GET /clusters/{cluster}/draining` | `viewer` | The settings, the plan or the progress, the last ones, and what keeps the nodes that were looked at |
| `PUT /clusters/{cluster}/draining` | `admin` | Saves the settings |
| `POST /clusters/{cluster}/drains` | `operator` | Asks for the plan of a node. Without it, Sartor looks for one itself, the most expensive first |
| `POST …/drains/{drain}/approve`, `…/reject` | `approver` | Decides about a plan. The approval has the `digest` of the plan, and only counts for exactly these pods |
| `POST …/drains/{drain}/stop` | `operator` or `approver` | Stops it, and uncordons the node |
| `POST /clusters/{cluster}/blocker-fixes` | `operator` | Opens a [pull request](#fixes-in-git) |

### What happens to a node

1. **The plan** is made from what the agent reads at that moment, and made again every 10 minutes while it waits. When it gets another one, it needs a new approval.
2. **Before it begins,** the agent makes the plan once more. It only goes on when the node and its pods are exactly the approved ones and nothing keeps the node. Then it cordons the node, if that hasn't changed since either.
3. **Before each pod,** it does the same again, with the pods that are left. It evicts the pod, and waits until it is gone and its workload has as many ready pods as before. It also waits like that for a pod that somebody else has deleted.
4. **The autoscaler** removes the empty node by its own rules. Sartor only waits for it. Neither Karpenter nor the Cluster Autoscaler has an annotation that asks for the removal of a node, so Sartor sets none. It respects those that forbid it.

A budget that allows no eviction at the moment is waited for, as long as `readyTimeoutSeconds`.

**If the agent also [changes running pods](policies.md#changes-without-git),** it leaves those on the node as they are until the node is gone or uncordoned. Until then it also gives no other **running** pod a higher request, because the evicted pods need the room. **New pods** of a change that is already active still get what that change gives new pods, because the plan has made room for them. Changes wait and say so, and no change fails because of the wait. Time spent waiting for a drain doesn't count towards the hour of the trial. One thing doesn't wait: when a change is undone, pods on other nodes get back what they had. A pod that was changed before can ask for less than its replacement will, or a change can still be under way, so the plan makes room for the largest of them.

### What rolling back does

**Evicted pods can't be put back.** To roll back means exactly this: Sartor evicts no more pods, and uncordons the node. Pods that were evicted stay where they run now, and the others stay on the node. Data in an `emptyDir` of an evicted pod is gone.

When it ends while a workload has fewer ready pods than before, no other node is emptied until the workload has them again, for at most a day.

It rolls back by itself when:

| `reason` | |
|----------|---|
| `changed` | The node or its pods aren't those of the plan any more, for example because a new pod came |
| `blocked` | Something keeps the node now, such as a changed budget or an annotation |
| `notReady` | An evicted pod didn't stop, or its workload doesn't have enough ready pods in time. **No other node of the cluster is emptied** until somebody has saved the settings again. That also counts when the autoscaler has removed the node in the meantime: then the `result` is `removed` |
| `notRemoved` | The node was empty, and nothing removed it in time |
| `stopped` | Somebody stopped it, or the [changes of the agent](policies.md#changes-without-git) were paused or stopped in the cluster or in a namespace of the plan |
| `disconnected` | The agent had no server for 2 minutes, so nobody could have stopped it. An empty node isn't uncordoned for that: it still waits for its autoscaler |
| `restarted` | The agent was started again meanwhile |
| `failed` | The cluster couldn't be read or changed, and `message` says why |

A node that wasn't removed isn't proposed again for a day, and one that somebody decided against for a week.

### When something breaks

What the agent does is stored in the Lease `sartor-consolidation` in `kube-system` before it does it. So an agent that starts again, or another one, finds a node that is still cordoned and uncordons it. The Lease is also the lock: with several servers or agents for one cluster, only one of them empties a node, and the limit for 24 hours counts for all together.

**A cordon of somebody else stays.** The agent only uncordons a node that has its label `sartor.sartorproj.io/drain`, and only while Kubernetes says that the cordon is from Sartor. Then these have an effect while a node is emptied:

- `kubectl uncordon` stops it.
- `kubectl cordon` changes nothing on a node that is cordoned already, so nothing shows that somebody wanted it. To keep a node cordoned, uncordon it and cordon it again, or remove the label. Then it is yours, and the result is `left`.

**When the agent never comes back,** nothing in the cluster can uncordon the node. The UI then shows the command: `kubectl uncordon <node>`. Turn the mode off and wait for its end before you uninstall the agent or remove its permissions.

### What keeps a node from being emptied

Sartor is stricter here than the autoscalers, and all rules count for both of them. **What can't be read or isn't known keeps the node.** Besides the [blockers above](#what-keeps-a-node), these are:

| `code` | |
|--------|---|
| `notReadable` | Something that matters couldn't be read |
| `notManaged` | No autoscaler would remove the node, or the Cluster Autoscaler doesn't seem to run |
| `nodeState` | Somebody has cordoned the node, it isn't ready, or it is being removed |
| `otherNode` | Another node is cordoned, isn't ready, or is being removed |
| `poolMinimum` | It is the last node of its pool or group, the group is at its minimum, or the minimum isn't known |
| `tooBusy` | The pods of DaemonSets alone are above the threshold of the Cluster Autoscaler |
| `nothingToMove` | The node is empty already |
| `podWithoutController` | Nothing would create the pod again |
| `job` | The work of a Job would be lost |
| `localStorage` | An `emptyDir` that isn't in memory, or a `hostPath`. The annotation `cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes` allows it by the name of the volume. The plan always says which data is lost, also of volumes in memory and of every `hostPath` |
| `localVolume` | A PersistentVolume that is on the node |
| `gpu` | The pod uses a GPU |
| `podNotReady`, `podLeaving` | A pod isn't ready or is stopping, or a workload still has fewer ready pods than before the last node was emptied |
| `toleratesCordon` | The pod could come back to the cordoned node |
| `agent` | The agent itself runs there |
| `noRoom`, `notSure` | A pod fits on no other node, or that can't be told |

`cluster-autoscaler.kubernetes.io/safe-to-evict: "true"` on the pods turns off the rules for local storage, GPUs, custom controllers and system pods. Pods of DaemonSets and static pods aren't evicted: they go with the node.

There are no maintenance windows: a plan is executed soon after its approval. So approve it at a time that suits you. An approval counts for a limited time.

## Fixes in Git

Some blockers can go with a change of a manifest. Where Sartor can [write to Git](agent.md#pull-requests), *Fix in Git* opens a pull request for it, and nothing changes in the cluster until you merge it:

| Blocker | Change |
|---------|--------|
| `pdbNeverAllows` | `maxUnavailable: 1` in the PodDisruptionBudget instead of what is there, for pods of a Deployment, StatefulSet or ReplicaSet |
| `doNotDisrupt`, `notSafeToEvict` | Removes the annotation from the pods |
| `localStorage` | Adds the names of the volumes to `safe-to-evict-local-volumes` |
| `customController`, `gpu` | Sets `safe-to-evict: "true"` |

A budget is often in another file than its workload. If Sartor doesn't find it, name the `file` in the same repository. When that isn't in the directory of the workload's file or below it, the manifest has to have its `metadata.namespace`, so that Sartor never changes one of another namespace. These pull requests are in the [audit events](webhooks.md#audit-events), but not under *Changes*. They need no approval in Sartor, because you review them in Git.
