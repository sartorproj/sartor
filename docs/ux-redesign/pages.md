# Pages

Back to the [overview](README.md).

On every page: the bar on top has the title, the search and the buttons, and stays. Filters are in the address, and a problem is a note with one button. A page has at most one line of explanation.

**For all pages:** `74-menu-collapsed`, `75-find` and `81-find-dark`, `76-cluster-switcher`, `77-loading`, `78-nothing-found`. A clickable mockup shows how they behave.

## Home

`01-home` `02-home-dark` `79-home-approval` `80-home-approval-dark` `31-onboarding` `53-restricted-home` `60-phone-home`

- **The list:** what needs somebody, the serious things first. That includes an alert that isn't about a size, and a connection that stopped working, for people who can fix it. Then what is under way, and what is done. Saved, possible and clusters stand at its foot. It never mixes things that wait for somebody with news.
- **The case** beside it is the same part that the page of an alert or a change has: the cause, the evidence and the risk. The bar for the decision always stands at the bottom, so *Approve* is never above what it is about.
- **Keys:** J and K go through the list. Enter opens the full page.
- **New server:** the steps, until the first workload is followed.
- **Nothing to do:** "Nothing needs you", and the last changes.
- **Phone:** the list. A case is a page.

## Workloads

`03-workloads` `05-workloads-drawer` `50-many-clusters-workloads` `61-phone-workloads` `77-loading` `78-nothing-found`

- **States with counts** are the filter, and replace three tabs:

| State | Is today |
|-------|----------|
| Out of memory | Runs out of memory |
| Too small | Requests too low |
| Too large | Fine, with a saving |
| Right size | Fine, without one |
| Not followed | *Not followed yet* |
| No recommendation | Can't be analyzed, not ready, no pods, not analyzed yet, not in the cluster, *Left out*. The reason stands in the panel |

  A workload has one state, its most serious, so the counts add up. *Paused*, *Alert firing* and *Autoscaler conflict* stand beside the state and are in *Filter*.
- **Columns:** workload, where, state, CPU and memory, a month, change. CPU and memory have the [fit gauge](design-system.md#the-choices-and-their-reasons) and the figures from now to recommended. *Out of memory* and *Too small* come first, then the largest saving. The order can be changed above the table. The foot says what the gauge shows.
- **A click on a row** opens the panel: the sentence, the values, usage with both requests, the change, who decides. Esc closes it. Its address can be shared. With several clusters, a switch picks one. The list stays usable beside it.
- **With a cluster as the filter,** a row has the numbers for that cluster only.
- **Selecting** is for following workloads that aren't followed, with a policy.
- **Empty filter:** "No workload is too small", and a button that removes the filter. A name that is nearly right gets "Did you mean checkout-api?".
- **Thousands of workloads:** more rows load when the list is scrolled. The counts and totals are for all of them, and the foot says how many are on the page.
- **Totals** say what they cover. What is possible in workloads that Sartor doesn't follow is a figure of its own.

## Workload

`07-workload` `08-workload-dark` `63-phone-workload-dark`

| Tab | Shows |
|-----|-------|
| *Summary* | One sentence and the open change. CPU and memory as gauges: typical use, high use, the peak, requested, recommended. Usage, with deploys, Sartor and alerts on the same axis. *Can you trust it?* Where it runs |
| *Calculation* | A chain per value: what was measured, what was added, who set each, and which limits had no effect. `09-workload-calculation` |
| *Scaling* | When the autoscaler adds pods, today and after the change |
| *Settings* | What decides, from where, and what it replaced. The exception for this workload. `10-workload-settings` |

- **Events:** a click or Enter shows one below the chart, with before and after. Many of a kind are one bar: "7 image updates". Striped means that nobody recorded. *All events as a list* has the same without the chart.
- **One container** has two gauges. Several have a table instead.
- **High use** means the use for 95% of the time for CPU, and the highest for memory. The legend says it, and the peak of CPU has a mark of its own.
- **No recommendation:** the page has what is requested, the policy, the reason and what to do, and no tabs. `29-workload-no-recommendation`
- **No explanation stored yet:** "The next analysis will show the steps", instead of an empty chain.

## Savings

`11-savings` `12-savings-dark` `51-many-clusters-savings`

- **Saved and verified:** one large figure, and steps. Each step is one change that was verified, and their sum is the figure. *Changes* has the same sum. What made it worse stands beside it.
- **Still possible,** from now to recommended: requested, freed, added, recommended. In money, CPU or memory.
- **How well the sizes fit:** each workload is a dot. Across stands how many times its high use it asks for, up how much that is. A band shows what fits. So the largest waste is at the top right, and risk is at the left. Dots on the left are triangles.
- **Where:** namespaces and clusters as ranked lists. Each row opens Workloads with the filter, and the list adds up to the figure in the row. A restricted person gets only their namespaces. A workload in several clusters counts in each of them, with its part.
- **No prices:** CPU and memory, and *Add prices* as a link.

## Nodes

`13-nodes` `14-nodes-drawer` `15-nodes-dark`

- **What to fix:** the sum, each node with how full it is and what becomes of it, and the actions by what they free. Actions that only work together are one entry. A node counts once, so the entries add up.
- **The panel:** why, the change as a diff, the risk, and *Open a pull request* where [#177](https://github.com/sartorproj/sartor/pull/177) can write it.
- **Blockers that free nothing** have a list of their own, with the reason.
- **Other tabs:** *All nodes*, *GPUs*, and *Emptying* from #177: the plan goes through Changes like every approval, and the mode of a cluster is set here.

## Changes

`16-changes` `17-approval` `64-phone-approval`

- **Filters with counts:** waits for you, in progress, verified, made it worse.
- **Progress** in four steps: proposed, applied, watched, verified. It always has words too.
- **How:** a pull request, or the agent in running pods ([#176](https://github.com/sartorproj/sartor/pull/176)). *Automatic* stands there when a policy did it.
- **A change that made it worse** is history: its figures are grey, and it frees nothing.
- **Two workloads in one file** change together. Both are in the title, in the sums, in the gauges, in the diff and on the button.
- **A change:** the values next to what is used, what happens next, the diff. For CPU that is the use for 95% of the time, for memory the highest. Both are named.
- **What to check** lists every known risk before anything good: an alert that is firing, an autoscaler that would add pods earlier, another workload that changes too, with its values. The same list is on the workload's page, so nobody approves what another page warns about.
- **Deciding:** the bar stays in sight. If the values change, it says so and asks again. Without the right to approve, it says who can (`28-approval-not-allowed`). A request ends after 7 days, and the page says that Sartor asks again then.
- **An alert on the same workload:** the open change says to wait, in the list, on Home, in the panel and on its page.
- **Pause or stop** for a namespace or a cluster is a button with a preview of what it affects.

## Alerts

`19-alerts` `20-alert` `58-no-alert-source`

- **List:** alert, likely cause, fix, how long. Firing first.
- **Alert:** cause and fix, and what isn't known about the fix, then usage with changes, then logs and messages. What couldn't be looked at is named under the cause.
- **No fix from Sartor:** it says what to do instead, for example to go back a version, and which open change should wait (`27-alert-no-fix`).
- **Incidents:** from incident.io and PagerDuty. Reading them regularly adds when they were last read. It needs no new page.
- **Forwarding** of alerts with what Sartor found belongs to *Alert routes*, as another destination.

## Clusters

`22-clusters` `23-cluster-offline` `24-cluster-add`

- **List:** problems first, with CPU requested and recommended. Below, what works where, as long as there are few clusters.
- **Cluster:** what works there, and for what doesn't, the reason and a link to the documentation: recommendations, changes of running pods, nodes, emptying nodes, recording, logs.
- **Adding one** is the only page with commands, because it happens in another cluster. It waits and goes on by itself.

## Policies

`25-policies` `26-policy-new`

- **The order is on the page,** with one value of one workload as the example: defaults, then policies, then exceptions. The limits of all policies count together. Workloads that no policy matches are named below the list, because Sartor doesn't follow them.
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
