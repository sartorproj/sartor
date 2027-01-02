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
2. **The answer first, the reason one click away.** A click on a row opens a panel beside the list. Nothing expands inside a table.
3. **Say it once.** A number has one home, and other pages link to it.
4. **Set it up where you see it.** Connections and sign-in get forms with a test. Commands are in the documentation.

## Navigation

| Group | Page | Answers |
|-------|------|---------|
| | **Home** | What needs me now? |
| Optimise | **Workloads** | Which workloads have the wrong size, and what should they have? |
| | **Savings** | How much is saved, how much is possible, and where? |
| | **Nodes** | Which nodes could go, and what do I do for that? |
| Respond | **Changes** | What does Sartor change, and does it wait for me? |
| | **Alerts** | What is wrong right now, and what changed before it? |
| Manage | **Clusters** | Is each cluster connected, and what works there? |
| | **Policies** | What may Sartor do, and for which workloads? |
| | **Settings** | How is Sartor connected, and who may use it? |

Nine entries instead of eleven. People see only what they have rights for: somebody with one namespace gets Home, Workloads, Savings, Changes and Alerts (`53-restricted-home`).

On a phone, the bar at the bottom has Home, Workloads, Changes and More.

## Where everything went

| Today | New place |
|-------|-----------|
| Workloads: *Followed*, *Not followed yet*, *Left out* | One list. *Not followed* is a state to filter by. *Left out* is one of the reasons for *No recommendation* |
| Workloads: rows that expand | A panel beside the list |
| Workload: *Timeline*, *Sizing*, *Usage* | *Summary*, with usage and events on one axis |
| Workload: how it was calculated | *Calculation* |
| Workload: *Recorded changes* | The track *Deploys*, and the list of all events |
| Workload: *Scaling*, *Settings* | Stay |
| Savings: table of all workloads | Workloads, opened with the matching filter |
| Savings: three blocks that explain the numbers | Three numbers and one line |
| Savings: *Costs* | Stays as a tab |
| GPU summary and tables in *Not followed yet* | Nodes, *GPUs* |
| Node blockers | Nodes, *What to fix*. *All nodes* stays |
| Alerts, *Incidents* | Stays as a tab |
| Changes, *Without Git* | In the list of changes, with *How* as a column. Pause and stop are a button there and on the cluster |
| Overrides | Policies, *Exceptions*, and the workload's *Settings* |
| Fit Profiles | Policies, *Fit Profiles* |
| Integrations, Alert routes | Settings, *Connections* |
| Access, People, Groups | Settings, *People* |
| Audit log | Settings, *System* |
| Personal tokens | Account, at the bottom of the menu |
| YAML generator | Its form for the Atelier, the configuration in the cluster, becomes Settings. The rest opens from *New Fit Profile*, and from *Show as YAML* in a workload's *Settings* |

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
| A1 | The new look: tokens and the basic components (buttons, fields, tables, cards, badges, menu). Figures coloured by meaning, panel, state filter | Nothing |
| A2 | New navigation and redirects. Pages keep their content | Nothing |
| A3 | Workloads: one list and the panel | State, counts and grouping in `/workloads` |
| A4 | Workload page: summary, events on the axis, calculation | Nothing |
| A5 | Savings without the table, GPUs to Nodes | Nothing |
| A6 | Nodes: what to fix | Blockers grouped by what frees a node. After [#177](https://github.com/sartorproj/sartor/pull/177) |
| A7 | Changes and approval | Counts. After [#176](https://github.com/sartorproj/sartor/pull/176) |
| A8 | Alerts, clusters, policies, Home | Cause and fix in the list of alerts |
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
| Cards that open on hover | They don't work by touch. Everything in them would have to be elsewhere too, and the panel is that place |
| Long texts in tooltips | Same reason. The reason why a workload has no recommendation stands in the row |
| *Copy values.yaml* | See decision 5 |
