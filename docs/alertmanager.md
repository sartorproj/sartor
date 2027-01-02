# Alertmanager

Alertmanager can send its alerts to Sartor. Sartor stores them, puts those that belong together into one, and finds out which workload they are about. It then [says what happened around it](alerts.md) and can send that to a chat, or [with the alert to incident.io or PagerDuty](alert-enrichment.md). You can read them in the [API v2](api-v2.md). Alertmanager goes on sending to all its other receivers. Only once, after the change to its routes, it notifies them [again](#setup) of what fires.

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

2. Mount the same token into the pod of Alertmanager, and add a receiver to its configuration. Here `pager` stands for the receiver that your configuration has at the top, and `team` for one of its routes:

```yaml
route:
  receiver: pager
  # ... your group_by and intervals
  routes:
    - receiver: sartor
      continue: true
    - receiver: pager
      routes:
        # ... your routes, unchanged
        - receiver: team
          matchers: [team="shop"]

receivers:
  # ... your receivers
  - name: sartor
    webhook_configs:
      - url: https://sartor.example.com/api/v2/alert-receivers/alertmanager
        max_alerts: 500
        http_config:
          authorization:
            type: Bearer
            credentials_file: /etc/alertmanager/secrets/sartor-alertmanager/token
```

The route of Sartor has to be the first one and needs `continue: true`, so that the one after it gets everything too. That one has your receiver and all your routes. It is needed because Alertmanager only uses the receiver at the top for alerts that no route matches, and the route of Sartor matches all: without it, `pager` would get nothing any more. If you have no other routes, leave out its `routes`.

See for some of your alerts who gets them, with the old and the new file. The new one adds `sartor`, and nothing else changes:

```bash
amtool config routes test --config.file=alertmanager.yml alertname=Example severity=critical
```

**What fires is notified once more.** Alertmanager remembers what it sent by the place of a route, and your routes are one level deeper now. So after the reload it sends everything that fires to your receivers again. Services such as PagerDuty and Opsgenie can take that for something new. Incidents that were open there before may not be closed by Alertmanager any more, and then you have to close them by hand. Best make the change while little fires.

`max_alerts` keeps a delivery below the size that Sartor accepts. If a group has more alerts, Alertmanager leaves the others out, and Sartor's log says how many. When the end of an alert is left out, the alert goes on firing in Sartor until it is [lost](#what-one-alert-is), which takes a day or more. So use a `group_by` that makes small groups, such as `[alertname, cluster, namespace]`.

Keep `send_resolved` on, which it is by default. Use HTTPS when the token leaves the cluster.

Sartor notices sooner that the alert `Watchdog` has stopped when it comes more often. This is optional. Put a route for it before the one of Sartor:

```yaml
    - receiver: sartor
      matchers: [alertname="Watchdog"]
      group_by: [alertname, cluster]
      group_interval: 5m
      repeat_interval: 15m
      continue: true
    - receiver: sartor
      matchers: [alertname!="Watchdog"]
      continue: true
```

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

Sartor doesn't guess. When no workload or more than one fits, the alert has none and `unmatched` says why, such as `Sartor has no cluster "shop"`. It is also so when more than 100 workloads have the container. API keys for some clusters don't see alerts without a known cluster, and those for some namespaces don't see alerts without a known workload.

Sartor fills in the cluster and the workload later when they become known: within about a minute after the agent of a cluster has sent its workloads, or after a restart with a corrected `SARTOR_ALERTMANAGER_CLUSTER`. The alert keeps its id and goes on firing. If it turns out to be about several workloads, each of the others gets an alert of its own.

If the corrected setting names another cluster that Sartor knows, alerts that fire move there as well. Those that ended stay as they are. An alert also moves when its labels change to those of something else while it fires. If they name a cluster that Sartor doesn't know, the alert has no cluster and no workload until it does, and API keys for the old cluster don't see it any more. If only the cluster or the namespace is missing now, the alert stays where it is and keeps its old title, description and link, because the new ones can be about something else. An alert without its cluster label also keeps them when a changed default cluster moves it later, so API keys and webhooks for that cluster get the old text. If there are too many open alerts to divide one, it has no workload until there is room.

A cluster [with an agent](agent.md) has all its workloads. In others, Sartor only knows those with a history, and doesn't know their containers. An alert that came before its workload had a history gets it later too.

## What one alert is

- **Together.** Alerts of the same group in Alertmanager (`group_by`) about the same workload are one alert in Sartor, with up to 1000 `signals`. `severity` is the highest of those that fire.
- **Severity** is the label `severity`: `critical`, `page`, `error`, `high`, `emergency` and `fatal` are `critical`. `warning`, `warn` and `medium` are `warning`. `info`, `informational`, `notice`, `low` and `none` are `info`. Everything else is `unknown`.
- **Again.** When it fires again within 30 minutes after its end, it is the same alert with a higher `generation`. Later it is a new one. It is also another alert if it is about something else than the first one by then. Up to 15 seconds after the end, a delivery with the same beginning is taken for one that was late, and changes nothing.
- **Lost.** Alertmanager repeats an alert while it fires (`repeat_interval`). When that stops without a word, the alert is `lost` after twice the longest pause so far, and at least 24 hours. Pauses count for a week after the alert that had them was last sent, and at most as a week.
- **Watchdog.** The alert `Watchdog`, which always fires, isn't stored. When it stops coming, Sartor opens the alert `The alert Watchdog has stopped`: after twice the longest pause so far, and at least 30 minutes, or after 24 hours when it came only once. A much longer pause counts as an outage, unless the next one is about as long. After a week without it, the alert ends as `lost` and Sartor forgets that `Watchdog`, because one with other labels is another one. So look into it within that week. Sartor watches at most 100 of them for each receiver, counted by their labels. It leaves out new ones above that, so it doesn't notice when they stop, and its log says so.
- **Labels.** Up to 64 of a signal are kept, first those that say what it is about. With 64 or more and none that names the cluster, API keys for some clusters or namespaces don't see the signal in the alert, and it isn't matched again later. Values that look like credentials are replaced, except in the label with the cluster.
- **Without the receiver.** When it isn't set up any more, its alerts stay. API keys for some clusters or namespaces see no signals in them and `signalCount` is 0, because the settings say which cluster a signal is from.
- **Kept** are ended alerts for 90 days. There can be 5000 open alerts. More are left out, also those that would fire again.

`alert.fired` and `alert.resolved` are [audit events](webhooks.md#audit-events), which webhooks can send. When the cluster of an alert that fires becomes known later, there is another `alert.fired` with it, so that webhooks for that cluster get the beginning too. Those for all clusters get both, with the same `id` and `generation`. When an alert moves away from a cluster, that one first gets `alert.resolved` with the `state` `lost`. If the alert still fires, `alert.fired` follows for where it is now. When that cluster isn't known, only webhooks for all clusters get it.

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
