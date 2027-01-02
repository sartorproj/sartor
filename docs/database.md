# Database

Without a database, Sartor keeps everything in the status of the Tailorings. That is the default and needs nothing else. With a PostgreSQL database, the server (`cmd/server`) also has:

- **A longer history.** The status of a Tailoring has room for a limited number of recommendations and pull requests. The database keeps both for 400 days, also after the Tailoring was deleted.
- **[API keys](#api-keys) with a role, an expiry date and, if wanted, only some clusters.**
- **[Audit events](webhooks.md#audit-events):** who used Sartor to change something, and what happened to its pull requests.
- **[Webhooks](webhooks.md)** that send these events to other systems.
- **[Agents](agent.md)** that connect more clusters, if you turn them on.

The [API v2](api-v2.md) shows all of this. MCP and the controller work as without a database, with one exception: `apply_recommendations` writes nothing while the database is away, because nobody could tell later who did it.

## Setup

Any PostgreSQL from version 15 works. Give Sartor a database of its own, and a user that owns it, because the server creates its tables itself:

```sql
CREATE USER sartor PASSWORD '...';
CREATE DATABASE sartor OWNER sartor;
```

Set the address in the environment variable `SARTOR_DATABASE_URL` of the server, from a Secret:

```yaml
env:
  - name: SARTOR_DATABASE_URL
    valueFrom:
      secretKeyRef:
        name: sartor-database
        key: url # postgres://sartor:...@postgres.example.com:5432/sartor?sslmode=verify-full
```

There is no flag for it, since the arguments of a process are visible to others. The server never logs the password.

- **Encryption:** `sslmode=verify-full` checks the certificate of the database. Without `sslmode`, a connection may be unencrypted.
- **Connection poolers:** use a direct connection or a pooler in session mode. PgBouncer in transaction mode doesn't work, because the servers use a lock of the session while they change the tables.
- **`--cluster-name`** (default `local`) is the name of the cluster the server runs in. Set it before the database is used for the first time: the history is saved under this name. When your metrics have a [cluster label](configuration.md#prometheusconfig), use its value for this cluster.

## Generated Secrets

For a new installation in a cluster, a command can create the password of the database and [`SARTOR_ENCRYPTION_KEY`](webhooks.md#setup) before anything else is installed:

```bash
server secrets create --database-password sartor-system/sartor-postgresql --encryption-key sartor-system/sartor-encryption-key \
  --database-volume sartor-system/sartor-postgresql --agent-ca sartor-system/sartor-agent-ca --server sartor-system/sartor-server
```

- The Secrets get the fields `password` and `key`. One that exists is never changed, so the command can be repeated.
- **A lost Secret is an error.** `--database-volume` (a PersistentVolumeClaim), `--agent-ca` (a Secret) and `--server` (a Deployment) name what an earlier installation leaves behind. If a Secret is missing although one of them exists, the command creates nothing and fails: create the Secret again with the old value. A volume counts for both Secrets, the other two only for the encryption key. Without these options, the command can't notice it.
- It needs `get` on everything it is given, and `create` for Secrets.

## Operation

**Start.** The server creates and updates the tables when it starts. Several replicas can start at once; one of them does it. Until the database could be reached, `/readyz` answers `503`, so no requests arrive, and the server keeps trying.

**Saving.** One replica at a time copies the Tailorings to the database, every 5 minutes. What is in the status is always shown, also when it wasn't copied yet. Entries older than 400 days are deleted once a day.

**When the database is away** after the start, the server stays ready, and connects again by itself:

| | Meanwhile |
|---|---|
| Keys from the Secret | Work |
| Other keys, and requests without one if there is none in the Secret | `503`, since the server can't tell whether a key is valid or needed |
| `apply_recommendations` over MCP | Writes nothing, and says so |
| [Approvals](policies.md#approvals) | Nobody can approve, and nothing that waits is written |
| [Changes without Git](policies.md#changes-without-git) | Agents finish what they have, and new pods keep getting the values. Nobody can undo or stop them with the API, but `kubectl` works |
| Syncs and refreshes of Argo CD applications | Work. The answer can take 2 seconds longer. The events wait in memory for the database, and are in the server's log |
| Webhooks | What waits is sent when the database is back |
| History, changes, single clusters, audit events and webhooks in the API v2 | `503`. The other answers of the API v2 work, but only with a key from the Secret |
| [Agents](agent.md) | Stay connected, and send again what wasn't stored |
| The controller, its analyses and pull requests | Aren't affected |
| [Analyses on the server](agent.md#recommendations) | Wait until it is back. The last results can still be read |

**When the database is replaced** by an empty one or by an older backup, the server creates the missing tables with the next request. API keys, clusters and history of the old one are gone.

**Updates.** Update as usual. A migration only adds to the tables what the previous version can ignore, so replicas of both versions work during a rollout. A server that is too old for the tables stops with an error.

**Forecasts of the load.** Where the [forecast](configuration.md#forecasting-the-load) is on, each workload needs about 3 KB for the last one, and about 50 KB for the daily checks after 90 days. Older checks are deleted.

**Backup.** Back it up like any other database, and keep [`SARTOR_ENCRYPTION_KEY`](webhooks.md#setup) somewhere else. After a restore, check the API keys and access rules: a key that was revoked after the backup is valid again. Recommendations and pull requests that are still in the status of a Tailoring are copied again.

For clusters with an [agent](agent.md), Sartor notices by itself that the database is older than what it did last. Such a cluster has the problem `databaseRestored`. Sartor then compares each of its Tailorings with Git, and writes nothing for one before that. Pull requests that were opened, merged or closed after the backup, also with `sartor-ignore`, are found that way. For each branch, Sartor finds only the last pull request. If several were opened after the backup, the earlier ones are missing in `/changes`. Those it finds get a new id, and which values they changed isn't known. The problem goes away by itself when everything is compared, which needs `--enable-analysis` and access to Git. If Git can't be read, Sartor tries again, at the latest after 10 minutes, and the problem stays. The log of the server then names the Tailoring (`Job failed` with `track-pull-request`). Tailorings that are paused don't count. Policies, overrides and revoked certificates are those of the backup.

It can't notice this if the agent was reinstalled without its Secret `sartor-agent-identity`, or is older than the server. An agent that registered after the backup needs a new token.

With [sign-in](sign-in.md#after-a-restore), run `server sessions end-all --restored` after a restore, also if the server has noticed it by itself.

**Going back.** Remove `SARTOR_DATABASE_URL`. The keys in the database stop working then. If there are no keys in the Secret either, the API is open again.

## API keys

Keys in the Secret ([Conventions](api-reference.md#conventions)) keep working next to those in the database. They have the role `admin` and don't expire.

| Role | Can |
|------|-----|
| `viewer` | Read everything except [logs for alerts](agent.md#logs-for-alerts) |
| `operator` | Also read [logs for alerts](agent.md#logs-for-alerts), and start what changes something: [overrides](policies.md#overrides), `apply_recommendations` over MCP, if it is [enabled](../README.md#connecting-an-mcp-client), syncs and refreshes of Argo CD applications, undo, pause or stop [changes without Git](policies.md#changes-without-git), ask for the plan of a [node to empty](consolidation.md#emptying-nodes) and stop it, and open pull requests for blockers |
| `admin` | Also change [policies](policies.md), read the [audit events](webhooks.md#audit-events), manage [webhooks](webhooks.md), clusters and [access rules](#access-rules) |

The command `server keys` manages them. Run it where the database can be reached, for example in the pod of the server (the names depend on your installation):

```bash
kubectl exec -n sartor-system deploy/sartor-server -- /server keys create --name dashboard --role viewer --expires-in 90d
kubectl exec -n sartor-system deploy/sartor-server -- /server keys list
kubectl exec -n sartor-system deploy/sartor-server -- /server keys revoke abcdefghijkl
```

`create` writes the key to the standard output, and everything else to the standard error. The key can't be shown again: the database has only its SHA-256 hash.

| Option of `create` | Default | Description |
|--------------------|---------|-------------|
| `--name` | | What the key is for. Required |
| `--role` | `viewer` | See above |
| `--expires-in` | `90d` | Days (`30d`) or a duration (`12h`), at most 366 days |
| `--cluster` | all | A cluster the key can be used for. Can be repeated. `*` stands for any characters: `--cluster 'prod-*'` |
| `--namespace` | all | The same for a namespace in each of these clusters. Not with the role `admin` |

- **For the UI,** see [below](#the-key-of-the-ui). `setup` also makes and renews its key.
- **The first key turns authentication on,** and so do [agents](agent.md). From then on every request needs a key, also when all keys have expired or were revoked. Without a key in the Secret, give the UI one before you create others.
- **A revoked or expired key** is refused at once by all replicas.
- **The last admin key** isn't revoked unless you add `--allow-no-admin`, because nobody could manage access over the API then. If it has leaked, create another one first, or use the flag: `server keys create` works without a key. This counts keys in the database with the role `admin` for all clusters, not those in the Secret, which the command doesn't know.
- **A key for some clusters or namespaces** works with the API v2 and, if the server runs with `--enable-analysis`, with MCP. They leave out everything else, also in totals, and `coverage` says that a total isn't for everything. A namespace it isn't for looks like one that doesn't exist. Costs, which OpenCost knows by other names, answer `403`. For a key for some namespaces, so does [what keeps nodes from being removed](consolidation.md).
- **Not in URLs.** The query parameter `api_key` only takes keys from the Secret, and only in MCP.
- **A proxy that adds a key to requests** can limit it with the header `X-Sartor-Max-Role: viewer`. The header can only take rights away. Make the proxy overwrite one that the client sent.

### The key of the UI

`server keys setup` keeps a key with the role `viewer` in a Secret, as `api-key`. Run it once for a new installation, and then regularly, for example once a day:

```bash
server keys setup --secret sartor-system/sartor-ui-api-key
```

It waits for the database, and then:

- **It creates a key** if the Secret has none that works, or replaces one that expires within `--renew-before` (default `30d`). `--expires-in` (`90d`) and `--name` (`ui`) are those of `create`.
- **It revokes the old key** when somebody has used the new one and nobody has used the old one for an hour. Until then both work.
- **It keeps a key that isn't its own:** one with another role or for only some clusters or namespaces, or something that isn't a key from the database. It fails then.

The UI has to read the Secret again after a change, for example with a restart. If it never does, it can't reach the API when the old key expires.

The command can be repeated, also at the same time. It never prints the key. Creating and revoking keys is in the [audit log](webhooks.md#audit-events). It needs the environment of the server for the database, and `get` and `update` for this one Secret, or also `create` if the Secret doesn't exist. To replace a key that has leaked, revoke it and run the command again. [Access rules](#access-rules) for the old key don't count for the new one.

**When the UI needs no key any more,** stop repeating the command and delete the Secret. Then revoke the keys that it made, which needs no access to the Secret:

```bash
server keys setup --revoke
```

Keys that you made yourself with `server keys create` stay, also those with the same name. In the audit log, the actor of this command is `server keys setup`.

Like every key, the first one turns authentication on: other clients then need a key too.

### Access rules

An access rule gives an API key in the database another role, without a new key. It counts from the next request on. Rules need a key with the role `admin` for all clusters:

```bash
curl -H "Authorization: Bearer $SARTOR_API_KEY" http://localhost:8080/api/v2/api-keys
curl -X PUT -H "Authorization: Bearer $SARTOR_API_KEY" http://localhost:8080/api/v2/access-rules/shop-operators --data @- <<EOF
{"role": "operator", "subject": {"type": "apiKey", "id": "abcdefghijkl"}, "clusters": ["prod-*"], "namespaces": ["shop"]}
EOF
```

- **Rules only add.** The key keeps the role it was created with, and several rules for it add up. To take rights away, delete the rule or revoke the key.
- **`/api-keys`** has the ids of the keys, never the keys. Those in the Secret have no id and aren't in it.
- **Changing a rule** needs its `ETag` as `If-Match`, so that nobody overwrites the change of somebody else.
- **Not the last admin:** a change after which nobody would be `admin` for all clusters is refused with `409` and `last_admin`.
- **The role `approver`** can be given, and can also read [logs for alerts](agent.md#logs-for-alerts), but an API key can never approve anything.
- **People and groups** can have rules too when people can [sign in](sign-in.md).
- `/server-info` tells who the caller is (`caller.subject`) and what it may do where (`caller.grants`).
