# PagerDuty

Sartor reads which incidents there are from PagerDuty, and shows them in the [API v2](api-v2.md) under `/api/v2/incidents`. It only reads. It never changes anything in PagerDuty. Sartor can also [send alerts there](alert-enrichment.md), which has its own settings.

You need Sartor's server with a [database](database.md). There are two ways, and they can be combined:

| | What it needs | What comes | How soon |
|-|---------------|------------|----------|
| **Polling**, recommended | A read-only API key. Nothing has to reach Sartor | Incidents | Within a minute |
| **Webhooks**, optional | PagerDuty has to reach Sartor over HTTPS | Incidents | Within seconds |

**Where alerts come from.** PagerDuty's webhooks and incident lists have no single alerts, so none appear in `/api/v2/alerts`. The usual setup is that [Alertmanager](alertmanager.md) sends its alerts to Sartor, which finds the workload they are about and what changed before them. PagerDuty decides who is called and has the incidents, and Sartor reads those from there.

## Polling

1. In PagerDuty, create a key under **Settings → API Access Keys**, or **Integrations → API Access Keys** in older accounts, and choose **Read-only API Key**.

2. Give it to the server:

```bash
kubectl create secret generic sartor-pagerduty -n sartor-system --from-literal=api-key="$PAGERDUTY_API_KEY"
```

```yaml
env:
  - name: SARTOR_PAGERDUTY_API_KEY
    valueFrom:
      secretKeyRef:
        name: sartor-pagerduty
        key: api-key
```

If the address of your PagerDuty account has `eu` in it, also set `SARTOR_PAGERDUTY_REGION=eu`.

3. See whether it works. `state` is `connected`, and `lastPollAt` is when Sartor last read the incidents to the end:

```bash
curl -H "Authorization: Bearer $SARTOR_API_KEY" "https://sartor.example.com/api/v2/integrations/pagerduty"
```

The server has to reach `api.pagerduty.com` (or `api.eu.pagerduty.com` for EU) on port 443.

- **How old, long-open incidents and changes are noticed.** PagerDuty's `/incidents` endpoint filters only by creation time and defaults to one month. Each poll therefore lists all currently open incidents (`triggered` and `acknowledged`) from `/incidents?date_range=all`, and then lists overview log entries with embedded incidents from `/log_entries?since=…&is_overview=true&include[]=incidents`. That way, long-open incidents (including priority updates on them) are always seen, and resolutions, merges, and reopens on older incidents are caught without re-reading the entire history. If a log entry only has the id of its incident, Sartor asks for that incident if it already has it.
- **The first time**, Sartor reads open incidents and changes from the last 30 days. Set `SARTOR_PAGERDUTY_POLL_LOOKBACK` for more, up to 90 days.
- **After that**, it reads open incidents and changes since the last poll, page by page. Where it stopped is in the database. After a restart it goes on there, and after an outage it catches up up to 90 days.
- **With several replicas**, only one of them reads at a time.
- **Nobody gets a message** because of an incident that is read.
- **When PagerDuty doesn't answer**, Sartor waits 30 seconds, then longer each time up to 10 minutes, and as long as `ratelimit-reset` says after too many requests. `state` is `failed` after 3 failures in a row, or at once when the key is refused, with the reason in `message`. Everything else in Sartor goes on.
- **When an incident can't be read**, or is larger than 8 MiB, Sartor leaves it out and goes on with the next one. For a day, `message` says how many that were and when. `state` stays `connected`, unless none of the incidents can be read. Then it is `failed`, and Sartor reads the same time again until it can.
- **When a page of the open incidents keeps failing**, the log entries after it are not read in that pass. `state` is `failed` then, and the time doesn't move, so nothing is lost. An incident that ended meanwhile is noticed at the latest when Sartor asks for it alone, once an hour if it is open and wasn't listed.
- **With a key for another account**, Sartor begins again as for the first time. It knows the account from the links of the incidents. What it has from the other account stays as it was last, because the new key can't say what became of it. An incident that was open there stays open. With a new key for the same account, it goes on as before.

**Requests.** PagerDuty allows 960 REST API requests a minute per key. Normally each poll needs 2 requests (1 for open incidents and 1 for overview log entries since the last poll), plus 1 more per further 100 open incidents or log entries. Sartor paces list requests to at most 5 a second after a burst of 10. PagerDuty lists at most 10,000 log entries or incidents. Of log entries, Sartor lists what is older in another list. Of open incidents it only has the newest 10,000 then, and `message` says so. It also says so when more than 10,000 entries are from the same second. When incidents are so large that fewer fit in an answer of 1 MiB, it takes more requests. In addition, it [asks for single incidents](#asking-again) once an hour if they are open and weren't listed.

**If Sartor already has an API key and a signing secret**, it starts polling with the update to the version that can. Webhooks go on as before. Nothing is there twice, and an older answer never replaces something newer. Set `SARTOR_PAGERDUTY_POLL_INTERVAL` to `0` if you don't want that.

## Webhooks

With webhooks, news arrive within seconds. For this, PagerDuty has to reach `/api/v2/alert-receivers/pagerduty` from the internet over HTTPS. Publish only that path.

1. In PagerDuty, add a webhook under **Settings → Generic Webhooks (v3)**, or **Integrations → Generic Webhooks (v3)** in older accounts, with the address `https://sartor.example.com/api/v2/alert-receivers/pagerduty` and all events that begin with `incident.`. Sartor accepts those it doesn't use and ignores them. PagerDuty shows the secret only once.

2. Add the secret to the Secret as `signing-secret`, and give it to the server as `SARTOR_PAGERDUTY_SIGNING_SECRET`, like the API key above.

3. In PagerDuty, see whether the webhook is marked **Needs Attention**. PagerDuty turned it off then, because Sartor didn't have the secret yet. Open it and choose **Enable**.

4. Send a test event from the webhook. Without an API key, `state` is `connected` after the first delivery. Keep the key: without it, an incident whose end never arrived stays open.

## Settings

They are in the environment of the server. All replicas need the same ones. One of the API key and the signing secret is required.

| Variable | Default | Description |
|----------|---------|-------------|
| `SARTOR_PAGERDUTY_API_KEY` | | A read-only API key |
| `SARTOR_PAGERDUTY_POLL_INTERVAL` | `1m` | How often incidents are read with the API key, from `30s` to `1h`. `0` turns it off. Then the signing secret is required |
| `SARTOR_PAGERDUTY_POLL_LOOKBACK` | `720h` | How long ago a change to an incident can be to be read the first time, from `1h` to `2160h` |
| `SARTOR_PAGERDUTY_REGION` | `us` | `eu` if the address of your account has `eu` in it |
| `SARTOR_PAGERDUTY_SIGNING_SECRET` | | The secret of the webhook. Without it, the receiver for webhooks is off |
| `SARTOR_PAGERDUTY_SIGNING_SECRET_PREVIOUS` | | The secret of a second webhook of the same account, [while the secret is changed](#changing-the-secret) |

### Changing the secret

PagerDuty only shows a secret when a webhook is added, so you need a second webhook. Keep the first one until the second works:

1. Add a second webhook with the same address and events. Until Sartor has its secret, it gets the answer `401`, and PagerDuty turns it off after three events.
2. Set `SARTOR_PAGERDUTY_SIGNING_SECRET` to its secret and `SARTOR_PAGERDUTY_SIGNING_SECRET_PREVIOUS` to the old one, and wait until all replicas have them.
3. If the second webhook is marked **Needs Attention**, open it and choose **Enable**.
4. Send a test event from it, and see that it isn't marked again after the next few events.
5. Delete the first webhook, and then remove `SARTOR_PAGERDUTY_SIGNING_SECRET_PREVIOUS`.

The second secret isn't for a second account of PagerDuty, because the API key can't read what is from there. A signature doesn't say which account it is from, so Sartor accepts it. If the link of an incident has another host than those that PagerDuty answers with, Sartor leaves the incident as it is and writes that to its log. Its end is only known from a webhook then.

## Asking again

With an API key, Sartor also asks PagerDuty for the state of an incident a few seconds after a webhook, and for those that are open again when it heard nothing of them for an hour. The sender never waits for that. Sartor sends at most 5 requests a second, after a first 20, and fewer when PagerDuty says so.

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
| `404` | The receiver isn't set up. With only an API key, it isn't | Gives up |
| `413` | It is larger than 1 MiB | Gives up |
| `501` | The server has no database | Tries again for 48 hours |
| `503` | The database is away, a setting is wrong, or there is too much at once | Tries again for 48 hours |

After it gave up three times in a row, PagerDuty turns the webhook off for 24 hours and drops what it would have sent. You can turn it on again in the settings of the webhook.
