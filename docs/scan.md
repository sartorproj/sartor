# Scan a Cluster

`sartor scan` reports what right-sizing the workloads of a cluster would save. It runs on your machine with your kubeconfig, needs nothing installed in the cluster and changes nothing: it only sends `GET` requests.

```bash
sartor scan
```

It analyzes every Deployment, StatefulSet and DaemonSet, every CronJob, Job and KEDA ScaledJob, and the resources of common operators ([target kinds](target-kinds.md)), the way the controller does, with the `Balanced` intent, the percentile strategy and the default policy.

## Install

To build it from source, run `make build-cli`, which writes `bin/sartor`. Releases after v0.3.0 will have a `sartor-cli_<OS>_<arch>` archive for Linux, macOS and Windows on the [releases page](https://github.com/sartorproj/sartor/releases).

## Usage data

The scan needs a Prometheus, VictoriaMetrics or Thanos Query with cAdvisor container metrics. Without `--metrics-url` it looks for one among the services of the cluster and reads it through the service proxy of the Kubernetes API, so no port-forward is needed. The services are recognized by the names and labels of the common Helm charts and operators; the first one that has container metrics is used, and the report names it.

```bash
# Another backend, or one outside the cluster
kubectl port-forward -n monitoring svc/prometheus 9090 &
sartor scan --metrics-url http://localhost:9090
```

`--metrics-url` may hold credentials (`https://user:password@...`), a path prefix and query parameters. They are not printed. Bearer tokens are not supported. If the server redirects to another host name, subdomain or port, use its final address: with credentials, such a redirect is not followed.

### Several clusters

Workloads are matched by namespace and name. When the backend holds several clusters, name the label that tells them apart and its value for this cluster, or workloads with the same name are mixed up:

```bash
sartor scan --cluster-label cluster --cluster example-cluster
```

CPU and memory are then those of this cluster, and [GPUs](gpu.md#several-clusters) those of all clusters. To leave out the GPUs of the others, use a label filter instead. VictoriaMetrics takes it in the URL: `--metrics-url 'http://localhost:8481/select/0/prometheus?extra_label=cluster=example-cluster'`.

[kube-state-metrics](https://github.com/kubernetes/kube-state-metrics) is optional. With it, pods are matched to workloads by their owner instead of their name, and OOM kills are known.

## Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--kubeconfig` | `$KUBECONFIG`, then `~/.kube/config` | Path to the kubeconfig file |
| `--context` | The current context | The kubeconfig context to use |
| `--namespace` | All | Comma-separated namespaces to scan |
| `--metrics-url` | A service in the cluster | URL of the Prometheus API to read usage from |
| `--window` | `7d` | The usage window to analyze |
| `--compare-30d` | `false` | Compare the usage with that of the last 30 days, see [Confidence](#confidence) |
| `--no-gpu` | `false` | Leave out the [GPUs](#gpus) |
| `--no-consolidation` | `false` | Leave out the [nodes that can't be removed](#nodes-that-cant-be-removed) |
| `--cluster-label`, `--cluster` | | The metrics label that holds the cluster, and its value for this one. See [Several clusters](#several-clusters) |
| `--pricing-provider`, `--pricing-region` | Read from the nodes | Price the savings with the built-in prices of this provider and region |
| `--output`, `-o` | `table` | `table`, `json` or `markdown` |
| `--target-kinds-config` | | File that turns off or adds [target kinds](target-kinds.md#configuration) |
| `--concurrency` | `10` | How many workloads to analyze at a time |
| `--timeout` | `1m` | Stop after this time and report what is finished |

The exit code is `0` with a report, also a partial one, `1` when the scan failed and `2` for wrong flags.

## Report

Shortened, from a synthetic cluster, with `--compare-30d`:

```text
Sartor scan of example-cluster, usage of the last 168h

Net savings        $13,891 per month ($16,089 saved, $2,198 more for under-provisioned containers)
CPU requests       1,203 -> 847 cores (-30%)
Memory requests    3,375 -> 2,192 GiB (-35%)
Low confidence     $1,246 per month more from 39 workloads, not counted above: Sartor does not lower their requests automatically
Workloads          500 of 500 analyzed
Under-provisioned  271, of which 27 were OOM-killed or throttled and never count as a saving
Metrics            service monitoring/prometheus-server:80
Prices             $0.03895 per core hour, $0.004373 per GiB hour, aws eu-west-1 list price as of 2026-12-28

About the prices: aws eu-west-1 is guessed from the provider ID and region; set --pricing-provider and --pricing-region to change it.

Savings are the price of the requested resources. The bill only drops when the freed capacity is removed from the cluster.

Under-provisioned workloads

WORKLOAD                        REPLICAS  CPU PER POD     MEMORY PER POD    STATUS             OOM / THROTTLING  CONFIDENCE  ADDED PER MONTH
team-07/Deployment/example-007  3         2000m -> 1042m  4096Mi -> 3072Mi  under-provisioned  9 OOM kills       high        $0
team-00/Deployment/example-000  3         500m -> 500m    512Mi -> 1024Mi   under-provisioned  throttled 40%     high        $4.79

...

Savings by workload

WORKLOAD                        REPLICAS  CPU PER POD     MEMORY PER POD    STATUS            OOM / THROTTLING  CONFIDENCE  SAVED PER MONTH
team-05/Deployment/example-265  3         2000m -> 393m   4096Mi -> 2048Mi  over-provisioned  none              high        $156
team-15/Deployment/example-415  3         2000m -> 398m   4096Mi -> 2048Mi  over-provisioned  none              high        $156

...

Low confidence, not in the net savings

WORKLOAD                        REPLICAS  CPU PER POD     MEMORY PER POD    STATUS            OOM / THROTTLING  CONFIDENCE  WOULD SAVE PER MONTH
team-03/Deployment/example-283  3         2000m -> 1025m  4096Mi -> 2048Mi  over-provisioned  none              low         $102
team-03/Deployment/example-403  3         2000m -> 1072m  4096Mi -> 2048Mi  over-provisioned  none              low         $98.32

...

Notes

team-00/Deployment/example-000:
  - Container app was throttled in 40% of its cpu periods in the last 7 days. Container app needs a memory request of 1Gi, it has 512Mi.
  - Container app: The container was throttled in 40% of its cpu periods: its measured cpu usage is capped by the cpu limit, so the P95 is a lower bound of what it needs.
  - Raise the CPU limit of container app from 1 to 1500m.

team-03/Deployment/example-283:
  - Confidence is low (45 of 100). Usage was lower than usual in the last 7 days: the P99 cpu usage of container app was 449m, but 1347m over the last 30 days, which is more than the recommendation covers.
```

- **Under-provisioned workloads** have too little. They are listed apart from the savings, with what their recommendation adds.
- A workload that was **OOM-killed or throttled** in the window is protected: it never counts as a saving. Only what it needs more is counted, so the total is not overstated. Its recommendation can still make another container of the pod smaller.
- **unknown** in the column "OOM / throttling" means that the metrics backend does not have those metrics. It does not mean that the workload is healthy. When the throttling of a container with a cpu limit is unknown, its recommendation may be too low, and the notes [say so](configuration.md#throttling-not-detected).
- Savings are net: what requests shrink minus what they grow, times the replicas. A container without a request has nothing to compare with and counts as neither.
- A lower request saves money only when it leads to fewer or smaller nodes. Take the amount as the value of the resources that become free.
- A workload that an operator generated is listed as the [resource](target-kinds.md) it was generated from, such as `RabbitmqCluster/queue`, with the component for kinds that run several. When the notes say that something else manages a workload, it has no definition, and a change to the workload can be reverted.
- The savings of a [CronJob or ScaledJob](target-kinds.md#jobs) count only the time its pods run: the column `REPLICAS` has the average number of running pods, and `podSecondsPerDay` in JSON the time. A Job of its own is analyzed, but saves nothing. The Jobs that something else created are left out.
- Workloads without usage data, those scaled to zero and suspended ones are listed as skipped and are not part of the totals.

`table` shows the 20 largest workloads of each section. `markdown` and `json` show all of them. In JSON, `partial` is `true` when workloads are missing because of the timeout or an error.

### Confidence

Every workload has a confidence of high, medium or low: how far the usage in the window can be trusted to represent it. The [score](configuration.md#confidence) is that of the controller, which does not lower requests automatically when the confidence is low. The scan therefore leaves those decreases out of the net savings and the totals, and shows them as "Low confidence" and in a section of their own with the reasons. What such a workload needs more still counts.

By default the score is based on the window only: how much of it has usage data, how recent the running version is, and which metrics are missing. With `--compare-30d` the usage is also compared with that of the last 30 days, as the controller does. This finds workloads that were unusually quiet in the window, such as during a holiday, so without it more workloads can count as savings than the controller would lower. The report says when nothing was compared. A scan with the comparison takes about 40% longer: raise `--timeout` for a large cluster.

### Prices

The savings are priced with the same [built-in table](api-reference.md#savings) as the API. By default the provider and region are those that most nodes name in `spec.providerID` and `topology.kubernetes.io/region`, and the report says that they are guessed. When the table has no price for them, the report says so and shows resources only: another region is never used instead. List prices don't include discounts, spot or reserved capacity.

### GPUs

When the metrics have NVIDIA GPUs, the report ends with a part about them: how busy they are, what to change, and what that saves. Its amounts are for whole nodes and not part of the savings above. See [GPUs](gpu.md).

### Nodes that can't be removed

The report also has what keeps Karpenter or the Cluster Autoscaler from removing nodes, how to fix it, and what those nodes cost. The scan reads all nodes and pods for it. From a synthetic cluster:

```text
Nodes that can't be removed

Savings      $294 per month once 2 nodes can be removed
Nodes        4, of which 2 are held
Autoscalers  Karpenter 1.14.0 (3 nodes)
Prices       list prices as of 2026-12-31

The amounts are list prices of whole nodes. They can be about the same resources as the savings above, so don't add them up. Each node counts once in the total, but in the row of every blocker that holds it.

What keeps them

OBJECT                 BLOCKER         AUTOSCALER  NODES  SAVED PER MONTH  WITH ALL FIXED  WHY NOT MORE
shop/Deployment/app-0  do-not-disrupt  Karpenter   1      $147             $147            -
shop/Deployment/app-1  do-not-disrupt  Karpenter   1      $147             $147            -

Notes about nodes

shop/Deployment/app-0:
  - Pods of Deployment shop/app-0 have the annotation karpenter.sh/do-not-disrupt: "true", so Karpenter doesn't remove their nodes.
  - Remove the annotation from the pods, or set it to how long they need after they start, such as 4h. The pods can be restarted on another node at any time.

shop/Deployment/app-1:
  - Pods of Deployment shop/app-1 have the annotation karpenter.sh/do-not-disrupt: "true", so Karpenter doesn't remove their nodes.
  - Remove the annotation from the pods, or set it to how long they need after they start, such as 4h. The pods can be restarted on another node at any time.
```

Its amounts are for whole nodes and not part of the savings above. See [Nodes that can't be removed](consolidation.md) for what is found and when there is an amount.

- A blocker only has an amount when it is at least a day old, which the scan can only tell from the age of the pods, budgets and nodes.
- With `--namespace` this part is left out, because the pods of all namespaces decide whether a node can go.
- It takes part of the `--timeout`. `--no-consolidation` leaves it out.

## Permissions

The scan needs these permissions. The built-in `view` role does not include nodes and the service proxy.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: sartor-scan
rules:
- apiGroups: ["apps"]
  resources: ["deployments", "statefulsets", "daemonsets"]
  verbs: ["list"]
- apiGroups: ["batch"]
  resources: ["cronjobs", "jobs"]
  verbs: ["list"]
- apiGroups: [""]
  resources: ["nodes", "services", "resourcequotas", "limitranges"]
  verbs: ["list"]
- apiGroups: ["autoscaling"]
  resources: ["horizontalpodautoscalers"]
  verbs: ["list"]
- apiGroups: ["autoscaling.k8s.io"]
  resources: ["verticalpodautoscalers"]
  verbs: ["list"]
- apiGroups: ["keda.sh"]
  resources: ["scaledobjects", "scaledjobs"]
  verbs: ["list"]
- apiGroups: [""]
  resources: ["services/proxy"]
  verbs: ["get"]
# For the nodes that can't be removed
- apiGroups: [""]
  resources: ["pods", "persistentvolumeclaims", "persistentvolumes"]
  verbs: ["list"]
- apiGroups: ["policy"]
  resources: ["poddisruptionbudgets"]
  verbs: ["list"]
- apiGroups: ["storage.k8s.io"]
  resources: ["csinodes"]
  verbs: ["list"]
- apiGroups: ["karpenter.sh"]
  resources: ["nodepools"]
  verbs: ["list"]
- apiGroups: [""]
  resources: ["configmaps"]
  resourceNames: ["cluster-autoscaler-status"]
  verbs: ["get"]
# The operators in your cluster, see docs/target-kinds.md. For example:
- apiGroups: ["argoproj.io"]
  resources: ["rollouts"]
  verbs: ["list"]
- apiGroups: ["kafka.strimzi.io"]
  resources: ["kafkas", "kafkanodepools", "kafkaconnects"]
  verbs: ["list"]
- apiGroups: ["core.strimzi.io"]
  resources: ["strimzipodsets"]
  verbs: ["list"]
```

Only the workloads are required. Without the others the scan goes on, and the report says what it could not take into account. A workload whose resource could not be read is listed as skipped with `noPermission`, because changing the generated workload would have no effect. `nodes` is for the provider and region of the prices, and for the machine types of GPU nodes when the metrics don't have them. `services` and `services/proxy` are not needed with `--metrics-url`. With `--namespace`, a Role in those namespaces is enough for everything except `nodes`; a metrics service is then only found in those and in namespaces such as `monitoring`, where the same permissions are needed.

> [!NOTE]
> `get` on `services/proxy` allows `GET` requests to every service in the cluster. Bind it with a Role in the namespace of the metrics backend and set `resourceNames` (`<service>:<port>`) to limit it, or use `--metrics-url`.

## In the cluster

The API server can run the same scan on an interval and serve the report on [`GET /api/v1/discovery/report`](api-reference.md#discovery-report). Turn it on with `--auto-discover`.

## Large clusters

Workloads with the largest requests are analyzed first, so a scan that reaches `--timeout` covers most of the cost. The report is then marked as partial. 500 workloads took about 47 seconds in a test where Prometheus, the Kubernetes API and the scan shared 8 cores, and about 67 seconds with `--compare-30d`; the queries of the metrics backend take nearly all of that time. When the metrics backend is slower, raise `--timeout` or scan some namespaces at a time.
