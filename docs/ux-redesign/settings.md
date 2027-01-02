# Settings in the UI

Back to the [overview](README.md).

Today every connection, sign-in and SCIM is set in the deployment. This design adds forms for them. The deployment goes on working as it does, and both can be used together.

Mockups: `30` to `49`.

## The rules

1. **The deployment wins.** What it sets is shown, locked, and says where it comes from.
2. **A connection comes from one place as a whole.** A password from the deployment is never used with an address from the UI.
3. **Secrets go in and never come out.** Not in a page, an answer of the API, an error or the audit log.
4. **Test, then save.** A connection is saved and turned on in one step, after a test that worked.
5. **A changed address needs its secret again.**
6. **Only an admin of all clusters** sees addresses and changes anything.

## First admin

1. The chart creates a **setup code**: 32 random bytes in a Secret, in the same way as the encryption key. Without the chart, `server secrets create` learns to make it. It is never in a log or in the output of Helm.
2. Somebody opens the UI and enters it (`30-setup-code`). They are admin for one hour.
3. Until sign-in is on, every page and every request needs the setup code or an API key. So nobody else gets in by being first.

This is the [recovery key](../sign-in.md#when-nobody-can-sign-in-as-admin) of today, created from the start. It keeps its rules: five wrong tries a minute, for all servers together, and each use is in the audit log. Home also says when it was used last. Today's documentation says to remove the key afterwards. [Decision 3](README.md#open-decisions) is whether to keep it.

- It needs HTTPS, or `localhost` through `kubectl port-forward`.
- Removing it from the Secret ends its sessions and turns it off.
- **Existing installations** get no code by themselves, and stay as open or closed as they are.

## Connecting something

`33-integrations` `35-connect-test-ok` `36-connect-test-refused`

1. Settings, *Integrations*: each one works, needs somebody, or isn't connected.
2. *Connect* opens a form. Its fields come from the descriptor that each integration already has: name, help, required, secret, default.
3. *Test connection* asks the service with the values in the form. Nothing is saved.
4. *Save and turn on* works after a test of exactly these values. Any edit asks for a new test.

Senders, such as Alertmanager, have nothing to ask. Sartor makes the token, shows the address, and waits for the first alert. Teams has no test without a message, so the test sends one and says so before.

### What a test may do

- It uses the client for webhooks, `internal/safehttp`: public addresses with HTTPS, plus the networks that the deployment allows. It follows no redirect, and never calls addresses of cloud metadata or the Kubernetes API.
- **Allowed networks stay in the deployment.** An admin of the UI can't open the network of the server. `37-connect-private-network` says what to ask for.
- The answer is one of a few sentences: works, refused the credentials, may not do that, doesn't answer, isn't that service, address not allowed. Never a part of what came back.
- At most 10 tests a minute, and each is in the audit log.

Integrations use this client today. **Git, Prometheus, ClickHouse for metrics, OpenCost and OpenID Connect have clients of their own.** They have to use the same rules before the UI takes an address for them. Three things follow:

- A Prometheus in the same cluster has a private address, so its network has to be allowed. The chart can fill that in for the service it is told about.
- `safehttp` uses no proxy. Who reaches Git through one keeps Git in the deployment until there is a setting for it.
- Skipping the check of a certificate stays in the deployment. A certificate authority can be entered in the UI, because it is no secret.

Addresses from the deployment keep the rules they have.

### Changing a saved one

- A secret shows who saved it and when, and *Replace*.
- **Another scheme, host or port** empties the secret (`38-connect-new-address`). The server checks it too: the address is part of what the secret is encrypted with, so it can't be opened for another one. The same holds for the site of Datadog and the region of PagerDuty. The old connection goes on working until the new one is saved.
- **Turning off** keeps the values. **Deleting** removes them.
- Secrets that others send to Sartor have two valid values while they are replaced, like today's `…_PREVIOUS`.

## Sign-in

`41` to `45`

| Step | What happens |
|------|--------------|
| 1. Provider | A draft. Sartor reads the metadata of the provider. Nobody is affected |
| 2. Test | The admin signs in at the provider with the draft, in the same browser. It makes no session. The page shows what came back, or what to check (`66-sign-in-test-failed`) |
| 3. Admins | A group from that answer. It says whether you are in it |
| 4. On | Possible only after a test of exactly this draft, in the last 15 minutes, by somebody who will be admin with it |

**Nobody gets locked out:**

- The one before is kept, and *Restore the previous version* turns it on again.
- Whoever turned it on keeps their session, also when they were signed in with the setup code.
- The setup code works, whatever the provider says. If there is none, step 4 asks for a check that there is another way in: an API key with the role `admin`.
- Two providers can be on at the same time, for a move from one to the other.

The `id` of a provider is part of its address and of who people are. It can't be changed later.

**SAML** takes the metadata as a file or an address. Before its `validUntil`, Home says that it has to be renewed.

### SCIM

`46-scim`. Turning it on today makes all rules for groups of the sign-in ineffective at once. So the page separates receiving from using:

1. Sartor makes a token and shows it once.
2. The provider sends people and groups. They have no effect yet.
3. Sartor matches the groups of the access rules, and names rules that would stop working and people who would lose access.
4. *Use them* changes the rules and turns SCIM on, in one step. It is refused when no admin would be left.

Receiving without using doesn't exist today, and is a change in the server.

## Where secrets are stored

| | Encrypted in the database | Kubernetes Secrets |
|-|---------------------------|--------------------|
| What the server may do | Nothing new | Write Secrets in its namespace, where the key and the database password are too |
| Saving values and secrets together | One transaction | Two systems, which can disagree |
| Outside of Kubernetes | Works | Doesn't |
| All replicas | Read the same row | Each has to watch, or wait for the volume |
| GitOps | Nothing to see in the cluster | A tool may delete what isn't in Git |
| Somebody reads the database or a backup | Useless without the key | Nothing there |
| Somebody reads the namespace | Has the key, and needs the database too | Has everything |
| Exists already | For webhooks and logs of alerts | Only reading |
| Without a database | Doesn't work | Would work |

**Recommendation: the database.** The biggest reason is the first row. A server that faces the network should not get the right to write Secrets. Who keeps secrets in a store of their own, such as with External Secrets, leaves that connection in the deployment.

### The key

- **From:** `SARTOR_ENCRYPTION_KEY`, as today. The chart creates it once and keeps it when it is uninstalled. It stays outside of the database and of the UI.
- **Use:** AES-256-GCM, as today. With each value, Sartor also authenticates what it is for: the connection, the field and the address.
- **Rotation:** missing today. Every value gets the ID of its key. The server takes one key for writing and older ones for reading:
  1. Add the new key beside the old one, and restart all servers.
  2. Make the new one the first. Sartor encrypts everything again in the background.
  3. *Server* says that nothing uses the old one any more. Remove it.
- **A key that somebody has seen:** rotate it, and also replace the secrets at their services. Rotation alone doesn't help against an old backup.
- **Backup:** the database as before, and the key somewhere else. One without the other is no use.
- **Restore:** secrets that were replaced since are the old ones again. Home lists the connections that don't work.
- **A lost or wrong key:** the server starts, and checks the key against a known value. Everything from the deployment works. What was encrypted with it is gone:
  - Connections with secrets are off, and say "Enter the secret again". So do webhooks.
  - **Sign-in from the UI is off too,** because its client secret is lost. An admin gets in with the setup code, enters the secret again and tests. Until then, nobody else can sign in.
  - Log lines stored with alerts can't be read any more.
  - *Server* asks an admin to accept the new key. Only then does Sartor write with it, so that a typing mistake doesn't destroy anything.

## Values from the deployment

`32-settings-general-locked` `39-integration-locked` `40-move-to-ui`

**Order:** deployment, then UI, then built in. It counts for a whole group: one integration, one identity provider, or one card in *General*.

**Today's installations** change nothing, and see their values as locked.

**Moving a group to the UI:**

1. *Move to this page* copies the values, secrets too, without showing them. They wait, and the deployment still decides.
2. Somebody removes them from the deployment. The page names exactly what.
3. From then on, the copy counts. There is no gap. The page shows that, and the audit log too.

If the values in the deployment change in between, the copy is out of date, and the page offers to copy again. Going back is putting the values into the deployment.

A copied sign-in keeps its `id`, so everybody stays who they are.

**The Atelier needs two changes for this.** Its schema fills in defaults such as `cooldownPeriod` and `baseBranch`, so nobody can tell a default from a value that somebody set. And `gitProvider` is required. The defaults move from the schema into the code, and the field becomes optional. Where a controller still writes the changes of a cluster, it reads only the Atelier, and the page says so.

## While the server runs

| Change | Takes effect |
|--------|--------------|
| Anything in the UI | On all servers in seconds, without a restart |
| Sign-in from the deployment | Within 30 seconds after the file changed, as today |
| Variables of the deployment | After a restart, as today |

- Saving writes a new revision. The database tells the servers (`LISTEN`/`NOTIFY`), and each also looks every 30 seconds.
- A server builds the new connection, then swaps it. What runs finishes with the old one.
- If one can't load it, it keeps the old one and reports that. The page says "Active on 2 of 3 servers".
- During an update, older servers don't know the new settings. So forms are locked until all run the same version.

## What stays in the deployment

`49-server` shows them, without a form.

| Setting | Why |
|---------|-----|
| Address and password of the database | Needed to read any other setting |
| Encryption key | Must not be where the encrypted values are |
| Setup code | The way in when everything else is wrong |
| Key for session cookies | Created with the setup code. Changing it signs everybody out |
| Public address, trusted proxies | Protect sign-in. A wrong one locks everybody out |
| Allowed and denied networks | Limit what an admin of the UI can make the server call |
| Addresses to listen on, certificates for agents | Needed to start |
| Names of other Secrets, and permissions in Kubernetes | Belong to who runs the cluster |
| MCP on or off, and whether it may write | Opens another way in |
| How long the audit log is kept, and its copy in the log | An admin of the UI must not shorten their own trail |
| Which workloads are searched for | Needs permissions in the cluster |

## Every setting today

Variables are the environment of the server. Secrets in them can also come from `…_FILE`.

| Setting | Comes from today | New place |
|---------|------------------|-----------|
| **GitHub, GitLab:** type, address, token | Atelier `gitProvider`, and a Secret | Integrations |
| Branch, prefix, labels | Atelier `prSettings` | General, *Pull requests* |
| Cooldown, smallest and largest change, higher values in Git | Atelier `prSettings` | General, *Pull requests* and *Limits* |
| **Prometheus:** address, credentials, label | Atelier `prometheus`, `metricsSource`, and a Secret | Integrations |
| **ClickHouse for metrics** | Atelier `metricsSource` | Integrations |
| **Datadog:** site, two keys, tag | `SARTOR_DATADOG_*` for logs. Metrics in the Atelier can use the same keys | Integrations, one form for both |
| **OpenCost:** address | Atelier `opencost` | Integrations |
| **Argo CD, Flux** | Atelier `argocd`, `flux` | Integrations, *Found in the clusters* |
| **Alertmanager:** token, label or fixed cluster | `SARTOR_ALERTMANAGER_*` | Integrations |
| **incident.io:** signing secret, API key, label or cluster | `SARTOR_INCIDENTIO_*` | Integrations |
| **PagerDuty:** signing secret, API key, region | `SARTOR_PAGERDUTY_*` | Integrations |
| **Slack:** bot token, channel | `SARTOR_SLACK_*` | Integrations |
| **Teams:** webhook address | `SARTOR_TEAMS_WEBHOOK_URL` | Integrations |
| **Loki:** address, credentials, tenant, labels | `SARTOR_LOKI_*` | Integrations |
| **ClickHouse for logs:** address, credentials, table, columns | `SARTOR_CLICKHOUSE_*` | Integrations |
| **Kargo** | The agent, `--collect-kargo` | Shown in Integrations, set in the agent |
| Lowest and highest CPU and memory | Atelier `safetyRails` | General, *Limits* |
| Time of usage, recommendation policy, batch mode | Atelier | General, *Sizing* |
| Prices | Atelier `pricing` | General, *Prices* |
| **Sign-in:** providers, scopes, claims, admin group | File `--sign-in-config` | Sign-in |
| Client secrets, SAML metadata | Files in `--sign-in-secrets` | Sign-in |
| **SCIM:** on, tokens | The same two | Sign-in, *SCIM* |
| Longest session, longest absence for tokens | `--sign-in-config` | Sign-in |
| MCP sign-in | `--sign-in-config`, `mcp` | Stays |
| **Alert routes, access rules** | The database, with pages already | Settings |
| **Webhooks** | The database, without a page | A page under *Connections*, as its own piece of work |
| **API keys** | The command line, and one Secret of the chart | Shown in Settings. Creating stays where it is |
| Analysis on or off, interval, interval for pull requests | Flags | Stay |
| Cluster name, origins for CORS, kinds of workloads | Flags | Stay |

## Who may do what

| | Viewer, operator, approver | Admin of some clusters | Admin of all |
|-|----------------------------|------------------------|--------------|
| Which integrations exist, and whether they work | If they see all clusters | Yes | Yes |
| Addresses, names of channels, who saved it | No | No | Yes |
| Test, save, replace, delete | No | No | Yes |
| Sign-in and SCIM | No | No | Yes, signed in with a browser. Not with an API key or a personal token |
| Read a secret | Nobody | Nobody | Nobody |

**Two admins at once:** every group has an `ETag`, like policies today. Who saves second sees what the other changed, and nothing is overwritten. For secrets it says only "replaced".

**The audit log** (`48-audit-log`) gets: saved, tested, turned on or off, deleted, moved from the deployment, went back, key rotated. With who, when, from where, and which fields. A secret is "replaced", an address is shown, and values inside an address that look like a password are refused when saving.

## Without a database

All of this needs one. Settings then shows what the deployment set, and *Server* says what is off without a database (`57-no-database-server`). Recommendations go on working.

## Clusters and their agents

Agents get none of these settings and no secret. The server uses them, and agents profit from that: pull requests, prices, alerts and messages work for every cluster after they are connected once.

**Stays in each cluster,** because it is a permission that the owner of the cluster gives:

- the address of the server and the agent's identity
- its metrics source and the credentials for it
- what it may read: nodes, logs of pods, Kargo, changes
- what it may change: namespaces for changes of running pods, emptying nodes, limits for them

The page of the cluster shows what is on. What to do there on top, such as the mode for emptying nodes, is set in the UI, within what the agent allows.

## Changes in the server

| | Change | For |
|-|--------|-----|
| 1 | Key ring with IDs, encrypting again, a check at the start | Rotation |
| 2 | Tables for settings and their revisions, only added to | Everything |
| 3 | Where each group comes from: deployment, UI, built in. The lookup function of `internal/integration` is the place for it | Locked values |
| 4 | Loading integrations again while running. Today they are built once at the start | No restart |
| 5 | Which server has which revision | "Active on 3 of 3" |
| 6 | `GET`, `PUT` and `DELETE` for a connection, and a test with values that aren't saved. Secrets can only be written | Forms |
| 7 | Limits for a field in the descriptors: choices, pattern, example, which field is the address | Forms |
| 8 | One client with the same rules for Git, metrics, OpenCost and OpenID Connect | Tests and typed addresses |
| 9 | Git and metrics as integrations with a descriptor. Today they are fields of the Atelier | Forms |
| 10 | Atelier: defaults in the code, `gitProvider` optional | Moving values |
| 11 | General settings, with `ETag` | *General* |
| 12 | Sign-in: drafts, a test that makes no session, turning on, going back | Sign-in |
| 13 | SCIM: receiving without using, and matching | SCIM |
| 14 | The setup code: chart, command, and no access before sign-in for new installations | First admin |
| 15 | New actions in the audit log | Trail |

New fields and paths only. Nothing in the API v2 changes its meaning.
