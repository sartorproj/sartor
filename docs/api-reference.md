# API Reference

The Sartor server (`cmd/server`) serves a JSON REST API for the UI and other clients on `--addr` (default `:8080`). This page is about the API v1. For new clients that only read, use the [API v2](api-v2.md).

## Conventions

**Authentication**: when API keys are configured (Secret `--api-key-secret-name` in `--api-key-secret-namespace`), every request except `/healthz` and `/readyz` must send a key in the `X-API-Key` header, as `Authorization: Bearer <key>`, or in the `api_key` query parameter. A missing key returns `401`, an unknown key `403`. That includes the MCP endpoint `/mcp`; see [Connecting an MCP client](../README.md#connecting-an-mcp-client). Every entry of the Secret named `api-key` or `key-…` is a valid key. With a [database](database.md#api-keys), there can also be keys with a role and an expiry date; an expired, revoked or too weak key returns `403`, and so does one that is limited to some clusters or namespaces, except for the [API v2](api-v2.md).

Without API keys, every request is accepted. Without a database, that is only the case when the Secret has the default name and doesn't exist, when it is empty, or with `--api-key-secret-name=""`. In every other case the server retries for 30 seconds and then stops with an error instead of serving without authentication:

| Problem | What to do |
|---------|------------|
| The Kubernetes API can't be reached | Nothing: Kubernetes restarts the server, which tries again |
| Access to the Secret is denied | Grant `get` on it |
| The Secret has entries, but none named `api-key` or `key-…` with a value | Rename or fill the entries |
| A Secret with another name than the default doesn't exist | Create it |

The server checks the Secret every 30 seconds, so keys can be added, replaced and removed without a restart. To replace a key without an interruption, add the new one, move the clients, then remove the old one. When a server without keys finds some, it requires them from then on. When the Secret is deleted, emptied or can't be read anymore, the last keys stay valid until the server restarts.

**Responses** use a common envelope:

```json
{"success": true, "data": {}, "message": "optional"}
{"success": false, "error": "what went wrong"}
```

## Endpoints

| Path | Description |
|------|-------------|
| `GET /api/v1/tailorings`, `GET /api/v1/tailorings/{namespace}/{name}` | Tailorings (optional `namespace` filter on the list); see [Tailoring list](#tailoring-list) |
| `GET /api/v1/tailorings/{namespace}/{name}/explanation` | [How each recommended value was calculated, and autoscaler advice](#recommendation-explanation) |
| `GET /api/v1/atelier` | [Atelier summary](#atelier-summary) |
| `GET /api/v1/dashboard/stats` | Dashboard statistics, including `underProvisioned`: the number of Tailorings whose `status.provisioning` is `underProvisioned` and whose target was found |
| `GET /api/v1/recommendations/{namespace}/{tailoring}` | Last analysis of a Tailoring |
| `GET /api/v1/analytics/savings` | [Request savings across all Tailorings](#savings), with optional cost figures |
| `GET /api/v1/analytics/savings/workloads` | [Request savings per workload](#workload-savings), filtered, sorted and paginated |
| `GET /api/v1/analytics/top-gains` | [Containers with the largest reclaimable requests](#top-gains) |
| `GET /api/v1/analytics/verified-savings` | [What merged pull requests saved](#verified-savings), and whether the workloads still had enough cpu and memory |
| `GET /api/v1/analytics/fleet` | [Total requests, limits and usage over time](#fleet-overview) |
| `GET /api/v1/discovery/report` | [What right-sizing every workload of the cluster would save](#discovery-report), also without Tailorings (when enabled) |
| `GET /api/v1/fitprofiles`, `GET /api/v1/fitprofiles/{namespace}/{name}` | FitProfiles |
| `GET /api/v1/strategies`, `GET /api/v1/strategies/{name}` | Recommendation strategies and their parameter schemas |
| `GET /api/v1/metrics/{namespace}/{tailoring}` | P95/P99 usage of a Tailoring's containers |
| `GET /api/v1/prometheus/metrics` | [Usage time series of a container](#container-usage-time-series) |
| `GET /api/v1/prometheus/forecast` | [Usage forecast of a container](#container-usage-forecast) |
| `/api/v1/argocd/...` | ArgoCD applications, sync, refresh and detection (when enabled). `repoUrl` comes without credentials, like the [URLs of the backends](#atelier-summary) |
| `/api/v1/opencost/...` | OpenCost allocations, summaries and analytics (when enabled) |

## Atelier Summary

`GET /api/v1/atelier` returns the connections and settings of the Atelier. `metricsSource` describes the metrics backend in use:

| Field | Description |
|-------|-------------|
| `metricsSource.type` | `prometheus`, `clickhouse` or `datadog` |
| `metricsSource.url` | Address of the backend |
| `metricsSource.connected` | Whether the last connection check succeeded; `false` until the first check after the type changed. When the server analyzes and not a controller, the server or the agents check it, and it's absent as long as nobody knows |
| `metricsSource.checkedBy`, `metricsSource.checkedAt`, `metricsSource.clusters` | Only when the server analyzes: `server` or `agents`, when, and the same for each cluster with an agent, as in the [API v2](api-v2.md) |
| `metricsSource.message` | Why the last connection check failed: the message of the `MetricsSourceConnected` condition without users, passwords and URL query strings. Absent when connected and until the first check |
| `metricsSource.preset` | Built-in queries of a `clickhouse` backend: `otel`, `prometheus-names` or `signoz` |
| `prometheusUrl`, `prometheusConnected` | `spec.prometheus.url` and its connection status. `prometheusConnected` is `false` when Prometheus is not the backend, and absent when `metricsSource.connected` is |
| `gitProviderType`, `gitProviderConnected` | `spec.gitProvider.type`, and whether the last connection check succeeded; `false` until the first check. When the server analyzes and not a controller, the server checks it, and it's absent as long as nobody knows |
| `gitProviderReason`, `gitProviderMessage` | Why Git is not connected, or what needs attention although it is, such as `TokenExpiresSoon`: the reason and the message of the `GitProviderConnected` condition, without credentials and URL query strings. Absent when connected without anything to report, until the first check, and after a change of the spec until the next check. When the server analyzes, there are [more reasons](configuration.md#without-a-controller) |
| `fluxEnabled` | `spec.flux.enabled` |

`targetKinds` lists the [target kinds](target-kinds.md#configuration) besides Deployment, StatefulSet and DaemonSet, from `status.targetKinds` of the Atelier.

URLs, also `openCostUrl`, come without what may be a credential: the user and password are left out, and the values of query parameters are `REDACTED`, except `extra_label` and `extra_filters`. A URL that is not valid is empty.

## Tailoring List

Each entry of `GET /api/v1/tailorings` carries, besides the target, FitProfile, PR and last analysis fields, the health of the analysis:

| Field | Description |
|-------|-------------|
| `targetGroup`, `targetComponent` | API group of the target unless it is `apps`, and its component, for [target kinds](target-kinds.md); otherwise absent |
| `readyCondition` | Status of the `Ready` condition (`True`, `False`, or empty) |
| `gitProvider` | Type of the Git provider that the last pull or merge request is on, such as `github`; absent without one and when it is not known |
| `gitOps` | `status.gitOps`: the GitOps tools that deploy the workload (`owners`, `[]` when none was found), `warnings` and `note`; see [Who deploys a workload](configuration.md#who-deploys-a-workload). Absent before the first analysis and when it was not checked |
| `notReadyReason`, `notReadyMessage` | Why `readyCondition` is not `True`: the reason and message of the condition that explains it. Absent when it is `True` and before the first analysis attempt. When several conditions are `False`, the first of these is used, because an analysis stops there and the later ones are left from an earlier analysis: no Atelier (`AtelierNotFound`), missing target (`TargetNotFound`), a target that can't be used (`InvalidTarget`, `TargetForbidden`), failed analysis (the reasons of `analyzedReason`), and what stopped the write-back (`PodsDisagree`, `SignalsUnavailable`, `WriteBackFailed`, `PullRequestForOtherTarget`, `OwnerTargeted`, `TargetImmutable`, `ResourcesOverridden`) |
| `analyzedCondition` | Status of the `Analyzed` condition; absent before the first analysis attempt |
| `analyzedReason` | Reason of the `Analyzed` condition, for example `AnalysisComplete`, `FitProfileFallback`, `InvalidAnalysisWindow`, `MetricsQueryError` or `NoMetrics` |
| `analyzedMessage` | Message of the `Analyzed` condition |
| `nextAnalysisTime` | When the next analysis is scheduled (RFC 3339, UTC); absent when none is scheduled |
| `consecutiveFailures` | Failed analyses since the last successful one (`0` when healthy); retries back off exponentially |
| `autoscalerKinds` | Autoscaler kinds detected at the last analysis, from `status.autoscalers`: `HPA`, `KEDA` and `VPA`, in this order (`[]` when none). An HPA owned by a KEDA ScaledObject (`managedBy` set) counts as `KEDA`, not `HPA`; unknown kinds are left out. |
| `autoscalerConflicts` | Number of entries in `status.scaling.conflicts` (`0` when none) |
| `provisioning` | `underProvisioned`, `overProvisioned`, `ok` or `unknown`, from `status.provisioning` ([OOM kills and throttling](#oom-kills-and-throttling)); absent before the first analysis and when the target was not found |
| `oomKills` | OOM kills in the last analysis window, summed over the containers for which they are known, or [at least that many](#oom-kills-and-throttling); absent when unknown for all |
| `oomKillsAtLeast` | `true` when there can be more than `oomKills`, because it is only a minimum for at least one container; absent otherwise |
| `maxCpuThrottledPercent` | Highest share of throttled cpu periods of any container for which it is known, in the last analysis window; absent when unknown for all, `0` when no container has a cpu limit |
| `noCPULimit` | `true` when no container has a cpu limit, so none can be throttled; absent when one has a limit or it is not known |
| `signalsUnknown` | `true` when the OOM kills or the throttling of at least one container are unknown, so `oomKills` and `maxCpuThrottledPercent` can be too low; absent otherwise and before the first analysis |
| `confidenceScore`, `confidenceLevel` | Score (`0` to `100`) and level (`high`, `medium`, `low`) of `status.lastAnalysis.confidence` ([Recommendation confidence](#recommendation-confidence)); absent before the first analysis with it |
| `workloadPattern` | Usage pattern of the workload, from `status.profileRecommendation.pattern` ([Profile recommendation](#profile-recommendation)); absent before the first analysis |
| `recommendedStrategy` | Strategy that suits the pattern; absent before the first analysis |
| `profileConfidence` | How certain the pattern is, 0-100; absent before the first analysis |
| `profileMatchesActive` | Whether the last analysis used about the recommended settings; absent before the first analysis |

## Tailoring Status Fields

These Tailoring status fields are returned by `GET /api/v1/tailorings/{namespace}/{name}` and used by the analytics endpoints:

| Field | Description |
|-------|-------------|
| `status.lastAnalysis.containers[].role` | `Sidecar` for a native sidecar, `Init` for an init container that ends before the others start; absent for other containers. See [Native sidecars and init containers](configuration.md#native-sidecars-and-init-containers). |
| `status.lastAnalysis.replicas` | Desired replica count of the target at analysis time, read from kube-state-metrics in the same metrics backend as the usage (`kube_deployment_spec_replicas`, `kube_statefulset_replicas`, or `kube_daemonset_status_desired_number_scheduled` for a DaemonSet), scoped by the Atelier's `prometheus.clusterLabel` and `spec.target.cluster`. Unset (not `0`) when the series is missing or the query fails; `0` means the workload is scaled to zero. With an HPA it is the replica count at that moment. |
| `status.lastAnalysis.podSecondsPerDay` | Instead of `replicas` for [jobs](target-kinds.md#savings): how long all pods together ran per day, on average over the analysis window. `0` when no other run is expected; unset when unknown. The analytics endpoints use `podSecondsPerDay / 86400`, the average number of running pods, wherever they multiply by the replicas. |
| `status.lastAnalysis.runs` | For [jobs](target-kinds.md#which-runs-count), the runs the recommendation is based on: `considered`, of which `complete`, `withoutSamples`, `failed` and `unfinished`, and the start of the oldest one (`from`). |
| `TargetFound` condition, `status.targetFound` | Whether the last analysis attempt found the target workload. `False` with reason `TargetNotFound` when it was deleted or renamed, when it could not be read, or, in metrics-only mode (`--workload-source=metrics`), when it has no Pending or Running pods or no kube-state-metrics series. A deleted or recreated target is noticed at the next scheduled analysis (`status.nextAnalysisTime`). While it is `False`, the workload is left out of the savings totals, the number of under-provisioned workloads and the fleet view. |
| `status.gitOps` | Which GitOps tools deploy the workload; see [Who deploys a workload](configuration.md#who-deploys-a-workload). |
| `status.podSource` | What creates the pods of a [target kind](target-kinds.md) with a definition: `kind`, `names`, and `through` (`ReplicaSet`, `Job` or `Itself`) when it is no Deployment, StatefulSet or DaemonSet. Unset otherwise. |
| `OwnedByResource` condition | `True` when a resource with a target kind definition [generated the target](target-kinds.md#generated-workloads), or takes its pod template from it; the message names it. Absent otherwise. |
| `status.observedTarget` | The workload that the last analysis and the rest of the status describe; see [Changing the target](#changing-the-target). |
| `Ready` condition | `True` when the last completed analysis could use its recommendation, also when nothing had to be written; the reason and message say what was done. `False` with reason `AtelierNotFound`, `TargetNotFound`, `PodsDisagree`, `SignalsUnavailable`, `WriteBackFailed`, `PullRequestForOtherTarget`, or one of [the reasons for target kinds](target-kinds.md#when-nothing-is-written-to-git). It stays as it was when only the metrics of an existing target can't be read: see `Analyzed`. Absent before the first completed analysis, and after a missing Atelier or target was found again until an analysis succeeds. |
| `FitProfileResolved` condition | `True` (reason `FitProfileResolved`) when the referenced FitProfile was used as configured, or reason `RecommendedProfileApplied` when `spec.fitProfileMode: auto` used the recommended settings instead; the message names them. `False` with reason `FitProfileFallback` when the analysis fell back: the FitProfile does not exist or cannot be read (the percentile strategy with default parameters is used), its `parameters` are not a JSON object (default parameters are used), or its `strategy` is unknown (the percentile strategy is used). The message says which. |
| `Analyzed` condition | After a successful analysis: reason `AnalysisComplete`, or `FitProfileFallback` with the fallback in the message when the FitProfile could not be used as configured, or `InvalidAnalysisWindow` when the [analysis window can't be read](configuration.md#durations) and another one was used. |
| `status.lastAnalysis.signals[]`, `status.provisioning`, `UnderProvisioned` condition | [OOM kills and throttling](#oom-kills-and-throttling) |
| `status.lastAnalysis.confidence`, `LowConfidence` condition | [Recommendation confidence](#recommendation-confidence) |
| `status.profileRecommendation` | The usage pattern and the strategy settings that suit it; see [Profile recommendation](#profile-recommendation). |
| `status.autoscalers[]` | Detected HPAs, VPAs and KEDA ScaledObjects. Besides `kind`, `name`, `updateMode`, `utilizationResources` and `managedBy`: `minReplicas`/`maxReplicas` (KEDA defaults 0/100 when unset), `utilizationTargets` (`resource`, optional `container`, `averageUtilization` in percent) and `otherMetrics` (the other metrics or triggers, for example `External queue_depth`, `cpu AverageValue`, `rabbitmq`). |
| `status.scaling` | How the recommendation was combined with the autoscalers; see [Scaling summary](#scaling-summary). |
| `status.prState`, `status.mergedAt`, `status.ignored` | What became of the last pull or merge request: `open`, `merged` or `closed`, the provider's merge time, and whether it was closed with the `sartor-ignore` label. Kept current by the controller with `--track-pull-requests`; see [Pull request fields](configuration.md#pull-request-fields). |
| `PRMerged` condition | `True` (reason `PullRequestMerged`) once the last pull or merge request is merged. Otherwise `False` with reason `PullRequestOpen`, `PullRequestClosed` or `Ignored`. When a check fails the status keeps its last known value, or is `Unknown`, with reason `PullRequestNotFound`, `RateLimited` or `PullRequestCheckFailed`. Absent before the first check of a pull request. |
| `PRNeedsCheck` condition | `True` (reason `ValuesTooLow`) while the open pull or merge request has values that are or may be too low and that Sartor leaves as they are. The message says what to check and why. [Otherwise](configuration.md#open-pull-requests) there is no such condition. |
| `HigherInGit` condition | `True` (reason `NotRunningYet`) while Sartor leaves requests or limits alone that are [higher in Git than what is running](configuration.md#higher-values-in-git). The message names each value, with Git's and the running one. Absent otherwise, and when `prSettings.keepHigherGitValues` is `false`. |
| `status.lastAnalysis.explanation` | The calculation steps of every recommended value and the autoscaling advice; see [Recommendation explanation](#recommendation-explanation). Unset for analyses made before it was introduced. |
| `status.recommendationHistory` | One recommendation total per UTC day, at most 35; see [Recommendation history](#recommendation-history). |
| `status.changes` | The last 10 pull or merge requests Sartor opened, with the values before and after and what happened after the merge; see [Change records](#change-records). |
| `SavingsVerified` condition | The [verification](#verification-after-the-merge) of the last merged pull or merge request: `True` with reason `Verified`, `False` with reason `Regressed`, or `Unknown` with reason `AwaitingRollout`, `Observing` or `Inconclusive`. Absent before the first merge. |
| `AutoscalerConflict` condition | `True` (reason `AutoscalersConflict`) when two autoscalers act on the same resource (for example a VPA that is not `Off` and an HPA with a Utilization target on cpu) or several HPAs or VPAs target the workload; the message lists them. `False` (reason `NoConflict`) otherwise; absent without autoscalers. |
| `RuntimeMemoryCap` condition | `True` (reason `LimitRaisedForRuntimeCap`) when a runtime heap or memory cap (`--max-old-space-size`, `-Xmx`, `GOMEMLIMIT`) raised a memory limit; the message names the setting to lower together with the limit. `False` (reason `LimitFitsRuntimeCap`) when the limit already leaves room for the cap. Absent when no container has a cap. |
| `ScalingPointShifted` condition | `True` when a request changes that an HPA Utilization target is relative to, and nothing keeps the usage at which pods are added. With the reason `SizedForUtilizationTarget`, the request was sized for the target: the message says whether pods are added earlier or later than now. `False` with that reason when the request stays the same. An HPA with `minReplicas = maxReplicas` never counts, because its target has no effect. |
| `AutoscalerNotUpdated` condition | `True` (reason `RequestsOnly`) when the requests of a merged pull or merge request are live, but 30 minutes after the merge the [scaling targets](#fixed-scaling-targets) of the same commit aren't. Pods are added earlier than before until then. The message names the file, which can belong to another application of Flux or Argo CD. Absent otherwise. |

### OOM Kills and Throttling

`status.lastAnalysis.signals` holds what the metrics backend knows about containers that ran short of memory or cpu during the analysis window:

```yaml
status:
  provisioning: underProvisioned
  lastAnalysis:
    signals:
    - name: app
      cpuThrottledPercent: 41
      oomKills: 2
      lastOOMKill: "2026-12-01T21:04:05Z"
      restarts: 3
    - name: sidecar
      cpuThrottledPercent: 0
      noCPULimit: true
      oomKills: 0
      restarts: 0
```

| Field | Description |
|-------|-------------|
| `cpuThrottledPercent` | Share of the cpu periods in which the container was throttled, over all its pods. Absent means unknown, also when the counters cover too little of the window ([ClickHouse](configuration.md#clickhouse-throttling)); a container with a cpu limit then gets a [warning](configuration.md#throttling-not-detected). A container without a cpu limit cannot be throttled, so it has `0` together with `noCPULimit: true` |
| `noCPULimit` | `true` when neither the container nor a LimitRange default sets a cpu limit |
| `oomKills`, `lastOOMKill` | Restarts after an OOM kill, and when the last one was, to within five minutes with Prometheus unless kube-state-metrics reports the exact time. Absent means unknown |
| `oomKillsAtLeast` | `true` when there can be more than `oomKills`: the container restarted several times within a few minutes, and not each time because of memory. Absent otherwise |
| `restarts` | All container restarts |

`status.provisioning` compares the workload with its recommendation. The first that applies:

| Value | Meaning |
|-------|---------|
| `underProvisioned` | A container was OOM-killed or throttled in at least 25% of its cpu periods, or needs a request or memory limit at least `prSettings.minChangePercent` above the current one |
| `overProvisioned` | A request can be lowered by at least `minChangePercent` |
| `unknown` | Nothing is too low for the measured usage, but the OOM or throttling metrics are missing for a container |
| `ok` | None of these |

The `UnderProvisioned` condition is `True` with reason `OOMKilled`, `CPUThrottled` or `RequestsTooLow`, `False` with reason `Sufficient`, or `Unknown` with reason `SignalsUnavailable`. Its message lists the containers and the evidence. How the signals change a recommendation is described under [`recommendationPolicy`](configuration.md#recommendationpolicy).

### Recommendation Confidence

`status.lastAnalysis.confidence` tells how far the usage in the analysis window can be trusted to represent the workload, and why. How the score is calculated and what a low one stops is described under [Confidence](configuration.md#confidence). It is about the recommendation as a whole and not related to the `confidence` parameter of the ARIMA strategy, which is the level of a prediction interval.

```yaml
status:
  lastAnalysis:
    confidence:
      score: 32
      level: low
      reasons:
      - code: QuietWindow
        message: "Usage was lower than usual in the last 7 days: the P95 cpu usage of container app was 150m, but 300m over the last 30 days, which is more than the recommendation covers."
        impact: 50
      - code: RecentRollout
        message: "The newest version was rolled out 2 days ago, so part of the usage in the last 7 days can be from an earlier version."
        impact: 18
      windows:
      - window: 168h0m0s
        dataFrom: "2026-12-01T03:04:05Z"
        containers:
        - {name: app, p95CPU: 150m, p99CPU: 210m, p95Memory: 300Mi, p99Memory: 320Mi}
      - window: 720h0m0s
        dataFrom: "2026-11-08T03:04:05Z"
        containers:
        - {name: app, p95CPU: 300m, p99CPU: 415m, p95Memory: 310Mi, p99Memory: 330Mi}
```

| Field | Description |
|-------|-------------|
| `score` | 100 minus the `impact` of every reason, at least `0` |
| `level` | `high` from 80, `medium` from 50, `low` below |
| `reasons[]` | What lowered the score, the largest `impact` first: a `code` (`ShortHistory`, `RecentRollout`, `ShortLivedPods`, `QuietWindow`, `WindowsDisagree` or `MissingSignals`, and for [jobs](target-kinds.md#jobs) `FewRuns`, `RunsWithoutSamples`, `FailedRuns` or `EarlierRunsHigher`; later versions can add more), a `message` with the evidence and the `impact` in points. Absent when nothing did |
| `windows[]` | First the analysis window, then the longer window it was compared with; the second is absent when there was no comparison |
| `windows[].window`, `.dataFrom` | The length of the window, and its first usage sample (of the container whose usage starts last). A `dataFrom` much later than the start of the window means that the metrics backend does not go back that far. Absent when unknown |
| `windows[].containers[]` | `p95CPU`, `p99CPU`, `p95Memory` and `p99Memory` of the busiest pod, as in `status.lastAnalysis.containers`; an absent value is unknown |

The `LowConfidence` condition is `True` with reason `LowConfidence` when the level is `low`, and `False` with reason `SufficientConfidence` otherwise. Its message has the score and the reasons. The MCP tools `list_recommendations` and `apply_recommendations` return `score`, `level` and `reasons` as `confidence`.

### Profile Recommendation

`status.profileRecommendation` is written by every successful analysis; a failed one leaves it as it is. [FitProfile recommendation](configuration.md#fitprofile-recommendation) explains how it is used.

```json
{
  "pattern": "seasonal",
  "strategy": "dsp",
  "parameters": {"maxChangePercent": 50},
  "confidence": 92,
  "reason": "CPU usage of container app repeats daily (24h autocorrelation 0.87) and peaks at 3.1x its daily low, so a seasonal profile fits better than a flat percentile.",
  "evidence": [
    {"key": "history", "label": "Usage history", "value": "7.0 days"},
    {"key": "autocorrelation24h", "label": "24h autocorrelation of CPU usage of container app", "value": "0.87"},
    {"key": "dailySwingRatio", "label": "Daily high to low ratio of CPU usage of container app", "value": "3.1"}
  ],
  "matchesActive": false,
  "applied": false,
  "evaluatedAt": "2026-01-02T03:04:05Z"
}
```

| Field | Description |
|-------|-------------|
| `pattern` | `steady`, `bursty`, `seasonal`, `hpaDriven`, `constrained`, `irregular` or `unknown` ([what they mean](recommendation-strategies.md#choosing-a-strategy)). New patterns can be added. |
| `strategy`, `parameters` | The recommended settings, in the format of a FitProfile. Parameters that are left out keep the strategy's defaults; `maxChangePercent` is the FitProfile's own. For `unknown` they are the settings in use. |
| `fitProfileRef` | An existing FitProfile with about these settings; absent when there is none. |
| `confidence` | How certain the pattern is, 0-100; `0` for `unknown`. Not the same as `status.lastAnalysis.confidence` ([Recommendation confidence](#recommendation-confidence)). |
| `reason` | One sentence that explains the recommendation. |
| `evidence[]` | The measured values behind the pattern: a stable `key`, a `label` and the `value` as text. A signal without metrics has the value `unknown`. |
| `matchesActive` | `true` when the analysis used about these settings: the same strategy, with buffers at most 5 percentage points off. Also `true` for `unknown`. |
| `applied` | `true` when `spec.fitProfileMode: auto` used these settings instead of the FitProfile's. |
| `evaluatedAt` | Time of the analysis. |

### Recommendation History

`status.recommendationHistory` records what Sartor recommended over time, so charts can compare it with the requested resources. After each successful analysis the controller writes one point for the current UTC day; a later analysis on the same day replaces it. The newest 35 points are kept, oldest first. A day without a successful analysis has no point.

```yaml
status:
  recommendationHistory:
  - time: "2026-12-01T18:04:10Z"
    replicas: 3
    cpuRequestMilli: 250
    memoryRequestMiB: 384
```

| Field | Description |
|-------|-------------|
| `time` | When the day's last analysis ran |
| `replicas` | Same as `status.lastAnalysis.replicas` at that analysis; unset when not reported |
| `podSecondsPerDay` | Same as `status.lastAnalysis.podSecondsPerDay` at that analysis; only for jobs |
| `cpuRequestMilli` | CPU request of one pod in millicores if the recommendation were applied |
| `memoryRequestMiB` | Memory request of one pod in MiB, rounded up, if the recommendation were applied |

- Values are per pod, summed over the containers in `status.lastAnalysis.containers`. Multiply by `replicas` for the workload total. Containers listed in `spec.excludeContainers` and containers without usage samples are not in that list and are not counted.
- A container without a recommended request counts at its current request. When it has neither, or no container was analyzed, the resource is unset for that day rather than understated.
- Recording starts with the first analysis after upgrading both the controller and the Tailoring CRD. Earlier days cannot be filled in. With an older CRD the API server drops the field and analyses keep working.
- The history is deleted with the Tailoring. The Tailoring list and the MCP tools leave it out.

### Changing the Target

`status.observedTarget` names the workload the status describes:

```yaml
status:
  observedTarget:
    group: apps
    kind: Deployment
    namespace: apps
    name: example-api
    cluster: example-cluster
```

`namespace` is always set, also when `spec.target.namespace` is not. `cluster` is absent without `spec.target.cluster`. `component` is the part of the workload that is sized, for [target kinds](target-kinds.md) that run several.

When `spec.target` names another workload, by name, kind, API group, component, namespace or cluster:

- Nothing of the last analysis is shown or applied anymore: the API, the MCP tools and the totals treat the Tailoring as not analyzed. The controller removes these results and analyzes the new workload right away, once per change.
- Recorded pull and merge requests stay, with their own `target`, and so does what they [saved](#verified-savings). One that was merged but not verified yet ends as `Inconclusive`, because its workload is no longer analyzed.
- An open pull or merge request for the previous workload is not touched. Nothing is written to Git for the new one while it is open, and `Ready` is `False` with reason `PullRequestForOtherTarget`: merge or close it.
- The [cooldown](configuration.md#prsettingsconfig) and `status.ignored` belong to the Tailoring and stay. Create another Tailoring instead when the new workload should start without them.

Change `spec.writeBack` together with the target: Helm values don't name their workload, so Sartor can't notice that a path still belongs to the previous one.

A change that is undone before the controller sees it has no effect. A workload that is deleted and created again under the same name is still the same target.

After an upgrade from a version without `status.observedTarget`, the controller fills it in when it starts, without a new analysis, as long as the spec was not edited since the last one. If it was, the target of that analysis is not known: its results stay visible, but `apply_recommendations` skips them until an analysis succeeds. This needs the updated Tailoring CRD. With an older one, the API server drops the field, so a change of the target is only noticed at the next scheduled analysis.

### Change Records

`status.changes` records every pull request (PR) or merge request (MR) Sartor opened for the workload, through the controller or the MCP `apply_recommendations` tool. The newest is first and the newest 10 are kept.

```yaml
status:
  changes:
  - target: {group: apps, kind: Deployment, namespace: apps, name: example-api}
    provider: github
    prNumber: 12
    prUrl: https://github.com/example/platform/pull/12
    state: merged
    createdAt: "2026-12-01T08:12:40Z"
    mergedAt: "2026-12-01T10:00:00Z"
    mergeCommitSHA: 6f1c2d9e8b7a4c3d2e1f0a9b8c7d6e5f4a3b2c1d
    rolledOutAt: "2026-12-01T14:12:00Z"
    replicas: 3
    before:
    - name: app
      requests: {cpu: "1", memory: 1Gi}
      limits: {memory: 2Gi}
    written:
    - name: app
      requests: {cpu: 500m, memory: 768Mi}
      limits: {memory: 1Gi}
    baseline:
    - {name: app, cpuThrottledPercent: 0, noCPULimit: true, oomKills: 0, restarts: 0}
    baselineWindow: 168h0m0s
    verification:
      phase: Verified
      observeUntil: "2026-12-04T14:12:00Z"
      checkedAt: "2026-12-04T14:20:00Z"
      message: No OOM kills and no added cpu throttling in the 3 days after the rollout.
      after:
      - {name: app, cpuThrottledPercent: 0, noCPULimit: true, oomKills: 0, restarts: 0}
```

| Field | Description |
|-------|-------------|
| `target` | The workload the PR or MR changes, as in `status.observedTarget`. It differs from `spec.target` when that was [changed later](#changing-the-target). Absent in records from versions that did not keep it |
| `provider`, `prNumber`, `prUrl` | Where the PR or MR is. On GitLab the number is the MR `iid` |
| `state` | `open`, `merged` or `closed` (closed without merging) |
| `createdAt` | When Sartor first wrote to it |
| `mergedAt`, `mergeCommitSHA` | The merge time and commit reported by the Git provider |
| `replicas`, `podSecondsPerDay` | `status.lastAnalysis.replicas`, or for jobs `podSecondsPerDay`, when the merge was seen; until then, when the PR or MR was opened |
| `before` | Live requests and limits of the written containers, from before Sartor's first commit |
| `written` | The last values Sartor wrote to Git. A value that is absent was not written |
| `fix` | Only when somebody asked for a [fix for an alert](alerts.md) in it: `why` is its reason, `values` are the requests and limits that were asked for. While the PR or MR is open, later updates write nothing lower and keep the reason |
| `autoscaling` | Only when it converts [scaling targets](#fixed-scaling-targets): the `path` of the file, the `targets` with `before` and `after`, and `liveAt`, when an analysis first saw all of them in the cluster |
| `trigger` | Only when it changes the trigger with which KEDA scales on the forecast; see [below](#the-trigger-of-the-forecast) |
| `rolledOutAt` | When an analysis first saw the written values live, so up to one analysis interval after the rollout |
| `baseline`, `baselineWindow` | The [signals](#oom-kills-and-throttling) of the written containers in the last analysis before the merge, and the period they cover |
| `verification` | What happened after the merge; see [below](#verification-after-the-merge). Absent until then |

- Later commits to the same PR or MR change `written`, never `before`. When a container ran short and Sartor set its values in an open PR or MR back to the live ones ([open pull requests](configuration.md#recommendationpolicy)), `written` holds the live values. Values someone else pushes to the branch are not seen.
- `state`, `mergedAt`, `mergeCommitSHA` and the final `replicas` need `--track-pull-requests`. Without it a record stays `open`.
- An earlier PR or MR that can no longer be found, for example because `spec.writeBack.repository` changed, is recorded as `closed`.
- A PR or MR merged before records were kept gets a record with empty `before` and `written`: its values are not known anymore.
- Like the recommendation history, records need the updated Tailoring CRD and are deleted with the Tailoring.

#### Verification After the Merge

Once a pull or merge request is merged, every analysis checks whether the workload still has enough cpu and memory. `verification.phase` is one of:

| Phase | Meaning |
|-------|---------|
| `AwaitingRollout` | Merged, but the written values are not live yet |
| `Observing` | The values are live. OOM kills and cpu throttling are watched until `observeUntil`, 72 hours after `rolledOutAt` |
| `Verified` | No more OOM kills and no added throttling compared with `baseline` |
| `Regressed` | More OOM kills than in a period of the same length before, or the share of throttled cpu periods grew by 10 percentage points or more |
| `Inconclusive` | It cannot be told; `message` says why |

- More OOM kills than before count right away, also when Sartor can't read the other signals or whether there were even more. Without such a kill, it waits until it can read everything. Throttling is only judged at the end of the observation, because pods use more cpu while they start.
- The result is final: nothing that happens later changes it. `after` holds the signals since the rollout that it is based on.
- It is `Inconclusive` when the values are not live 7 days after the merge, a newer merged pull request replaced them before they were, they changed again or old pods were still running during the observation, OOM kills or throttling are not known before or after the change, only the least number of OOM kills is known and doesn't tell whether there were more than before, or the metrics backend failed for a day after the observation.
- A pull or merge request that changes only the trigger for the forecast has no requests or limits to verify. It has no `verification`, doesn't touch `SavingsVerified` and counts nowhere as verified, regressed or inconclusive. One that changes both is verified for its requests and limits.
- For [jobs](target-kinds.md#jobs) a run with the new values also has to end. When none has by 7 days after `observeUntil`, it is `Inconclusive`.
- Sartor reports a regression but does not revert the change. The next recommendation takes the OOM kills and the throttling into account.
- A merge is only seen with `--track-pull-requests`. Pull requests merged before the upgrade are checked as well, but end as `Inconclusive` because there is no baseline.

#### The Trigger of the Forecast

`trigger` is on every pull or merge request that adds, updates or removes the trigger with which KEDA scales on the forecast. With an empty `written` it changes nothing else. An old record without values has neither.

| Field | Description |
|-------|-------------|
| `scaledObject`, `url` | The ScaledObject, and where KEDA reads the forecast |
| `action` | `added`, `updated` or `removed` |
| `fallbackReplicas` | The pods of the fallback that it writes, 0 when it takes the fallback out. Absent when it doesn't change it |
| `result` | What the last analysis saw after the merge; see below. Absent before |
| `appliedAt` | When an analysis first saw the change in the cluster |

| Result | Meaning |
|--------|---------|
| `notApplied` | The ScaledObject in the cluster isn't changed yet |
| `applied` | It is changed. For `removed` this is final, otherwise KEDA hasn't read the trigger yet |
| `read` | KEDA has read the trigger after the change. This is final |
| `notRead` | KEDA hasn't read it for 10 minutes after it was applied |

### Scaling Summary

`status.scaling` explains how the per-pod recommendation was adjusted to the workload's autoscalers. It is always set after an analysis; without autoscalers it only carries a `reason`.

- **HPA or ScaledObject with a cpu/memory `Utilization` target**: the request is sized so the target corresponds to the typical per-pod usage at the typical replica count: `request = per-pod usage / target`. The per-pod usage is the median over the analysis window of the usage summed over all pods, divided by the typical (median) replica count; without the summed usage, the busiest pod's median. The replica range comes from the replica history (clamped to the HPA's bounds), else from the current replica count. With `minReplicas = maxReplicas`, no replica count, a typical count of zero or no usage, the request stays sized per pod. Resources without a Utilization target (external, pods, object metrics, `AverageValue`) are sized per pod. Raw write-back leaves the ScaledObject's Utilization trigger for a resource sized this way unchanged.
- **VPA**: usage is spiky when its P99 is at least twice its median (`peakToBaseline`). For spiky usage the VPA is given `minAllowed` (median + 20%) and `maxAllowed` (observed maximum + 20%, and at least the per-pod request) so it can follow the peaks. With `updateMode` `Auto`, `Recreate` or `InPlaceOrRecreate` the request is lowered to the baseline; with `Initial` it stays per pod; with `Off` the bounds are only recommended (`writeBack: false`). Steady usage keeps the per-pod recommendation. Container policies with `mode: Off` or without the resource in `controlledResources` are respected. With raw write-back the bounds are written into the VPA in the same file: `minAllowed` is set, `maxAllowed` is raised but never lowered. Other write-back types only recommend them.
- **Conflicts**: a VPA (not `Off`) and an HPA Utilization target on the same resource, several HPAs or several VPAs are flagged in `conflicts` and the `AutoscalerConflict` condition; the affected requests stay sized per pod and the autoscalers are left as they are. An HPA on a DaemonSet is ignored.
- **Utilization guard and impact**: when a request on a resource with a Utilization target is sized per pod (no replica history, several competing horizontal autoscalers) and the estimated utilization (per-pod usage / request) would exceed the target, the request is raised to `per-pod usage / target`, so it does not scale the workload out. After every adjustment, including the [recommendation policy](configuration.md#recommendationpolicy), `impact` estimates the result from the final request: current and recommended utilization, and the replica count the HPA algorithm settles at (`ceil(typical x utilization / target)`, unchanged within 10%, within `minReplicas`/`maxReplicas`). With several autoscalers the lowest target is used. `AverageValue` targets and other metrics do not depend on the request and are only listed.
- **Fixed targets**: `conversion` shows what replacing a `Utilization` target with a fixed value would allow; see [below](#fixed-scaling-targets).
- The memory request of a container that was OOM-killed and the cpu request of a throttled one are never lowered below their current values. Safety rails apply to adjusted requests, and a `maxChangePercent` that somebody chose still applies, so a large adjustment is reached over several PRs then. The [default limit](configuration.md#how-far-one-change-goes) doesn't slow these raises down.

```json
{
  "autoscalers": ["HorizontalPodAutoscaler/web", "VerticalPodAutoscaler/web"],
  "replicas": {"min": 2, "typical": 4, "max": 8, "source": "History"},
  "alignedResources": ["cpu"],
  "containers": [
    {
      "name": "app",
      "cpu": {
        "sizing": "HPAUtilization",
        "perPodRequest": "300m",
        "request": "584m",
        "targetUtilization": 60,
        "perPodUsage": "350m",
        "peakToBaseline": "1.12",
        "reason": "Sized so the 60% cpu Utilization target of HorizontalPodAutoscaler web matches the typical per-pod usage (350m, median of the summed usage per replica) at 4 replicas.",
        "impact": {
          "autoscaler": "HorizontalPodAutoscaler/web",
          "targetUtilization": 60,
          "perPodUsage": "350m",
          "currentRequest": "500m",
          "currentUtilization": 70,
          "recommendedUtilization": 60,
          "typicalReplicas": 4,
          "estimatedReplicas": 4,
          "message": "With the recommended cpu request 584m, the estimated cpu utilization goes from 70% to 60% against the 60% target of HorizontalPodAutoscaler/web; at 4 typical replicas it is estimated to settle at 4."
        }
      },
      "memory": {
        "sizing": "VPABaseline",
        "perPodRequest": "400Mi",
        "request": "240Mi",
        "peakToBaseline": "3.50",
        "spiky": true,
        "reason": "Spiky memory usage (P99/P50 = 3.50): request lowered to the baseline; VPA web (updateMode Auto) covers peaks up to maxAllowed 1080Mi."
      }
    }
  ],
  "vpa": [
    {
      "name": "web",
      "updateMode": "Auto",
      "writeBack": true,
      "containers": [{"name": "app", "minAllowed": {"memory": "240Mi"}, "maxAllowed": {"memory": "1080Mi"}}],
      "reason": "minAllowed is the usage baseline and maxAllowed the observed peak with headroom, so the VPA covers the peaks."
    }
  ],
  "reason": "Requests for cpu sized for the Utilization target of HorizontalPodAutoscaler web at 4 replicas (2-8); spiky memory usage: baseline requests with VPA bounds covering the peaks."
}
```

| Field | Description |
|-------|-------------|
| `autoscalers` | The autoscalers considered, as `Kind/name` |
| `replicas` | Expected replica range `min`/`typical`/`max`, with `source`: `History` (replica history over the analysis window), `Current` (current count only) or `Fixed` (`minReplicas = maxReplicas`) |
| `alignedResources` | Resources whose requests were sized for an HPA Utilization target |
| `containers[].cpu`, `containers[].memory` | `sizing` (`PerPod`, `HPAUtilization`, `VPABaseline`), `perPodRequest` (before adjustment), `request` (the final recommended request), `targetUtilization`, `perPodUsage`, `peakToBaseline`, `spiky` and a `reason` |
| `containers[].cpu.impact`, `containers[].memory.impact` | Set when a horizontal autoscaler scales on the resource's Utilization: `autoscaler`, `targetUtilization`, `perPodUsage`, `currentRequest`, `currentUtilization`, `recommendedUtilization`, `typicalReplicas`, `estimatedReplicas` (absent when the replica count is not known) and a `message` |
| `vpa[]` | Recommended bounds per VPA and container (`minAllowed`, `maxAllowed`, and the current `currentMinAllowed`/`currentMaxAllowed` when known), `updateMode`, whether write-back applies them (`writeBack`) and why |
| `conversion` | What fixed values instead of `Utilization` targets would allow; see [Fixed Scaling Targets](#fixed-scaling-targets). Absent without cpu and memory targets |
| `conflicts[]` | `resource` (empty for several autoscalers of one kind), the `autoscalers` involved and a `message` |
| `reason` | One-sentence summary |

### Fixed Scaling Targets

A target such as 70% cpu is a percentage of the request. A lower request also lowers the usage at which pods are added, so the workload runs more pods at the same load. A fixed value (`AverageValue`) for the same usage doesn't have this problem: 70% of a request of `1000m` is `700m`, and stays `700m` when the request goes down.

`status.scaling.conversion` shows that value for every cpu and memory target of an HPA or ScaledObject, and the requests and limits that go with it. **They can be higher than the recommendation,** because the cpu request then doesn't go below the usage at which pods are added. See [Converting can recommend more](configuration.md#converting-can-recommend-more). The API v2 has the same in `autoscaling` of a workload, with what it would save, and `GET /workloads?convertible=true` lists the workloads.

By default this is only shown. With [`spec.autoscaling.utilizationTargets: convert`](configuration.md#autoscalingpolicy), it becomes the recommendation, and write-back changes the target and the requests in the same commit.

| Field | Description |
|-------|-------------|
| `utilizationTargets`, `cpuRequestFloor` | The settings that apply |
| `message` | Why everything is only shown although `utilizationTargets` is `convert`, such as when write-back to Git is off, the Tailoring is paused or a policy only recommends |
| `targets[]` | `kind` and `name` of the object to change (the ScaledObject, not the HPA that KEDA made from it), `resource`, and `container` for a target of one container |
| `targets[].before`, `targets[].after` | The target now and the fixed one: `averageUtilization` in percent or `averageValue` per pod |
| `targets[].requestBase` | The request of a running pod that the percentage refers to. It includes sidecars that aren't in Git |
| `targets[].confirmedRange` | The request according to the numbers that the autoscaler reports. `requestBase` has to be in it |
| `targets[].state` | `convertible` (the request would be lower than the current one, but not always lower than the recommendation), `notConvertible`, `waiting` (can't be told now), `fixed` (has a fixed value already), or `converted` (`convertible`, and the recommendation includes it) |
| `targets[].reason`, `targets[].message` | Why a target can't be converted, or not now |
| `containers[]` | The `recommended` values with the convertible targets converted, only for the resources of these targets. Absent when they are the recommendation |

| `reason` | `state` | Meaning |
|----------|---------|---------|
| `NotLowered` | `notConvertible` | The request wouldn't go down, so the target can stay |
| `LimitTooLow` | `notConvertible` | A LimitRange or safety rail keeps the values below what the workload needs until pods are added |
| `ContainerWithoutRequest` | `notConvertible` | A container has no request for the resource, so the percentage doesn't work now |
| `VPAActive` | `notConvertible` | A VPA changes the same requests |
| `SeveralAutoscalers` | `notConvertible` | Several HPAs or ScaledObjects target the workload |
| `OwnedByOtherTool` | `notConvertible` | Another controller made the HPA or ScaledObject and would undo a change |
| `FixedReplicas` | `notConvertible` | `minReplicas` and `maxReplicas` are the same |
| `UnsupportedKind` | `notConvertible` | A DaemonSet can't be scaled |
| `MetricsOnly` | `notConvertible` | The autoscaler is only known from metrics (`--workload-source=metrics`) |
| `AutoscalerNotInGit` | `notConvertible` | It isn't known where Git has the HPA or ScaledObject, or it isn't there. Set [`writeBack.autoscaler`](configuration.md#the-file-of-the-autoscaler) |
| `PercentageOnly` | `notConvertible` | The Helm chart only takes a percentage. See [how to extend it](configuration.md#charts-that-only-take-a-percentage) |
| `ListNotInFile` | `notConvertible` | The file doesn't have the whole list of metrics or triggers |
| `OldAPIVersion` | `notConvertible` | The HPA in Git is older than `autoscaling/v2` |
| `SharedFile` | `notConvertible` | Another workload has its targets in the same place and its requests in another one |
| `NotEditable` | `notConvertible` | The value comes from a variable or a YAML anchor, or the file can't be changed for another reason |
| `RolloutInProgress` | `waiting` | The running pods have different requests |
| `Paused` | `waiting` | The ScaledObject is paused |
| `NoRunningPods` | `waiting` | The workload is scaled to zero |
| `RequestNotConfirmed` | `waiting` | The autoscaler reports no usage, too little of it to check the request, or another request |
| `GitDiffersFromCluster` | `waiting` | Git has another target than the cluster: a change isn't applied yet, or somebody edited the autoscaler |
| `GitUnavailable` | `waiting` | Git can't be read now, for example because of a rate limit |

The reasons from `AutoscalerNotInGit` to `NotEditable` and the last two are only found with `convert`, because Git isn't read for the targets otherwise.

- **All targets of a resource** are converted or none, because one percentage is enough to make the scaling depend on the request.
- **Limits** stay at least 20% above the usage at which pods are added, or 10 percentage points above a `tolerance` of the HPA that is more than 10%. They never go above the current limit for it.
- **The cpu request** doesn't go below that usage with `cpuRequestFloor: scalingPoint`, so every pod is guaranteed the cpu it uses until pods are added. That is never more than its current request.
- **`maxChangePercent`** limits values that are sized from usage, so also those here, and write-back applies it to every written value ([50% by default](configuration.md#how-far-one-change-goes)). The recommendation for a `Utilization` target is calculated from the target and isn't limited in analysis, only what write-back writes is. For a request of `1000m`, `cpuRequestFloor: usage` can therefore show `500m` next to a recommendation of `201m`. With the default limit of 50%, the first pull request has `500m` for both, and the next pull request after the cooldown continues towards `201m`.
- **Several containers** share a target for the whole pod by their typical usage. A container that gets no recommendation keeps its request, which is subtracted first.
- **Metrics:** the requests of the running pods come from `kube_pod_container_resource_requests` and `kube_pod_init_container_resource_requests`, with up to two more queries per analysis. Without them the pod template is used, and the numbers of the autoscaler still have to match. Both need cpu or memory targets, so other workloads cause no extra queries.

## Recommendation Explanation

`GET /api/v1/tailorings/{namespace}/{name}/explanation` returns, for each container and resource, the ordered steps that produced the recommended request and limit in the last analysis, and advice on which autoscaler fits each resource. The steps are recorded by the strategy, the OOM floor, the autoscaler adjustment and the [recommendation policy](configuration.md#recommendationpolicy) while they run, and stored in `status.lastAnalysis.explanation`; the endpoint reads that field and queries nothing. The same field is part of the `GET /api/v1/tailorings/{namespace}/{name}` response.

Only `GET` is allowed (`405` otherwise). An unknown Tailoring returns `404`. A Tailoring that was not analyzed yet, or whose last analysis predates this field, returns `200` with `"containers": []` and a `reason`.

### Example

An HPA scales `example-api` in namespace `example-namespace` on cpu at 60%. Over the analysis window all pods together used a median of 780m, at a median of 20 replicas: 39m per pod. At 60% that is 65m, which the 100m `minCPU` rail raises. Memory is not an HPA target, so it is sized from the busiest pod. With the default policy no cpu limit is recommended, and the memory limit equals the request, which is raised to the busiest pod's P99 plus the limits buffer. The container runs Node.js with `--max-old-space-size=384`, which needs a limit of at least 480Mi; the limit leaves room for it.

```json
{
  "success": true,
  "data": {
    "namespace": "example-namespace",
    "name": "example-api",
    "analyzedAt": "2026-01-05T10:00:00Z",
    "analysisWindow": "168h0m0s",
    "strategy": "percentile",
    "containers": [
      {
        "name": "app",
        "cpu": {
          "request": {
            "value": "100m",
            "steps": [
              {"key": "totalMedian", "label": "Median over the analysis window of the cpu usage summed over all pods", "basis": "total",
               "output": {"value": "780", "unit": "millicores"}},
              {"key": "divideByReplicas", "label": "Divided by 20 typical replicas (the median replica count over the analysis window, within the bounds of HorizontalPodAutoscaler example-api)", "basis": "averagePerPod",
               "inputs": [{"name": "total", "value": "780", "unit": "millicores"}, {"name": "typicalReplicas", "value": "20", "unit": "replicas"}],
               "output": {"value": "39", "unit": "millicores"}},
              {"key": "divideByTargetUtilization", "label": "Divided by the 60% cpu Utilization target of HorizontalPodAutoscaler example-api", "basis": "averagePerPod",
               "inputs": [{"name": "usage", "value": "39", "unit": "millicores"}, {"name": "targetUtilization", "value": "60", "unit": "percent"}],
               "output": {"value": "65", "unit": "millicores"}},
              {"key": "minCPU", "label": "Raised to the MinCPU safety rail", "basis": "rule",
               "inputs": [{"name": "value", "value": "65", "unit": "millicores"}, {"name": "rail", "value": "100", "unit": "millicores"}],
               "output": {"value": "100", "unit": "millicores"}}
            ]
          },
          "limit": {
            "reason": "No cpu limit is recommended (cpu limit policy no-limit): cpu is throttled rather than OOM-killed, and a limit only caps bursts. Write-back leaves an existing cpu limit in place, raising it only to keep it at or above the request."
          },
          "reason": "Sized so the 60% cpu Utilization target of HorizontalPodAutoscaler example-api matches the typical per-pod usage (39m, median of the summed usage per replica) at 20 replicas."
        },
        "memory": {
          "request": {
            "value": "559Mi",
            "steps": [
              {"key": "p95", "label": "P95 memory working set of the busiest pod over the analysis window", "basis": "busiestPod",
               "output": {"value": "419430400", "unit": "bytes"}},
              {"key": "requestsBuffer", "label": "Added the 20% requests buffer", "basis": "busiestPod",
               "inputs": [{"name": "usage", "value": "419430400", "unit": "bytes"}, {"name": "buffer", "value": "20", "unit": "percent"}],
               "output": {"value": "503316480", "unit": "bytes"}},
              {"key": "limitEqualsRequest", "label": "Raised to the memory limit (memory limit policy limit-equals-request)", "basis": "rule",
               "inputs": [{"name": "value", "value": "503316480", "unit": "bytes"}, {"name": "limit", "value": "586153984", "unit": "bytes"}],
               "output": {"value": "586153984", "unit": "bytes"}}
            ]
          },
          "limit": {
            "value": "559Mi",
            "steps": [
              {"key": "limitEqualsRequest", "label": "Set to the memory request (memory limit policy limit-equals-request)", "basis": "rule",
               "inputs": [{"name": "request", "value": "503316480", "unit": "bytes"}],
               "output": {"value": "503316480", "unit": "bytes"}},
              {"key": "observedPeakFloor", "label": "Raised to the strategy's memory limit (P99 working set of the busiest pod plus the limits buffer, within the change rails), so usage peaks stay below the limit", "basis": "rule",
               "inputs": [{"name": "value", "value": "503316480", "unit": "bytes"}, {"name": "observedPeak", "value": "586153984", "unit": "bytes"}],
               "output": {"value": "586153984", "unit": "bytes"}}
            ]
          },
          "reason": "HorizontalPodAutoscaler example-api does not scale on memory Utilization: sized per pod."
        },
        "runtimeMemoryCaps": [
          {"runtime": "nodejs", "setting": "--max-old-space-size=384", "source": "env NODE_OPTIONS", "cap": "384Mi", "minimumLimit": "480Mi"}
        ],
        "guards": [
          {"guard": "Autoscaler", "resource": "cpu", "clamped": false,
           "message": "With the recommended cpu request 100m, the estimated cpu utilization is 39% against the 60% target of HorizontalPodAutoscaler/example-api; at 20 typical replicas it is estimated to settle at 13."},
          {"guard": "PeakPodMemory", "resource": "memory", "clamped": false,
           "message": "The memory request 480Mi covers the P95 working set of the busiest pod (400Mi)."},
          {"guard": "ObservedPeak", "resource": "memory", "clamped": true,
           "message": "The memory limit was raised from 480Mi to 559Mi, the strategy's memory limit (P99 working set of the busiest pod plus the limits buffer, within the change rails); under limit-equals-request the request follows."},
          {"guard": "RuntimeMemoryCap", "resource": "memory", "clamped": false,
           "message": "The memory limit 559Mi leaves room for --max-old-space-size=384 (env NODE_OPTIONS): it needs at least 480Mi."}
        ]
      }
    ],
    "policy": {
      "memoryLimit": "limit-equals-request",
      "cpuLimit": "no-limit",
      "memoryRequestPercentile": 95,
      "runtimeMemoryCap": "enabled",
      "source": "default"
    },
    "autoscalingFit": {
      "rule": "hpaCPUWithSteadyMemory",
      "cpu": {
        "currentController": {"kind": "hpa", "name": "example-api", "metric": "cpu Utilization", "targetUtilization": 60},
        "suggestedController": {"kind": "hpa", "name": "example-api", "metric": "cpu Utilization", "targetUtilization": 60},
        "change": false,
        "reason": "Keep HPA example-api scaling on cpu Utilization; a VPA must not also control cpu, because it would change the requests the HPA utilization is relative to.",
        "evidence": {"peakToBaseline": "2.11", "container": "app", "spikeThreshold": "2.00", "steady": false}
      },
      "memory": {
        "currentController": {"kind": "none"},
        "suggestedController": {"kind": "vpa", "controlledResources": ["memory"]},
        "change": true,
        "reason": "Memory has no autoscaler and is steady (P99/P50 1.13, spiky from 2.00): a VPA with controlledResources [memory] can size the memory requests alongside HPA example-api, which keeps scaling on cpu.",
        "evidence": {"peakToBaseline": "1.13", "container": "app", "spikeThreshold": "2.00", "steady": true}
      }
    }
  }
}
```

### Fields

| Field | Description |
|-------|-------------|
| `analyzedAt`, `analysisWindow` | When the last analysis ran and the window it used |
| `strategy` | Strategy of the FitProfile that produced the recommendation (`percentile`, `dsp`, `arima`) |
| `containers[].role` | `Sidecar` or `Init` for an init container ([Native sidecars and init containers](configuration.md#native-sidecars-and-init-containers)); absent for other containers |
| `containers[]` | One entry per container, sorted by name. Containers of the workload without usage samples, or excluded by `spec.excludeContainers`, are listed without values and with a `reason`. |
| `containers[].cpu`, `containers[].memory` | `request` and `limit` derivations, and the `reason` of the autoscaler adjustment from `status.scaling` (absent without autoscalers) |
| `containers[].guards[]` | The guards the recommendation passed, in order: `guard` (`Autoscaler`, `PeakPodMemory`, `ObservedPeak`, `RuntimeMemoryCap`, `ScalingTarget`, `OOMHistory`, `CPUThrottling`, `LimitRange`, `NodeAllocatable`), `resource`, `clamped` (`true` when the guard changed a value) and a `message` |
| `containers[].warnings[]` | What to act on, for example a runtime cap to lower together with the memory limit, a LimitRange that contradicts the policy, a cap larger than any node, a setting that could not be read (a variable from a ConfigMap, a malformed value), or cpu throttling that [was not detected due to lack of signal](configuration.md#throttling-not-detected) |
| `containers[].runtimeMemoryCaps[]` | The runtime caps found in the container spec: `runtime` (`nodejs`, `jvm`, `go`), `setting` as written, `source` (`command`, `args` or `env NAME`), `cap` and `minimumLimit` (cap plus overhead) |
| `policy` | The applied [recommendation policy](configuration.md#recommendationpolicy): `memoryLimit`, `memoryHeadroomPercent` (request-plus-headroom), `cpuLimit`, `cpuLimitRatio` (limit-ratio), `memoryRequestPercentile`, `runtimeMemoryCap` (`enabled`, `disabled`, or `unavailable` in metrics-only mode) and `source` (`default`, `Atelier`, `Tailoring` or `Atelier+Tailoring`) |
| `limitRange` | The combined `Container` constraints of the namespace's LimitRanges (`names`, `min`, `max`, `default`, `maxLimitRequestRatio`); absent without LimitRanges |
| `request`, `limit` | `value` (the recommended quantity) and its `steps`. Without a recommendation, `value` and `steps` are absent and `reason` says why, for example when no usage was measured. |
| `steps[]` | In the order they ran. The `output` of the last step is `value`. |
| `steps[].key` | Stable identifier of the step; see the table below |
| `steps[].label` | Plain-English description |
| `steps[].basis` | `total` (summed over all pods), `averagePerPod` (the total divided by the replica count, or a value derived from it), `busiestPod` (usage of the pod with the highest usage at each step), or `rule` (a bound, rounding or policy, not usage) |
| `steps[].inputs[]`, `steps[].output` | `value` as a decimal string with its `unit`: `millicores`, `bytes`, `percent` or `replicas`. Inputs have a `name`. Raw values keep up to three decimals; quantities are whole millicores or bytes. |
| `autoscalingFit` | Advice only: Sartor never creates or modifies autoscalers. Absent when no container was analyzed. |
| `autoscalingFit.rule` | The rule that suggests a change, or `noChange` |
| `autoscalingFit.cpu`, `autoscalingFit.memory` | `currentController` and `suggestedController` (`kind` `hpa`, `keda`, `vpa` or `none`; `name`; `metric` and `targetUtilization` for horizontal autoscalers; `updateMode`, `controlledResources` and, when it does not control every container, `containers` for a VPA), whether they differ (`change`), a `reason`, and the `evidence` |
| `evidence` | `peakToBaseline`: the highest P99/P50 usage ratio over the containers and the `container` it belongs to; `spikeThreshold`: the ratio from which usage is spiky; `steady`: `true` when every container's ratio is known and below the threshold, `false` when one is at or above it, absent when unknown. Only measured when an autoscaler targets the workload. |
| `reason` | Present when there is nothing to explain |

### Steps

| Key | Basis | Recorded by |
|-----|-------|-------------|
| `p95`, `p99` | `busiestPod` | Percentile strategy (requests from P95, limits from P99), and the ARIMA and DSP strategies when they fall back to percentiles. The DSP strategy adds the reason to the label. It also uses them when they are above its prediction |
| `runPeak` | `busiestPod` | [Jobs](target-kinds.md#jobs): the highest usage of a pod in the last runs |
| `forecastUpperBound` | `busiestPod` | ARIMA strategy: the highest upper bound of the forecast's prediction interval |
| `dspPrediction`, `dspPredictionMax` | `busiestPod` | DSP strategy: the P95 (requests) and the maximum (limits) of the next cycle predicted from the usage history |
| `requestsBuffer`, `limitsBuffer` | `busiestPod` | The FitProfile buffer; for a value predicted by the DSP strategy, its `marginFraction` |
| `maxChange` | `rule` | The change from the current value limited to `maxChangePercent` |
| `minCPU`, `maxCPU`, `minMemory`, `maxMemory` | `rule` | Safety rails |
| `resourceQuota` | `rule` | Capped at the namespace ResourceQuota |
| `totalMedian` | `total` | HPA alignment: median over the window of the usage summed over all pods |
| `divideByReplicas` | `averagePerPod` | HPA alignment: divided by the typical replica count (the median of the replica history clamped to the HPA bounds, else the current count) |
| `busiestPodMedian` | `busiestPod` | HPA alignment when the summed usage is not known |
| `divideByTargetUtilization` | `averagePerPod` or `busiestPod` | HPA alignment: divided by the Utilization target; the basis of the usage it divides |
| `baselineP50`, `baselineBuffer` | `busiestPod` | VPA sizing of spiky usage: the busiest pod's median plus 20% |
| `lowerToBaseline` | `rule` | VPA sizing: the per-pod request replaced by the baseline |
| `roundUp`, `maxValue`, `minimumValue` | `rule` | HPA and VPA sizing: rounded up to whole millicores or MiB, bounded to the largest quantity, or raised to 1m / 1Mi |
| `oomFloor` | `rule` | Memory of an OOM-killed container kept at its current value |
| `oomIncrease` | `rule` | Memory limit (the request of a container without a limit) raised to 20% above what the container had when it was OOM-killed |
| `throttleFloor` | `rule` | CPU request of a throttled container kept at its current value |
| `throttleIncrease` | `rule` | CPU limit of a throttled container raised to 50% above the average limit it was throttled at, or kept at its current value |
| `cpuRequestFloor` | `rule` | CPU request raised to the usage at which an autoscaler with a fixed target adds pods |
| `scalingTargetWaiting` | `rule` | A request kept at its current value until the target of the autoscaler can be converted |
| `scalingTargetFloor` | `rule` | A limit raised to leave room above the usage at which an autoscaler with a fixed target adds pods |
| `utilizationGuard` | `rule` | A request sized per pod raised so the estimated utilization stays within an autoscaler's Utilization target |
| `peakPodFloor` | `rule` | Memory request raised to `memoryRequestPercentile` of the busiest pod |
| `limitEqualsRequest`, `requestPlusHeadroom` | `rule` | Memory limit policy: the limit set from the request, and under `limit-equals-request` the request raised to a raised limit |
| `observedPeakFloor` | `rule` | Memory limit raised to the strategy's limit (P99 of the busiest pod plus the limits buffer) |
| `runtimeMemoryCap` | `rule` | Memory limit raised to a runtime cap plus overhead |
| `cpuLimitRatio` | `rule` | CPU limit policy `limit-ratio`: the request times the ratio |
| `limitRangeMin`, `limitRangeMax`, `limitRangeRequiresLimit`, `limitRangeRatio` | `rule` | Values brought within the namespace's LimitRange |
| `nodeAllocatable` | `rule` | Memory request lowered to the largest node's allocatable memory |
| `limitCoversRequest` | `rule` | A limit raised to the request, because Kubernetes rejects a limit below the request |

Without an HPA Utilization adjustment (no HPA, an HPA on other metrics, fixed replicas, a workload typically scaled to zero, or no replica history) no step has the `averagePerPod` basis: the values come from the busiest pod.

### Autoscaling Fit Rules

Rules are tried in order; the first whose conditions all hold applies. When none does, every resource keeps its current controller and the reason names the first unmet condition of the first rule.

| Rule | Conditions | Suggestion |
|------|-----------|------------|
| `hpaCPUWithSteadyMemory` | Not a DaemonSet; exactly one HPA or KEDA ScaledObject, and it scales on cpu (a Utilization target or another cpu metric); no autoscaler acts on memory; no VPA targets the workload; memory usage is steady | Keep the horizontal autoscaler on cpu, and add a VPA with `controlledResources: [memory]` |

A VPA is never suggested for cpu while a horizontal autoscaler scales on cpu, as the two would fight over the cpu request. A VPA counts as the current controller of a resource in any `updateMode`, including `Off`, when one of its container policies controls that resource for at least one container. An HPA owned by a KEDA ScaledObject is reported as `keda` with the ScaledObject's name.

## Savings

`GET /api/v1/analytics/savings` estimates the resources the latest recommendations would free (or need) across all Tailorings, from Tailoring status only. It needs neither OpenCost nor a metrics query.

For every container of a Tailoring's last analysis that has both a current and a recommended request, the saving is `(current request - recommended request) x replicas`, per resource. Positive savings add to `reclaimable`, negative ones to `increase`, so an increase in one container never hides a decrease in another. Quantities in any unit (`250m`, `1.5`, `512Mi`, `1Gi`, `1048576Ki`, plain bytes) are converted to **cores** and **GiB** (2^30 bytes).

A Tailoring is included when it has a last analysis, a replica count (`status.lastAnalysis.replicas`) and at least one container with both a current and a recommended CPU or memory request. Otherwise it is counted as skipped, with the first reason that applies: `skippedNoAnalysis`, `skippedTargetNotFound` (the last analysis did not find the workload, for example because it was deleted), `skippedNoReplicas`, `skippedNoCurrentRequest`. After a [change of the target](#changing-the-target) it counts as `skippedNoAnalysis` until the new workload is analyzed. In an included Tailoring, a resource without both requests (for example no CPU request set) is left out of that container's saving. Negative or implausibly large quantities (above 2^20 cores or 2^50 bytes) are treated as missing.

| Parameter | Required | Description |
|-----------|----------|-------------|
| `cpuPricePerCoreHour` | no | Price of one core for one hour. A number from 0 to 1e9. |
| `memPricePerGiBHour` | no | Price of one GiB of memory for one hour. A number from 0 to 1e9. |
| `pricingProvider` | no | Use the [built-in prices](#built-in-prices) of `aws`, `azure` or `gcp` |
| `pricingRegion` | no | Region of `pricingProvider`, for example `eu-central-1`; the provider's default region when left out |

Prices that the request does not give come from [`spec.pricing`](configuration.md#pricingconfig) of the Atelier. Without it there are no default prices: a response without a price parameter has no `cost` and no `pricing`. The order is: price parameters, `pricingProvider`, the prices in `spec.pricing`, its `source`. `pricingProvider` prices both resources, so nothing from `spec.pricing` is used with it.

Without `spec.pricing`, and with only `cpuPricePerCoreHour` or only `memPricePerGiBHour`, the cost covers only that resource. These prices are in whatever currency they are given in. The monthly figures are the hourly ones x 730.

With `pricingProvider`, both resources are priced from the built-in table. `cpuPricePerCoreHour` and `memPricePerGiBHour` each replace the built-in price of their resource, for example to use a negotiated CPU price with the listed memory price; give it in USD then, the currency of the table.

### Response

```json
{
  "success": true,
  "data": {
    "totals": {
      "cpu": {"reclaimableCores": 12.5, "increaseCores": 1.25, "netCores": 11.25, "totalRequestedCores": 90, "netPercent": 12.5},
      "memory": {"reclaimableGiB": 40, "increaseGiB": 2.5, "netGiB": 37.5, "totalRequestedGiB": 300, "netPercent": 12.5},
      "cost": {
        "reclaimablePerHour": 0.7, "increasePerHour": 0.0625, "netPerHour": 0.6375,
        "reclaimablePerMonth": 511, "increasePerMonth": 45.625, "netPerMonth": 465.375
      }
    },
    "byCluster": [
      {"cluster": "example-cluster", "tailorings": 8, "cpu": {}, "memory": {}, "cost": {}}
    ],
    "byNamespace": [
      {"cluster": "example-cluster", "namespace": "example-namespace", "tailorings": 3, "cpu": {}, "memory": {}, "cost": {}}
    ],
    "tailorings": {"total": 10, "included": 8, "skippedNoAnalysis": 1, "skippedTargetNotFound": 0, "skippedNoReplicas": 1, "skippedNoCurrentRequest": 0},
    "pricing": {"cpuPricePerCoreHour": 0.04, "memPricePerGiBHour": 0.005, "source": "override"}
  }
}
```

| Field | Description |
|-------|-------------|
| `totals` | Sum over all included Tailorings |
| `byCluster` | One entry per `spec.target.cluster`, sorted by cluster. Tailorings without a cluster are grouped under `""`. |
| `byNamespace` | One entry per cluster and **workload** namespace (`spec.target.namespace`, or the Tailoring's namespace), sorted by cluster then namespace |
| `tailorings` (in groups) | Number of included Tailorings in the group |
| `cpu`, `memory` | `reclaimable*` sums the decreases, `increase*` the increases (both non-negative), `net*` is reclaimable minus increase |
| `cpu.totalRequestedCores`, `memory.totalRequestedGiB` | Current requests x replicas, summed over every container of the included Tailorings that has a valid current request (also containers without a recommendation) |
| `cpu.netPercent`, `memory.netPercent` | `netCores` / `totalRequestedCores` (`netGiB` / `totalRequestedGiB`) x 100: positive when requests shrink, negative when they grow. `null` when the total is zero (no included Tailorings, zero replicas, or no current requests). |
| `cost` | Only with a price: the same three figures priced per hour and per month (730 hours) |
| `tailorings` (top level) | How many Tailorings exist, were included and were skipped, by reason |
| `pricing` | The prices used; absent without a price parameter and without `spec.pricing` |
| `pricing.source` | `static` when a price comes from the built-in table, `opencost` when one comes from OpenCost, `override` when all prices were given in the request or in `spec.pricing` |
| `pricing.provider`, `pricing.region`, `pricing.currency`, `pricing.asOf` | With `source: static`: the table row used, and the day its price was read from the provider. With `source: opencost` only `asOf`, the day the price was computed: OpenCost does not report its currency. |
| `pricing.note` | Why the source in `spec.pricing` was not used, or why a resource has no price. Absent when there is nothing to report. |

With no Tailorings the response is `200` with zero totals, `netPercent: null`, and empty `byCluster` and `byNamespace` lists.

### Status Codes

| Status | When |
|--------|------|
| `200` | Report, including an empty one |
| `400` | A price parameter is empty, not a number, negative, `NaN`, or above 1e9 (which also rejects infinity); `pricingProvider` or `pricingRegion` is unknown (the error lists the valid values), empty or given more than once; `pricingRegion` without `pricingProvider` |
| `405` | Method other than `GET` |
| `500` | Tailorings cannot be listed |

### Example

```bash
curl -H "X-API-Key: $API_KEY" \
  "http://localhost:8080/api/v1/analytics/savings?cpuPricePerCoreHour=0.04&memPricePerGiBHour=0.005"

curl -H "X-API-Key: $API_KEY" \
  "http://localhost:8080/api/v1/analytics/savings?pricingProvider=aws&pricingRegion=eu-central-1"
```

### Built-in prices

Sartor ships a price per core and per GiB for the regions of AWS, Azure and Google Cloud. They are the providers' public on-demand Linux list prices in USD, read on the day in `pricing.asOf`. The server never fetches prices.

| `pricingProvider` | Default region | Machine types |
|-------------------|----------------|---------------|
| `aws` | `us-east-1` | `c7i.xlarge`, `m7i.xlarge`, `r7i.xlarge` |
| `azure` | `eastus` | `Standard_D4ls_v6`, `Standard_D4s_v6`, `Standard_E4s_v6` |
| `gcp` | `us-central1` | `n4-highcpu-4`, `n4-standard-4`, `n4-highmem-4` |

Providers sell machines, not cores, so the unit prices are derived: the three machine types have 4 vCPUs and 2, 4 and 8 GiB per vCPU, and the price per vCPU and per GiB is the least-squares fit to their list prices in the region. The fitted price of a machine is within 5.3% of its list price; [`hack/pricing`](../hack/pricing/README.md) has the details, the sources and the generator. One core counts as one vCPU.

The result is an estimate for comparison, not a bill. It leaves out discounts (savings plans, reservations, committed use, spot), disks, network and managed control plane fees, and other machine families have other prices. Freed requests save money only once nodes are removed. For your own rates, give `cpuPricePerCoreHour` and `memPricePerGiBHour`.

A region where a machine type has no list price is not in the table; use a nearby region or explicit prices for it.

#### GPU machines

For nodes with NVIDIA GPUs, Sartor ships the price of the whole machine instead, per machine type and region. They are the public on-demand Linux list prices in USD, read on 2026-12-30 from the [EC2 price list](https://docs.aws.amazon.com/awsaccountbilling/latest/aboutv2/price-changes.html), the [Azure Retail Prices API](https://learn.microsoft.com/rest/api/cost-management/retail-prices/azure-retail-prices) and Google Cloud's [accelerator-optimized machine type pricing](https://cloud.google.com/products/compute/pricing/accelerator-optimized). They don't change the CPU and memory prices above, and are used in the [GPU report](gpu.md).

| Provider | Machine types |
|----------|---------------|
| AWS | `g4dn`, `g5`, `g6`, `gr6`, `g6e`, `g7`, `g7e`, `p3`, `p3dn`, `p4d`, `p4de`, `p5`, `p5e`, `p5en`, `p6-b200`, `p6-b300` |
| Azure | `NCasT4_v3`, `NCads_A100_v4`, `NCads_H100_v5`, `NC_RTXPRO6000BSE_v6`, `NDasr_v4`, `NDamsr_A100_v4`, `NDisr_H100_v5`, `NDisr_H200_v5`, `NVads_A10_v5`, only sizes with whole GPUs |
| Google Cloud | `a2`, `a3`, `g2`, `g4`; `a2` and `a3` in `us-central1` only, because the price page has no on-demand price for them elsewhere |

A machine type or region that is not in the table has no price. Sartor doesn't use the price of another region or type for it. When the machine type of a node is unknown, the price is that of the machine with the same GPUs whose CPUs and memory are closest. For your own prices, set [`spec.pricing.gpus`](configuration.md#pricingconfig).

#### Node machines

For [nodes that can't be removed](consolidation.md#prices), Sartor ships the price of whole machines of nearly all machine types: on-demand Linux list prices in USD for each region, read on 2026-12-31 from the [EC2 price list](https://docs.aws.amazon.com/awsaccountbilling/latest/aboutv2/price-changes.html), the [Azure Retail Prices API](https://learn.microsoft.com/rest/api/cost-management/retail-prices/azure-retail-prices) and Google Cloud's [machine type pricing](https://cloud.google.com/products/compute/pricing). Most are stored as one price per family, such as `m7i.*`, times the size of the machine. That is at most 1% off; a type that is further away has its own price. They don't change the CPU and memory prices above.

## Workload Savings

`GET /api/v1/analytics/savings/workloads` drills the [savings](#savings) down to one row per Tailoring (one workload), with the same inclusion rules and math: the `cpu`, `memory` and `cost` figures of the included rows of a cluster add up to its `byCluster` entry, those of a cluster and workload namespace to its `byNamespace` entry, and all of them to `totals`. Excluded Tailorings are listed too, with the reason, so a UI can show them.

### Parameters

All parameters are optional; unknown parameters are ignored. Filters combine with AND. List filters accept several values, comma-separated or repeated (`direction=over,mixed` or `direction=over&direction=mixed`), and match any of them; an empty list filter does not filter. Enum values, `kind` and `sort` are case-insensitive. The other parameters may be given at most once.

| Parameter | Default | Description |
|-----------|---------|-------------|
| `cluster` | | List: `spec.target.cluster` values |
| `namespace` | | List: **workload** namespaces (`workloadNamespace`, the namespace `byNamespace` groups by); Kubernetes namespace names |
| `kind` | | List: workload kinds, for example `Deployment`, `StatefulSet`, `DaemonSet` |
| `direction` | | List: `over`, `under`, `unchanged`, `mixed`. Excluded rows have no direction and never match. |
| `autoscalerKind` | | List: `HPA`, `KEDA`, `VPA`, or `none` for workloads without autoscalers. A row matches when it has any of the listed kinds. |
| `conflicts` | | `true`: only rows with autoscaler conflicts; `false`: only rows without |
| `included` | | `true`: only included rows; `false`: only excluded rows |
| `search` | | Case-insensitive substring of the Tailoring name or the workload name, up to 253 characters; empty does not filter |
| `sort` | `cluster` | A row field: `cluster`, `namespace`, `tailoring`, `workloadKind`, `workloadName`, `workloadNamespace`, `replicas`, `cpu.currentPerPodCores`, `cpu.recommendedPerPodCores`, `cpu.totalRequestedCores`, `cpu.totalRecommendedCores`, `cpu.reclaimableCores`, `cpu.increaseCores`, `cpu.netCores`, `cpu.netPercent`, the same eight `memory.*GiB`/`memory.netPercent` fields, `cost.reclaimablePerHour`, `cost.increasePerHour`, `cost.netPerHour`, `cost.reclaimablePerMonth`, `cost.increasePerMonth`, `cost.netPerMonth` (`cost.*` only with a price parameter or `spec.pricing`), `autoscalerConflicts` |
| `order` | `asc` | `asc` or `desc` |
| `limit` | `50` | Rows per page, an integer from 1 to 500 |
| `offset` | `0` | Rows to skip, an integer from 0 to 2147483647 |
| `cpuPricePerCoreHour`, `memPricePerGiBHour`, `pricingProvider`, `pricingRegion` | | As for the [savings](#savings): add `cost` to the rows and the totals |

Rows with a `null` sort value (excluded rows for numeric fields, `netPercent: null`) come last in either order. Ties, and every sort, are then ordered by `cluster`, `workloadNamespace`, `namespace` and `tailoring`, ascending, so the order is stable across pages. Page through with `offset = nextOffset` until `nextOffset` is `null`.

### Response

```json
{
  "success": true,
  "data": {
    "workloads": [
      {
        "cluster": "example-cluster",
        "namespace": "example-namespace",
        "tailoring": "example-app",
        "workloadKind": "Deployment",
        "workloadName": "example-app",
        "workloadNamespace": "example-namespace",
        "included": true,
        "excludedReason": null,
        "replicas": 3,
        "direction": "over",
        "cpu": {
          "currentPerPodCores": 1, "recommendedPerPodCores": 0.5,
          "totalRequestedCores": 3, "totalRecommendedCores": 1.5,
          "reclaimableCores": 1.5, "increaseCores": 0, "netCores": 1.5, "netPercent": 50
        },
        "memory": {
          "currentPerPodGiB": 1, "recommendedPerPodGiB": 0.5,
          "totalRequestedGiB": 3, "totalRecommendedGiB": 1.5,
          "reclaimableGiB": 1.5, "increaseGiB": 0, "netGiB": 1.5, "netPercent": 50
        },
        "cost": {
          "reclaimablePerHour": 0.0675, "increasePerHour": 0, "netPerHour": 0.0675,
          "reclaimablePerMonth": 49.275, "increasePerMonth": 0, "netPerMonth": 49.275
        },
        "autoscalerKinds": ["HPA"],
        "autoscalerConflicts": 0
      },
      {
        "cluster": "example-cluster",
        "namespace": "example-namespace",
        "tailoring": "example-worker",
        "workloadKind": "Deployment",
        "workloadName": "example-worker",
        "workloadNamespace": "example-namespace",
        "included": false,
        "excludedReason": "noReplicas",
        "replicas": null,
        "direction": null,
        "cpu": null,
        "memory": null,
        "autoscalerKinds": ["KEDA", "VPA"],
        "autoscalerConflicts": 1
      }
    ],
    "total": 2,
    "offset": 0,
    "limit": 50,
    "nextOffset": null,
    "sort": "cluster",
    "order": "asc",
    "totals": {
      "cpu": {"reclaimableCores": 1.5, "increaseCores": 0, "netCores": 1.5, "totalRequestedCores": 3, "netPercent": 50},
      "memory": {"reclaimableGiB": 1.5, "increaseGiB": 0, "netGiB": 1.5, "totalRequestedGiB": 3, "netPercent": 50},
      "cost": {
        "reclaimablePerHour": 0.0675, "increasePerHour": 0, "netPerHour": 0.0675,
        "reclaimablePerMonth": 49.275, "increasePerMonth": 0, "netPerMonth": 49.275
      }
    },
    "tailorings": {"total": 2, "included": 1, "skippedNoAnalysis": 0, "skippedTargetNotFound": 0, "skippedNoReplicas": 1, "skippedNoCurrentRequest": 0},
    "pricing": {"cpuPricePerCoreHour": 0.04, "memPricePerGiBHour": 0.005, "source": "override"}
  }
}
```

| Field | Description |
|-------|-------------|
| `namespace`, `tailoring` | The Tailoring (use with `GET /api/v1/tailorings/{namespace}/{name}`) |
| `cluster`, `workloadKind`, `workloadName`, `workloadNamespace` | The target workload; the kind is passed through as written in the Tailoring |
| `workloadGroup`, `workloadComponent` | The API group unless it is `apps`, and the component, for [target kinds](target-kinds.md); otherwise absent |
| `included` | Whether the row counts in the savings totals |
| `excludedReason` | `null` when included; otherwise the first that applies: `noAnalysis` (no last analysis yet), `targetNotFound` (the last analysis did not find the workload), `noReplicas` (no replica count, or for jobs no `podSecondsPerDay`), `noCurrentRequest` (no container with both a current and a recommended CPU or memory request) |
| `replicas` | `status.lastAnalysis.replicas`, also for excluded rows; `null` when unknown or when the workload was not found |
| `podSecondsPerDay` | `status.lastAnalysis.podSecondsPerDay`; only for [jobs](target-kinds.md#savings), whose `replicas` are `null` |
| `direction` | From the sign of the per-pod net CPU and memory change: `over` (requests go down; one resource may be unchanged), `under` (requests go up), `mixed` (one goes down, the other up), `unchanged` (no net change). It does not depend on the replica count, so a workload scaled to zero still has one. `null` for excluded rows. |
| `cpu.currentPerPodCores`, `memory.currentPerPodGiB` | Sum of the current requests of one pod (containers with a valid current request) |
| `cpu.recommendedPerPodCores`, `memory.recommendedPerPodGiB` | The same with the recommendation applied; a container without both requests keeps its current request, so `current - recommended` is the net change |
| `cpu.totalRequestedCores`, `cpu.totalRecommendedCores`, `memory.totalRequestedGiB`, `memory.totalRecommendedGiB` | The per-pod figures x `replicas` |
| `cpu.reclaimableCores`, `cpu.increaseCores`, `cpu.netCores`, `cpu.netPercent` (and the `memory` equivalents) | As in the savings groups: the decreases and increases of the containers (not netted against each other), their difference, and the difference as a percentage of the requested total: positive when requests shrink, negative when they grow, `null` when the requested total is zero (zero replicas or zero current requests) |
| `cpu`, `memory` | `null` for excluded rows |
| `cost` | Only with a price, and only for included rows |
| `autoscalerKinds`, `autoscalerConflicts` | As in the [Tailoring list](#tailoring-list) |
| `total` | Number of rows matching the filters, over all pages |
| `nextOffset` | Offset of the next page; `null` on the last page or beyond it |
| `sort`, `order` | The sort applied, with the field name as listed above |
| `totals`, `tailorings` | Savings totals and Tailoring counts of all rows matching the filters, over all pages. Without filters they equal the savings `totals` and `tailorings`. |
| `pricing` | The prices used, as in the [savings](#savings) response |

An empty result, or an offset beyond the end, is a `200` with `"workloads": []`, `nextOffset: null`, and the `total` and `totals` of the matching rows.

### Status Codes

| Status | When |
|--------|------|
| `200` | A page of rows, possibly empty |
| `400` | Malformed query string; an unknown `direction`, `autoscalerKind`, `sort` or `order` value; `conflicts` or `included` not `true` or `false`; an invalid `namespace` or `kind`; `search` longer than 253 characters; `limit` or `offset` out of range or not an integer; a `cost.*` sort without a price; a single-value parameter given more than once; an invalid price, `pricingProvider` or `pricingRegion` |
| `405` | Method other than `GET` |
| `500` | Tailorings cannot be listed |

### Example

```bash
curl -H "X-API-Key: $API_KEY" \
  "http://localhost:8080/api/v1/analytics/savings/workloads?cluster=example-cluster&namespace=example-namespace&direction=over,mixed&sort=cpu.netCores&order=desc&limit=25"
```

## Top Gains

`GET /api/v1/analytics/top-gains` lists the containers with the largest reclaimable requests, computed exactly like the [savings](#savings) (`(current - recommended request) x replicas`, from included Tailorings only), in two rankings: by reclaimable CPU and by reclaimable memory. Containers without a positive saving for a resource are not in that resource's list. Ties are ordered by cluster, Tailoring namespace, Tailoring name and container.

| Parameter | Required | Default | Description |
|-----------|----------|---------|-------------|
| `limit` | no | `20` | Maximum entries per list; an integer from 1 to 200 |

### Response

```json
{
  "success": true,
  "data": {
    "limit": 20,
    "byCPU": [
      {
        "cluster": "example-cluster",
        "namespace": "example-namespace",
        "tailoring": "my-app",
        "workloadKind": "Deployment",
        "workloadName": "my-app",
        "workloadNamespace": "example-namespace",
        "container": "app",
        "replicas": 3,
        "currentRequests": {"cpu": "1", "memory": "1Gi"},
        "recommendedRequests": {"cpu": "500m", "memory": "512Mi"},
        "cpuSavingCores": 1.5,
        "memorySavingGiB": 1.5
      }
    ],
    "byMemory": [],
    "tailorings": {"total": 10, "included": 8, "skippedNoAnalysis": 1, "skippedTargetNotFound": 0, "skippedNoReplicas": 1, "skippedNoCurrentRequest": 0}
  }
}
```

| Field | Description |
|-------|-------------|
| `namespace`, `tailoring` | The Tailoring (use with `GET /api/v1/tailorings/{namespace}/{name}`) |
| `workloadKind`, `workloadName`, `workloadNamespace`, `cluster` | The target workload; `workloadGroup` and `workloadComponent` as in [Workload Savings](#workload-savings) |
| `currentRequests`, `recommendedRequests` | Per-pod requests as Kubernetes quantities; a resource without a request is absent |
| `replicas`, `podSecondsPerDay` | `status.lastAnalysis.replicas`, or for jobs `0` and `podSecondsPerDay` |
| `cpuSavingCores`, `memorySavingGiB` | `(current - recommended) x replicas`: positive when reclaimable, negative when an increase is needed, absent when either request is missing |
| `tailorings` | As for the savings endpoint |

### Status Codes

| Status | When |
|--------|------|
| `200` | Rankings, possibly empty |
| `400` | `limit` is empty, not an integer, below 1 or above 200 |
| `405` | Method other than `GET` |
| `500` | Tailorings cannot be listed |

## Verified Savings

`GET /api/v1/analytics/verified-savings` lists the merged pull and merge requests in the [change records](#change-records) of all Tailorings, with their [verification](#verification-after-the-merge), and adds up what the verified ones saved. It reads only the status of the Tailorings.

It accepts the price parameters of the [savings endpoint](#savings), including the [built-in prices](#built-in-prices), and uses the same default prices from [`spec.pricing`](configuration.md#pricingconfig).

```json
{
  "success": true,
  "data": {
    "totals": {"cpuCores": 1.5, "memoryGiB": 0.75, "cost": {"netPerMonth": 46.54}},
    "pricing": {"cpuPricePerCoreHour": 0.04, "memPricePerGiBHour": 0.005, "source": "override"},
    "counts": {"awaitingRollout": 0, "observing": 1, "verified": 1, "regressed": 0, "inconclusive": 0},
    "changes": [
      {
        "cluster": "",
        "namespace": "apps",
        "tailoring": "example-web",
        "provider": "github",
        "prNumber": 14,
        "prUrl": "https://github.com/example/platform/pull/14",
        "phase": "Observing",
        "message": "The values are live. Watching for OOM kills and cpu throttling until 2026-12-07 08:00 UTC.",
        "mergedAt": "2026-12-04T07:10:00Z",
        "rolledOutAt": "2026-12-04T08:00:00Z",
        "observeUntil": "2026-12-07T08:00:00Z",
        "cpuCores": 2,
        "memoryGiB": 1
      },
      {
        "cluster": "",
        "namespace": "apps",
        "tailoring": "example-api",
        "provider": "github",
        "prNumber": 12,
        "prUrl": "https://github.com/example/platform/pull/12",
        "phase": "Verified",
        "message": "No OOM kills and no added cpu throttling in the 3 days after the rollout.",
        "mergedAt": "2026-12-01T10:00:00Z",
        "rolledOutAt": "2026-12-01T14:12:00Z",
        "observeUntil": "2026-12-04T14:12:00Z",
        "cpuCores": 1.5,
        "memoryGiB": 0.75
      }
    ]
  }
}
```

| Field | Description |
|-------|-------------|
| `totals` | Decrease of the requests by the changes in phase `Verified`, times the replicas at the merge; negative when requests grew. `cost.netPerMonth` counts 730 hours and is absent without a price |
| `pricing` | The prices used, with the fields of [Savings](#savings); absent without a price parameter and without `spec.pricing` |
| `counts` | Number of merged changes in each phase |
| `changes` | The merged changes, newest merge first. `namespace` and `tailoring` name the Tailoring |
| `changes[].cpuCores`, `memoryGiB` | The decrease of the requests times the replicas. For a verified change, only what is still in place; otherwise what was written. Absent when the replicas or the values are unknown |

- A verified change counts only as far as it is still in place at the last analysis: when its values are raised again, by hand or by a later change, its saving shrinks, down to zero when it is reverted. The same saving never counts twice when a change is reverted and made again.
- Changes of a workload that was deleted or is [no longer the target](#changing-the-target) stay in the report with what they saved: it says what the merged changes achieved, not what is requested now.
- A Tailoring keeps its last 10 changes, so older ones are not included.

| Status | When |
|--------|------|
| `200` | A report, possibly empty |
| `400` | A price parameter is invalid, as for the [savings](#savings), or the query string is malformed |
| `405` | Method other than `GET` |
| `500` | Tailorings cannot be listed |

## Fleet Overview

`GET /api/v1/analytics/fleet` returns the total CPU and memory requests, limits and average usage over time, for overview charts, together with what Sartor recommended and what its merged pull requests changed.

Requests, limits and usage are read from the metrics backend for the whole window, so they also cover the time before Sartor was installed, as far back as the backend keeps data. Recommendations and merges come from the status of the Tailorings (`recommendationHistory` and `changes`), so they start when a Sartor version that records them is installed, with its CRDs. They are lost when a Tailoring is deleted.

### Parameters

| Parameter | Default | Description |
|-----------|---------|-------------|
| `scope` | `managed` | `managed`: the workloads with a Tailoring; `all`: every pod in the metrics backend |
| `window` | `168h` | `168h` (1h steps), `336h` (2h steps) or `720h` (4h steps) |
| `cluster` | | List: values of the cluster label or attribute; needs an Atelier with `prometheus.clusterLabel`, `metricsSource.clickhouse.clusterAttribute` or `metricsSource.datadog.clusterTag` |
| `namespace` | | List: workload namespaces |

List parameters accept several values, comma-separated or repeated. Unknown parameters are ignored.

### Response

```json
{
  "success": true,
  "data": {
    "scope": "managed",
    "workloads": 142,
    "excluded": {"notAnalyzed": 2, "invalidTarget": 0, "targetNotFound": 0},
    "window": "168h",
    "step": "1h",
    "supported": true,
    "partial": false,
    "dataFrom": "2026-12-21T14:00:00Z",
    "timestamps": [1798455600, 1798459200, 1798462800],
    "cpu": {
      "requested": [120.5, 120.5, 98.25],
      "limits": [240, 240, 196.5],
      "usage": [38.2, 41.7, 39.9],
      "recommended": [55, 55, 55],
      "containersWithoutLimit": 12
    },
    "memory": {
      "requested": [512, 512, 430],
      "limits": [768, 768, 640],
      "usage": [301.4, 305.9, null],
      "recommended": [350, 350, 350],
      "containersWithoutLimit": 0
    },
    "recommendedFrom": "2026-12-22T00:00:00Z",
    "eventsFrom": "2026-12-20T09:12:00Z",
    "events": [
      {
        "time": "2026-12-24T12:40:00Z",
        "type": "merged",
        "provider": "github",
        "number": 12,
        "url": "https://github.com/example/apps/pull/12",
        "cluster": "",
        "namespace": "apps",
        "tailoring": "example-api",
        "cpuCores": -22.25,
        "memoryGiB": -82,
        "verification": "Verified",
        "rolledOutAt": "2026-12-24T14:00:00Z"
      }
    ],
    "savings": {
      "cpuCores": [0, 0, 22.25],
      "memoryGiB": [0, 0, 82],
      "costPerMonth": [0, 0, 894.49],
      "basis": "verified",
      "pricing": {
        "cpuPricePerCoreHour": 0.038955,
        "memPricePerGiBHour": 0.004373,
        "source": "static",
        "provider": "aws",
        "region": "eu-west-1",
        "currency": "USD",
        "asOf": "2026-12-28"
      }
    },
    "errors": [{"resource": "memory", "series": "usage", "message": "..."}]
  }
}
```

| Field | Description |
|-------|-------------|
| `workloads` | Workloads with a Tailoring that match the filters: in scope `managed` the ones added up, in scope `all` for information |
| `excluded` | Tailorings that match the filters but are left out of scope `managed`: not analyzed yet, so their containers are unknown (`notAnalyzed`), with a workload that the last analysis did not find, for example because it was deleted (`targetNotFound`), or with a target that cannot be queried, such as one without a cluster when the Atelier sets a cluster label or attribute (`invalidTarget`). Absent when there are none. |
| `supported` | `false` when the metrics source cannot provide these series; `timestamps` is then empty, and `cpu` and `memory` are absent |
| `partial` | `true` when some days were not read within 12 seconds. They are `null` for now and are read in the background, newest first: repeat the request to get them. |
| `dataFrom` | First step with data (RFC 3339, UTC). Later than the start of the window when the backend has less history. Absent without any data and while `partial`. |
| `timestamps` | The steps in Unix seconds, aligned to the step in UTC, the newest last. The arrays below have one value for each. |
| `cpu`, `memory` | CPU in cores, memory in GiB. A value is `null` when there is no data at that step; it is never zero for that reason. |
| `requested`, `limits` | Total of the pending and running pods at the timestamp. A container without a limit adds nothing to `limits`. |
| `usage` | Average total usage during the step that ends at the timestamp. It is lower than the P95 that recommendations are based on. |
| `recommended` | What `requested` would be with that day's recommendations applied, see [below](#recommendations-and-merges). Absent when no recommendation is recorded in the window. |
| `containersWithoutLimit` | Containers without that limit at the last timestamp; absent when unknown |
| `recommendedFrom` | First step with a `recommended` value (RFC 3339, UTC). Absent without any and while `partial`. |
| `eventsFrom` | Since when all changes are recorded (RFC 3339, UTC); can be before the window. Absent when no change is recorded. |
| `events` | Pull and merge requests of Sartor that were merged in the window, oldest first; empty when there are none. `namespace` and `tailoring` name the Tailoring, `cluster` is that of the workload it changed, also for the filters. `cpuCores` and `memoryGiB` are the change of the requests, negative when they shrink, and absent when unknown. `verification` is the [phase](#verification-after-the-merge) of the change and `rolledOutAt` when its values were first seen live. |
| `savings` | Running total of the decreases by the `Verified` changes in `events` since the start of the window: `null` before `eventsFrom`, negative when requests grew overall. Absent when no change is recorded. `basis` is `verified`: a change counts from its merge, but only once it is verified, about three days after the rollout, and as far as it is still in place ([verified savings](#verified-savings)). |
| `savings.costPerMonth` | What `cpuCores` and `memoryGiB` cost in a month (730 hours) with the default pricing of the Atelier, [`spec.pricing`](configuration.md#pricingconfig). The whole trend uses today's prices, so it moves with the changes and not with prices. `null` where the resources are. Absent when there is no price. A resource without a price is not counted, and `pricing.note` says so. |
| `savings.pricing` | The prices used, with the fields of [Savings](#savings). `note` says why the configured source was replaced or why there is no price. Absent when the Atelier has no `spec.pricing`. |
| `errors` | Series that could not be read for at least one day, with the first message; their values are `null` on those days. `series` is the name of the field, including `recommended`. Tried again after a minute. |

### What Is Counted

- Requests and limits come from kube-state-metrics: `kube_pod_container_resource_requests`, `kube_pod_container_resource_limits`, `kube_pod_container_info` and `kube_pod_status_phase`. Finished pods don't count, although kube-state-metrics still reports their requests. Usage comes from the cAdvisor metrics that the analysis uses. With ClickHouse, the preset decides which metrics are read, see [ClickHouse](configuration.md#clickhouse); the totals are calculated the same way.
- Init containers and pod overhead are not counted. Old and new pods both count while they overlap in a rollout.
- Several replicas of kube-state-metrics or Prometheus count once.
- Scope `managed` uses the current Tailorings for the whole window, so adding a Tailoring does not look like a jump in requests. It counts the containers of each Tailoring's last analysis. A container that had no usage samples then is missing, and so are injected sidecars that the analysis does not cover.
- Scope `managed` finds the pods of a workload by their name, as described under pod matching in the [README](../README.md), and not by owner, except with ClickHouse where the k8sattributes processor adds the owner. By name, it can therefore count a pod that happens to be named like one of the workload, for example a pod `example-bcd-x2x2x` of a DaemonSet `example-bcd` for a Deployment `example`. It misses pods whose name Kubernetes shortened because it exceeded 63 characters.

### Recommendations and Merges

- A recommendation counts for its whole UTC day: the recommended request of one pod times the replicas at that analysis. A day without one uses that of up to two days before; after that the workload has none.
- `recommended` is a total of the same workloads as `requested`. In scope `managed`, a workload without a recommendation on a day counts at what it requested. In scope `all`, every pod counts at what it requested, except those of workloads with a recommendation. When these requests are unknown, the value is `null` rather than too low, and so it is on days when no workload has a recommendation.
- Because the replicas are those of the analysis, `recommended` does not follow a horizontal autoscaler during the day.
- The size of an event is the request written minus the one before, times the `replicas` of the [change record](#change-records). If there was no request but a limit, the limit counts, as Kubernetes uses it as the request. Merges from before changes were recorded have no size and are not in `savings`.
- `requested` drops later than the merge, when the change is deployed and the pods are replaced.
- A Tailoring keeps its last 10 changes. When one has reached that number, `eventsFrom` is not before the oldest of them. Older events of other Tailorings are still listed.
- Events also include Tailorings that are left out of the totals as `excluded`. In scope `all`, `events` and `savings` are the same as in scope `managed`.

### Caching and Cost

The window is read one UTC day at a time, with at most four queries in parallel. A finished day is cached for 24 hours, the current day for 5 minutes, both in memory and separately for each scope, filter and set of workloads. Requests for the same data share one set of queries. On days when only some workloads have a recommendation, and in scope `all` on every day with recommendations, the requests of one group of workloads are read as well.

With 5,600 containers scraped every 30 seconds, on Prometheus with 8 CPU cores, `168h` took 10 to 12 seconds the first time and `720h` 32 to 39 seconds, spread over several `partial` responses. Cached responses took about 0.2 seconds, most of it for reading the 1,500 Tailorings. An event takes about 220 bytes of the response.

The largest query held 1.6 million samples in memory, 3% of Prometheus' default `--query.max-samples`. If a backend refuses a query because of its limits, the series is listed in `errors`: filter by `cluster` or `namespace`, or raise the limit.

### Status Codes

| Status | When |
|--------|------|
| `200` | A report, possibly partial, with failed series, or without data |
| `400` | An unsupported `window` or `scope`, an invalid `namespace`, `cluster` without a cluster label on the Atelier, `scope` or `window` given more than once, or a malformed query string |
| `404` | There is no Atelier |
| `405` | Method other than `GET` |
| `500` | Tailorings or the credentials of the metrics source cannot be read |

## Discovery Report

With `--auto-discover`, the server scans the Deployments, StatefulSets and DaemonSets of its cluster, and the resources with a [target kind](target-kinds.md) definition, at start and on an interval, whether they have a Tailoring or not. `GET /api/v1/discovery/report` returns the last report. A scan is read-only: it creates no Tailorings and no other resources.

```json
{
  "success": true,
  "data": {
    "schemaVersion": 1,
    "generatedAt": "2026-12-28T10:00:00Z",
    "cluster": "",
    "window": "168h",
    "comparisonWindow": "720h",
    "partial": false,
    "metricsSource": "Atelier default",
    "totals": {
      "workloads": 2, "analyzed": 1, "underProvisioned": 0, "protected": 0, "signalsUnknown": 0,
      "cpuCores": 3.2, "memoryGiB": 4, "requestedCpuCores": 6, "requestedMemoryGiB": 12,
      "cost": {"reclaimablePerHour": 0.142148, "increasePerHour": 0, "netPerHour": 0.142148, "reclaimablePerMonth": 103.77, "increasePerMonth": 0, "netPerMonth": 103.77},
      "lowConfidence": {"workloads": 0, "cpuCores": 0, "memoryGiB": 0, "cost": {}}
    },
    "pricing": {"cpuPricePerCoreHour": 0.038955, "memPricePerGiBHour": 0.004373, "source": "static", "provider": "aws", "region": "eu-west-1", "currency": "USD", "asOf": "2026-12-28"},
    "workloads": [
      {
        "namespace": "apps", "kind": "Deployment", "name": "example-api", "replicas": 3,
        "containers": [{"name": "app", "current": {}, "recommended": {}}],
        "provisioning": "overProvisioned",
        "protected": false,
        "signals": [{"name": "app", "cpuThrottledPercent": 0, "oomKills": 0, "restarts": 0}],
        "confidence": {"score": 100, "level": "high"},
        "cpuCores": 3.2, "memoryGiB": 4, "requestedCpuCores": 6, "requestedMemoryGiB": 12,
        "cost": {},
        "notes": []
      }
    ],
    "skipped": [{"namespace": "apps", "kind": "Deployment", "name": "example-old", "reason": "scaledToZero"}]
  }
}
```

`data` is the report that [`sartor scan -o json`](scan.md) prints; `containers`, `current`, `recommended` and `cost` are shortened here.

| Field | Description |
|-------|-------------|
| `schemaVersion` | Changes when a field is removed or changes its meaning, not when one is added |
| `cluster` | `--auto-discover-cluster`; empty without it |
| `comparisonWindow` | The longer window that the usage was compared with for the [confidence](#recommendation-confidence); absent when no workload could be compared |
| `partial` | `true` when workloads are missing because the time ran out or a query failed; they are in `skipped` |
| `metricsSource` | Where the usage was read from |
| `totals`, `workloads[]` | `cpuCores` and `memoryGiB` are what requests shrink times the replicas, negative when they grow. `cost` is what they cost, as in [Savings](#savings); absent without a price. |
| `totals.lowConfidence` | What requests would shrink in workloads with a low confidence. Sartor does not lower them automatically, so this is not part of the other totals; `workloads` counts those concerned. |
| `totals.underProvisioned`, `totals.protected` | Workloads that have too little, and those among them that were OOM-killed or throttled |
| `totals.signalsUnknown` | Workloads of which the metrics do not tell whether they were OOM-killed or throttled. They are not known to be healthy. |
| `workloads[].group`, `component`, also in `skipped[]` | The API group unless it is `apps`, and the part of the workload, for [target kinds](target-kinds.md); otherwise absent |
| `workloads[].protected` | The workload was OOM-killed or throttled. It never counts as a saving, only with what it needs more. |
| `workloads[].reason`, `message` | Why the workload has too little, or that its signals are unavailable |
| `workloads[].signals` | OOM kills, restarts and throttling by container. A missing value is unknown, not zero. |
| `workloads[].confidence` | `score`, `level` and `reasons`, as in [Recommendation Confidence](#recommendation-confidence) |
| `workloads[].notes`, `warnings` | What to know about the figures of the workload, and problems that affect the whole report |
| `skipped[].reason` | `noMetrics`, `scaledToZero`, `timeout`, `failed`, `noPermission` (the resource that the workload belongs to could not be read) or `notSupported` (the resource does not fit its [target kind](target-kinds.md) definition); see `message` |
| `gpu` | How the GPUs of all clusters in the metrics are used, see [GPUs](gpu.md#json). Absent without GPUs. Its amounts are not part of `totals`, and must not be added to them. |
| `pricing` | The prices used; `note` says why there is none or why the configured source was replaced |

### Settings

| Server flag | Default | Description |
|-------------|---------|-------------|
| `--auto-discover` | `false` | Turns the scans on. With `--enable-analysis`, clusters with an agent are scanned too, for the [API v2](api-v2.md) only |
| `--target-kinds-config` | | File that turns off or adds [target kinds](target-kinds.md#configuration); give the controller the same |
| `--auto-discover-interval` | `6h` | Time from the end of a scan to the next one, at least `5m`. After a failed scan the next one starts after 5 minutes. While there is no Atelier, Sartor looks for one every 15 seconds and then scans. |
| `--auto-discover-namespaces` | All | Comma-separated namespaces to scan |
| `--auto-discover-cluster` | | The value of `prometheus.clusterLabel`, `metricsSource.clickhouse.clusterAttribute` or `metricsSource.datadog.clusterTag` for this cluster. Required when the Atelier sets it. |
| `--auto-discover-read-nodes` | `false` | Reads the [machine types](gpu.md#machine-types) of this cluster's GPU nodes from the Kubernetes API when the metrics don't have them |

With an Atelier, a scan uses its metrics source, `recommendationPolicy`, `safetyRails`, `prSettings.minChangePercent` and [`pricing`](configuration.md#pricingconfig). Without one it looks for a Prometheus, VictoriaMetrics or Thanos Query among the services of the cluster, and the report has no cost: the server never guesses a cloud provider. FitProfiles and the settings of Tailorings are not used, so the figures of a workload can differ from those of its Tailoring.

A scan sends about 13 queries per workload, two at a time, one to look for GPUs and about 11 more for each cluster that has some, and ends after one hour or the interval, whichever is shorter. Reports are kept in memory: they are lost on a restart, and every replica of the server scans for itself.

Besides its other permissions, the server needs `list` in the scanned namespaces, or cluster-wide without `--auto-discover-namespaces`:

| API group | Resources |
|-----------|-----------|
| `apps` | `deployments`, `statefulsets`, `daemonsets` |
| `autoscaling` | `horizontalpodautoscalers` |
| `autoscaling.k8s.io`, `keda.sh` | `verticalpodautoscalers`, `scaledobjects` |
| core | `resourcequotas`, `limitranges`; `services` only without an Atelier; `nodes`, always cluster-wide, only with `--auto-discover-read-nodes` |
| Those of the [target kinds](target-kinds.md#permissions) | Their resources, such as `rollouts` |

Only those in `apps` are required. The report lists in `warnings` which of the others could not be read.

The MCP tool `get_gpu_report` returns `gpu` of the last report.

### Status Codes

| Status | When |
|--------|------|
| `200` | The last report. When a later scan failed, `warnings` says so. |
| `404` | Discovery is off |
| `405` | Method other than `GET` |
| `503` | There is no report yet: the first scan has not finished, or it failed, and `error` says why |

## Container Usage Time Series

`GET /api/v1/prometheus/metrics` returns the CPU or memory usage of one container over time across all pods of the workload, at about 200 points per window. By default it is the usage of the busiest pod (`max`); `aggregation` selects another aggregation and `include=podCount` adds the number of pods.

| Parameter | Required | Default | Description |
|-----------|----------|---------|-------------|
| `namespace` | yes | | Namespace of the workload |
| `name` | yes | | Workload name (`podNamePrefix` is accepted as a legacy alias) |
| `containerName` | yes | | Container name |
| `resourceType` | yes | | `cpu` or `memory` |
| `kind` | no | `Deployment` | `Deployment`, `StatefulSet`, `DaemonSet`, or another [target kind](target-kinds.md) that a Tailoring targets, see [below](#other-target-kinds) |
| `component` | no | | The component, for a kind that runs several. Only needed when more than one can have a container of this name |
| `window` | no | `1h` | Go duration (`30m`, `24h`, `168h`), more than 0 and at most `744h` (31 days) |
| `cluster` | when the Atelier sets `prometheus.clusterLabel`, `metricsSource.clickhouse.clusterAttribute` or `metricsSource.datadog.clusterTag` | | Value of the cluster label or attribute; must be empty when none is set |
| `aggregation` | no | `max` | How the pods are combined at each step: `max` (the busiest pod), `avg` (the sum over the pods with samples divided by their number at that step) or `sum` (all pods together) |
| `include` | no | | `podCount` adds the number of pods with samples at each step |

Namespace, workload and container names must be valid Kubernetes names. Invalid or missing parameters, including an unknown `aggregation` or `include` value, return `400` without querying Prometheus.

Without `aggregation` and `include`, `data` is a list of `{"timestamp": <unix seconds>, "value": <number>}` of the busiest pod, with CPU as a 1m rate (5m with a ClickHouse metrics source, and the highest value since the previous point with Datadog). CPU is in **cores**, memory in **MiB**.

With `aggregation` or `include`, `data` is an object:

```json
{
  "aggregation": "avg",
  "resourceType": "cpu",
  "unit": "cores",
  "rateWindow": "5m0s",
  "stepSeconds": 3024,
  "points": [{"timestamp": 1767606624, "value": 0.039}, {"timestamp": 1767609648, "value": null}],
  "podCount": [{"timestamp": 1767606624, "value": 20}, {"timestamp": 1767609648, "value": 0}]
}
```

| Field | Description |
|-------|-------------|
| `aggregation` | The aggregation used |
| `unit` | `cores` or `MiB` |
| `rateWindow` | CPU only: the rate window, the same 5 minutes as the analysis. Not present when CPU is the rate between two samples, see [other target kinds](#other-target-kinds). |
| `stepSeconds` | Step between points: the window divided by 200, in whole seconds, at least 15. Points are aligned to multiples of the step. |
| `points` | One point per step. `value` is `null` at steps where no pod has samples, for example while the workload is scaled to zero, so `avg` is never a division by zero. `gap: true` marks [longer times without samples](#gaps), where a chart should not draw a line. |
| `podCount` | Number of pods with samples at each step (`0` when none); `null` unless `include=podCount` |
| `reason` | Present when no pod has samples in the window; `points` and `podCount` are then empty |

Each pod's usage is reduced with `max` before the pods are combined, so duplicate cAdvisor series of one pod count once, and old and new pods that overlap during a rollout each count as a pod. The pod selector and cluster label matcher are the same as in the default query.

### Gaps

A point without a value has `gap: true` when a chart should not draw a line there:

```json
{"points": [{"timestamp": 1767606624, "value": 0.5}, {"timestamp": 1767609648, "value": null, "gap": true}]}
```

It is part of a time of **more than 15 minutes** in which no pod of the workload has samples, for example because it was scaled to zero, did not exist yet, was deleted, or because the metrics were not collected. When a step is longer than 15 minutes, which is the case for a `window` of more than 50 hours, the time has to be longer than one step: about 50 minutes for 7 days and 3 hours 43 minutes for 31 days. A shorter gap would look longer than it is.

A `null` without `gap` is a shorter time without samples, and a line can go on there. A few missed scrapes, a rollout that stops the old pod first, or a container that waits up to 5 minutes for its next restart never make a gap, whatever the `window`. Only the time without samples counts, not how many points have no value. It is checked at each point, so a time that is longer than the threshold by less than a step can also be without `gap`. The time before the `window` counts too.

Prometheus and ClickHouse have the same gaps for the same samples. The value before a gap can still be there for up to 5 minutes after the last sample, because CPU is a rate over 5 minutes. With Datadog, each point is about the time since the previous one, and there is nothing after the last sample.

For kinds that run to completion, any time between two runs is a gap, see below.

### Other Target Kinds

For a kind other than `Deployment`, `StatefulSet` and `DaemonSet`, the pods are those that the analysis of the Tailoring for the workload reads (`status.podSource`), so the chart and the recommendation are about the same pods. They stay known after the target was deleted. The request returns `400`, with the reason, when they are not known: no Tailoring targets the workload, the analysis has not found it yet, its preset is turned off, or the kind has no definition. A workload without samples is not an error; see `reason` above.

The runs of a CronJob, Job, ScaledJob or another kind with `runs: true` can start and end between two points. With `aggregation` or `include`, and always with a ClickHouse metrics source, each point of these kinds is therefore the highest value since the previous point, also of runs whose Job and pods are deleted. CPU is then the rate between two neighboring samples, as in the analysis, because a rate over 5 minutes is too low for a shorter run. `podCount` is the highest number of pods at the same time. With Prometheus and without `aggregation` and `include`, a run between two points can be missing.

For these kinds, `gap: true` means that no run was going on, however short that was. A `null` without `gap` is during a run whose samples are missing: the same pod has samples before and after, and still counts in `podCount`. A run with a single sample has memory but no CPU usage, so it is a gap in the CPU usage. Runs less than one step apart have no gap between them.

## Container Usage Forecast

`GET /api/v1/prometheus/forecast` forecasts the CPU or memory usage of one container with the [ARIMA strategy](arima-strategy.md), on demand. It uses the same usage history, preparation, model selection and sanity checks as an analysis with `strategy: arima`, so the UI can show what the strategy would forecast for any container, whether or not a Tailoring uses the ARIMA strategy.

### Parameters

All parameters of the [usage time series](#container-usage-time-series) endpoint are accepted with the same meaning and validation, except that `window` defaults to `168h` (the history the model is fitted to). In addition:

| Parameter | Default | Description |
|-----------|---------|-------------|
| `horizon` | `24h` | Go duration to forecast ahead, more than 0 and at most `168h`, and not longer than `window` |
| `confidence` | `0.95` | Level of the prediction interval, greater than 0 and less than 1 |
| `mode` | `auto` | `auto` selects the order automatically, `fixed` uses `order` / `seasonalOrder` |
| `seasonal` | `true` | `auto` only: also consider daily and weekly seasonal models (`true` / `false`) |
| `order` | | `fixed` only, required: `p,d,q` (for example `1,1,1`); `p, q <= 5`, `d <= 2` |
| `seasonalOrder` | `0,0,0` | `fixed` only: `P,D,Q`; `P, Q <= 2`, `D <= 1` |
| `seasonalPeriod` | | `fixed` only: seasonal period as a Go duration (for example `24h`), required with a non-zero `seasonalOrder` |

The model parameters are validated exactly like the [FitProfile parameters](arima-strategy.md#parameters) of the same name.

### Response

```json
{
  "success": true,
  "data": {
    "history": [{"timestamp": 1700000000, "value": 412.5}],
    "forecast": [{"timestamp": 1700604900, "value": 430.1, "lower": 401.7, "upper": 458.6}],
    "level": 0.95,
    "model": "SARIMA(1,0,0)(1,1,0)[96]",
    "sampleInterval": "15m0s"
  }
}
```

| Field | Description |
|-------|-------------|
| `history` | Usage the forecast is based on, at the strategy's query resolution (5m). Samples that are NaN, infinite or negative are left out. |
| `forecast` | One point per `sampleInterval` covering `horizon`, starting one interval after the history: the point forecast `value` and the prediction interval `lower` / `upper` at `level`. All values are clamped at 0. Empty when there is no forecast. |
| `level` | The `confidence` used |
| `model` | Fitted model, for example `ARIMA(2,1,1)` or `SARIMA(1,0,0)(1,1,0)[96]`; empty when there is no forecast |
| `sampleInterval` | Interval of the forecast points (Go duration). The history is downsampled to at most 1000 samples before fitting, keeping the maximum of each bucket, so this is often coarser than the history. Without a forecast it is the history resolution. |
| `fallbackReason` | Present only when there is no forecast; explains why |

Units match the usage time series endpoint: CPU in **cores**, memory in **MiB**.

When the history cannot be forecast, the response is still `200` with `"success": true`, an empty `forecast` and a `fallbackReason`. Reasons are the strategy's [fallback conditions](arima-strategy.md#5-fallback), for example:

- `no usage history` (no samples for the container)
- `history too short: 12 valid samples, need 48`, or a history that covers less than the horizon
- `usage history is constant` (including all zeros)
- `history has too many gaps: 35% of samples missing`
- `model selection found no model that fits`, or a forecast that is not finite or diverges from the observed peak

### Status Codes

| Status | When |
|--------|------|
| `200` | Forecast, or no forecast with a `fallbackReason` |
| `400` | Missing or invalid parameter, `window` or `horizon` out of range, `window` shorter than `horizon`, or a missing (or unexpected) `cluster` for the Atelier's cluster label. Prometheus is not queried. |
| `405` | Method other than `GET` |
| `500` | No Atelier, Prometheus client or credentials cannot be set up, or the history query fails |
| `504` | The request did not finish within 12 seconds or was cancelled |

### Cost

A request runs two range queries (CPU and memory of all containers of the workload, as an analysis does) of at most 10,000 samples per series, and one model fit on at most 1000 samples, which takes a few milliseconds (see [Performance Considerations](arima-strategy.md#performance-considerations)). At most 4 fits run at a time per server; further requests wait for a free slot within their timeout.

### Example

```bash
curl -H "X-API-Key: $API_KEY" \
  "http://localhost:8080/api/v1/prometheus/forecast?namespace=example&name=api&containerName=app&resourceType=memory&window=336h&horizon=48h"
```
