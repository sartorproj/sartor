# API v2

The API v2 reads what Sartor knows about the workloads of one or several clusters, and manages clusters, [policies](policies.md) and [webhooks](webhooks.md). It works with and without a [database](database.md). The API v1 was removed; see [Upgrading from the API v1](#upgrading-from-the-api-v1).

The reference is the OpenAPI document, which every server also serves at `/api/v2/openapi.yaml`: [`api/openapi/v2.yaml`](../api/openapi/v2.yaml). How the numbers in the reports are calculated is in the [reference of the fields](api-reference.md).

## Endpoints

All are below `/api/v2`, and `GET` where nothing else is said:

| Path | Returns |
|------|---------|
| `/server-info` | Version, state of the database, who the caller is and [what it may do](database.md#access-rules), which `features` this version has, which of them are `missing` here and why, and whether [analyses are late](agent.md#recommendations) |
| `/clusters`, `/clusters/{cluster}` | Clusters with their number of workloads and open pull requests, the time of the last analysis and, if there is one, the state of their [agent](agent.md) |
| `POST /clusters` | Adds a cluster, and returns a token and the commands that [connect](agent.md#connect-a-cluster) its agent |
| `POST /clusters/{cluster}/bootstrap-tokens` | Another token for a cluster |
| `/workloads` | Workloads that Sartor analyzes, because of a Tailoring or [only of a policy](policies.md#workloads-without-a-tailoring), their health, savings and last pull request. Filtered, sorted and in pages, with totals of everything that matches |
| `…/workloads/{kind}/{name}` | One workload, with its conditions, autoscalers and where its values are in Git |
| `…/recommendation` | Current and recommended requests and limits, the p95 and p99 usage behind them, and how they were calculated. `applicable` says whether they can be written to Git, or `notApplicableReason` why not |
| `…/history` | One recommendation for each day |
| `…/metrics`, `…/forecast` | Usage of a container, measured and expected |
| `…/scaling-forecast` | The [forecast of the cpu load](configuration.md#forecasting-the-load) of all pods together, the pods it needs, the load of the day before, and the checks of the last 90 days. Empty unless it is turned on |
| `…/effective-settings` | The [settings](policies.md#what-wins) of a workload, where each value comes from, and what stops pull requests |
| `…/override`, `/overrides` | [Overrides](policies.md#overrides). `PUT` creates or changes one, `DELETE` removes it |
| `POST …/override:preview` | What an override would change |
| `/changes`, `/changes/{change}` | [Pull requests](agent.md#pull-requests) and [changes without Git](policies.md#changes-without-git) of all workloads, the newest first, how far each one is, and totals. Filtered by phase, time, cluster and more. With `phase=proposed`, those that wait and why. `trigger` is there when a change is about the [trigger of the forecast](configuration.md#scaling-on-the-forecast), and says whether KEDA reads it; with an empty `written` there is nothing else in the change |
| `POST /changes/{change}/approve`, `…/reject` | Decides about a change that waits for an [approval](policies.md#approvals) |
| `POST /changes/{change}/undo`, `…/pull-request` | For a change that an agent applied [without Git](policies.md#changes-without-git): undoes it, or opens a pull request with its values |
| `/clusters/{cluster}/applying`, `/clusters/{cluster}/brake` | What the agent of a cluster applies. `PUT` to `brake` pauses or stops all of that, `DELETE` lets it go on |
| `/policies`, `/policies/{policy}` | [Policies](policies.md). `PUT` creates or changes one, `DELETE` removes it |
| `POST /policies:preview` | What a policy would change |
| `/policy-presets` | The presets of policies |
| `/analytics/savings`, `/analytics/top-gains`, `/analytics/verified-savings`, `/analytics/fleet` | The [savings](api-reference.md#savings), the containers with the [most to save](api-reference.md#top-gains), what [merged changes saved](api-reference.md#verified-savings), and [requests, limits and usage over time](api-reference.md#fleet-overview), for all or some clusters and namespaces |
| `/discovery` | The last scan of each cluster, which also covers workloads without a Tailoring: totals, prices, warnings and GPUs |
| `/discovery/workloads`, `/discovery/skipped` | The workloads of the [scans](api-reference.md#discovery-report) with their usage, and those that could not be analyzed |
| `/consolidation`, `/consolidation/blockers`, `/consolidation/nodes` | [What keeps nodes from being removed](consolidation.md), and what they cost, for clusters whose agent has `--collect-nodes` |
| `/clusters/{cluster}/draining`, `/clusters/{cluster}/drains/{drain}` | [Emptying nodes](consolidation.md#emptying-nodes): the settings, the plan, its progress and the last ones. `PUT` saves the settings, `POST` to `drains` asks for the plan of a node, and `…/approve`, `…/reject` and `…/stop` decide about it |
| `POST /clusters/{cluster}/blocker-fixes` | Opens a pull request that ends a [blocker](consolidation.md#fixes-in-git) |
| `/fit-profiles`, `/clusters/{cluster}/namespaces/{namespace}/fit-profiles/{name}` | Fit Profiles, whether they are valid, and how many workloads use them |
| `/strategies`, `/strategies/{name}` | Strategies and their parameters |
| `/costs`, `/costs/current` | Costs from OpenCost: by namespace or controller in a time window, and of the nodes now |
| `/integrations`, `/integrations/{integration}` | The services that Sartor can work with, such as sources of metrics: which are set up, where, and whether they work. Settings are only `set` or not, and never have a value. `forwarding` says how [sending alerts on](alert-enrichment.md) goes |
| `POST /integrations/{integration}/test` | Asks the service now. Needs the role `admin` for all clusters |
| `/promotion-stages`, `/promotions` | What [Kargo](agent.md#kargo) promoted, for which workloads, and what is in each stage. Needs an agent with `--collect-kargo` |
| `/settings` | What the Atelier says, and whether Sartor reaches what is connected with it; never credentials. When the server analyzes, `metricsSource` also says who checked the metrics and how it is in each cluster, and has no `connected` as long as nobody knows. `gitProvider` has the [reason](configuration.md#without-a-controller) why pull requests can't be opened |
| `/alerts/{alert}/logs` | [Logs around the start of an alert](agent.md#logs-for-alerts). Needs the role `operator`, `approver` or `admin` |
| `/audit-events` | [Who did what](webhooks.md#audit-events), the newest first |
| `/audit-events:export` | All of them that match, as JSON lines or CSV |
| `/api-keys` | The [API keys](database.md#api-keys) in the database, without the keys themselves |
| `/access-rules`, `/access-rules/{rule}` | [Access rules](database.md#access-rules), which give API keys, people and groups roles. `PUT` creates or changes one, `DELETE` removes it |
| `/auth/…` | [Signing in](sign-in.md) and out, who is signed in, and personal tokens |
| `/groups`, `/scim-providers` | [Groups that an identity provider sent over SCIM](sign-in.md#people-and-groups-over-scim), and what of that doesn't count |
| `/users`, `/users/{user}/sessions` | People who have signed in or were sent over SCIM. `DELETE` ends their sessions and personal tokens |
| `/webhooks`, `/webhooks/{webhook}` | [Webhooks](webhooks.md). `PUT` creates or changes one, `DELETE` removes it |
| `POST /webhooks/{webhook}/test` | Sends a test event |
| `/webhooks/{webhook}/deliveries` | What was sent to a webhook, what waits and what went wrong |
| `/alerts`, `/alerts/{alert}` | [Alerts](alertmanager.md) that Sartor received, the newest first, with their cluster and workload or why these aren't known |
| `/cluster-changes` | [What changed in the clusters](agent.md#recorded-changes), the newest first. Needs an agent with `--record-changes` |
| `/incidents`, `/incidents/{incident}` | Incidents of [incident.io](incident-io.md) and [PagerDuty](pagerduty.md), the newest first. `alertId` is the alert that [Sartor sent](alert-enrichment.md), if one is the reason |
| `/alerts/{alert}/evidence` | [What happened around the start of an alert](alerts.md#evidence), and its likely cause |
| `POST /alerts/{alert}/fix` | [Opens a pull request with the fix of an alert](alerts.md#fixes). Needs the role `operator` |
| `/alert-routes` | [Which chat gets which alerts](alerts.md#routes). Needs a key for all clusters, and the role `admin` to change them |
| `POST /alert-receivers/{receiver}` | Where services send alerts. It needs no API key, but what the settings of the receiver say |
| `/messages` | [Messages](messages.md) to chats: what was sent, what waits and what went wrong. Needs the role `admin` for all clusters |

`…` is `/clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}`.

```bash
curl -H "Authorization: Bearer $SARTOR_API_KEY" \
  "http://localhost:8080/api/v2/workloads?namespace=apps&sort=cpu&order=desc&pageSize=10"
```

## Conventions

- **Clusters** always have a name. A Tailoring without `spec.target.cluster` is about a workload in its own cluster. The one the server runs in is called `local` or what `--cluster-name` says. Encode special characters in paths, such as `/` as `%2F`.
- **Kinds** are written as in Kubernetes: `Deployment`. If several API groups have the kind, add the group: `Kafka.kafka.strimzi.io`. If several components of a workload have a Tailoring, choose one with `?component=`. When a request could mean several workloads, the answer is `400` with the code `ambiguous_workload` and the `choices`.
- **Several Tailorings for one workload** count as one. The one in the cluster of the workload is shown, or else the oldest, and `otherTailorings` names the others.
- **Lists** have at most `pageSize` items (default 50, at most 1000). While there are more, `nextPageToken` is set; send it as `pageToken`, with the same filters. Nothing is skipped or repeated when workloads come and go between two pages.
- **Workloads can be up to 5 seconds old.** Requests in that time share what was read, because reading thousands of Tailorings takes most of the time of a request.
- **Costs** come from OpenCost, for everything it knows. It has its own names for clusters, so keys for some clusters or namespaces get `403`.
- **Nodes** have workloads of any namespace, so `/consolidation` and what is below it need rights for whole clusters, and leave out the others. Keys for some namespaces get `403`.
- **Scans** need `--auto-discover`. They cover the cluster the server runs in and, with `--enable-analysis`, all clusters with an agent. The `state` of others is `off`. `--auto-discover-namespaces` counts for all of them. After a failed scan the last result stays, and `failedAt` is set.
- **Keys for some clusters** can read `/strategies` and `/settings`, which are the same for all clusters. They don't see the GPUs in `/discovery`, because the metrics can cover other clusters, and `targetKinds` in `/settings` only if they are for the cluster the server runs in.
- **Keys for some namespaces** see only the policies and Fit Profiles that matter for these, without the names of other places. In totals, `coverage` has the number of clusters and namespaces they are for.
- **Unknown parameters and values** are refused with `400`, so a typing error doesn't look like an answer.
- **Missing fields** mean that something is unknown or doesn't apply, never that it is zero.
- **Keys** are sent in `Authorization: Bearer` or `X-API-Key`, not in the URL.

## Errors

Errors are `application/problem+json` ([RFC 9457](https://www.rfc-editor.org/rfc/rfc9457)). `code` stays the same between versions; `detail` is for people.

```json
{"title": "Bad Request", "status": 400, "code": "invalid_parameter", "detail": "sort: \"name\" is not one of its values"}
```

| Status | `code` |
|--------|--------|
| 400 | `invalid_parameter`, `invalid_page_token`, `ambiguous_workload`, `several_credentials` |
| 401 | `api_key_required`, `api_key_invalid` (unknown, expired or revoked). With [sign-in](sign-in.md): `sign_in_required`, `personal_token_invalid`, `idp_token_invalid` |
| 403 | `forbidden`: the role isn't enough, or the key isn't for this cluster, whether it exists or not. For a namespace that the key isn't for, it is `404`. `own_request`: whoever asked for a change can't approve it. `session_required`: only somebody signed in with a browser can do this. `cross_origin`: a page of another address sent the request. `recovery_key_invalid` |
| 404 | `not_found`, `atelier_not_found`, `opencost_not_found` |
| 405 | `method_not_allowed` |
| 409 | `not_analyzed`: the pods of the workload aren't known before its first analysis. `webhook_disabled`, `too_many_webhooks`, `priority_taken`, `too_many_policies`, `cluster_exists`, `too_many_access_rules`, `too_many_personal_tokens`. `last_admin`: nobody could manage access any more. `change_differs`, `already_decided`, `approval_ended`, `approvals_unavailable`: see [approvals](policies.md#approvals). `requester_unknown`, `not_applied`, `changes_stopped`, `brake_differs`, `pull_request_refused`: see [changes without Git](policies.md#changes-without-git). `agents_required`: no agent can connect to this server |
| 410 | `gone`: the route was part of the API v1. `detail` names the one that replaces it |
| 412 | `revision_mismatch`: what you change isn't the one of the `If-Match` header any more, or exists despite `If-None-Match: *` |
| 413 | `request_too_large` |
| 428 | `revision_required`: a policy, an override or an access rule exists, and changing it needs `If-Match` |
| 429 | `too_many_exports`: this server has two downloads of audit events already. `too_many_attempts`: too many wrong recovery keys within a minute |
| 500 | `internal_error`, also when the metrics backend fails |
| 502 | `pull_request_refused`: the Git provider refused the pull request with the values of a change, or can't be reached |
| 501 | `database_required`, `encryption_key_required`, `sign_in_not_configured`, `scim_not_configured`: this server isn't set up for it |
| 503 | `database_unavailable`. `identity_provider_unavailable`: its keys aren't known yet, so its tokens can't be checked. `agent_unavailable`: the metrics come from the agent of the cluster, which isn't connected to the server that got the request. `metrics_unavailable`: the metrics of the cluster aren't set up |
| 504 | `timeout` |

When the database is away, `/clusters` still answers, but without what the database knows about agents. `agentsUnavailable` is `true` then. This is for keys from the Kubernetes Secret, or a server without keys: a key from the database can't be checked then and gets `503`.

## Without a database

Everything works, except for `/alerts`, `/alert-routes`, `/cluster-changes`, `/incidents`, `/audit-events`, `/api-keys`, `/access-rules`, `/webhooks`, `/messages`, `/policies` and overrides, which answer `501`. `…/history` and `/changes` then have only what the status of the Tailorings has room for, and nothing of deleted ones.

## Upgrading from the API v1

The API v1 was removed. Its routes answer `410 Gone` with the code `gone`, and `detail` names the route that replaces them, if there is one. That needs no key, so it also reaches a client whose key is wrong.

**Update the UI together with the server.** Use the UI of the same release as the server. A UI that is newer than its server says so when the server is too old for it.

| API v1, below `/api/v1` | Now, below `/api/v2` |
|-------------------------|----------------------|
| `tailorings`, `dashboard/stats` | `/workloads`, which also has the totals, and `/changes` |
| `tailorings/{namespace}/{name}` | `…` of the workload. `/workloads` has the name of the Tailoring of each |
| `tailorings/{namespace}/{name}/explanation`, `recommendations/{namespace}/{name}`, `metrics/{namespace}/{name}` | `…/recommendation` |
| `atelier` | `/settings` |
| `analytics/savings`, `analytics/top-gains`, `analytics/verified-savings`, `analytics/fleet` | The same path |
| `analytics/savings/workloads` | `/workloads` |
| `discovery/report` | `/discovery`, `/discovery/workloads` and `/discovery/skipped` |
| `fitprofiles` | `/fit-profiles` |
| `fitprofiles/{namespace}/{name}` | `/clusters/{cluster}/namespaces/{namespace}/fit-profiles/{name}` |
| `strategies`, `strategies/{name}` | The same path |
| `prometheus/metrics`, `prometheus/forecast` | `…/metrics`, `…/forecast` |
| `opencost/allocations`, `opencost/summary` | `/costs` |
| `opencost/namespaces`, `opencost/controllers` | `/costs?groupBy=namespace`, `/costs?groupBy=controller` |
| `opencost/health` | `/settings` |
| `opencost/analytics/…`, `opencost/namespace/…` | `/costs/current` |
| `opencost/metrics` | Nothing. Ask OpenCost |
| `argocd/…` | Nothing. Ask Argo CD. Which applications deploy a workload is in `gitOps` of the workload |

What else is different:

- **Answers** have no envelope with `success` and `data`. Errors are [problems](#errors), and an unknown key gets `401` instead of `403`.
- **Keys** aren't taken from the query parameter `api_key` any more, except by MCP.
- **Workloads** have an address with their cluster, which is `local` for the one the server runs in, or what `--cluster-name` says. The API v1 left it empty.
- **Prices** can't be given in the request. Set them in [`spec.pricing`](configuration.md#pricingconfig) of the Atelier.
- **Lists** have `pageToken` instead of `offset`, and can be sorted by name, cpu, memory and cost.
- **Forecasts** always select their model. Its orders can't be given in the request any more, but still in a [FitProfile](arima-strategy.md#parameters).
- **Costs** are grouped by namespace or controller, without usage per pod or a step of your own.
- **The discovery report in one file** is what [`sartor scan -o json`](scan.md) prints.

The MCP tools have the same names and arguments as before. The Prometheus API at `/api/v1/query` that Sartor reads metrics from belongs to your metrics backend and is not affected.
