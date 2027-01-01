# Datadog

Sartor can read the usage of workloads from Datadog instead of Prometheus, and the last lines of a container's logs. It only reads. Nothing is ever changed or sent there, besides queries.

> This was tested with a fake server that is made from Datadog's documentation and specification, and not with a real account yet. [What that leaves open](#what-was-not-tested) is listed below. Compare the first recommendations with what you know about a workload.

## What you need

- The Datadog Agent on every node, with the kubelet check, which is on by default.
- The name of the cluster in the tag `kube_cluster_name` of all metrics, also if there is only one cluster. The Agent knows it from some cloud providers. Otherwise set `DD_CLUSTER_NAME` in the Agents and the Cluster Agent, which is `datadog.clusterName` in Datadog's Helm chart.
- The Kubernetes State Metrics Core check for the number of replicas, the memory of the nodes and the age of pods. Without it, they are unknown.
- An API key, and an application key with these scopes:

| Scope | For |
|-------|-----|
| `timeseries_query` | Metrics |
| `logs_read_data` | Logs |

Use an application key of a service account with only these scopes. Restriction queries for logs apply to it as well, and Sartor can't see that they hide something.

Keep the tags `pod_name` and `kube_container_name` of the metrics that begin with `kubernetes.`. Without them, Datadog can mix the pods of a workload, and the busiest one can't be found.

## Metrics

Create a Secret in the namespace of Sartor, and select Datadog in the Atelier:

```bash
kubectl create secret generic datadog --namespace sartor-system \
  --from-literal=api-key="$DD_API_KEY" --from-literal=app-key="$DD_APP_KEY"
```

```yaml
spec:
  metricsSource:
    type: datadog
    datadog:
      site: datadoghq.eu
      secretRef:
        name: datadog
      clusterTag: kube_cluster_name   # Recommended, and required for several clusters
```

| Field | Required | Description |
|-------|----------|-------------|
| `site` | Yes | `datadoghq.com`, `us3.datadoghq.com`, `us5.datadoghq.com`, `datadoghq.eu`, `ap1.datadoghq.com`, `ap2.datadoghq.com`, `uk1.datadoghq.com`, `ddog-gov.com` or `us2.ddog-gov.com` |
| `secretRef` | No | A Secret with the keys `api-key` and `app-key`. Without it, the [settings of the process](#logs) are used, if they are for the same site. The controller and the server both need them then |
| `clusterTag` | If there are several clusters | The tag with the name of the cluster. `kube_cluster_name` is recommended for everyone. Every Tailoring then needs `spec.target.cluster` |

**Set `clusterTag: kube_cluster_name`, also if there is only one cluster.** Every Tailoring then says which cluster it is for, and Sartor only reads the metrics with that name. Without it, Sartor has to be sure that there is only one cluster, and reads nothing when it isn't:

- when a second cluster begins to send metrics to the organization, until you set `clusterTag`,
- when some metrics have no name, for a day. That can happen for the first minutes of a new node, and with autoscaled nodes again and again.

**Without `clusterTag`.** Workloads can have the same name in different clusters. Sartor therefore reads nothing if the last day has metrics of more than one cluster, or of one that has no name. If there is one, it only reads the metrics with its name. After you give a cluster its name, metrics without one are still found for a day. Older metrics without the name are never used.

### What Sartor can tell

| | |
|---|---|
| Deployments, StatefulSets, DaemonSets, Argo Rollouts | Yes, by the tag with the name of the workload |
| Jobs, CronJobs and other kinds | No. Datadog has no tag that surely finds all their pods |
| CPU and memory, also over a longer period | Yes |
| CPU throttling | Yes. Unknown if one of the counters is missing for more than a tenth of the time |
| Restarts and OOM kills | Yes, those since the Agent began to report the pod. Earlier ones only count if the age of the pod shows that it was new then, so without the age the first minutes of a pod can be missing. OOM kills are unknown if a container restarted and no reason was reported |
| Replicas, memory of the nodes | With the Kubernetes State Metrics Core check |
| When the current version was rolled out | No |
| Autoscalers | No. The metrics don't say which workload an autoscaler is for, so Sartor needs access to the workload in the cluster, and `--workload-source=metrics` doesn't work |
| Discovery, GPUs, requests of each pod | No |

What Datadog can't tell is shown as unknown, and never as zero or healthy.

### Averages, and why values can be higher than with Prometheus

Datadog keeps the points for 15 months as the Agent sent them. A query returns only one value for each interval, though, which is an average by default, and the interval gets longer with the time that is asked for. A peak then looks smaller than it was. These are 95th percentiles of CPU in cores, calculated by the tests of Sartor from one sample every 15 seconds:

| Usage | Plain query in Datadog | Prometheus | Sartor with Datadog |
|-------|------------------------|------------|---------------------|
| 0.4 cores all the time | 0.40 | 0.40 | 0.40 |
| 1 core for 10 minutes of every hour, over a week | 0.25 | 1.00 | 1.00 |
| 1 core for 2 hours of every day, over a month | 0.55 | 1.00 | 1.00 |
| 1 core for 1 minute of every 10, over a week | 0.19 | 0.28 | 1.00 |

So that no recommendation is too low because of this:

- Sartor asks for the maximum in every 5 minutes, for CPU and for memory. That is never lower than the average of the same 5 minutes, which is what it uses with Prometheus.
- It asks for long times in parts, so that Datadog has no reason to use longer intervals. It checks the intervals of the answer. If they are longer anyway, all of the time gets the same longer interval.
- Of two values that a percentile is between, it takes the higher one.

**Workloads with short bursts of CPU get higher CPU requests than with Prometheus**, as in the last row, so they save less. There is no setting for this. It can change to the average of 5 minutes, which is what Prometheus has, once a comparison of the same workloads in a real account shows that Datadog really returns intervals of 5 minutes.

Peaks that are shorter than the time between two samples of the Agent are in neither.

### Requests

An analysis over 7 days needs about 16 requests, and about 21 if it is compared with 30 days. If Datadog wants fewer, the analysis fails and is tried again later. Datadog doesn't publish the limits for these requests. The headers of its answers have them.

## Logs

> **With these settings, Sartor reads and stores log lines from Datadog.** [Alerts](agent.md#logs-from-other-services) read them when the agent of a cluster can't read a pod's logs itself: there is no agent, its access to logs is off, or the pod is gone. The server keeps the lines for 7 days, encrypted, if it has an encryption key. Earlier versions only tested the connection. After an update, this begins without another setting, also for alerts that are firing and began less than 6 hours ago. To prevent it, remove the settings before the update.

These are environment variables of the server:

| Variable | Required | Description |
|----------|----------|-------------|
| `SARTOR_DATADOG_SITE` | Yes | The site, as above |
| `SARTOR_DATADOG_API_KEY` | Yes | The API key |
| `SARTOR_DATADOG_APP_KEY` | Yes | The application key |
| `SARTOR_DATADOG_CLUSTER_TAG` | No | The tag of logs with the name of the cluster, `kube_cluster_name` by default |

A key can also be in a file, whose path is in the variable with `_FILE` added. The server checks once an hour whether it can read logs, and the controller whether the metrics can be read. `/api/v2/integrations` shows both as one integration, with the worse state of the two. A problem with the metrics begins with `Metrics: ` there.

Logs are only read for a pod whose cluster is known, for up to 3 pods that an alert is about, for up to 30 minutes, and up to 200 lines or 64 KiB. They need the tags `kube_namespace`, `pod_name` and `kube_container_name`, which the Agent adds to the logs of containers.

- Before anything leaves the reader, passwords, tokens, cookies, keys, email addresses, card numbers and IBANs are replaced with `REDACTED`. This finds what looks like one. It can't find everything, so keep secrets out of logs.
- If Datadog only searched a part of the logs, the result is marked as incomplete. If it found nothing in that part, that is an error, and not "no logs".
- A line that is longer than 256 KiB is left out, and so is one over 32 KiB with control characters. A note is there instead. The line after a very long one can be left out too, because it may be the rest of it.
- Logs from before a restart are not marked as such.
- Logs that aren't indexed can't be found.

## Network

Requests go to `https://api.<site>`. That address has to be public: a private link to Datadog doesn't work, and neither does a proxy.

## Problems

| Message | What to do |
|---------|------------|
| `the credential was refused` | The keys are wrong or from another site, or the application key lacks the scope in the message |
| `the metrics in Datadog don't say from which cluster they are` | Set `DD_CLUSTER_NAME` in the Agents and the Cluster Agent, or add the tag that `clusterTag` names. If only some metrics have no name, set `clusterTag: kube_cluster_name` |
| `this Datadog organization has the metrics of several clusters` | Set `clusterTag`, and `spec.target.cluster` in the Tailorings |
| `the metrics in Datadog have no tag kube_container_name` | The tag is excluded, for example with Metrics without Limits. Bring it back for the metrics that begin with `kubernetes.` |
| `Datadog could only answer a part` | Datadog had a problem. Sartor uses nothing from such an answer |
| `the service wants fewer requests` | The rate limit of the organization is used up |

## What was not tested

Only a real account can show:

- that Datadog returns intervals of 5 minutes when it is asked for up to 5 days, or else for one day,
- how it groups series without a tag, and in which unit it returns times,
- the rate limits, and how many requests an installation with many workloads needs,
- what a maximum is when Metrics without Limits excludes the tag `pod_name`,
- which tags the Agent adds in different versions and settings,
- how close the values are to Prometheus for the same workload.
