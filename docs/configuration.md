# Configuration Reference

For the optional PostgreSQL database of the server, see [Database](database.md), and for sending events to other systems [Webhooks](webhooks.md) and for chats [Messages](messages.md).

Complete reference for Sartor configuration options.

## Atelier

The `Atelier` resource is cluster-scoped and defines global configuration.

### Spec Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `prometheus` | PrometheusConfig | Unless `metricsSource.type` is `clickhouse` or `datadog` | Prometheus connection settings |
| `metricsSource` | MetricsSourceConfig | No | Metrics backend; without it, usage is read from `prometheus`. See [ClickHouse](#clickhouse) and [Datadog](#datadog) |
| `gitProvider` | GitProviderConfig | Yes | Git provider configuration |
| `safetyRails` | SafetyRailsConfig | No | Resource limits and constraints |
| `prSettings` | PRSettingsConfig | No | Pull request behavior settings |
| `argocd` | ArgoCDConfig | No | ArgoCD integration settings |
| `flux` | FluxConfig | No | [Flux settings](#fluxconfig) |
| `opencost` | OpenCostConfig | No | OpenCost connection, for the cost pages and optionally for prices |
| `pricing` | PricingConfig | No | Default unit prices of the savings figures; see [PricingConfig](#pricingconfig) |
| `batchMode` | bool | No | Batch multiple changes into single PR |
| `defaultAnalysisWindow` | [Duration](#durations) | No | Default time window for analysis (default: 168h) |
| `recommendationPolicy` | RecommendationPolicy | No | Default limit policy and guards for every Tailoring; see [RecommendationPolicy](#recommendationpolicy) |

### Durations

`defaultAnalysisWindow`, `prSettings.cooldownPeriod` and a Tailoring's `analysisWindow`, as well as `maxExecutionTime` of the [ClickHouse](#clickhouse) settings, are written in hours, minutes and seconds, for example `168h`, `1h30m` or `90m`. Days and weeks are not supported: write `168h`, not `7d`. The API server rejects other values.

Older CRDs accepted any text in the first three, so a value that can't be read may still be stored. It counts as unset, until you correct it:

- For `analysisWindow` the Atelier's `defaultAnalysisWindow` is used, and `168h` when that can't be read either. The `Analyzed` condition of the Tailoring stays `True`, with reason `InvalidAnalysisWindow` and a message that names the value and the window used.
- For `cooldownPeriod`, `168h` is used. The Atelier gets the condition `DurationsValid` with status `False`, which names the fields. It is absent when all durations can be read.

Kubernetes 1.25 to 1.32 refuses status updates of an object while it holds such a value. There, the Tailoring is not analyzed until you correct it and the conditions above don't appear; the controller's log has the reason. Other Tailorings are not affected. This lists the Tailorings' values: `kubectl get tailorings -A -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name,WINDOW:.spec.analysisWindow`.

### Addresses that redirect

When a server redirects to another host name, subdomain or port, or from `https` to `http`, configure its final address. Sartor doesn't follow such a redirect with credentials, and the error names both addresses. Redirects within the same server work, and so do those from `http` to `https` on the same host name, also with other ports. Requests that write need the status 307 or 308 for this: after a 301, 302 or 303 they would become reads, so they end with an error. Prometheus queries count as writes here, because they are sent as `POST`. It is best to configure the final address in every case.

This applies to `gitProvider.baseURL` with GitHub and to `argocd.serverURL`, and to `prometheus.url` and `opencost.url` when they are used with credentials. For [GitLab](#gitlab), the address must always be the final one, except for renamed projects, and for [ClickHouse](#clickhouse) no redirect is followed.

### PrometheusConfig

```yaml
prometheus:
  url: "http://prometheus:9090"
  secretRef:
    name: prometheus-auth
    namespace: sartor-system
  insecureSkipVerify: false
  clusterLabel: cluster  # Optional: label holding the cluster name when one backend stores several clusters
```

### ClickHouse

Usage can be read from ClickHouse instead of Prometheus, from the tables of the OpenTelemetry collector's [ClickHouse exporter](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/main/exporter/clickhouseexporter). ClickStack (HyperDX) uses the same tables, and the preset `signoz` reads those of SigNoz.

A ClickHouse that only a cluster with an agent can reach is configured [at the agent](agent.md#clickhouse).

```yaml
metricsSource:
  type: clickhouse              # Or prometheus, the default
  clickhouse:
    url: "http://clickhouse:8123"   # HTTP interface, without credentials
    database: default           # Optional, "default" by default ("signoz_metrics" with the preset signoz)
    secretRef:                  # Optional: keys username and password
      name: clickhouse-auth
    insecureSkipVerify: false
    preset: otel                # Or prometheus-names, signoz
    clusterAttribute: k8s.cluster.name  # Optional: attribute holding the cluster name when the tables store several clusters
    maxExecutionTime: 30s       # Limit of a query, at least 1s
    tables:                     # Optional, the exporter's names by default
      gauge: otel_metrics_gauge
      sum: otel_metrics_sum
      # With the preset signoz: samples (distributed_samples_v4) and timeSeries (distributed_time_series_v4)
```

**Credentials.** The Secret must be in the namespace Sartor runs in, for the controller and for the API server, whose `spec.prometheus` accepts any namespace it can read. An API server running outside a cluster needs the environment variable `POD_NAMESPACE`.

Create a user that can only read the two tables. Sartor's queries cannot write (`readonly=2`), but whoever can edit the Atelier can change the SQL they run:

```sql
CREATE USER sartor IDENTIFIED BY '...' SETTINGS readonly = 2;
GRANT SELECT ON default.otel_metrics_gauge TO sartor;
GRANT SELECT ON default.otel_metrics_sum TO sartor;
```

For SigNoz, grant the Distributed tables and the tables behind them:

```sql
GRANT SELECT ON signoz_metrics.distributed_samples_v4 TO sartor;
GRANT SELECT ON signoz_metrics.samples_v4 TO sartor;
GRANT SELECT ON signoz_metrics.distributed_time_series_v4 TO sartor;
GRANT SELECT ON signoz_metrics.time_series_v4 TO sartor;
```

A user or profile with `readonly = 1` does not work, because Sartor sets the limits of each query.

**Presets** select the metrics the queries read:

| Preset | Usage | Replicas | Workload's pods |
|--------|-------|----------|-----------------|
| `otel` | `container.cpu.time` (or else `container.cpu.usage`) and `container.memory.working_set` of the kubeletstats receiver | `k8s.deployment.desired`, `k8s.statefulset.desired_pods` and `k8s.daemonset.desired_scheduled_nodes` of the k8s_cluster receiver | By the resource attribute `k8s.deployment.name`, `k8s.statefulset.name` or `k8s.daemonset.name`, which the k8sattributes processor adds; pods without any of them by name |
| `prometheus-names` | `container_cpu_usage_seconds_total` and `container_memory_working_set_bytes` of cAdvisor, scraped by the prometheus receiver | `kube_deployment_spec_replicas`, `kube_statefulset_replicas` and `kube_daemonset_status_desired_number_scheduled` of kube-state-metrics | By name |
| `signoz` | As `otel` | As `otel` | As `otel` |

The preset `signoz` needs metric names with dots (`container.cpu.time`, not `container_cpu_time`) and does not read metrics that SigNoz's metric reduction has aggregated.

Matching by name misses pods whose generated name was cut to 63 characters and cannot tell a Deployment `api` from a DaemonSet `api-5d4f8c7b9`; add the k8sattributes processor to avoid both. Sums must have cumulative temporality, the collector's default. Containers are measured as with Prometheus: CPU as a 5 minute rate, and percentiles over the busiest pod every 5 minutes.

**What each preset supports** besides usage. Something the metrics don't tell is reported as unknown, never as zero:

| | `prometheus-names` | `otel`, `signoz` |
|-|--------------------|------------------|
| Usage and replica history of autoscaled workloads | Yes | Yes |
| Restarts | `kube_pod_container_status_restarts_total` | `k8s.container.restarts` |
| OOM kills | `kube_pod_container_status_last_terminated_reason` or `container_oom_events_total` | With the resource attribute `k8s.container.status.last_terminated_reason` of the k8s_cluster receiver, which is off by default |
| CPU throttling | `container_cpu_cfs_throttled_periods_total` and `container_cpu_cfs_periods_total` | The same counters, when the collector also [scrapes cAdvisor](#clickhouse-throttling); without them it is unknown. Containers whose requests are reported without a CPU limit count as not throttled |
| Usage over 30 days, for the [confidence](#confidence) | Yes | Yes |
| Newest version of a Deployment | `kube_replicaset_created` and `kube_replicaset_owner`; without them as with `otel` | When the first pod with the version in its name was created, among the pods of the analysis window |
| Oldest pod, short-lived pods | `kube_pod_created` | `k8s.pod.phase` with `k8s.pod.start_time`. Without the start time it is unknown how long pods lived, and `RecentRollout` and `ShortLivedPods` don't apply |
| Largest node's memory | `kube_node_status_allocatable` | `k8s.node.allocatable_memory`, with `memory` in the k8s_cluster receiver's `allocatable_types_to_report`. Without it the `NodeAllocatable` guard is skipped |
| `--workload-source=metrics` | As with Prometheus | Replicas, requests, limits and ResourceQuotas. LimitRanges and VerticalPodAutoscalers are not reported. The target utilization of a HorizontalPodAutoscaler isn't either, so the analysis of a workload one scales fails instead of recommending requests that would shift its scaling |

To turn on the optional metrics of the k8s_cluster receiver:

```yaml
receivers:
  k8s_cluster:
    allocatable_types_to_report: [cpu, memory]
    resource_attributes:
      k8s.container.status.last_terminated_reason:
        enabled: true
      k8s.hpa.scaletargetref.kind:
        enabled: true
      k8s.hpa.scaletargetref.name:
        enabled: true
```

The `scaletargetref` attributes matter with `--workload-source=metrics`: without them it is unknown which workload an autoscaler scales, and the analysis of every workload in its namespace fails. To analyze autoscaled workloads too, scrape kube-state-metrics and use `prometheus-names`, or replace the query `workloadState`.

A restart is counted when a container's restart count rises within the window, or from zero when the pod was created in it. For the latter, `prometheus-names` needs `kube_pod_created` and the other presets `k8s.pod.start_time`, which the k8sattributes processor adds to the metrics of the k8s_cluster receiver when its `pod_association` includes `k8s.pod.uid`.

<a id="clickhouse-throttling"></a>**CPU throttling with `otel` and `signoz`.** The kubeletstats and k8s_cluster receivers don't report throttling. Without it, a container that its CPU limit holds back looks as if it needed less CPU, so Sartor may lower its CPU and [warns about it](#throttling-not-detected). To close the gap, scrape the two counters of cAdvisor with the collector's prometheus receiver, in the same metrics pipeline:

```yaml
receivers:
  prometheus:
    config:
      scrape_configs:
        - job_name: cadvisor
          scheme: https
          metrics_path: /metrics/cadvisor
          honor_labels: true
          authorization:
            credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token
          tls_config:
            ca_file: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt
          kubernetes_sd_configs:
            - role: node
          metric_relabel_configs:
            - source_labels: [__name__]
              regex: container_cpu_cfs_(throttled_)?periods_total
              action: keep
```

The collector's service account needs `get`, `list` and `watch` on `nodes` and `get` on `nodes/metrics`.

- The labels `namespace`, `pod` and `container` must arrive under these names, as attributes of the data point or of the resource. Without `honor_labels`, target labels of the same name move them to `exported_namespace` and so on, and the counters are not found.
- The counters must stay cumulative, so don't send them through the cumulativetodelta processor. Their names may lack `_total`, which the receiver drops with `trim_metric_suffixes`.
- With `clusterAttribute`, the attribute must be on these metrics too.
- Both counters are compared per container cgroup, and a counter that restarts from zero is handled as in Prometheus.

Whether the counters are usable is checked for every container. They must cover at least 90% of the time in which the container used memory under a CPU limit, over all its pods. Time counts as not covered when one of the two counters is missing, when they have stopped, and when they stand still although the container uses CPU. Below 90% the throttling is unknown, unless what was measured already shows at least 25% throttled periods, which is enough to act on. The same check applies to `prometheus-names`.

**Fleet overview.** `GET /api/v2/analytics/fleet` reads the usage metrics above for every container, and the requests and limits from these metrics. It adds them up the way it does for Prometheus.

| Preset | Requests and limits | Containers | Pending or running pods |
|--------|---------------------|------------|-------------------------|
| `otel`, `signoz` | `k8s.container.cpu_request`, `k8s.container.memory_request`, `k8s.container.cpu_limit` and `k8s.container.memory_limit` of the k8s_cluster receiver | `k8s.container.restarts` | `k8s.pod.phase` |
| `prometheus-names` | `kube_pod_container_resource_requests` and `kube_pod_container_resource_limits` of kube-state-metrics | `kube_pod_container_info` | `kube_pod_status_phase` |

**Custom queries.** `queries` replaces built-in queries by name, for example, to read other tables:

```yaml
metricsSource:
  type: clickhouse
  clickhouse:
    url: "http://clickhouse:8123"
    queries:
      usageSamples: |
        SELECT container, pod, cityHash64(container, pod) AS series, 'memory_bytes' AS metric, toUnixTimestamp(time) AS t, bytes AS v
        FROM {{.Database}}.container_memory AS m
        WHERE namespace = {namespace:String} AND deployment = {workload:String}
          AND m.time > toDateTime({start:UInt32} - {lookback:UInt32}) AND m.time <= toDateTime({end:UInt32})
```

| Query | Columns it must return | Used for |
|-------|------------------------|----------|
| `usageSamples` | `container`, `pod`, `series`, `metric` (`cpu_seconds` for a counter, `cpu_cores` or `memory_bytes`), `t` (unix seconds), `v` (NaN where the series ended) | Samples all usage queries are calculated from; usually the only one to replace |
| `podUsage` | `container`, `pod`, `ts` (unix seconds), `cpu` (cores), `mem` (bytes) | Usage of each pod at each step; included in the queries below |
| `containerUsage` | `container`, `cpu_p95`, `cpu_p99` (cores), `mem_p95`, `mem_p99` (bytes), `oldest_sample` (first step with memory usage, unix seconds) | Recommendations and the usage over 30 days |
| `peakPodMemory` | `container`, `value` (bytes) | Memory requests at another percentile |
| `usageHistory` | `container`, `ts`, `cpu`, `mem` | Forecasting strategies |
| `usageSeries` | `ts`, `value`, `pods` | Usage charts |
| `sampledSteps` | `ts` of the steps with samples in the `lookback` before them | [Gaps](api-reference.md#gaps) in the usage charts; only run when `usageSeries` leaves out steps |
| `runUsageSeries` | `ts`, `value`, `pods`, `resumed` (how many of the pods with samples in the step also have some in an earlier step, `NULL` without samples) | Usage charts of CronJobs, Jobs and other kinds whose pods end |
| `replicas` | `value`; no row when unknown | Replica count |
| `scalingSignals` | `container`, `cpu_p50`, `cpu_max`, `mem_p50`, `mem_max` (median and maximum of the busiest pod), `cpu_total_p50`, `mem_total_p50` (median of all pods together) | Autoscaled workloads |
| `replicaHistory` | `min_replicas`, `median_replicas`, `max_replicas`; no row when unknown | Autoscaled workloads |
| `podCounts` | `min_replicas`, `median_replicas`, `max_replicas` of the pods with usage; no row without any | The same for [target kinds](target-kinds.md) without a metric for their replicas |
| `throttlingSamples` | `pod`, `container`, `series` (the same for both counters of a cgroup), `metric` (`throttled_periods` and `periods` for counters, `cpu_limit`, `memory_bytes`, `cpu_seconds` for a counter or `cpu_cores`, or `request` for any reported request), `t`, `v` | Samples `throttling` is calculated from |
| `throttling` | `container`, `throttled_percent`, `coverage` (share of the usage under a CPU limit that the throttling was measured in, 0 to 1; below 0.9 less than 25% throttling is unknown), `cpu_limit` (average, cores), `oldest_sample` (unix seconds), `requested` (1 when requests are reported) | CPU throttling |
| `restartSamples` | `pod`, `uid`, `container`, `counter` (container ID of `oom_events`, otherwise empty), `metric` (`restarts`, `oom_killed` with 1 or 0 for the reason of the last termination, `memory_limit`, `memory_request`, `pod_created` or `oom_events`), `t`, `v` | Samples `restarts` is calculated from |
| `restarts` | `container`, `restarts`, `oom_kills`, `oom_events` (counted by the kernel), `last_oom` (unix seconds), `oom_memory` (bytes), `terminations` (1 when the reason of a termination is known) | Restarts and OOM kills |
| `podSamples` | `pod`, `series`, `metric` (`pod_created`, or `replicaset_created` for a ReplicaSet of the Deployment, with `pod` empty), `t`, `v` (creation time in unix seconds; 0 when unknown, NaN where the series ended) | Samples `podHistory` is calculated from |
| `podHistory` | `last_rollout`, `oldest_pod` (unix seconds), `pods`, `short_lived_pods`; NULL when unknown | Rollouts and pod lifetimes for the confidence |
| `runJobs` | `job`, `created` (unix seconds; before the window for a Job that is older), `state` (`Succeeded`, `Failed`, `Unfinished`, or anything else when unknown); no row when the Jobs are not known | Runs of [jobs](target-kinds.md#jobs) |
| `runPods` | `pod`, `owner_kind` (`Job`; empty when unknown), `owner` (name), `created` (unix seconds; 0 when unknown) | Which run the pods belong to |
| `runUsage` | `pod`, `container`, `first_sample`, `last_sample` (unix seconds), `samples` (how many), `cpu` (highest, cores), `mem` (highest, bytes) | Usage of the runs, and how long they took |
| `terminationSamples` | `pod`, `container`, `metric` (`oom_killed` with 1 or 0, `terminated` for another reason, `memory_limit` or `memory_request`), `t`, `v` | Samples `runOOMKills` is calculated from |
| `runOOMKills` | `container`, `oom_kills`, `last_oom` (unix seconds), `oom_memory` (bytes), `known` (1 when the reasons are reported) | OOM kills of containers that are not started again |
| `workloadState` | `metric`, `labels` (a map), `value`: the latest values as series of kube-state-metrics, such as `kube_pod_container_resource_requests` | `--workload-source=metrics` |
| `nodeMemory` | `value` (bytes); no row when unknown | `NodeAllocatable` guard |
| `fleetUsageSamples` | `cluster` (empty without one), `namespace`, `pod`, `owner` (kind and name of the workload, or `('', '')` to match by name), `container`, `series`, `metric`, `t`, `v` as in `usageSamples` | Samples `fleetUsage` is calculated from |
| `fleetRequestSamples` | The same columns; `metric` is `cpu_request`, `memory_request`, `cpu_limit`, `memory_limit`, `container` (any value, one series for every container) or `active` (1 for a pending or running pod, `container` empty) | Samples `fleetRequests` is calculated from |
| `fleetUsage` | `ts`, `cluster`, `cpu` (cores), `mem` (bytes): averages over the step that ends at `ts` | Fleet overview |
| `fleetRequests` | `ts`, `cluster`, `cpu_request`, `cpu_limit`, `mem_request`, `mem_limit`, `cpu_unlimited`, `mem_unlimited` (containers without a limit) | Fleet overview |
| `gpu*` | See [GPU metrics](#gpu-metrics) | How workloads use their GPUs |

A query can use these parameters, written as `{name:Type}` and bound by ClickHouse, never inserted into the text:

| Parameters | Type | In |
|------------|------|----|
| `workloads` | `Array(String)` | All but the fleet and GPU queries. The names of all objects that create the pods, when an operator generated several; `workload` is the first one |
| `podsBy` (`ReplicaSet`, `Job` or `Itself` when pods of a [target kind](target-kinds.md) belong to something else than a Deployment, StatefulSet or DaemonSet; otherwise empty) | `String` | All but the fleet and GPU queries |
| `replicaSets` (whether the workload creates ReplicaSets) | `Bool` | All but the fleet and GPU queries |
| `namespace`, `workload`, `kind` (`Deployment`, `StatefulSet`, `DaemonSet`, or that of the object that creates the pods), `podRegex` (matches the names of the workload's pods), `cluster` | `String` | All but the fleet queries; only `cluster` is set in `nodeMemory` and the GPU queries |
| `clusterAttribute` (empty when not set) | `String` | All queries |
| `start`, `end` (unix seconds), `step`, `lookback` (seconds) | `UInt32` | All queries |
| `quantile` (0 to 1) | `Float64` | `peakPodMemory` |
| `jobRegex` (matches the names of the workload's Jobs) | `String` | `runJobs`, `runPods`, `runUsage`, `runOOMKills` |
| `shortLifetime` (seconds) | `UInt32` | `podHistory` |
| `container`, `resource` (`cpu` or `memory`), `aggregation` (`max`, `avg` or `sum`) | `String` | `usageSeries`, `sampledSteps`, `runUsageSeries` |
| `every` (how often the pods are aggregated), `recent` (how old a sample may be then), in seconds | `UInt32` | `runUsageSeries` |
| `clusters`, `namespaces` (empty for all) | `Array(String)` | Fleet queries |
| `allWorkloads` | `Bool` | Fleet queries |

The fleet queries also get a table `workloads` with the columns `cluster`, `namespace`, `kind`, `name` and `container` (empty for all containers). It lists the workloads to count, unless `allWorkloads` is true.

`{{.Database}}`, `{{.GaugeTable}}`, `{{.SumTable}}`, `{{.SamplesTable}}` and `{{.TimeSeriesTable}}` are replaced with the configured names, and `{{template "podUsage" .}}` includes another query. The built-in queries are in [`internal/metrics/clickhouse/queries`](../internal/metrics/clickhouse/queries). An unknown query name or template field is reported in the `MetricsSourceConnected` condition. Leave out a `FORMAT` clause.

For logs in ClickHouse, see [Logs in ClickHouse](clickhouse-logs.md).

### Datadog

Usage can be read from Datadog instead of Prometheus:

```yaml
metricsSource:
  type: datadog
  datadog:
    site: datadoghq.eu
    secretRef:                       # Optional: api-key and app-key; without it, from the environment of Sartor
      name: datadog
    clusterTag: kube_cluster_name    # Recommended; required when the organization has the metrics of several clusters
```

All metrics need the tag `kube_cluster_name`, also if there is only one cluster, so set `DD_CLUSTER_NAME` in the Agents and the Cluster Agent if it is missing. Set `clusterTag` also for a single cluster: without it, Sartor stops reading while any metrics lack the name, such as the first ones of a new node, or when a second cluster appears. Workloads with short bursts of CPU get higher CPU requests than with Prometheus. Kinds other than Deployments, StatefulSets, DaemonSets and Argo Rollouts, `--workload-source=metrics`, Discovery and GPU metrics don't work with it. [Datadog](datadog.md) has the fields, the rights of the keys, and what is unknown.

### Queries that are too large

A metrics backend with the Prometheus API can refuse a query that needs more memory or samples than it allows, often with HTTP 422. Sartor then reads the same window again in shorter parts and uses the highest part of each percentile. Each part is read at a slightly higher percentile, or at its maximum when the workload ran for less than half of it, so the result is never lower than the percentile over the whole window. The recommendation can only be more careful, and its explanation says that the window was read in parts. OOM kills, throttling and the usage for autoscalers are read in parts too. When the parts are too large as well, nothing is written and the reason is short; the whole answer of the backend is in the log. To avoid it, raise the limit of the backend or use a shorter `defaultAnalysisWindow`.

### GPU metrics

Sartor can read which workloads hold NVIDIA GPUs, how busy those are and which nodes they are on. `sartor scan` and Discovery [report it](gpu.md). It works the same with Prometheus, VictoriaMetrics and ClickHouse. Nothing has to be turned on. Without GPUs in the metrics, looking for them is one query.

| Source | Metrics | Used for |
|--------|---------|----------|
| [DCGM exporter](https://github.com/NVIDIA/dcgm-exporter) | `DCGM_FI_PROF_GR_ENGINE_ACTIVE`, or else `DCGM_FI_DEV_GPU_UTIL`; `DCGM_FI_DEV_ENC_UTIL` and `DCGM_FI_DEV_DEC_UTIL` | How busy a GPU is |
| | `DCGM_FI_DEV_FB_USED`, `DCGM_FI_DEV_FB_FREE` and `DCGM_FI_DEV_FB_RESERVED` | GPU memory |
| kube-state-metrics | `kube_pod_container_resource_requests`, `kube_pod_init_container_resource_requests`, `kube_pod_init_container_info` | Which pods request GPUs, and what is free on nodes |
| | `kube_pod_owner`, `kube_replicaset_owner`, `kube_job_owner`, `kube_pod_info` | The workload of a pod |
| | `kube_pod_status_phase`, `kube_pod_created`, `kube_deployment_spec_replicas`, `kube_statefulset_replicas`, `kube_replicaset_spec_replicas`, `kube_daemonset_status_desired_number_scheduled` | Its pods and replicas |
| | `kube_node_info`, `kube_node_created`, `kube_node_labels`, `kube_node_status_capacity`, `kube_node_status_allocatable`, `kube_node_status_condition`, `kube_node_spec_unschedulable`, `kube_node_spec_taint` | The nodes |
| | `kube_namespace_created` of `kube-system` | Noticing that metrics of several clusters are mixed |

Version 4.9.0 of the exporter renamed its metrics, for example to `DCGM_FI_DEV_GPU_UTIL_RATIO` and `DCGM_FI_DEV_FB_USED_BYTES`. Both names are read, also when the exporter was upgraded within the window. The exporter's default metrics are enough.

**Labels of the exporter.** To name the pod that holds a GPU, the exporter needs its Kubernetes support, which its Helm chart and the GPU Operator turn on. The names `pod`, `namespace` and `container` are read, `exported_pod` and so on from a scrape without `honorLabels`, and `pod_name`, `pod_namespace` and `container_name` from the exporter's `--use-old-namespace`.

**Node labels.** kube-state-metrics exports no node labels by default, so the instance type of a node is unknown. Allow them as described in [Machine types](gpu.md#machine-types).

**Several clusters.** With `clusterLabel` or `clusterAttribute`, all of these metrics need it, those of the exporter and those of kube-state-metrics. Series without it are left out.

**ClickHouse.** Every preset reads the metrics above under these names, from the collector's prometheus receiver:

```yaml
receivers:
  prometheus:
    config:
      scrape_configs:
        - job_name: dcgm-exporter
          honor_labels: true
          kubernetes_sd_configs:
            - role: pod
          relabel_configs:
            - source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_name, __meta_kubernetes_pod_container_port_name]
              regex: dcgm-exporter;metrics
              action: keep
            - target_label: k8s_cluster_name   # Only with clusterAttribute: k8s_cluster_name
              replacement: production
        - job_name: kube-state-metrics
          honor_labels: true
          static_configs:
            - targets: [kube-state-metrics.monitoring:8080]
              labels:
                k8s_cluster_name: production
```

The GPU Operator labels the exporter's pods `app: nvidia-dcgm-exporter` instead. The labels must be attributes of the data points, where the receiver puts them, except for the one of the cluster, which may be an attribute of the resource. The metric names must stay as they are, so don't turn on `trim_metric_suffixes`.

**What isn't known:**

- How busy a GPU is, is the share of the time in which something ran on it, not how much of it was used.
- Without the exporter's `--kubernetes-virtual-gpus`, a GPU that several pods share is reported for only one of them.
- MIG instances are only measured with `DCGM_FI_PROF_GR_ENGINE_ACTIVE`, which the exporter reports only when it may use the profiling metrics.
- A pod counts with what it holds for its whole life: the requests of its containers, or of its largest init container if that is more, plus those of its native sidecars. kube-state-metrics tells sidecars from other init containers since version 2.11; before that, a sidecar's request only counts when it is larger than that of the containers.
- The exporter's own export over OTLP uses other names and is not read.

**Cost.** Prometheus limits the samples in a query with `--query.max-samples`, 50 million by default. A window of 14 days needs about 7 million for a cluster with 200 GPUs. ClickHouse needed up to 0.9 GB of memory for a query on the same cluster, scraped every minute.

**Custom queries.** The ClickHouse queries can be replaced like the [others](#clickhouse). All return `labels` (a map) and `value`. Labels keep the names of kube-state-metrics, with the name of the metric in `gpu_metric`. Those of the exporter are `gpu_namespace`, `gpu_pod`, `gpu_container`, `gpu_uuid`, `GPU_I_ID`, `GPU_I_PROFILE`, `modelName`, `gpu_host`, `vgpu` and `gpu_named` (not empty when the pod's name can't be that of the exporter's own pod).

| Query | Returns |
|-------|---------|
| `gpuSamples` | Not `labels` and `value`, but a row for each series of the exporter: `namespace`, `pod`, `container`, `uuid`, `instance`, `profile`, `model`, `host`, `vgpu`, `named`, `metric` and `values`, an array with the value at each step from `start` to `end`, NULL where there is none. The other queries on usage are calculated from it, so it is usually the only one to replace |
| `gpuActivity` | Not `labels` and `value`, but a row for each pod and GPU: `namespace`, `pod`, `container`, `uuid`, `instance`, and arrays with a value for each step: `measured` (whether there is a sample), `activity` (0 to 1), `memory_used` and `memory_total` (bytes). Included in `gpuUsage` and `gpuPods` |
| `gpuDevices` | The first and last step with a sample of each GPU and metric (`gpu_stat` is `first` or `last`; unix seconds) |
| `gpuUsage` | For each pod and GPU, the number of steps with a sample (`gpu_stat` is `steps`) and of those at which it was busy (`busy`), the 99th percentile of the activity (`p99`), the highest use of its memory and its size (`memory` and `memoryTotal`; bytes) |
| `gpuPods` | The most GPUs each pod used at a time (`gpu_stat` is `used`), and at how many steps several pods had the same GPU (`overlap`) |
| `gpuRequests` | The highest GPU request of each container and init container by `namespace`, `pod`, `container`, `resource` and `node`; `gpu_metric` tells which of the two it is. Init containers have no `node` |
| `gpuRunning` | At how many steps each pod with GPU requests ran (`gpu_stat` is `steps`), and the last one (`last`, unix seconds) |
| `gpuInitContainers` | For the pods whose init containers request GPUs, `kube_pod_info` with the `node`, and `kube_pod_init_container_info` with the `container` and its `restart_policy` |
| `gpuNodes` | Capacity, allocatable resources, creation time, IDs and labels of the nodes with GPUs. `gpu_at` is `now`, or `before` for `kube_node_info` at the first step. The creation time of `kube-system` is in the label `gpu_created` |
| `gpuNodePods` | `kube_pod_info` of the pending and running pods on these nodes, the sum of their containers' requests by `node` and `resource`, and for each init container its requests and `restart_policy` |
| `gpuRoom` | Free CPU and memory by `node` and `resource`, on nodes without GPUs that take any pod |
| `gpuOwners` | The owners of pods, ReplicaSets and Jobs |
| `gpuStates` | Phase and creation time of pods, and the desired replicas of workloads |
| `gpuClusters` | The clusters with GPUs, in the label `cluster` |
| `gpuUnlabelled` | The metrics with data points that lack the cluster attribute |

Besides `cluster`, `clusterAttribute`, `start`, `end`, `step` and `lookback`, they can use `namespaces` (`Array(String)`, in `gpuRunning`, `gpuInitContainers`, `gpuOwners` and `gpuStates`), `nodeLabels` (`Array(String)`, the labels of `kube_node_labels` to read), `busyShare` and `idleMemoryShare` (`Float64`, the activity from which a GPU counts as busy, and the share of its memory up to which it counts as unused). `gpuClusters` and `gpuUnlabelled` have no `cluster`.

### GitProviderConfig

```yaml
gitProvider:
  type: github  # github or gitlab; bitbucket is accepted but not supported yet
  secretRef:
    name: github-token
    namespace: sartor-system
  baseURL: ""  # For self-hosted instances, e.g. https://github.example.com or https://gitlab.example.com
```

`type` selects the provider. The Secret is read from the controller's namespace only. For `github` it holds either a `token`, or the GitHub App keys `appId`, `installationId` and `privateKey`. For `gitlab` see below.

When the connection fails, the reason is in the Atelier's `GitProviderConnected` condition, and in `gitProvider` of [`GET /api/v2/settings`](api-reference.md#atelier-summary). Neither contains credentials.

#### Without a controller

When the server analyzes (`--enable-analysis`) and opens pull requests, it checks the connection itself: every 10 minutes, every minute after a failure, and soon after the Secret changes. GitHub doesn't count these requests, and GitLab gets one each time. Pull requests also tell whether it works. `gitProvider` in `/settings` of the [API v2](api-v2.md) has one of these reasons:

| Reason | Connected | Meaning |
|--------|-----------|---------|
| `TokenExpired` | No | The token has expired. Replace it in the Secret |
| `TokenRefused` | No | The token or key is invalid, expired or revoked. The provider doesn't say which |
| `TokenNotAllowed` | No | The token works, but lacks a right that all pull requests need, such as the scope `api` on GitLab |
| `Unreachable` | No | There is no answer, or the provider has a problem |
| `ConnectionFailed`, `SecretNamespaceNotAllowed` | No | Another problem, for example with the Secret. The message says which |
| `RepositoryNotAllowed` | Yes | A pull request failed because the token can't read or write to some repositories, or they don't exist. Only callers who can see everything are told, with the names. It goes away once a pull request works there, after the token changes, or 7 days after the last try |
| `RateLimited` | As before | The provider wants fewer requests. Pull requests go on by themselves at the time in the message |
| `TokenExpiresSoon` | Yes | The token expires within 14 days |
| `WriteBackDisabled` | Unknown | This server opens no pull requests, so nothing is checked |

#### GitLab

On GitLab, Sartor opens merge requests. The Secret holds these keys:

| Key | Required | Content |
|-----|----------|---------|
| `token` | Yes | A project, group, service account or personal access token with the scope `api`. `read_api` and `write_repository` are not enough |
| `ca.crt` | No | PEM certificates of a private certificate authority, trusted in addition to those of the system |

```bash
kubectl create secret generic gitlab-token -n sartor-system \
  --from-literal=token=YOUR_GITLAB_TOKEN \
  --from-file=ca.crt=ca.crt  # only for a private certificate authority
```

- **Role.** The user of the token needs at least the role Developer in every project Sartor writes to. A project access token reaches only its own project, so use one of a group or a service account when Tailorings write to several.
- **Protected branches.** Sartor never pushes to the base branch. When a rule protects branches that match `prSettings.branchPrefix`, it must allow the token's user to push and to force push: a branch without an open merge request is started again from the base branch.
- **Expiry.** GitLab tokens expire. From 14 days before, the `GitProviderConnected` condition has the reason `TokenExpiresSoon` and the date. A new token in the Secret is used from the next request on, without a restart.
- **Address.** `baseURL` is the address of the web interface, also with a path (`https://example.com/gitlab`). It must start with `https://`, because the token is sent with every request.
- **Renamed or moved projects.** The old path keeps working as long as GitLab redirects it (16.11 and later), and Sartor keeps track of its merge request. Change `spec.writeBack.repository` to the new path anyway: before 16.11, and once another project takes the old path, the merge request is reported as not found.
- **Labels.** A label can't contain a comma on GitLab. Such a label is left out and named in `status.prMessage`.
- **Rate limits.** When GitLab answers with 429, Sartor pauses the checks of merge requests for the time GitLab asks for.

GitLab 16.0 or later is needed. Tested with GitLab.com and with the self-managed versions 16.0.0 and 19.7.0.

### SafetyRailsConfig

```yaml
safetyRails:
  minCPU: "10m"
  minMemory: "64Mi"
  maxCPU: "8"
  maxMemory: "32Gi"
```

### PRSettingsConfig

```yaml
prSettings:
  cooldownPeriod: 168h  # Minimum time between PRs
  minChangePercent: 20  # Minimum change to create PR
  maxChangePercent: 50  # Maximum change of a value per PR, see below
  keepHigherGitValues: true  # Don't lower what is higher in Git than running, see below
  baseBranch: "main"
  branchPrefix: "sartor/"
  labels:
    - "automation"
    - "resource-optimization"
```

`labels` are added when Sartor opens a pull request. Pull requests that are already open are left alone, so a label you remove stays removed. When the labels cannot be added, for example because the token may not edit them, the pull request is still opened and the reason is in the Tailoring's `status.prMessage`.

#### How far one change goes

`maxChangePercent` limits how far a value moves from the live one, **in both directions**. With `50`, a request of `200m` becomes at least `100m` and at most `300m`. **From `100` on there is no limit, neither down nor up**: `200m` can become `1000m` at once. It doesn't mean "at most double".

There are two steps, and both use the same value when somebody chose one for the workload:

| Step | What it limits | When nobody chose one |
|---|---|---|
| Analysis | Values that are sized from usage | 50% |
| Pull request | Every value that is written | `prSettings.maxChangePercent` of the Atelier, or else 50% |

**Which value counts:**

1. With a Tailoring, `maxChangePercent` in the `parameters` of its FitProfile. `strategyParameters` of policies and overrides don't count then, also when the FitProfile has none. Without a Tailoring, `settings.strategyParameters.maxChangePercent` of the override, or else of the policy that decides the strategy. It can be 0 to 1000.
2. `guardrails.maxChangePercent` of all matching policies, also from a preset. It can be 1 to 99, so a guardrail can't turn the limit off.
3. **The strictest of these wins.** A guardrail of `25` therefore also wins over `100` in a FitProfile or in `strategyParameters`.
4. Only without any of them, `prSettings.maxChangePercent` of the Atelier (1 to 100) counts, and then the default.

The [effective settings](policies.md) of a workload show the value under `guardrails` with its source. `0` keeps values that are sized from usage as they are. It doesn't limit what is written for other reasons, such as an OOM kill, and any guardrail replaces it.

**Containers that run short.** When nobody chose a limit for the workload, it doesn't slow down raises of what a container is short of: the memory request and limit after an OOM kill, and the cpu request and limit while a container is throttled in at least 25% of its cpu periods. The pull request then has the whole raise. A limit that somebody chose, also `50`, does slow them down. Below 25%, throttling is only a warning, and the default limit applies.

**The next pull request continues** after the cooldown, until the change that is left is smaller than `minChangePercent`. A request of `1` that should be `120m` goes to `500m`, `250m` and `125m`, and stays there. When the default limit, or that of the Atelier, keeps a value from the recommendation, the pull request and `apply_recommendations` say so.

**Upgrading.** Before, a pull request had no limit of its own when nobody chose one; only the analysis limited what it sized from usage. **To keep exactly that, set `prSettings.maxChangePercent: 100` in the Atelier.** `100` in a FitProfile does more: it also turns the limit of the analysis off. A pull request that is open during the upgrade keeps its values until the cooldown is over, and gets the limited ones with its next update.

### ArgoCDConfig

```yaml
argocd:
  enabled: true
  serverURL: "https://argocd.example.com"  # Optional
  secretRef:
    name: argocd-token
    namespace: sartor-system
  namespace: "argocd"
  syncOnMerge: true
  refreshOnPRCreate: false
  hardRefresh: false
```

`syncOnMerge`, `refreshOnPRCreate` and `hardRefresh` have no effect: Sartor never starts a sync or a refresh by itself. To apply a merged pull request at once instead of at the next poll, let the Git provider call Argo CD or Flux: see [Webhooks for Flux and Argo CD](gitops-webhooks.md).

### FluxConfig

```yaml
flux:
  enabled: true
```

[Which GitOps tool deploys a workload](#who-deploys-a-workload) is known without this. With `flux.enabled`, Sartor also reads the HelmRelease or Kustomization of the workload at each analysis, and warns when it is suspended, not ready, or overrides the values that Sartor writes.

This needs the permission to `get` both kinds in all namespaces. It is not part of the default installation, because a HelmRelease can have secrets in `spec.values`. Sartor uses only the fields named above, `spec.kubeConfig` and the labels, and stores none of the values. [`config/rbac/flux_reader_role.yaml`](../config/rbac/flux_reader_role.yaml) has the role; uncomment it in `config/rbac/kustomization.yaml`. Without the permission everything else works the same, and `status.gitOps.note` of the Tailoring says what is missing.

### OpenCostConfig

```yaml
opencost:
  enabled: true
  url: "http://opencost.opencost:9003"
  insecureSkipVerify: false
```

While it is enabled, the controller checks the connection every 5 minutes and reports it in `status.openCostConnected` and the `OpenCostConnected` condition.

### PricingConfig

The savings endpoints and the MCP tool `get_savings_summary` price the recommended changes with these prices when a request gives none, and the fleet overview prices its savings trend with them. Without `spec.pricing` they return no cost figures: Sartor never guesses a provider.

```yaml
pricing:
  source: static              # static (default) or opencost
  provider: aws               # aws, azure or gcp
  region: us-east-1
  cpuPerCoreHour: "0.03"      # optional: your own price, as a string
  memoryPerGiBHour: "0.004"   # optional
  gpus:                       # optional: your own GPU prices
    - model: a100-80gb
      perHour: "1.80"         # one GPU, without the CPU and memory of its node
```

| Field | Description |
|-------|-------------|
| `source` | `static` uses the [built-in prices](api-reference.md#built-in-prices) of `provider` in `region`. `opencost` uses what OpenCost allocated to workloads over the last 7 days: CPU cost divided by core-hours, and memory cost divided by GiB-hours, so discounts known to OpenCost count. It needs `spec.opencost`. |
| `provider`, `region` | The row of the built-in table; an empty `region` is `us-east-1`, `eastus` or `us-central1`. With `source: opencost` they are the fallback. |
| `cpuPerCoreHour`, `memoryPerGiBHour` | Replace the price of the source for one resource. With both, no source is needed. |
| `gpus` | Your own price per GPU and hour, as a string above zero, for each `model`: `t4`, `v100-16gb`, `v100-32gb`, `a10`, `a10g`, `a30`, `l4`, `l40s`, `a100-40gb`, `a100-80gb`, `h100-80gb` (SXM), `h100-pcie-80gb`, `h100-94gb` (NVL), `h200`, `b200`, `b300`, `rtx-pro-4500` or `rtx-pro-6000`. For another model, use the name the DCGM exporter reports, in lower case, with hyphens and without `nvidia`, for example `a40`. |

- The server refreshes the OpenCost price once an hour. While OpenCost does not answer, the built-in price of `provider` is used, or none without a `provider`, and `pricing.note` in the response says why.
- A few regions have no built-in price. Sartor then reports no cost instead of using another region; choose a nearby region yourself, or set both prices.
- `gpus` is only for nodes with GPUs and never changes the CPU and memory figures. A node whose model is listed costs its GPUs times `perHour`, plus its CPU and memory at the prices above. Other nodes keep the [built-in price of their machine type](api-reference.md#gpu-machines). They are used in the [GPU report](gpu.md#prices) of Discovery.
- The `PricingValid` condition of the Atelier is `False`, with the reason, when a price is missing or the configuration cannot be used, also for a price in `gpus` that is not above zero. A `model` that Sartor does not know is only named in the message, because the DCGM exporter may report it.

### RecommendationPolicy

Decides how limits are derived from the recommended requests, and which guards may raise or lower the result. Set it on the Atelier for every workload and on a Tailoring to override single fields for one workload; unset fields keep the Atelier's value, else the default.

```yaml
recommendationPolicy:
  limits:
    memory: limit-equals-request   # or request-plus-headroom
    memoryHeadroomPercent: 25      # request-plus-headroom only (0-1000, default 25)
    cpu: no-limit                  # or limit-ratio
    cpuLimitRatio: "2"             # limit-ratio only: cpu limit = request x ratio (default 2, at least 1)
  memoryRequestPercentile: 95      # percentile of the busiest pod's memory the request covers (50-100, default 95)
  runtimeMemoryCap:
    enabled: true                  # default true
    overheadPercent: 25            # optional: overrides the per-runtime overhead
    minOverhead: 64Mi              # optional: overrides the per-runtime minimum overhead
```

| Field | Default | Description |
|-------|---------|-------------|
| `limits.memory` | `limit-equals-request` | `limit-equals-request`: the memory limit equals the request, and the request is raised to cover the busiest pod's P99 plus the limits buffer (the limit the strategy derived), so the pod gets the Guaranteed memory it is scheduled for. `request-plus-headroom`: the limit is the request plus `memoryHeadroomPercent`, and at least the strategy's limit. |
| `limits.cpu` | `no-limit` | `no-limit`: no cpu limit is recommended, because cpu is throttled rather than OOM-killed. Write-back leaves an existing cpu limit in place and only raises it to stay at or above the request, or when the container is throttled (`CPUThrottling` guard). `limit-ratio`: the limit is the request times `cpuLimitRatio`, within the `maxCPU` rail. |
| `memoryRequestPercentile` | `95` | The memory request is at least this percentile of the busiest pod's working set over the analysis window (the pod with the highest usage at each sample), not of the average pod. P95 and P99 reuse the usage queries; other percentiles add one query. When it cannot be read, P95 is used and a warning says so. |
| `runtimeMemoryCap.enabled` | `true` | Detects runtime heap and memory caps in the targeted containers and keeps the memory limit at or above cap plus overhead. |

Invalid values (for example a `cpuLimitRatio` below 1, or an unknown policy written before validation) fall back to the default, with a warning in the explanation.

**Guards.** After the strategy and the autoscaler adjustment, every container goes through these guards, in this order; each is reported in `status.lastAnalysis.explanation.containers[].guards` with whether it changed a value (`clamped`):

1. `PeakPodMemory`: the memory request covers `memoryRequestPercentile` of the busiest pod (capped at the `maxMemory` rail). When the query for a percentile above 95 fails, the analysis stops and is tried again.
2. `ObservedPeak`: the memory limit covers the strategy's limit (P99 of the busiest pod plus the limits buffer, within the change rails).
3. `RuntimeMemoryCap`: the memory limit covers the runtime cap plus overhead. This guard takes precedence over the `maxMemory` rail for the limit; the request stays within the rail. A warning names the setting to lower together with the limit.
4. `ScalingTarget`: when an HPA or ScaledObject has a fixed cpu or memory target (`AverageValue`), a recommended limit for that resource stays at least 20% above it, within the `maxCPU` and `maxMemory` rails and never above the current limit for this reason. Otherwise the container could be throttled or OOM-killed before pods are added. A target for the whole pod is shared between its containers by their usage. No limit is added where the policy recommends none.
5. `OOMHistory`: when the container was OOM-killed during the analysis window, its memory request and limit are not lowered below the current values, and the limit is raised to 20% above what the container had when it was killed (the request, when it has no limit), within the `maxMemory` rail. When the memory at the OOM kill is not known, the current values are only kept. They are also kept when a failed query leaves it open whether there was an OOM kill; the limit policy then raises neither to fit the other.
6. `CPUThrottling`: when the container was throttled in at least 25% of its cpu periods, its cpu request and limit are not lowered, and an existing cpu limit is raised to 50% above the average limit it was throttled at, within the `maxCPU` rail, also with `limits.cpu: no-limit`. From 5% on, a warning says that the measured cpu usage is a lower bound.
7. `LimitRange`: the values satisfy every `Container` LimitRange of the namespace: `min`, `max`, the `default` limit admission would apply when no limit is set, and `maxLimitRequestRatio`. When the LimitRange requires a limit (a `maxLimitRequestRatio`, or a default limit below the request), one is set regardless of the limit policy. When the LimitRange contradicts a runtime cap (a `max` below cap plus overhead), the LimitRange wins, because admission would reject anything else, and a warning says the container can be OOM-killed.
8. `NodeAllocatable`: when a runtime cap is found, the largest node's allocatable memory (`kube_node_status_allocatable`) is read; a memory request no node can hold is lowered to it, and a cap larger than any node is reported. When that query fails, the analysis stops and is tried again.
9. `Autoscaler`: see [Autoscalers](controller.md#autoscalers).

**OOM kills and throttling.** Both raises start from the values during the OOM kill or the throttling, not from the current ones, so the same evidence never raises a value twice. A raised cpu or memory limit is written even when the requests change by less than `minChangePercent`. The signals need these metrics; without them the guards don't apply and `status.provisioning` can be `unknown`:

| Signal | Metrics |
|--------|---------|
| Throttling | `container_cpu_cfs_throttled_periods_total` and `container_cpu_cfs_periods_total` (cAdvisor), `kube_pod_container_resource_limits` |
| OOM kills | `kube_pod_container_status_restarts_total`, `kube_pod_container_status_last_terminated_reason` and `kube_pod_created` (kube-state-metrics), or `container_oom_events_total` (cAdvisor) where it counts more; the memory at the OOM kill from `kube_pod_container_resource_limits` and `kube_pod_container_resource_requests`; its exact time from `kube_pod_container_status_last_terminated_timestamp`, if kube-state-metrics has it |
| No cpu limit (metrics-only mode) | `kube_pod_container_resource_requests` without a cpu limit series |

With ClickHouse the metrics depend on the [preset](#clickhouse). With Datadog they are [those of its Agent](datadog.md#what-sartor-can-tell).

<a id="throttling-not-detected"></a>**Throttling not detected.** When a container has a cpu limit and the metrics source has no usable throttling counters for it, Sartor still recommends, and may lower its cpu, but it warns that throttling was not detected due to lack of signal. If the limit throttles the container, its measured cpu usage is too low, and so is the recommendation. The warning is in:

- the description of every pull request Sartor opens or updates that changes such a container, with the names of the containers. In an open pull request it appears or disappears with the signal the next time Sartor writes the recommendation, even when the values stay the same; during the cooldown, or while the change is below `minChangePercent`, the pull request is only touched when it has [values that are too low](#open-pull-requests),
- `status.lastAnalysis.explanation.containers[].warnings`,
- `status.profileRecommendation.reason`.

It is the same for Prometheus, ClickHouse and Datadog and with either `fitProfileMode`. There is no warning for a container without a cpu limit, which can't be throttled. To get rid of it, provide the metrics above; for the ClickHouse presets `otel` and `signoz`, see [CPU throttling](#clickhouse-throttling).

An OOM kill in a pod that is deleted before the metrics backend scrapes the restart is not seen. See the [API reference](api-reference.md#oom-kills-and-throttling) for the status fields.

<a id="confidence"></a>**Confidence.** Every recommendation gets a score from 0 to 100 that tells how far the usage it was calculated from represents the workload. It starts at 100 and loses points for:

| Reason | When | Points |
|--------|------|--------|
| `ShortHistory` | Usage covers less than 90% of the analysis window | Up to 60, in proportion to what is missing; at least 60 with less than a day of data |
| `ShortHistory` | The window is covered, but usage goes back less than 1.25 times as far, so there is nothing to compare it with | 10 |
| `RecentRollout` | The newest version (without ReplicaSets, the oldest running pod) is younger than 90% of the window, and the window also has usage from before it | Up to 25, less the longer it has run |
| `ShortLivedPods` | At least half of the pods in the window lived for less than an hour | 15 |
| `QuietWindow` | P95 or P99 over the last 30 days is at least 25% above the one in the window, and the recommendation does not cover it | 15 to 55, half a point for each percent |
| `WindowsDisagree` | P95 or P99 in the window is at least 50% above the one over the last 30 days | 10 to 25 |
| `MissingSignals` | The metrics don't tell CPU throttling, OOM kills or the longer usage | 10 for each |
| `MissingSignals` | A query for the longer usage or the age of the pods failed, so nothing is lowered until one succeeds | 51 |

For [jobs](target-kinds.md#jobs) the runs count instead, however long they were ago:

| Reason | When | Points |
|--------|------|--------|
| `FewRuns` | Fewer than five runs were measured from their start until they succeeded | 60 with fewer than three, otherwise 30 |
| `RunsWithoutSamples` | Some of the last runs have no usage | 5 to 60, in proportion |
| `FailedRuns` | Some of the last runs failed | 5 to 40, in proportion |
| `EarlierRunsHigher` | A run in the window before the last ones used at least 25% more than these, and the recommendation does not cover it | 55 |
| `MissingSignals` | CPU throttling, OOM kills, or which runs failed or were not measured can't be read | 10 for each |

The score is about the containers of the workload's spec; injected sidecars don't count. A container without a cpu limit can't be throttled, so nothing is missing for it. Differences below 20m of cpu or 32Mi of memory are ignored, and an analysis window above 20 days is not compared.

From 80 points on the confidence is high, from 50 medium, and below that low. **While it is low, the controller lowers no request or limit**, and doesn't write VPA bounds for a resource it keeps; raises are still written when they reach `minChangePercent`. The `LowConfidence` condition says why, the `Ready` condition (reason `WriteBackSkipped` when nothing was written) and the pull request name the values that stay. A pull request that was opened before keeps its values, but doesn't get lower ones. `apply_recommendations` of the [MCP server](mcp.md) is an explicit request and writes the decreases anyway. That also helps when usage dropped for good, for example after an optimization: the 30 days before keep the confidence low until they are mostly past.

Each analysis runs three more queries. Two of them read the cpu and memory usage of the 30 days as range queries. The backend reads the raw samples of the whole period for them, so with a 7-day window they take about as long as the four usage queries of the window together, up to 1.5 times (measured on Prometheus and VictoriaMetrics with synthetic data, for workloads of 2 to 200 pods). The response has at most 4,320 points for each container, however many pods there are. They are skipped for an analysis window above 20 days. The rollout and the pod lifetimes come from `kube_replicaset_created`, `kube_replicaset_owner` and `kube_pod_created` (kube-state-metrics); without them `RecentRollout` and `ShortLivedPods` don't apply. With ClickHouse one query reads both resources and calculates the percentiles, and which signals are known depends on the [preset](#clickhouse). With Datadog the number of requests is [different](datadog.md#requests), and `RecentRollout` goes by the oldest pod. See the [API reference](api-reference.md#recommendation-confidence) for the status fields.

**Runtime memory caps.** Only the containers of the pod template are read; init containers are ignored. Each container's caps only affect its own recommendation.

| Runtime | Settings | Default overhead |
|---------|----------|------------------|
| Node.js | `--max-old-space-size=N` or `--max-old-space-size N` (MiB) in the command, args or `NODE_OPTIONS` | 25%, at least 64Mi |
| JVM | `-Xmx` with `k`, `m`, `g`, `t` or no suffix (bytes), and `-XX:MaxHeapSize=` in the command, args, `JAVA_TOOL_OPTIONS`, `JDK_JAVA_OPTIONS`, `JAVA_OPTS` or `_JAVA_OPTIONS` | 25%, at least 128Mi |
| Go | `GOMEMLIMIT` (`B`, `KiB`, `MiB`, `GiB`, `TiB` or plain bytes; `off` is no cap) | 10%, at least 32Mi |

When a runtime's cap is set in several places, the one the runtime uses wins: for Node.js the command line over `NODE_OPTIONS`; for the JVM `_JAVA_OPTIONS`, then the command line and `JAVA_OPTS` (the larger value, because start scripts may place either last), then `JDK_JAVA_OPTIONS`, then `JAVA_TOOL_OPTIONS`; within one source the last setting wins. `$(VAR)` references to literal variables are expanded, and options inside `sh -c` scripts are found. Values the controller cannot read, such as a variable set from a ConfigMap or Secret (`valueFrom`, `envFrom`) or a malformed value, are ignored with a warning; detection never fails the analysis. Caps are not read in metrics-only mode, where the pod spec is not available (`policy.runtimeMemoryCap: unavailable`).

**Autoscalers.** HPAs (`autoscaling/v2`) and KEDA ScaledObjects that target the workload are considered; HPAs that target another workload are not. Only cpu and memory `Utilization` targets (Resource and ContainerResource metrics, and KEDA `cpu`/`memory` triggers with `metricType: Utilization`) depend on the request; `AverageValue` targets and other metrics do not. For those targets, `status.scaling.containers[].{cpu,memory}.impact` reports the target, the per-pod usage, the current and recommended utilization, the typical replica count and the replica count the HPA algorithm is estimated to settle at (10% tolerance, within `minReplicas`/`maxReplicas`). When a request is sized per pod (no replica history, competing autoscalers) and the estimated utilization would exceed the target, the request is raised to `usage / target` (`utilizationGuard` step), so a smaller request does not scale the workload out. What a fixed value instead of a percentage would allow is shown in [`status.scaling.conversion`](api-reference.md#fixed-scaling-targets); [`spec.autoscaling`](#autoscalingpolicy) has the settings.

**Write-back.** The values written to Git pass the same LimitRange, and a memory limit is not clamped below its runtime cap floor by the `maxMemory` rail. Every written value is limited to [`maxChangePercent`](#how-far-one-change-goes) of the live one, 50% by default. A limit is only introduced where the workload has none when the LimitRange requires one. A container with an `OOMHistory` or `CPUThrottling` guard is skipped as a whole when a rail, `maxChangePercent` or the LimitRange would take its protected values below the current ones; the other containers are still written. The `Ready` condition and the pull request name the skipped containers and why, with the reason `WriteBackSkipped` when nothing was written. The pull request description lists the applied policy and, per container, the guards that changed a value and the warnings.

**When Git and the running workload differ,** for example because a change in Git isn't rolled out yet, the tables of a pull request still compare with what is running. The description names each value that it changes in Git and that isn't what is running, with both values, and warns when one goes down.

<a id="higher-values-in-git"></a>**Higher values in Git stay.** When Git has a higher request or limit than what is running, somebody may just have raised it, and the cluster doesn't have it yet. Sartor then doesn't lower that value:

- **Each value counts on its own:** the cpu and memory request and limit of each container. Sartor still changes the others, and raises are written as always. If a limit stays out of Git or would be too low for a request that stays, it stays too, so that a request is never above its limit. An optional bound or scaling target that belongs to a value that stays isn't changed either.
- **Where it says so:** the `Ready` condition, the [`HigherInGit` condition](api-reference.md), `keptInGit` in [API v2](api-v2.md), the description of the pull request, and `warning` after `apply_recommendations`. They name the value, the one in Git and the one that is running. A plan of `apply_recommendations` doesn't read Git, so it still lists such a value. When nothing else is left to change, no pull request is opened, and the reason of `Ready` is `WriteBackSkipped`. The same goes for a rest below `minChangePercent`, unless somebody asked for the change.
- **Open pull requests:** if one lowers such a value, for example because somebody raised it in Git later, the next analysis sets it back to what the base branch has. This also happens during the cooldown. If the pull request replaced a scaling target because of a request that goes back, the target goes back too. A target that somebody deleted there, or that can't be read there, stays as it is, and the request goes back all the same. Values that somebody else changed in the pull request stay as they are.
- **After a change without Git:** when the [agent](agent.md) gives the pods other values than the workload itself has, Git is compared with the workload, not with the pods. So a pull request can bring the lowered values to Git, and a value that somebody raises in Git above the workload's own still stays.
- **Until when:** once the workload runs with the value from Git, Sartor can lower it again.
- **If Git can't be read,** nothing is written, and the conditions keep what was known last.

If a cluster never follows Git, for example because nothing deploys from that repository, such values would stay forever. Turn the rule off there with `prSettings.keepHigherGitValues: false` in the Atelier, or `keepHigherGitValues: false` in the `settings` of a [policy](policies.md). Sartor then compares only with what is running, and can lower a value in Git although the table shows a higher one. [Fixes for alerts](alerts.md) never lower anything, with either setting.

<a id="open-pull-requests"></a>**Open pull requests.** A workload can need more after Sartor opened a pull request that lowers its values, and merging it would then make things worse. The next analysis therefore adds a commit that raises those values:

- **When:** the value that Sartor would write now is at least 10% above the one in the pull request. Smaller differences are left alone, because the usage always moves a little, and each correction is a commit. If either the request or the limit is that much too low, both are raised, so they still fit together. For a container that ran out of memory or was throttled, any value below the live one counts.
- **To what:** the value that Sartor would write now, so `maxChangePercent`, the guardrails and the LimitRange apply. That can be less than, equal to or more than the live value. A container that ran short gets at least its live values.
- **When it isn't known:** after a failed query that leaves it open whether a container was OOM-killed, Sartor writes nothing new for the workload until the OOM kills can be read again, also when an OOM kill of another container is known. An open pull request isn't changed, closed or commented on, and no new one is opened. Requests for approval and approvals stay, and what was approved is still written, with exactly the approved values. The `Ready` condition is `False` with the reason `SignalsUnavailable`.
- **No waiting:** it also happens during the cooldown and below `minChangePercent`, and doesn't start the cooldown again. It doesn't happen for workloads that are paused, ignored or not written to Git.

The `Ready` condition and the pull request description name the raised values. Sartor doesn't close the pull request. When nothing is left to change, or only less than `minChangePercent`, both say that it can be closed. Requests, limits and scaling targets of other containers and workloads stay as they are.

Commits other people pushed to the branch are kept: Sartor commits on top of them, and only raises values that are still the ones it wrote. A low value that somebody else changed, or that was written before Sartor kept [change records](api-reference.md#change-records), is only reported. The correction needs an analysis, so a pull request merged before the next one is not corrected. While a pull request has a [fix for an alert](alerts.md), Sartor lowers nothing in it, and what Git's base branch or the running workload has more of is set back.

**What to check yourself:** some low values stay in the pull request, and Sartor names them with the reason in the `Ready` condition. They are also in the condition `PRNeedsCheck`, which is only there while there is something to check, and in `pullRequest.warning` of [API v2](api-v2.md). These are:

- Values that somebody else changed.
- A cpu request that the pull request lowers while its [scaling target can't be compared with Git](api-reference.md#fixed-scaling-targets), for example because the target is different there. Sartor can't tell then how much cpu the workload needs, so it doesn't raise the request. It does so once the target is the same again.

**Upgrading.** The defaults change recommendations of existing Tailorings: memory limits now equal memory requests (requests rise to the former limit), and no cpu limit is recommended. To keep limits above requests, set `limits.memory: request-plus-headroom`; to keep recommending cpu limits, set `limits.cpu: limit-ratio`. Workloads whose [confidence](#confidence) is low are not made smaller anymore until it rises.

The controller needs `get`, `list` and `watch` on `limitranges` (included in the generated ClusterRole).

## Tailoring

The `Tailoring` resource is namespace-scoped and defines per-workload optimization.

### Spec Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `target` | TargetRef | Yes | Workload to optimize |
| `fitProfileRef` | FitProfileRef | Yes | FitProfile with the recommendation strategy and its parameters |
| `fitProfileMode` | string | No | `recommend` (default) or `auto`, see [FitProfile recommendation](#fitprofile-recommendation) |
| `fitProfileMinConfidence` | int (0-100) | No | Confidence from which `fitProfileMode: auto` uses the recommended settings (default 80) |
| `writeBack` | WriteBackConfig | Yes | GitOps configuration |
| `analysisWindow` | [Duration](#durations) | No | Time window for metrics (default from Atelier) |
| `paused` | bool | No | Dry-run mode (no PRs created) |
| `autoscaling` | [AutoscalingPolicy](#autoscalingpolicy) | No | Whether the targets of an HPA or ScaledObject become fixed values |
| `excludeContainers` | []string | No | Containers that get no recommendation and are never written to Git, such as sidecars |
| `recommendationPolicy` | RecommendationPolicy | No | Overrides fields of the Atelier's `recommendationPolicy` for this workload |

### TargetRef

```yaml
target:
  apiVersion: apps/v1  # Default. Required for other kinds than the three below
  kind: Deployment     # Deployment, StatefulSet, DaemonSet, or another target kind
  name: my-app
  component: ""        # Part of the workload, for kinds that run several
  namespace: my-namespace  # Optional: defaults to the Tailoring's namespace; used in queries and write-back
  cluster: my-cluster      # Required when the Atelier sets prometheus.clusterLabel, metricsSource.clickhouse.clusterAttribute or metricsSource.datadog.clusterTag
```

Besides Deployments, StatefulSets and DaemonSets, a Tailoring can target the resources of operators, such as a `Rollout` or a `RabbitmqCluster`. See [Target kinds](target-kinds.md) for the kinds, for `component`, and for adding your own.

### AutoscalingPolicy

> [!IMPORTANT]
> **Upgrading:** the version before only showed what these settings would do. If you set one of them there, it takes effect now: Sartor opens pull requests that change scaling targets with `convert`, and can recommend a higher cpu request for a workload with a fixed cpu target. To prevent that, remove the settings, or use `keep`, before you upgrade.

| Field | Default | Description |
|-------|---------|-------------|
| `utilizationTargets` | `keep` | `keep`: the percentage stays, and requests are sized for it. `convert`: the percentage is replaced with the amount it stands for, so that a lower request doesn't make the workload scale earlier. **This can raise the recommendation**, see [below](#converting-can-recommend-more) |
| `cpuRequestFloor` | `scalingPoint` | For workloads with a fixed cpu target. `scalingPoint`: the cpu request doesn't go below the usage at which pods are added, but it is never raised for it. `usage`: the cpu request is sized from the usage only |
| `forecast` | `off` | `show`: forecast the cpu load of a workload that KEDA scales, and show whether that could start pods early enough. Nothing scales on it. `write`: also let KEDA [scale on it](#scaling-on-the-forecast), through a pull request |

A [policy](policies.md) can set them for many workloads.

By default nothing is converted, and [`status.scaling.conversion`](api-reference.md#fixed-scaling-targets) and the API v2 only show what would be.

#### Converting targets

With `convert`, a pull request replaces the percentage with the fixed value and changes the requests and limits **in the same commit**. It has a section with the target before and after. This is how it stays safe:

- **Only what is certain is converted.** The target in Git has to be the one in the cluster, and the request that the percentage refers to has to match the numbers of the autoscaler. Otherwise [`targets[]`](api-reference.md#fixed-scaling-targets) says why not.
- **`notConvertible`:** the workload is sized as with `keep`. `waiting`: its request isn't lowered until the target can be converted, because that would change when pods are added. It can still be raised.
- **The target and the requests can go live one after the other,** for example when they are in two files or applications. Neither order adds pods later than now. With only the requests, there are more pods than usual, and with only the target, nothing changes.
- **A target is only converted together with a lower request** of the resource. As always, a pull request needs a change of at least `minChangePercent`, 20% by default. With a cpu target of 80% or more and `cpuRequestFloor: scalingPoint`, the request can't go down that much, so usually nothing happens.
- **After the merge,** Sartor checks that the requests and the targets are live before the [verification](api-reference.md#verification-after-the-merge) starts. The condition `AutoscalerNotUpdated` warns when only the requests are.
- **What people change stays.** When somebody edits the target in the open pull request, Sartor writes nothing to it any more, and `Ready` has the reason `ScalingTargetEdited`. Merge or close it then, or set the target back. An autoscaler that is edited in the cluster has to be the same in Git again before anything is converted.

**The open pull request counts too.** A target is only converted when it is also on the branch of the pull request, under the same name. When you add the autoscaler to the target branch while a pull request is open, its branch doesn't have it yet. The workload is then sized as with `keep`, and the message of the target names the pull request. Update its branch from the target branch, or merge or close it. Sartor doesn't update the branch itself. When a target is already converted there and the autoscaler is then removed, renamed or moved to another file, the pull request gets the percentage back, in the file where it was changed.

A ScaledObject is changed itself, not the HPA that KEDA makes from it.

#### The file of the autoscaler

Without a setting, Sartor looks for the HPA or ScaledObject in the file at `writeBack.path`. When it is somewhere else, say so. For a workload without a Tailoring, the same field is in the `writeBack` of its [override](policies.md).

```yaml
writeBack:
  type: raw
  repository: "org/repo"
  path: "apps/my-app/deployment.yaml"
  autoscaler:
    path: "apps/my-app/hpa.yaml"
```

For Helm values, also in a Flux `HelmRelease`, `helmValuePath` is the path of the list of `metrics` or `triggers`. `path` can be left out when it is the same file:

```yaml
writeBack:
  type: helm
  repository: "org/repo"
  path: "apps/my-app/values.yaml"
  helmValuePath: "app.resources"
  autoscaler:
    helmValuePath: "autoscaling.metrics"
```

Sartor doesn't guess: when it doesn't find the target there, or can't change it, the workload is sized as with `keep`, and `reason` and `message` of the target say what to do. The file must not be used by another workload, namespace or cluster with other requests, because it would get the same target. Sartor finds other workloads that it knows with the same `autoscaler`, but not ones that it doesn't manage.

#### Charts that only take a percentage

Many charts have a value such as `autoscaling.targetCPUUtilizationPercentage` and no place for a fixed value. Those targets stay as they are, with the reason `PercentageOnly`. To convert them, let the chart take the whole list, and keep the percentage for those who don't set it:

```yaml
# templates/hpa.yaml
  metrics:
    {{- with .Values.autoscaling.metrics }}
    {{- toYaml . | nindent 4 }}
    {{- else }}
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: {{ .Values.autoscaling.targetCPUUtilizationPercentage }}
    {{- end }}
```

Then set `autoscaling.metrics` in the values to the list with the current percentage, and `writeBack.autoscaler.helmValuePath` to `autoscaling.metrics`.

#### Going back

1. Set `utilizationTargets` to `keep`, or remove it. With `convert`, Sartor would propose the change again.
2. An open pull request gets the percentage back with the next analysis, and requests that fit it.
3. After a merge, revert the pull request, which restores the percentage and the requests together. Or set the percentage by hand. It refers to the current request, so for the same scaling it is the fixed value divided by the request.

A target that stays fixed keeps working with `keep`. Limits still leave room above it, but the cpu request can go below it again, unless you set `cpuRequestFloor: scalingPoint`.

#### Converting can recommend more

`convert` is for workloads that shouldn't scale earlier because of a lower request. It isn't always the way to save more. With the default `cpuRequestFloor: scalingPoint`, the cpu request doesn't go below the usage at which pods are added. `keep` has no such limit: it can go lower, but then pods are added earlier. Nearly idle workloads therefore often save less with `convert`. For example, with a target of 60% and 70%:

| Request now | Target | Pods are added at | `keep` recommends | and adds pods at | `convert` recommends | and adds pods at |
|-------------|--------|-------------------|-------------------|------------------|----------------------|------------------|
| `1000m` | 60% | `600m` | `201m` | `121m` | `600m` | `600m` |
| `500m` | 70% | `350m` | `258m` | `181m` | `350m` | `350m` |

**Workloads that were sized with `keep` before:** an open pull request gets the new values, so it can go from `258m` up to `350m` in the example. A merged one isn't undone. When `500m` was lowered to `258m`, pods are added at `181m` since then, and that is what `convert` fixes. To get the earlier scaling back, raise the request first, or set the fixed value by hand. A single container can get a higher request when a target is for the whole pod, but the pod doesn't.

Compare `containers` and `savings` in `autoscaling` of the workload with its recommendation and savings before you turn it on. `cpuRequestFloor: usage` allows a lower request with the same scaling, but pods can then use more cpu than they are guaranteed before others are added.

#### Forecasting the load

An autoscaler adds pods when the load is already there, and new pods take minutes to be ready. If the load rises at the same time every day or week, a forecast could start them earlier. With `forecast: show`, Sartor makes such a forecast and tests it, so you can see whether it would help. It never changes how a workload scales. With `forecast: write` it also lets KEDA scale on it, see [below](#scaling-on-the-forecast).

It works for workloads in clusters with an [agent](agent.md), on a server with `--enable-analysis`. Turn it on in the Tailoring, or for many workloads with a [policy](policies.md):

```json
{"priority": 50, "scope": {"include": [{"clusters": ["prod-*"]}]}, "settings": {"autoscaling": {"forecast": "show"}}}
```

- **Every hour** Sartor forecasts the cpu usage of all pods together for the next 24 hours, and how many pods that needs.
- **Once a day** it goes through the last week, and compares what would have happened with and without the forecast: in how many minutes there were too few pods, and how many pod hours it took.

The [API v2](api-v2.md) shows the result in `autoscaling.forecast` of a workload, with these states:

| `state` | Meaning |
|---------|---------|
| `checking` | It was just turned on |
| `waiting` | Something is missing for now, such as two weeks of cpu usage. `reasons` says what |
| `ready` | The forecast would have helped, and kept the limits |
| `notGoodEnough` | It wouldn't have helped, or didn't keep the limits |
| `paused` | It was `ready` before, and is now far above a limit, or doesn't help any more |
| `notCovered` | The workload can't have a forecast, see below |

**`ready`** needs all of these, tested on the last week:

- Without the forecast there were too few pods for at least 30 minutes, and with it for at least a quarter less.
- The forecast was off by at most 20% on average, and needed at most 15% more pod hours. The guardrails `maxForecastErrorPercent` and `maxForecastExtraPodHoursPercent` of a policy change these limits.
- The load repeats every day or every week.

A forecast that is `ready` stays so for small changes. It becomes `paused` when it is **more than 10 percentage points above a limit**, so by default above 30% error or above 25% more pod hours. It is `ready` again when it passes everything.

**Not covered** are:

- Workloads without a ScaledObject, also those with a HorizontalPodAutoscaler of their own, and those with several autoscalers
- ScaledObjects without a cpu trigger, with a formula in `scalingModifiers`, or that are paused
- ScaledObjects that can scale to zero. `minReplicaCount` has to be set to at least 1, because KEDA's default is 0, and `idleReplicaCount` must not be set
- Containers that are throttled or run out of memory, because their usage doesn't show what they need
- Pods that take more than about an hour to be ready

**How early pods have to start** is measured by the agent with [`--measure-pod-starts`](agent.md#start-times-of-pods). Until then, or with fewer than 5 starts in 30 days, Sartor assumes 15 minutes.

**Metrics:** a workload needs two weeks of cpu usage, and three are better, so keep at least 21 days in Prometheus. Prometheus keeps 15 days by default. The first forecast reads up to three weeks in three queries. After that, each hour needs one query for the last hour, and each daily test another one for the third week. The server keeps two weeks of usage in memory, 16 KiB for each workload, so after a restart it reads them again. A test takes about half a second of cpu time. The server tests one workload of a cluster at a time, so 2,000 workloads take about 15 minutes a day.

**While there isn't enough usage yet,** Sartor looks every hour whether it is there now, for example because you corrected the cluster label or connected another Prometheus. That takes one query for one hour of usage. How many days there are is counted once a day.

**When the usage can't be read,** the last forecast stays for up to a day. A change of the clocks can make the forecast worse for up to two weeks, when the times of the load move with it.

#### Scaling on the forecast

With `forecast: write`, Sartor also lets KEDA scale on the forecast. It can only add pods: pods start before the load arrives, and the other triggers scale as before. It needs write-back to Git and an agent that answers KEDA (see [agent](agent.md#answering-keda-with-the-forecast)).

Once the forecast is `ready`, a pull request adds a trigger named `sartor-forecast` to the ScaledObject, at the end of its triggers. Each workload has at most one pull request: the trigger goes into the open one that changes its requests, and gets one of its own only when none is open. The other triggers stay as they are. The trigger reads how many pods are needed, and that is always at least 1. With KEDA 2.17 or newer, and when all other triggers are for cpu or memory, the pull request also adds a fallback with `minReplicaCount` pods, so that KEDA scales down to the minimum when the agent doesn't answer. In Helm values Sartor adds no fallback, because the chart decides. If the forecast stops being `ready`, the trigger stays, and the agent answers 1 pod until it is `ready` again, which leaves the decision to the other triggers.

Turning the mode back to `show` or `off` makes Sartor propose taking the trigger, with its fallback, out again. If somebody has changed the fallback, it stays, and the pull request says so: **KEDA 2.17 and newer refuse a ScaledObject with a fallback when all its triggers are for cpu or memory.** So when you take the trigger out by hand, take the fallback out too. If somebody takes the trigger out of Git by hand, Sartor doesn't add it again until the mode goes through `show` or `off` and back to `write`, also while the cluster still has it. A paused Tailoring keeps the trigger as it is.

**When something is down,** the agent answers from the last forecast it stored, for up to a day, and after that 1 pod. The server doesn't have to be reachable for that. If the agent is down and there is a fallback, KEDA uses it after a few failed reads, and only the other triggers scale. Without a fallback, the other triggers still add pods, but nothing scales down until the agent answers again. If KEDA is down, pods are added on the cpu trigger alone, and nothing scales down.

The [API v2](api-v2.md) shows in `autoscaling.forecast.trigger` how far the trigger is, what the agent answers KEDA now, and when KEDA last read it. After the merge it is `starting` with the reason `NotDeployed`, until the change is applied to the cluster. `leftOver` means that the mode is `show` but the ScaledObject still has the trigger, and the reason says how far taking it out is, or what prevents it; with `off` the API shows nothing about the forecast, also while the trigger is still there. `fallbackSupported` says whether KEDA is new enough for a fallback. `notRead` means that the ScaledObject has the trigger but KEDA doesn't reach the agent. It takes about 10 minutes until that shows.

**The order of updates** before you turn on `forecast: write`:

1. **KEDA to 2.17 or newer**, in every cluster. An older one works, but has no fallback, so nothing scales down while the agent is away.
2. **The server**, then **the agents**, as [always](agent.md#operation), and turn on [answering KEDA](agent.md#answering-keda-with-the-forecast) in the agents.
3. **`forecast: write`**, for a few workloads first.

**With a policy that requires [approvals](policies.md#approvals)**, Sartor doesn't write the trigger or its fallback (`NeedsApproval`), because nobody can approve them yet. It doesn't take them out either, also not with `forecast: off` or after a downgrade of KEDA. So before you downgrade KEDA below 2.17 there, take the fallback out by hand. **The same is true when an agent applies the changes of a workload [without Git](policies.md#changes-without-git),** also when no policy asks for approvals: Sartor doesn't write the trigger then, and `message` says so.

Before going back to an agent that can't answer KEDA, set the mode to `show` and merge the pull requests that take the trigger out. With the trigger still there, KEDA treats it like an agent that is away.

**KEDA before 2.17** scales to a fallback after a single failed read, however much load there is. So with such a version, Sartor adds no fallback, and doesn't add the trigger to a ScaledObject that has one (`KedaTooOld`). **On KEDA 2.14 to 2.16, pods are therefore added but not removed while the agent is away.** They are removed again once it answers. After an update of KEDA it adds the fallback; after a downgrade it proposes taking its fallback out, or the trigger when the fallback is somebody else's. Where a policy requires approvals, it proposes neither, so take the fallback out by hand right away. If you close that pull request, a new one comes a day after Sartor's last commit, or after the cooldown if that is shorter, because the fallback can remove needed pods; the label `sartor-ignore` stops that. If an older pull request of the workload is open that doesn't have the trigger yet, Sartor waits until it is merged or closed (`OpenPullRequest`), and the fallback stays until then, so merge or close that one soon. Sartor reads the version from the labels of the autoscalers that KEDA makes, and treats an unknown one as old. KEDA 2.14 is the oldest version that is tested.

**Scaling to zero.** A ScaledObject that can scale to zero gets no trigger. If you set `minReplicaCount: 0` or `idleReplicaCount` later, while the trigger is there, the workload no longer scales to zero, because KEDA sees a trigger that is always active. This keeps the pods while there is load: KEDA doesn't look at cpu and memory triggers for that. To scale to zero again, take the trigger out first.

**One file for several clusters or namespaces.** All of them get the trigger with the file, also those with `forecast: off` or `show`. So Sartor adds it only when it is right for every Tailoring with this file: each agent answers KEDA at the same address, which they have when they run in the same namespace, and the ScaledObject has the same namespace and name everywhere. The oldest KEDA decides about the fallback. Otherwise the reason is `SharedFile`, and the message says which cluster is missing what. A trigger that is already there stays while an agent is missing. Sartor proposes taking it out when another namespace would get the forecast of this one, and when no Tailoring has `forecast: write` any more. Sartor doesn't know about clusters and namespaces without a Tailoring, or whose Tailoring has no `writeBack`. **If KEDA is older than 2.17 in such a cluster, the fallback can remove pods that are needed there,** as soon as one read fails. So update KEDA there before you turn on `forecast: write` for that file. In one cluster, the agent notices a second ScaledObject that reads the same forecast, and gives it to neither.

Take the trigger out before uninstalling Sartor, and before removing the agent's service that it reads from, or KEDA keeps asking an address that isn't there.

### WriteBackConfig

```yaml
writeBack:
  type: raw  # raw, helm, kustomize, flux-helmrelease, flux-kustomization
  repository: "org/repo"
  path: "apps/my-app/deployment.yaml"
  branch: "main"
```

`repository` can be written as `org/repo`, as a URL (`https://github.com/org/repo`, with or without the scheme and `.git`) or as an SSH address (`git@github.com:org/repo.git`). Requests always go to the Atelier's Git provider with its credentials, so a repository on another host is rejected: with `gitProvider.baseURL` set, URLs must use that host. GitHub repositories are exactly `org/repo`; GitLab projects can be in subgroups, such as `group/subgroup/project`.

`type` depends on the file that `path` names:

| `type` | File |
|--------|------|
| `raw` | The manifest of the workload |
| `helm` | A Helm values file, also one that Argo CD uses with `valueFiles` |
| `kustomize` | A patch file of a kustomize overlay |
| [`flux-helmrelease`](#flux-helmrelease) | A Flux `HelmRelease` with `spec.values`, or a ConfigMap that it reads with `valuesFrom` |
| [`flux-kustomization`](#flux-kustomization) | A Flux `Kustomization` with `spec.patches` |

With Flux, the first three types also work for files that Flux only passes on, such as a manifest in the `path` of a Flux `Kustomization`, or a values file that a `configMapGenerator` or `valuesFiles` reads.

A value that comes from a variable, such as `cpu: ${CPU}` with `spec.postBuild` of Flux, is not replaced with any `type`, because the file would no longer follow the variable. The `Ready` condition names the value. Variables in other places of the file don't matter.

#### Encrypted files

Sartor never changes a file with values encrypted by [SOPS](https://getsops.io/), with any `type`. The same applies to an encrypted text in the file that has the values, such as a key of a ConfigMap. An encrypted value can't be replaced without the key, and SOPS also protects the readable values and all other documents of the file with a checksum. The `Ready` and `PRCreated` conditions are then `False` with reason `WriteBackFailed`. Keep `resources` in a file that isn't encrypted, for example a second values file. This also applies to files made with `--mac-only-encrypted`.

**Upgrading.** Earlier versions changed such files, which `sops` then may not decrypt. Close pull requests that Sartor opened for them, and restore files from before a merged one.

#### Helm write-back

With `type: helm`, `path` is a values file and `helmValuePath` is the path of the `resources` section in it:

```yaml
writeBack:
  type: helm
  repository: "org/repo"
  path: "apps/my-app/values.yaml"
  helmValuePath: "app.resources"
excludeContainers: ["agent"]  # every container except the one helmValuePath configures
```

If the path goes through a list, select the item by its name: `nodeSets[name=data].resources`. The item must exist.

`helmValuePath` holds the values of one container, so Sartor writes only when exactly one container of the workload is not in `spec.excludeContainers`. Otherwise it does not contact Git and sets the `Ready` and `PRCreated` conditions to `False` with reason `WriteBackFailed` and a message that names the containers. Containers without usage samples count too, because the only recommendation could then belong to the wrong container. Init containers do not count, except native sidecars with `includeInitContainers`. With `--workload-source=metrics`, containers injected into the pods count as well. MCP `apply_recommendations` counts every container in the last analysis, which can include injected ones or ones that were removed or renamed during the analysis window. Raw and Kustomize write-back find each container by name and are not limited to one.

##### Several containers

Instead of `helmValuePath`, `containers` gives the path for each container. It works for `helm` and `flux-helmrelease`:

```yaml
writeBack:
  type: helm
  repository: "org/repo"
  path: "apps/my-app/values.yaml"
  containers:
    - name: app
      valuePath: "app.resources"
    - name: proxy
      valuePath: "proxy.resources"
```

- Every container that gets a new value needs a path. Without one, nothing is written and the condition names the container: add its path, or list it in `spec.excludeContainers`. Native sidecars with `includeInitContainers` need one too.
- Two containers can't have the same path.
- A missing `resources` section is added when the part above it exists: for `proxy.resources`, the file must have `proxy`. This guards against misspelled paths. The pull request asks you to check that the chart reads a path that is new.

**Upgrading.** Earlier versions did not check this and could write one container's values into another container's `resources`. After an upgrade, Helm Tailorings of workloads with several containers open no pull requests until the other containers are excluded. Close pull requests that Sartor opened for them earlier instead of merging them, because a later commit to the same pull request does not remove a limit that belongs to another container. Compare values that were already merged with the container they are meant for.

#### Flux HelmRelease

`type: flux-helmrelease` changes the values in the file of a [HelmRelease](https://fluxcd.io/flux/components/helm/helmreleases/). `helmValuePath` or [`containers`](#several-containers) start below `spec.values`:

```yaml
writeBack:
  type: flux-helmrelease
  repository: "org/repo"
  path: "apps/my-app/release.yaml"
  helmValuePath: "app.resources"  # spec.values.app.resources
  flux:
    name: my-app       # only needed when the file has several HelmReleases
    namespace: my-app  # only needed when several have this name
```

When the HelmRelease gets its values with `valuesFrom`, name the ConfigMap. `path` is then the file with that ConfigMap, and the paths start at the top of its values:

```yaml
writeBack:
  type: flux-helmrelease
  repository: "org/repo"
  path: "apps/my-app/values-configmap.yaml"
  helmValuePath: "app.resources"
  flux:
    valuesConfigMap:
      name: my-app-values
      key: values.yaml  # default
```

- Only the values change. Comments, formatting and the other documents of the file stay as they are, also inside the text of a ConfigMap.
- A Secret is never changed, and neither is an immutable ConfigMap, a value in `binaryData`, or a value behind a YAML anchor, alias or merge key.
- Nothing is written when the change would have no effect. Flux merges `valuesFrom` in order, then `spec.values`, then the entries with `targetPath`, and the last one wins. Sartor checks this for everything that is in the file. For sources outside of the file, the pull request says what to check.
- `spec.postRenderers` that change `resources` are named in the pull request.
- Flux upgrades a release soon after a change of its ConfigMap only when the ConfigMap has the label `reconcile.fluxcd.io/watch: Enabled`. Otherwise it does so at the next `spec.interval` of the HelmRelease.
- The API versions `v2`, `v2beta2` and `v2beta1` are known.

#### Flux Kustomization

`type: flux-kustomization` changes `spec.patches` of a [Flux Kustomization](https://fluxcd.io/flux/components/kustomize/kustomizations/#patches). Use it when several clusters share a base and each has its own patches. It is not for a `kustomization.yaml` file, which has the API group `kustomize.config.k8s.io`.

```yaml
writeBack:
  type: flux-kustomization
  repository: "org/repo"
  path: "clusters/production/apps.yaml"
  flux:
    name: apps  # only needed when the file has several Kustomizations
```

- The values are changed in the patch that is only for this workload, whether it is a strategic merge patch or a JSON patch (RFC 6902).
- When there is none, or when a later patch for more workloads would win, Sartor adds a new patch at the end. Patches for several workloads are never changed.
- The target of a new patch has the namespace `my-app|default` for a workload in `my-app`. kustomize takes `default` for a manifest that names no namespace, and a target that doesn't match has no effect and gives no error. With `spec.targetNamespace`, the target has no namespace.
- With `apiVersion: kustomize.toolkit.fluxcd.io/v1beta2`, nothing is written when `spec.patchesJson6902` changes `resources`, because it is applied after `spec.patches`.
- A JSON patch names a container by its index. When the workload has several containers, Sartor only changes such a patch if a `test` operation on the name shows which container it is for. Otherwise it adds a new patch, which names the container.

#### Custom resources

For a [target kind](target-kinds.md) with a definition, Raw, Kustomize and `flux-kustomization` write-back find the resource by its API group, kind and name, and change the values where the definition says they are. For a component, that is a part of the resource, so the Tailorings of several components can use the same file.

- When the file sets no resources for a container, Sartor also writes the values it runs with now. An operator's defaults for the other values would no longer apply otherwise.
- New fields are added to the text of the file. Comments and formatting stay.
- Nothing is written, and the `Ready` condition says why, when there are YAML anchors, aliases or merge keys on the way to a value, two documents match, the API version is not one of the definition, the component or container is missing, the request would be above the limit in the file, or the change would also change another container.
- A container that is not in a list of the file is added only when the operator completes it, as ECK and the CloudNativePG `Pooler` do. A Kustomize patch gets no new list items.
- A `Rollout` with `workloadRef` can only be written when the Deployment is in the same file.
- A Kustomize patch doesn't show whether its base has an override that wins, for example `spec.override` of a `RabbitmqCluster`. The pull request says so.

#### Native sidecars and init containers

The status reports native sidecars (init containers with `restartPolicy: Always`) and other init containers next to the other containers, with their current values and, when there is usage, a recommendation. `role` is `Sidecar` or `Init`. By default they are not written to Git and don't count in the savings.

```yaml
writeBack:
  type: raw
  repository: "org/repo"
  path: "apps/my-app/deployment.yaml"
  includeInitContainers: true  # also write the values of native sidecars
```

- With `includeInitContainers: true`, native sidecars are sized, protected and written like the other containers, and count in the savings. `excludeContainers` can leave out single ones.
- Init containers that end before the others start are never written. Their usage is not measured per run yet, so a value could be too low to start the pod.
- With `--workload-source=metrics`, init containers are not known, and the setting has no effect.

### FitProfile recommendation

Every analysis classifies how the workload uses cpu and memory and records in `status.profileRecommendation` which strategy settings suit that pattern, how certain it is, and why. The patterns and their settings are described in [Choosing a strategy](recommendation-strategies.md#choosing-a-strategy). By default this is only information: `fitProfileRef` decides how the workload is sized.

With `fitProfileMode: auto` the analysis uses the recommended settings instead of the FitProfile's:

```yaml
spec:
  fitProfileRef:
    name: balanced            # still required: the fallback
  fitProfileMode: auto
  fitProfileMinConfidence: 80
```

- They are used only when the confidence is at least `fitProfileMinConfidence` and the analysis before recommended the same settings, so one unusual analysis changes nothing. In any other case the analysis uses the FitProfile, also when a pattern that was applied becomes uncertain.
- When the FitProfile already has about these settings, it stays in use with all its parameters.
- `maxChangePercent` and `safetyRailsOverride` of the FitProfile stay in force, and so do the Atelier's safety rails, the recommendation policy and all [guards](#recommendationpolicy): a container that was OOM-killed or throttled is not made smaller, and nothing is lowered while the [confidence in the recommendation](#confidence) is low.
- When the FitProfile is missing or invalid, nothing is applied, because its limits are not known.
- When settings are applied, `status.profileRecommendation.applied` is `true`, the `FitProfileResolved` condition has the reason `RecommendedProfileApplied`, and the pull request says which strategy was used and why.
- Sartor never creates or changes FitProfile objects. `status.profileRecommendation.fitProfileRef` names an existing one with about the recommended settings, when there is one in the namespace of the Tailoring or of its `fitProfileRef`. FitProfiles with a `safetyRailsOverride` are not suggested; of several, the one with the highest `priority` is.

A change of these fields takes effect at the next scheduled analysis.

This confidence is about the pattern. It is separate from the [confidence in the recommendation](#confidence), which tells whether the analysis window represents the workload. It is 15 points lower for each signal that is not known for a container: OOM kills and cpu throttling (see the [metrics they need](#recommendationpolicy)). When both are missing it stays below the default threshold of 80. Unknown throttling alone doesn't stop `auto`, so the reason then says that [throttling was not detected](#throttling-not-detected).

**Cost.** The pattern needs the usage history of the analysis window, at most the last 28 days, at a 5m resolution: two more range queries per analysis (cpu and memory for all containers of the workload). They are shared with the `dsp` and `arima` strategies when those read the same range, and left out when OOM kills, throttling or an HPA already decide the pattern. When they fail, the pattern is `unknown` and the analysis continues.

## Status Fields

### AtelierStatus

- `metricsSourceType`, `metricsSourceConnected`, `lastMetricsSourceCheck`: Metrics backend in use and its connection status; also the `MetricsSourceConnected` condition
- `prometheusConnected`: Connection status (only when Prometheus is the metrics backend)
- `gitProviderConnected`: Connection status
- `argoCDConnected`: Connection status (if enabled)
- `openCostConnected`: Connection status (if enabled)
- `managedTailorings`: Count of active Tailorings
- `targetKinds`: The kinds that Tailorings can target besides Deployment, StatefulSet and DaemonSet, and whether the cluster has them and Sartor may read them (see [Target kinds](target-kinds.md#configuration)); also the `TargetKindsAvailable` condition
- `conditions`: Kubernetes conditions

### TailoringStatus

- `observedTarget`: The workload this status describes; its results don't count for another one (see [Changing the target](api-reference.md#changing-the-target))
- `targetFound`: Whether target workload exists
- `podSource`: What creates the pods of a [target kind](target-kinds.md) with a definition, such as the StatefulSet of an operator; unset for a Deployment, StatefulSet or DaemonSet
- `vpaDetected`: Whether VPA is managing the workload
- `gitOps`: Which GitOps tools deploy the workload, and why a merge may not reach it (see [below](#who-deploys-a-workload))
- `argoCDApp`: Name of the Argo CD Application in `gitOps`, if there is one
- `autoscalers`: HPAs, VPAs and KEDA ScaledObjects that target the workload, with their replica bounds, Utilization targets and other metrics
- `scaling`: How the recommendation was combined with the autoscalers: expected replica range, requests sized for HPA Utilization targets, spiky usage with recommended VPA bounds, conflicts and a short reason (see the [API reference](api-reference.md#scaling-summary))
- `provisioning`: Whether the workload has too much or too little cpu and memory: `underProvisioned`, `overProvisioned`, `ok` or `unknown` (see the [API reference](api-reference.md#oom-kills-and-throttling))
- `profileRecommendation`: The usage pattern and the strategy settings that suit it (see [FitProfile recommendation](#fitprofile-recommendation) and the [API reference](api-reference.md#profile-recommendation))
- `oomKilledContainers`: Containers whose last termination was an OOM kill (metrics-only mode)
- `consecutiveFailures`: Failed analyses in a row; drives the retry backoff
- `nextAnalysisTime`: When the next analysis is scheduled
- `lastAnalysis`: Latest analysis results
  - `lastAnalysis.replicas`: Desired replica count of the target at analysis time, from kube-state-metrics; unset when not reported (see the [API reference](api-reference.md#tailoring-status-fields))
  - `lastAnalysis.podSecondsPerDay`, `lastAnalysis.runs`: For [jobs](target-kinds.md#jobs), how long their pods run per day and which runs were looked at
  - `lastAnalysis.explanation.policy`, `.limitRange`, `.containers[].guards`, `.containers[].warnings`, `.containers[].runtimeMemoryCaps`: The applied [recommendation policy](#recommendationpolicy), the LimitRange constraints, and per container the guards, warnings and runtime caps
  - `lastAnalysis.signals`: Per container the cpu throttling, OOM kills and restarts of the analysis window
  - `lastAnalysis.confidence`: How far the recommendation can be trusted, why, and the usage of the windows that were compared (see [Confidence](#confidence))
- `recommendationHistory`: One recommendation total per UTC day for the last 35 days with an analysis, oldest first (see the [API reference](api-reference.md#recommendation-history))
- `changes`: The last 10 pull or merge requests Sartor opened, newest first, with their merge time, the values before and after, and the verification after the merge (see the [API reference](api-reference.md#change-records))
- `recommendedResources`: Current recommendations
- `conditions`: Kubernetes conditions, including `FitProfileResolved` (`False` with reason `FitProfileFallback` when the FitProfile is missing, its parameters are invalid or its strategy is unknown; `True` with reason `RecommendedProfileApplied` when `fitProfileMode: auto` used the recommended settings), `AutoscalerConflict` (`True` when two autoscalers act on the same resource), `UnderProvisioned` (`True` when the workload was OOM-killed, throttled or requests too little), `LowConfidence` (`True` when requests and limits are not lowered because the [confidence](#confidence) is low), `SavingsVerified` (whether the workload still had enough cpu and memory after the last merged pull request, see [below](#after-the-merge)) `RuntimeMemoryCap` (`True` when a runtime heap or memory cap raised a memory limit) and `OwnedByResource` (`True` when the target was [generated by a resource](target-kinds.md#generated-workloads) that can be targeted instead)

#### Who deploys a workload

`status.gitOps` tells which Flux HelmRelease, Flux Kustomization or Argo CD Application deploys the workload, as of the last analysis:

```yaml
gitOps:
  owners:                  # empty when none was found
    - tool: flux           # flux or argocd
      kind: HelmRelease    # HelmRelease, Kustomization or Application
      namespace: apps      # for an Application only when it is not in the namespace of Argo CD
      name: web
      suspended: true      # suspended and ready only with flux.enabled in the Atelier
      ready: true
  warnings:
    - reason: Suspended
      message: The Flux HelmRelease apps/web is suspended. A merge has no effect until it is resumed.
```

It comes from the labels and annotations that the tools set on the object, for every kind of target:

| Owner | Read from |
|-------|-----------|
| HelmRelease | Labels `helm.toolkit.fluxcd.io/name` and `/namespace` |
| Kustomization | Labels `kustomize.toolkit.fluxcd.io/name` and `/namespace`, unless it has those of a HelmRelease |
| Application | Annotation `argocd.argoproj.io/tracking-id`, if it names this object, or else the label `argocd.argoproj.io/instance` |

`app.kubernetes.io/instance` doesn't count, because Helm sets it too.

A warning never stops the write-back. The pull request is opened, and its text has the warnings that were known when it was last written. The reasons are:

| Reason | Meaning |
|--------|---------|
| `NoOwner` | No tool was found: the workload was applied by hand, by CI, or by an Argo CD that tracks resources by `app.kubernetes.io/instance` |
| `Generated` | Another resource created the workload. Its labels are often copied, so they don't count |
| `SeveralOwners` | Flux and Argo CD both claim the workload. After a move from one to the other, remove the labels and annotations of the old one |
| `OtherOwner` | `spec.writeBack` changes another Flux resource than the one that deploys the workload |
| `ReconcileDisabled` | The workload has `kustomize.toolkit.fluxcd.io/reconcile: disabled`, or `kustomize.toolkit.fluxcd.io/ssa` with `Ignore` or `IfNotPresent`, so Flux doesn't update it |
| `Suspended` | The HelmRelease or Kustomization is suspended, or the Kustomization that applies its file. Needs [`flux.enabled`](#fluxconfig), like the next two |
| `NotReady` | The HelmRelease or Kustomization failed |
| `Overridden` | `spec.valuesFrom` of the HelmRelease has a `targetPath` that wins over the file of `spec.writeBack` |
| `LivePatches` | With `--enable-oom-patching`, Sartor raises the memory limit in the cluster, which the owner can undo. Only in the status |
| `OtherWriter` | A stage of [Kargo](agent.md#kargo) replaces the file of `spec.writeBack`, or sets the same `resources` in it, so the next promotion can undo the change. Needs an agent with `--collect-kargo`, and only a server with agents knows it |

`note` says what could not be read with `flux.enabled`, for example because Flux runs in another cluster, and that a stage of Kargo has steps that Sartor can't judge. `gitOps` is unset in metrics-only mode, where Sartor doesn't see the object.

#### Pull request fields

These `TailoringStatus` fields describe the last pull request (PR) or merge request (MR) Sartor opened for the workload. With `--track-pull-requests` (on by default when `--enable-git-writeback` is on) the controller keeps them current by asking the Git provider every `--pr-check-interval`.

- `prNumber`, `prUrl`, `branchName`: The PR or MR and the branch Sartor pushes to. `commitSha` exists in the CRD, but is not set
- `prState`: `open`, `merged` or `closed` (closed without merging)
- `prMessage`: A problem that did not stop the pull request from being opened, such as `prSettings.labels` that could not be added
- `mergedAt`: When it was merged, as reported by the Git provider
- `ignored`: `true` when it was closed without merging and carries the `sartor-ignore` label
- `lastPRUpdateTime`: When Sartor last wrote a recommendation to it; starts the cooldown
- `conditions`, type `PRMerged`: `True` once merged, otherwise `False`, with the reason and a message that links the PR or MR:

| Reason | Meaning | Next check |
|--------|---------|------------|
| `PullRequestOpen` | Waiting for review | After `--pr-check-interval` |
| `PullRequestMerged` | Merged | None |
| `PullRequestClosed` | Closed without merging. A new one can be opened after the cooldown | Hourly |
| `Ignored` | Closed with the `sartor-ignore` label. Nothing is written to Git for this workload | Hourly |
| `PullRequestNotFound` | Deleted, in another repository since `writeBack.repository` changed, or not readable with the Git credentials | Hourly |
| `RateLimited` | The Git provider's rate limit is reached; no PR is checked until it resets | When the limit resets, at most an hour later |
| `PullRequestCheckFailed` | Another error, given in the message | Backs off up to an hour |

After a failed check `prState`, `mergedAt`, `ignored` and the condition's status keep their last known values (`Unknown` when nothing is known yet). Paused Tailorings are not checked.

<a id="after-the-merge"></a>**After the merge.** The analyses that follow a merge check whether the written values are live, and then watch the workload for 72 hours. The `SavingsVerified` condition is `Unknown` until the result is known, then `True` (`Verified`) when there were no more OOM kills and no added cpu throttling, or `False` (`Regressed`) with the container and the numbers from before and after. More OOM kills than before make it `Regressed` right away, also when other signals can't be read. It stays `Unknown` (`Inconclusive`) when that can't be told, for example because the OOM kill or throttling metrics are missing. Sartor does not revert a change that regressed: the next recommendation raises the values, or you revert the pull request. This needs `--track-pull-requests`, adds two queries per analysis (with Prometheus also one for each day of the window after an OOM kill, and three more for the days with one) while a workload is observed, and also runs for paused Tailorings whose merge was recorded before. See the [API reference](api-reference.md#verification-after-the-merge) for the phases and [verified savings](api-reference.md#verified-savings) for the totals.

**Stopping Sartor for a workload from Git.** Add the `sartor-ignore` label to the PR or MR and close it without merging, in either order. Sartor keeps analyzing the workload and updating its recommendation, but writes nothing to Git and, from the next analysis that would have written, reports the `Ready` reason `Ignored`. The label has no effect while the PR or MR is open or once it is merged. To resume, remove the label or reopen the PR or MR; the next check picks that up. When it can no longer be checked, for example because it was deleted or tracking was turned off, clear the field yourself:

```bash
kubectl patch tailoring my-app -n production --subresource=status --type=merge -p '{"status":{"ignored":false}}'
```

## Examples

A recommendation policy that keeps memory headroom for every workload, with one workload that also gets cpu limits and sizes its memory request from P99:

```yaml
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Atelier
metadata:
  name: default
spec:
  # prometheus, gitProvider, ...
  recommendationPolicy:
    limits:
      memory: request-plus-headroom
      memoryHeadroomPercent: 20
---
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Tailoring
metadata:
  name: example-app
  namespace: example-namespace
spec:
  target:
    kind: Deployment
    name: example-app
  # fitProfileRef, writeBack, ...
  recommendationPolicy:
    limits:
      cpu: limit-ratio
      cpuLimitRatio: "3"
    memoryRequestPercentile: 99
```

More samples are in [`config/samples`](../config/samples).
