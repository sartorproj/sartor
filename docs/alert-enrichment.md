# Alert Enrichment

Sartor can stand between Alertmanager and the service that wakes people up. It gets an alert from Alertmanager, finds out what happened around it, and sends both on to incident.io or PagerDuty. That service still decides who is called.

```text
Prometheus → Alertmanager → Sartor → incident.io or PagerDuty → people on call
                              ↑                  │
                              └──── incidents ───┘
```

You need Sartor's server with a [database](database.md). It has to reach the service over HTTPS. Nothing has to reach Sartor from outside, also not to [read incidents](#reading-incidents), unless you want webhooks.

> [!NOTE]
> Forwarding is tested against copies of both APIs that follow their public documentation, and not with real accounts yet. Try it with one harmless alert before you rely on it, and keep what calls people today until then.

## What is sent

Each alert has:

- its title, severity, and when it began
- its cluster, namespace and workload, and the labels it had in Alertmanager
- a link to the alert in Sartor, if the server knows [its own address](alerts.md)
- a short summary of the [evidence](alerts.md#evidence): the likely cause, changes, events and the state of the containers
- the last log lines from before the alert, if [logs are collected](agent.md#logs-for-alerts)

Secrets that Sartor recognizes are removed from all of it, as in messages. That can't find every secret. Without log lines, `…_LOG_LINES` is `0`.

Only alerts that came from **Alertmanager** are sent. Alerts from incident.io and incidents of any service never are.

## Setup

First connect [Alertmanager](alertmanager.md). Then add one service or both.

### incident.io

1. In incident.io, add an alert source of the type **HTTP**. Its address ends with the id of the source, and it has a token.
2. Map the attributes that you want to route by. Sartor sends `severity`, `cluster`, `namespace`, `workload`, `labels` and more in the metadata.
3. Recommended: under **Settings → API keys**, create a key with only **View data** and **View on-call resources**. With it, Sartor can [update alerts](#updates).
4. Give them to the server:

```bash
kubectl create secret generic sartor-incidentio-alerts -n sartor-system \
  --from-literal=SARTOR_INCIDENTIO_FORWARD_SOURCE_ID="$SOURCE_ID" \
  --from-literal=SARTOR_INCIDENTIO_FORWARD_TOKEN="$SOURCE_TOKEN" \
  --from-literal=SARTOR_INCIDENTIO_FORWARD_API_KEY="$READ_ONLY_KEY"
```

```yaml
envFrom:
  - secretRef:
      name: sartor-incidentio-alerts
```

### PagerDuty

1. In PagerDuty, add the integration **Events API v2** to a service, or use the routing key of an event orchestration.
2. Give the key to the server:

```bash
kubectl create secret generic sartor-pagerduty-events -n sartor-system \
  --from-literal=SARTOR_PAGERDUTY_FORWARD_ROUTING_KEY="$ROUTING_KEY"
```

```yaml
envFrom:
  - secretRef:
      name: sartor-pagerduty-events
```

### Move your routes

When alerts arrive well, take the receiver of incident.io or PagerDuty out of Alertmanager. Until then, people hear of each alert twice. Keep at least one alert that says when Sartor or Alertmanager itself is down, and let Alertmanager send that one directly.

## Settings

They are in the environment of the server, and all replicas need the same ones. Forwarding is off without the required ones. Each can also be read from a file, with `_FILE` at the end of its name.

| Variable | Default | Description |
|----------|---------|-------------|
| `SARTOR_INCIDENTIO_FORWARD_SOURCE_ID` | | Required. The id of the HTTP alert source |
| `SARTOR_INCIDENTIO_FORWARD_TOKEN` | | Required, secret. The token of the alert source |
| `SARTOR_INCIDENTIO_FORWARD_API_KEY` | | Secret. An API key that can only read, for [updates](#updates) |
| `SARTOR_PAGERDUTY_FORWARD_ROUTING_KEY` | | Required, secret. The integration or routing key |
| `SARTOR_PAGERDUTY_FORWARD_REGION` | `us` | `eu` if the address of your account has `eu` in it |

Both also have these, with `SARTOR_INCIDENTIO_FORWARD` or `SARTOR_PAGERDUTY_FORWARD` in front:

| Variable | Default | Description |
|----------|---------|-------------|
| `…_SEVERITIES` | all | Only these severities, such as `critical,warning`. There are `critical`, `warning`, `info` and `unknown` |
| `…_MATCH` | all | Only alerts with these labels, such as `team="shop",env!="dev"`. `=`, `!=`, `=~` and `!~` work as in Alertmanager |
| `…_LOG_LINES` | `10` | How many log lines are sent along, up to 50 |

An alert in Sartor can have several alerts of Alertmanager in it. It is sent when one of them has all the labels.

PagerDuty has no severity `unknown`, so it gets `error` for that.

## How alerts are sent

- **Once for each time that an alert fires.** All copies of an alert that Alertmanager sends have the same deduplication key, so they never become a second one. An alert that fires again after its end has a new key and is a new alert in the service. That way nothing that comes late can open or close the wrong one.
- **After at most 30 seconds.** Sartor waits that long for the evidence and the logs. Critical alerts and ends go first when many wait.
- **With its end.** When the alert is over in Sartor, the service hears of it. An alert that was over before it was sent is never sent. One that is [`lost`](alertmanager.md) stays open in the service, because nobody knows whether it is over.
- **Again when it fails.** Sartor tries for a day, first after 10 seconds and then up to every 10 minutes. When the service says how long to wait, Sartor does. What is refused for good, for example with the status 400, isn't sent again. The queue is in the database, so restarts lose nothing, and several replicas share it.
- **Without holding up anything.** Alerts are received and stored also while the service is away.
- **Cut to size.** When something is too large, Sartor leaves out log lines first, then labels, then evidence, and only as a last resort the link. The title and severity stay.

In rare cases, such as a crash right after sending, the same alert is sent twice. The key makes that one alert.

### Updates

| | incident.io with an API key | incident.io without one | PagerDuty |
|---|---|---|---|
| Evidence that is found later | Added to the alert after about 1, 3 and 12 minutes | Only in Sartor | Only in Sartor |
| A severity that gets worse | Changed in the alert | Only in Sartor | Only in Sartor |

An update must never open something again that a person closed. So Sartor first asks incident.io whether the alert still fires, and sends nothing if it doesn't or if there is no answer. Someone who resolves the alert between the question and the update, less than a second, could still see it open again.

incident.io doesn't change the attributes of an alert any more once it has an incident or an escalation. PagerDuty only adds a line to its log for a repeated event, and an event for a closed incident would open a new one. That is why it gets no updates. The link leads to everything in Sartor.

### When you turn it on

Alerts that already fire aren't sent, so turning it on or changing a filter doesn't call everybody. They are sent when they fire the next time. Only one that gets worse is looked at again.

Before you change the source, the routing key or turn it off, know that alerts that are open in the service stay open there. Close them by hand.

## Reading incidents

Sartor can also show which incidents are open. That is set up on its own. It reads those of [incident.io](incident-io.md#polling) and [PagerDuty](pagerduty.md#polling) every minute with an API key that can only read, and nothing has to reach Sartor for that. Both can also send webhooks. The same account can be used for both directions:

- Every alert that Sartor sends has a key that begins with `sartor-alt_`. Alerts with such a key are ignored on the way in, whether they are read or come as a webhook, also those of another Sartor. So no alert goes in a circle.
- An incident that the service opens for such an alert is shown in `/incidents`, with a link to the alert it is about. It never becomes an alert and is never sent.
- PagerDuty sends the key with the incident. incident.io doesn't, so Sartor asks for the alerts of each new incident with `SARTOR_INCIDENTIO_API_KEY`, which needs **View on-call resources** for that. The link is there a few seconds after the incident. Without that right only the link is missing, and while incident.io doesn't answer, Sartor tries again. PagerDuty may also leave the key out when it groups alerts.
- For a **private alert**, incident.io only sends an id, which doesn't say whose alert it is. While Sartor sends alerts to incident.io, it takes no new private alerts from there. After that is turned off, it still ignores the end of a private alert that it doesn't know, and the begin of the same alert if that comes only after its end.

## See whether it works

The page **Integrations** shows for each service when an alert was sent last, how many wait and what went wrong. The same is in the API:

```bash
curl -H "Authorization: Bearer $SARTOR_API_KEY" "https://sartor.example.com/api/v2/integrations/pagerduty-events"
```

`forwarding.waiting` is how many wait and `forwarding.failed` how many were given up in the last 24 hours. `forwarding.lastError` is the last problem. The state is `notChecked` until the first alert, because there is no test that wouldn't call anybody. The messages of an alert in Sartor say whether it was sent.

| Problem | What to do |
|---------|------------|
| `state` is `failed` and the credential was refused | Check the token. What waits is sent when it is right. PagerDuty answers a wrong key with the status 400, and then alerts are given up until they fire again |
| Nothing is sent | Check the filters, and that the alert began after you turned it on |
| No evidence | See what is missing in the alert in Sartor. The [agent](agent.md) of the cluster has to be connected |
| No log lines | They need [logs for alerts](agent.md#logs-for-alerts) |
