# Sign-in

People can sign in to the API v2, and to a UI in front of it, with OpenID Connect (OIDC) or with SAML. An identity provider can also [send people and groups](#people-and-groups-over-scim) over SCIM, and [MCP clients](#mcp-clients) can sign in there. It is all off by default. Without `--sign-in-config` nothing changes: [API keys](database.md#api-keys) work as before.

With sign-in on, every request needs a session, a personal token or an API key, also when the server has no API keys. It needs a [PostgreSQL database](database.md) and a host name of its own with HTTPS. Only `localhost` works without HTTPS.

## Setup

1. Register Sartor at the identity provider as a confidential web application with the authorization code flow and PKCE.
   - Redirect URI: `https://sartor.example.com/api/v2/auth/callback/main`, where `main` is the `id` of the provider in the settings.
   - Redirect URI after signing out: `https://sartor.example.com/sign-in`
   - The ID token needs a claim with the groups of the person.
2. Write the settings:

```yaml
publicURL: https://sartor.example.com
adminGroup:
  provider: main
  id: platform-admins
providers:
  - id: main
    name: Example SSO
    type: oidc
    issuer: https://idp.example.com
    clientID: sartor
    clientSecretFile: main-client-secret
```

3. Put the secrets in a directory, each in a file: the client secret with the name from the settings, and `cookie-key` with at least 32 random characters. In Kubernetes, mount a Secret.
4. Start the server with `--sign-in-config=/etc/sartor/sign-in.yaml --sign-in-secrets=/etc/sartor/sign-in-secrets`.

Check the files before a server uses them. This needs no database, and works as an init container or in a job before an upgrade:

```bash
server sign-in check --sign-in-config=/etc/sartor/sign-in.yaml --sign-in-secrets=/etc/sartor/sign-in-secrets
```

It exits with `1` and the reason when the server wouldn't start with them, or when an identity provider calls itself something else than `issuer`. An identity provider that doesn't answer is only a warning. It doesn't notice a wrong client ID or client secret. It also checks the settings and tokens for SCIM and the ones for MCP clients.

The server uses changes of these files within 30 seconds. If the new settings are wrong, it logs why and keeps the old ones.

| Setting | Default | Description |
|---|---|---|
| `publicURL` | | Where people open Sartor, without a path |
| `adminGroup.provider`, `adminGroup.id` | | This group always has the role `admin` everywhere, whatever the access rules say |
| `session.maxAge` | `8h` | How long a session lasts, from `5m` to `24h` |
| `personalTokens.maxAbsence` | `7d` | Personal tokens stop working when their owner hasn't signed in for this long, from `1d` to `90d` |
| `providers[].id` | | Part of the redirect URI. Changing it makes everybody somebody new |
| `providers[].name` | the `id` | What the button to sign in says |
| `providers[].type` | `oidc` | How the provider speaks: `oidc` or `saml` |
| `providers[].issuer` | | The address of the identity provider, exactly as it writes it itself. With SAML: its entity ID |
| `providers[].saml.metadataFile` | | With SAML: the name of a file in the directory with the secrets, with the metadata of the provider as XML |
| `providers[].saml.subjectAttribute` | | With SAML: the name of an attribute whose value identifies a person and never changes. Without it, the persistent NameID does |
| `providers[].scopes` | `[profile, email]` | What to ask for besides `openid` |
| `providers[].subjectClaim` | `sub` | The claim that identifies a person and never changes |
| `providers[].groupsClaim` | `groups` | The claim with the groups |
| `providers[].scim.enabled` | `false` | Only the people and groups that the provider [sends over SCIM](#people-and-groups-over-scim) count |
| `providers[].scim.tokenFiles` | | One file with the token of the provider for SCIM, or two while it is replaced |
| `mcp.provider` | | The provider where [MCP clients](#mcp-clients) sign in |
| `mcp.scope` | | A scope that tokens for Sartor have, and no others |
| `mcp.resource` | `publicURL` with `/mcp` | The address of MCP, as clients know it |
| `mcp.audience` | `mcp.resource` | What the provider writes in `aud` of these tokens |
| `mcp.authorizationServer` | the `issuer` | The address that clients are told, if it is another one |

## Sign-in with SAML

A provider with `type: saml` is another kind of provider in the same settings. It needs no client secret:

```yaml
providers:
  - id: main
    name: Example SSO
    type: saml
    issuer: https://idp.example.com/metadata
    saml:
      metadataFile: main-saml-metadata.xml
```

1. Put the metadata of the identity provider as XML in a file in the directory with the secrets, with the name from `saml.metadataFile`. Its entity ID must be the `issuer`. The server checks it while loading and with `server sign-in check`, and refuses it when it is missing, for another provider, without a certificate for signing, with one that can't be read (also beside others that can), or without a sign-in address with the redirect binding. A file that can't be used never replaces metadata that works. Some providers make their metadata only for a registered service provider: give them the entity ID `https://sartor.example.com/api/v2/saml/main/metadata` and the address for answers `https://sartor.example.com/api/v2/saml/main/acs` first, and ask for the metadata after that.
2. Register the metadata of Sartor at the identity provider. Download it from `https://sartor.example.com/api/v2/saml/main/metadata` (it has no `validUntil`, so the copy doesn't stop working), or write it from the two addresses above: its entity ID is the first one, and the address for answers is the second one, with the HTTP-POST binding.

Sartor sends an unsigned request by redirect, and only accepts signed answers that belong to a sign-in it began in that browser. The address of the client in an answer is not compared: behind a proxy it is the address of the proxy, not of the browser. Each answer counts once, on all servers together. Encrypted assertions are not accepted, so turn encryption off at the identity provider and sign the answers there. A session lasts at most `session.maxAge`, and less when the answer says when it ends (`SessionNotOnOrAfter`). A new sign-in ends the session that the browser had when it began. If somebody signs in in two tabs at the same time, the browser keeps the last session, and the other one stays until it expires. An admin can end it with all sessions of the person.

A person counts by a persistent NameID, or by the attribute from `saml.subjectAttribute` when that is set. A transient NameID changes with every sign-in and is refused. The groups of a person come from the attribute with the name of `groupsClaim` (default `groups`); their values are the ids that access rules use, as with OIDC. An answer can have about 900 of them; one with more is refused, so let the provider send only the groups that Sartor needs. It can be 1 MiB long, and the server checks two at a time: when it is busy for more than 5 seconds, people see `busy` and can try again. With SCIM, the `externalId` of a person must be the persistent NameID, or the value of `saml.subjectAttribute`.

**When the metadata expires.** Metadata can have a time in `validUntil`. After it, nobody can sign in with this provider, and every answer from it is refused. The server still starts and runs: API keys, sessions, personal tokens, the recovery key and other providers work. It says so in the log, in `server sign-in check` and in `problem` of the provider in `GET /api/v2/auth/session`. Replace the file, and the server uses it within about 30 seconds.

**When the certificate expires.** The date of the certificate in the metadata doesn't count, so sign-in works with an expired one too. When it has expired or expires within 30 days, the log, `server sign-in check` and `problem` of the provider in `GET /api/v2/auth/session` (`certificate_expired` or `certificate_expiring`) say so. Get new metadata from the provider and replace the file, so that a new certificate is in place before the provider stops using the old key.

**When the provider changes its certificate.** The server accepts answers signed with any certificate in the metadata. Put in metadata with the old and the new one before the change, and metadata with only the new one after it. That is also needed when the provider renews the certificate and keeps the key: if its answers include the certificate, as those of Keycloak do, it must be one from the metadata, and sign-in is refused until the file is replaced. The audit log records the fingerprints of the certificates in the metadata, so a change is visible there.

Signing out ends the session at Sartor only. There is no single logout with SAML here, so the session at the identity provider goes on.

## Rights

Somebody who signs in has no rights until an [access rule](database.md#access-rules) gives them some, to the person or to one of their groups. The rights of all rules add up.

```bash
curl -X PUT -H "Authorization: Bearer $SARTOR_API_KEY" https://sartor.example.com/api/v2/access-rules/shop --data @- <<EOF
{"role": "operator", "namespaces": ["shop"], "subject": {"type": "group", "provider": "main", "id": "shop-developers"}}
EOF
```

- Changes of the rules count at once. Changes of the groups count from the next sign-in, also for older sessions and personal tokens of the person.
- People are known by the issuer and the subject, never by a name or an email. `GET /users` lists who has signed in, with the `id` for a rule.
- `caller.noAccess` in `/server-info` and `/auth/session` says why somebody has no rights: `no_matching_rule`, `no_groups` when the provider sent none, `too_many_groups` when it left them out or sent more than 1000, or `sync_needed` [after a restore](#after-a-restore).
- Someone with the role `admin` can end all sessions and personal tokens of a person with `DELETE /users/{user}/sessions`. The person can sign in again. To keep them out, remove them at the identity provider first. The same goes for somebody who has left a group and should lose its rights at once: change the group there first, and then end the sessions.
- A request that is still running when its session or personal token ends can't change anything in Sartor any more, and gets `401`. A write to Git or a cluster that has begun by then is finished.

## People and groups over SCIM

With SCIM 2.0, the identity provider tells Sartor who is there, who is in which group and who has left. Somebody who was removed or disabled there loses every session and token with the next request. Without SCIM, their session lasts until `session.maxAge`, and personal tokens until `personalTokens.maxAbsence`.

```yaml
providers:
  - id: main
    # … as above
    scim: {enabled: true, tokenFiles: [main-scim-token]}
```

The address for the identity provider is `https://sartor.example.com/scim/v2/main`, where `main` is the `id` of the provider. The token is a random text of at least 32 characters, without anything in front. Whoever has it can put people into the admin group, so protect it like an admin key. It works for nothing else. To replace it, add the new file to `tokenFiles`, change it at the identity provider, and remove the old one.

### Turning it on

> **From that moment, access rules for a `group` of this provider have no effect, and only people that it sent can sign in.** If you skip steps, nobody may be admin any more.

1. Have a way in that needs no identity provider: an [API key](database.md#api-keys) with the role `admin` for all clusters, or the file [`recovery-key`](#when-nobody-can-sign-in-as-admin).
2. Set up the provider as described below. Compare `adminGroup.id` with what it sends as `externalId` of that group. If it sends none, use the `id` from `GET /groups` instead, after step 4.
3. Turn `scim` on. Nobody can use their session or tokens until the provider has sent them.
4. Let the provider send all people and groups. `GET /users` and `GET /groups` show what has arrived. Then sign in.
5. Make a rule for each group with `"subject": {"type": "scimGroup", "id": "…"}`, with the `id` from `GET /groups`.
6. Delete the old rules for a `group`. Remove the recovery key.

The log at the start says how many rules have no effect. `GET /scim-providers` has it as `groupRulesWithoutEffect`. With SCIM turned off again, the old rules count as before. Only people who were deleted over SCIM stay deleted, and get a new `id` when they sign in.

**While SCIM is off, Sartor doesn't hear who leaves a group.** Before you turn it on again, run `server sessions end-all --restored --force`, and then let the provider send everything as [after a restore](#after-a-restore). Otherwise the groups have their old members until the provider changes them. Whoever signed in while SCIM was off is unknown to SCIM until the provider **creates** them again, and gets the same `id` then. Before that, changing them is answered with `404`, and a group with one of them as a member is refused. If the provider only updates them, remove them from the application there and assign them again.

**During an update** from a version without SCIM, turn it on only when all replicas run the new version. The old one doesn't know who was disabled.

### What counts

- **People** are found by `externalId`. It must be what the provider writes into `subjectClaim`, or with SAML into the persistent NameID or `saml.subjectAttribute`, is required, and can't be changed later. If you change `subjectClaim`, or `saml.subjectAttribute` with SAML, everybody is somebody new: rules for a single `person` have to be made again, and personal tokens too. With SAML, give the provider a new `id` for such a change, when a value of the attribute could also be a NameID: people are found by provider, issuer and subject, so somebody new could otherwise get the rights of the person who had that subject before.
- **Groups** are known by the `id` that Sartor gives them, never by the name. A rule doesn't move to another group with the same name or the same `externalId`.
- **The admin group** is found by its `externalId` or its `id`. If it is deleted and created again, the new one **isn't** the admin group. Enter its `id` from `GET /groups`, or give it a rule, with the recovery key or an API key.
- **When the admin group doesn't count,** the log, `GET /scim-providers` (`adminGroupProblem`) and, for admins, `problems` in `/server-info` say why: it is `not_sent`, `deleted`, `recreated` or `empty`.
- **Two groups with one name:** if both have an `externalId`, the second one is refused with `409`. A provider that looks for groups by name would take the first one for it. A group can still be renamed to the name of another one.
- **Large groups:** a group can have 50,000 members, and a request for a group 8 MB. Other requests can have 1 MB. A server works on one request with more than 1 MB at a time. Others wait up to 5 seconds and then get `503`, and the provider sends them again later.
- **Attributes that Sartor doesn't use,** such as `manager`, are ignored.
- **Groups in the ID token** don't count for this provider.
- **Disabled and enabled again:** people start without sessions and tokens. Somebody who was deleted and created again is somebody new, with a new `id`, and rules for the old one don't count.
- **Not supported:** groups in groups, passwords, bulk requests and sorting. Sartor doesn't call the provider, so it must be able to reach Sartor.

### Identity providers

These notes are from their documentation. Only Keycloak was tested, which doesn't send people itself.

- **Microsoft Entra ID:** map `objectId` to `externalId`, because the default is another attribute, and set `subjectClaim: oid`. `sub` is another one for each app. Entra sends changes about every 40 minutes. For groups, map `objectId` to `externalId` too, and **match them by `externalId`, not by `displayName`**: set its matching precedence to 1 and remove the one of `displayName`. Otherwise Entra takes a group for another one that had the name before, and its members get those rights. The same is safer for people than `userName`. Set the scope to assigned users and groups.
- **Okta:** it sends its user ID as `externalId`. Compare it with `sub` in an ID token before you turn SCIM on.

## MCP clients

MCP clients that support OAuth can sign in at the identity provider themselves, instead of using a personal token.

```yaml
mcp:
  provider: main
  scope: sartor
```

Register the client at the identity provider, and let it give out access tokens as a JWT with this scope and the audience `https://sartor.example.com/mcp`. If its audience is something else, such as the ID of an app at Microsoft Entra ID, set `mcp.audience`. Clients find the provider with `/.well-known/oauth-protected-resource`.

- **A token is as good as its owner.** Somebody can do what they can in the UI, except for what needs a browser: approving, and creating personal tokens. The groups in the token don't count, but those of the last sign-in, or from SCIM.
- **Without SCIM,** the owner must have signed in with a browser once, and again within `personalTokens.maxAbsence`.
- **It is for this server only.** ID tokens and tokens for other apps, without the scope or of another provider are refused with `401` and `idp_token_invalid`. The log says why with `-zap-log-level=debug`.
- **Tokens also work with the API v2,** and not with the API v1.
- **Ending sessions** refuses all tokens from before that. It doesn't end anything at the identity provider, so a client with a refresh token gets a new one there. To keep somebody out, disable them at the provider.
- **When the provider doesn't answer,** known keys are still used. A server that has none yet answers `503` and `identity_provider_unavailable`.

## Signing out

Signing out ends the session in Sartor, and then the browser goes to the identity provider to end the one there. `redirectTo` in the answer of `POST /auth/logout` has the address.

- It contains the ID token of the session as `id_token_hint`, so that the provider doesn't ask again. The token has the name, the email and the groups of the person. Pages must not log the address or send it anywhere else. It stays in the history of the browser, as with every sign-out with OpenID Connect that sends this hint.
- Sartor keeps the token encrypted with `cookie-key` and deletes it with the session. After that key was changed, or if the address would be longer than 4000 characters, the token is left out, and the provider may ask the person.
- If the provider doesn't answer within 3 seconds, `redirectTo` can be missing. The session in Sartor has ended anyway.

## Personal tokens

For scripts and MCP clients, people create tokens with `POST /auth/tokens`. A token can do what its owner can at that moment, or only read with `"access": "read"`, which is the default. It is valid for up to 90 days, and nobody can have more than 20.

Send it as `Authorization: Bearer sartor_pat_…`. It works with the API v2 and MCP, not with the API v1.

## API keys and proxies

- A request can have only one credential. A session together with an API key is refused with `400` and `several_credentials`.
- **A proxy in front of the UI must not add an API key.** Otherwise everybody would be the same caller. The server refuses an API key in every request that a browser marks with `Sec-Fetch-Site`, except from pages of other addresses in `--cors-allowed-origins`. It can't tell a request from outside of a browser from one with a key of its own, so remove `X-API-Key` and `X-Sartor-Max-Role` from the proxy.
- **The [key of the UI](database.md#the-key-of-the-ui)** isn't needed any more. Remove it from the proxy when you turn sign-in on, and stop repeating `server keys setup`. Then delete its Secret and revoke it with `server keys setup --revoke`. Sessions and other keys stay. To turn sign-in off again, run `server keys setup --secret` before.
- The proxy must keep the `Cookie`, `Set-Cookie`, `Origin` and `Sec-Fetch-Site` headers. For the address in audit events, set [`--trusted-proxies`](webhooks.md#audit-events).
- Sessions work only with the API v2, not with MCP or the API v1.
- **For SCIM and MCP clients,** the proxy must also forward `/scim/`, `/mcp` and `/.well-known/oauth-protected-resource`, with everything behind it, to Sartor. It must not change the header `Authorization`, and must not add a key.

## When nobody can sign in as admin

Make a random key, and put it as the file `recovery-key` in the directory with the secrets:

```bash
openssl rand -hex 32 > recovery-key
```

The server refuses a key with fewer than 32 characters or one that obviously isn't random. While the file is there, this begins a session with the role `admin` for an hour:

```bash
curl --fail-with-body -c cookies.txt -H "Origin: https://sartor.example.com" -H "Content-Type: application/json" \
  https://sartor.example.com/api/v2/auth/recovery --data @- <<EOF
{"key": "$(cat recovery-key)"}
EOF
```

Requests that change something need the same `Origin`, as from a page of Sartor. For example, this gives a group the role `admin`:

```bash
curl --fail-with-body -b cookies.txt -H "Origin: https://sartor.example.com" -H "Content-Type: application/json" \
  -X PUT https://sartor.example.com/api/v2/access-rules/admins --data @- <<EOF
{"role": "admin", "subject": {"type": "group", "provider": "main", "id": "platform-team"}}
EOF
```

Remove the file `recovery-key` afterwards, which also ends these sessions, and delete `cookies.txt`. The right key always works. After five wrong ones within a minute, on all servers together, others get `429`.

## Audit events

Signing in and out, refused attempts, personal tokens and the recovery key are in the [audit events](webhooks.md#audit-events). Consider `--audit-log-stdout` together with sign-in, so that a copy is where admins of Sartor can't delete it.

## After a restore

After the database was restored from a backup, run `server sessions end-all --restored`, because the backup can have sessions that were ended since. It also ends [approvals](policies.md#approvals) that weren't used yet. An agent that notices the same restore later doesn't do it once more.

If a cluster has an [agent](agent.md), the server can also do it itself. Before each write to Git, the agent gets a mark that the database has signed. The server ends all sessions and personal tokens when an agent has such a mark that the database doesn't know, and that is newer than all it knows of this cluster. Nothing else that an agent sends can end a session. It works once for each restore, and only if Sartor wrote to Git for that cluster after the backup. So don't rely on it, and run the command. That is safe if the server was first: the command then ends the sessions, tokens and approvals that there are by now, but leaves the groups from SCIM as they are, and says when the restore was handled.

The log of the server and `details.noticedBy` of the event `session.end_all` have the name of the cluster. If its agent shouldn't have been able to do that, disconnect it with `server clusters revoke NAME`.

**With SCIM,** whichever is first also removes everybody from all groups that identity providers sent, because the backup can have people who have left since. So nobody has rights from these groups, also not from the admin group, until the provider sends the members again. The event `scim.remove_members` says how many there were. Until the first member arrives, `caller.syncNeeded` in `/server-info` and `/auth/session` is true for everybody of that provider, also for those who keep a role from a rule of their own.

To remove everybody from the groups once more, run `server sessions end-all --restored --force`. It is needed if the command says that the restore was handled already, but at a time before the last restore. The command sees by itself that `pg_restore` made the tables again, or that PostgreSQL started after that time, and counts that as another restore. It can't see that only the data was put back into the same tables. If the database user may not read `system_identifier` from `pg_control_system()`, which some hosted PostgreSQL doesn't allow, the command only notices a restore on the same server: after one onto another server, use `--force`. Stop the server during a restore, so that it doesn't handle one that isn't complete.

What still works: the [recovery key](#when-nobody-can-sign-in-as-admin), API keys, and access rules for a single `person`. These come from the backup too, so look through the rules and the API keys: some can have been deleted since. Somebody who was disabled or deleted since is active again until the provider sends that.

Let the provider send **everything**, not only what has changed since its last run:

- **Microsoft Entra ID:** open the application > Provisioning, and choose "Restart provisioning". It looks at everybody again, but keeps its links to the people and groups in Sartor. If members are still missing after the run, clear these too with [Microsoft Graph](https://learn.microsoft.com/en-us/graph/api/synchronization-synchronizationjob-restart): `POST /servicePrincipals/{id}/synchronization/jobs/{jobId}/restart` with `{"criteria": {"resetScope": "Full"}}`.
- **Okta:** open the application > Push Groups, and choose "Push Now" in the menu of **each** group. That replaces all members. "Force Sync" under Provisioning isn't enough, because it sends no groups.
- **Others:** they have to send all members of each group, not only new ones.

These steps are from the documentation of the providers and weren't tested with them. So check the result: `GET /groups` has the number of `members` of each group. `syncNeededSince` in `GET /scim-providers` is there until the first member of any group has arrived.

## Try it with Keycloak

The tests use [Keycloak](https://www.keycloak.org) with the realm in `internal/signin/testdata/keycloak-realm.json`. It is only for tests.

```bash
docker run --rm -p 8180:8080 \
  -v "$PWD/internal/signin/testdata/keycloak-realm.json:/opt/keycloak/data/import/sartor-realm.json:ro" \
  quay.io/keycloak/keycloak:26.8.4 start-dev --import-realm
```

```yaml
publicURL: http://localhost:8080
adminGroup: {provider: main, id: platform-admins}
providers:
  - {id: main, name: Keycloak, type: oidc, issuer: "http://localhost:8180/realms/sartor", clientID: sartor, clientSecretFile: main-client-secret}
```

The client secret is `client-secret-for-tests`. For a UI on another port use `publicURL: http://localhost:5173`, which the realm also allows, and let its server forward `/api` to Sartor. The password of each person is their name:

| Person | Groups | In Sartor |
|---|---|---|
| `alice` | `platform-admins` | Admin |
| `bob` | `shop` | No rights until a rule gives the group some |
| `carol` | none | No rights, with the reason `no_groups` |

`SARTOR_TEST_KEYCLOAK_URL=http://localhost:8180 go test ./cmd/server -run Keycloak` runs the test with it. The realm also has a SAML client for Sartor at `http://localhost:8080`: its metadata is the file to put in `saml.metadataFile`, from `http://localhost:8180/realms/sartor/protocol/saml/descriptor`.
