# Agents for more clusters

An agent connects a cluster to a Sartor server in another one. It sends the server what is in the cluster, and runs queries for metrics when the server can't reach them itself. The agent opens the connection, so the cluster needs no open port.

The server shows connected clusters in the [API v2](api-v2.md), with their state and problems, and [recommends](#recommendations) requests and limits for their workloads. It can also open the [pull requests](#pull-requests). Without an agent nothing changes: clusters whose metrics are in a central Prometheus work as described under [`target.cluster`](configuration.md#prometheusconfig).

## What the agent can do

| | |
|---|---|
| **Reads** | Workloads, the resources of [supported operators](target-kinds.md), HorizontalPodAutoscalers, VerticalPodAutoscalers, KEDA's ScaledObjects, quotas, LimitRanges, namespaces, Tailorings and FitProfiles. With [`--collect-nodes`](#nodes-and-pods) also nodes and pods, with [`--measure-pod-starts`](#start-times-of-pods) pods, with [`--collect-kargo`](#kargo) stages and promotions, and with [`--record-changes`](#recorded-changes) what changes. With [`--allow-pod-logs`](#logs-for-alerts) also logs of pods that an alert is about |
| **Never sends** | The values of environment variables, commands, arguments, Secrets and ConfigMaps. From variables and arguments it only sends the memory limit of a runtime, such as `-Xmx`. It can't read Secrets, except the one with its own certificate |
| **Writes** | The status of Tailorings, and with [`--forecast-bind-address`](#answering-keda-with-the-forecast) the forecasts, in ConfigMaps. The server can't make it change a workload. A forecast only has an effect where the ScaledObject has the trigger, which Sartor adds only over Git. KEDA then scales on it without Git, within the limits of that ScaledObject, and never to fewer pods than its other triggers ask for, unless somebody adds a formula (`scalingModifiers`). With [`--apply-namespaces`](#changes-of-running-pods) also the CPU and memory of pods, and with [`--drain-nodes`](#emptying-nodes) the cordon of nodes, and evictions |

With `--enable-oom-patching`, the agent also raises memory limits after OOM kills, as the controller does with the same flag. It decides that itself, and needs `config/agent/oom_role.yaml` for it.

### Nodes and pods

With `--collect-nodes`, the agent also sends what decides whether a node can be emptied. The server then shows [what keeps nodes from being removed](consolidation.md), and what they cost. It is off by default and needs a server that knows it. The agent reads these every 10 minutes and sends them as one snapshot, of which the server keeps the last one:

| Kind | What is sent |
|------|--------------|
| Pods that haven't finished | Name, owner, node, requests, priority, times, and what decides where they can run: node selectors, affinity, tolerations, spread constraints, host ports and the kinds of their volumes |
| Nodes | Name, allocatable resources, taints, state, and the labels that name the zone, the machine type and the node group, or that a pod selects by |
| PodDisruptionBudgets | Name, and how many pods they need and have |
| PersistentVolumeClaims, PersistentVolumes, CSINodes | Which volumes pods use, where those can be attached, and how many a node can have. Not where they are stored |
| Cluster Autoscaler | Its version, the flags that decide which nodes it removes, and the sizes of its node groups |
| Karpenter | Its version, and the disruption settings of its NodePools |

Environment variables, commands, arguments, images and the names of the Secrets and ConfigMaps that pods use are never sent. Of the annotations, only those are sent that tell Karpenter or the Cluster Autoscaler whether they may remove a pod or node. Labels of pods stay in the cluster too: the agent only sends which pods a rule applies to.

To turn it on, apply its permissions, and then add `--collect-nodes` to the arguments of the agent:

```bash
kubectl apply -f config/agent/nodes_role.yaml
```

Apply this file by itself: it has a Role in `kube-system`, which the kustomization would move. If the agent runs in another namespace than `sartor-agent`, change it in the file.

**Without some of the permissions,** the agent sends the rest, and the server lists the missing ones in `missingCollectors` of the cluster in the [API v2](api-v2.md). It can't send anything without `pods` and `nodes`. It looks for new permissions every 5 to 10 minutes, without a restart. If the Cluster Autoscaler has another namespace or `--status-config-map-name`, the Role must name that ConfigMap instead.

When it is turned off, the server deletes the snapshot and the report. A cluster with 10,000 pods and 500 nodes needs about 160 KiB in the database, and one with 150,000 pods and 5,000 nodes about 2.3 MiB. The report adds about 30 KiB for 500 nodes and 260 KiB for 5,000.

### Emptying nodes

With `--drain-nodes`, the server can ask the agent to [empty a node](consolidation.md#emptying-nodes), so that its autoscaler removes it. It only does that after an admin has turned it on for the cluster and a person has approved the plan for exactly that node and its pods. It is off by default, and without the flag the agent has neither the permissions nor the code that runs.

It needs [`--collect-nodes`](#nodes-and-pods), and these permissions, which let the agent patch nodes, evict pods, and use the Lease `sartor-consolidation` in `kube-system`. It can't delete a pod or a node:

```bash
kubectl apply -f config/agent/drain_role.yaml
```

Kubernetes can't limit the permission to the cordon, so the agent could change other fields of a node, such as labels and taints. It changes only `spec.unschedulable` and the label `sartor.sartorproj.io/drain`.

The agent never evicts itself. It knows its own pod by `POD_NAME`, or else by the name of its host, and refuses every node while it doesn't find that pod. Before you turn this off or uninstall the agent, [set the mode to `off`](consolidation.md#when-something-breaks), so that no node stays cordoned.

### Start times of pods

With `--measure-pod-starts`, the agent measures how long new pods take from their creation until they are ready, and which of them had to wait for a node. The [forecast of the load](configuration.md#forecasting-the-load) uses that to know how early pods have to start. It is off by default.

The agent measures Deployments and StatefulSets that a ScaledObject scales. Only pods that are added to running ones count, not those of a rollout. It sends the times of the last 50 starts of each workload, and nothing else about the pods. The server uses those of the last 30 days.

To turn it on, uncomment `pod_starts_role.yaml` in `config/agent/kustomization.yaml`, and add `--measure-pod-starts` to the arguments of the agent. The role lets it read all pods.

### Changes of running pods

With `--apply-namespaces`, the server can ask the agent to change the CPU and memory of pods without a change in Git. It only does that for workloads that [a policy](policies.md#changes-without-git) selects for it, after a person has approved the change or [by itself](policies.md#without-an-approval) where a policy allows that. It is off by default, needs a cluster that [can change running pods](#what-the-cluster-has-to-support), and only works in the namespaces that you name. The Deployment, StatefulSet or DaemonSet itself is never edited.

- **Running pods** are changed in place, without a restart: first one, and if it has run with the values for 10 minutes and is ready, the others in small groups. **Less memory** only comes with the next new pod, because a running one could be killed.
- **New pods** get the values from an admission policy inside Kubernetes. It also works while the agent is away. If something is wrong with it, pods start with the values of their workload. Where the cluster has no such policies, the agent changes each new pod soon after it has started.
- **If pods get worse,** the agent undoes the change by itself, without asking again. It looks for this as long as new pods get the values, also long after the change is done and when other changes came later:
  - A container runs out of memory, and the values gave it less than the workload does.
  - Pods restart or aren't ready within 72 hours after a change took something away.
  - Kubernetes rejects new pods because of the values, for example after somebody added a LimitRange or an admission policy. It doesn't undo the change when others are the reason: a webhook that fails, or a full quota although the pods don't ask for more than in the workload.
- **An undo** first brings back the values from before the change. If those are too small as well, the pods get the values of their workload. Running pods only get CPU and memory back, and never lose any. After 3 changes that had to be undone in 24 hours, the agent pauses all of them.
- **If the workload gets other values**, for example from Git, those win, and the change ends.

#### What the cluster has to support

The agent asks the API of the cluster, and looks again every time it connects. The version alone doesn't count, because both can be turned off:

| The API has | From Kubernetes | What the agent does |
|-------------|-----------------|---------------------|
| Neither | | Nothing. Changes that would be [automatic](policies.md#without-an-approval) go through Git as before, and for the others the workload says what is missing |
| `pods/resize` | 1.33 | Changes running pods, also new ones once they have started. Until then, for some seconds or while the agent is away for longer, they have the values of their workload |
| `pods/resize` and `MutatingAdmissionPolicy` in `admissionregistration.k8s.io/v1` | 1.36 | The same, and new pods start with the values |

Without an admission policy, what can't be changed in a running pod can't be applied at all: less memory, and values that need a restart. Those go to Git as before when the change is [automatic](policies.md#without-an-approval). Otherwise the workload says what is missing and why.

The agent counts a pod only when its status shows the new values, not when Kubernetes has accepted them. If the kubelet says that the values never fit on the node (`Infeasible`), or puts them off (`Deferred`) for more than 10 seconds, the agent takes them back, and tries again every 30 minutes. That ends too: a change that not even one pod could try has failed after an hour, and new pods don't get it. The message says why, for example that the node has no room for more. If that is the fault of nodes or of Kubernetes, the reason is `ResizeNotPossible`, and [Git gets the values](policies.md#without-an-approval) if the change was automatic. With very many pods, not all can be asked within that hour, so there is no such pull request then either. Time in which changes are paused or stopped, or wait for others, doesn't count towards the hour. A rollout does. One that only misses some pods has failed after 24 hours. It says how many pods have the values and why the others don't. Changes that somebody approved go on trying where new pods get the values from an admission policy.

The first pod has to run with the values for 10 minutes while the agent watches. An agent that starts again, for example after an update, begins to count anew, so new pods and the pull request can get the values up to 10 minutes later.

#### Turn it on

Set your namespaces in both files and apply them. Then add the same namespaces to the arguments of the agent, such as `--apply-namespaces=shop,checkout`:

```bash
kubectl apply -f config/agent/apply_policy.yaml
kubectl apply -f config/agent/apply_role.yaml
```

Without `MutatingAdmissionPolicy`, leave out the first file. The cluster would refuse it.

The agent may not change the policy, so it can't give itself more namespaces. It refuses changes while the policy or a permission is missing or different, but still undoes what it can. It never changes pods in its own namespace or in `kube-*`.

| Flag | Default | Description |
|------|---------|-------------|
| `--apply-namespaces` | | The namespaces, separated by commas |
| `--apply-max-decrease-percent` | `50` | How much less one change can give a container, from `0` to `90` |
| `--apply-floor` | `cpu=10m,memory=32Mi` | The least a change can give a container |
| `--apply-ceiling` | | The most a change can give a container, such as `cpu=8,memory=32Gi` |

The agent checks these limits itself, whatever the server says. It tells the server about them when it connects, so that nobody has to approve a change that the agent refuses. It also never changes the QoS class of a running pod, and Sartor applies nothing automatically that gives new pods another one. It also never adds a limit to a container that has none, and never removes one. It can't check whether somebody has approved a change: it has to trust the server for that. So only name namespaces in which you would accept wrong values within these limits.

If you start the agent again with stricter limits, they also count for changes that haven't begun: those end with the reason `AgentLimits`. A change that has begun goes on until somebody undoes it.

**See what was changed.** Each namespace has one `AppliedResources` with the name `applied`. It has the phase of every change, and under `notices` why pods don't have the values yet:

```bash
kubectl get appliedresources applied -n shop -o yaml
```

**Stop at once,** also when the agent or the server is away. While the server is there, you can [do it with the API](policies.md#changes-without-git) as well. New pods get the values of their workload again, and the agent changes nothing any more, so it doesn't undo anything either. Running pods stay as they are:

```bash
kubectl patch appliedresources applied -n shop --type merge -p '{"stopped":true,"stoppedBy":null}'
```

Only `kubectl` can end a stop that was made this way: the same command with `"stopped":false`. To turn everything off, first stop it, and then delete the policy, its binding and the permissions, and remove the flag. Until the policy is deleted, new pods can still get values of earlier changes, also from an agent without the flag. That is why the server keeps showing what the agent reported last.

**Room on the nodes.** To see if a node has room for more, the agent has to list the nodes and the pods of all namespaces. That permission is in `config/agent/nodes_role.yaml`. Without it, the notice `NodesNotReadable` says what doesn't happen:

- Up to Kubernetes 1.37, the agent tries. If there is no room, it takes the new values back from the pod.
- From 1.38 on, Kubernetes can evict other pods to make room, so running pods don't get higher requests. No pod can try such a change then, so new pods don't get it either, and it fails after an hour. Give the agent the permission.

When a node has no room, the notice is `NoRoom`. The agent tries again every 30 minutes.

**Values that need a restart**, for example because the container has `resizePolicy: RestartContainer`, come with the next new pod. **It changes nothing** for pods on Windows or with resources for the whole pod, for workloads with a VerticalPodAutoscaler that changes them, and where [an annotation](policies.md#who-may-write-to-git) stops writes. A quota or LimitRange that the values don't fit stops the change before it begins.

If one of these is only added while a change is on its way, the change is held up, and the notice says why. No more running pods are changed. Those that were changed already keep their values, and new pods still get them, until somebody undoes the change.

**Only what was approved is set.** A change names all values that pods get, also those that stay and those that a LimitRange adds. The agent refuses one that leaves a value out.

With `--enable-oom-patching`, the agent doesn't raise the memory limit in a workload whose pods get other values this way.

### Answering KEDA with the forecast

With `--forecast-bind-address`, the agent answers KEDA with the [forecast of the load](configuration.md#scaling-on-the-forecast) for workloads with `forecast: write`. The server sends each forecast once; the agent keeps them in ConfigMaps, so a restart answers from the last ones, which are up to an hour old when only the numbers have changed since, and every replica of the agent answers, while only one writes. An answer is always `200`, with 1 pod when there is no usable forecast, so that the other triggers still scale down. It is never 0, because KEDA would stop all pods of a ScaledObject with a minimum of 0. If two ScaledObjects read the same forecast, for example in two namespaces with the same file, both get 1 pod (`ReadByAnother`). An agent whose clock is wrong by more than 15 minutes answers 1 pod too. After the API server of the cluster was away, the agent answers again within about 5 minutes, because Kubernetes restarts it only then. While the agent is away, KEDA 2.14 to 2.16 adds pods but removes none, because Sartor adds [no fallback](configuration.md#scaling-on-the-forecast) there. It is off by default.

To turn it on, uncomment `forecast.yaml` in `config/agent/kustomization.yaml`, which holds the permissions for the ConfigMaps and the service that KEDA reads from, and add `--forecast-bind-address=:8082` to the arguments of the agent. If the service has another address than the agent's default, set `--forecast-address` to it as well. KEDA has to reach the service, so a NetworkPolicy between them must allow it from the pods of `keda-operator` in their namespace, `keda` by default. KEDA's other pods don't need it. The answers aren't secret but have no authentication, and use plain HTTP: in a service mesh with strict mTLS, port 8082 needs an exception, or KEDA has to be in the mesh.

### Kargo

With `--collect-kargo`, the agent in the cluster of [Kargo](https://docs.kargo.io) also sends its stages and promotions, so that the server can show what was promoted next to its own changes, in `/promotion-stages` and `/promotions` of the [API v2](api-v2.md). It is off by default. Sartor never starts, approves or changes a promotion.

| What | What is sent |
|------|--------------|
| Stages | Health, the freight in them, and the names of the last and the current promotion |
| Promotions | Stage, phase, message, times and freight, and whether one waits for its pull request to be merged |
| Their steps | Only which files in Git they change, whether they replace them, the names of the settings with `resources`, `limits` or `requests` that they set, and which Applications of Argo CD they update. Everything else in a step stays in the cluster, such as variables and headers |

Credentials are removed from addresses, and what looks like a secret from messages. Who started or stopped a promotion or wrote a commit isn't sent either, and neither are labels. Of a shard, only that there is one is sent. Freight that nobody promoted isn't read.

To turn it on, apply its permissions, and then add `--collect-kargo` to the arguments of the agent:

```bash
kubectl apply -f config/agent/kargo_role.yaml
```

It can only read `stages` and `promotions`. When it is turned off, the server deletes what it had.

**Which workloads a stage or promotion changes** comes from the Applications of Argo CD that its steps update, in all clusters with an agent, if Argo CD tracks resources by annotation. Without any, it comes from the files: a workload belongs to the stage if `spec.writeBack` of its Tailoring is in a path that the stage writes to. Sartor doesn't guess, so a workload is left out in these cases:

- **Several Argo CDs:** the agents see Argo CD in more than one cluster, or in several namespaces of one cluster and the workload doesn't say which one it is from. Applications with the same name that deploy to different clusters count too. An Argo CD in a cluster without an agent isn't seen
- **Shards:** the stage has a `spec.shard`. Its controller can use another Argo CD, and nothing in Kargo tells which
- **Another namespace:** an Application isn't in the namespace of Argo CD, and no agent has sent workloads of it. The namespace of Argo CD is the one with its workloads, or `argocd` if no agent sees any
- **Steps that may change nothing:** a step has a condition, or adds files to a folder without clearing it first
- **Labels:** they select the Applications. For a stage, those of its last promotion count
- **The default branch:** only one of Kargo and Sartor names a branch. Set `branch` in the steps of Kargo and `prSettings.baseBranch` of the Atelier or `spec.writeBack.branch`, so that Sartor can compare them

`incomplete` of a stage or promotion says that something can be missing. Beside these cases, that is so with:

- More than 100 files or Applications
- A repository, branch or path that only Kargo knows
- A step that Sartor doesn't know, an `http` step that isn't a `GET`, or one that starts a workflow
- A push without a pull request in the steps, to a branch that only this promotion has
- A stage with a PromotionTask. Sartor doesn't read tasks, and only knows their steps from the last promotion
- Something that the caller can't see

A filter for workloads only finds what is certain.

**Who sees a stage or promotion:** callers whose role reaches its project, which is a namespace in the cluster of Kargo, and at least one of its workloads. Other workloads are left out of it. One without known workloads is only shown to those who see everything. The freight is always shown whole, because it belongs to the project.

**Who sees the files of a stage:** those who see everything, and those who see the whole cluster of Kargo and the whole clusters of all that the stage changes, if Sartor knows all of it. A role for some namespaces is never enough. **The message of a promotion** is free text of Kargo and its tools, which can name anything. Only those who see everything get it, and others get a text that says so.

**When Kargo and Sartor write to the same file,** most promotions do no harm: they change the image or the version of a chart in the newest commit. Sartor warns only if it is sure that a step replaces the file or sets the same `resources` in it. The warning is in `status.gitOps` of the Tailoring and in the pull request. It doesn't name the stage, because not everybody who reads it may see that. `/promotion-stages` has the names. A step that replaces the file of the ScaledObject also takes out the trigger for the forecast. To Sartor, that looks as if somebody took it out by hand, so it doesn't add it again. Put the trigger where Kargo takes the file from. Let `spec.writeBack` name that file too, or change and remove the trigger there by hand; otherwise the next promotion undoes what Sartor changes.

If Sartor can't tell, `status.gitOps.note` says that it is unknown. Examples are a step of your own, a step with a condition, `copy` or `helm-template` into a folder that isn't cleared before, a branch that only one side names, and a value below `resources` in a manifest or in a list, where only the file tells which container it is for. A setting is only compared if its name has `resources`, `limits` or `requests` in it.

It works with Kargo 1.x and doesn't need its events.

### Recorded changes

With `--record-changes`, the agent records what changes in the cluster, whoever changes it. It is off by default. The [API v2](api-v2.md) has it under `/cluster-changes`.

| What | What is sent |
|------|--------------|
| Rollouts | Images, revision, replicas, and whether it was completed or took too long |
| Settings of workloads, HorizontalPodAutoscalers and ScaledObjects | Values before and after of images, replicas, requests, limits, the numbers of probes, the update strategy, and the bounds and targets of autoscalers. Of everything else only which field changed |
| Warnings of Kubernetes | Those about pods, workloads, autoscalers and nodes: reason, message and how often. The same within 5 minutes is one record. Of messages about probes, hooks, failed starts and mounts, only the known parts are sent: what failed, the exit code, the time limit, and common causes such as `connection refused`. They end with `(details left out)`. From all others, what looks like a credential, an email address or a card number is removed. They are cut to 512 bytes |
| Memory that the agent raised after an OOM kill | Before and after |
| Nodes | When one came, went, was cordoned, or has a problem |
| ConfigMaps, only with `--record-config` | Name, and which keys changed. Never a value. Those in which the agent keeps the [forecasts](#answering-keda-with-the-forecast) are left out |

Values of environment variables, commands, their arguments and their output are never sent, also not from warnings of Kubernetes. The exception is text that an admission policy or a webhook writes into a warning itself, such as why it refused something: the agent can't tell what of it is a value, so it can be sent unless it looks like a credential. The agent never reads Secrets. A warning can have the name of one, such as when it doesn't exist. Only who can see the namespace, or the whole cluster for nodes, gets it from the API. When a workload uses another Secret, that is a changed field of the workload. Who changed something is the name of the program, such as `argocd-controller`, and never a person.

To turn it on, apply the permissions, and then add `--record-changes` to the arguments of the agent, and `--record-config` if you want that too:

```bash
kubectl apply -f config/agent/recorder_role.yaml
kubectl apply -f config/agent/config_role.yaml # only for --record-config
```

Kubernetes has no permission for only the names of keys, so with `config_role.yaml` the agent can read the content of all ConfigMaps.

**Memory.** With 5,000 workloads and 5,000 ConfigMaps, the agent needed 150 MiB when idle and up to 185 MiB after a start with both switches, and 84 and 90 MiB without. For clusters with clearly more workloads, raise its limit from 256 MiB to 512 MiB.

The content of ConfigMaps doesn't stay in memory: the agent reads them 10 at a time, and keeps a hash of each key. Of ConfigMaps with more than 2,000 keys, or above 200,000 keys in the cluster, it only keeps one hash. Then it records that such a ConfigMap changed, but not which key. In a cluster with nothing else, the most that the agent needed was:

| ConfigMaps | Kubernetes 1.33 | Kubernetes 1.37 | Without `--record-config` |
|------------|-----------------|-----------------|---------------------------|
| 1,000 of 60 KB | 54 MiB | 60 MiB | 50 MiB |
| 250 of 500 KB | 85 MiB | 68 MiB | 50 MiB |
| 300 of 1 MB, the largest that Kubernetes allows | 107 MiB | 78 MiB | 50 MiB |

**Gaps.** An empty list doesn't mean that nothing happened. `gaps` in the answer has the times in which something can be missing, and why. If only some types of changes can be missing, `types` names them.

| Reason | Meaning |
|--------|---------|
| `off` | Recording is turned off, or only that of ConfigMaps |
| `noAgent`, `agentTooOld` | The cluster has no agent, or one that can't record |
| `agentAway` | The agent didn't run, or hasn't been heard for 3 minutes. If it only lost its connection, it sends what it recorded when it is back, and the gap is gone. If it stopped before it had sent everything, there is one more from the first change that is missing, with its `types` |
| `watchFailed` | The agent ran, but got no changes from Kubernetes for some time. For warnings, only after 30 minutes, because Kubernetes keeps them for an hour |
| `forbidden` | The agent lacks the permission |
| `bufferFull` | The agent was away from the server for so long that it had to drop some. It keeps 5,000 changes or 8 MiB, and drops warnings of Kubernetes first |
| `refused` | The database couldn't store them, for example because a name is far too long |
| `expired` | Too old, or too many. `types` names what was deleted because there was too much |

After a start, the agent finds the rollouts it missed by the ReplicaSets and ControllerRevisions that they left, for up to 7 days. They have `backfilled`, and the time stays a gap: other changes leave nothing behind, and neither does a workload that is gone.

Somebody who goes back to an earlier revision gives it a new number, but Kubernetes keeps the time when it was made first. Such a rollout has the time of the one before it, and its message says that only the order is known. If the one before it was before the time that the agent looks at, it isn't found. A rollout during a broken watch of which nothing is left has the time when the watch broke, with the same message.

The server keeps changes for 30 days, and at most 200,000 for each cluster. Then it deletes the oldest warnings of Kubernetes first, and rollouts last. Pods that are evicted through the API, for example by `kubectl drain`, aren't recorded, because Kubernetes doesn't warn about them. The cordoned node is.

### Logs for alerts

With `--allow-pod-logs`, the server can read the last lines that the containers of a workload wrote around the start of an alert, also those from before the last restart. It is off by default. The [API v2](api-v2.md) has them under `/alerts/{alert}/logs`. What the agent can't read can come from [another service](#logs-from-other-services), if one is connected.

**Logs can have secrets and personal data in them, and removing those is only best effort.** So decide first who may read logs, and in which namespaces: leave out those whose programs log secrets, or data of your customers. The agent then removes what it recognizes before anything leaves the cluster, and replaces it with `REDACTED`: values with a name such as `password`, `api_key` or `session_id`, authorization headers, cookies, passwords in addresses, private keys, JWTs, keys of cloud providers and other services, email addresses, IBANs and card numbers. When in doubt it removes more, so a harmless value can be missing too.

It leaves out a line, and says so in its place, when the line

- is binary, has no end, is longer than 32 KiB, or has control characters that make it unclear
- is in a private key. When the end of the key is missing, that is every line after its beginning
- follows one that ends with the name of a secret, such as `password: |`
- may be the rest of a line that the container runtime cut, because it follows a line of more than 8 KiB and begins with something else

It doesn't find, among others:

- names of people, postal addresses, phone numbers, customer numbers and IP addresses
- a password without a name in front of it, such as one in a sentence, in the path of an address, or after `mysql -p`
- a secret in the query of an address without `https://`, such as in an access log, when its name says nothing. `code`, `sig` and names such as `token` are known
- a secret in a format of your own, or one that is encoded, for example in base64
- a secret on another line than its name, when a program puts each line into JSON or other lines come in between
- the rest of a line of more than 8 KiB, when several other lines come before it or the log file was rotated there

**Choose the namespaces, apply the permission for them, and then add the flags to the arguments of the agent.** Some namespaces are the better choice. With a list, `--allow-pod-logs --pod-log-namespaces=shop,bank`, apply this for each of them:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: sartor-agent-logs
  namespace: shop
rules:
- apiGroups: [""]
  resources: [pods/log]
  verbs: [get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: sartor-agent-logs
  namespace: shop
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: sartor-agent-logs
subjects:
- kind: ServiceAccount
  name: sartor-agent
  namespace: sartor-agent
```

For all namespaces, also those of the cluster itself, use `--allow-pod-logs` alone and apply `config/agent/logs_role.yaml` instead:

```bash
kubectl apply -f config/agent/logs_role.yaml
```

**To go back** from all namespaces to a list, apply the Roles above, set `--pod-log-namespaces`, and delete the permission for all. Without the last step the server gets no more than the list allows, but the token of the agent can still read every log:

```bash
kubectl delete -f config/agent/logs_role.yaml
```

To turn it off, remove both flags and delete what you applied: `logs_role.yaml`, or the Role and the RoleBinding `sartor-agent-logs` in each namespace. The logs that the server already has stay readable until they are 7 days old. Nobody can delete them earlier over the API, so if you find a secret in one, replace the secret.

**What is read.** The server asks once, when an alert about a known workload fires, for the 20 minutes before and up to 10 minutes after its start. Nobody can choose a pod over the API. It reads at most 3 pods, 200 lines and 64 KiB for an alert. The pods are those in the labels of the alert if their names fit the workload. Without them it takes those that the agent sent with `--record-changes` or `--collect-nodes`.

**What the agent enforces.** It can't know which alerts there are, so a server that somebody else controls could ask for any pod in the allowed namespaces. These limits are in the agent, whatever the server asks for: only the namespaces of the list, a time of at most 30 minutes that began in the last 24 hours, 200 lines and 64 KiB for each container, 2 KiB for each line, 20 seconds, 2 at a time, and 30 in a minute after the first 120. It reads at most 8 MiB of a log at once and cleans at most the last 256 KiB of what it read, so that a container that floods its log can't keep the agent busy until nothing comes back. When 8 MiB don't reach the start of the alert, it reads the log once more, from 2 minutes before the start. That counts as another read. When this doesn't reach the start either, the lines are from before the alert, `status` is `partial`, `message` names the container, and it has `beforeStart` in the API. It also stops cleaning when most of the 20 seconds are over. When it leaves lines out for that, `truncated` is true for that container. Each one is in the log of the agent, without what was read.

**Who can read them.** Only those with the role `operator`, `approver` or `admin` for the cluster, and each time is an [audit event](webhooks.md#audit-events). If the users of a UI share a key with such a role, all of them can. Logs are never in messages, in the audit events or in the log of the server.

**How long.** The server encrypts them with [`SARTOR_ENCRYPTION_KEY`](webhooks.md#setup) and deletes them after 7 days. Without the key it stores nothing and reads them when somebody asks, which only works while the alert is firing. Then it keeps them in memory for 30 seconds, so that those who reload don't read them in the cluster again. When an alert turns out to be about another workload, its logs are deleted at once, and those of the other workload are read if the alert began less than 6 hours ago.

When something is missing, `status` and `message` in the answer say why:

| Status | Meaning |
|--------|---------|
| `ready` | It is complete. `message` names containers that wrote nothing in this time, or haven't started again after a restart |
| `partial` | `message` says what is missing. A container can have no log yet because it hasn't started, or write so much that all its lines are from before the alert. Logs that were read earlier than the rest are also deleted earlier |
| `pending` | The server hasn't asked yet |
| `off` | The agent has no `--allow-pod-logs`, or the namespace isn't in its list. No [other service](#logs-from-other-services) had the logs either, if one is connected. That is also so for the next three |
| `notAllowed` | The agent lacks the permission |
| `gone` | The pod was deleted before its log could be read, or the logs are older than 7 days. If the alert doesn't name the pod, the server looks for one that came after it: every minute at first, and every 10 minutes from 10 minutes to an hour after the alert began |
| `unavailable` | The agent isn't connected, or Kubernetes didn't answer. The server tries again for an hour |
| `agentTooOld` | The agent needs a newer version |
| `notRecorded` | The alert ended before its logs were read, or began more than 6 hours before |
| `notSupported`, `noWorkload` | There is no agent, or it isn't known which pod or workload the alert is about. For a pod, the server looks again every minute until an hour after the alert began, because that of a new workload isn't known at once. What was read before stays |

After `off` or `notAllowed` is fixed, the server tries again within 10 minutes for alerts that began less than 6 hours ago.

#### Logs from other services

If [Datadog](datadog.md#logs), [Loki](loki.md) or [ClickHouse](clickhouse-logs.md) is connected for logs, the server asks it for what the agent can't read:

- The cluster has no agent, or its agent is too old, hasn't connected yet, or has been away for more than 5 minutes. Without an agent, Sartor only knows the workloads with a [Tailoring](configuration.md), and only alerts about those have logs.
- Reading logs is off in the agent, or it lacks the permission.
- The pod or the container is gone.

**`--allow-pod-logs` and `--pod-log-namespaces` only limit the agent.** A connected service is also asked for namespaces that aren't in the list. If the logs of a namespace must not be in Sartor, don't let the login for the service read them, or don't connect it.

A service isn't asked while the agent can read the logs, and not for short problems such as an answer of Kubernetes that is late. If there are several services, the order is ClickHouse, Datadog, Loki, and the first one with lines of a container counts.

The rest is as for logs from the agent: the same time, 3 pods, 200 lines and 64 KiB for an alert, the same replacement of secrets, encryption, 7 days, and roles. The secrets are removed in the server, and not in the cluster. `source` in the API and **Read from** in the UI say where each log comes from. These are different:

- Services don't tell which lines are from before a restart, so `previous` is always false.
- If neither the alert nor the agent names the containers, those with lines are shown, up to 5 in a pod. Lines that don't say their container have `(unknown)` there.
- Lines arrive there with a delay. Logs that were read in the first 2 minutes after the start of an alert are read once more after that.
- If a service is down, `message` says it, and the server asks again every minute for an hour. If no service has lines of a pod, the server asks again every 10 minutes in the first hour.

## Prepare the server

The server needs a [database](database.md) and a certificate authority, which signs its own certificate and those of the agents.

```bash
mkdir agent-ca
server agent-ca create --dir agent-ca
kubectl create secret tls sartor-agent-ca -n sartor-system \
  --cert=agent-ca/tls.crt --key=agent-ca/tls.key
```

`create` prints the hash of the authority, which agents need to register. `server agent-ca hash --dir DIR` prints it again. Keep a copy of the files in a safe place: without them, every agent needs a new token. In a cluster, `server agent-ca create --secret NAMESPACE/NAME` writes them directly to a Secret. It can be repeated and never replaces an authority.

Mount the Secret, and start the server with:

| Flag | Default | Description |
|------|---------|-------------|
| `--agent-ca-dir` | | The directory with `tls.crt` and `tls.key`. Without it, no agent can connect |
| `--agent-addr` | `:8443` | The address for direct connections, or empty for none |
| `--agent-server-addresses` | | The addresses of the server for agents, separated by commas. They are only for the commands that `POST /clusters` of the API v2 returns |

**From then on, every request to the API needs an [API key](database.md#api-keys),** also when there were none before. Give the UI one first.

Agents can reach the server in two ways. An agent tries the addresses in `--server` in their order:

| Address | For |
|---------|-----|
| `grpcs://sartor.example.com:8443` | A direct connection to `--agent-addr`, for example through a load balancer for TCP. A proxy must pass TLS through |
| `wss://sartor.example.com` | WebSocket to the port of the API, for an Ingress or proxy that ends TLS. The agent and the server have another TLS connection inside, so the proxy sees neither tokens nor data |

A proxy for `wss` must allow WebSocket on `/agent/connect` and must not cut connections that are quiet for less than a minute. If its certificate isn't from a public authority, give the agent `--server-ca-file`.

## Connect a cluster

1. Create the cluster and a token. Run this where the database can be reached, for example in the pod of the server:

```bash
kubectl exec -n sartor-system deploy/sartor-server -- /server clusters create shop
kubectl exec -n sartor-system deploy/sartor-server -- /server clusters token shop
```

   A new name has at most 63 lower case letters, digits, `-` and `.`. A cluster that Sartor already knows, for example from `spec.target.cluster` of a Tailoring, keeps its name, whatever that is. When your metrics have a [cluster label](configuration.md#prometheusconfig), use its value as the name, or set it with `server clusters metrics NAME --label VALUE`.

   `POST /clusters` of the [API v2](api-v2.md) does both, and returns the commands for the next steps. It needs a key with the role `admin` for all clusters.

2. In the other cluster, store the token and the hash for the agent:

```bash
kubectl create namespace sartor-agent
kubectl create secret generic sartor-agent-token -n sartor-agent \
  --from-literal=token="$TOKEN" --from-literal=ca-hash="$CA_HASH"
```

3. Set `--server` in `config/agent/agent.yaml` and install the agent:

```bash
kubectl apply --server-side -k config/agent
```

The server lists the cluster as `connected` after a few seconds:

```bash
kubectl exec -n sartor-system deploy/sartor-server -- /server clusters list
```

**The token** works once, for one cluster, and for an hour. `--expires-in` allows up to 7 days (`168h`), for example when Argo CD installs the agent later. The agent exchanges it for a certificate, which it keeps in the Secret `sartor-agent-identity`. After that the token is worthless and can be deleted.

**The certificate** is valid for 90 days. The agent renews it after 30, so it can be away for about 60 days before it needs a new token.

### All in one step

`server clusters setup` creates a cluster and writes the token and the hash directly to a Secret. It is for an agent in the cluster of the server, and for scripts:

```bash
server clusters setup local --ca-dir /etc/sartor/agent-ca --token-secret sartor-agent/sartor-agent-token
```

It waits for the database, and can be repeated: it changes nothing if the cluster is registered or was revoked, or if the Secret has a token that can still be used. It needs the permissions `get` and `create` for Secrets, or `get` and `update` if the Secret exists. `--ca-dir` only needs `tls.crt`.

## Recommendations

With `--enable-analysis`, the server analyzes the Tailorings of all clusters with an agent, as the controller does in its own cluster, and the [workloads that a policy selects](policies.md#workloads-without-a-tailoring). It also needs an [Atelier](configuration.md) in the cluster the server runs in, which is where the settings for all clusters are.

| Flag | Default | Description |
|------|---------|-------------|
| `--enable-analysis` | `false` | Analyze the clusters with an agent. Needs `--agent-ca-dir` |
| `--analysis-interval` | `6h` | The least time between two analyses of a Tailoring, which also pick up its changes. New ones are analyzed within 10 minutes |
| `--auto-discover` | `false` | Also scan these clusters for workloads without a Tailoring, and `--auto-discover-interval` says how often. The results are in the API v2 under `/discovery` |

Results are kept in the database. The agent writes the recommended values to `status.summary` of the Tailoring. [Policies and overrides](policies.md) can change the settings of many workloads at once. **Without `--enable-git-writeback` the server only recommends:** it never writes to Git or asks an agent for a change, and `applicable` of their recommendations is `false` with the reason `recommendOnly`.

**Metrics** come from the backend of the agent if it has `--prometheus-url` or [`--clickhouse-config`](#clickhouse), or else from the central one in the Atelier, which must have a [cluster label](configuration.md#prometheusconfig). To choose one, or if the label has another value than the name of the cluster:

```bash
server clusters metrics shop --source central --label shop-production
```

If the usage can't be read, or the central metrics have none for the label, the cluster has the problem `metricsUnavailable`. Central metrics are checked every 10 minutes, and every minute while something is wrong.

**The cluster of the server** can have an agent too. It is then analyzed like the others, and the API and MCP show the results from the database. That starts once no controller runs there any more.

**If the servers can't keep up** with `--analysis-interval`, `/server-info` of the API v2 has the problem `analysesLate`, and the log says so when it begins and ends. That is when an analysis has been due for more than a tenth of the interval, and at least 2 minutes. Set a longer interval or run more replicas. New and edited Tailorings are analyzed first even then.

An analysis needs a connected agent and all of its objects. While the agent is away, the last recommendation stays, and the analysis follows when it is back.

## Pull requests

With `--enable-git-writeback`, the server opens and updates pull requests for the clusters it analyzes, as the controller does with the same flag.

| Flag | Default | Description |
|------|---------|-------------|
| `--enable-git-writeback` | `false` | Allow changes of any kind: pull requests, and also [changes without Git](policies.md#changes-without-git), which need this flag but no Git provider. Needs `--enable-analysis` |
| `--pr-check-interval` | `5m` | How often the state of an open pull request is checked, at least `1m` |

The provider, its token and `prSettings` come from the [Atelier](configuration.md) in the cluster of the server, whose Secret the server must be able to read. The repository and the file come from the Tailoring, or for a [workload without one](policies.md#workloads-without-a-tailoring) from its override. Agents know nothing about Git.

- **The branch** is `sartor/<cluster>_<namespace>_<kind>_<name>`, where `sartor/` is `prSettings.branchPrefix`. In a cluster that had a controller it [stays the old one](#changing-from-a-controller-to-the-server). If a name is too long or has other characters than lower case letters, digits, `-` and `.`, it ends with a hash. The title and the text name the cluster, so several clusters can share a repository.
- **One pull request for each workload.** If several Tailorings select it, only one counts: the one in the cluster of the workload, or else the oldest. The others have the reason `Superseded` in their `Ready` condition.
- **Who may stop it.** [Policies, overrides and annotations](policies.md#who-may-write-to-git), `spec.paused`, and the label `sartor-ignore` on a closed pull request.
- **The state** of each one is in the API v2 under `/changes`: `proposed`, `opened`, `merged`, `rolledOut`, and then `verified`, `regressed` or `inconclusive`. One of only the [trigger for the forecast](api-reference.md#the-trigger-of-the-forecast) has no sizes to verify and ends with `rolledOut`; `trigger.result` says whether KEDA reads it. A `proposed` one waits, and `waitingFor` says for what. The server judges a change by the pods in the cluster, not by the merge.
- **While the agent is away**, nothing new is written for its cluster. Merged and closed pull requests are still noticed.
- **While the database is away**, nothing is written at all.
- **If a server is killed while it writes**, the next analysis asks Git what became of it, also when nothing may be written any more. A pull request that was opened keeps the id of the `proposed` change. Until Git answers, the change stays `proposed`.
- **A `proposed` change that is no longer wanted** becomes `withdrawn`, with the reason. If the workload needs a change again later, that is a new one with its own id.
- **Limits of the Git provider** count for all clusters and replicas together. When it refuses because of too many requests, nothing is asked until the time it names, but for an hour at most. If it then still refuses, the server waits again. Afterwards the workloads go on within five minutes, not all at once.
- **If a Tailoring is deleted** while its pull request is open, the pull request stays as it is. Sartor only goes on with it when a [policy](policies.md#workloads-without-a-tailoring) selects the workload, or when there is another Tailoring for it.
- **If you rename a Tailoring**, or replace it with another one for the same workload, the new one takes over the history, the cooldown and the open pull request. It doesn't matter which of the two you do first, and it happens within seconds.

### Changing from a controller to the server

Follow the [steps for the move](#move-from-the-controller-to-the-server), first without `--enable-git-writeback`. Look at the recommendations and for the reason `Superseded`, and then add the flag. Open pull requests don't have to be merged or closed before:

- **What the controller opened** goes on. The server updates it on its old branch, `/changes` shows it with the same id as before, and it is followed until it is merged or closed.
- **What was closed with `sartor-ignore`,** and cooldowns, count as before.
- **Before the first write** for a Tailoring, the server compares what it knows with Git. If it finds a pull request that the status didn't mention, or another state, it writes nothing in this analysis. It says `PullRequestFound`, and analyzes again at once with that.

**The branch stays the old one** in a cluster that had a controller, `sartor/<namespace>/<name>`, also for later pull requests. So you can go back.

**Clusters that share names.** Old branches don't name the cluster. If Tailorings with the same name in several clusters use the same repository, new pull requests get the branch with the cluster, and the server only takes over a pull request that is in the status of the Tailoring. A cluster that finds another one on the old branch waits with `controllerPullRequest` until that is merged or closed, or until the cluster it belongs to has updated it.

**A pull request stays unknown** as long as it isn't in the status that the controller left and nothing is to be written for the workload, for example because it is only recommended. It isn't in `/changes` then. The same is true if it is on a branch with an earlier `branchPrefix`.

## Flags of the agent

| Flag | Default | Description |
|------|---------|-------------|
| `--server` | | The addresses of the server, separated by commas. Required |
| `--server-ca-hash`, `--server-ca-hash-file` | `/var/run/secrets/sartor-agent/ca-hash` (file) | The hash of the server's authority. Only used to register |
| `--token-file` | `/var/run/secrets/sartor-agent/token` | The token. It can appear later: the agent looks every 5 seconds |
| `--server-ca-file` | those of the system | Authorities for the certificate of a `wss://` address |
| `--identity-secret` | `sartor-agent-identity` | Where the agent keeps its certificate and key, and what tells it that the database was [restored from a backup](database.md) |
| `--prometheus-url` | | A Prometheus-compatible API that the server queries through the agent |
| `--prometheus-credentials-dir` | | A directory with `username` and `password`, or `token`. They never leave the cluster |
| `--prometheus-insecure-skip-verify` | `false` | Don't verify the certificate of `--prometheus-url` |
| `--clickhouse-config` | | A file about a [ClickHouse](#clickhouse) that the server queries through the agent, instead of `--prometheus-url` |
| `--clickhouse-credentials-dir` | | A directory with `username` and `password`. They never leave the cluster |
| `--target-kinds-config` | | [Your own target kinds](target-kinds.md). Add them to the permissions of the agent too |
| `--enable-oom-patching` | `false` | See [above](#what-the-agent-can-do) |
| `--collect-nodes` | `false` | Send [nodes and pods](#nodes-and-pods). Needs `config/agent/nodes_role.yaml` |
| `--drain-nodes` | `false` | Let the server [empty nodes](#emptying-nodes). Needs `--collect-nodes` and `config/agent/drain_role.yaml` |
| `--measure-pod-starts` | `false` | Measure [how long new pods take to be ready](#start-times-of-pods). Needs `config/agent/pod_starts_role.yaml` |
| `--apply-namespaces` and other `--apply-` flags | | See [Changes of running pods](#changes-of-running-pods) |
| `--collect-kargo` | `false` | Send the stages and promotions of [Kargo](#kargo). Needs `config/agent/kargo_role.yaml` |
| `--record-changes` | `false` | Record [what changes](#recorded-changes). Needs `config/agent/recorder_role.yaml` |
| `--record-config` | `false` | Also record which keys of ConfigMaps change. Needs `--record-changes` and `config/agent/config_role.yaml` |
| `--allow-pod-logs` | `false` | Let the server read [logs for alerts](#logs-for-alerts). Needs a permission for some namespaces or for all |
| `--pod-log-namespaces` | all | The only namespaces whose logs can be read, separated by commas |
| `--metrics-bind-address` | `0` (off) | The address for the agent's own metrics |

With `--prometheus-url`, the server can read everything that this address and its credentials allow, but it can't choose another address. An answer can have 16 MiB and take 60 seconds, and at most 4 queries run at once. The limits are the same for ClickHouse.

## ClickHouse

An agent can read the metrics from ClickHouse instead. `--clickhouse-config` is a file with the fields of [`metricsSource.clickhouse`](configuration.md#clickhouse) in an Atelier, except `secretRef`:

```yaml
url: "http://clickhouse.monitoring:8123"
database: otel
preset: otel
clusterAttribute: k8s.cluster.name   # If several clusters write to the same tables
cluster: shop-production             # The value of clusterAttribute for this cluster
```

The user needs the same [grants](configuration.md#clickhouse) as for an Atelier. Its name and password are files in `--clickhouse-credentials-dir`, usually a mounted Secret. The agent reads them for every query, so they can be replaced at any time. The other file is only read at the start. With `http://`, they aren't encrypted on the way to ClickHouse: use `https://` if you don't trust the network in between.

**What the server can read.** The server sends no SQL. It sends the name of a query and its parameters, such as a namespace, a workload and a time, and the agent runs its own SQL for that name. With `clusterAttribute`, the agent only returns the data of `cluster`, whatever the server asks for. If you replace queries with `queries`, they have to use the parameters `cluster` and `clusters` for this.

**Versions.** The server and the agent need a version of Sartor with this feature. When they have different versions of a query, the agent refuses it, and the check of the metrics in `server clusters list` and the API v2 names the queries that are missing. Update both to the same version then.

## Operation

| State | Meaning |
|-------|---------|
| `waiting` | No agent has registered yet |
| `connected` | |
| `disconnected` | No connection for up to 15 minutes. The agent connects again by itself |
| `unreachable` | No connection for longer. The Tailorings in the cluster say so too |
| `tooOld` | The agent has to be updated |
| `certificateRevoked`, `certificateExpired` | The agent needs a new token |

**Updates.** Update the server first. Agents can be up to two minor versions older; the server refuses older ones, and says which version it needs. A newer agent works too. To scale on the forecast, update [KEDA before both](configuration.md#scaling-on-the-forecast).

**A new token** for a cluster that was registered before: `server clusters token shop`, then replace the token in the Secret. If the cluster was built again, or the agent runs in another cluster now, add `--replace`. That revokes the certificate of the old one.

**Revoke or remove.** `server clusters revoke shop` ends the connection and makes the certificate and all tokens useless. Connections to other replicas of the server end within seconds. `server clusters remove shop` also deletes what the agent sent, but keeps the history. To keep a cluster out, revoke it: after `remove`, `setup` creates it again.

**Several replicas** of the server work without further settings, and share the analyses. Each agent is connected to one of them. If the metrics of a cluster come from its agent, usage charts and forecasts work only on that replica; the others answer `503` with `agent_unavailable`.

**A controller in the same cluster.** The controller and the server would analyze the same Tailorings. So the agent looks for the controller's Lease in all namespaces, and while there is one, the server doesn't analyze the cluster and shows the problem `controllerRunning`. The analysis starts within about 3 minutes after the controller is gone, see [below](#move-from-the-controller-to-the-server). The agent can't see a controller that runs without `--leader-elect`: stop it yourself. If the agent may not read the Lease, the problem is `controllerUnknown`, and the server does analyze the cluster.

### Move from the controller to the server

1. Install the agent. While the controller runs, nothing changes, and `server clusters list` shows `controllerRunning`.
2. Stop the controller. Within about 3 minutes the server takes over what the controller has left in the status of each Tailoring: the last recommendation, the daily history, the pull requests, whether the last one was ignored with `sartor-ignore`, cooldowns and failed analyses. The next analysis is when that of the controller would have been.
3. The agent then removes `status.lastAnalysis` of the controller and sets the condition `HistoryImported`. The recommendation is in `status.summary` from then on. Everything else in the status stays as the controller left it and isn't updated any more.

This can be interrupted and repeated at any time, also with several servers. The agent needs at least the version of the server for it. With an older agent the server starts without the history.

**Going back:** stop the writes of the server first, by starting it without `--enable-git-writeback`. Then uninstall the agent and start the controller. It goes on with the history and pull requests in the status, and analyzes everything within about 10 minutes, or a tenth of `--analysis-interval` if that is shorter. It removes `status.summary` and `HistoryImported` then. A controller of an older version than the agent leaves both in place: they are out of date from then on, and it doesn't use them. What the server found out in between stays in its database. If you move to the server again, it adds what the controller did in the meantime.

The controller finds open pull requests of the server on the old branches. It doesn't know those on branches that name the cluster: merge or close them before, or it opens another one next to them. What was closed with `sartor-ignore` while the server was in charge isn't ignored any more: set `spec.paused` for these workloads.

**The database is away.** Connections stay open, and agents send again what wasn't stored. Agents that aren't connected have to wait.

### Replace the certificate authority

An authority is valid for 10 years, and the server warns in its log half a year before the end. Agents that are connected learn of a new one by themselves:

1. Create the new authority. Add its certificate to the Secret of the old one as `ca.crt`, and restart the server. The agents now trust both.
2. Wait until every agent has stored the new one. Its log says `The server uses other certificate authorities`. Then swap them: the new `tls.crt` and `tls.key`, and the old certificate as `ca.crt`. Restart the server. The agents get new certificates.
3. Wait until every agent has a new certificate. Its log says `Got a new certificate`, and `server clusters list` shows a later end for it. Then delete `ca.crt` and restart the server.

If the key was stolen, skip to a new authority without `ca.crt`. Every agent then needs a new token and the new hash.

## When the agent does not connect

The log of the agent says why (`kubectl logs -n sartor-agent deploy/sartor-agent`). If the server refused it, `server clusters list` and the API v2 say the same. The [audit events](webhooks.md#audit-events) have who created, revoked or removed a cluster, and which registrations were refused.

| The log says | What to do |
|---|---|
| `there is no new bootstrap token` | Create a token and put it in the Secret. Kubernetes needs up to a minute to pass on a changed Secret |
| `the hash of the server's certificate authority is needed` | Add `ca-hash` to the Secret with the token |
| `the bootstrap token has expired`, `was revoked` or `is not valid` | Create a new one |
| `the bootstrap token was already used` | Create a new one. If you haven't used it, somebody else may have: revoke the cluster first |
| `this cluster is already registered under another name` | Two names for one cluster. Remove the old one |
| `the bootstrap token is for a cluster that is already registered` | The name belongs to another cluster. Choose another one, or create the token with `--replace` |
| `the agent's certificate was revoked`, `the server doesn't know the agent's certificate` | Create a new token. The second also happens after the database was restored from a backup |
| `the agent's certificate is that of another cluster` | The Secret `sartor-agent-identity` was copied. Delete it and create a new token |
| `the agent has version … and the server needs …` | Update the agent |
| `another agent of this cluster has connected` | Two agents run in this cluster. Remove one |
| `failed to verify certificate` | The server has another authority than the agent knows. Check `ca-hash`. If the authority was replaced without a transition, the agent needs a new token too |
| `connection refused`, `timeout`, `no such host` | Check the address, NetworkPolicies and firewalls. If only HTTPS is allowed, use a `wss://` address |

## Metrics

| Metric of the agent | Description |
|---|---|
| `sartor_agent_connected` | 1 while the agent is connected |
| `sartor_agent_last_acknowledged_timestamp_seconds` | When the server last confirmed data |
| `sartor_agent_objects` | The objects that the server has from this agent |
| `sartor_agent_sent_bytes_total` | Their size, before compression |
| `sartor_agent_snapshots_total` | How often all objects were sent |
| `sartor_agent_refusals_total` | Refusals by the server, by `reason` |
| `sartor_agent_queries_total` | Queries from the server, by `result` |
| `sartor_agent_node_collections_total` | How often nodes and pods were read, by `result`: `complete`, `partial`, `forbidden` or `failed` |
| `sartor_agent_drains_total` | Nodes that were [emptied](#emptying-nodes) or not, by `result` and `reason` |
| `sartor_agent_drain_evictions_total` | Pods that were evicted for that |
| `sartor_agent_node_snapshot_bytes` | The size of the last snapshot of them, compressed |
| `sartor_agent_node_collection_duration_seconds` | How long it took |
| `sartor_agent_apply_policy_installed` | 1 while the admission policy for new pods is there and unchanged. Always 0 in a cluster that has no such policies |
| `sartor_agent_apply_pod_changes_total` | [Changes of running pods](#changes-of-running-pods), by `result`: `changed`, `given_back`, `taken_back` or `refused` |
| `sartor_agent_apply_undone_total` | Changes that the agent has undone by itself, by `reason` |
| `sartor_agent_recorded_changes_total` | Recorded changes, by `kind` |
| `sartor_agent_recorded_changes_waiting` | Those that the server hasn't confirmed yet |
| `sartor_agent_recorded_changes_dropped_total` | Those there was no room for |
| `sartor_agent_certificate_expiry_timestamp_seconds` | When the certificate expires |
