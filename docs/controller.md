# How the controller works

The flags of the controller, and how it reads usage, sizes workloads and writes to Git. The [server](agent.md#recommendations) follows the same rules for clusters with an agent. All fields of the resources are in the [configuration reference](configuration.md).

## Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--analysis-interval` | `6h` | How often each Tailoring is re-analyzed. Neither status nor spec updates trigger an analysis; spec changes are picked up by the next scheduled one. The exception is another `spec.target`, which is analyzed right away, because nothing known about the previous workload applies to it. Analyses are spread: first analyses (new Tailorings, or overdue ones after a controller start) over up to 10 minutes, later ones by up to a tenth of the interval. Failed analyses are retried after 5m, doubling up to the interval. |
| `--enable-git-writeback` | `false` | Opens and updates GitHub pull requests or [GitLab](configuration.md#gitlab) merge requests with recommendations. When off, Sartor never reads Git credentials or calls the Git provider (unless `--track-pull-requests` is set) and only writes recommendations to Tailoring status. Paused Tailorings never touch Git. |
| `--track-pull-requests` | value of `--enable-git-writeback` | Checks what became of the pull requests Sartor opened and records it in the Tailoring status: open, merged, closed, or closed with the `sartor-ignore` label, which stops Git writes for that workload. When off, the recorded state stays `open`. See [pull request fields](configuration.md#pull-request-fields). |
| `--pr-check-interval` | `5m` | How often an open pull request is checked (at least `1m`). Closed ones are checked hourly, merged ones no more. Each check is one API request plus authentication, so with hundreds of open pull requests raise the interval to stay within the provider's rate limit. |
| `--workload-source` | `kubernetes` | Where workload requests/limits, ResourceQuotas and autoscalers are read from: `kubernetes` (the API of the cluster the controller runs in) or `metrics` (kube-state-metrics series in the metrics backend). See [Metrics-only mode](#metrics-only-mode). |
| `--target-kinds-config` | | YAML file that turns off built-in [target kinds](target-kinds.md) or adds definitions. Give the API server the same file. |
| `--enable-oom-patching` | `false` | Registers the OOM controller. When off, Sartor does not watch Pods and never patches workloads. When on, it patches only workloads targeted by a non-paused Tailoring, skips excluded containers, and handles each OOM once per cooldown. |

## Metrics-only mode

With `--workload-source=metrics`, the controller never reads workloads from the Kubernetes API, so one controller can serve workloads in clusters it has no API access to. Current requests and limits come from the workload's Pending and Running pods (`kube_pod_container_resource_requests`/`_limits`), so they include admission-time changes such as injected sidecars; containers that are not in the Git file are skipped, and injected containers count for Helm write-back, which needs a single container or a path for each (see [Helm write-back](#helm-write-back)). When pods disagree (for example during a rollout), nothing is written until the next analysis. OOM kills (`kube_pod_container_status_last_terminated_reason`) are shown in status and keep memory from being lowered. HPAs are detected from `kube_horizontalpodautoscaler_*`, KEDA ownership from the `scaledobject.keda.sh/name` HPA label (needs `--metric-labels-allowlist=horizontalpodautoscalers=[scaledobject.keda.sh/name]` on kube-state-metrics) and VPAs from `kube_verticalpodautoscaler_*` (not exported by kube-state-metrics v2.9+ without custom-resource-state configuration). With ClickHouse, what can be read depends on the [preset](configuration.md#clickhouse). `--enable-oom-patching` cannot be used in this mode. Set `spec.prometheus.clusterLabel` on the Atelier and `spec.target.cluster` on each Tailoring when the backend holds several clusters.

## Write-back

### Helm write-back

Helm write-back writes the values of one container to `spec.writeBack.helmValuePath`. When the workload has several containers, give each its own path in `spec.writeBack.containers`, or list the others in `spec.excludeContainers`; until then nothing is written and the `PRCreated` condition names the containers. See the [configuration reference](configuration.md#helm-write-back), also for what to check when upgrading.

### Flux write-back

Flux write-back changes the values in a `HelmRelease` or in a ConfigMap it reads (`type: flux-helmrelease`), or the patches of a Flux `Kustomization` (`type: flux-kustomization`). See the [configuration reference](configuration.md#flux-helmrelease).

## Autoscalers

With raw write-back, a VerticalPodAutoscaler or KEDA ScaledObject for the workload in the same file is kept consistent: VPA `minAllowed`/`maxAllowed` are widened to contain the new requests (not for `updateMode: Off`), and cpu/memory `Utilization` triggers are rescaled so the workload scales at the same absolute usage (`AverageValue` and other trigger types are left unchanged). An HPA with a cpu/memory `Utilization` target is not edited; the `ScalingPointShifted` condition and the PR description flag that its scaling point moves. `status.scaling.conversion` shows [which fixed value would keep it](api-reference.md#fixed-scaling-targets), and what that would save.

Recommendations take the autoscalers into account (`status.scaling`, see the [API reference](api-reference.md#scaling-summary)): with an HPA or ScaledObject `Utilization` target, requests are sized so the target matches the typical per-pod usage at the typical replica count from the replica history, and the expected replica range is recorded; such triggers are then left unchanged. With a VPA, spiky usage (P99 at least twice the median) gets a baseline request plus recommended VPA `minAllowed`/`maxAllowed` covering the peaks, honouring `updateMode` (`Off` only recommends) and written by raw write-back; steady usage keeps the per-pod recommendation. A VPA and an HPA acting on the same resource are flagged with the `AutoscalerConflict` condition and left as they are. For every request a horizontal autoscaler scales on, `status.scaling` estimates the utilization and the replica count the recommendation leads to, and a request sized per pod is never lowered so far that its estimated utilization exceeds the target. Recommended limits stay at least 20% above a fixed (`AverageValue`) cpu or memory target.

When the autoscalers, LimitRanges or ResourceQuotas of the namespace can't be listed, the analysis stops, because Sartor doesn't know what it would ignore: with the reason `TargetUnreadable`, or `TargetForbidden` without the permission. The last recommendation stays, and nothing is written or applied. A cluster that doesn't have a kind, such as KEDA's ScaledObject, has none of it.

## Recommendation policy

Memory requests cover the P95 (configurable) of the busiest pod; by default the memory limit equals the request and no cpu limit is recommended. Memory limits stay above runtime heap and memory caps found in the pod template (`--max-old-space-size`, `-Xmx`, `GOMEMLIMIT`, also inside `NODE_OPTIONS`, `JAVA_TOOL_OPTIONS` and `JAVA_OPTS`), with a warning to lower the cap together with the limit, and values always satisfy the namespace's LimitRange. Configure it with `recommendationPolicy` on the Atelier and override it per Tailoring; see the [configuration reference](configuration.md#recommendationpolicy).

## Pod matching

Metrics are matched to a workload's pods with kind-specific, anchored pod name patterns (for example `<name>-<hash>-<suffix>` for Deployments and `<name>-<ordinal>` for StatefulSets), so `api` never picks up pods of `api-worker`. When kube-state-metrics is present (`kube_pod_owner`, `kube_replicaset_owner`), pods are matched by their owner instead. Usage is aggregated with `max` across all pods of the workload.

## Prometheus and VictoriaMetrics

`spec.prometheus.url` may include a path prefix and query parameters, which are kept on every request. For example, `http://vmselect.example.svc:8481/select/0/prometheus` targets a VictoriaMetrics cluster tenant, and `http://victoria-metrics.example.svc:8428?extra_label=cluster=example-cluster` adds a label filter. The connectivity check runs the instant query `vector(1)`, which works on Prometheus, VictoriaMetrics single-node and vmselect.

## Credentials

Secrets referenced by an Atelier (`secretRef`) must live in the controller's namespace (`POD_NAMESPACE`, falling back to the service account namespace). References to other namespaces are rejected without reading the Secret and reported in the `SecretRefsValid` condition. Secrets are read directly from the API server, so the controller only needs `get` on Secrets in its own namespace.

## Server

### Database

The database is optional. With a [PostgreSQL database](database.md), the server keeps a history of 400 days and has API keys with a role and an expiry date, for everything or some clusters and namespaces. It also records who changed something, and can send that to other systems with [webhooks](webhooks.md). Its [API v2](api-v2.md) works with and without one.

### CORS

The API server sends no CORS headers by default. The UI calls the API same-origin through its proxy. Use `--cors-allowed-origins=https://ui.example.com` (comma-separated, `*` only if set explicitly) to allow cross-origin browsers. Preflight requests are answered before authentication.

## Not yet supported

These fields exist in the API but are not implemented yet:

- **Bitbucket**: only the `gitProvider.type` values `github` and `gitlab` can write back.
- **ArgoCD**: Sartor checks connectivity (`status.argoCDConnected`), but `syncOnMerge`, `refreshOnPRCreate` and `hardRefresh` have no effect. Set up a [webhook](gitops-webhooks.md) to apply merges at once.
