# Integrations

Each part says what the user does, the smallest rights, and the way back. The keys are in [settings.md](settings.md#secrets-and-their-keys). Open the linked page for details, and when it says something else, follow it.

**To remove any of them:** delete its keys from the Secret after asking, restart the server, and let the user revoke the token in the other service.

```bash
kubectl --context CONTEXT patch secret sartor-integrations -n sartor-system --type json -p '[{"op":"remove","path":"/data/KEY"}]'
```

## Slack

Messages about alerts in a channel. [Documentation](https://github.com/sartorproj/sartor/blob/main/docs/messages.md#slack)

1. The user creates an app at <https://api.slack.com/apps> with only the bot scope `chat:write`, installs it, and invites it to the channel. In some workspaces, an admin has to approve it.
2. They store the token, which starts with `xoxb-`, and the id of a channel, such as `C0123456789`. A name like `#alerts` doesn't work. The channel is optional: without it, nothing is sent until a [route](https://github.com/sartorproj/sartor/blob/main/docs/alerts.md#routes) names one. With it, alerts go there without a route.
3. [Test it](#test). `connected` only means that Slack accepts the token, not that the app is in the channel. Offer the test with a message. It needs the id of the channel, which isn't secret: ask for it, and for the same one that they stored.

Everyone in the channel can read all alerts that are sent to it. For one channel for each team, set up [routes](https://github.com/sartorproj/sartor/blob/main/docs/alerts.md#routes) later.

## Microsoft Teams

The same in Teams. [Documentation](https://github.com/sartorproj/sartor/blob/main/docs/messages.md#microsoft-teams)

1. The user creates the workflow in the channel, and adds a second owner.
2. They store its URL. It is a secret: whoever has it can post.
3. There is no test. It stays `notChecked` until the first message.

## Alertmanager

Sartor receives alerts and finds what happened around them. Alertmanager goes on sending to everybody else. [Documentation](https://github.com/sartorproj/sartor/blob/main/docs/alertmanager.md)

1. The token is random, and nobody has to see it. The user runs this. It puts the same token into the namespace of Alertmanager, where Alertmanager mounts it and reads it as `credentials_file`:

```bash
bash scripts/set-secret.sh --context CONTEXT -n sartor-system --random --copy-to NAMESPACE/sartor-alertmanager:token sartor-integrations SARTOR_ALERTMANAGER_TOKEN
```

2. If this Alertmanager only has alerts of this cluster and they have no label `cluster`, the user also stores `SARTOR_ALERTMANAGER_CLUSTER`: the name of the cluster in Sartor. To tell, look for `external_labels` in the status page of Prometheus (`/status`) or at its current alerts.

```bash
bash scripts/set-secret.sh --context CONTEXT -n sartor-system sartor-integrations SARTOR_ALERTMANAGER_CLUSTER
```

3. Apply it in Sartor first, then change Alertmanager. Find out who manages its configuration (a Helm chart, an operator, Git, or a ConfigMap that somebody applied by hand). The [receiver and the route](https://github.com/sartorproj/sartor/blob/main/docs/alertmanager.md#setup) are in the documentation. In the cluster, the address is `http://sartor-server.sartor-system.svc.cluster.local.:8080/api/v2/alert-receivers/alertmanager` — with a dot at the end, so that the name is used exactly as written. Without it, resolvers try their search domains first, and a wildcard domain there can send the alerts, with their token, to a server outside the cluster.

4. **This is the configuration that wakes people up.** It can also hold secrets, such as URLs of webhooks, so don't print it. If it is only in the cluster, save a copy to a local file first, outside Git. Add this, and mount the Secret `sartor-alertmanager` at the path of `credentials_file`:

```yaml
route:
  receiver: EXISTING          # Stays as it is
  routes:
    - receiver: sartor        # New, and the first one
      continue: true
    - receiver: EXISTING      # New: wraps the existing receiver and all its routes
      routes:
        # ... the routes that were there, unchanged (leave out `routes` if there were none)
receivers:
  - name: sartor
    webhook_configs:
      - url: http://sartor-server.sartor-system.svc.cluster.local.:8080/api/v2/alert-receivers/alertmanager
        max_alerts: 500
        http_config:
          authorization:
            type: Bearer
            credentials_file: /etc/alertmanager/secrets/sartor-alertmanager/token
```

   **Nest the existing routes under `receiver: EXISTING`.** The receiver at the top only gets what no route matches, and the new `sartor` route matches everything; without the wrapper, `EXISTING` gets nothing, and putting `EXISTING` as a last sibling route would also send alerts from any existing `continue: true` route to `EXISTING`. `amtool check-config` doesn't notice either mistake. Compare where alerts go before and after, and show the user both results. Only `sartor` may be new. Test the labels of each route that was there, above all of those with `continue: true`, and labels that match none:

```bash
amtool config routes test --config.file=FILE severity=critical namespace=NAMESPACE
```

   Without `amtool` here, run it in the pod of Alertmanager. Its image has no shell, so nothing can be copied in; the program reads the file from standard input instead:

```bash
kubectl --context CONTEXT exec -i -n NAMESPACE POD -- amtool config routes test --config.file=/dev/stdin severity=critical namespace=NAMESPACE < FILE
```

Say before you apply it:

   - **Everything that fires is sent once more, to everybody,** because the existing routes are one level deeper now. PagerDuty and others can take that for something new, and incidents that are open there may have to be closed by hand. Best do it while little fires. Going back has the same effect.
   - A new mount restarts Alertmanager, and silences can get lost.

5. It is `connected` after the first alert. `/api/v2/alerts` shows the alert, and under its id also whether a message was sent. If it stays `notChecked`, Alertmanager can't deliver: read its log, and the counter `alertmanager_notifications_failed_total` in its metrics. What failed there — the address above all — is what is wrong in its configuration. **Don't send a test alert on your own:** it goes to everybody on call. Say who would get it, and let the user decide or wait for a real one.

Way back: remove the receiver and its route from Alertmanager first, then the key, and restart the server.

## incident.io

Sartor reads which incidents there are, and changes nothing there. Alerts come from [Alertmanager](#alertmanager), so set that up too. Sending alerts there is [set up on its own](#send-alerts-on). [Documentation](https://github.com/sartorproj/sartor/blob/main/docs/incident-io.md)

1. **Polling**, recommended: the user creates an API key with only **View data**, and stores it as `SARTOR_INCIDENTIO_API_KEY`. Nothing has to reach Sartor from the internet. Incidents are there within a minute. If Helm says that `SARTOR_INCIDENTIO_SIGNING_SECRET` is missing, upgrade to a chart that includes polling; if keeping the older chart, also set the server image tag to a build that includes polling, and pass `SARTOR_INCIDENTIO_API_KEY` via `server.extraEnv` from a Secret of its own instead of `sartor-integrations`.
2. It is `connected` after the first check, and `lastPollAt` says when the incidents were read last.
3. **Webhooks**, only if the user wants news within seconds, or alerts that only incident.io has: incident.io has to reach Sartor from the internet over HTTPS. Ask how the user publishes services. Publish only the path `/api/v2/alert-receivers/`, never the UI or the rest of the API. The user adds the webhook with the events from the documentation, and stores the signing secret. With webhooks configured, or when alerts are [sent there](#send-alerts-on), the API key also needs **View on-call resources**.

Way back: the user deletes the API key and the webhook there, then the keys and the public path here.

## PagerDuty

Sartor reads which incidents there are, and changes nothing there. Alerts come from [Alertmanager](#alertmanager), so set that up too. [Documentation](https://github.com/sartorproj/sartor/blob/main/docs/pagerduty.md)

1. **Polling**, recommended: the user creates a **Read-only API Key** and stores it as `SARTOR_PAGERDUTY_API_KEY` (and `SARTOR_PAGERDUTY_REGION=eu` for EU accounts). Nothing has to reach Sartor from the internet. Incidents are there within a minute. If Helm says that `SARTOR_PAGERDUTY_SIGNING_SECRET` is missing, upgrade to a chart that includes polling; if keeping the older chart, also set the server image tag to a build that includes polling, and pass `SARTOR_PAGERDUTY_API_KEY` via `server.extraEnv` from a Secret of its own instead of `sartor-integrations`.
2. It is `connected` after the first check, and `lastPollAt` says when the incidents were read last.
3. **Webhooks**, only if the user wants news within seconds: PagerDuty has to reach Sartor from the internet over HTTPS. Ask how the user publishes services. Publish only the path `/api/v2/alert-receivers/`, never the UI or the rest of the API. The user adds the webhook with the events from the documentation, and stores the signing secret.

Way back: the user deletes the API key and the webhook there, then the keys and the public path here.

## Send alerts on

Sartor can send the alerts of Alertmanager to incident.io or PagerDuty, with what it found out about them. Connect Alertmanager first. [Documentation](https://github.com/sartorproj/sartor/blob/main/docs/alert-enrichment.md)

1. **Say before:** this calls people. Each new alert that matches the filters opens one there. Names of workloads, labels, events and up to 10 log lines go to that service, `..._LOG_LINES: "0"` leaves the lines out. What fires already isn't sent. It hasn't been tested with real accounts yet.
2. Ask which alerts to send, and suggest `..._SEVERITIES: critical` and a test service that calls nobody for the start.
3. The user creates an **HTTP alert source** in incident.io, and recommended also an API key with only **View data** and **View on-call resources**. In PagerDuty, they add the integration **Events API v2** to a service. They store the values themselves.
4. The state is `notChecked` until the first alert. Wait for a real one, or let the user decide on a test. `forwarding` of `/api/v2/integrations/incidentio-alerts` or `/pagerduty-events` says what was sent and what went wrong.
5. Only when that works, offer to take the service out of the routes of Alertmanager. Until then, people hear of each alert twice. An alert about Sartor or Alertmanager being down should keep going there directly.

Way back: first put the routes of Alertmanager back, then remove the keys. Alerts that are still open there have to be closed by hand.

## Datadog

It only reads. [Documentation](https://github.com/sartorproj/sartor/blob/main/docs/datadog.md)

- The user creates an application key of a service account with only `timeseries_query` for metrics, and `logs_read_data` for logs.
- **Metrics,** in place of Prometheus: a Secret `datadog`, and the source in the settings for metrics. The chart can't combine it with an address of Prometheus or with discovery, so leave both out. Say before that Sartor then only shows workloads that have a Tailoring or that a policy selects, and not what all of them could save.
- **Logs:** the keys for logs. Say before that alerts then read from Datadog what the agent can't read, and that the server stores these lines for 7 days. [Details](https://github.com/sartorproj/sartor/blob/main/docs/agent.md#logs-from-other-services)

## Loki and ClickHouse for logs

They only read. [Loki](https://github.com/sartorproj/sartor/blob/main/docs/loki.md), [ClickHouse](https://github.com/sartorproj/sartor/blob/main/docs/clickhouse-logs.md)

**Say first what this does:** alerts read from here what the agent can't read, because there is no agent, its access to logs is off, or the pod is gone. The server then stores these lines for 7 days. The list of namespaces of the agent doesn't count here, so the login should only see what may be in Sartor. [Details](https://github.com/sartorproj/sartor/blob/main/docs/agent.md#logs-from-other-services)

1. Ask how the logs get there. That decides the names of the labels or columns. The defaults are for Promtail or Alloy, and for the table `otel_logs` of the OpenTelemetry collector.
2. Ask whether the logs have the name of the cluster, and whether it is the same as in Sartor. If all logs are from this cluster and none say so, the key that ends with `_CLUSTER` has its name.
3. The login should only be able to read: for ClickHouse, a user with `SELECT` on this one table.
4. **Inside of the cluster or a private network,** the address is refused until `server.webhooks.allowedNetworks` has the IP address of the Service. Say before that this exception is also valid for webhooks.
5. Test it under **Integrations, Connections**. The message of a failed test names the key to change.

Way back: remove the keys, and the exception for the address.

## GitHub and GitLab

Sartor opens pull requests with new values. It never merges. **Do this last,** when the user has seen recommendations and wants them. [Who may write to Git](https://github.com/sartorproj/sartor/blob/main/docs/policies.md#who-may-write-to-git)

1. The user creates a token for only the repositories with the manifests:
   - GitHub: a fine-grained token with **Contents** and **Pull requests**, read and write.
   - GitLab: a project access token with the role Developer and the scope `api`. [Details](https://github.com/sartorproj/sartor/blob/main/docs/configuration.md#gitlab)
2. They store it as `token` in the Secret `sartor-git`.
3. Say this clearly before you ask: it is for all clusters with an agent, and all workloads that have a Tailoring or a policy with a repository. Suggest to start with one workload.

Way back: turn it off again. Pull requests that are open stay open.

## Recorded changes, logs and Kargo

They are settings of the agent, without a token. Each gives it more rights, so ask for each on its own:

| | Say before |
|-|------------|
| [Recorded changes](https://github.com/sartorproj/sartor/blob/main/docs/agent.md#recorded-changes) | Without them, Sartor can't say what was changed before an alert. Recommended with alerts. With ConfigMaps, the agent can read all of them, also passwords that somebody put there |
| [Logs for alerts](https://github.com/sartorproj/sartor/blob/main/docs/agent.md#logs-for-alerts) | Logs can have personal data and secrets. Sartor removes what it recognizes, and **that is never everything**. It needs a list of namespaces: recommend names. All namespaces is a question of its own, because the agent can then read the logs of every pod. [Check first](#which-alerts-get-logs) whether the alerts name a pod |
| [Kargo](https://github.com/sartorproj/sartor/blob/main/docs/agent.md#kargo) | Only in the cluster where Kargo runs. It reads stages and promotions |

Way back: remove the value and upgrade. The rights go with it.

### Which alerts get logs

Sartor has to know the pod. Before you turn logs on, look at the labels of the alerts that the user cares about, in Alertmanager or in the rules of Prometheus:

- **They have the label `pod`:** nothing else is needed.
- **They only name a workload,** such as `deployment`: there are no logs, and Sartor says "The alert names no pod". Suggest a label `pod` in the rule. Or turn on the collection of nodes and pods, which gives the agent more rights, so ask for it on its own. Recorded changes help only if something was recorded about a pod shortly before the alert.

## Another cluster

Follow [Another cluster](https://github.com/sartorproj/sartorproj-helm#another-cluster), with the token in a Secret. It has two contexts, so name the cluster in every question. The commands that create the token and the hash print them: the user runs those in their own terminal.

## Test

`integrations/ID` says in `testable` whether there is a test. It reads from the service and sends nothing. The script makes an API key for 10 minutes with the role `admin`, which it never shows, and revokes it at the end. Ask first:

```bash
bash scripts/test-integration.sh --context CONTEXT -n sartor-system ID
```

Slack also has a test that posts one message to a channel. It needs a route for a moment, which matches no alert. Ask for this on its own:

```bash
bash scripts/test-integration.sh --context CONTEXT -n sartor-system slack --message CHANNEL
```
