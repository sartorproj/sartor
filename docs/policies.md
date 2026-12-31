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
- **`settings.autoscaling`** says whether the [targets of autoscalers](configuration.md#autoscalingpolicy) become fixed values. By default they stay.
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

## Approvals

A policy can require that a person approves each change before Sartor writes it to Git:

```bash
curl -X PUT -H "Authorization: Bearer $SARTOR_API_KEY" https://sartor.example.com/api/v2/policies/production --data @- <<EOF
{"priority": 100, "scope": {"include": [{"clusters": ["production"]}]}, "guardrails": {"approval": {"required": true}}}
EOF
```

| Field | Default | Description |
|-------|---------|-------------|
| `required` | `false` | Whether somebody has to approve |
| `allowSelf` | `false` | Whether whoever asked for a change can approve it |
| `expiresAfter` | `24h` | How long an approval can be used, from `1h` to `7d` |

It is a guardrail: no other policy, override or Tailoring can turn it off, and of several rules the strictest values count. Without one, nothing changes. It needs [sign-in](sign-in.md), and a server without it refuses such a policy with `409` and `approvals_unavailable`.

1. The change is `proposed` and waits, and there is an `approval.requested` event for [webhooks](webhooks.md). `/changes?approval=pending` lists all that wait.
2. `/changes/{change}` shows the values, the file, who asked for them, and the policies with who changed them last.
3. Somebody with the role `approver` or `admin` for the workload approves or rejects it, with the `digest` of what they saw.
4. Sartor opens the pull request within some seconds. Merging it is up to you, as always.

- **Who can decide:** only people who are signed in with a browser. API keys, personal tokens, the recovery key and MCP can't. An `operator` can't either.
- **Nobody approves their own request.** Those who asked for a change over MCP or last edited the override of the workload can't approve it, and neither can the person who created the API key for that. Changes that Sartor proposes on its own have no requester.
- **An approval is for exactly what was shown, once.** With other values, another file or branch, or changed policies, Sartor asks again. Differences below `minChangePercent` don't count: then the values that were approved are written. When the approval is used, Sartor checks again that the person can still approve there.
- **Open pull requests** also need a new approval before their values change. If the values in one turn out to be too low, Sartor closes it with a comment, so that nobody merges it, and opens one again after the approval. If it can't close it, the description of the pull request and the status of the workload say so.
- **A request ends** after 7 days without a decision, and an approval after `expiresAfter`, also while the cluster is away. If the values still make sense, the next analysis asks again.
- **After a rejection,** about the same values aren't proposed again until the cooldown is over.
- **After a restore** of the database from a backup, approvals that weren't used don't count any more.
- **Without sign-in,** when it is turned off later, these changes wait with `signInRequired`.

> [!WARNING]
> **API keys don't tell who uses them.** `server keys create` can't know who runs it, so somebody could ask for a change with such a key and then approve it. The change then has `requesterUnknown: true`, also in the audit events. Look at that before you approve. Use [personal tokens](sign-in.md#personal-tokens) instead of keys with the role `operator` to avoid it.

There are more limits:

- Only the server knows policies. A controller in a cluster opens pull requests without an approval, also when somebody applies a recommendation of such a cluster over MCP. Let [the server analyze](agent.md#recommendations) the clusters that need approvals.
- During an update from a version without approvals, servers with the old version don't ask for any. Add the policy when all are updated.
- The groups of a person are those of the last sign-in. When somebody shouldn't approve any more, change the [access rule](database.md#access-rules), or remove them at the identity provider and end their sessions. An approval they gave before still counts until it expires if they keep the role in Sartor.

## Changes without Git

The [agent](agent.md#changes-of-running-pods) of a cluster can give the new values to the pods itself, without a pull request and without a restart. A policy turns that on:

```bash
curl -X PUT -H "Authorization: Bearer $SARTOR_API_KEY" -H "If-None-Match: *" \
  https://sartor.example.com/api/v2/policies/shop -d '{
    "priority": 200,
    "scope": {"include": [{"clusters": ["prod-eu"], "namespaces": ["shop"]}]},
    "settings": {"applyWith": "agent"}
  }'
```

It needs all of these, and `writeBack.blockedBy` in `…/effective-settings` says what is missing for a workload:

- An agent with [`--apply-namespaces`](agent.md#changes-of-running-pods) for the namespace, and Kubernetes 1.36 or newer
- [`--enable-git-writeback`](agent.md#pull-requests) of the server. Despite its name, this flag allows all changes, also those without Git. A Git provider that works isn't needed, and neither is `writeBack`
- [Sign-in](sign-in.md), and somebody with the role `approver` or `admin` for the namespace. Otherwise the server refuses the policy with `409` and `approvals_unavailable`

**Somebody has to approve each change,** also when no policy says so. A policy with `agent` can't have `approval.required: false`, and an approval counts for at most 24 hours. The rest is as described under [approvals](#approvals), with one more rule: when nobody knows who asked for a change, nobody can approve it, because it could be their own request. That is so when they asked over MCP, or last edited the override, with an API key that no signed-in person created. In the case of the override, the workload has `requesterUnknown` in `blockedBy`. Save the override again while you are signed in or with a [personal token](sign-in.md#personal-tokens), or allow it with the guardrail `"approval": {"required": true, "allowSelf": true}`.

> [!WARNING]
> Sartor can't notice when somebody uses a key that another person created. The one who created it counts as the one who asked.

**After the approval,** the agent changes one running pod. If that does well for 10 minutes, the others follow, and new pods start with the values. `applied` of the change says how far it is and why some pods don't have them yet. The workload itself stays as it is. So Git and the cluster differ until somebody changes the file, and Argo CD or Flux don't show it.

| To | Do this |
|----|---------|
| **Undo a change** | `POST /changes/{change}/undo`, without an approval. New pods get the values of the workload again, and running ones too, as far as that works without a restart |
| **Pause all changes** | `PUT /clusters/{cluster}/brake` with `{"level": "pause"}`, or with `?namespace=` for one namespace. No pod is changed until it ends |
| **Stop them** | The same with `{"level": "stop"}`. New pods also get the values of their workload. Running pods keep what they have |
| **Go on** | `DELETE /clusters/{cluster}/brake`, only as `admin` |
| **Move the values to Git** | `POST /changes/{change}/pull-request` opens a pull request with what new pods have now. It needs `writeBack`, and an approval if a policy requires one for pull requests |

`operator`, `approver` and `admin` can undo, pause and stop. If the agent is away, it is told when it is back. To stop without the server, [use `kubectl`](agent.md#changes-of-running-pods).

- **Sartor undoes a change by itself** when the workload gets worse after it, for example because of more throttling or restarts. Running pods then only get CPU and memory back, and never lose any. That goes on for as long as new pods get the values, also after later changes.
- **When the workload gets other values,** for example from Git, those win, and the change is `superseded`.
- **A pull request that is open** when the policy changes is finished first. The agent gets no change for that workload before it is merged or closed.
- **Only policies can turn it on.** An override can have `"applyWith": "pullRequest"`, to leave out one workload. The guardrail `"pullRequestOnly": true` keeps it off for everything in its scope, whatever other policies say.
- **An agent doesn't add a limit** to a container that has none. Where a change needs one, for example because of a `LimitRange`, nobody is asked, and the workload shows why.
- **When the policy ends or changes,** pods keep the values of earlier changes. Undo them if you don't want that.

## Who may write to Git

With `"mode": "recommend"` a policy only allows recommendations, and with `"write"` also pull requests.

> [!WARNING]
> If several policies with a `mode` select a workload, only the one with the highest priority decides. A `recommend` policy doesn't protect a workload from a `write` policy with a higher priority. Give the policies that protect something the highest priorities, or use one of the following.

These always stop pull requests and changes without Git, whatever the policies say:

- `paused: true` in the Tailoring
- `"paused": true` in the override
- The annotation on the workload or its namespace:

  ```yaml
  metadata:
    annotations:
      sartor.sartorproj.io/write-back: disabled
  ```

  Any value but `enabled` counts as `disabled`. `enabled` turns nothing on that something else has turned off. The server learns of annotations from the agent. It opens no pull request until the agent has sent the namespace of the workload.
  It also holds up a [change without Git](#changes-without-git) that an agent has begun. New pods keep the values they get by then, and undoing still works. To give them the values of the workload again, undo the change, or stop all changes.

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
