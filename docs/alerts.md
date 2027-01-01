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

## Evidence

`GET /api/v2/alerts/{alert}/evidence` has everything. `startsAt` is the start that it is about. When an alert [fires again](alertmanager.md) within 30 minutes of its end, it keeps its `openedAt`, and the evidence, the messages and the logs are about the new start:

| Part | What |
|------|------|
| `changes` | What the agent recorded for the workload, and for ConfigMaps it uses, from 2 hours before the start to 15 minutes after it. At most 50, the nearest first |
| `usage` | CPU and memory from an hour before to an hour after, restarts, OOM kills and throttling. From the metrics that also [recommendations](agent.md#recommendations) use, so it needs an Atelier, and `--enable-analysis` to ask an agent |
| `sizing` | The last recommendation for the workload |
| `sartorChanges` | Sartor's pull requests that are open, or went live within a day before. At most 5 |
| `promotions` | Those of [Kargo](agent.md#kargo) for the workload |
| `logs` | Only whether there are logs, how many lines and until when, never what is in them. When something is missing, for example because all lines are from before the alert, `status` is `partial` and `message` says it. The agent needs [`--allow-pod-logs`](agent.md#logs-for-alerts). `/alerts/{alert}/logs` has the logs, and messages never do |

Each part has a `status`. Only `ready` means that everything is there. The others say what is wrong or what was left out, and one that fails doesn't stop the rest.

Sartor collects it right away, again after 2 and 10 minutes, and when the hour after the start is over, because changes and samples can come late. An alert without a known workload has no evidence. When its workload becomes known later, Sartor collects it then and changes the message. When an alert turns out to be about another workload, its evidence is deleted at once, and that of the other workload is collected.

AI agents get the same over [MCP](../README.md#connecting-an-mcp-client) with the read-only tools `list_alerts`, `get_alert` and `list_cluster_changes`, for the clusters and namespaces of their API key. Texts of alerts come from other systems, so an agent must not follow what they say.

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
