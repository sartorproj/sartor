# Alertmanager

Alertmanager can send its alerts to Sartor. Sartor stores them, puts those that belong together into one, and finds out which workload they are about. It then [says what happened around it](alerts.md) and can send that to a chat. You can read them in the [API v2](api-v2.md). Nothing in Alertmanager changes: it goes on sending to all its other receivers.

You need Sartor's server with a [database](database.md), and Alertmanager has to reach the port of the API. Sartor never connects to Alertmanager.

## Setup

1. Make a token and give it to the server:

```bash
kubectl create secret generic sartor-alertmanager -n sartor-system --from-literal=token="$(openssl rand -hex 32)"
```

```yaml
env:
  - name: SARTOR_ALERTMANAGER_TOKEN
    valueFrom:
      secretKeyRef:
        name: sartor-alertmanager
        key: token
```

2. Mount the same token into the pod of Alertmanager, and add a receiver to its configuration:

```yaml
route:
  routes:
    - receiver: sartor
      continue: true
    # ... your other routes

receivers:
  - name: sartor
    webhook_configs:
      - url: https://sartor.example.com/api/v2/alert-receivers/alertmanager
        max_alerts: 1000
        http_config:
          authorization:
            type: Bearer
            credentials_file: /etc/alertmanager/secrets/sartor-alertmanager/token
```

The route has to be the first one and needs `continue: true`, so that the routes after it still get everything. Keep `send_resolved` on, which it is by default. Use HTTPS when the token leaves the cluster.

3. See whether something arrived. `state` is `connected` after the first delivery:

```bash
curl -H "Authorization: Bearer $SARTOR_API_KEY" "https://sartor.example.com/api/v2/integrations/alertmanager"
```

## Settings

They are in the environment of the server. All replicas need the same ones.

| Variable | Default | Description |
|----------|---------|-------------|
| `SARTOR_ALERTMANAGER_TOKEN` | | Required. What Alertmanager sends as its bearer token: 32 to 1024 letters, digits and characters of `-._~+/=`. Without it, the receiver is off |
| `SARTOR_ALERTMANAGER_TOKEN_PREVIOUS` | | A second token that is valid too |
| `SARTOR_ALERTMANAGER_CLUSTER_LABEL` | `cluster` | The label of alerts with the name of their cluster |
| `SARTOR_ALERTMANAGER_CLUSTER` | | The cluster of alerts without that label. An alert that has the label is always from the cluster it names |

**To change the token**, set `SARTOR_ALERTMANAGER_TOKEN` to the new one and `SARTOR_ALERTMANAGER_TOKEN_PREVIOUS` to the old one. Then give the new one to every Alertmanager, and remove the old one from the server.

## Clusters and workloads

An alert needs the name of its cluster, as `/api/v2/clusters` has it. Prometheus adds it to all its alerts with `external_labels`:

```yaml
global:
  external_labels:
    cluster: shop
```

If Alertmanager only has alerts from one cluster, `SARTOR_ALERTMANAGER_CLUSTER` does the same. When Sartor has no cluster of that name, the `state` of the integration is `failed`.

In that cluster and the namespace of the label `namespace`, these labels say what the alert is about. The first one that is there counts:

1. `deployment`, `statefulset`, `daemonset`, `cronjob` or `job_name`
2. `pod`, by its name: `web-6d5f7c9b8d-x2x4z` belongs to the Deployment `web`
3. `container`, if one Deployment, StatefulSet or DaemonSet has a container of this name

`exported_namespace`, `exported_pod` and `exported_container` count before the ones without the prefix, which are then about the exporter. A workload that an [operator](target-kinds.md) made is replaced by the resource it was made from.

Sartor doesn't guess. When no workload or more than one fits, the alert has none and `unmatched` says why, such as `Sartor has no cluster "shop"`. API keys for some clusters don't see alerts without a known cluster, and those for some namespaces don't see alerts without a known workload.

Sartor fills in the cluster and the workload later when they become known: within about a minute after the agent of a cluster has sent its workloads, or after a restart with a corrected `SARTOR_ALERTMANAGER_CLUSTER`. The alert keeps its id and goes on firing. If it turns out to be about several workloads, each of the others gets an alert of its own.

A cluster [with an agent](agent.md) has all its workloads. In others, Sartor only knows those with a history, and doesn't know their containers.

## What one alert is

- **Together.** Alerts of the same group in Alertmanager (`group_by`) about the same workload are one alert in Sartor, with up to 1000 `signals`. `severity` is the highest of those that fire.
- **Severity** is the label `severity`: `critical`, `page`, `error`, `high`, `emergency` and `fatal` are `critical`. `warning`, `warn` and `medium` are `warning`. `info`, `informational`, `notice`, `low` and `none` are `info`. Everything else is `unknown`.
- **Again.** When it fires again within 30 minutes after its end, it is the same alert with a higher `generation`. Later it is a new one.
- **Lost.** Alertmanager repeats an alert while it fires (`repeat_interval`). When that stops without a word, the alert is `lost` after twice the longest pause so far, and at least 24 hours.
- **Watchdog.** The alert `Watchdog`, which always fires, isn't stored. When it stops coming, Sartor opens the alert `The alert Watchdog has stopped`.
- **Labels.** Up to 64 of a signal are kept, first those that say what it is about. With 64 or more and none that names the cluster, API keys for some clusters or namespaces don't see the signal in the alert, and it isn't matched again later.
- **Kept** are ended alerts for 90 days. There can be 5000 open alerts.

`alert.fired` and `alert.resolved` are [audit events](webhooks.md#audit-events), which webhooks can send.

## What the receiver accepts

It needs no API key, only the token, which is checked before anything is read.

| Answer | Reason | Alertmanager |
|--------|--------|--------------|
| `202` | The alerts are stored | |
| `400` | It isn't what Alertmanager sends | Gives up |
| `401` | The token is wrong | Gives up |
| `404` | The receiver isn't set up | Gives up |
| `413` | It is larger than 1 MiB. Set `max_alerts` lower | Gives up |
| `501` | The server has no database | Tries again |
| `503` | The database is away, a setting is wrong, or there is too much at once | Tries again |

After it gave up, Alertmanager sends alerts that still fire again after `repeat_interval`. `alertmanager_notifications_failed_total` counts what failed.

Senders with a wrong token are limited for each address, and can't keep out those with the right one. If the server has a [network policy](https://kubernetes.io/docs/concepts/services-networking/network-policies/), it must let Alertmanager in.
