# Pages

Back to the [overview](README.md).

On every page: the title says what it is, filters are in the address, and a problem is a note with one button. A page has at most one line of explanation.

## Home

`01-home` `02-home-dark` `31-onboarding` `53-restricted-home` `60-phone-home`

- **First:** what needs somebody, the serious things first. Each has one sentence and one button. At most five, then *Show more*.
- **Then:** the last changes with their progress, saved and possible, clusters that don't work.
- **New server:** the steps, until the first workload is followed.
- **Nothing to do:** "Nothing needs you", and the last changes.

## Workloads

`03-workloads` `05-workloads-drawer` `50-many-clusters-workloads` `61-phone-workloads`

- **States with counts** are the filter, and replace three tabs:

| State | Is today |
|-------|----------|
| Out of memory | Runs out of memory |
| Too small | Requests too low |
| Too large | Fine, with a saving |
| Right size | Fine, without one |
| Not followed | *Not followed yet* |
| No recommendation | Can't be analyzed, not ready, no pods, not analyzed yet, not in the cluster, *Left out*. The reason stands below |

  A workload has one state, its most serious, so the counts add up. *Paused*, *Alert firing* and *Autoscaler conflict* stand below the state and are in *More filters*.
- **Columns:** workload, state, CPU and memory from now to recommended, a month, change. *Out of memory* and *Too small* come first, then the largest saving.
- **A click on a row** opens the panel: the sentence, the values, usage with both requests, the change, who decides. Esc closes it. Its address can be shared. With several clusters, a switch picks one.
- **With a cluster as the filter,** a row has the numbers for that cluster only.
- **Selecting** is for following workloads that aren't followed, with a policy.
- **Empty filter:** "No workload is too small", and a button that removes the filter.

## Workload

`07-workload` `08-workload-dark` `63-phone-workload-dark`

| Tab | Shows |
|-----|-------|
| *Summary* | One sentence and the open change. Four numbers. Usage, with deploys, Sartor and alerts on the same axis. *Can you trust it?* Where it runs |
| *Calculation* | A chain per value: what was measured, what was added, which limit had an effect, and who set each. `09-workload-calculation` |
| *Scaling* | When the autoscaler adds pods, today and after the change |
| *Settings* | What decides, from where, and what it replaced. The exception for this workload. `10-workload-settings` |

- **Events:** a click or Enter shows one below the chart, with before and after. Many of a kind are one bar: "7 image updates". Striped means that nobody recorded. *All events as a list* has the same without the chart.
- **One container** has the four numbers. Several have a table instead.
- **No recommendation:** the page has the reason and what to do, and no tabs. `29-workload-no-recommendation`
- **No explanation stored yet:** "The next analysis will show the steps", instead of an empty chain.

## Savings

`11-savings` `12-savings-dark` `51-many-clusters-savings`

- **Three numbers:** saved and verified, still possible, at risk. Each links to its list.
- **From now to recommended:** requested, freed, added, recommended. In money, CPU or memory.
- **Is it working?** What was verified each month, and how many changes made it worse.
- **Where:** a map with one tile for each namespace, over all clusters, and bars for clusters. Both open Workloads with the filter, and the list adds up to the number on the tile. A restricted person gets only their namespaces. Only the kind of colour has a meaning, the size is the amount.
- **No prices:** CPU and memory, and *Add prices* as a link.

## Nodes

`13-nodes` `14-nodes-drawer` `15-nodes-dark`

- **What to fix:** the sum, what becomes of all nodes, and the actions by what they free. Actions that only work together are one entry. A node counts once, so the entries add up.
- **The panel:** why, the change as a diff, the risk, and *Open a pull request* where [#177](https://github.com/sartorproj/sartor/pull/177) can write it.
- **Blockers that free nothing** are one line, with a button.
- **Other tabs:** *All nodes*, *GPUs*, and *Emptying* from #177: the plan goes through Changes like every approval, and the mode of a cluster is set here.

## Changes

`16-changes` `17-approval` `64-phone-approval`

- **Filters with counts:** waits for you, in progress, verified, made it worse.
- **Progress** in four steps: proposed, applied, watched, verified. It always has words too.
- **How:** a pull request, or the agent in running pods ([#176](https://github.com/sartorproj/sartor/pull/176)). *Automatic* stands there when a policy did it.
- **A change:** the values next to what is used, what happens next, the diff. For CPU that is the use for 95% of the time, for memory the highest. Both are named.
- **What to check** lists every known risk before anything good: an alert that is firing, an autoscaler that would add pods earlier, another workload that changes too, with its values. The same list is on the workload's page, so nobody approves what another page warns about.
- **Deciding:** the bar stays in sight. If the values change, it says so and asks again. Without the right to approve, it says who can (`28-approval-not-allowed`). A request ends after 7 days, and the page says that Sartor asks again then.
- **Pause or stop** for a namespace or a cluster is a button with a preview of what it affects.

## Alerts

`19-alerts` `20-alert` `58-no-alert-source`

- **List:** alert, likely cause, fix, how long. Firing first.
- **Alert:** cause and fix, then usage with changes, then logs and messages. What couldn't be looked at is named under the cause.
- **No fix from Sartor:** it says what to do instead, for example to go back a version, and which open change should wait (`27-alert-no-fix`).
- **Incidents:** from incident.io and PagerDuty. Reading them regularly adds when they were last read. It needs no new page.
- **Forwarding** of alerts with what Sartor found belongs to *Alert routes*, as another destination.

## Clusters

`22-clusters` `23-cluster-offline` `24-cluster-add`

- **List:** problems first.
- **Cluster:** what works there, and for what doesn't, the reason and a link to the documentation: recommendations, changes of running pods, nodes, emptying nodes, recording, logs.
- **Adding one** is the only page with commands, because it happens in another cluster. It waits and goes on by itself.

## Policies

`25-policies` `26-policy-new`

- **The order is on the page:** defaults, then policies, then exceptions. The limits of all policies count together. Workloads that no policy matches are named below the list, because Sartor doesn't follow them.
- **Check a workload** opens what decides for one.
- **Tabs:** *Policies*, *Exceptions* (overrides), *Fit Profiles*.
- **A new policy** asks which workloads and what Sartor may do. Limits and sizing are behind *Change*. The side shows what it changes.

## Settings

`32` to `49`, `66` and `67`. See [Settings in the UI](settings.md).

## What the API needs

Everything else in the mockups is in the API v2 today. Small additions, and none changes what is there.

| For | Missing | Until then |
|-----|---------|------------|
| Workloads | `state` and its reason in each item, as a filter and for sorting, with counts. Today the UI works it out from at most 10,000 workloads | The UI goes on doing that |
| Workloads | Not followed and left out workloads in the same list. Today they are in `/discovery/workloads` and `/discovery/skipped` | The UI reads all three |
| Workloads | One item for a workload in several clusters, with the clusters | The UI groups them |
| Workloads | The last change: its phase, and how many pods have it. `pullRequest` has only pull requests | Only pull requests |
| Changes | Counts for each filter | No counts, except what waits |
| Nodes | Groups of blockers that free a node together, each node in one group only. `together` and `otherBlockers` give hints, but don't add up | The list of blockers with what each frees alone |
| Alerts | Cause and whether there is a fix, in the list | Only on the page |
| Calculation | Which limits had no effect, if `explanation` leaves them out | The steps that are there |

Verified savings over time are in `/analytics/fleet`, as `savings` for each time.
