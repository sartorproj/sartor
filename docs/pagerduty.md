# PagerDuty

PagerDuty can send its incidents to Sartor. You can read them in the [API v2](api-v2.md), in `/api/v2/incidents`. This only reads and never changes anything in PagerDuty. Sartor can also [send alerts there](alert-enrichment.md), which has its own settings.

PagerDuty's webhooks have no single alerts, so none of them appear in `/api/v2/alerts`. For alerts with their workloads, connect [Alertmanager](alertmanager.md) or [incident.io](incident-io.md).

You need Sartor's server with a [database](database.md), and PagerDuty has to reach it over HTTPS at `/api/v2/alert-receivers/pagerduty`.

## Setup

1. In PagerDuty, add a webhook under **Settings → Generic Webhooks (v3)**, or **Integrations → Generic Webhooks (v3)** in older accounts, with the address `https://sartor.example.com/api/v2/alert-receivers/pagerduty` and all events that begin with `incident.`. Sartor accepts those it doesn't use and ignores them. PagerDuty shows the secret only once.

2. Give the secret to the server:

```bash
kubectl create secret generic sartor-pagerduty -n sartor-system --from-literal=signing-secret="$SIGNING_SECRET"
```

```yaml
env:
  - name: SARTOR_PAGERDUTY_SIGNING_SECRET
    valueFrom:
      secretKeyRef:
        name: sartor-pagerduty
        key: signing-secret
```

3. Optional, but better: [an API key](#with-an-api-key).

4. In PagerDuty, see whether the webhook is marked **Needs Attention**. PagerDuty turned it off then, because Sartor didn't have the secret yet. Open it and choose **Enable**.

5. Send a test event from the webhook, and see whether it arrived. Without an API key, `state` is `connected` after the first delivery:

```bash
curl -H "Authorization: Bearer $SARTOR_API_KEY" "https://sartor.example.com/api/v2/integrations/pagerduty"
```

## Settings

They are in the environment of the server. All replicas need the same ones.

| Variable | Default | Description |
|----------|---------|-------------|
| `SARTOR_PAGERDUTY_SIGNING_SECRET` | | Required. The secret of the webhook. Without it, the receiver is off |
| `SARTOR_PAGERDUTY_SIGNING_SECRET_PREVIOUS` | | The secret of a second webhook of the same account, [while the secret is changed](#changing-the-secret) |
| `SARTOR_PAGERDUTY_API_KEY` | | A read-only API key |
| `SARTOR_PAGERDUTY_REGION` | `us` | `eu` if the address of your account has `eu` in it |

### Changing the secret

PagerDuty only shows a secret when a webhook is added, so you need a second webhook. Keep the first one until the second works:

1. Add a second webhook with the same address and events. Until Sartor has its secret, it gets the answer `401`, and PagerDuty turns it off after three events.
2. Set `SARTOR_PAGERDUTY_SIGNING_SECRET` to its secret and `SARTOR_PAGERDUTY_SIGNING_SECRET_PREVIOUS` to the old one, and wait until all replicas have them.
3. If the second webhook is marked **Needs Attention**, open it and choose **Enable**.
4. Send a test event from it, and see that it isn't marked again after the next few events.
5. Delete the first webhook, and then remove `SARTOR_PAGERDUTY_SIGNING_SECRET_PREVIOUS`.

The second secret isn't for a second account of PagerDuty, because the API key can't read what is from there. A signature doesn't say which account it is from, so Sartor accepts it. If the link of an incident has another host than those that PagerDuty answers with, Sartor leaves the incident as it is and writes that to its log. Its end is only known from a webhook then.

## With an API key

Webhooks can come late, in another order, or not at all. With an API key, Sartor asks PagerDuty for the state of an incident a few seconds after a webhook, and for those that are open again when it heard nothing of them for an hour. The sender never waits for that. Sartor sends at most 5 requests a second, after a first 20, and fewer when PagerDuty says so.

Create the key under **Settings → API Access Keys**, or **Integrations → API Access Keys** in older accounts, and choose **Read-only API Key**.

Without a key everything else works, but an incident whose end never arrived stays open.

## Incidents

- **State.** Incidents that are triggered or acknowledged are `firing`. Resolved ones are `resolved`, and `firing` again when somebody reopens them.
- **Merged.** PagerDuty resolves an incident that is merged into another one, so it is `resolved` in Sartor too. The other one goes on.
- **Severity** comes from the priority: `P1` is `critical`, `P2` and `P3` are `warning`, `P4` and `P5` are `info`, and [names such as `Critical` or `Low`](incident-io.md#alerts) work too. Without a priority that Sartor knows, a high urgency is `critical` and a low one is `warning`.
- **Gone.** When PagerDuty doesn't show an incident to the API key any more, nobody knows its state. It is `unknown` then, `restricted` is `true`, and Sartor removes its title and link.
- **Kept** are incidents for 90 days after their end, or after the last news if the state is `unknown`.
- **From Sartor.** If [Sartor sent the alert](alert-enrichment.md#reading-incidents), the incident has its id in `alertId`.

Incidents have no cluster, so `/incidents` needs a key of Sartor for all clusters and namespaces. Any role will do.

## What the receiver accepts

It needs no API key of Sartor, only the signature, which is checked before anything is read. PagerDuty's signature has no time. Sartor ignores a delivery that it already has, and events that are older than 5 days, so nobody can use a recorded one.

| Answer | Reason | PagerDuty |
|--------|--------|-----------|
| `202` | It is stored, was stored before, or is nothing that Sartor uses | |
| `400` | It isn't what PagerDuty sends | Gives up |
| `401` | The signature is wrong | Gives up |
| `404` | The receiver isn't set up | Gives up |
| `413` | It is larger than 1 MiB | Gives up |
| `501` | The server has no database | Tries again for 48 hours |
| `503` | The database is away, a setting is wrong, or there is too much at once | Tries again for 48 hours |

After it gave up three times in a row, PagerDuty turns the webhook off for 24 hours and drops what it would have sent. You can turn it on again in the settings of the webhook.
