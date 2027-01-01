# Sartor

<div align="center">

[![CI](https://github.com/sartorproj/sartor/workflows/CI/badge.svg)](https://github.com/sartorproj/sartor/actions/workflows/ci.yml)
[![Release](https://github.com/sartorproj/sartor/workflows/Release/badge.svg)](https://github.com/sartorproj/sartor/actions/workflows/release.yml)
[![Security](https://github.com/sartorproj/sartor/workflows/Security/badge.svg)](https://github.com/sartorproj/sartor/actions/workflows/security.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/sartorproj/sartor)](https://goreportcard.com/report/github.com/sartorproj/sartor)
[![codecov](https://codecov.io/gh/sartorproj/sartor/branch/main/graph/badge.svg)](https://codecov.io/gh/sartorproj/sartor)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](https://opensource.org/licenses/Apache-2.0)
[![Go Version](https://img.shields.io/badge/Go-%3E%3D1.24-blue)](https://golang.org/)
[![Kubernetes](https://img.shields.io/badge/Kubernetes-%3E%3D1.11-blue)](https://kubernetes.io/)

![Sartor Logo](docs/images/logo.png)

**Intelligent Kubernetes Resource Optimization with GitOps**

</div>

## Overview

**Sartor** is a Kubernetes controller that automatically optimizes resource requests and limits for your workloads. It observes real usage patterns, calculates intelligent recommendations, and creates GitOps pull requests to apply changes safely.

### Key Features

- 🎯 **Intent-Based Optimization**: Choose from Eco, Balanced, or Critical profiles
- 📊 **Flexible Recommendation Strategies**: Plugin-based system supporting percentile, DSP-based and ARIMA-based prediction
- 🔬 **DSP-Based Prediction**: Advanced time series forecasting using FFT and autocorrelation (inspired by [Crane](https://gocrane.io))
- 📉 **ARIMA Forecasting**: Seasonal ARIMA models size workloads for the upper prediction bound of their usage forecast
- 🧭 **FitProfile Recommendation**: Every analysis classifies the usage pattern (steady, bursty, seasonal, HPA-driven, constrained) and recommends the strategy settings that suit it, with a confidence and a reason; opt-in auto mode applies them
- 📈 **Peak Detection**: Advanced algorithms for detecting anomalous peaks in resource usage
- 🧹 **Data Preprocessing**: Automatic imputation, outlier removal, and normalization
- 🧩 **Operators**: Sizes Argo Rollouts, CloudNativePG, Strimzi, RabbitMQ, ECK, ClickHouse and Redis resources in their own YAML, and [any other kind](docs/target-kinds.md) with a short definition
- 🔄 **GitOps Integration**: Creates PRs for raw YAML, Helm values, Kustomize patches, and the HelmReleases and Kustomizations of Flux
- 🚨 **OOM Protection** (opt-in): Raises memory limits after OOMKilled events for workloads with an active Tailoring
- 🩺 **Under-Provisioning Detection**: OOM kills and cpu throttling are read from the metrics backend; affected workloads are flagged, never made smaller, and get a higher limit
- 🔎 **Recommendation Confidence**: A score with its reasons (short history, a recent rollout, an unusually quiet week, missing metrics) for every recommendation; while it is low, nothing is made smaller automatically
- ✅ **Verified Savings**: After a pull request is merged and rolled out, the workload is watched for 72 hours for OOM kills and cpu throttling; only changes that pass count as verified savings
- 🛡️ **Safety Rails**: Configurable min/max limits to prevent over-optimization
- 🧱 **Limit Policy and Guards**: Memory limit equals request and no cpu limit by default (configurable globally and per workload); memory limits never drop below runtime heap caps (`--max-old-space-size`, `-Xmx`, `GOMEMLIMIT`), values always satisfy the namespace LimitRange, and every recommendation lists the guards that applied
- ⏸️ **Dry-Run Mode**: Preview recommendations without creating PRs
- 📈 **Cost-Aware**: Savings in money, from built-in cloud prices, OpenCost or your own prices; see [PricingConfig](docs/configuration.md#pricingconfig)

## Quick Start

To see what Sartor would save before you install it, run the read-only [`sartor scan`](docs/scan.md) with your kubeconfig.

### Prerequisites

- Kubernetes cluster (v1.11.3+)
- Prometheus or VictoriaMetrics with cAdvisor container metrics (kube-state-metrics recommended), or [ClickHouse](docs/configuration.md#clickhouse) with metrics from the OpenTelemetry collector, also in ClickStack (HyperDX) or SigNoz, or [Datadog](docs/datadog.md)
- GitHub or GitLab repository access (only needed for Git write-back)
- kubectl configured to access your cluster

### Installation

With Helm 3.8 or later:

```bash
helm install sartor oci://ghcr.io/sartorproj/charts/sartor \
  --namespace sartor-system --create-namespace --wait
```

This installs the CRDs and the controller, which only recommends and changes nothing. The [chart's README](https://github.com/sartorproj/sartorproj-helm#readme) describes how to turn on pull requests, the API server and the UI, and how to upgrade. You can also [install from source](docs/getting-started.md#option-2-from-source).

### With a Coding Agent

Add the skill, and say "Set up Sartor" to your agent. It installs Sartor with you and asks before each change. You need no checkout, and there is [a way without Node.js](docs/getting-started.md#with-a-coding-agent):

```bash
npx skills add sartorproj/sartor --skill sartor-setup -g
```

### Basic Configuration

1. **Create an Atelier (global configuration):**

```yaml
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Atelier
metadata:
  name: default
spec:
  prometheus:
    url: http://prometheus:9090
  gitProvider:
    type: github
    secretRef:
      name: github-token
      namespace: sartor-system
  prSettings:
    cooldownPeriod: 168h  # 7 days
    minChangePercent: 20
```

2. **Create a Tailoring (per-workload configuration):**

```yaml
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Tailoring
metadata:
  name: payment-service
  namespace: production
spec:
  target:
    kind: Deployment
    name: payment-service
  fitProfileRef:
    name: percentile-balanced
    namespace: default  # config/samples/fitprofile-percentile-balanced.yaml
  writeBack:
    type: raw
    repository: "org/manifests"
    path: "apps/payment-service/deployment.yaml"
    branch: "main"
```

3. **Start the controller with `--enable-git-writeback` (chart value `controller.gitWriteback.enabled`) and watch Sartor create optimization PRs.**

## Documentation

- [Getting Started Guide](docs/getting-started.md)
- [Scan a Cluster](docs/scan.md) - A read-only savings report, without installing anything
- [GPUs](docs/gpu.md) - How GPUs are used, and which nodes can go
- [Nodes That Can't Be Removed](docs/consolidation.md) - What keeps Karpenter or the Cluster Autoscaler from removing nodes, and what they cost
- [Configuration Reference](docs/configuration.md)
- [Alerts](docs/alerts.md) - What happened around an alert, and which chat hears of it
- [Messages](docs/messages.md) - Set up Slack and Microsoft Teams
- [Developing Integrations](docs/developing-integrations.md) - Add a service for messages, alerts, logs or metrics
- [Target Kinds](docs/target-kinds.md) - Resources of operators, and definitions for your own kinds
- [Recommendation Strategies](docs/recommendation-strategies.md) - Percentile, DSP and ARIMA strategies
- [Intent Profiles Explained](docs/intent-profiles.md)
- [Webhooks for Flux and Argo CD](docs/gitops-webhooks.md) - Apply merged changes at once
- [Troubleshooting](docs/troubleshooting.md)
- [API Reference](docs/api-reference.md)
- [Database](docs/database.md) - A longer history and API keys with roles
- [Alertmanager](docs/alertmanager.md) - Receive the alerts of Prometheus
- [incident.io](docs/incident-io.md) - Receive alerts and incidents
- [PagerDuty](docs/pagerduty.md) - Receive incidents
- [Sign-in](docs/sign-in.md) - Let people sign in with OpenID Connect
- [Agents](docs/agent.md) - Connect more clusters to one server
- [Policies](docs/policies.md) - How to size many workloads, and the limits to keep to

## Architecture

Sartor consists of two main components, and an optional [agent](docs/agent.md) for other clusters:

1. **Controller**: Kubernetes controller that reconciles `Atelier`, `Tailoring`, and `FitProfile` resources
2. **Server**: REST API and MCP server for UI and AI agent integration

```mermaid
flowchart TB
    subgraph Kubernetes["☸️ Kubernetes Cluster"]
        subgraph CRDs["Custom Resources"]
            Atelier["🎨 Atelier<br/><i>Global Config</i>"]
            FitProfile["📐 FitProfile<br/><i>Strategy Config</i>"]
            Tailoring["✂️ Tailoring<br/><i>Workload Config</i>"]
        end

        subgraph Workloads["Target Workloads"]
            Deploy["Deployment"]
            STS["StatefulSet"]
            DS["DaemonSet"]
        end

        subgraph Sartor["Sartor Components"]
            Controller["🎛️ Controller<br/><i>Reconciliation Loop</i>"]
            Server["🖥️ Server<br/><i>REST API + MCP</i>"]
        end
    end

    subgraph External["External Services"]
        Prometheus["📊 Prometheus<br/><i>Metrics</i>"]
        OpenCost["💰 OpenCost<br/><i>Cost Data</i>"]

        subgraph Git["Git Providers"]
            GitHub["GitHub"]
            GitLab["GitLab"]
            Bitbucket["Bitbucket"]
        end

        ArgoCD["🔄 ArgoCD<br/><i>GitOps Sync</i>"]
    end

    subgraph Clients["Clients"]
        UI["🌐 Web UI"]
        AI["🤖 AI Agents<br/><i>MCP Protocol</i>"]
    end

    %% Data Flow
    Prometheus -->|"CPU/Memory<br/>Metrics"| Controller
    OpenCost -->|"Cost<br/>Analytics"| Controller
    Controller -->|"Watch"| Workloads
    Controller -->|"Reconcile"| CRDs

    %% GitOps Flow
    Controller -->|"Create PR"| Git
    Git -->|"Merge"| ArgoCD
    ArgoCD -->|"Sync"| Workloads

    %% API Flow
    Server -->|"Query"| Controller
    UI --> Server
    AI --> Server

    %% Styling
    style Sartor fill:#e1f5fe
    style CRDs fill:#fff3e0
    style Git fill:#f3e5f5
```

### Data Flow

1. **Metrics Collection**: Controller queries Prometheus for CPU/memory usage patterns
2. **Analysis**: Recommendation engine calculates optimal resources using configured strategy
3. **PR Creation**: Changes are proposed via Git pull requests, or merge requests on GitLab (raw YAML, Helm, Kustomize, or Flux)
4. **GitOps Sync**: After PR merge, Argo CD or Flux applies the change to the cluster, at once with a [webhook](docs/gitops-webhooks.md). Each Tailoring shows [which of them deploys the workload](docs/configuration.md#who-deploys-a-workload)
5. **OOM Protection** (opt-in, `--enable-oom-patching`): Controller watches for OOMKilled pods and raises the memory limit of workloads that have a non-paused Tailoring

### Controller Behaviour

| Flag | Default | Description |
|------|---------|-------------|
| `--analysis-interval` | `6h` | How often each Tailoring is re-analyzed. Neither status nor spec updates trigger an analysis; spec changes are picked up by the next scheduled one. The exception is another `spec.target`, which is analyzed right away, because nothing known about the previous workload applies to it. Analyses are spread: first analyses (new Tailorings, or overdue ones after a controller start) over up to 10 minutes, later ones by up to a tenth of the interval. Failed analyses are retried after 5m, doubling up to the interval. |
| `--enable-git-writeback` | `false` | Opens and updates GitHub pull requests or [GitLab](docs/configuration.md#gitlab) merge requests with recommendations. When off, Sartor never reads Git credentials or calls the Git provider (unless `--track-pull-requests` is set) and only writes recommendations to Tailoring status. Paused Tailorings never touch Git. |
| `--track-pull-requests` | value of `--enable-git-writeback` | Checks what became of the pull requests Sartor opened and records it in the Tailoring status: open, merged, closed, or closed with the `sartor-ignore` label, which stops Git writes for that workload. When off, the recorded state stays `open`. See [pull request fields](docs/configuration.md#pull-request-fields). |
| `--pr-check-interval` | `5m` | How often an open pull request is checked (at least `1m`). Closed ones are checked hourly, merged ones no more. Each check is one API request plus authentication, so with hundreds of open pull requests raise the interval to stay within the provider's rate limit. |
| `--workload-source` | `kubernetes` | Where workload requests/limits, ResourceQuotas and autoscalers are read from: `kubernetes` (the API of the cluster the controller runs in) or `metrics` (kube-state-metrics series in the metrics backend). See *Metrics-only mode* below. |
| `--target-kinds-config` | | YAML file that turns off built-in [target kinds](docs/target-kinds.md) or adds definitions. Give the API server the same file. |
| `--enable-oom-patching` | `false` | Registers the OOM controller. When off, Sartor does not watch Pods and never patches workloads. When on, it patches only workloads targeted by a non-paused Tailoring, skips excluded containers, and handles each OOM once per cooldown. |

**Metrics-only mode** (`--workload-source=metrics`): the controller never reads workloads from the Kubernetes API, so one controller can serve workloads in clusters it has no API access to. Current requests and limits come from the workload's Pending and Running pods (`kube_pod_container_resource_requests`/`_limits`), so they include admission-time changes such as injected sidecars; containers that are not in the Git file are skipped, and injected containers count for Helm write-back, which needs a single container or a path for each (see *Helm write-back* below). When pods disagree (for example during a rollout), nothing is written until the next analysis. OOM kills (`kube_pod_container_status_last_terminated_reason`) are shown in status and keep memory from being lowered. HPAs are detected from `kube_horizontalpodautoscaler_*`, KEDA ownership from the `scaledobject.keda.sh/name` HPA label (needs `--metric-labels-allowlist=horizontalpodautoscalers=[scaledobject.keda.sh/name]` on kube-state-metrics) and VPAs from `kube_verticalpodautoscaler_*` (not exported by kube-state-metrics v2.9+ without custom-resource-state configuration). With ClickHouse, what can be read depends on the [preset](docs/configuration.md#clickhouse). `--enable-oom-patching` cannot be used in this mode. Set `spec.prometheus.clusterLabel` on the Atelier and `spec.target.cluster` on each Tailoring when the backend holds several clusters.

**Helm write-back** writes the values of one container to `spec.writeBack.helmValuePath`. When the workload has several containers, give each its own path in `spec.writeBack.containers`, or list the others in `spec.excludeContainers`; until then nothing is written and the `PRCreated` condition names the containers. See the [configuration reference](docs/configuration.md#helm-write-back), also for what to check when upgrading.

**Flux write-back** changes the values in a `HelmRelease` or in a ConfigMap it reads (`type: flux-helmrelease`), or the patches of a Flux `Kustomization` (`type: flux-kustomization`). See the [configuration reference](docs/configuration.md#flux-helmrelease).

**Autoscalers**: with raw write-back, a VerticalPodAutoscaler or KEDA ScaledObject for the workload in the same file is kept consistent: VPA `minAllowed`/`maxAllowed` are widened to contain the new requests (not for `updateMode: Off`), and cpu/memory `Utilization` triggers are rescaled so the workload scales at the same absolute usage (`AverageValue` and other trigger types are left unchanged). An HPA with a cpu/memory `Utilization` target is not edited; the `ScalingPointShifted` condition and the PR description flag that its scaling point moves. `status.scaling.conversion` shows [which fixed value would keep it](docs/api-reference.md#fixed-scaling-targets), and what that would save.

Recommendations take the autoscalers into account (`status.scaling`, see the [API reference](docs/api-reference.md#scaling-summary)): with an HPA or ScaledObject `Utilization` target, requests are sized so the target matches the typical per-pod usage at the typical replica count from the replica history, and the expected replica range is recorded; such triggers are then left unchanged. With a VPA, spiky usage (P99 at least twice the median) gets a baseline request plus recommended VPA `minAllowed`/`maxAllowed` covering the peaks, honouring `updateMode` (`Off` only recommends) and written by raw write-back; steady usage keeps the per-pod recommendation. A VPA and an HPA acting on the same resource are flagged with the `AutoscalerConflict` condition and left as they are. For every request a horizontal autoscaler scales on, `status.scaling` estimates the utilization and the replica count the recommendation leads to, and a request sized per pod is never lowered so far that its estimated utilization exceeds the target. Recommended limits stay at least 20% above a fixed (`AverageValue`) cpu or memory target.

**Recommendation policy**: memory requests cover the P95 (configurable) of the busiest pod; by default the memory limit equals the request and no cpu limit is recommended. Memory limits stay above runtime heap and memory caps found in the pod template (`--max-old-space-size`, `-Xmx`, `GOMEMLIMIT`, also inside `NODE_OPTIONS`, `JAVA_TOOL_OPTIONS` and `JAVA_OPTS`), with a warning to lower the cap together with the limit, and values always satisfy the namespace's LimitRange. Configure it with `recommendationPolicy` on the Atelier and override it per Tailoring; see the [configuration reference](docs/configuration.md#recommendationpolicy).

**Pod matching**: Metrics are matched to a workload's pods with kind-specific, anchored pod name patterns (for example `<name>-<hash>-<suffix>` for Deployments and `<name>-<ordinal>` for StatefulSets), so `api` never picks up pods of `api-worker`. When kube-state-metrics is present (`kube_pod_owner`, `kube_replicaset_owner`), pods are matched by their owner instead. Usage is aggregated with `max` across all pods of the workload.

**Prometheus / VictoriaMetrics**: `spec.prometheus.url` may include a path prefix and query parameters, which are kept on every request. For example, `http://vmselect.example.svc:8481/select/0/prometheus` targets a VictoriaMetrics cluster tenant, and `http://victoria-metrics.example.svc:8428?extra_label=cluster=example-cluster` adds a label filter. The connectivity check runs the instant query `vector(1)`, which works on Prometheus, VictoriaMetrics single-node and vmselect.

**Credentials**: Secrets referenced by an Atelier (`secretRef`) must live in the controller's namespace (`POD_NAMESPACE`, falling back to the service account namespace). References to other namespaces are rejected without reading the Secret and reported in the `SecretRefsValid` condition. Secrets are read directly from the API server, so the controller only needs `get` on Secrets in its own namespace.

**Server database** (optional): with a [PostgreSQL database](docs/database.md), the server keeps a history of 400 days and has API keys with a role and an expiry date, for everything or some clusters and namespaces. It also records who changed something, and can send that to other systems with [webhooks](docs/webhooks.md). Its [API v2](docs/api-v2.md) works with and without one.

**Server CORS**: The API server sends no CORS headers by default. The UI calls the API same-origin through its proxy. Use `--cors-allowed-origins=https://ui.example.com` (comma-separated, `*` only if set explicitly) to allow cross-origin browsers. Preflight requests are answered before authentication.

### Connecting an MCP client

The server serves an [MCP](https://modelcontextprotocol.io) server at `/mcp` (Streamable HTTP, stateless, so any replica can answer any request). By default it has ten read-only tools:

- `list_tailorings`: Tailorings with their target workload and state, and the current vs. recommended requests and limits of each container.
- `get_tailoring`: the full status of one Tailoring (without `recommendationHistory`), the explanation of its last analysis and the autoscaler advice (`autoscalingFit`).
- `get_workload_metrics`: a container's CPU or memory usage from Prometheus, aggregated across the pods of its workload.
- `get_savings_summary`: the savings of `GET /api/v1/analytics/savings`.
- `get_gpu_report`: how the [GPUs](docs/gpu.md) of every cluster are used and what could change, from the last `--auto-discover` scan.
- `get_consolidation_blockers`: [what keeps nodes from being removed](docs/consolidation.md), how to fix it and what the nodes cost, for clusters whose agent has `--collect-nodes`. The arguments are `cluster` and `limit`, the number of blockers per cluster (default 20, at most 100).
- `list_alerts`: the [alerts](docs/alerts.md) that Sartor received, filtered by `cluster`, `namespace`, `workload`, `state`, `severity` and `since`. `limit` is 20 by default and at most 100.
- `get_alert`: one alert by `id`, with what happened around its start and what probably caused it. It never has logs.
- `list_cluster_changes`: what [agents recorded](docs/agent.md#recorded-changes) in their clusters, filtered by `cluster`, `namespace`, `workload`, `types`, `since` and `before` (default: the last 24 hours), and the gaps in it. `limit` is 50 by default and at most 200.
- `list_recommendations`: the recommendation of every workload matching the filters below: cluster, Tailoring, target workload, current vs. recommended requests and limits per container, estimated saving (`(current - recommended requests) x replicas`, in cores and GiB; for [jobs](docs/target-kinds.md#savings) times the average number of running pods), a short reason built from `status.lastAnalysis.explanation`, the [confidence](docs/configuration.md#confidence), and whether it can be applied. Sorted by cluster, workload namespace and workload name, and paginated with `limit` (default 50, at most 200) and `offset`; `nextOffset` is set while more entries remain.

With `--mcp-allow-writes`, an eleventh tool writes recommendations to Git:

- `apply_recommendations`: the same filters, plus `dryRun` (default `true`) and `confirm`. With `dryRun=true`, or without `confirm=true`, it returns the plan (every workload and every value `from` → `to`) and changes nothing: no Kubernetes write, no Git call. With `dryRun=false` and `confirm=true` it writes each workload through the controller's Git write-back and returns per workload `applied` (with the write-back outcome `Created`, `Updated` or `Unchanged`, the pull request and the commit), `skipped` (with the reason) or `failed` (with the error). For clusters that the server analyzes, it needs `--enable-git-writeback`, and [policies, overrides and annotations](docs/policies.md#who-may-write-to-git) can stop it.

With [`--enable-analysis`](docs/agent.md#recommendations), all tools cover every cluster with an agent, and each item says which `cluster` its Tailoring is in. `list_tailorings`, `get_tailoring` and `get_gpu_report` then also have the argument `cluster`. An [API key for some clusters](docs/database.md#api-keys) sees and changes only these.

**Filters.** Every Tailoring is one workload, and its `spec.target.cluster` names the cluster the workload runs in (the value of the Atelier's `prometheus.clusterLabel`, `metricsSource.clickhouse.clusterAttribute` or `metricsSource.datadog.clusterTag`), so the filters select workloads across all clusters whose Tailorings this server can read. They are combined with AND:

| Filter | Matches | Syntax |
|--------|---------|--------|
| `cluster` | `spec.target.cluster` | Name or glob (`*`, `?`, `[a-z]`, `[^a-z]`, as Go's `path.Match`; `*` does not match `/`). Empty means all clusters; `*` also matches Tailorings without a cluster. |
| `namespace` | The target workload's namespace (`spec.target.namespace`, else the Tailoring's namespace) | Name or glob, such as `example-*`. `*` matches every namespace. |
| `workload` | `spec.target.name` | Name or glob. A name alone matches that workload in every cluster. |
| `labelSelector` | The labels of the **Tailoring** objects, not of the workloads | Kubernetes label selector, such as `team=example` or `tier in (web,api)`. An invalid selector is an error. |

**How `apply_recommendations` writes.** It calls the same code as the controller's write-back (`--enable-git-writeback`): the request is built from `spec.writeBack` and the Atelier's `prSettings`, values are bounded by the safety rails and [`maxChangePercent`](docs/configuration.md#how-far-one-change-goes) against the requests and limits the last analysis saw (so the plan shows the values that will be written, which may differ from the raw recommendation), and `writeback.Apply` commits to the Tailoring's own branch (`<branchPrefix><namespace>/<name>`, or [another one](docs/agent.md#pull-requests) if the server analyzes the cluster). An open pull request on that branch gets a new commit instead of a second pull request, and nothing is committed when Git already holds the values, so applying twice does not duplicate pull requests. The pull request is then recorded in the Tailoring status, as the controller does. The controller's cooldown (`prSettings.cooldownPeriod`) and `minChangePercent` threshold are not applied: they schedule automatic write-backs, while this is an explicit request. For the same reason it also lowers values while the [confidence](docs/configuration.md#confidence) is low, which the plan reports as `confidence`.

Workloads are skipped with a reason when they cannot be applied: `noRecommendation` (not analyzed yet, no usage samples, or, for Helm and Flux write-back, an analysis by an older version that did not record every container), `paused` (`spec.paused`), `ignored` (`status.ignored`: the last pull request was closed with the `sartor-ignore` label), `targetNotFound`, `podsDisagree` (pods report different requests, for example during a rollout), `signalsUnavailable` (a query failed, so it is not known whether a container was OOM-killed), `invalidWriteBack` (the `spec.writeBack` settings are invalid, or Helm values are written for a workload with several containers and it is not known where each has its values), `noChange` (the bounded values equal the current ones) and `ranShort` (every container that would change was OOM-killed or throttled, and a safety rail or LimitRange would lower its values). After a change of `spec.target` the reasons are `targetChanged` (the last analysis is of the previous workload, whose values are not shown), `targetUnknown` (the spec was edited after an analysis by an older version, which did not record its workload) and `otherTargetPullRequest` (a pull request for the previous workload is still open: merge or close it first; without `--track-pull-requests` this is only found when writing, and reported as failed). For [target kinds](docs/target-kinds.md#when-nothing-is-written-to-git) they are `ownerTargeted` (another Tailoring targets the resource that the workload belongs to), `targetImmutable` (a Job, which can't be changed) and `resourcesOverridden` (the pods don't have the values of the resource). The first six and these six are also reported by `list_recommendations`. When a Tailoring is edited while `apply_recommendations` runs, nothing is written for it and it is reported as failed.

Safety limits: at least one filter that can exclude workloads is required (an empty filter, or only `*` patterns, is refused), unless `namespace` is exactly `*`, so applying to every workload is always explicit (`{"namespace": "*"}`); matching workloads are handled in the order above and one call stops after 20 workloads that change, returning `nextOffset` (the following workloads are not examined), so call again with the same arguments and `offset` set to `nextOffset` for the next ones, after a dry run of that page; at most 50 skipped workloads are listed (`skippedByReason` counts all of them); a call stops after 3 minutes and reports the workloads it did not reach as failed. The Git credentials are read from the Secret the Atelier references, only from the server's own namespace (`POD_NAMESPACE`, falling back to the service account namespace), so the server must run in the controller's namespace. Its service account needs `get` on that Secret and `update` on `tailorings/status`.

| Flag | Default | Description |
|------|---------|-------------|
| `--enable-mcp` | `true` | Serve the MCP server on `/mcp`. When API keys are configured, it requires one of them, like the REST API. Without API keys, `/mcp` and the REST API are open, and a warning is logged at startup. |
| `--mcp-allow-writes` | `false` | Register `apply_recommendations`. When `false`, the tool does not exist. When `true` but no API key is loaded, the tool is not registered and an error is logged at startup, so an unauthenticated `/mcp` can never write. |
| `--mcp-auth` | | Deprecated and without effect: configured API keys always apply to `/mcp`. The server still accepts the flag, and logs a warning when `false` is ignored. |
| `--workload-source` | `kubernetes` | Set it to the controller's `--workload-source`. With `metrics`, `apply_recommendations` skips containers that are missing from the Git file, as the controller does in metrics-only mode. Only used with `--mcp-allow-writes`. |

With [API keys](docs/api-reference.md#conventions), pass one of them:

```bash
claude mcp add --transport http sartor http://sartor.example.com:8080/mcp --header "Authorization: Bearer $SARTOR_API_KEY"
```

Without API keys, limit who can reach the server, for example with a NetworkPolicy, and connect with:

```bash
claude mcp add --transport http sartor http://sartor.example.com:8080/mcp
```

With an API key and `--mcp-allow-writes`, the first command also exposes `apply_recommendations`. MCP clients see it annotated as destructive and not idempotent, and the server instructions ask agents to show the dry-run plan and get approval before calling it with `dryRun=false` and `confirm=true`.

Requests that reach the server on a loopback address must use a loopback `Host` (DNS-rebinding protection), so a proxy in front of the server should connect to the pod IP rather than `127.0.0.1`. `kubectl port-forward` to `http://localhost:8080/mcp` works.

### Not yet supported

These fields exist in the API but are not implemented yet:

- **Bitbucket**: only the `gitProvider.type` values `github` and `gitlab` can write back.
- **ArgoCD**: Sartor checks connectivity (`status.argoCDConnected`), but `syncOnMerge`, `refreshOnPRCreate` and `hardRefresh` have no effect. Set up a [webhook](docs/gitops-webhooks.md) to apply merges at once.

## Concepts

### Atelier
Cluster-scoped global configuration defining Prometheus connection, Git provider, and safety rails.

### Tailoring
Namespace-scoped configuration for a specific workload, defining optimization intent and write-back strategy.

## Intent Profiles

| Profile | Description | Buffer | Use Case |
|---------|-------------|--------|----------|
| **Eco** | Maximum cost savings | 10-15% | Non-critical workloads |
| **Balanced** | Balanced optimization | 20-25% | Most production workloads |
| **Critical** | Maximum reliability | 30-50% | Critical production services |

## Contributing

We welcome contributions! Please see our [Contributing Guide](CONTRIBUTING.md) for details.

1. Fork the repository
2. Create your feature branch (`git checkout -b feature/amazing-feature`)
3. Commit your changes (`git commit -m 'Add some amazing feature'`)
4. Push to the branch (`git push origin feature/amazing-feature`)
5. Open a Pull Request

### Development Setup

```bash
# Clone the repository
git clone https://github.com/sartorproj/sartor.git
cd sartor

# Install dependencies
go mod download

# Run tests
make test

# Run linter
make lint

# Build binaries
make build
```

## Roadmap

- [x] Phase 1: Foundation (MVP)
- [x] Phase 2: Integrations (Helm, Kustomize, ArgoCD, OOM)
- [ ] Phase 3: Intelligence (OpenCost, priority queue, anomaly detection)
- [ ] Phase 4: Interface & GreenOps (MCP server done; UI dashboard, CO2 calculations)

See [VISION.md](VISION.md) for detailed roadmap.

## Security

Sartor follows security best practices:

- Regular security scans with Snyk and Trivy
- CodeQL analysis for vulnerability detection
- Go vulnerability checks with `govulncheck`
- Dependency review on all PRs

Report security issues to: security@sartorproj.io

## License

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

## Community

- 📖 [Documentation](docs/getting-started.md)
- 💬 [Discussions](https://github.com/sartorproj/sartor/discussions)
- 🐛 [Issue Tracker](https://github.com/sartorproj/sartor/issues)
- 📧 [Email](mailto:info@sartorproj.io)

## Acknowledgments

- Built with [Kubebuilder](https://kubebuilder.io/)
- Inspired by [VPA](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler) and [Goldilocks](https://github.com/FairwindsOps/goldilocks)

---

<div align="center">

[Website](https://sartorproj.io) • [Documentation](docs/getting-started.md) • [Blog](https://sartorproj.io/blog)

</div>
