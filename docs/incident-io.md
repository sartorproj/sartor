# incident.io

Sartor reads which incidents there are from incident.io, and shows them in the [API v2](api-v2.md) under `/api/v2/incidents`. It only reads. It never changes anything in incident.io. Sartor can also [send alerts there](alert-enrichment.md), which has its own settings.

You need Sartor's server with a [database](database.md). There are two ways, and they can be combined:

| | What it needs | What comes | How soon |
|-|---------------|------------|----------|
| **Polling**, recommended | An API key that can only read. Nothing has to reach Sartor | Incidents | Within a minute |
| **Webhooks**, optional | incident.io has to reach Sartor over HTTPS | Incidents, and alerts of incident.io if you want them | Within seconds |

**Where alerts come from.** The usual setup is that [Alertmanager](alertmanager.md) sends its alerts to Sartor, which finds the workload they are about and what changed before them. incident.io decides who is called and has the incidents, and Sartor reads those from there. Polling therefore only reads incidents, not alerts.

## Polling

1. In incident.io, create a key under **Settings → API keys** with the permission **View data**. It needs no others. Add **View on-call resources** if you also set up [webhooks](#webhooks) or [send alerts there](alert-enrichment.md). It shouldn't have **View all incident data**, because then incident.io also sends Sartor [what is private](#private-incidents), which it doesn't use.

2. Give it to the server:

```bash
kubectl create secret generic sartor-incidentio -n sartor-system --from-literal=api-key="$INCIDENT_IO_API_KEY"
```

```yaml
env:
  - name: SARTOR_INCIDENTIO_API_KEY
    valueFrom:
      secretKeyRef:
        name: sartor-incidentio
        key: api-key
```

3. See whether it works. `state` is `connected`, and `lastPollAt` is when Sartor last read the incidents to the end:

```bash
curl -H "Authorization: Bearer $SARTOR_API_KEY" "https://sartor.example.com/api/v2/integrations/incidentio"
```

The server has to reach `api.incident.io` on port 443.

- **The first time**, Sartor reads the incidents that changed within the last 30 days. Set `SARTOR_INCIDENTIO_POLL_LOOKBACK` for more, up to 90 days. An incident that is open for longer without any change is missing until it changes.
- **After that**, it reads what changed since the last time, page by page. Where it stopped is in the database. After a restart it goes on there, and after an outage it reads everything that changed meanwhile, up to 90 days. An incident that ended in between is `resolved`, with the time at which it last changed.
- **With several replicas**, only one of them reads at a time.
- **Nobody gets a message** because of an incident that is read.
- **When incident.io doesn't answer**, Sartor waits 30 seconds, then longer each time up to 10 minutes, and as long as incident.io says after too many requests. `state` is `failed` after 3 failures in a row, or at once when the key is refused, with the reason in `message`. Everything else in Sartor goes on.
- **When an incident can't be read**, or is larger than 8 MiB, Sartor leaves it out and goes on with the next one. For a day, `message` says how many that were and when. `state` stays `connected`, unless none of the incidents can be read. Then it is `failed`, and Sartor reads the same time again until it can. Going on needs the id of a too-large incident to be within the first 8 MiB of an answer. If it comes later, Sartor can't tell where to go on: the pass fails and begins again, so newer incidents still come, but nothing behind that incident in the list.
- **With a key for another account**, Sartor begins again as for the first time. What it has from the other account stays as it was last, because the new key can't say what became of it. An incident that was open there stays open. With a new key for the same account, it goes on as before.

**Requests.** incident.io allows 60 lists of incidents a minute for everybody who has a key. Sartor needs one each time, so one a minute by default for all replicas together. incident.io documents its filter for changes only with whole days. So each answer has all incidents that changed since the beginning of the day in UTC, and there is another request for every further 100 of them. When incidents are so large that fewer fit in an answer of 1 MiB, it takes more requests. After a start, one more request asks which account the key is for. Sartor only saves what is new. It never lists more often than every 2 seconds, after a first 10. In addition, it [asks for single incidents](#asking-again) once an hour, if they are open and weren't listed. If it also [sends alerts there](alert-enrichment.md), it asks for the alerts of new incidents, up to 20 of them after each list: in the first 5 minutes of an incident each time until it finds one that it sent, and then once more at most.

**If Sartor already has an API key and a signing secret**, it starts polling with the update to the version that can. Webhooks go on as before. Nothing is there twice, and an older answer never replaces something newer. Set `SARTOR_INCIDENTIO_POLL_INTERVAL` to `0` if you don't want that.

## Webhooks

With webhooks, news arrive within seconds, and so can alerts of incident.io. For this, incident.io has to reach `/api/v2/alert-receivers/incidentio` from the internet over HTTPS. Publish only that path.

1. In incident.io, add a webhook endpoint under **Settings → Webhooks** with the address `https://sartor.example.com/api/v2/alert-receivers/incidentio` and these events:

   - `public_incident.incident_created_v2`, `public_incident.incident_updated_v2`, `public_incident.incident_status_updated_v2`
   - `private_incident.incident_updated_v2`, so that Sartor removes what it knows about an incident that becomes private
   - `public_alert.alert_created_v1`, `public_alert.alert_resolved_v1`, only if the alerts of incident.io don't reach Sartor in another way, such as from Alertmanager. Otherwise Sartor has them twice

   For private incidents and alerts from their start, also add `private_incident.incident_created_v2`, `private_alert.alert_created_v1` and `private_alert.alert_resolved_v1`. Sartor accepts all other events and ignores them.

2. Add the signing secret of the endpoint to the Secret as `signing-secret`, and give it to the server as `SARTOR_INCIDENTIO_SIGNING_SECRET`, like the API key above.

Without an API key, `state` is `connected` after the first delivery. Keep the key: without it, whatever ended while a webhook got lost stays open.

## Settings

They are in the environment of the server. All replicas need the same ones. One of the API key and the signing secret is required.

| Variable | Default | Description |
|----------|---------|-------------|
| `SARTOR_INCIDENTIO_API_KEY` | | An API key with **View data**, and with **View on-call resources** if webhooks are set up or alerts are sent there |
| `SARTOR_INCIDENTIO_POLL_INTERVAL` | `1m` | How often incidents are read with the API key, from `30s` to `1h`. `0` turns it off. Then the signing secret is required |
| `SARTOR_INCIDENTIO_POLL_LOOKBACK` | `720h` | How long ago an incident can have changed last to be read the first time, from `1h` to `2160h` |
| `SARTOR_INCIDENTIO_SIGNING_SECRET` | | The signing secret, which begins with `whsec_`. Without it, the receiver for webhooks is off |
| `SARTOR_INCIDENTIO_SIGNING_SECRET_PREVIOUS` | | The secret before, of the same account, [while the secret is changed](#changing-the-secret) |
| `SARTOR_INCIDENTIO_CLUSTER_LABEL` | `cluster` | The attribute of alerts with the name of their cluster |
| `SARTOR_INCIDENTIO_CLUSTER` | | The cluster of alerts without that attribute |

### Changing the secret

Both secrets are valid meanwhile, so nothing is lost:

1. Add a second endpoint in incident.io with the same address and events.
2. Set `SARTOR_INCIDENTIO_SIGNING_SECRET` to its secret and `SARTOR_INCIDENTIO_SIGNING_SECRET_PREVIOUS` to the old one, and wait until all replicas have them. Before that, the second endpoint gets the answer `401` and incident.io tries again.
3. See in incident.io that deliveries of the second endpoint succeed.
4. Delete the first endpoint, and then remove `SARTOR_INCIDENTIO_SIGNING_SECRET_PREVIOUS`.

The second secret isn't for a second account of incident.io. The API key can't read what is from there, so Sartor would show it as private. Sartor can't notice that, because neither a signature nor a link says for certain which account it is from.

## Asking again

With an API key, Sartor also asks for single alerts and incidents: a few seconds after a webhook, because webhooks can come late, in another order, or not at all, and for those that are open again when it heard nothing of them for an hour. The sender never waits for that. Sartor sends at most 5 of these requests a second, after a first 20, and fewer when incident.io says so. When incident.io says that there were too many requests, polling waits too.

Sartor checks the key regularly, and `state` in `/api/v2/integrations/incidentio` is `failed`, with the reason in `message`, when a permission is missing. For **View data** it looks at the permissions of the key. When webhooks are set up, it also needs to read alerts. Several permissions include them, so for those it sends a search that finds none. An answer shows that the key can read alerts, but not that it sees every one of them.

## Alerts

This is about alerts that incident.io sends with webhooks.

- **Attributes** become labels: `Exported namespace` is `exported_namespace`. The [labels that say what an alert is about](alertmanager.md#clusters-and-workloads) are the same as for Alertmanager, so add attributes such as `Cluster`, `Namespace` and `Deployment` to your alert sources.
- **Cluster and workload** can also be filled in later. incident.io sends an alert only once, so Sartor looks again itself, within about a minute after the agent of a cluster has sent its workloads, or after a restart with a corrected `SARTOR_INCIDENTIO_CLUSTER`. The alert keeps its id. When its attributes change while it fires, Sartor finds that out with an API key, the next time it asks, and [moves the alert](alertmanager.md#clusters-and-workloads). If it names a cluster that Sartor doesn't know, API keys for the old one don't see it any more.
- **Up to 64 attributes** of an alert are kept, first those that say what it is about. With 64 or more and none that names the cluster, API keys for some clusters or namespaces don't see the signal in the alert, and it isn't matched again later.
- **Severity** comes from the attribute `Severity`, or else `Priority`. `Critical`, `Major`, `High`, `SEV0`, `SEV1`, `P0` and `P1` are `critical`. `Warning`, `Medium`, `Minor`, `SEV2`, `SEV3`, `P2` and `P3` are `warning`. `Low`, `Info`, `SEV4`, `SEV5`, `P4` and `P5` are `info`. Everything else is `unknown`.
- **Together.** Alerts with the same title about the same workload are one alert in Sartor. When one fires again within 30 minutes after its end, it is the same alert with a higher `generation`.
- **Without the receiver.** When it isn't set up any more, its alerts stay. API keys for some clusters or namespaces see no signals in them and `signalCount` is 0, because the settings say which cluster a signal is from.

## Incidents

An incident is `firing` until its status is in one of the categories post-incident, closed, declined, merged or canceled. Then it is `resolved`, and `firing` again when somebody reopens it. Test incidents and tutorials are left out. The severity comes from the name of the severity in incident.io, as for alerts.

Incidents have no cluster, so `/incidents` needs a key of Sartor for all clusters and namespaces. Any role will do. An alert from incident.io and the incident it belongs to are stored on their own, without a link between them. If Sartor [sent the alert](alert-enrichment.md#reading-incidents) itself, the incident has its id in `alertId`, which needs an API key. Both are kept for 90 days after their end.

## Private incidents

Lists don't have private incidents when the key has only **View data**. If the key has **View all incident data**, incident.io includes them in the list, and Sartor still stores only the id, `restricted: true`, and the times, never the title, severity, link or alerts. With webhooks, incident.io only sends an id for them, and doesn't say whether they are over. Sartor shows them with `restricted: true` and the `state` `unknown`, without title, text or link. `lastSeenAt` is when the last event came. They don't count as open, and are deleted 90 days after their last event. An event about one that Sartor doesn't know, or doesn't have any more, adds it, also `private_incident.incident_updated_v2`.

An incident that is public again is shown as such with its next event. The events for private incidents only have the time at which they were sent, in whole seconds. When that doesn't tell which was first, or such an event comes late, the incident stays private until something about it changes again. Sartor can't ask whether it is public.

**Why Sartor doesn't ask.** An API key that can read one private incident can read all of them, with everything in them. Few people may see those in incident.io, and nobody there would know that a copy passes through Sartor. So Sartor never asks for an incident that it knows to be private. It can still get one that it doesn't know to be private: in a list, if the key has **View all incident data**, or in the answer about an incident that was public. From both it only keeps what is said above. When a list ends with an empty page, Sartor also asks whether the incident before that page is still there, which can be a private one, and keeps nothing of that answer.

**When an incident becomes private**, Sartor removes its title, severity and link as soon as it gets `private_incident.incident_updated_v2`. Add this event if that matters to you, because it is the only way for incidents that are resolved. With polling alone, an incident that becomes private is only missing from the list, and lists don't say why. So for open ones, Sartor asks for it when it wasn't listed for an hour, and incident.io doesn't show the incident any more. After a start, that only counts once incident.io has listed an incident or, with webhooks, has answered for another one, because the key could be of another account.

This stays:

- its id, when it began, and when Sartor last heard of it
- alerts that belong to it, because they are public on their own
- what others already read or stored, such as copies of the API's answers and backups of the database

If neither an event nor an answer says that it became private, Sartor can't know.

Private alerts work the same, except that incident.io says when they are resolved. Until then they are `firing`. If that event never arrives, they stay so.

An incident that was deleted looks to an API key like one it may not see. So can those that Sartor only knows from webhooks, or from before it noticed the account, to a key of another account. It is shown as private too, and an alert as `lost` and without its text. The [audit log](webhooks.md#audit-events) keeps the title that the alert had when it began.

## What the receiver accepts

It needs no API key of Sartor, only the signature, which is checked before anything is read. The signature has a time, which can be at most 5 minutes from that of the server.

| Answer | Reason |
|--------|--------|
| `202` | It is stored, was stored before, or is nothing that Sartor uses |
| `400` | It isn't what incident.io sends |
| `401` | The signature or its time is wrong |
| `404` | The receiver isn't set up. With only an API key, it isn't |
| `413` | It is larger than 1 MiB |
| `501` | The server has no database |
| `503` | The database is away, a setting is wrong, or there is too much at once |

After each answer but `202`, incident.io tries again for 24 hours. It turns off an endpoint that has failed for 5 days.
