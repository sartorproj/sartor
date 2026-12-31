# GPUs

[`sartor scan`](scan.md) and the [discovery report](api-reference.md#discovery-report) tell how NVIDIA GPUs are used, what to change, and what that saves. Sartor only reports this: it never changes a GPU request, a node or a node pool.

GPUs are found in the metrics, and nothing has to be turned on. Without GPUs in the metrics, the report has no GPU part and looking for them costs one query.

## What it needs

- The [DCGM exporter](https://github.com/NVIDIA/dcgm-exporter) with Kubernetes support, for the use of the GPUs.
- [kube-state-metrics](https://github.com/kubernetes/kube-state-metrics), for the requests of pods and for nodes. Without it there are no savings, only efficiency gains.
- 7 days of metrics.

The metrics and labels are listed in [GPU metrics](configuration.md#gpu-metrics). They are read from Prometheus, VictoriaMetrics, Thanos Query or ClickHouse.

AMD and Intel GPUs and GPUs from resource claims (DRA) are not supported. The labels of the exporters that cloud providers manage have not been tested.

## Report

From a synthetic cluster:

```text
GPUs

Savings          $38,714 per month once 1 node is removed and 1 node is replaced by a smaller type
Efficiency gain  2,920 GPU hours a month become free on nodes that stay. This doesn't lower the bill.
Low confidence   1,460 GPU hours a month more, not counted above

The amounts are list or configured prices of whole nodes, with their CPU and memory, so don't add them to the net savings above. Before you remove a node, check the minimum size of its pool, PodDisruptionBudgets, local storage, node selectors and volume zones: Sartor can't see them.

GPU workloads

WORKLOAD                 PODS  GPUS PER POD  GPU         BUSY     RECOMMENDATION        CONFIDENCE  SAVED PER MONTH  FREED GPU HOURS
ml/Deployment/notebook   1     8             A100 80 GB  0%       idle, remove the GPU  high        $20,036          -
ml/Deployment/server     1     1             A100 80 GB  30%      smaller GPU, L40S     medium      $18,678          -
ml/Deployment/training   1     8             A100 80 GB  70%      4 per pod             medium      -                2,920
ml/Deployment/new-model  1     2             A100 80 GB  unknown  not measured          -           -                -

GPU workloads with low confidence, not in the savings

WORKLOAD                    PODS  GPUS PER POD  GPU         BUSY          RECOMMENDATION        CONFIDENCE  SAVED PER MONTH  FREED GPU HOURS
ml/Deployment/batch-server  1     2             A100 80 GB  less than 1%  idle, remove the GPU  low         -                1,460

GPU nodes whose workloads need less

NODE   POOL    GPUS            MACHINE        RESULT                     SAVED PER MONTH
gpu-1  gpu     8 x A100 80 GB  p4de.24xlarge  freed                      $20,036
gpu-2  shared  8 x A100 80 GB  p4de.24xlarge  replace by 1 x g6e.xlarge  $18,678
gpu-3  shared  8 x A100 80 GB  p4de.24xlarge  stays                      -
```

### Savings and efficiency gains

A GPU that becomes free only lowers the bill when its node goes away. So there are two figures, which are never added up:

- **Savings** are money. They only count nodes that can be removed because no pod needs their GPUs any more, or that can be replaced by cheaper machines because what stays on them needs less. The amount is the price of the whole node, or the difference to the machines that replace it.
- **Efficiency gain** is GPU time that becomes free on nodes that stay, in GPU hours per month. It makes room for other work, but doesn't lower the bill. Jobs that finish only count here.

The amounts include the CPU and memory of the nodes, so don't add them to the CPU and memory savings of the same report.

Sartor assumes that all recommendations with a medium or high confidence are applied. A node can need the changes of several workloads; the notes then name the others. A node only counts as free when its pods without GPUs have room elsewhere, and when no pod waits for a GPU, no job used it in the window and every pod on it has a controller. A node that stays although its workloads need less has the reason in the notes. A node is only replaced when that costs at least 20% less.

> [!IMPORTANT]
> Before you remove a node, check the minimum size of its node pool, PodDisruptionBudgets, local storage, node selectors and affinity, and the zones of volumes. This report can't see them. [Nodes that can't be removed](consolidation.md) can, for clusters where that is turned on.

### Recommendations

The first one that applies is recommended. The others are listed as alternatives, without an amount.

| Recommendation | When | Highest confidence |
|----------------|------|--------------------|
| Idle: remove the GPU | Busy at most 1% of the time | High |
| Mostly idle | Busy at most 10% of the time. Never counts as savings, because the pods still need the GPU at times. | Medium |
| Fewer GPUs per pod | A pod never uses all of its GPUs at the same time | Medium |
| Smaller GPU | One GPU per pod, and the memory peak with 20% headroom and the P99 activity fit on a slower model that costs at least 20% less. Test it first. | Medium |
| MIG instance | The same for a part of the GPU, when that takes fewer GPUs. Test it first. | Medium |
| Time-slicing | Two to four pods fit on one GPU that has no MIG. GPU memory is not isolated: one pod that uses too much can make the others fail. | Low |
| Never ran | No pod ran in the window, and one has waited for a GPU for over an hour | |

"Busy" is the share of the time in which the GPU was at least 5% active, not how much of it was used. A GPU that is kept ready on purpose looks the same as one that is not needed.

A workload is **not measured** when it ran for less than 7 days or 24 hours per GPU, when more than 10% of its time has no GPU metrics, or when it shares GPUs. A job needs 3 finished runs instead of 7 days.

### Confidence

The confidence tells how far the metrics can be trusted, as for [CPU and memory](configuration.md#confidence). The use is compared with that of the last 30 days, so a quiet week lowers it. Recommendations with a low confidence are in a table of their own and not in the totals. The nodes in the report don't take them into account either.

## Prices

- `sartor scan` uses the [built-in list prices](api-reference.md#gpu-machines) for the machine type and region of each node.
- Discovery does the same when the Atelier has `spec.pricing`. Without it there are only GPU hours. Your own prices per GPU model go in [`spec.pricing.gpus`](configuration.md#pricingconfig).
- A node without a price has no amount, and a warning names it. Sartor never uses the price of another region.
- List prices don't include discounts, spot or reserved capacity.

### Machine types

The machine type of a node comes from the first of these that has it. `clusters[].machines` in JSON tells which it was:

1. `labels`: the node labels in kube-state-metrics, which has none by default. Allow them in the values of its Helm chart (below `kube-state-metrics:` for kube-prometheus-stack):

   ```yaml
   metricLabelsAllowlist:
     - nodes=[node.kubernetes.io/instance-type,topology.kubernetes.io/region,nvidia.com/gpu.*,nvidia.com/mig.strategy,eks.amazonaws.com/nodegroup,karpenter.sh/nodepool,cloud.google.com/gke-nodepool,kubernetes.azure.com/agentpool]
   ```

2. `api`: the Kubernetes API, only for the cluster that Sartor runs in or that the kubeconfig is for. `sartor scan` does this by itself. The server needs `--auto-discover-read-nodes` and permission to `list` `nodes`.
3. `estimated`: the machine with the same GPUs whose CPUs and memory are closest. The report marks it as estimated.

Otherwise it is `unknown`, and the node has no price.

## Several clusters

When the metrics hold several clusters, GPUs are reported for all of them, while CPU and memory are only those of one cluster. Every metric needs a label with the cluster:

- For `sartor scan`, set `--cluster-label` to its name and `--cluster` to the value for the cluster of the kubeconfig.
- For Discovery, set [`prometheus.clusterLabel`](configuration.md#gpu-metrics) or `metricsSource.clickhouse.clusterAttribute` in the Atelier and `--auto-discover-cluster` on the server.

Without the label, Sartor notices that nodes of several clusters are mixed and shows no savings. A cluster that can't be read has a warning, and the others are still reported.

> [!NOTE]
> Everyone who can read the discovery report sees the GPU models, node names, node pools and workload names of every cluster in the metrics. `--namespace` and `--auto-discover-namespaces` limit the workloads, in every cluster.

## JSON

`gpu` is absent when there is nothing to report.

| Field | Description |
|-------|-------------|
| `clusters[]` | The clusters with GPUs: `name` (empty without a cluster label), `machines` and `warnings` |
| `warnings[]` | What affects all clusters. Every warning has a `code` and a `message`. |
| `savings.amounts[]` | `perMonth` for each `currency`, and `lowConfidencePerMonth`, which is not part of it. Empty when there is no amount. `currency` is empty for your own prices. |
| `savings.nodesFreed`, `savings.nodesSmaller` | The nodes that can be removed, also those without a price, and those that can be replaced |
| `efficiency` | `gpuHoursPerMonth`, the same as an average number of `gpus`, and `lowConfidenceGPUHoursPerMonth`, which is not part of it |
| `nodes[]` | The nodes on which the listed workloads have GPUs. `outcome` is `freed`, `smaller` or `stays`. |
| `nodes[].machine`, `priceBasis` | The machine type, and where the price is from: `own`, `machineType` or `estimated`. With `estimated`, the machine type is an estimate too. |
| `nodes[].target`, `targetCount` | The machines that replace the node; absent for other outcomes |
| `nodes[].perMonth`, `currency` | How much less the node costs; absent without an amount |
| `nodes[].blockedBy[]` | Why the node stays although its workloads need less, each with a `code` and a `message` |
| `workloads[].gpusPerPod`, `pods`, `pendingPods`, `models` | What it has now; `gpusPerPod` is 0 when it is unknown |
| `workloads[].usage` | The measured use; absent without GPU metrics |
| `workloads[].recommendation` | `kind` is `idle`, `mostlyIdle`, `fewerGPUs`, `smallerGPU`, `mig`, `timeSlicing`, `neverRan`, `notMeasured` or `fits`. `message` says it in words, `notes` warn about it, `alternatives` can be done instead. |
| `workloads[].perMonth`, `nodes`, `together` | The workload's part of the savings, the nodes it comes from, and the workloads that have to change too. For a low confidence it is not in the totals. |
| `workloads[].gpuHoursPerMonth` | The workload's part of the efficiency gain, with the same exception |
