# Development

## Setup

You need [Bun](https://bun.sh). CI uses the version in [`.github/workflows/ui-checks.yml`](../../.github/workflows/ui-checks.yml). Run all commands on this page in the folder `ui`. `make help` lists the same for the root of the repository.

```bash
bun install
bun run dev:mock   # with invented data, without a server
bun run dev        # with a server at http://localhost:8080
```

Both open at http://localhost:3001. Node.js 22.22 or later with `npm install` also runs these and the build, but the unit tests need Bun.

`bun run dev` sends no API key. For a server that needs one, forward the port of an installed UI, which adds its own:

```bash
kubectl port-forward -n sartor-system svc/sartor-ui 8080:5173
```

To use an API at another origin, put `VITE_API_URL=https://sartor.example.com` into `.env.local`. See [Configuration](configuration.md).

## Invented data

`?mock=<name>` in the address of any page switches to another state of the server, until the browser is closed: `full` (three clusters), `one` (one cluster), `empty` (just installed, the agent is expected), `fresh` and `fresh-admin` (a few minutes later, with the key of the UI or as an admin), `fresh-nometrics` and `fresh-noatelier` (just installed, but the metrics fail or have no address), `nodb` (no database), `viewer` (may only look), `applying` and `applying-viewer` (two agents apply changes without Git, and one waits for an approval), `limited` (a key for one cluster), `person` (an admin who signed in, with changes that wait for an approval), `approver` (may approve in one cluster), `partial` (may only reject a change that is also about a namespace they can't see), `norights` (signed in without any rights), `signedout` (nobody has signed in), `expired` (the same, and nobody can sign in with one of the providers), `certificate` (an admin, and the certificate of a SAML provider has expired), `restored` and `nogroups` (an admin and somebody without rights after the database was restored from a backup), `namespace` (a key for one namespace), `many` (thousands of alerts), `previous` (the release before, without alerts and integrations), `down` and `old` (without the API v2). The data is in `src/mocks`, typed by the API; nothing can be changed there, and it is not part of a production build. A new endpoint is one more entry in the list of routes of its area in `src/mocks/areas`. A test compares every answer with `api/v2.yaml`, also with values that only a description lists, such as `ok` or `underProvisioned`.

`/dev/components` shows every shared component in all its states, in development only.

## Build

```bash
bun run build     # into dist/
bun run preview   # serves it
```

## Tests

```bash
bun run lint
bun run test       # unit tests
bun run test:e2e   # browser tests, need Docker
```

The browser tests open every kind of page with the invented data, light and dark, wide and on a phone. They look for problems with accessibility (axe), for pages wider than the screen, and compare pictures with those in `e2e/pictures`. They always run in the Playwright container, because fonts look different on each system.

When a change of the look is wanted, take the pictures again with `bun run test:e2e --update-snapshots`, look at them, and commit them. Without Docker, download `new-pictures` from the failed run of CI and copy its files to `e2e/pictures`.

## Adding a page

The UI is made of areas: Home, Alerts, Changes, Workloads, Savings, Nodes, Clusters, Policies, Integrations, Access and Settings. Each has a folder in `src/pages` with an `area.ts`, which is all that the rest of the UI knows about it. `src/areas/types.ts` describes every field.

```ts
export const alerts: Area = {
  id: 'alerts',
  nav: { group: 'troubleshoot', label: 'Alerts', icon: Bell, to: '/alerts', words: ['incidents'] },
  shown: ({ info }) => !info?.missing.some((m) => m.feature === 'alerts'),
  routes: {
    '/alerts': () => import('./Alerts'),
    '/alerts/:alert': () => import('./AlertDetail'),
  },
};
```

1. **Put the page into the folder of its area** and its address into `routes`. `App.tsx` and `Layout.tsx` stay as they are. An area without `nav` isn't in the navigation. Pages load when they are opened, so an area never imports one at its top.
2. **Hide with `shown`, explain on the page.** `shown` decides about the navigation and the search: whether the server has the feature, and whether the caller may use it. The address keeps working, because people share links, and the page says with `State` what is missing.
3. **Pages beside each other are `nav.tabs`**, the first at the address of the area. The frame draws them, and leaves out those whose `shown` says no. When an address changes, the old one goes into `redirects`; its query and hash stay.
4. **A number that waits for this person is `nav.count`**, for example changes that wait for an approval. The area loads it with `load`, says with `what` what screen readers read after the number ("waiting for your approval"), and leaves it out with `shown`. The frame draws it at the link, and on phones at *More* when the link is in there. Nothing is shown at 0, while it loads and when it fails, and more than 99 is "99+". It is asked again every minute. After an action that changes it, invalidate `['v2', 'nav-count', '<id of the area>']`.
5. **Start with `Page`**, also while it loads or fails: a title, and one sentence about what is the case now. It brings the search, the cluster switch (`clusters="switch"`), the name of the browser tab and the tabs of the area.
6. **Show every state that can occur** with `Loading` and `State`: nothing yet, filters that match nothing, only a part, no right, server away, not set up, not recorded, server too old. "Nobody was watching" is never shown as "nothing happened".
7. **Keep filters in the address**, so that a link shows the same. Links to other pages go through `withClusters`, which keeps the picked clusters.
8. **Add invented answers** for its endpoints to the file of the area in `src/mocks/areas`, for all scenarios that matter.
9. **Add it to the browser tests**: to `PAGES` in `e2e/pages.spec.ts`, and its states to `STATES`. That takes the pictures (light, dark, phone) and looks for problems with accessibility.

An area can also add to pages of others. It gives data and never draws there: `attention` for what needs a person on Home, `timeline` for a row on the timeline of a workload, and `workloadTabs` for a tab on its page. Each has its own `shown`, which leaves it out when the server doesn't have the feature or the caller may not use it.

A row of the timeline can also be there and say why it is empty. Use `shown` when the server is too old to know such events, and `missing` when it knows them but something isn't set up, as "No service mesh is connected".

`src/areas/areas.test.ts` checks the rules that a machine can check.

## Project structure

```
src/
├── components/     # Reusable components
│   ├── Layout.tsx  # Navigation, search and theme around every page
│   ├── Page.tsx    # Title, panels and facts: what a page is made of
│   ├── State.tsx   # Loading, empty, no right and all other reasons why something isn't there
│   ├── Timeline.tsx # Events of several kinds on one axis of time, and as a list
│   └── ui/         # Buttons, fields, dialogs
├── areas/          # The list of areas, what one can have, and the routes made from it
├── pages/          # The pages. Each area has a folder with its `area.ts`
├── lib/            # Utilities and API clients
│   ├── v2/         # API v2: generated types, client and queries
│   └── api.ts      # The types of the pages, and what makes them from answers
├── mocks/          # Invented answers of the API, for development and tests
├── dev/            # The page with all components
├── App.tsx         # Main app component
└── main.tsx        # Entry point
```

## API

All pages use the API v2. `api/v2.yaml` is a copy of the server's specification, and the types in `src/lib/v2/schema.d.ts` are generated from it. To update both:

```bash
scripts/update-api.sh          # from the main branch of sartorproj/sartor
scripts/update-api.sh v1.2.3   # from a tag, branch or commit
```

API v2 endpoints used (`/api/v2/...`, `GET` where nothing else is said):
- `server-info` - Version, database, what the server can do, what of it is off and why, and what the API key allows
- `alerts`, `incidents`, `cluster-changes`, `promotions` - What fired, and what was recorded in the clusters
- `alert-routes`, `integrations` - Where messages go, and the state of each connection
- `auth/session`, `auth/login/{provider}`, `POST auth/logout` and `POST auth/recovery` - Who is signed in, and signing in and out
- `auth/tokens` (also `POST`) and `DELETE auth/tokens/{token}` - The personal tokens of whoever is signed in
- `users` and `DELETE users/{user}/sessions` - Everybody who has signed in or was sent by an identity provider, and ending their sessions
- `groups` and `scim-providers` - The groups that identity providers send
- `clusters` - All clusters with the state of their agents
- `workloads` - All workloads that a Tailoring or a policy applies to: savings, state and the last pull request
- `clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}` - One workload, with `/recommendation`, `/metrics`, `/forecast` and `/scaling-forecast`
- `changes` and `changes/{change}` - What Sartor wrote or is about to write to Git, and what happened to one change
- `POST changes/{change}/approve` and `/reject` - Decides about a change that waits for an approval
- `clusters/{cluster}/applying`, `PUT` and `DELETE clusters/{cluster}/brake`, `POST changes/{change}/undo` and `POST changes/{change}/pull-request` - The changes that agents apply without Git: how far they are, pausing, stopping and undoing them, and writing one to Git afterwards
- `policies`, `policies/{policy}` (also `PUT` and `DELETE`), `policy-presets` and `POST policies:preview` - The policies, and which workloads a change of one affects
- `overrides`, and below a workload `/override` (also `PUT` and `DELETE`), `POST …/override:preview` and `/effective-settings` - The settings of single workloads, and where each value comes from
- `access-rules` and `access-rules/{rule}` (also `PUT` and `DELETE`) - Which role an API key, a person or a group has, and where
- `api-keys` - The API keys that a rule can be for
- `audit-events` and `audit-events:export` - Who did what, page by page or as a download
- `POST clusters` and `POST clusters/{cluster}/bootstrap-tokens` - Adds a cluster, and creates a token for its agent
- `analytics/fleet` - Total requests, limits, usage and recommendations over time, and merged changes
- `analytics/verified-savings` - Savings of merged changes and what happened after each
- `discovery` - The scan of each cluster: off, pending, failed or ready, with its totals
- `discovery/workloads` - Every workload a scan analysed, with or without a Tailoring
- `discovery/skipped` - The workloads a scan left out, and why
- `consolidation` - The state and the last report on the nodes of each cluster
- `consolidation/blockers` - What keeps nodes from being removed, also for one workload
- `consolidation/nodes` - The nodes, whether each could go, and what holds it
- `fit-profiles` and `clusters/{cluster}/namespaces/{namespace}/fit-profiles/{name}` - The Fit Profiles of the clusters shown, and one of them
- `strategies` and `strategies/{name}` - The strategies a FitProfile can use
- `settings` - The configuration of the server: metrics source, Git provider, Argo CD, Flux and OpenCost
- `costs` - What the pods cost in a window, by namespace or controller, highest first
- `costs/current` - The hourly prices, capacity, use, nodes and top consumers of OpenCost

## Tech stack

- **Bun** - Package manager and runtime (faster than npm)
- **React 19** - UI framework
- **TypeScript 6.0** - Type safety
- **Vite 8** - Build tool
- **React Router 8** - Routing
- **TanStack Query 5** - Data fetching and caching
- **Tailwind CSS 4** - Styling
- **shadcn/ui** - Component library (Radix UI primitives)
- **Recharts** - Resource usage charts and visualizations
- **openapi-fetch** - HTTP client with the types of the API
- **Playwright** and **axe** - Browser tests
- **Lucide React** - Icons
- **next-themes** - Dark/light mode support
- **date-fns** - Date formatting
