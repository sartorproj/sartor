# incident.io

incident.io can send its alerts and incidents to Sartor. You can read them in the [API v2](api-v2.md): alerts in `/api/v2/alerts`, with the workload they are about, and incidents in `/api/v2/incidents`. This only reads and never changes anything in incident.io. Sartor can also [send alerts there](alert-enrichment.md), which has its own settings.

You need Sartor's server with a [database](database.md), and incident.io has to reach it over HTTPS at `/api/v2/alert-receivers/incidentio`.

## Setup

1. In incident.io, add a webhook endpoint under **Settings → Webhooks** with the address `https://sartor.example.com/api/v2/alert-receivers/incidentio` and these events:

   - `public_alert.alert_created_v1`, `public_alert.alert_resolved_v1`
   - `public_incident.incident_created_v2`, `public_incident.incident_updated_v2`, `public_incident.incident_status_updated_v2`
   - `private_incident.incident_updated_v2`, so that Sartor removes what it knows about an incident that becomes private

   For private incidents and alerts from their start, also add `private_incident.incident_created_v2`, `private_alert.alert_created_v1` and `private_alert.alert_resolved_v1`. Sartor accepts all other events and ignores them.

2. Give the signing secret of the endpoint to the server:

```bash
kubectl create secret generic sartor-incidentio -n sartor-system --from-literal=signing-secret="$SIGNING_SECRET"
```

```yaml
env:
  - name: SARTOR_INCIDENTIO_SIGNING_SECRET
    valueFrom:
      secretKeyRef:
        name: sartor-incidentio
        key: signing-secret
```

3. Optional, but better: [an API key](#with-an-api-key).

4. See whether something arrived. Without an API key, `state` is `connected` after the first delivery:

```bash
curl -H "Authorization: Bearer $SARTOR_API_KEY" "https://sartor.example.com/api/v2/integrations/incidentio"
```

## Settings

They are in the environment of the server. All replicas need the same ones.

| Variable | Default | Description |
|----------|---------|-------------|
| `SARTOR_INCIDENTIO_SIGNING_SECRET` | | Required. The signing secret, which begins with `whsec_`. Without it, the receiver is off |
| `SARTOR_INCIDENTIO_SIGNING_SECRET_PREVIOUS` | | The secret before, of the same account, [while the secret is changed](#changing-the-secret) |
| `SARTOR_INCIDENTIO_API_KEY` | | An API key with **View data** and **View on-call resources** |
| `SARTOR_INCIDENTIO_CLUSTER_LABEL` | `cluster` | The attribute of alerts with the name of their cluster |
| `SARTOR_INCIDENTIO_CLUSTER` | | The cluster of alerts without that attribute |

### Changing the secret

Both secrets are valid meanwhile, so nothing is lost:

1. Add a second endpoint in incident.io with the same address and events.
2. Set `SARTOR_INCIDENTIO_SIGNING_SECRET` to its secret and `SARTOR_INCIDENTIO_SIGNING_SECRET_PREVIOUS` to the old one, and wait until all replicas have them. Before that, the second endpoint gets the answer `401` and incident.io tries again.
3. See in incident.io that deliveries of the second endpoint succeed.
4. Delete the first endpoint, and then remove `SARTOR_INCIDENTIO_SIGNING_SECRET_PREVIOUS`.

The second secret isn't for a second account of incident.io. The API key can't read what is from there, so Sartor would show it as private. Sartor can't notice that, because neither a signature nor a link says for certain which account it is from.

## With an API key

Webhooks can come late, in another order, or not at all. With an API key, Sartor asks incident.io for the state of an alert or an incident a few seconds after a webhook, and for those that are open again when it heard nothing of them for an hour. The sender never waits for that. Sartor sends at most 5 requests a second, after a first 20, and fewer when incident.io says so.

Create the key under **Settings → API keys** with the permissions **View data** and **View on-call resources**. It needs no others, and shouldn't have **View all incident data**, because [Sartor doesn't use what is private](#private-incidents).

Sartor checks the key regularly, and `state` in `/api/v2/integrations/incidentio` is `failed`, with the reason in `message`, when a permission is missing. For **View data** it looks at the permissions of the key. Several permissions include alerts, so for those it sends a search that finds none. An answer shows that the key can read alerts, but not that it sees every one of them.

Without a key everything else works, but an alert or an incident whose end never arrived stays open.

## Alerts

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

For private incidents, incident.io only sends an id, and doesn't say whether they are over. Sartor shows them with `restricted: true` and the `state` `unknown`, without title, text or link. `lastSeenAt` is when the last event came. They don't count as open, and are deleted 90 days after their last event. An event about one that Sartor doesn't know, or doesn't have any more, adds it, also `private_incident.incident_updated_v2`.

An incident that is public again is shown as such with its next event. The events for private incidents only have the time at which they were sent, in whole seconds. When that doesn't tell which was first, or such an event comes late, the incident stays private until something about it changes again. Sartor can't ask whether it is public.

**Why Sartor doesn't ask.** An API key that can read one private incident can read all of them, with everything in them. Few people may see those in incident.io, and nobody there would know that a copy passes through Sartor. So Sartor doesn't ask for them, whatever the key can read. If an answer about an incident that was public says that it is private now, Sartor only uses that.

**When an incident becomes private**, Sartor removes its title, severity and link as soon as it gets `private_incident.incident_updated_v2`. Add this event, because it is the only way for incidents that are resolved. For open ones, Sartor also notices it with an API key: the next time it asks, incident.io doesn't show the incident any more. After a start, that only counts once incident.io has answered for another alert or incident, because the key could be of another account.

This stays:

- its id, when it began, and when Sartor last heard of it
- alerts that belong to it, because they are public on their own
- what others already read or stored, such as copies of the API's answers and backups of the database

If neither an event nor an answer says that it became private, Sartor can't know.

Private alerts work the same, except that incident.io says when they are resolved. Until then they are `firing`. If that event never arrives, they stay so.

An incident that was deleted looks to an API key like one it may not see. It is shown as private too, and an alert as `lost` and without its text. The [audit log](webhooks.md#audit-events) keeps the title that the alert had when it began.

## What the receiver accepts

It needs no API key of Sartor, only the signature, which is checked before anything is read. The signature has a time, which can be at most 5 minutes from that of the server.

| Answer | Reason |
|--------|--------|
| `202` | It is stored, was stored before, or is nothing that Sartor uses |
| `400` | It isn't what incident.io sends |
| `401` | The signature or its time is wrong |
| `404` | The receiver isn't set up |
| `413` | It is larger than 1 MiB |
| `501` | The server has no database |
| `503` | The database is away, a setting is wrong, or there is too much at once |

After each answer but `202`, incident.io tries again for 24 hours. It turns off an endpoint that has failed for 5 days.
