# Policies and overrides

A policy says how Sartor sizes the workloads it selects, and which limits it must keep to, for one cluster or for hundreds. An override does the same for a single workload. Both are kept in the [database](database.md) of the server and are managed with the [API v2](api-v2.md). Sartor never changes a Tailoring because of them.

They count from the next analysis of a workload, which can take up to `--analysis-interval` (6 hours). Before the server writes to Git, it always looks at the current ones, so a policy or override that stops pull requests works at once.

They are only for clusters whose [agent](agent.md) has replaced the controller. While a controller analyzes a cluster, it knows neither policies nor overrides, and `…/effective-settings` says so with `controllerRunning`.

## A policy

```bash
curl -X PUT -H "Authorization: Bearer $SARTOR_API_KEY" -H "If-None-Match: *" \
  http://localhost:8080/api/v2/policies/production -d '{
    "priority": 100,
    "scope": {
      "include": [{"clusters": ["prod-*"]}],
      "exclude": [{"namespaces": ["kube-system"]}]
    },
    "preset": "conservative",
    "settings": {"analysisWindow": "14d"},
    "guardrails": {"minMemory": "64Mi", "maxChangePercent": 50},
    "mode": "write"
  }'
```

- **`scope`** selects the workloads that match any item of `include` and none of `exclude`. All fields of an item must match: `clusters`, `namespaces`, `kinds` and `names`, where `*` stands for any characters. Without `include` it is about all workloads.
- **`settings.autoscaling`** says whether the [targets of autoscalers](configuration.md#autoscalingpolicy) become fixed values. By default they stay. `forecast: show` in it [forecasts the load](configuration.md#forecasting-the-load) of workloads that KEDA scales, and `write` lets KEDA [scale on it](configuration.md#scaling-on-the-forecast).
- **`priority`** is a number that no other policy has. The highest one counts first.
- **`preset`** fills in what `settings` and `guardrails` leave out. `GET /policy-presets` shows the values of `conservative`, `balanced` and `savings`. For `maxChangePercent`, see [which value counts](configuration.md#how-far-one-change-goes): the strictest of the guardrails and the strategy's own one. A guardrail allows only 1 to 99, so `strategyParameters.maxChangePercent: 100` turns the limit off only when no guardrail sets one, and only for workloads without a Tailoring.
- **`enabled: false`** keeps a policy without using it.

`POST /policies:preview` shows what a policy would change, and what deleting one would, before you save it.

Policies need the role `admin`. An API key for some clusters can only write policies that name these clusters, and no others. One for some namespaces reads the policies that can apply there, and can change overrides there with the role `operator`.

## What wins

For each setting, the first of these that has a value decides:

1. The Tailoring of the workload, and its Fit Profile
2. The override of the workload
3. The policies that select it, from the highest priority to the lowest
4. The Atelier
5. The defaults of Sartor

`GET /clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}/effective-settings` shows each value, where it comes from, and what it won against.

## Workloads without a Tailoring

A policy is enough to get recommendations: with `--enable-analysis`, the server also analyzes the workloads that an enabled policy selects and that have no Tailoring. That works in clusters with an [agent](agent.md) and without a controller. They are in the same lists of the API v2, with history and savings, but `tailoring` and `fitProfile` are absent. `GET /workloads?managed=false` returns only them. The API v1 and MCP don't show them.

**Pull requests** need to know the file in Git, which Sartor never guesses. Until an override has it as `writeBack`, `noFile` blocks them:

```bash
curl -X PUT -H "Authorization: Bearer $SARTOR_API_KEY" -H "If-None-Match: *" \
  http://localhost:8080/api/v2/clusters/prod-eu/namespaces/shop/workloads/Deployment/web/override \
  -d '{"writeBack": {"repository": "https://github.com/acme/apps", "path": "shop/web.yaml", "type": "raw"}}'
```

Then the same rules apply as with a Tailoring.

- **A new policy** is noticed within 15 seconds. If it selects many workloads, they are added step by step: as long as 200 of them wait for their first analysis, no others are added. At most 200 are added every 15 seconds, so 20,000 take at least 25 minutes. If the servers can't keep up with the analyses, new workloads get in much more slowly, because about 200 are added per full pass over all workloads: with 800 workloads and 100 analyses a minute, about 25 a minute. Set a longer `--analysis-interval` or run more servers then. Workloads with a history are added at once. New and edited Tailorings are analyzed before all of them.
- **If you create a Tailoring later**, it takes over the history, the cooldown and the open pull request. Its `writeBack` counts from then on, and that of the override is ignored. If it names another repository, close the open pull request first, because Sartor can't move it.
- **If you delete the Tailoring**, the policies take over in the same way.
- **When no policy selects the workload any more**, the analysis ends. An open pull request stays as it is, and Sartor doesn't follow it. If a policy selects the workload again within 30 days, it goes on where it was.

## Guardrails

Guardrails are different: those of **all** policies that select the workload apply, whatever their priority, and the strictest value wins. A Tailoring can't loosen them. If they contradict each other, such as a `minCPU` above the `maxCPU` of another policy, `guardrailConflict` blocks pull requests until someone fixes it.

`maxForecastErrorPercent` and `maxForecastExtraPodHoursPercent` are about the [forecast of the load](configuration.md#forecasting-the-load) and never block pull requests. Without them, 20 and 15 count. A forecast that was `ready` pauses when it is more than 10 percentage points above one of them.

## Who may write to Git

With `"mode": "recommend"` a policy only allows recommendations, and with `"write"` also pull requests.

> [!WARNING]
> If several policies with a `mode` select a workload, only the one with the highest priority decides. A `recommend` policy doesn't protect a workload from a `write` policy with a higher priority. Give the policies that protect something the highest priorities, or use one of the following.

These always stop pull requests, whatever the policies say:

- `paused: true` in the Tailoring
- `"paused": true` in the override
- The annotation on the workload or its namespace:

  ```yaml
  metadata:
    annotations:
      sartor.sartorproj.io/write-back: disabled
  ```

  Any value but `enabled` counts as `disabled`. `enabled` turns nothing on that something else has turned off. The server learns of annotations from the agent. It opens no pull request until the agent has sent the namespace of the workload.

In a cluster without an agent, the server can't see annotations. That only matters for a Tailoring that names such a cluster in `spec.target.cluster`: pause it, or use an override or a policy.

## Overrides

An override is for one workload. It needs the role `operator`.

```bash
curl -X PUT -H "Authorization: Bearer $SARTOR_API_KEY" -H "If-None-Match: *" \
  http://localhost:8080/api/v2/clusters/prod-eu/namespaces/shop/workloads/Deployment/web/override \
  -d '{"reason": "Sale until Monday", "paused": true}'
```

The Tailoring decides about `writeBack` and the strategy, so an override of a workload with one can't have them.

> [!NOTE]
> An override alone doesn't make the server analyze a workload. It needs a Tailoring, or a policy that selects it. Otherwise `noTailoring` in `…/effective-settings` says that nothing happens.

`POST …/override:preview` shows what an override would change.

## Changing what exists

`PUT` replaces everything. To change a policy or an override, send the `ETag` you got with it as `If-Match`. Without it the answer is `428`, and with an old one `412`, so nobody overwrites what somebody else has just saved. `If-None-Match: *` only creates. Putting the same content again changes nothing.

Each change is in the [audit events](webhooks.md#audit-events), with who made it.
