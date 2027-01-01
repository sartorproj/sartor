# Target Kinds

A Tailoring can target a Deployment, StatefulSet or DaemonSet, a [CronJob, Job or KEDA ScaledJob](#jobs), and the resources of operators: an Argo `Rollout`, a `RabbitmqCluster`, a `Kafka`. Sartor then sizes the pods the operator creates, and its pull request changes the resource you wrote, not the StatefulSet that the operator generated from it.

What Sartor has to know about a kind is in a **definition**: which pods belong to it, and where its containers have their requests and limits. Definitions for common operators are built in as **presets**, and are on by default. You can turn presets off and add [your own definitions](#your-own-definitions).

## Presets

| Preset | Kinds | `component` |
|--------|-------|-------------|
| `altinity-clickhouse` | `ClickHouseInstallation`, `ClickHouseKeeperInstallation` | The name of the pod template |
| `argo-rollouts` | `Rollout`, also with `workloadRef` | |
| `cloudnative-pg` | `Cluster`, `Pooler` | |
| `elastic` | `Elasticsearch` (ECK) | The name of the node set |
| `opstree-redis` | `Redis`, `RedisSentinel` | |
| | `RedisCluster` | `leader`, `follower` |
| | `RedisReplication` | `redis`, `sentinel` |
| `rabbitmq` | `RabbitmqCluster` | |
| `spotahome-redis` | `RedisFailover` | `redis`, `sentinel` |
| `strimzi` | `KafkaNodePool`, `KafkaConnect` | |
| | `Kafka` | `entity-operator`, `cruise-control`, `extra-metrics`, `kafka-exporter` |
| `keda` | `ScaledJob`, see [Jobs](#jobs) | |
| `kubernetes-batch` | `CronJob`, `Job`, see [Jobs](#jobs) | |

The definitions are in [`internal/targetkind/presets`](../internal/targetkind/presets).

## Target a resource

```yaml
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Tailoring
metadata:
  name: queue
  namespace: apps
spec:
  target:
    apiVersion: rabbitmq.com/v1beta1  # required: the default is apps/v1
    kind: RabbitmqCluster
    name: queue
  fitProfileRef:
    name: balanced
  writeBack:
    type: raw
    repository: example/platform
    path: apps/queue.yaml
```

Some resources run several groups of different pods. Each is a **component** with its own Tailoring:

```yaml
spec:
  target:
    apiVersion: kafka.strimzi.io/v1
    kind: Kafka
    name: events
    component: entity-operator
```

- `component` is required for every kind with a value in the table above, also when the resource has only one component now. For other kinds it must be empty. The `Ready` condition lists the components the resource has.
- Another `component` is another target: the results of the previous one are discarded, and its pull request is left alone, as [for any change of the target](api-reference.md#changing-the-target).
- The brokers and controllers of a Kafka cluster are in their `KafkaNodePool`, which has the resources.

`status.podSource` says where the usage comes from, for example the StatefulSet `queue-server`.

### What is sized

Sartor reads the current requests and limits from the workload that the operator generated, because operators have defaults for values you don't set. When there is none, such as for a CloudNativePG `Cluster`, it reads them from the resource. HPAs, KEDA ScaledObjects and VPAs count when they target the resource or the generated workload.

Only containers whose values the resource can set are sized. The `TargetFound` condition names the others, such as a sidecar that the operator adds.

The memory limit is never lowered below what the program is configured to take: the heap of a Kafka broker, from the environment that Strimzi generates, and `shared_buffers` of a CloudNativePG `Cluster`. See the [runtime memory guard](configuration.md#recommendationpolicy).

Native sidecars and init containers follow the [same rules](configuration.md#native-sidecars-and-init-containers) as those of a Deployment. The [write-back](configuration.md#custom-resources) describes how the files are changed.

The CPU request of an idle container is at least 1m, not 0 as for a Deployment, because some operators refuse the whole resource with 0.

A container without any requests gets a recommendation, but doesn't open a pull request by itself, as for a Deployment.

### When nothing is written to Git

| `Ready` condition | Meaning |
|-------------------|---------|
| `InvalidTarget` | `spec.target` must be changed: the API group is wrong, a component is missing or not allowed, or no definition covers the kind. The message says what to set |
| `TargetNotFound` | The resource, its component or the workload the operator creates for it does not exist |
| `TargetHasNoPods` | The resource has no pods of its own |
| `TargetForbidden` | The [permission](#permissions) to read the resource is missing. The last analysis stays |
| `TargetImmutable` | The target is a [Job of its own](#a-job-of-its-own), whose resources can't be changed |
| `ResourcesOverridden` | The pods have other values than the resource sets. Something else sets them, such as an override in the resource or an admission webhook, or the operator has not applied the last change yet. The message names the values |
| `OwnerTargeted` | The target was generated by a resource that has a Tailoring of its own, or has the pod template of a `Rollout` that has one. Two Tailorings would work against each other |

For `TargetImmutable`, `ResourcesOverridden` and `OwnerTargeted` the workload is still analyzed.

### Generated workloads

When a Tailoring targets a StatefulSet that an operator generated, the operator would revert a change to it. The `OwnedByResource` condition is then `True` and names the resource to target instead. A Deployment that a `Rollout` refers to with `workloadRef` gets it too, and a Job that a CronJob or ScaledJob created.

## Jobs

The pods of a CronJob, a Job and a KEDA ScaledJob run to completion. Between two runs there is no usage, and a percentile over a mostly idle window would be too low. Sartor therefore looks at each **run**, which is one Job with all its pods:

- The usage of a run is the highest cpu and memory usage of any of its pods. Pods that run in parallel don't add up, and overlapping runs are looked at one by one.
- The recommendation is based on the highest usage in the last 10 runs of the analysis window, plus the buffers of the FitProfile. `p95CPU`, `p99CPU` and the memory values in the status are this highest usage.
- A FitProfile with another strategy than `percentile` can't be used, because a forecast needs usage over time. The buffers are the defaults of the percentile strategy then, and the `FitProfileResolved` condition says so. No [FitProfile is recommended](configuration.md#fitprofile-recommendation).

```yaml
spec:
  target:
    apiVersion: batch/v1
    kind: CronJob
    name: nightly-report
```

Target the CronJob or the ScaledJob, not the Jobs it creates. `status.lastAnalysis.runs` says how many runs were looked at, and why some don't count.

### Which runs count

| Run | What happens |
|-----|--------------|
| Failed, or killed because it was out of memory | Its usage counts, so it can raise the recommendation but never lower it. An OOM kill raises the memory [as for other workloads](api-reference.md#oom-kills-and-throttling). The confidence is lower, because the run could have used more |
| Tried again with other pods | One run, with the usage of the busiest pod |
| Still running | Its usage so far counts, but the run is not one of the complete ones |
| Too short to be measured | It has no samples. The confidence is lower. When no run has any, the `Analyzed` condition is `NoMetrics` and names the reason |
| Of a Job that was deleted, such as with `ttlSecondsAfterFinished` or `successfulJobsHistoryLimit` | It counts as long as the metrics backend has its samples |

A recommendation needs at least three complete runs in the analysis window before it lowers anything. With fewer the [confidence](configuration.md#confidence) is low. For a job that runs once a week, set an `analysisWindow` of several weeks (such as `672h`), and make sure that the metrics backend keeps the data that long.

A container is measured when it is scraped: once for its memory, and twice for its cpu usage, which is the increase between two samples. With an interval of 30 seconds, runs of less than a minute can be missing, and a cpu peak of a few seconds is averaged over the interval.

### Savings

A job requests its resources only while its pods run, so its savings count only that time: `status.lastAnalysis.podSecondsPerDay` is how long all its pods together ran per day, on average over the analysis window. A CronJob whose pod runs for one hour a day saves 1/24 of what a Deployment with one replica would. For a job that is newer than the analysis window the average is too low, and so are the savings. With ClickHouse the first seconds of a pod, before it is measured, are missing too.

A suspended CronJob, a ScaledJob with the annotation `autoscaling.keda.sh/paused: "true"` and a Job of its own save nothing. A suspended CronJob or ScaledJob still gets a pull request, so that its values are right when it is resumed.

### A Job of its own

Kubernetes doesn't allow changes to the pod template of a Job. If a pull request changed the manifest of one that exists, applying it would fail, and with it possibly everything else that is deployed together with it. Sartor therefore only recommends: the `Ready` condition is `TargetImmutable`, and you can take over the values when you create the Job the next time.

A Job gets a pull request when its annotations say that it is deleted and created again on each deployment:

- `helm.sh/hook` or `argocd.argoproj.io/hook`
- `argocd.argoproj.io/sync-options` with `Force=true` and `Replace=true`
- `kustomize.toolkit.fluxcd.io/force: enabled`

### After the merge

The [verification](api-reference.md#verification-after-the-merge) waits for a run that started with the new values and has ended, for up to 7 days after the usual observation. After that it is `Inconclusive`.

## Configuration

Pass a YAML file with `--target-kinds-config` to the controller, the API server and `sartor scan`. Give all of them the same file. Without it every preset is on.

```yaml
presets:
  strimzi: {enabled: false}
definitions:
- name: example
  kinds: [...]
```

The file is read once at start. When it is missing or wrong, the program exits with an error that names every wrong field.

`Atelier.status.targetKinds` lists every kind with its state in the cluster:

| State | Meaning |
|-------|---------|
| `Active` | Can be used; `version` is the API version that is read |
| `NotInstalled` | The cluster doesn't have the kind |
| `VersionNotServed` | The cluster has it, but not in a version the definition was written for |
| `Forbidden` | The permission to read it is missing |
| `Disabled` | The preset is turned off |
| `Unknown` | The check failed, see `message` |

`VersionNotServed`, `Forbidden` and `Unknown` also set the `TargetKindsAvailable` condition of the Atelier to `False`. Everything else keeps working. The state is checked with the other connections of the Atelier.

## Your own definitions

A definition of a kind that a preset has replaces that one; the preset's other kinds stay.

```yaml
definitions:
- name: example-cache
  kinds:
  - group: cache.example.com
    kind: Cache
    resource: caches          # the plural name, as in RBAC rules
    versions: [v1]            # the versions these paths are valid for
    components:
    - name: server
      pods: {createdBy: StatefulSet, name: "{name}-server"}
      replicas: spec.server.replicas
      containers:
      - name: cache
        resources: spec.server.resources
```

**Paths** are field names with dots between them. `[name=x]` selects the item of a list: `spec.containers[name=app].resources`.

**Names** can contain `{name}`, the name of the resource, `{item.name}` with `forEach`, and `{label:example.com/key}`, the value of a label. In `pods.name`, `*` stands for one or more characters.

| Field of a component | Description |
|----------------------|-------------|
| `name` | What `spec.target.component` has to be |
| `forEach` | A list with one component for each item. Paths that start with `item.` are in the item |
| `single` | Refuse a resource whose list has more than one item, when the pods don't tell which one they belong to |
| `when` | The component exists only when this field does and is not `false` |
| `pods.createdBy` | The kind that creates the pods: `Deployment`, `StatefulSet`, `DaemonSet`, `ReplicaSet`, `Job` or an intermediate. Leave it out when the resource itself does |
| `pods.name` | The name of that object. Not for `ReplicaSet` and `Job`, which have generated names |
| `replicas` | The field with the number of pods |
| `podSpec` | A Kubernetes PodSpec, whose containers can all be sized |
| `templateRef` | A reference to another workload that has the pod template |
| `containers` | Containers whose resources have a field of their own |

| Field of a container | Description |
|----------------------|-------------|
| `name` | The name of the container in the pods |
| `when` | The container exists only when this field does and is not `false` |
| `resources` | The field with `requests` and `limits` |
| `overriddenBy` | A field whose values win over those in `resources` |
| `inheritsFrom` | A field that is used while `resources` is not set at all |
| `addToList` | `true` when the operator completes a list item that has only a name and resources, so that Sartor can add one |
| `memorySettings` | Settings that fix how much memory the program takes. Each has a `runtime`, `jvm` or `postgresql`, and either `field`, a field of the resource, or `variable`, an environment variable of the generated container |

`intermediates` of a definition are kinds between the resource and its pods, with `group`, `kind`, `resource` and `versions`, such as the `StrimziPodSet`. `pods` is the field with the list of pods in it, when there is one: Sartor then knows what the pods get, and not only what the resource asks for.

A kind with `runs: true` has pods that run to completion, in Jobs (`pods.createdBy: Job`). `lastRuns` is how many of the [last runs](#jobs) count, 10 by default and from 3 to 100. More cover a peak that comes less often, fewer forget an old one sooner.

A definition needs `component` in the target when it has several components or `forEach`. Adding a second component to a definition therefore makes existing Tailorings of the kind invalid until they name theirs.

## Permissions

The controller needs `get` and `list` for every kind, and the API server `list` when it scans the cluster. `config/rbac/role.yaml` has them for all presets. Add them for your own definitions:

```yaml
- apiGroups: ["cache.example.com"]
  resources: ["caches"]
  verbs: ["get", "list"]
```

Intermediates need them too. Sartor reads neither pods nor ReplicaSets for this, and watches none of these kinds. It never writes to them: changes go through Git.

## Metrics

Prometheus finds the pods by `kube_pod_owner` and `kube_replicaset_owner` of kube-state-metrics. For kinds whose pods are not in a Deployment, StatefulSet or DaemonSet these are required, because the names of the pods don't tell their owner.

ClickHouse reads the owner from the attributes that the k8sattributes processor adds. A Rollout, a CloudNativePG `Cluster` and a StrimziPodSet have no such attribute, so their pods are found by name, among the pods that have no other owner. With `prometheus-names` the owner comes from the same metrics as with Prometheus.

The runs of a CronJob, Job or ScaledJob come from `kube_job_owner`, `kube_job_created`, `kube_job_complete`, `kube_job_failed` and `kube_pod_owner`. Without them, and with `otel` and `signoz`, the names of the Jobs and pods tell which workload they belong to. Without these metrics or those of the k8s_cluster receiver it is not known which runs failed or were too short, and the confidence is lower. OOM kills of a container that is not started again are in `kube_pod_container_status_terminated_reason`, or in the optional metric `k8s.container.status.reason` of the k8s_cluster receiver.

With the `otel` and `signoz` presets, a Deployment and a Rollout with the same name can't be told apart: without an owner attribute, the pods of the Rollout count for the Deployment as well. And when the collector takes the name of the Deployment from the name of the ReplicaSet instead of its owner, the pods of a Rollout look like those of a Deployment, and the Rollout has no usage.

## Limits

- **`--workload-source=metrics`** supports only Deployments, StatefulSets and DaemonSets, because the resources are in the Kubernetes API.
- **ClickHouse (Altinity)**: only installations with a single pod template. The pods don't tell which one they use.
- **`RedisCluster`**: the exporter is not sized, because leaders and followers share its values.
- **`--enable-oom-patching`** patches Deployments, StatefulSets and DaemonSets only.
