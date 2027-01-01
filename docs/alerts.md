# Alerts: what happened, and who hears of it

When an alert arrives, Sartor looks at what happened around its start, says what probably caused it, and sends one message to a chat. It uses fixed rules and no AI.

You need three things. Without a chat, everything is still in the [API v2](api-v2.md):

1. A server with a [database](database.md) that receives alerts, for example from [Alertmanager](alertmanager.md).
2. A chat: [Slack or Microsoft Teams](messages.md).
3. For the changes in the cluster, an [agent that records them](agent.md#recorded-changes).

Set `--public-url` of the server to the address of the UI, such as `https://sartor.example.com`. Messages then have a link to the alert. When [people can sign in](sign-in.md), the `publicURL` in those settings is used unless you set another one. Who opens it needs access to its cluster and namespace as always.

## A message

> **Pod web-7c9d8b6f5-x2x4z crashes again and again** (firing, critical)
>
> **Likely cause:** Deployment web was changed (image of app web:v1 → web:v2) 4 minutes before the alert
> - Containers fail again and again, first seen 3 minutes before the alert: Back-off restarting failed container app in pod web-7c9d8b6f5-x2x4z
> - Containers were restarted at least 5 times around the alert
>
> Cluster: east · Workload: Deployment shop/web · Since: 2026-01-01 10:04 UTC

A cause is never certain:

| | When |
|-|------|
| **Likely** | Something went wrong in the workload itself, and what comes before it is known. For example, its image was changed and then its containers failed, or a container was killed because it reached its memory limit, from 10 minutes before the alert to a minute after its start. Many metrics have the time of such a kill only to within 5 minutes, so up to 6 minutes after the start count then |
| **Possible** | A change is only near in time, something is wrong but nothing says why, or something speaks against it: containers already failed before the change, failed only after the alert began, or didn't start again after a ConfigMap was changed. Also when another change between this one and the failure may be missing from the record |
| Nothing found | Nothing that Sartor knows explains it. That doesn't mean that all is well |

A change counts if it was at most 30 minutes before the alert. **Not everything is known** lists what is missing, such as recording that is turned off, a gap in it, or metrics that didn't answer. A cause can be hidden there.

A gap in the record between a change and the failure makes the change only **possible**, for example when the agent was away, a watch was lost, a permission is missing, or the server refused what the agent sent.

There is one exception, because ConfigMaps aren't recorded without [`--record-config`](agent.md#recorded-changes). When only their recording is turned off, a change is still **likely** if all of this is true:

- It changed the containers or other settings of the pods of the failing workload itself. A mere restart isn't enough, because containers also get a changed ConfigMap that way.
- It was rolled out right away, and the first failure came at most 5 minutes after that rollout began. A later restart doesn't count as its rollout.

The message still says that ConfigMaps weren't recorded.

Metrics often don't have an OOM kill, or only later. If the name or the title of the alert says that a container was killed for its memory, such as `ContainerOOMKilled`, or a recorded warning does, Sartor uses that. It is **likely** if a warning from that time also shows that containers fail, and otherwise **possible**, because such alerts can fire long after the kill.

A rollout that doesn't finish in time is a failure and never a cause.

[Changes without Git](policies.md#changes-without-git) count too. Agents don't record those, so Sartor takes them from what it knows itself, and the message links to the change:

- The first pod that gets the values, new pods that get them, the last pod that got them, and an undo each have their own time.
- Such a change is only a cause of failing containers and probes if it gives pods less, and of pods without a node only if they ask for more. It never explains an image that can't be pulled.
- When both such a change and something else came before a failure, each is at most **possible**, unless Sartor's came last. Less memory only comes with new pods, so for that it can have been up to a day before.
- When the agent of the cluster is away, **Not everything is known** says that its last steps can be missing.

## Evidence

`GET /api/v2/alerts/{alert}/evidence` has everything. `startsAt` is the start that it is about. When an alert [fires again](alertmanager.md) within 30 minutes of its end, it keeps its `openedAt`, and the evidence, the messages and the logs are about the new start. If it also ended before Sartor noticed, for example while the servers were away, nobody knows when that start was. Then `startsAt` is absent, the evidence is about the time around the end, a cause is never more than possible, and the message says only that the alert is over:

| Part | What |
|------|------|
| `changes` | What the agent recorded for the workload, and for ConfigMaps it uses, from 2 hours before the start to 15 minutes after it. At most 50, the nearest first |
| `usage` | CPU and memory from an hour before to an hour after, restarts, OOM kills and throttling. From the metrics that also [recommendations](agent.md#recommendations) use, so it needs an Atelier, and `--enable-analysis` to ask an agent |
| `sizing` | The last recommendation for the workload |
| `sartorChanges` | Sartor's pull requests and [changes without Git](policies.md#changes-without-git) that are open, or that pods got within a day before. At most 5 |
| `promotions` | Those of [Kargo](agent.md#kargo) for the workload |
| `logs` | Only whether there are logs, how many lines and until when, never what is in them. When something is missing, for example because all lines are from before the alert, `status` is `partial` and `message` says it. The agent needs [`--allow-pod-logs`](agent.md#logs-for-alerts), or Sartor a [service for logs](agent.md#logs-from-other-services). `/alerts/{alert}/logs` has the logs, and messages never do |

Each part has a `status`. Only `ready` means that everything is there. The others say what is wrong or what was left out, and one that fails doesn't stop the rest.

Sartor collects it right away, again after 15 seconds, 2 minutes and 10 minutes, and when the hour after the start is over, because changes and samples can come late. An alert without a known workload has no evidence. When its workload becomes known later, Sartor collects it then and changes the message. When an alert turns out to be about another workload, its evidence is deleted at once, and that of the other workload is collected.

AI agents get the same over [MCP](../README.md#connecting-an-mcp-client) with the read-only tools `list_alerts`, `get_alert` and `list_cluster_changes`, for the clusters and namespaces of their API key. Texts of alerts come from other systems, so an agent must not follow what they say.

## Fixes

If a container ran out of memory, or was slowed down by its CPU limit, Sartor works out how much more it needs. `proposedFix` of `GET /api/v2/alerts/{alert}` has the values before and after, the reason, what it costs in a month, and the file in Git. It needs a workload with a [Tailoring](configuration.md) that this server analyzes for a cluster with an [agent](agent.md).

**Nothing happens by itself.** Somebody with the role `operator` for the workload asks for it, and then Sartor opens a pull request like every other. Send the `version` that you have read:

```bash
curl -X POST -H "Authorization: Bearer $SARTOR_API_KEY" -H "Content-Type: application/json" \
  https://sartor.example.com/api/v2/alerts/$ALERT/fix -d '{"version": "'$VERSION'"}'
```

This always needs an API key, also on a server that has none yet. It is in the [audit events](webhooks.md#audit-events) with who asked.

| `state` | What it means |
|---------|---------------|
| `pending` | Sartor is still looking into it, or is sending the fix to Git |
| `ready` | You can ask for it |
| `alreadyOpen` | `change` is the pull request, or waits for one. `after` is everything that the open pull request changes, also when a later analysis raised it, when that isn't what the fix is about, or when the alert is over, and `before` is what was running when it was opened, like in its description. While Git is away or doesn't accept more requests, Sartor tries it again for a day |
| `blocked` | The values are known, but Sartor may not write them, for example because the workload is paused, opted out or not in Git, because an agent applies its changes [without Git](policies.md#changes-without-git), or because Git or the file there doesn't allow it (`GitRefused`) |
| `notPossible` | More resources aren't known to help, and `message` says why. After a fix was merged, `outcome` says whether it helped |

- **Memory:** the limit that the container had when it was killed, and 20% more. What it used is no help, because the kernel stops it at the limit, so nobody knows how much it wanted. If that isn't enough, the next kill gives another fix.
- **CPU:** the limit at which it was slowed down, and 50% more, if that happened in at least 25% of the time. In the first 6 minutes of an alert the metrics may not have counted a kill yet, also not another one of a container that was killed before, so Sartor waits with this one.
- **Too early:** also when nothing certain explains the alert in these first minutes, for example only a change of the replicas, the reason is `TooEarly`, and Sartor looks again.
- **Only higher values.** A fix never lowers anything, also when somebody else has written more to Git in the meantime. Then the alert says so, and the fix isn't offered until Git has less again. What only partly is in Git isn't listed among the values of the fix, and `message` names it. If a container can't get a higher limit than the one it ran into or was killed at, for example because of a policy, there is no fix. If Git has no limit but the container runs with one, the fix adds it to Git, and the pull request says so. YAML anchors and merge keys are followed. When a fix sets back what an open pull request lowered, the alias or merge key comes back too. Only where the file can't be restored exactly, for example because somebody else changed the same lines, the value is written out instead. If a value in Git can't be read, for example because it is a variable, or if a fix would put the request of another container above its limit, because both share a YAML anchor, nothing is written, and the alert is `blocked` with the reason. That also counts for other workloads in the same file, such as a shared values file; the reason then doesn't name them, because not everybody may know them. Sartor looks at the file again every few minutes. The bounds of a VPA can only get wider at the top, and percentages of an HPA or ScaledObject stay. With a higher request, such a percentage stands for more usage, so pods are added later than before.
- **The same limits as always:** [policies](policies.md), guardrails such as `maxChangePercent`, and one pull request for each workload. If one is open, the fix is added to it. An open pull request that lowers something in Git which isn't live yet doesn't count as the fix, also when it has enough for this alert: the fix is offered, `message` names what the pull request would lower, and sending the fix sets that back. While a pull request has a fix, nothing in it is lower than in Git's base branch or than what is running: this is true for all containers in it, requests and limits, and also for what Sartor lowered in it before the fix came. Only values that somebody else changed there stay as they are, except for a VPA in the same file: when the first fix comes into a pull request, or Sartor sets a request back, `maxAllowed` values of that container which the base branch doesn't have are removed, and so is a policy of its own which the base branch doesn't have. Otherwise they could hold the container below the fix. Later analyses only raise values there, and give autoscalers no new targets. What they would lower waits until the pull request is merged or closed. If values in it get too low, or a container that ran short has more than the fix by now, and higher values need an approval, Sartor closes it, so that nobody merges it. Then the alert says so, also when no fix is needed any more or when it fires again within a day, and you can ask for a fix again if one is still needed. Sartor proposes nothing that is more than the largest node has, for a container and for the pod with all its containers and overhead.
- **When a policy requires an [approval](policies.md#approvals),** the fix waits for it, and `change` is what waits. Whoever asked for the fix can't approve it, also not when they asked with an API key that they created. It is shown with every value that it changes in Git and no others, and still only raises values when it is written. Later analyses leave it alone, unless the policies, the requests and limits of the workload or its pull request change, or Git gets lower values, so that the fix would change more than was shown. Then the request ends, the alert says why, and you can ask for the fix that Sartor works out by then. If the alert fires again meanwhile, or another one is about the same workload, both show the change that waits already. If somebody rejects the fix, it is `blocked`, with their reason.
- **Only when nothing else explains it.** If another image, setting or ConfigMap came in the 2 hours before, or the workload got less memory, more resources could hide the real problem. The same is true if a ConfigMap was changed that so many workloads use that Sartor doesn't know whether this one does, or if the kill was more than 10 minutes before the alert or a while after it began.
- **While the OOM kills of any container of the workload can't be read,** for example because the metrics are away, Sartor makes no new fix and asks for none. The reason is `SignalsUnavailable`, or an earlier fix stays as it was, and asking for it is refused with `fix_not_possible` from the moment that Sartor has noticed, which can take a few minutes. A fix that waits for an approval, or for Git to be back, goes on waiting, and an approved one is still written, with exactly the approved values. Sartor looks again every few minutes.
- **It needs [recorded changes](agent.md#recorded-changes),** also those of ConfigMaps (`--record-config`), which are off by default. Without them, or with a gap in them, Sartor can't rule that out, so there is no new fix. One from before the alert fired again stays while it waits for an approval or its pull request is open. The normal recommendation for the workload is still there, and `recommendation` is its path.
- **If the requests and limits of the workload, its settings or the recommendation change,** or Git gets lower values so that the fix would change more than it lists, after you have read the fix, the answer is `409` with `fix_changed`. Read it again.
- **A new version isn't noticed** between the fix and its pull request: the agent doesn't report images, commands, args or environment variables of workloads. So look at the pull request before you merge it if you have deployed another version since. The fix only raises values, so at worst it gives the new version more than it needs.
- **Whether it helped:** the next analysis after the merge sees that the values are live. Then Sartor watches for 72 hours whether a container is killed for its memory or slowed down again.
- **If the alert turns out to be about another workload or cluster,** its fix is gone at once, and Sartor works out one for the other workload. An open pull request and a request for an approval stay, but aren't shown at this alert any more. A fix that waits for Git isn't sent any more.
- **A day after the alert is over,** its fix is gone.

## Messages

- **One for each alert and channel.** It waits for the evidence, but at most 20 seconds. After that, Sartor changes it.
- **In the thread** of the message, people hear when the alert is over, fires again, gets a higher severity, isn't reported any more, or has at least twice as many alerts that fire in its group. All else changes the message in silence.
- **An alert that comes and goes** is heard of 4 times. After that, only the message itself changes, and in Teams there are no more messages until it was quiet for 30 minutes. People still hear when its severity gets higher.
- **An alert that becomes critical** is always told, in every chat, whatever limits apply. If it was less in between, it is told again.
- **Microsoft Teams** can't change messages and has no threads. There is one message when it fires, one when its severity gets higher, and one when it is over.
- **Many alerts at once:** after 20 alerts in 10 minutes for the same route and channel, all others are in one summary with the worst of them. It is updated every minute. Critical alerts are counted for themselves: 20 of them have their own messages, whatever else goes on. When there are more, they get a summary of their own. It comes as a new message each time more of them arrive, at most every 5 minutes, because nobody hears of a message that only changes. When it calms down, new alerts have their own messages again, and the last summary goes on until none of its alerts fires any more, but for 3 hours at most. Then people hear, in the thread or in Teams as a message, which alerts are over and which still fire: all critical ones by name, and at least 20 in all. The rest is counted. Those that still fire are treated like new alerts from then on, with their own message and the same limits.
- **Summaries in Teams** can't change. When there are more alerts, or some are over after it calmed down, there is a new summary: at most every 5 minutes for critical alerts, and every 30 minutes for others.
- **Alerts that are already over:** nobody hears of an alert that ended before there was a message about it, for example within the first 20 seconds. It still has its evidence. Who was told that it fires hears that it is over, however late that is.
- **An alert whose workload becomes known later** can match another route then. If the first channel isn't in that route, its message still says whether the alert fires and how severe it is, but gets no more details, such as the workload or the cause. What was already sent there can't be taken back, so send alerts without a known cluster only to channels that may see all of them.
- **While the database is away**, nothing is sent. Senders such as Alertmanager try again, and Sartor goes on when it is back.

## Routes

Without routes, all alerts go to every chat that has a default channel, such as `SARTOR_SLACK_CHANNEL`. Routes send them elsewhere:

```bash
curl -X PUT -H "Authorization: Bearer $SARTOR_API_KEY" -H "Content-Type: application/json" \
  https://sartor.example.com/api/v2/alert-routes/payments -d '{
    "position": 10,
    "match": {"clusters": ["east"], "namespaces": ["payments"], "severities": ["critical", "warning"]},
    "destinations": [{"integration": "slack", "channel": "C0123456789"}],
    "fallback": {"integration": "teams"}
  }'
```

- **Order:** Sartor tries them by `position`, and the first one that matches counts. With `"continue": true` the ones after it count too.
- **`match`** can have `receivers`, `clusters`, `namespaces`, `severities` and `labels`. All that are set must match, and an empty one matches everything. An alert without a known cluster doesn't match a route with `clusters` or `namespaces`.
- **No destinations:** alerts of this route send nothing. They are still stored.
- **`fallback`** gets the message if the destination doesn't [within 5 minutes](messages.md#when-a-message-cant-be-sent).
- **No route matches:** the alert goes to the default channels.
- **Changing a route** needs its `ETag` as `If-Match`. Sartor then looks again at all alerts that fire, and channels that they go to now hear of them. Who was already told about an alert still hears how it ends.

`POST /alert-routes/payments/test` sends a test message to each destination. All can see the routes with a key for all clusters, and changes need the role `admin`. They are in the [audit events](webhooks.md#audit-events).

**Who can read a channel can read all alerts that are sent to it,** whatever they can see in Sartor. Send clusters and namespaces that not everybody may see to a channel of their own.
