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
  "actor": {"kind": "apiKey", "id": "abcdefghijkl", "name": "dashboard", "credentialId": "abcdefghijkl", "origin": "api"},
  "action": "argocd.sync",
  "object": {"type": "argocdApplication", "cluster": "local", "namespace": "argocd", "name": "shop"},
  "result": "succeeded",
  "details": {"dryRun": false, "prune": false, "revision": ""}
}
```

| Action | What happened |
|--------|---------------|
| `api_key.create`, `api_key.revoke` | `server keys` created or revoked an API key |
| `cluster.create`, `cluster.update`, `cluster.revoke`, `cluster.remove`, `cluster_token.create` | `server clusters` did this |
| `cluster.register` | An agent registered its cluster. With the result `failed`, it was refused, and `reason` says why: the bootstrap token was used already, or the cluster or the name is taken. Agents try again by themselves, so the same refusal is recorded again only after an hour without one |
| `argocd.sync`, `argocd.refresh` | Argo CD was asked to do this over the API |
| `recommendation.apply` | A recommendation was written to Git over MCP |
| `webhook.create`, `webhook.update`, `webhook.delete`, `webhook.test` | |
| `policy.create`, `policy.update`, `policy.delete` | `details` has the policy, and `changed` names what is different |
| `override.create`, `override.update`, `override.delete` | The same for the override of a workload |
| `change.opened`, `change.reopened`, `change.merged`, `change.closed` | This happened to a pull or merge request of Sartor |
| `change.verified`, `change.regressed`, `change.inconclusive` | This was seen after it was merged |
| `alert.fired`, `alert.resolved` | An [alert](alertmanager.md) began or ended, or began again. The actor is Sartor, and `details` has the id, the title and the severity. When it wasn't resolved but only isn't reported any more, `state` is `lost` |

These are reserved, and nothing records them yet: `integration.test`, `alert_route.create`, `alert_route.update`, `alert_route.delete`, `fix.propose` and `alert.logs_read`.

- **`result`** is `succeeded` or `failed`, with a `reason`. Before Sartor writes to Git over MCP, there is also an event with `started` and the same `operationId`. When no other one follows, the server stopped in between: look at the repository.
- **`change.*`** events are found by looking at the Tailorings, so they can appear some minutes after their `time`. The actor is always Sartor, not who merged the pull request. Those opened before the server had audit events get no `change.opened`. `details.tailoring` has the `cluster`, `namespace` and `name` of the Tailoring, which can be in another cluster than the workload. It is absent when the workload has none.
- **Who** did it is known as well as the API key tells. All keys in the Secret look the same, so create one in the database for each person or system. The commands `server keys` and `server clusters` can't tell who runs it.
- **Not recorded** are requests that only read, requests to the API that were refused, bootstrap tokens that are unknown, expired or revoked, and what is done with `kubectl` or in Git without Sartor.
- **Secrets** are never in an event. Tokens and passwords in error messages are replaced.
- **A key for some clusters** sees only the events in them.
- Events are kept until you delete them from the table `audit_events`.

## Webhooks

### Setup

The server encrypts the URL and the secret of each webhook in the database. Create a key for that, and give all replicas the same one:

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

**Duplicates.** Every event is sent at least once. It can arrive twice, for example when a server stops before it has saved that the event was received. The `webhook-id` is then the same, so remember those you have handled. The order isn't guaranteed. Events with the result `started` aren't sent, because the result follows.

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
