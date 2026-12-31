# Integrations

Each part says what the user does, the smallest rights, and the way back. The keys are in [settings.md](settings.md#secrets-and-their-keys). Open the linked page for details, and when it says something else, follow it.

**To remove any of them:** delete its keys from the Secret after asking, restart the server, and let the user revoke the token in the other service.

```bash
kubectl --context CONTEXT patch secret sartor-integrations -n sartor-system --type json -p '[{"op":"remove","path":"/data/KEY"}]'
```

## Slack

Messages about alerts in a channel. [Documentation](https://github.com/sartorproj/sartor/blob/main/docs/messages.md#slack)

1. The user creates an app at <https://api.slack.com/apps> with only the bot scope `chat:write`, installs it, and invites it to the channel. In some workspaces, an admin has to approve it.
2. They store the token, which starts with `xoxb-`, and the id of the channel, such as `C0123456789`. A name like `#alerts` doesn't work.
3. [Test it](#test). The first test doesn't see whether the app is in the channel. Offer the one with a message.

Everyone in the channel can read all alerts that are sent to it. For one channel for each team, set up [routes](https://github.com/sartorproj/sartor/blob/main/docs/alerts.md#routes) later.

## Microsoft Teams

The same in Teams. [Documentation](https://github.com/sartorproj/sartor/blob/main/docs/messages.md#microsoft-teams)

1. The user creates the workflow in the channel, and adds a second owner.
2. They store its URL. It is a secret: whoever has it can post.
3. There is no test. It stays `notChecked` until the first message.

## Alertmanager

Sartor receives alerts and finds what happened around them. Alertmanager goes on sending to everybody else. [Documentation](https://github.com/sartorproj/sartor/blob/main/docs/alertmanager.md)

1. The token is random, and nobody has to see it. The user runs this. It puts the same token into the namespace of Alertmanager:

```bash
bash scripts/set-secret.sh --context CONTEXT -n sartor-system --random --copy-to NAMESPACE/sartor-alertmanager:token sartor-integrations SARTOR_ALERTMANAGER_TOKEN
```

2. If this Alertmanager only has alerts of this cluster and they have no label `cluster`, the user also stores `SARTOR_ALERTMANAGER_CLUSTER`: the name of the cluster in Sartor.
3. Apply it in Sartor first, then change Alertmanager. Find out who manages its configuration (a Helm chart, an operator, Git), and change it there. The [receiver and the route](https://github.com/sartorproj/sartor/blob/main/docs/alertmanager.md#setup) are in the documentation. In the cluster, the address is `http://sartor-server.sartor-system.svc:8080/api/v2/alert-receivers/alertmanager`.
4. **This is the configuration that wakes people up.** Show the whole difference. The new route comes first and has `continue: true`, or others get no more alerts. Check it with `amtool check-config` before you apply it, and afterwards that Alertmanager loaded it.
5. It is `connected` after the first alert. Don't send a test alert: it goes to everybody on call. Wait for a real one, or let the user decide.

Way back: remove the receiver and its route from Alertmanager first, then the key.

## incident.io and PagerDuty

Sartor receives alerts and incidents, and changes nothing there. [incident.io](https://github.com/sartorproj/sartor/blob/main/docs/incident-io.md), [PagerDuty](https://github.com/sartorproj/sartor/blob/main/docs/pagerduty.md)

1. **They have to reach Sartor from the internet over HTTPS.** Ask how the user publishes services. Publish only the path `/api/v2/alert-receivers/`, never the UI or the rest of the API. Without that, stop here.
2. The user adds the webhook with the events from the documentation, and stores the signing secret.
3. Recommended: an API key. incident.io: only **View data** and **View on-call resources**. PagerDuty: a **read-only** key.

Way back: the user deletes the webhook and the API key there, then the keys and the public path here.

## Datadog

It only reads. [Documentation](https://github.com/sartorproj/sartor/blob/main/docs/datadog.md)

- The user creates an application key of a service account with only `timeseries_query` for metrics, and `logs_read_data` for logs.
- **Metrics,** in place of Prometheus: a Secret `datadog`, and the source in the settings for metrics. Leave out the address of Prometheus then.
- **Logs:** the keys for logs.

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
| [Logs for alerts](https://github.com/sartorproj/sartor/blob/main/docs/agent.md#logs-for-alerts) | Logs can have personal data and secrets. Sartor removes what it recognizes, and **that is never everything**. Suggest only some namespaces |
| [Kargo](https://github.com/sartorproj/sartor/blob/main/docs/agent.md#kargo) | Only in the cluster where Kargo runs. It reads stages and promotions |

Way back: remove the value and upgrade. The rights go with it.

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
