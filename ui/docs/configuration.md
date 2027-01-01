# Configuration

By default the UI calls the API on its own origin (`/api/...`). In development, Vite proxies `/api` to http://localhost:8080; in the container image, nginx proxies it to `SARTOR_API_URL`.

Build time (baked into the public JS bundle, so never put secrets here):

- `VITE_API_URL` - Optional absolute URL of the Sartor API server, only if it is served from another origin (default: same origin)

Container runtime (nginx image), read when the container starts:

- `SARTOR_API_URL` - Upstream for `/api/`, as `scheme://host[:port]` with no path, for example `http://sartor-server.sartor-system.svc.cluster.local.:8080`. There is no default. If it is unset, invalid, or the host does not resolve, nginx still starts and serves the UI, and `/api/` returns 502.
  Use a fully qualified host name: nginx resolves it per request through the DNS servers in the container's `/etc/resolv.conf`, and those lookups skip DNS search domains, so a short name such as `sartor-server` only works where the DNS server itself answers it (for example Docker's embedded DNS on a user-defined network).
- `SARTOR_API_KEY` - Optional API key that nginx adds as `X-API-Key` on proxied requests; mount it from a Secret. Allowed characters: letters, digits and `._~+/=-`. When unset, no key is sent, and a key supplied by the browser is never forwarded.
- `SARTOR_MAX_ROLE` - The most that visitors may do with that key: `viewer` (default), `operator` or `admin`. nginx sends it as `X-Sartor-Max-Role`, and the server lowers the rights of the key to it. A value from the browser is replaced. With anything but `viewer`, everyone who can reach the UI can use the API to change things: with `operator` the overrides of workloads, with `admin` also the policies for all workloads, the access rules, which give any API key any role, and new clusters, whose tokens let an agent connect. `admin` also shows them the audit log. The server records these changes under the name of the key, not of the visitor. Keep `viewer` unless a proxy before the UI lets in only those who may do this.

- `SARTOR_SIGN_IN` - Set it to `true` exactly when people sign in to the server (default: `false`). Then nginx sends neither `SARTOR_API_KEY` nor `SARTOR_MAX_ROLE`, also not values from the browser, so that everybody only has their own rights. Never set it for a server without sign-in and without API keys: without `SARTOR_MAX_ROLE`, everyone who can reach the UI could change things. Sessions are cookies, so the UI and the API need the same address: leave `VITE_API_URL` unset. Then nginx also passes on `/scim/`, `/mcp` and `/.well-known/oauth-protected-resource` with the `Authorization` header as sent, for identity providers that send people and groups, and for MCP clients. On these paths, `X-API-Key` and `X-Sartor-Max-Role` of the caller are passed on too: the server checks the key, and the role can only lower its rights. Without `SARTOR_SIGN_IN` these paths answer with 404.

Without `SARTOR_SIGN_IN`, deploy the UI on a private network or behind an authenticating proxy; the server-side key proxy gives the API to anyone who can reach the UI. Never expose it publicly.

```bash
docker run --read-only --tmpfs /tmp -p 5173:5173 \
  -e SARTOR_API_URL=http://sartor-server.example.com:8080 \
  -e SARTOR_API_KEY=change-me \
  ghcr.io/sartorproj/sartor-ui:latest
```

The pages have a content security policy that only lets scripts of the UI run. The access log leaves out the query of the addresses used for signing in and for SCIM, because it can have a code or the email of somebody.

The image runs as UID 101 and supports `readOnlyRootFilesystem: true` when `/tmp` is writable (for example an `emptyDir`). HTTP/2 and HTTP/3 are disabled.

`tests/image-smoke.sh <image>` checks this behaviour against a built image (CI runs it on every pull request that changes the UI).
