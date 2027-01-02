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
- **`settings.keepHigherGitValues`** says whether Sartor leaves a request or limit alone that is [higher in Git than what is running](configuration.md#higher-values-in-git). That is the default. Use `false` only for clusters that never follow Git.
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

A policy is enough to get recommendations: with `--enable-analysis`, the server also analyzes the workloads that an enabled policy selects and that have no Tailoring. That works in clusters with an [agent](agent.md) and without a controller. They are in the same lists of the API v2, with history and savings, but `tailoring` and `fitProfile` are absent. `GET /workloads?managed=false` returns only them. MCP doesn't show them.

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
| `allowSelf` | `false` | Whether whoever asked for a change, or changed its policies or override, can approve it |
| `expiresAfter` | `24h` | How long an approval can be used, from `1h` to `7d` |

It is a guardrail: no other policy, override or Tailoring can turn it off, and of several rules the strictest values count. Without one, nothing changes. It needs [sign-in](sign-in.md), and a server without it refuses such a policy with `409` and `approvals_unavailable`.

1. The change is `proposed` and waits, and there is an `approval.requested` event for [webhooks](webhooks.md). `/changes?approval=pending` lists all that wait, and `/changes?approval=pending&mayApprove=true` those that you may approve yourself, without your own requests. Its `total` counts them on all pages.
2. `/changes/{change}` shows every value that would change in Git (`fileChanges`), who asked for it, and who changed the policies and the override that can be the cause (`ruleChanges`).
3. Somebody with the role `approver` or `admin` for the workload approves or rejects it, with the `digest` of what they saw. Nobody is asked when Git has all values already.
4. Sartor opens the pull request within some seconds. Merging it is up to you, as always.

- **Who can decide:** only people who are signed in with a browser. API keys, personal tokens, the recovery key and MCP can't. An `operator` can't either.
- **Nobody approves their own request.** Those who asked for a change over MCP can't approve it, and neither can those who last edited the override of the workload or a policy that applies to it, or the person who created the API key for that. Edits that somebody else replaced or removed since still count for 30 days, and so does removing one. A policy that does nothing but to require approvals makes nobody a requester, so keep it separate from policies with settings. In a small team, one person can have edited so much that nobody else is left: then give the role `approver` to somebody else, or set `allowSelf`. Changes that Sartor proposes on its own have no other requesters.
- **An approval is for exactly what was shown, once.** With other values, another file or branch, or changed policies, Sartor asks again. Differences below `minChangePercent` don't count: then the values that were approved are written. When the approval is used, Sartor checks again that the person can still approve there.
- **Nothing else changes in Git.** `fileChanges` also has what follows from the new values: a bound of a VerticalPodAutoscaler that would be in the way, a percentage of a ScaledObject, or another workload that uses the same YAML anchor. Sartor compares it with the files once more before each commit. If somebody has changed them so that more or something else would be written, it writes nothing and asks again. Other changes to the files don't matter. While Git can't be reached, Sartor doesn't ask for new approvals.
- **Other workloads in the same file** can change too when they use the same YAML anchor. Their values have an `otherObject`. Whoever approves the change needs the role for their namespaces as well, when they decide and when the approval is used. Rejecting it only needs the role for the workload itself. Who can't see such a namespace gets `hiddenFileChanges: true` instead of the name and the values, and so does a webhook that is limited to some clusters. The audit log has everything, because only admins can read it, and they see all namespaces of their clusters.
- **Open pull requests** also need a new approval before their values change. Once they are written, the approval belongs to the change of the pull request, and `/changes/{change}` with the id of the approved change leads there too. That id can be lost while servers of two versions run during an update, or after going back to an older one. Ids of changes that went into an open pull request before the update to this version stay unknown (404). If an analysis finds that values in one are too low by now, by 10% or more or because a container ran short, Sartor closes it with a comment, so that nobody merges it, and asks for an approval of the higher values. That doesn't wait for the cooldown, and neither does asking again when the request ends for another reason. After the approval, it opens a pull request again. The values of the [fix of an alert](alerts.md#fixes) don't count for that while they raise what the workload has, only once a container that ran short has more by now. When Sartor closes a pull request with a fix, the alert says so and offers a fix again if one is still needed. If it can't close it, the description of the pull request, the status of the workload and `pullRequest.warning` say so, until the values are enough again.
- **If writing to Git fails** after the approval, Sartor tries it again with the same approval, less and less often, until `expiresAfter` is over.
- **A request ends** after 7 days without a decision, and an approval after `expiresAfter`, also while the cluster is away. If the values still make sense, the next analysis asks again.
- **After a rejection,** about the same values aren't proposed again until the cooldown is over.
- **After a restore** of the database from a backup, run [`server sessions end-all --restored`](sign-in.md#after-a-restore). Approvals from before that weren't used don't count then. That is so whenever all sessions are ended.
- **Without sign-in,** when it is turned off later, these changes wait with `signInRequired`.

> [!WARNING]
> **API keys don't tell who uses them.** `server keys create` can't know who runs it, so somebody could ask for a change with such a key and then approve it. The change then has `requesterUnknown: true`, also in the audit events. Look at that before you approve. Use [personal tokens](sign-in.md#personal-tokens) instead of keys with the role `operator` to avoid it.

There are more limits:

- **The trigger of the forecast** can't be approved yet, because a request for approval shows only requests, limits and scaling targets. On a workload that needs approvals, Sartor therefore doesn't add, change or take out the [trigger for KEDA](configuration.md#scaling-on-the-forecast) or its fallback, and says `NeedsApproval`. To use it there, change the file by hand, or leave the workload out of the policy. If you add such a policy to a workload that has the trigger already, the trigger stays. Then a fallback also stays after a downgrade of KEDA below 2.17, so take it out by hand before the downgrade. A pull request with the trigger that is already open when the policy starts stays open, and an approved change can go into it. The request for approval doesn't show that trigger, so look at the whole pull request before you merge it. When a file is for several clusters and the policy covers only some of them, Sartor can still change the trigger for a workload that the policy doesn't cover, so let the policy cover all of them.
- Only the server knows policies. A controller in a cluster opens pull requests without an approval, also when somebody applies a recommendation of such a cluster over MCP. Let [the server analyze](agent.md#recommendations) the clusters that need approvals.
- During an update from a version without approvals, servers with the old version don't ask for any. Add the policy when all are updated, and run `server sessions end-all` with the new version.
- A key that is there twice in the same mapping, anywhere in a file, stops all changes of that file that need an approval, also urgent ones, because nobody can tell which value counts. The status of the workload names the line. It works again once somebody has fixed the file. Without an approval policy, files aren't checked for that.
- When a manifest has no namespace but the one of the workload has, nobody can tell where it is. Then an approval needs the role for the whole cluster. The same goes for another Flux Kustomization without a `targetNamespace`, and for a patch whose `target` has a pattern as its namespace, or is for something else and has none. A file doesn't say either in which cluster something is, so Sartor takes that of the workload. In a file with Helm values, everything counts as the workload.
- Somebody who signs in with two identity providers is two people for Sartor, and can approve with one what they asked for with the other. Give the role `approver` only to groups of one provider.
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

- An agent with [`--apply-namespaces`](agent.md#changes-of-running-pods) for the namespace, in a cluster that [can change running pods](agent.md#what-the-cluster-has-to-support)
- [`--enable-git-writeback`](agent.md#pull-requests) of the server. Despite its name, this flag allows all changes, also those without Git. A Git provider that works isn't needed, and neither is `writeBack`
- [Sign-in](sign-in.md), and somebody with the role `approver` or `admin` for the namespace, unless the policy has `applyAutomatically`. Otherwise the server refuses the policy with `409` and `approvals_unavailable`

**Somebody has to approve each change,** also when no policy says so, unless you [turn that off](#without-an-approval). Without that, a policy with `agent` can't have `approval.required: false`. An approval counts for at most 24 hours. The rest is as described under [approvals](#approvals), with one more rule: when nobody knows who asked for a change, nobody can approve it, because it could be their own request. That is so when they asked over MCP with an API key, or used one to save or remove the override or a policy that applies or did so before. In the case of the override or a policy, the workload has `requesterUnknown` in `blockedBy`, and its message names all of them:

- **Save each of them again,** while you are signed in or with a [personal token](sign-in.md#personal-tokens). It can stay as it is. You then count as the one who changed it, so somebody else has to approve what comes of it. Look at it before you do that.
- **For a policy that doesn't apply to the workload any more,** because a key turned it off or changed its scope, this helps too, and so does removing it. When a key has removed something, save it once more. You can remove it again after that.
- **A pipeline that saves policies or overrides** needs a personal token. With an API key, each change of their content blocks the workloads again. Sending the same content with a key doesn't.
- **Or allow it** with the guardrail `"approval": {"required": true, "allowSelf": true}`.

After an update from a version without approvals, this is so for everything that was last saved with a key. Only changes without Git wait for it.

**After the approval,** the agent changes one running pod. If that has run with the values for 10 minutes and is ready, the others follow, and new pods start with the values. If the pod is replaced before that, the agent tries the next one. When no pod has done well after an hour, for example because the node has no room, the change fails, and new pods don't get the values. **What a running pod can never get isn't tried first,** such as less memory or values that need a restart: running pods keep what they have, and each new one gets less, one after the other or all at once in a rollout. `applied` of the change says how far it is and why some pods don't have them yet. The workload itself stays as it is. So Git and the cluster differ until somebody changes the file, and Argo CD or Flux don't show it.

| To | Do this |
|----|---------|
| **Undo a change** | `POST /changes/{change}/undo`, without an approval. New pods get the values of the workload again, and running ones too, as far as that works without a restart. While the changes are stopped, it waits until they go on |
| **Pause all changes** | `PUT /clusters/{cluster}/brake` with `{"level": "pause"}`, or with `?namespace=` for one namespace. No pod is changed until it ends |
| **Stop them** | The same with `{"level": "stop"}`. New pods also get the values of their workload. Running pods keep what they have |
| **Go on** | `DELETE /clusters/{cluster}/brake?id=` with the `id` of the pause or stop from `GET /clusters/{cluster}/applying`, only as `admin`. For a pause that the agent began by itself it is `id=agent`. If somebody has paused or stopped the changes again since, that stays, and the answer is `409` and `brake_differs` with the new one. If the agent had also paused them by itself, that ends too, and the answer has these namespaces in `agentPausesEnded` |
| **Move the values to Git** | `POST /changes/{change}/pull-request` opens a pull request with what new pods have now. It needs `writeBack`, and an approval if a policy requires one for pull requests |

`operator`, `approver` and `admin` can undo, pause and stop. If the agent is away, it is told when it is back. To stop without the server, [use `kubectl`](agent.md#changes-of-running-pods).

- **Sartor undoes a change by itself** when the workload gets worse after it, for example because of more throttling or restarts. Running pods then only get CPU and memory back, and never lose any. That goes on for as long as new pods get the values, also after later changes. When Sartor undoes a later change and new pods get values of the one before again, it watches that one for another 72 hours. That is also so when some pods were still waiting for them. It isn't when both changes have a part in what pods get then, because one gave more CPU and the other more memory: then only the agent watches them, for kills because of memory at any time and for restarts and pods that aren't ready for a while.
- **When the workload gets other values,** for example from Git, those win, and the change is `superseded`.
- **A pull request that is open** when the policy changes is finished first. The agent gets no change for that workload before it is merged or closed.
- **Only policies can turn it on.** An override can have `"applyWith": "pullRequest"`, to leave out one workload. The guardrail `"pullRequestOnly": true` keeps it off for everything in its scope, whatever other policies say.
- **An agent has limits of its own,** such as [how much one change can take away](agent.md#changes-of-running-pods). It tells the server when it connects, so a change goes only as far as they allow, and the next one can go on. If nothing is left of a change, or a `LimitRange` needs a value that the agent refuses, nobody is asked. An agent of a version that doesn't tell them can still refuse a change after the approval, and then the workload shows why.
- **An agent doesn't add a limit** to a container that has none. Where a change needs one, for example because of a `LimitRange`, nobody is asked, and the workload shows why.
- **While Sartor can't read whether a container of the workload was OOM-killed,** nobody is asked for anything new, as with [pull requests](configuration.md#open-pull-requests). A change that somebody has approved still goes to the agent, with exactly the approved values. Undoing works, and Sartor still undoes a change by itself after an OOM kill that it knows of.
- **An OOM kill that Sartor knows of counts at once,** even when it can't read the other signals, such as more kills or CPU throttling. **This is also how merged pull requests are judged:** when a container that the pull request changes had more OOM kills than in a period of the same length before, the change becomes `regressed` right away, and that is final. Sartor undoes only changes without Git by itself, and never reverts a pull request. Without such a kill, it waits until it can read everything. See [what happens after the merge](api-reference.md#verification-after-the-merge).
- **When the policy ends or changes,** pods keep the values of earlier changes. Undo them if you don't want that.

### Without an approval

With `applyAutomatically`, the agent applies what Sartor recommends without asking anybody. It is off by default, and only works together with `"applyWith": "agent"`:

```json
{
  "priority": 200,
  "scope": {"include": [{"clusters": ["example-cluster"], "namespaces": ["shop"]}]},
  "settings": {"applyWith": "agent", "applyAutomatically": true}
}
```

Everything that holds for other changes holds here too: the confidence that a recommendation needs, the checks for OOM kills and throttling, `maxChangePercent`, the cooldown, the limits of the agent, one pod first, and the undo when pods get worse. The change has an `approval` with `automatic: true`, and the audit log says that Sartor approved it and which policy allows that (`automaticBy`).

- **What a person asks for directly,** for example over MCP, still needs an approval.
- **If any policy has `approval.required`,** each change needs an approval. An override can turn `applyAutomatically` off for one workload, but never on.
- **Git follows.** As soon as the first pod has run with all of the values for 10 minutes and is ready, Sartor opens a pull request with them, so that the next change in Git doesn't bring back the old ones. For less memory, that is the first new pod. An agent of an earlier version doesn't tell when that is, so the pull request comes when all pods have had the values for 72 hours. If the workload has no pods then, it gets none. It needs `writeBack`. A sync before the merge changes nothing: the workload still has what Git says, and the pods keep the new values. If a policy requires an approval by then, the pull request waits for it, but not the pods that have the values. When the change is undone before the merge, Sartor closes the pull request, unless it has other values as well or somebody has changed the values in it, and ends a request for an approval. While the Git provider fails, it tries that again later. `applied.inGit` of the change says how far that is.
- **What running pods can't get goes to Git instead,** as a pull request and under the rules for those. That is so where the cluster or the agent can't change running pods, for a container with `resizePolicy: RestartContainer` or less memory where new pods don't get the values from Kubernetes, and when the pod would get another QoS class. It is also so for less CPU while the metrics don't tell whether the container is throttled, and for less memory while they don't tell whether it ran out of it. It is also so after a change that failed because pods couldn't get the values: only some of them, after one has shown that they are good, or all of them, because no resize was possible. Then the pull request doesn't wait for the cooldown.
- **Nothing fights another autoscaler.** When a VerticalPodAutoscaler sets the values of the pods, or a HorizontalPodAutoscaler scales on the use of the same resource in percent of its request, the agent leaves that alone, and the workload says why.
- **If no running pod can get the values,** the change fails after an hour with the reason `ResizeNotPossible`, and new pods don't get them, because none has shown that they are good. That is so when nodes have no room until the end (`Deferred`), can never give a pod the values (`Infeasible`) or fail to change it, and when Kubernetes refuses the change. Sartor then proposes the values in a pull request for a person to merge, unless a pod already ran with about the same values and that change failed or was undone. It says that no pod has tried them, and why. If somebody closes it, the next one comes after the cooldown at the earliest.
- **If a trial goes badly or is interrupted,** Git gets nothing. That is so when a pod ran with the values for however short a time and wasn't ready at the end, was undone, or was evicted or drained, when a node didn't answer, and when the change couldn't begin in time, for example because of a pause.
- **If the metrics or the cluster can't be read,** nothing is applied or written until they can. A failed read never counts as no problem.
- **After an undo,** Sartor applies nothing automatically to the workload for 7 days, or for the cooldown if that is longer. After another failure, if Git doesn't get the values, it waits for 24 hours, or for the cooldown if that is longer, and the agent tries again.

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
  It also holds up a [change without Git](#changes-without-git) that an agent has begun, but doesn't undo it. Running pods that have the new values keep them, new pods still get them, and no other pod is changed. To give all of them the values of the workload again, undo the change. Undoing works in spite of the annotation.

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

`PUT` replaces everything. To change a policy or an override, send the `ETag` you got with it as `If-Match`. Without it the answer is `428`, and with an old one `412`, so nobody overwrites what somebody else has just saved. `If-None-Match: *` only creates. Putting the same content again changes nothing. There is one exception: if it was last saved with an API key, and you are signed in or use a personal token, you count as the one who saved it from then on, and it has a new `ETag`.

Each change is in the [audit events](webhooks.md#audit-events), with who made it.
