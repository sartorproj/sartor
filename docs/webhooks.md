# Audit events and webhooks

With a [database](database.md), the server records who used Sartor to change something, and what happened to its pull requests. Webhooks send these events to other systems, such as a chat or a SIEM.

Both are part of the [API v2](api-v2.md) and need an API key with the role `admin`, also as long as nothing else needs a key. Any key in the Secret has this role, and `server keys create --role admin` makes one in the database.

## Audit events

```bash
curl -H "Authorization: Bearer $SARTOR_API_KEY" "http://localhost:8080/api/v2/audit-events?action=change.*&cluster=local"
```

```json
{
  "id": "evt_5snstxha4sup4mknp4ivrpkbls",
  "time": "2026-01-02T03:04:05Z",
  "actor": {"kind": "system", "name": "sartor", "origin": "controller"},
  "action": "change.opened",
  "object": {"type": "change", "id": "3f1c9a7e5b2d48609ac1e4f7d2b86035", "cluster": "local", "namespace": "shop", "group": "apps", "kind": "Deployment", "name": "web"},
  "result": "succeeded",
  "details": {
    "provider": "github",
    "number": 42,
    "url": "https://github.com/example/infra/pull/42",
    "tailoring": {"cluster": "local", "namespace": "shop", "name": "web"},
    "before": [{"name": "web", "requests": {"cpu": "500m", "memory": "512Mi"}}],
    "written": [{"name": "web", "requests": {"cpu": "120m", "memory": "256Mi"}}]
  }
}
```

The list has these filters, which can be combined:

| Parameter | Only events |
|-----------|-------------|
| `from`, `to` | In this time, such as `2026-01-02T00:00:00Z`. `to` itself isn't in it |
| `action` | With this action, or a group such as `change.*` |
| `actor`, `object` | With exactly this name or id |
| `objectType`, `result`, `cluster`, `namespace` | With one of these. Can be repeated |
| `operationId` | Of this operation, to find the result of one that was `started` |

`/audit-events:export` takes the same ones and downloads everything that matches, with `format=jsonl` (default) or `format=csv`:

```bash
curl -fOJ -H "Authorization: Bearer $SARTOR_API_KEY" "http://localhost:8080/api/v2/audit-events:export?format=csv&from=2026-01-01T00:00:00Z"
```

The last line of `jsonl` is `{"complete": true, "events": 123}`, and the last row of `csv` starts with `complete,123`. Without it, the download was cut off. In `csv`, a `'` stands before a field that a spreadsheet would take for a formula. A download can take 10 minutes, and each server does two at once.

| Action | What happened |
|--------|---------------|
| `api_key.create`, `api_key.revoke` | `server keys` created or revoked an API key |
| `access_rule.create`, `access_rule.update`, `access_rule.delete` | [Access rules](database.md#access-rules) were changed |
| `session.create`, `session.end`, `session.refused` | Somebody [signed in](sign-in.md) or out, or was refused. Refused attempts are counted for each address |
| `session.recover`, `session.end_all` | Somebody used the recovery key, or all sessions and personal tokens were ended |
| `personal_token.create`, `personal_token.revoke`, `user.end_sessions` | A personal token was made or revoked, or an admin ended the sessions of a person |
| `user.create`, `user.update`, `user.disable`, `user.enable`, `user.delete`, `group.create`, `group.update`, `group.delete` | An identity provider sent this [over SCIM](sign-in.md#people-and-groups-over-scim) |
| `scim.remove_members` | The database was [restored](sign-in.md#after-a-restore), so nobody is in a group that this identity provider sent, until it sends the members again. `details.members` counts them |
| `access.refused` | Somebody with an API key tried to change something without the right to. `object.name` is the operation. The same again is recorded once a minute, and `details.attempts` counts what was left out |
| `audit_log.export`, `audit_log.prune` | Events were downloaded, or deleted because of their age |
| `settings.update` | The server was started with other options than the last time |
| `cluster.create`, `cluster.update`, `cluster.revoke`, `cluster.remove`, `cluster_token.create` | `server clusters` did this |
| `cluster.register` | An agent registered its cluster. With the result `failed`, it was refused, and `reason` says why: the bootstrap token was used already, or the cluster or the name is taken. Agents try again by themselves, so the same refusal is recorded again only after an hour without one |
| `recommendation.apply` | A recommendation was written to Git over MCP |
| `integration.test` | Somebody checked whether an integration works. The result `failed` means that it doesn't |
| `alert_route.create`, `alert_route.update`, `alert_route.delete` | Somebody changed where [messages about alerts](alerts.md#routes) go. `details` has the route before and after |
| `webhook.create`, `webhook.update`, `webhook.delete`, `webhook.test` | |
| `policy.create`, `policy.update`, `policy.delete` | `details` has the policy, and `changed` names what is different |
| `override.create`, `override.update`, `override.delete` | The same for the override of a workload |
| `alert.logs_read` | Somebody read the [logs of an alert](agent.md#logs-for-alerts), or lines of them were [sent on](alert-enrichment.md). `details` has the containers and how many lines, never the text |
| `fix.propose` | Somebody asked for the [fix of an alert](alerts.md#fixes). `details` has the alert, the values before and after, and the change |
| `approval.requested` | A change waits for an [approval](policies.md#approvals). `details` has every value that would change in Git (`fileChanges`), who asked for it, and in `ruleChanges` who changed the policies and the override that can be the cause. `requesterUnknown` is true when one of them used a key whose person nobody knows. `operationId` is the id of the change. For a webhook with `clusters`, values of [other workloads in the same file](policies.md#approvals) are left out, and `hiddenFileChanges` is true |
| `approval.approve`, `approval.reject` | Somebody decided about it |
| `approval.ended` | A request or an approval ended without being used, for example because it expired. `details.message` says why |
| `change.opening` | With `--enable-git-writeback`, the server is about to open a pull or merge request. `operationId` is the id of the change, as in the `change.opened` that follows. When the values go into a pull request that is open already, no `change.opened` follows, and `/changes/{change}` with that id answers with the change of that pull request, [with few exceptions](policies.md#approvals) |
| `change.opened`, `change.reopened`, `change.merged`, `change.closed` | This happened to a pull or merge request of Sartor |
| `change.verified`, `change.regressed`, `change.inconclusive` | This was seen after it was merged, or applied by an agent |
| `change.applying` | The agent of a cluster is about to be asked for a [change without Git](policies.md#changes-without-git). `details.approvedBy` says who approved it. The result is `started`, and webhooks don't get it |
| `change.accepted`, `change.applied`, `change.rolled_out` | The agent has the change, new pods get its values, and all pods have them |
| `change.failed`, `change.superseded` | The agent refused it or doesn't go on, or the workload got other values |
| `change.undo`, `change.undone` | Somebody asked to undo a change, or Sartor did because the workload got worse, and it is done |
| `changes.pause`, `changes.stop`, `changes.resume` | All changes of the agent in a cluster or a namespace were paused, stopped, or go on. Also when the agent paused them by itself after it had to undo several, and when somebody did it in the cluster. `details.inCluster` is true then |
| `drain.settings` | An admin changed whether and how nodes of a cluster are [emptied](consolidation.md#emptying-nodes). `details` has the settings, and `was` the mode before |
| `drain.request` | Somebody asked for the plan of a node |
| `drain.starting` | The agent is about to be asked to empty a node. `details.approvedBy` says who approved it, and `digest` which plan. The result is `started`, and webhooks don't get it |
| `drain.started`, `drain.ended` | The agent has begun, and it is over. `details` has the `result`, the `reason` and how many pods were `evicted` |
| `drain.stop` | Somebody stopped it or withdrew the plan, or Sartor did because changes are paused |
| `alert.fired`, `alert.resolved` | An [alert](alertmanager.md) began or ended, or began again. The actor is Sartor, and `id` of the object is that of the alert. `details` has the `receiver`, `title`, `severity`, `state` and `generation`. When it wasn't resolved but only isn't reported any more, `state` is `lost`. There is a second `alert.fired` with the same `id` and `generation` when the [cluster becomes known](alertmanager.md#what-one-alert-is) later or changes, and an `alert.resolved` with `lost` for a cluster that the alert turns out not to be from |

- **`result`** is `succeeded` or `failed`, with a `reason`. Before Sartor writes to Git over MCP or for an alert, there is also an event with `started` and the same `operationId`. When no other one follows, the server stopped in between: look at the repository. After `change.opening`, the change itself also tells why there is no pull request yet: `/changes/{change}` with the `id` of the object.
- **`changes`** has the `field` and its value `from` and `to`, for updates of policies, overrides, access rules, webhooks and settings. The URL and the secret of a webhook are named without values.
- **`address`** is what connected to the server. Behind proxies that add to `X-Forwarded-For`, set `--trusted-proxies` to their number, and it is the client's. **`requestId`** is also in the header `X-Request-Id` of the answer. `actor.client` is the MCP client or its user agent.
- **`change.*`** events are found by looking at the Tailorings, so they can appear some minutes after their `time`. The actor is always Sartor, not who merged the pull request. Those opened before the server had audit events get no `change.opened`. `details.tailoring` has the `cluster`, `namespace` and `name` of the Tailoring, which can be in another cluster than the workload. It is absent when the workload has none.
- **Who** did it is known as well as the API key tells. All keys in the Secret look the same, so create one in the database for each person or system. The commands `server keys` and `server clusters` can't tell who runs it.
- **Not recorded** are requests that only read, except for logs, requests without a valid API key, bootstrap tokens that are unknown, expired or revoked, and what is done with `kubectl` or in Git without Sartor, except for a stop or the end of a pause of the agent.
- **Secrets** are never in an event. Tokens and passwords in error messages are replaced.
- **A key for some clusters** sees only the events in them.
- **Nothing can change or delete single events** over the API.
- **Personal data:** events have names of people as far as API keys do, and IP addresses. They are deleted after the time in `--audit-retention`.

| Flag of the server | Default | Description |
|------|---------|-------------|
| `--audit-retention` | `400d` | How long events are kept, in days or hours, at least `1d`. `0` keeps them forever |
| `--audit-log-stdout` | `false` | Also print each event as one line of JSON to the standard output, for example to collect it where Sartor can't delete it. An event is printed at least once and within seconds, also those from before a restart. Set it for all replicas Consider it together with [sign-in](sign-in.md) |
| `--trusted-proxies` | `0` | How many proxies in front of the server add to `X-Forwarded-For` |

## Webhooks

### Setup

The server encrypts the URL and the secret of each webhook in the database, and needs a key for that. The Helm chart has already created one, in the Secret `sartor-encryption-key` for a release named `sartor`. Without the chart, create it yourself, and give all replicas the same one:

```bash
kubectl create secret generic sartor-encryption-key -n sartor-system --from-literal=key="$(openssl rand -base64 32)"
```

```yaml
env:
  - name: SARTOR_ENCRYPTION_KEY
    valueFrom:
      secretKeyRef:
        name: sartor-encryption-key
        key: key
```

Keep a copy of the key, but not next to the backups of the database. If it is lost, set another one and send the URL and the secret of each webhook again.

Then create a webhook. You choose its secret:

```bash
SECRET="whsec_$(openssl rand -base64 32)"
curl -X PUT -H "Authorization: Bearer $SARTOR_API_KEY" http://localhost:8080/api/v2/webhooks/chat --data @- <<EOF
{"url": "https://hooks.example.com/sartor", "secret": "$SECRET", "actions": ["change.*", "recommendation.apply"]}
EOF
curl -X POST -H "Authorization: Bearer $SARTOR_API_KEY" http://localhost:8080/api/v2/webhooks/chat/test
curl -H "Authorization: Bearer $SARTOR_API_KEY" http://localhost:8080/api/v2/webhooks/chat/deliveries
```

| Field | Default | Description |
|-------|---------|-------------|
| `url` | | Required for a new webhook. Later answers show only the part up to the host, since the rest can be secret |
| `secret` | | Required for a new webhook. `whsec_` and 24 to 64 random bytes in base64. It is never shown |
| `actions` | all but `alert.*` | The only actions to send, or groups such as `change.*`. There can be very many events about alerts, so they are only sent when they are named, or `alert.*` is |
| `clusters` | all | The only clusters whose events to send. Events that aren't in a cluster, such as those about API keys, are then not sent |
| `enabled` | `true` | Disabling a webhook also gives up on what still waits |

`PUT` replaces all fields. When `url` and `secret` are left out, they stay as they are. To not overwrite the change of somebody else, send the `ETag` of the last answer as `If-Match`. There can be 100 webhooks.

An API key for some clusters can only manage webhooks for these clusters.

### What the receiver gets

A `POST` with the event as in the API in `data`:

```json
{"type": "change.merged", "timestamp": "2026-01-02T03:04:05Z", "data": {"id": "evt_…", "action": "change.merged", "…": "…"}}
```

It is signed as in [Standard Webhooks](https://www.standardwebhooks.com), which has libraries for many languages:

| Header | |
|--------|---|
| `webhook-id` | The id of the event |
| `webhook-timestamp` | When this attempt was sent, in seconds since 1970 |
| `webhook-signature` | `v1,` and the HMAC-SHA256 of `{webhook-id}.{webhook-timestamp}.{body}` in base64. Its key is what follows `whsec_`, decoded from base64 |

Check the signature with the body as it was received, and refuse a `webhook-timestamp` that is more than five minutes away.

**Duplicates.** Every event is sent at least once. It can arrive twice, for example when a server stops before it has saved that the event was received. The `webhook-id` is then the same, so remember those you have handled. The order isn't guaranteed. Events with the result `started` aren't sent, because the result follows. `address` is left out.

**Retries.** Answer with a status from 200 to 299 within 10 seconds, and do the work afterwards. The answer itself isn't read. Otherwise Sartor tries it again after 10 seconds, 1, 5 and 15 minutes, 1, 2 and 4 hours, and twice after 8 hours, and then gives up. While one receiver is slow or away, the others still get their events. `/deliveries` shows for 14 days what became of each one.

**A new secret** counts from the next attempt. If the receiver can't take both for a moment, disable the webhook, change both sides and enable it again; what happens in between is only in the audit events.

### Where webhooks can be sent to

Whoever can create webhooks could otherwise reach what only the server can reach. So Sartor only sends to addresses on the public internet, and only with `https://`. It checks the address of each connection, so it doesn't matter what a name led to before. Redirects are not followed.

| Flag of the server | Description |
|------|-------------|
| `--webhook-allowed-networks` | Networks that can be reached although they are private, such as `10.1.2.0/24` or `10.1.2.7`. Comma-separated. Also with `http://` |
| `--webhook-denied-networks` | Networks that are always refused, such as public addresses of your own systems |

Both also apply to the integrations that are set up in the server, but not to the source of the metrics.

Metadata services of clouds, link-local addresses and the API server of Kubernetes are always refused. Webhooks don't use the proxy in `HTTPS_PROXY`.
