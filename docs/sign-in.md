# Sign-in

People can sign in to the API v2, and to a UI in front of it, with OpenID Connect (OIDC). It is off by default. Without `--sign-in-config` nothing changes: [API keys](database.md#api-keys) work as before.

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

It exits with `1` and the reason when the server wouldn't start with them, or when an identity provider calls itself something else than `issuer`. An identity provider that doesn't answer is only a warning. It doesn't notice a wrong client ID or client secret.

The server uses changes of these files within 30 seconds. If the new settings are wrong, it logs why and keeps the old ones.

| Setting | Default | Description |
|---|---|---|
| `publicURL` | | Where people open Sartor, without a path |
| `adminGroup.provider`, `adminGroup.id` | | This group always has the role `admin` everywhere, whatever the access rules say |
| `session.maxAge` | `8h` | How long a session lasts, from `5m` to `24h` |
| `personalTokens.maxAbsence` | `7d` | Personal tokens stop working when their owner hasn't signed in for this long, from `1d` to `90d` |
| `providers[].id` | | Part of the redirect URI. Changing it makes everybody somebody new |
| `providers[].name` | the `id` | What the button to sign in says |
| `providers[].issuer` | | The address of the identity provider, exactly as it writes it itself |
| `providers[].scopes` | `[profile, email]` | What to ask for besides `openid` |
| `providers[].subjectClaim` | `sub` | The claim that identifies a person and never changes |
| `providers[].groupsClaim` | `groups` | The claim with the groups |

## Rights

Somebody who signs in has no rights until an [access rule](database.md#access-rules) gives them some, to the person or to one of their groups. The rights of all rules add up.

```bash
curl -X PUT -H "Authorization: Bearer $SARTOR_API_KEY" https://sartor.example.com/api/v2/access-rules/shop --data @- <<EOF
{"role": "operator", "namespaces": ["shop"], "subject": {"type": "group", "provider": "main", "id": "shop-developers"}}
EOF
```

- Changes of the rules count at once. Changes of the groups count from the next sign-in, also for older sessions and personal tokens of the person.
- People are known by the issuer and the subject, never by a name or an email. `GET /users` lists who has signed in, with the `id` for a rule.
- `caller.noAccess` in `/server-info` and `/auth/session` says why somebody has no rights: `no_matching_rule`, `no_groups` when the provider sent none, or `too_many_groups` when it left them out or sent more than 1000.
- Someone with the role `admin` can end all sessions and personal tokens of a person with `DELETE /users/{user}/sessions`. The person can sign in again. To keep them out, remove them at the identity provider first. The same goes for somebody who has left a group and should lose its rights at once: change the group there first, and then end the sessions.
- A request that is still running when its session or personal token ends can't change anything in Sartor any more, and gets `401`. A write to Git or a cluster that has begun by then is finished.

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

After the database was restored from a backup, run `server sessions end-all`, because the backup can have sessions that were ended since. It also ends [approvals](policies.md#approvals) that weren't used yet. The server doesn't do it once more for the same restore.

If a cluster has an [agent](agent.md), the server can also do it itself. Before each write to Git, the agent gets a mark that the database has signed. The server ends all sessions and personal tokens when an agent has such a mark that the database doesn't know, and that is newer than all it knows of this cluster. Nothing else that an agent sends can end a session. It works once for each restore, and only if Sartor wrote to Git for that cluster after the backup. So don't rely on it, and run the command.

The log of the server and `details.noticedBy` of the event `session.end_all` have the name of the cluster. If its agent shouldn't have been able to do that, disconnect it with `server clusters revoke NAME`.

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

`SARTOR_TEST_KEYCLOAK_URL=http://localhost:8180 go test ./cmd/server -run Keycloak` runs the test with it.
