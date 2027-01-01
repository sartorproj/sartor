# MCP server

Sartor's server serves an [MCP](https://modelcontextprotocol.io) server at `/mcp` (Streamable HTTP, stateless, so any replica can answer any request).

## Tools

By default there are ten read-only tools:

- `list_tailorings`: Tailorings with their target workload and state, and the current vs. recommended requests and limits of each container.
- `get_tailoring`: the full status of one Tailoring (without `recommendationHistory`), the explanation of its last analysis and the autoscaler advice (`autoscalingFit`).
- `get_workload_metrics`: a container's CPU or memory usage from Prometheus, aggregated across the pods of its workload.
- `get_savings_summary`: the savings of [`GET /api/v2/analytics/savings`](api-reference.md#savings).
- `get_gpu_report`: how the [GPUs](gpu.md) of every cluster are used and what could change, from the last `--auto-discover` scan.
- `get_consolidation_blockers`: [what keeps nodes from being removed](consolidation.md), how to fix it and what the nodes cost, for clusters whose agent has `--collect-nodes`. The arguments are `cluster` and `limit`, the number of blockers per cluster (default 20, at most 100).
- `list_recommendations`: the recommendation of every workload matching the filters below: cluster, Tailoring, target workload, current vs. recommended requests and limits per container, estimated saving (`(current - recommended requests) x replicas`, in cores and GiB; for [jobs](target-kinds.md#savings) times the average number of running pods), a short reason built from `status.lastAnalysis.explanation`, the [confidence](configuration.md#confidence), and whether it can be applied. Sorted by cluster, workload namespace and workload name, and paginated with `limit` (default 50, at most 200) and `offset`; `nextOffset` is set while more entries remain.
- `list_alerts`: the [alerts](alerts.md) that Sartor received, filtered by `cluster`, `namespace`, `workload`, `state`, `severity` and `since`. `limit` is 20 by default and at most 100.
- `get_alert`: one alert by `id`, with what happened around its start and what probably caused it. It never has logs.
- `list_cluster_changes`: what [agents recorded](agent.md#recorded-changes) in their clusters, filtered by `cluster`, `namespace`, `workload`, `types`, `since` and `before` (default: the last 24 hours), and the gaps in it. `limit` is 50 by default and at most 200.

With `--mcp-allow-writes`, an eleventh tool writes recommendations to Git:

- `apply_recommendations`: the same filters, plus `dryRun` (default `true`) and `confirm`. With `dryRun=true`, or without `confirm=true`, it returns the plan (every workload and every value `from` → `to`) and changes nothing: no Kubernetes write, no Git call. With `dryRun=false` and `confirm=true` it writes each workload through the controller's Git write-back and returns per workload `applied` (with the write-back outcome `Created`, `Updated` or `Unchanged`, the pull request and the commit), `skipped` (with the reason) or `failed` (with the error). For clusters that the server analyzes, it needs `--enable-git-writeback`, and [policies, overrides and annotations](policies.md#who-may-write-to-git) can stop it.

With [`--enable-analysis`](agent.md#recommendations), all tools cover every cluster with an agent, and each item says which `cluster` its Tailoring is in. `list_tailorings`, `get_tailoring` and `get_gpu_report` then also have the argument `cluster`. An [API key for some clusters](database.md#api-keys) sees and changes only these.

## Filters

Every Tailoring is one workload, and its `spec.target.cluster` names the cluster the workload runs in (the value of the Atelier's `prometheus.clusterLabel`, `metricsSource.clickhouse.clusterAttribute` or `metricsSource.datadog.clusterTag`), so the filters select workloads across all clusters whose Tailorings this server can read. They are combined with AND:

| Filter | Matches | Syntax |
|--------|---------|--------|
| `cluster` | `spec.target.cluster` | Name or glob (`*`, `?`, `[a-z]`, `[^a-z]`, as Go's `path.Match`; `*` does not match `/`). Empty means all clusters; `*` also matches Tailorings without a cluster. |
| `namespace` | The target workload's namespace (`spec.target.namespace`, else the Tailoring's namespace) | Name or glob, such as `example-*`. `*` matches every namespace. |
| `workload` | `spec.target.name` | Name or glob. A name alone matches that workload in every cluster. |
| `labelSelector` | The labels of the **Tailoring** objects, not of the workloads | Kubernetes label selector, such as `team=example` or `tier in (web,api)`. An invalid selector is an error. |

## How `apply_recommendations` writes

It calls the same code as the controller's write-back (`--enable-git-writeback`): the request is built from `spec.writeBack` and the Atelier's `prSettings`, values are bounded by the safety rails and [`maxChangePercent`](configuration.md#how-far-one-change-goes) against the requests and limits the last analysis saw (so the plan shows the values that will be written, which may differ from the raw recommendation), and `writeback.Apply` commits to the Tailoring's own branch (`<branchPrefix><namespace>/<name>`, or [another one](agent.md#pull-requests) if the server analyzes the cluster). An open pull request on that branch gets a new commit instead of a second pull request, and nothing is committed when Git already holds the values, so applying twice does not duplicate pull requests. The pull request is then recorded in the Tailoring status, as the controller does. The controller's cooldown (`prSettings.cooldownPeriod`) and `minChangePercent` threshold are not applied: they schedule automatic write-backs, while this is an explicit request. For the same reason it also lowers values while the [confidence](configuration.md#confidence) is low, which the plan reports as `confidence`.

### Skipped workloads

Workloads are skipped with a reason when they cannot be applied: `noRecommendation` (not analyzed yet, no usage samples, or, for Helm and Flux write-back, an analysis by an older version that did not record every container), `paused` (`spec.paused`), `ignored` (`status.ignored`: the last pull request was closed with the `sartor-ignore` label), `targetNotFound`, `podsDisagree` (pods report different requests, for example during a rollout), `signalsUnavailable` (a query failed, so it is not known whether a container was OOM-killed), `invalidWriteBack` (the `spec.writeBack` settings are invalid, or Helm values are written for a workload with several containers and it is not known where each has its values), `noChange` (the bounded values equal the current ones), `notInPlace` (an agent applies the changes, and running pods can't get these values, or an autoscaler would work against them) and `ranShort` (every container that would change was OOM-killed or throttled, and a safety rail or LimitRange would lower its values). After a change of `spec.target` the reasons are `targetChanged` (the last analysis is of the previous workload, whose values are not shown), `targetUnknown` (the spec was edited after an analysis by an older version, which did not record its workload) and `otherTargetPullRequest` (a pull request for the previous workload is still open: merge or close it first; without `--track-pull-requests` this is only found when writing, and reported as failed). For [target kinds](target-kinds.md#when-nothing-is-written-to-git) they are `ownerTargeted` (another Tailoring targets the resource that the workload belongs to), `targetImmutable` (a Job, which can't be changed) and `resourcesOverridden` (the pods don't have the values of the resource). The first six and these six are also reported by `list_recommendations`. When a Tailoring is edited while `apply_recommendations` runs, nothing is written for it and it is reported as failed.

### Safety limits

At least one filter that can exclude workloads is required (an empty filter, or only `*` patterns, is refused), unless `namespace` is exactly `*`, so applying to every workload is always explicit (`{"namespace": "*"}`); matching workloads are handled in the order above and one call stops after 20 workloads that change, returning `nextOffset` (the following workloads are not examined), so call again with the same arguments and `offset` set to `nextOffset` for the next ones, after a dry run of that page; at most 50 skipped workloads are listed (`skippedByReason` counts all of them); a call stops after 3 minutes and reports the workloads it did not reach as failed. The Git credentials are read from the Secret the Atelier references, only from the server's own namespace (`POD_NAMESPACE`, falling back to the service account namespace), so the server must run in the controller's namespace. Its service account needs `get` on that Secret and `update` on `tailorings/status`.

## Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--enable-mcp` | `true` | Serve the MCP server on `/mcp`. When API keys are configured, it requires one of them, like the REST API. Without API keys, `/mcp` and the REST API are open, and a warning is logged at startup. |
| `--mcp-allow-writes` | `false` | Register `apply_recommendations`. When `false`, the tool does not exist. When `true` but no API key is loaded, the tool is not registered and an error is logged at startup, so an unauthenticated `/mcp` can never write. |
| `--mcp-auth` | | Deprecated and without effect: configured API keys always apply to `/mcp`. The server still accepts the flag, and logs a warning when `false` is ignored. |
| `--workload-source` | `kubernetes` | Set it to the controller's `--workload-source`. With `metrics`, `apply_recommendations` skips containers that are missing from the Git file, as the controller does in metrics-only mode. Only used with `--mcp-allow-writes`. |

## Connecting a client

With [API keys](api-reference.md#conventions), pass one of them:

```bash
claude mcp add --transport http sartor http://sartor.example.com:8080/mcp --header "Authorization: Bearer $SARTOR_API_KEY"
```

Without API keys, limit who can reach the server, for example with a NetworkPolicy, and connect with:

```bash
claude mcp add --transport http sartor http://sartor.example.com:8080/mcp
```

With [sign-in](sign-in.md#mcp-clients), clients that support OAuth can sign in at your identity provider instead, and people can use a personal token.

With an API key and `--mcp-allow-writes`, the first command also exposes `apply_recommendations`. MCP clients see it annotated as destructive and not idempotent, and the server instructions ask agents to show the dry-run plan and get approval before calling it with `dryRun=false` and `confirm=true`.

Requests that reach the server on a loopback address must use a loopback `Host` (DNS-rebinding protection), so a proxy in front of the server should connect to the pod IP rather than `127.0.0.1`. `kubectl port-forward` to `http://localhost:8080/mcp` works.
