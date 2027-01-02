# UI redesign

A proposal for review. Nothing of it is built yet.

| Read | For |
|------|-----|
| This page | The new navigation, what goes where, open decisions, the order of work |
| [Journeys](journeys.md) | Who uses Sartor, what they want to know, and where the UI makes that hard |
| [Pages](pages.md) | What each page shows, and what the API needs for it |
| [Settings in the UI](settings.md) | Integrations, sign-in and SCIM without editing the deployment |
| [Design system](design-system.md) | The look: colours, type, space, components and their states |
| [Colour checks](color-checks.md) | Calculated contrast and colour-blindness tables |

Names such as `07-workload` are mockups. They are attached to the pull request, and show made-up data. Pages that keep their content are not drawn: *Costs*, *All nodes*, *GPUs*, *API keys*, *Alert routes* and *Account*. *Emptying* follows [#177](https://github.com/sartorproj/sartor/pull/177).

## The idea

1. **One page, one question.** Savings says how much and where. Workloads says which, and why.
2. **Decide where you read it.** Home has the list on one side and the case on the other, with the evidence and the button. Lists open a panel beside them. Nothing expands inside a table.
3. **Say it once.** A number has one home, and other pages link to it.
4. **Set it up where you see it.** Connections and sign-in get forms with a test. Commands are in the documentation.

## Navigation

| Group | Page | Answers |
|-------|------|---------|
| | **Home** | What needs me now, and what do I decide? |
| Optimise | **Workloads** | Which workloads have the wrong size, and what should they have? |
| | **Savings** | How much is saved, how much is possible, and where? |
| | **Nodes** | Which nodes could go, and what do I do for that? |
| Respond | **Changes** | What does Sartor change, and does it wait for me? |
| | **Alerts** | What is wrong right now, and what changed before it? |
| Manage | **Clusters** | Is each cluster connected, and what works there? |
| | **Policies** | What may Sartor do, and for which workloads? |
| At the foot | **Settings** | How is Sartor connected, and who may use it? |

Nine entries instead of eleven. People see only what they have rights for: somebody with one namespace gets Home, Workloads, Savings, Changes and Alerts (`53-restricted-home`).

- **The cluster** is chosen at the top of the menu, and counts on every page (`76-cluster-switcher`). Today the choice is in the bar on top of most pages, and moves with what else is there.
- **The menu can be narrow** (`74-menu-collapsed`). Then it shows icons, and still how many things wait.
- **Settings** replace the menu while they are open, with a way back. They have nine pages, and no room for a second column.
- **Search** is on every page, and opens with `⌘ K` or `Ctrl K`. It finds workloads, pages and things to do (`75-find`).

On a phone, the bar at the bottom has Home, Workloads, Changes, Alerts and More, and the cluster is chosen in the bar on top.

## Where everything went

The last column is the number of clicks from Home, before and after. Counted in the running UI with its mock data, and in the mockup. Two numbers mean that it depends on which part.

| Today | New place | Clicks |
|-------|-----------|-------:|
| Home: list of what needs somebody, each with a link to its page | The list on Home, with the case beside it. The link is *Full page* | 1 → 0 |
| Alert: cause, fix, usage, and *Open pull request* | In the case on Home too. The page stays | 1 → 0 |
| Approve or reject a change | In the case on Home too. The page stays | 2 → 1 |
| Home: last changes, saved and possible, clusters | Below in the same list, and at its foot | 0 → 0 |
| Filter for the cluster, in the bar on top | At the top of the menu | 2 → 2 |
| Search | In the bar on top of each page, and by key | 1 → 1 |
| Workloads: *Followed*, *Not followed yet*, *Left out* | One list. *Not followed* is a state to filter by. *Left out* is one of the reasons for *No recommendation* | 1 or 2 → 1 or 2 |
| Workloads: rows that expand | A panel beside the list | 2 → 2 |
| Workload: *Timeline*, *Sizing*, *Usage* | *Summary*, with usage and events on one axis | 3 or 4 → 3 |
| Workload: how it was calculated | *Calculation* | 4 → 4 |
| Workload: *Recorded changes* | The track *Deploys*, and the list of all events | 4 → 3 |
| Workload: *Scaling*, *Settings* | Stay | 4 → 4 |
| Savings: table of all workloads | Workloads, opened with the matching filter | 1 → 1 |
| Savings: three blocks that explain the numbers | Saved and possible, and one line | 1 → 1 |
| Savings: *Costs* | Stays as a tab | 2 → 2 |
| GPU summary and tables in *Not followed yet* | Nodes, *GPUs* | 2 → 2 |
| Node blockers | Nodes, *What to fix*. *All nodes* stays | 1 → 1 |
| Alerts, *Incidents* | Stays as a tab | 2 → 2 |
| Changes, *Without Git* | In the list of changes, with *How* as a column. Pause and stop are a button there and on the cluster | 1 → 1 |
| Overrides | Policies, *Exceptions*, and the workload's *Settings* | 2 → 2 |
| Fit Profiles | Policies, *Fit Profiles* | 2 → 2 |
| Integrations, Alert routes | Settings, *Connections* | 1 or 2 → 2 |
| Access, People, Groups | Settings, *People* | 1 or 2 → 2 |
| Audit log | Settings, *System* | 2 → 2 |
| Personal tokens | Account, at the bottom of the menu | Not counted: the mock data have nobody signed in |
| YAML generator | Its form for the Atelier, the configuration in the cluster, becomes Settings. The rest opens from *New Fit Profile*, and from *Show as YAML* in a workload's *Settings* | 2 → 1 or 3 |

**Nothing is lost.** Two things need one click more: Integrations and access rules, because they are in Settings now. They are set up rarely, and a shorter menu helps every day. With `⌘ K`, each page is one step from everywhere. A third is in the [journeys](journeys.md#the-journeys): the fix for a node.

Every old address keeps working and leads to the new place.

### Boxes with commands

They leave the product pages. One stays: installing an agent, because that can't be done from the UI.

| Box today | Documentation | To add there |
|-----------|---------------|--------------|
| Settings: `helm upgrade` | [Configuration](../configuration.md) | Nothing, and a form replaces most of it |
| Integrations: file, Secret, restart | The page of each integration | Nothing, and a form replaces it |
| *With the API*, for people who may only read | [API v2](../api-v2.md) | Examples for policies, overrides and access rules |
| Cluster: new token, log of the agent | [Agents](../agent.md#when-the-agent-does-not-connect) | Nothing |
| Changes: end a stop with `kubectl` | [Changes of running pods](../agent.md#changes-of-running-pods) | Nothing |
| Home: commands of the first steps | [Getting started](../getting-started.md) | The setup code |

Somebody who may not do something sees who can: "An admin can change this".

## Open decisions

| | Question | Recommendation | Instead |
|-|----------|----------------|---------|
| 1 | Where are secrets stored? | Encrypted in the database, with the key outside of it | Kubernetes Secrets. [Comparison](settings.md#where-secrets-are-stored) |
| 2 | Who wins when the deployment and the UI both set something? | The deployment, for the whole connection, shown as locked | The UI, which then silently differs from Git |
| 3 | Does the setup code stay valid after the first use? | Yes, as the way back in. Whoever can read it can also read the database password | It works once, and a command makes a new one |
| 4 | May people see a new server before sign-in is set up? | No for new installations. Existing ones stay as they are | Read-only for everybody who reaches it, as today |
| 5 | A button that copies settings as `values.yaml`? | No. The forms replace it, and a locked value names where it comes from | A small *Copy as YAML* in Settings |
| 6 | Approve or apply many changes at once? | Not now. Selecting many is only for following them with a policy, which has a preview | Approve several, after a list of every value |
| 7 | One page for Savings and Workloads? | Two. They answer different questions, and every number links across | One page with a switch |
| 8 | The name *Override* | *Exception*, in the UI only. The API keeps its name | Keep it |

## Order of work

Each pull request can be merged alone, and leaves a UI that works. The two tracks don't wait for each other, except that A1 comes before the first form.

**Pages**

| | Pull request | Needs from the API |
|-|--------------|--------------------|
| A1 | The new look: tokens and the basic components (buttons, fields, tables, marks, gauge, menu). Figures coloured by meaning, panel, state filter | Nothing |
| A2 | New navigation with the choice of clusters, search for pages and actions, and redirects. Pages keep their content | Nothing |
| A3 | Workloads: one list and the panel | State, counts and grouping in `/workloads` |
| A4 | Workload page: summary, events on the axis, calculation | Nothing |
| A5 | Savings without the table, GPUs to Nodes | Nothing |
| A6 | Nodes: what to fix | Blockers grouped by what frees a node. After [#177](https://github.com/sartorproj/sartor/pull/177) |
| A7 | Changes and approval | Counts. After [#176](https://github.com/sartorproj/sartor/pull/176) |
| A8 | Alerts, clusters, policies. Then Home, which shows parts of them beside its list | Cause and fix in the list of alerts |
| A9 | Remove unused components, update the documentation and its pictures | Nothing |

**Settings**

| | Pull request | Contains |
|-|--------------|----------|
| B1 | Key ring | Key IDs, rotation, a check at the start |
| B2 | Stored settings | Table, precedence, revisions, reload on all replicas, audit, API. No page yet |
| B3 | Integrations in the UI | Forms from the descriptors, test, locked values |
| B4 | Git, metrics, costs and general settings | The Atelier's fields, and moving values to the UI |
| B5 | Setup code and first steps | The first admin |
| B6 | Sign-in in the UI | Draft, test sign-in, turning on, going back |
| B7 | SCIM in the UI | Token, matching of groups, turning on |

B1, B2, B5 and B6 each need a security review of their own.

## Suggestions that were left out

| Suggestion | Why |
|------------|-----|
| A small usage chart in each row of Workloads | Thousands of queries or a new stored series, and the panel shows the chart. Later, if people miss it |
| Pause or apply for many workloads at once | See decision 6. Pausing everything in a namespace or cluster exists |
| A start page with charts and totals | It looks full, and nobody can act on it |
| Cards that open on hover | They don't work by touch. Everything in them would have to be elsewhere too, and the panel is that place |
| Long texts in tooltips | Same reason. The reason why a workload has no recommendation stands in the row |
| *Copy values.yaml* | See decision 5 |
