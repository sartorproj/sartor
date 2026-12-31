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
- **`priority`** is a number that no other policy has. The highest one counts first.
- **`preset`** fills in what `settings` and `guardrails` leave out. `GET /policy-presets` shows the values of `conservative`, `balanced` and `savings`.
- **`enabled: false`** keeps a policy without using it.

`POST /policies:preview` shows what a policy would change, and what deleting one would, before you save it.

Policies need the role `admin`. An API key for some clusters can only write policies that name these clusters, and no others.

## What wins

For each setting, the first of these that has a value decides:

1. The Tailoring of the workload, and its Fit Profile
2. The override of the workload
3. The policies that select it, from the highest priority to the lowest
4. The Atelier
5. The defaults of Sartor

`GET /clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}/effective-settings` shows each value, where it comes from, and what it won against.

## Guardrails

Guardrails are different: those of **all** policies that select the workload apply, whatever their priority, and the strictest value wins. A Tailoring can't loosen them. If they contradict each other, such as a `minCPU` above the `maxCPU` of another policy, `guardrailConflict` blocks pull requests until someone fixes it.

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
> The server only analyzes workloads that have a Tailoring. An override for one without, which also has `writeBack`, is stored and shown in `…/effective-settings`, but nothing is written for it: `noTailoring` says so. The [scans](scan.md) recommend values for such workloads.

`POST …/override:preview` shows what an override would change.

## Changing what exists

`PUT` replaces everything. To change a policy or an override, send the `ETag` you got with it as `If-Match`. Without it the answer is `428`, and with an old one `412`, so nobody overwrites what somebody else has just saved. `If-None-Match: *` only creates. Putting the same content again changes nothing.

Each change is in the [audit events](webhooks.md#audit-events), with who made it.
