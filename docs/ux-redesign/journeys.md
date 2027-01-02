# Journeys

Back to the [overview](README.md).

## Who uses Sartor

The roles `viewer`, `operator`, `approver` and `admin`, rules for single namespaces, alert routes and approvals are in the product. They show that these people exist. How often each comes, and from where, is an **assumption**: there is no usage data.

| Person | Role | Comes from (assumed) | Wants to know |
|--------|------|----------------------|---------------|
| Platform engineer | `admin` or `operator` | The address itself, each week | What does it save, where is the rest, is it safe? |
| Service owner | `viewer` or `approver` in a namespace | A link in a pull request | Is my service the right size, and why? |
| Approver | `approver` | A message in chat | What exactly changes, and can it hurt? |
| On-call engineer | `viewer` or more | A link in an alert | What changed, and what do I do? |
| Admin who installs | `admin` | The terminal, once | How do I get from nothing to the first result? |

## What makes it hard today

Seen in the running UI with its mock data.

| Seen | Where |
|------|-------|
| The page is 4,848 px high and has about 1,850 words. Money is explained in three blocks before the first chart | Savings |
| It has a table of all 51 workloads, and so has Workloads. The columns differ | Savings, Workloads |
| A row expands into three clusters with ten facts each, and then links to a page with six tabs | Workloads |
| The result is in one tab, the usage in another, the events in a third | Workload |
| Each blocker has three to six sentences. The total of $701 is in a paragraph. "Nothing alone, only together with…" leaves the reader to work out the groups | Node blockers |
| Three names for what decides, and the order between them is on no page | Policies, Overrides, Fit Profiles |
| The page explains commands for a file, a Secret and a restart | Integrations, Settings |
| The state has a word and a colour, but no icon | Everywhere |

## The journeys

*Now* and *new* were measured by a script that clicks through the mock UI and the mockups, up to the place where the answer is. *Words* are all words on the pages on the way. The data differ: the mockups have 22 workloads, and the mock UI has 51. So compare words only roughly, and clicks exactly.

| Journey | Clicks now | new | Words now | new |
|---------|-----------:|----:|----------:|----:|
| 1. On-call: why does it fire, and is there a fix? | 1 | 0 | 798 | 331 |
| 2. Service owner: is it the right size? | 4 | 2 | 1,786 | 691 |
| 3. Service owner: how was it calculated? | 4 | 4 | 1,786 | 1,126 |
| 4. Approver: what changes? | 2 | 1 | 1,694 | 868 |
| 5. Platform: what saves most in a namespace? | 2 | 2 | 3,205 | 609 |
| 6. Platform: which fix frees a node? | 1 | 2 | 978 | 548 |
| 7. Platform: follow more workloads | 3 | 2 | 1,664 | 781 |
| 8. Admin: connect GitHub | 1, a read-only status | 2 and the form | 575 | 187 |
| 9. Admin: turn on sign-in | Not in the UI | 5 and the form | | 417 |

Journey 6 needs one click more. In exchange the list shows only what to do, and the panel has the change and the button for the pull request.

### 1. On-call engineer: an alert fires

| Step | Page | What it has to answer |
|------|------|-----------------------|
| Opens the link in the message, or Home | Alert (`20-alert`), or the same beside the list on Home (`01-home`) | Likely cause and fix, side by side, before anything else |
| Checks the cause | Same page | Usage, deploys and the alert on one axis |
| Decides | *Open pull request*, or what to do when it isn't about the size (`27-alert-no-fix`) | What the fix costs, and that an open change should wait |

**Fails today:** the cause starts halfway down the first screen, below the facts of the alert. The page is 1,940 px high.

### 2 and 3. Service owner: my service

| Step | Page | What it has to answer |
|------|------|-----------------------|
| Opens the link of a pull request, or searches | Workload (`07-workload`) | One sentence, and the new values |
| Doubts it | Same page, *Can you trust it?* | Confidence, OOM kills, throttling, autoscaler |
| Wants the arithmetic | *Calculation* (`09-workload-calculation`) | Each step, and who set it |

**Fails today:** the page opens on the timeline. The sentence that answers the question is in the second tab.

### 4. Approver

| Step | Page | What it has to answer |
|------|------|-----------------------|
| Home says that two wait | Home | Which ones |
| Reads one | Beside the list (`79-home-approval`), or its page (`17-approval`) | Old and new values next to the use at peak |
| Checks for surprises | Same page, *Before you decide* | An alert that is firing, an autoscaler that would act earlier, another workload that changes too |
| Approves | Bar at the bottom | That exactly these values are approved |

**Fails today:** in the list of changes, the name in a row opens the workload and not the change. Only the state leads to the page with the button. That page is 2,038 px high, with the values, their limits and the targets as text.

### 5. Platform engineer: where is the money?

Savings (`11-savings`), then a namespace in the ranked list, then Workloads with that namespace and cluster as the filter. Each number on Savings is such a link, and the list adds up to the same number.

**Fails today:** the tile filters a table further down on the same page, which the reader has to find.

### 6. Platform engineer: fewer nodes

Nodes (`13-nodes`) lists actions by what they free. A group that only works together is one action. The panel has the reason, the change and the risk.

**Fails today:** see above. Whether two blockers belong together is left to the reader.

### 7. Platform engineer: let Sartor follow more

**To follow** a workload means that a policy matches it. From then on, Sartor recommends a size.

Workloads, *Follow more* opens a policy for everything that isn't followed (`26-policy-new`). To choose single ones: *Not followed*, tick them, *Follow*. That is one click more for each. The form shows what changes before it is saved.

### 8 and 9. Admin: first run, integrations, sign-in

| Step | Page |
|------|------|
| Installs with Helm, reads the setup code in the cluster | [Getting started](../getting-started.md) |
| Enters the code | `30-setup-code` |
| Sees what is done and what is next | `31-onboarding` |
| Chooses workloads in one namespace | `26-policy-new` |
| Connects sign-in: draft, test, admins, on | `41` to `45` |
| Connects Git and alerts, each with a test | `35-connect-test-ok` |

**Fails today:** each step is a command, and some need a restart. Nothing shows that a client secret is wrong until the first person tries to sign in.

## Who sees what

| Case | What changes | Mockup |
|------|--------------|--------|
| One cluster | No choice of clusters, no cluster names, no list of clusters in Savings | |
| Many clusters | Problems first, lists that load more when they are scrolled, one row for a workload in several clusters | `50`, `51`, `52` |
| One namespace | No Nodes, Clusters, Policies or Settings. Totals say what they cover | `53`, `54` |
| No database | One line on Home. The pages say what they need it for | `55`, `56`, `57` |
| No alert source | The page offers to connect one | `58` |
| Nodes, or changes of running pods, not possible | The cluster's page says what is missing | `23-cluster-offline` |
| Thousands of workloads | The server filters, counts and sorts. The UI loads what is in sight | `50` |
| Phone | Lists instead of tables, the panel fills the screen | `60` to `65` |
